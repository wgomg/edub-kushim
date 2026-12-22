package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/auth"
	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/documents/dupscan"
	"github.com/wgomg/edub-kushim/internal/documents/storage"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/ops/configtask"
	"github.com/wgomg/edub-kushim/internal/search"
	"github.com/wgomg/edub-kushim/internal/service"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/testutil"
	itypes "github.com/wgomg/edub-kushim/internal/types"
)

type handlerTestEnv struct {
	client        *database.Client
	logger        *log.Logger
	engine        *search.Engine
	tagSvc        *curation.Tag
	tagIdentity   *curation.TagIdentity
	tagAudit      *curation.TagAudit
	tagRejudge    *curation.TagRejudge
	peopleSvc     *service.People
	peopleTypeSvc *service.PeopleType
	docTypeSvc    *service.DocumentType
	userSvc       *service.User
	services      *service.CrudServices
	enqueuer      *task.Enqueuer
	registry      *task.Registry
}

func newDocHandler(env *handlerTestEnv) *DocumentHandler {
	return NewDocumentHandler(env.client, env.logger, env.engine, env.services, env.tagSvc, func() *config.Config { return config.DefaultConfig("/tmp/test") })
}

func newMockTagService(client *database.Client) (*curation.Tag, *testutil.MockEmbedder) {
	embedder := testutil.NewMockEmbedder()
	tagSvc := curation.NewTag(client, testutil.NewTestLogger(), embedder)
	return tagSvc, embedder
}

func fullResetDB(t *testing.T, db *sql.DB) {
	t.Helper()
	database.ResetTestDatabase(db)
	ctx := context.Background()
	for _, tbl := range []string{`"user"`, "task", "document", "saved_search", "orphaned_file"} {
		if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN id RESTART WITH 1", tbl)); err != nil {
			t.Fatalf("restart sequence for %s: %v", tbl, err)
		}
	}
}

func newHandlerTestEnv(t *testing.T) *handlerTestEnv {
	t.Helper()
	client := database.NewTestClient(t)
	fullResetDB(t, client.DB())
	logger := testutil.NewTestLogger()
	engine := search.NewEngine(logger, client)

	tagSvc, _ := newMockTagService(client)
	peopleSvc := service.NewPeople(client.Queries, logger)
	peopleTypeSvc := service.NewPeopleType(client.Queries)
	docTypeSvc := service.NewDocumentType(client.Queries)
	userSvc := service.NewUser(client.Queries)

	batchSvc := service.NewBatch(client, 3)
	enqueuer := newHandlerTestEnqueuer(client)
	reenrichSvc := service.NewReEnrich(client.Queries, enqueuer)
	thumbnailBackfillSvc := service.NewThumbnailBackfill(client.Queries, enqueuer)

	trashCfg := config.DefaultConfig("/tmp/test")
	orphanedSvc := service.NewOrphaned(client.Queries, trashCfg, logger, enqueuer)
	trashSvc := service.NewTrash(client, trashCfg, logger, orphanedSvc)
	erroredSvc := service.NewErroredFiles(trashCfg, logger)
	duplicatesSvc := service.NewDuplicates(client, enqueuer, trashSvc)

	tagIdentity := curation.NewTagIdentity(client.Queries, enqueuer)
	tagAudit := curation.NewTagAudit(client.Queries, enqueuer)
	tagRejudge := curation.NewTagRejudge(enqueuer)

	services := &service.CrudServices{
		Batch:             batchSvc,
		People:            peopleSvc,
		PeopleType:        peopleTypeSvc,
		DocumentType:      docTypeSvc,
		User:              userSvc,
		ReEnrich:          reenrichSvc,
		ThumbnailBackfill: thumbnailBackfillSvc,
		Orphaned:          orphanedSvc,
		ErroredFiles:      erroredSvc,
		Trash:             trashSvc,
		Duplicates:        duplicatesSvc,
	}

	registry := task.NewRegistry()

	return &handlerTestEnv{
		client:        client,
		logger:        logger,
		engine:        engine,
		tagSvc:        tagSvc,
		tagIdentity:   tagIdentity,
		tagAudit:      tagAudit,
		tagRejudge:    tagRejudge,
		peopleSvc:     peopleSvc,
		peopleTypeSvc: peopleTypeSvc,
		docTypeSvc:    docTypeSvc,
		userSvc:       userSvc,
		services:      services,
		enqueuer:      enqueuer,
		registry:      registry,
	}
}

// handlerTestCatalog is the task type table the handler tests enqueue
// against: identity plus the dedup derivations the handlers rely on.
type handlerTestCatalog struct {
	defs map[itypes.TaskType]task.TypeDefinition
}

func (c handlerTestCatalog) Definition(taskType itypes.TaskType) (task.TypeDefinition, error) {
	def, ok := c.defs[taskType]
	if !ok {
		return task.TypeDefinition{}, fmt.Errorf("unknown task type: %q", taskType)
	}
	return def, nil
}

func newHandlerTestEnqueuer(client *database.Client) *task.Enqueuer {
	documentID := func(payload json.RawMessage) string {
		var p struct {
			DocumentID string `json:"document_id"`
		}
		_ = json.Unmarshal(payload, &p)
		return p.DocumentID
	}
	md5Key := func(payload json.RawMessage) string {
		var p struct {
			MD5 string `json:"md5"`
		}
		_ = json.Unmarshal(payload, &p)
		if p.MD5 == "" {
			return ""
		}
		return "consume:" + p.MD5
	}
	enrichKey := func(payload json.RawMessage) string {
		if id := documentID(payload); id != "" {
			return "enrich:doc:" + id
		}
		return ""
	}
	thumbnailKey := func(payload json.RawMessage) string {
		if id := documentID(payload); id != "" {
			return "thumbnail:doc:" + id
		}
		return ""
	}
	constant := func(key string) func(json.RawMessage) string {
		return func(json.RawMessage) string { return key }
	}

	catalog := handlerTestCatalog{defs: map[itypes.TaskType]task.TypeDefinition{
		itypes.Task.Type.Consume:        {Type: itypes.Task.Type.Consume, DedupKey: md5Key},
		itypes.Task.Type.Enrich:         {Type: itypes.Task.Type.Enrich, DedupKey: enrichKey},
		itypes.Task.Type.Thumbnail:      {Type: itypes.Task.Type.Thumbnail, DedupKey: thumbnailKey},
		itypes.Task.Type.ThumbBackfill:  {Type: itypes.Task.Type.ThumbBackfill, DedupKey: thumbnailKey},
		itypes.Task.Type.MigrateDB:      {Type: itypes.Task.Type.MigrateDB, DedupKey: constant(configtask.DedupKeyMigrateDB)},
		itypes.Task.Type.MigrateStorage: {Type: itypes.Task.Type.MigrateStorage, DedupKey: constant(configtask.DedupKeyMigrateStorage)},
		itypes.Task.Type.TagIdentity:    {Type: itypes.Task.Type.TagIdentity, DedupKey: constant(curation.TagIdentityDedupKey)},
		itypes.Task.Type.TagAudit:       {Type: itypes.Task.Type.TagAudit, DedupKey: constant(curation.TagAuditDedupKey)},
		itypes.Task.Type.TagRejudge:     {Type: itypes.Task.Type.TagRejudge, DedupKey: curation.TagRejudgeDedupKey},
		itypes.Task.Type.TagMeasure:     {Type: itypes.Task.Type.TagMeasure, DedupKey: tags.MeasureDedupKey},
		itypes.Task.Type.DupScan:        {Type: itypes.Task.Type.DupScan, DedupKey: task.ConstantDedupKey(dupscan.DupScanDedupKey)},
	}}
	return task.NewEnqueuer(client, catalog)
}

func req(t *testing.T, method, path string, body []byte) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	r = WithParamBag(r, NewParamBag(r))
	r = r.WithContext(log.WithReqID(r.Context(), "test-req"))
	return r
}

func rec() *httptest.ResponseRecorder {
	return httptest.NewRecorder()
}

func TestHealthHandler(t *testing.T) {
	env := newHandlerTestEnv(t)
	w := rec()
	// HealthHandler expects a reqid in the context
	r := req(t, "GET", "/health", nil)
	r = r.WithContext(log.WithReqID(r.Context(), "test-request-id"))
	HealthHandler(w, r, env.logger)
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var m map[string]any
	json.NewDecoder(w.Body).Decode(&m)
	testutil.AssertEqual(t, m["status"], "healthy", "health")
}

// docUUID creates a test document and returns its UUID string.
func docUUID(t *testing.T, queries *database.Queries, title string) string {
	t.Helper()
	_, uuid := database.CreateTestDocument(t, queries, title)
	return uuid
}

func TestDocumentList(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	docUUID(t, env.client.Queries, "list-test.pdf")

	t.Run("lists documents", func(t *testing.T) {
		w := rec()
		h.ListDocuments(w, req(t, "GET", "/api/v1/documents?limit=10", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var docs []DocumentResponse
		json.NewDecoder(w.Body).Decode(&docs)
		if len(docs) == 0 {
			t.Fatal("expected documents")
		}
		testutil.AssertEqual(t, docs[0].Title, "list-test.pdf", "title")
	})
}

func TestDocumentGet(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	dID := docUUID(t, env.client.Queries, "get-test.pdf")

	t.Run("found", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/documents/"+dID, nil)
		r.SetPathValue("id", dID)
		h.GetDocument(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var doc DocumentResponse
		json.NewDecoder(w.Body).Decode(&doc)
		testutil.AssertEqual(t, doc.Title, "get-test.pdf", "title")
		testutil.AssertEqual(t, doc.ID, dID, "uuid")
	})

	t.Run("not found", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/documents/no-such-id", nil)
		r.SetPathValue("id", "no-such-id")
		h.GetDocument(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "not found")
	})
}

func TestDocumentUpdate(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	dID := docUUID(t, env.client.Queries, "before.pdf")

	t.Run("success", func(t *testing.T) {
		body, _ := json.Marshal(DocumentUpdateRequest{
			Title: "after.pdf", DocumentTypeID: 1, Language: "spa",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/documents/"+dID, body)
		r.SetPathValue("id", dID)
		h.UpdateDocument(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")
		doc, _ := env.client.GetDocument(context.Background(), dID)
		testutil.AssertEqual(t, doc.Title, "after.pdf", "title")
	})

	t.Run("empty title rejected", func(t *testing.T) {
		body, _ := json.Marshal(DocumentUpdateRequest{
			Title: "", DocumentTypeID: 1, Language: "eng",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/documents/"+dID, body)
		r.SetPathValue("id", dID)
		h.UpdateDocument(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "empty title")
	})

	t.Run("invalid doc type rejected", func(t *testing.T) {
		body, _ := json.Marshal(DocumentUpdateRequest{
			Title: "valid.pdf", DocumentTypeID: -1, Language: "eng",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/documents/"+dID, body)
		r.SetPathValue("id", dID)
		h.UpdateDocument(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "invalid doc type")
	})
}

func TestDocumentDelete(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	dID := docUUID(t, env.client.Queries, "delete-me.pdf")

	t.Run("success", func(t *testing.T) {
		w := rec()
		r := req(t, "DELETE", "/api/v1/documents/"+dID, nil)
		r.SetPathValue("id", dID)
		h.DeleteDocument(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")
		_, err := env.client.GetDocument(context.Background(), dID)
		testutil.AssertError(t, err, "doc gone")
	})

	t.Run("not found", func(t *testing.T) {
		w := rec()
		r := req(t, "DELETE", "/api/v1/documents/unknown", nil)
		r.SetPathValue("id", "unknown")
		h.DeleteDocument(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "not found")
	})
}

func TestDocumentTagLifecycle(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)
	ctx := context.Background()

	docDBID, dID := database.CreateTestDocument(t, env.client.Queries, "tags.pdf")
	tag := database.SeedTagByName(t, env.client.Queries, "")

	err := env.client.AddDocumentTag(ctx, database.AddDocumentTagParams{
		DocumentID: docDBID, TagID: tag.ID,
	})
	testutil.AssertNoError(t, err, "add tag")

	w := rec()
	r := req(t, "GET", "/api/v1/documents/"+dID, nil)
	r.SetPathValue("id", dID)
	h.GetDocument(w, r)

	var doc DocumentResponse
	json.NewDecoder(w.Body).Decode(&doc)
	if len(doc.Tags) == 0 {
		t.Fatal("expected at least 1 tag")
	}

	err = env.client.RemoveDocumentTag(ctx, database.RemoveDocumentTagParams{
		DocumentID: docDBID, TagID: tag.ID,
	})
	testutil.AssertNoError(t, err, "remove tag")
}

func TestGetDocumentFileDownloadParam(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)
	ctx := context.Background()

	dID := docUUID(t, env.client.Queries, "download-test.pdf")

	tmpFile, err := os.CreateTemp("", "test-*.pdf")
	if err != nil {
		t.Fatal(err)
	}
	tmpFile.WriteString("fake pdf content")
	tmpFile.Close()
	defer os.Remove(tmpFile.Name())

	err = env.client.UpdateDocumentPaths(ctx, database.UpdateDocumentPathsParams{
		DocumentID: dID, OriginalPath: "/tmp/orig.pdf", StoragePath: tmpFile.Name(),
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("inline by default", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/documents/"+dID+"/file", nil)
		r.SetPathValue("id", dID)
		h.GetDocumentFile(w, r)
		if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "inline") {
			t.Fatal("expected inline disposition")
		}
	})

	t.Run("attachment with download=true", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/documents/"+dID+"/file?download=true", nil)
		r.SetPathValue("id", dID)
		h.GetDocumentFile(w, r)
		if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
			t.Fatal("expected attachment disposition")
		}
	})
}

func TestDownloadDocumentsValidation(t *testing.T) {
	cfg := config.DefaultConfig("/tmp/test")
	cfg.Srv.MaxDownloadFiles = 2
	cfg.Srv.MaxDownloadSizeMB = 0 // any positive size exceeds

	env := newHandlerTestEnv(t)
	h := NewDocumentHandler(env.client, env.logger, env.engine, env.services, env.tagSvc, func() *config.Config { return cfg })

	t.Run("invalid body", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/documents/download", []byte("not json"))
		r.Header.Set("Content-Type", "application/json")
		h.DownloadDocuments(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", w.Code)
		}
	})

	t.Run("empty document_ids", func(t *testing.T) {
		w := rec()
		body, _ := json.Marshal(DocumentDownloadRequest{DocumentIDs: []string{}})
		h.DownloadDocuments(w, req(t, "POST", "/api/v1/documents/download", body))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", w.Code)
		}
		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		if resp["error"] != "document_ids is required" {
			t.Fatalf("unexpected error: %s", resp["error"])
		}
	})

	t.Run("too many ids", func(t *testing.T) {
		w := rec()
		// 3 unique IDs exceeds MaxDownloadFiles=2
		body, _ := json.Marshal(DocumentDownloadRequest{
			DocumentIDs: []string{"a", "b", "c"},
		})
		h.DownloadDocuments(w, req(t, "POST", "/api/v1/documents/download", body))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", w.Code)
		}
		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.Contains(resp["error"], "too many") {
			t.Fatalf("unexpected error: %s", resp["error"])
		}
	})

	t.Run("non-existent ids", func(t *testing.T) {
		w := rec()
		body, _ := json.Marshal(DocumentDownloadRequest{
			DocumentIDs: []string{"nonexistent-id"},
		})
		h.DownloadDocuments(w, req(t, "POST", "/api/v1/documents/download", body))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", w.Code)
		}
		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.Contains(resp["error"], "not found") {
			t.Fatalf("unexpected error: %s", resp["error"])
		}
	})

	t.Run("size exceeds limit", func(t *testing.T) {
		dID := docUUID(t, env.client.Queries, "size-test.pdf")
		w := rec()
		body, _ := json.Marshal(DocumentDownloadRequest{
			DocumentIDs: []string{dID},
		})
		h.DownloadDocuments(w, req(t, "POST", "/api/v1/documents/download", body))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", w.Code)
		}
		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.Contains(resp["error"], "exceeds limit") {
			t.Fatalf("unexpected error: %s", resp["error"])
		}
	})

	t.Run("form-encoded valid array parses correctly", func(t *testing.T) {
		w := rec()
		idsJSON := `["a","b","c"]`
		formBody := "document_ids=" + idsJSON
		r := httptest.NewRequest("POST", "/api/v1/documents/download", strings.NewReader(formBody))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r = WithParamBag(r, NewParamBag(r))
		r = r.WithContext(log.WithReqID(r.Context(), "test-req"))
		h.DownloadDocuments(w, r)
		// MaxDownloadFiles=2, so 3 IDs should fail with "too many", not a parse error
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", w.Code)
		}
		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.Contains(resp["error"], "too many") {
			t.Fatalf("expected 'too many' error from successful parse, got: %s", resp["error"])
		}
	})

	t.Run("form-encoded malformed json", func(t *testing.T) {
		w := rec()
		r := httptest.NewRequest("POST", "/api/v1/documents/download", strings.NewReader("document_ids=NOT_VALID_JSON"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r = WithParamBag(r, NewParamBag(r))
		r = r.WithContext(log.WithReqID(r.Context(), "test-req"))
		h.DownloadDocuments(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", w.Code)
		}
		if w.Body.String() != "Invalid document_ids format\n" {
			t.Fatalf("unexpected body: %s", w.Body.String())
		}
	})
}

func TestTagCrud(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()

	t.Run("create tag", func(t *testing.T) {
		r, err := env.tagSvc.Create(ctx, []string{"test-tag-1"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		testutil.AssertEqual(t, r[0].Status, itypes.Created, "created")
	})

	t.Run("duplicate tag", func(t *testing.T) {
		r, err := env.tagSvc.Create(ctx, []string{"test-tag-1"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "duplicate")
		testutil.AssertEqual(t, r[0].Status, itypes.Conflict, "conflict")
	})

	t.Run("list tags", func(t *testing.T) {
		tags, err := env.tagSvc.ListWithDocumentCount(ctx, 100, 0)
		testutil.AssertNoError(t, err, "list")
		if len(tags) == 0 {
			t.Fatal("expected tags")
		}
	})

	t.Run("delete tag", func(t *testing.T) {
		tags, _ := env.tagSvc.ListWithDocumentCount(ctx, 100, 0)
		if len(tags) > 0 {
			r, err := env.tagSvc.Delete(ctx, []int64{tags[0].ID})
			testutil.AssertNoError(t, err, "delete")
			testutil.AssertEqual(t, r[0].Status, itypes.Deleted, "deleted")
		}
	})
}

func TestPeopleCrud(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()

	t.Run("create person", func(t *testing.T) {
		r, err := env.peopleSvc.Create(ctx, []service.CreatePersonInput{
			{Name: "Alice Wonderland"},
		})
		testutil.AssertNoError(t, err, "create")
		testutil.AssertEqual(t, r[0].Status, itypes.Created, "created")
	})

	t.Run("duplicate person", func(t *testing.T) {
		r, err := env.peopleSvc.Create(ctx, []service.CreatePersonInput{
			{Name: "Alice Wonderland"},
		})
		testutil.AssertNoError(t, err, "duplicate")
		testutil.AssertEqual(t, r[0].Status, itypes.Conflict, "conflict")
	})

	t.Run("search by prefix", func(t *testing.T) {
		ppl, err := env.peopleSvc.SearchByNameWithDocumentCount(ctx, "Alice", 10, 0)
		testutil.AssertNoError(t, err, "search")
		if len(ppl) == 0 {
			t.Fatal("expected at least 1 result")
		}
	})

	t.Run("search matches any part of the name", func(t *testing.T) {
		ppl, err := env.peopleSvc.SearchByNameWithDocumentCount(ctx, "lice", 10, 0)
		testutil.AssertNoError(t, err, "search mid-string")
		if len(ppl) == 0 {
			t.Fatal("expected at least 1 result for a mid-name needle")
		}
	})

	t.Run("LIKE wildcards in the query are literal", func(t *testing.T) {
		ppl, err := env.peopleSvc.SearchByNameWithDocumentCount(ctx, "%Wond", 10, 0)
		testutil.AssertNoError(t, err, "search literal percent")
		if len(ppl) != 0 {
			t.Fatalf("expected 0 results, got %d: a literal %% must not act as a wildcard", len(ppl))
		}
	})
}

func TestPeopleTypeSeeded(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()

	types, err := env.peopleTypeSvc.List(ctx, 100, 0)
	testutil.AssertNoError(t, err, "list people types")
	if len(types) == 0 {
		t.Fatal("expected seeded people types")
	}
}

func TestPeopleTypeReservedName(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewPeopleHandler(env.services, env.logger)

	rejected := func(name, errMsg string) {
		t.Helper()
		w := rec()
		body, _ := json.Marshal(CreatePeopleTypeRequest{Name: name})
		h.CreatePeopleType(w, req(t, "POST", "/api/v1/people-types", body))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, errMsg)
	}

	for _, reserved := range []string{"person", "Person", "PERSON"} {
		rejected(reserved, "create rejected for "+reserved)
	}

	w := rec()
	body, _ := json.Marshal(CreatePeopleTypeRequest{Name: "test-custom-type"})
	h.CreatePeopleType(w, req(t, "POST", "/api/v1/people-types", body))
	testutil.AssertEqual(t, w.Code, http.StatusCreated, "non-reserved name accepted")

	w = rec()
	updateBody, _ := json.Marshal(UpdatePeopleTypeRequest{Name: "person"})
	r := req(t, "PUT", "/api/v1/people-types/1", updateBody)
	r.SetPathValue("id", "1")
	h.UpdatePeopleType(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "update rejected for reserved name")
}

func TestDocumentTypeCrud(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()

	t.Run("seeded types exist", func(t *testing.T) {
		types, err := env.docTypeSvc.ListAllWithDocumentCount(ctx)
		testutil.AssertNoError(t, err, "list")
		if len(types) == 0 {
			t.Fatal("expected seeded document types")
		}
	})

	t.Run("create document type", func(t *testing.T) {
		r, err := env.docTypeSvc.Create(ctx, []service.CreateDocumentTypeInput{
			{Name: "custom-type", Description: "Custom type"},
		})
		testutil.AssertNoError(t, err, "create")
		testutil.AssertEqual(t, r[0].Status, itypes.Created, "created")
	})
}

func TestTaskEndpoints(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return nil }, env.tagSvc, nil)
	ctx := context.Background()

	e2ePayload := json.RawMessage(`{"file":"test.pdf"}`)
	_, err := env.client.CreateTask(ctx, database.CreateTaskParams{
		TaskID: "task-e2e-1", TaskType: "consume", Status: "completed",
		Payload: &e2ePayload,
	})
	testutil.AssertNoError(t, err, "create task")

	t.Run("list tasks", func(t *testing.T) {
		w := rec()
		h.ListTasks(w, req(t, "GET", "/api/v1/tasks?limit=10", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var resp ListTasksResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if len(resp.Tasks) == 0 {
			t.Fatal("expected tasks")
		}
	})

	t.Run("get task", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/tasks/task-e2e-1", nil)
		r.SetPathValue("id", "task-e2e-1")
		h.GetTask(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var resp TaskResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.TaskID, "task-e2e-1", "task id")
	})

	t.Run("list batches", func(t *testing.T) {
		w := rec()
		h.ListBatches(w, req(t, "GET", "/api/v1/batches?limit=10", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	})

	t.Run("list batches filtered by task status", func(t *testing.T) {
		err := env.client.CreateBatch(ctx, database.CreateBatchParams{ID: "flt-failed-batch", Origin: itypes.Batch.Origin.CLI, Status: itypes.Batch.Status.Queued})
		testutil.AssertNoError(t, err, "create batch with failed task")
		_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
			TaskID: "flt-t-failed", TaskType: "consume", Status: "failed",
			BatchID: sql.NullString{String: "flt-failed-batch", Valid: true},
		})
		testutil.AssertNoError(t, err, "create failed task")

		err = env.client.CreateBatch(ctx, database.CreateBatchParams{ID: "flt-done-batch", Origin: itypes.Batch.Origin.CLI, Status: itypes.Batch.Status.Queued})
		testutil.AssertNoError(t, err, "create batch without failed tasks")
		_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
			TaskID: "flt-t-done", TaskType: "consume", Status: "completed",
			BatchID: sql.NullString{String: "flt-done-batch", Valid: true},
		})
		testutil.AssertNoError(t, err, "create completed task")

		w := rec()
		h.ListBatches(w, req(t, "GET", "/api/v1/batches?task_status=failed&limit=10", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var resp ListBatchesResponse
		json.NewDecoder(w.Body).Decode(&resp)
		seen := map[string]bool{}
		for _, b := range resp.Batches {
			seen[b.BatchID] = true
		}
		testutil.AssertEqual(t, seen["flt-failed-batch"], true, "batch owning a failed task included")
		testutil.AssertEqual(t, seen["flt-done-batch"], false, "batch without failed tasks excluded")
	})

	t.Run("list batches rejects invalid task status", func(t *testing.T) {
		w := rec()
		h.ListBatches(w, req(t, "GET", "/api/v1/batches?task_status=bogus", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})

	t.Run("cancel nonexistent batch", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/batches/nonexistent-batch/cancel", nil)
		r.SetPathValue("id", "nonexistent-batch")
		h.CancelBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "status")
	})

	t.Run("cancel batch with pending tasks", func(t *testing.T) {
		batchID := "cancel-pending-test"
		err := env.client.CreateBatch(ctx, database.CreateBatchParams{ID: batchID, Origin: itypes.Batch.Origin.CLI, Status: itypes.Batch.Status.Queued})
		testutil.AssertNoError(t, err, "create batch")

		pendPayload := json.RawMessage(`{}`)
		_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
			TaskID: "cancel-pend-1", TaskType: "consume", Status: "pending",
			BatchID: sql.NullString{String: batchID, Valid: true},
			Payload: &pendPayload,
		})
		testutil.AssertNoError(t, err, "create pending task")

		w := rec()
		r := req(t, "POST", "/api/v1/batches/"+batchID+"/cancel", nil)
		r.SetPathValue("id", batchID)
		h.CancelBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp["batch_id"], batchID, "batch_id")
		testutil.AssertEqual(t, resp["cancelled_pending"], float64(1), "cancelled_pending")
		testutil.AssertEqual(t, resp["cancelled_processing"], float64(0), "cancelled_processing")
		testutil.AssertEqual(t, resp["signal_sent"], false, "signal_sent")
	})

	t.Run("cancel batch with dead owner", func(t *testing.T) {
		batchID := "cancel-dead-owner"
		err := env.client.CreateBatch(ctx, database.CreateBatchParams{ID: batchID, Origin: itypes.Batch.Origin.CLI, Status: itypes.Batch.Status.Queued})
		testutil.AssertNoError(t, err, "create batch")

		deadPayload := json.RawMessage(`{}`)
		_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
			TaskID: "cancel-dead-1", TaskType: "consume", Status: "pending",
			BatchID: sql.NullString{String: batchID, Valid: true},
			Payload: &deadPayload,
		})
		testutil.AssertNoError(t, err, "create pending task")

		// Insert a batch owner with a PID that won't exist in this process namespace.
		_, err = env.client.TryInsertBatchOwner(ctx, database.TryInsertBatchOwnerParams{
			BatchID: batchID, OwnerID: "cancel-test-owner",
			Pid: int64(999999),
		})
		testutil.AssertNoError(t, err, "insert dead batch owner")

		w := rec()
		r := req(t, "POST", "/api/v1/batches/"+batchID+"/cancel", nil)
		r.SetPathValue("id", batchID)
		h.CancelBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp["batch_id"], batchID, "batch_id")
		testutil.AssertEqual(t, resp["cancelled_pending"], float64(1), "cancelled_pending")
		testutil.AssertEqual(t, resp["cancelled_processing"], float64(0), "cancelled_processing")
		testutil.AssertEqual(t, resp["signal_sent"], false, "signal_sent")

		// Verify the batch owner row was released.
		_, err = env.client.GetBatchOwner(ctx, database.GetBatchOwnerParams{BatchID: batchID, StaleAfterSeconds: 15})
		testutil.AssertError(t, err, "batch owner should be released")
	})
}

func TestGetTagReconcileReport(t *testing.T) {

	env := newHandlerTestEnv(t)
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return nil }, env.tagSvc, nil)
	ctx := context.Background()

	t.Run("no completed run returns 404", func(t *testing.T) {
		w := rec()
		h.GetTagReconcileReport(w, req(t, "GET", "/api/v1/tags/reconciliation/report", nil))
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "status")
	})

	t.Run("completed task with result returns 200", func(t *testing.T) {
		err := env.client.CreateBatch(ctx, database.CreateBatchParams{
			ID: "rc-report-b1", Origin: itypes.Batch.Origin.Schedule, Status: "queued",
		})
		testutil.AssertNoError(t, err, "create batch")

		resultJSON := json.RawMessage(`{"report_only":true,"worklist":{"stale":3},"judged":0}`)
		_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
			TaskID: "rc-report-t1", TaskType: "tagreconcile", Status: "completed",
			BatchID:  sql.NullString{String: "rc-report-b1", Valid: true},
			DedupKey: sql.NullString{String: "tagreconcile:2026-09-13", Valid: true},
		})
		testutil.AssertNoError(t, err, "create task")

		// Complete the task via the SQL the handler queries against.
		_, err = env.client.DB().ExecContext(ctx,
			`UPDATE task SET result = $1, completed_at = now() WHERE task_id = 'rc-report-t1'`,
			resultJSON,
		)
		testutil.AssertNoError(t, err, "set result")

		w := rec()
		h.GetTagReconcileReport(w, req(t, "GET", "/api/v1/tags/reconciliation/report", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp TagReconcileReportResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.TaskID, "rc-report-t1", "task_id")
		if resp.CompletedAt == "" {
			t.Fatal("expected non-empty completed_at")
		}
		if resp.Result == nil {
			t.Fatal("expected non-nil result")
		}
	})

	t.Run("task list omits result while detail includes it", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/tasks/rc-report-t1", nil)
		r.SetPathValue("id", "rc-report-t1")
		h.GetTask(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "detail status")

		var detail TaskResponse
		json.NewDecoder(w.Body).Decode(&detail)
		if detail.Result == nil {
			t.Fatal("expected detail response to include result")
		}

		w2 := rec()
		h.ListTasks(w2, req(t, "GET", "/api/v1/tasks?limit=100", nil))
		testutil.AssertEqual(t, w2.Code, http.StatusOK, "list status")

		var list ListTasksResponse
		json.NewDecoder(w2.Body).Decode(&list)
		var found bool
		for _, item := range list.Tasks {
			if item.TaskID != "rc-report-t1" {
				continue
			}
			found = true
			if item.Result != nil {
				t.Fatalf("expected list response to omit result, got %v", item.Result)
			}
		}
		if !found {
			t.Fatal("rc-report-t1 not found in task list")
		}
	})

	t.Run("completed task without result returns result null", func(t *testing.T) {
		err := env.client.CreateBatch(ctx, database.CreateBatchParams{
			ID: "rc-report-b2", Origin: itypes.Batch.Origin.Schedule, Status: "queued",
		})
		testutil.AssertNoError(t, err, "create batch")

		_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
			TaskID: "rc-report-t2", TaskType: "tagreconcile", Status: "completed",
			BatchID:  sql.NullString{String: "rc-report-b2", Valid: true},
			DedupKey: sql.NullString{String: "tagreconcile:2026-09-13-2", Valid: true},
		})
		testutil.AssertNoError(t, err, "create task")

		// Complete the task without setting a result.
		_, err = env.client.DB().ExecContext(ctx,
			`UPDATE task SET completed_at = now() WHERE task_id = 'rc-report-t2'`,
		)
		testutil.AssertNoError(t, err, "complete task")

		w := rec()
		h.GetTagReconcileReport(w, req(t, "GET", "/api/v1/tags/reconciliation/report", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp TagReconcileReportResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.TaskID, "rc-report-t2", "task_id")
		if resp.Result != nil && string(resp.Result) != "null" {
			t.Fatalf("expected nil or null result, got %v", resp.Result)
		}
	})
}

func TestGetDashboardRunningTasks(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return nil }, env.tagSvc, nil)
	ctx := context.Background()

	docDBID, docUUID := database.CreateTestDocument(t, env.client.Queries, "dash-act-doc.pdf")

	activePayload := json.RawMessage(`{"file_name":"my-doc.pdf","document_id":"` + docUUID + `"}`)
	task1ID, err := env.client.CreateTask(ctx, database.CreateTaskParams{
		TaskID: "dash-act-task-1", TaskType: "consume", Status: "pending",
		Payload: &activePayload,
	})
	testutil.AssertNoError(t, err, "create task 1")
	_, ctErr := env.client.ClaimTask(ctx, task1ID)
	testutil.AssertNoError(t, ctErr, "claim task 1")

	pendingPayload := json.RawMessage(`{"file_path":"/tmp/uploads/invoice.pdf","document_id":"some-doc-uuid"}`)
	_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
		TaskID: "dash-act-task-2", TaskType: "consume", Status: "pending",
		Payload: &pendingPayload,
	})
	testutil.AssertNoError(t, err, "create task 2")

	w := rec()
	h.GetDashboard(w, req(t, "GET", "/api/v1/dashboard", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "dashboard status")

	var resp DashboardResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode dashboard: %v", err)
	}

	if len(resp.RunningTasks.Tasks) < 2 {
		t.Fatalf("expected at least 2 running tasks, got %d", len(resp.RunningTasks.Tasks))
	}
	if resp.RunningTasks.Count < 2 {
		t.Fatalf("expected running_tasks.count >= 2, got %d", resp.RunningTasks.Count)
	}

	first := resp.RunningTasks.Tasks[0]
	if first.Status != "processing" {
		t.Fatalf("expected processing task first, got %q", first.Status)
	}
	if first.Label != "Consume: my-doc.pdf" {
		t.Fatalf("expected label 'Consume: my-doc.pdf', got %q", first.Label)
	}
	if first.StartedAt == nil {
		t.Fatal("expected started_at on processing task")
	}
	if _, parseErr := time.Parse(time.RFC3339, *first.StartedAt); parseErr != nil {
		t.Fatalf("processing task has non-RFC3339 started_at %q: %v", *first.StartedAt, parseErr)
	}

	var foundPending bool
	for _, tsk := range resp.RunningTasks.Tasks {
		if tsk.Status == "pending" {
			foundPending = true
			break
		}
	}
	if !foundPending {
		t.Fatal("expected a pending task in running tasks")
	}

	ctx2 := context.Background()

	_, err = env.client.DB().ExecContext(ctx2,
		`INSERT INTO document (document_id, title, md5_checksum, sha512_checksum, original_type, file_size, original_path, storage_path, page_count, word_count, char_count, language, document_type_id, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NOW())`,
		"analytics-doc-spa", "spanish.pdf", "a1", "b1", "text/plain", 512,
		"/tmp/spa.pdf", "/tmp/storage/spa.pdf", 2, 10, 50, "spa", 3,
	)
	testutil.AssertNoError(t, err, "create spa doc")

	_, err = env.client.DB().ExecContext(ctx2,
		`INSERT INTO document (document_id, title, md5_checksum, sha512_checksum, original_type, file_size, original_path, storage_path, page_count, word_count, char_count, language, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NOW())`,
		"analytics-doc-und", "und.pdf", "c2", "d2", "application/pdf", 256,
		"/tmp/und.pdf", "/tmp/storage/und.pdf", 1, 3, 15, "und",
	)
	testutil.AssertNoError(t, err, "create und doc")

	tag := database.SeedTagByName(t, env.client.Queries, "")
	err = env.client.AddDocumentTag(ctx2, database.AddDocumentTagParams{
		DocumentID: docDBID, TagID: tag.ID,
	})
	testutil.AssertNoError(t, err, "add tag to first doc")

	w2 := rec()
	h.GetDashboard(w2, req(t, "GET", "/api/v1/dashboard", nil))
	testutil.AssertEqual(t, w2.Code, http.StatusOK, "dashboard status after seeding")

	var resp2 DashboardResponse
	if err := json.NewDecoder(w2.Body).Decode(&resp2); err != nil {
		t.Fatalf("decode dashboard: %v", err)
	}

	if resp2.Analytics == nil {
		t.Fatal("expected analytics field in dashboard response")
	}

	if len(resp2.Analytics.LanguageDistribution) == 0 {
		t.Fatal("expected language_distribution to be non-empty")
	}
	if len(resp2.Analytics.DocumentTypeDistribution) == 0 {
		t.Fatal("expected document_type_distribution to be non-empty")
	}
	if len(resp2.Analytics.TagFrequency) == 0 {
		t.Fatal("expected tag_frequency to be non-empty")
	}

	if resp2.Analytics.MissingLanguageCount < 1 {
		t.Fatalf("expected at least 1 missing language, got %d", resp2.Analytics.MissingLanguageCount)
	}
	if resp2.Analytics.MissingTypeCount < 2 {
		t.Fatalf("expected at least 2 missing types (all docs with doc_type_id=1), got %d", resp2.Analytics.MissingTypeCount)
	}
	if resp2.Analytics.MissingTagsCount < 2 {
		t.Fatalf("expected at least 2 untagged documents, got %d", resp2.Analytics.MissingTagsCount)
	}

	foundLang := false
	for _, d := range resp2.Analytics.LanguageDistribution {
		if d.Label == "eng" && d.Count >= 1 {
			foundLang = true
			break
		}
	}
	if !foundLang {
		t.Fatal("expected 'eng' in language_distribution")
	}

	foundType := false
	for _, d := range resp2.Analytics.DocumentTypeDistribution {
		if d.Label == "article" && d.Count >= 1 {
			foundType = true
			break
		}
	}
	if !foundType {
		t.Fatal("expected 'article' in document_type_distribution")
	}
}

func TestGetDashboardAnalyticsError(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return nil }, env.tagSvc, nil)

	database.CreateTestDocument(t, env.client.Queries, "err-test.pdf")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	reqID := "analytics-err"
	analytics := h.buildDocumentAnalytics(ctx, reqID)
	if analytics != nil {
		t.Fatal("expected nil analytics when queries fail due to cancelled context")
	}

	analyticsOk := h.buildDocumentAnalytics(context.Background(), reqID)
	if analyticsOk == nil {
		t.Fatal("expected non-nil analytics with normal context")
	}
}

func TestGetDashboardProcessingHealth(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return nil }, env.tagSvc, nil)
	ctx := context.Background()

	database.CreateTestDocument(t, env.client.Queries, "ph-doc.pdf")

	err := env.client.CreateBatch(ctx, database.CreateBatchParams{
		ID: "ph-batch-1", Origin: itypes.Batch.Origin.CLI, Status: itypes.Batch.Status.Queued,
	})
	testutil.AssertNoError(t, err, "create batch 1")

	err = env.client.CreateBatch(ctx, database.CreateBatchParams{
		ID: "ph-batch-2", Origin: itypes.Batch.Origin.CLI, Status: itypes.Batch.Status.Queued,
	})
	testutil.AssertNoError(t, err, "create batch 2")

	if _, leaseErr := env.client.TryInsertBatchOwner(ctx, database.TryInsertBatchOwnerParams{
		BatchID: "ph-batch-1", OwnerID: "ph-owner", Pid: 1,
	}); leaseErr != nil {
		t.Fatalf("insert lease: %v", leaseErr)
	}

	task1ID, err := env.client.CreateTask(ctx, database.CreateTaskParams{
		TaskID: "ph-completed", TaskType: "consume", Status: "pending",
		BatchID: sql.NullString{String: "ph-batch-1", Valid: true},
	})
	testutil.AssertNoError(t, err, "create completed task")
	_, ctErr := env.client.ClaimTask(ctx, task1ID)
	testutil.AssertNoError(t, ctErr, "claim")
	_, ctErr = env.client.CompleteBlockingTask(ctx, database.CompleteBlockingTaskParams{
		ID: task1ID, Result: nil, OwnerID: "ph-owner",
	})
	testutil.AssertNoError(t, ctErr, "complete")

	task2ID, err := env.client.CreateTask(ctx, database.CreateTaskParams{
		TaskID: "ph-failed", TaskType: "consume", Status: "pending",
		BatchID: sql.NullString{String: "ph-batch-1", Valid: true},
	})
	testutil.AssertNoError(t, err, "create failed task")
	_, ctErr = env.client.ClaimTask(ctx, task2ID)
	testutil.AssertNoError(t, ctErr, "claim failed task")
	_, ctErr = env.client.FailBlockingTask(ctx, database.FailBlockingTaskParams{
		ID: task2ID, Error: sql.NullString{String: "err", Valid: true}, OwnerID: "ph-owner",
	})
	testutil.AssertNoError(t, ctErr, "fail")

	_, err = env.client.CreateTask(ctx, database.CreateTaskParams{
		TaskID: "ph-pending", TaskType: "consume", Status: "pending",
		BatchID: sql.NullString{String: "ph-batch-2", Valid: true},
	})
	testutil.AssertNoError(t, err, "create pending task")

	w := rec()
	h.GetDashboard(w, req(t, "GET", "/api/v1/dashboard", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "dashboard status")

	var resp DashboardResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode dashboard: %v", err)
	}

	if resp.ProcessingHealth == nil {
		t.Fatal("expected processing_health in dashboard response")
	}

	if resp.ProcessingHealth.CompletedLast7d != 1 {
		t.Fatalf("expected completed_last_7d 1, got %d", resp.ProcessingHealth.CompletedLast7d)
	}
	if resp.ProcessingHealth.FailedLast7d != 1 {
		t.Fatalf("expected failed_last_7d 1, got %d", resp.ProcessingHealth.FailedLast7d)
	}
	// Bound is intentionally loose: the completed task takes ~0ms locally,
	// but CI runners measure 2-3ms, so a tight upper bound would flake.
	if resp.ProcessingHealth.AvgDurationMs > 5000 {
		t.Fatalf("expected avg_duration_ms <= 5000, got %d", resp.ProcessingHealth.AvgDurationMs)
	}

	if resp.TotalFiles < 1 {
		t.Fatalf("expected total_files >= 1, got %d", resp.TotalFiles)
	}
	if resp.OriginalsSizeBytes <= 0 {
		t.Fatalf("expected originals_size_bytes > 0, got %d", resp.OriginalsSizeBytes)
	}
	if resp.Completed < 1 {
		t.Fatalf("expected completed >= 1, got %d", resp.Completed)
	}
	if resp.Failed < 1 {
		t.Fatalf("expected failed >= 1, got %d", resp.Failed)
	}
	if len(resp.OriginalTypeBreakdown) == 0 {
		t.Fatal("expected non-empty original_type_breakdown")
	}
	if len(resp.StorageTrend) == 0 {
		t.Fatal("expected non-empty storage_trend")
	}
	if resp.TotalPages < 1 {
		t.Fatalf("expected total_pages >= 1, got %d", resp.TotalPages)
	}
	if resp.TotalWords < 1 {
		t.Fatalf("expected total_words >= 1, got %d", resp.TotalWords)
	}
}

func TestSavedSearchEndpoints(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewSavedSearchHandler(env.client.Queries, env.logger)

	t.Run("create", func(t *testing.T) {
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/saved-searches",
			[]byte(`{"name":"my-search","filter":{"query":"test"}}`)))
		testutil.AssertEqual(t, w.Code, http.StatusCreated, "created")
	})

	t.Run("list", func(t *testing.T) {
		w := rec()
		h.List(w, req(t, "GET", "/api/v1/saved-searches", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	})

	t.Run("delete", func(t *testing.T) {
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/saved-searches",
			[]byte(`{"name":"delete-me","filter":{"query":"x"}}`)))
		var created struct{ ID int64 }
		json.NewDecoder(w.Body).Decode(&created)

		w2 := rec()
		r := req(t, "DELETE", fmt.Sprintf("/api/v1/saved-searches/%d", created.ID), nil)
		r.SetPathValue("id", fmt.Sprintf("%d", created.ID))
		h.Delete(w2, r)
		testutil.AssertEqual(t, w2.Code, http.StatusNoContent, "deleted")
	})
}

func TestConcurrentDocumentOps(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	errCh := make(chan error, 10)

	for i := range 5 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			title := fmt.Sprintf("concurrent-%d.pdf", idx)
			// Create with inline doc to avoid checksum conflicts
			docID := fmt.Sprintf("cid-%d", idx)
			types, _ := env.client.ListAllDocumentTypes(ctx)
			dtID := int64(1)
			if len(types) > 0 {
				dtID = types[0].ID
			}
			_, err := env.client.CreateDocument(ctx, database.CreateDocumentParams{
				DocumentID: docID, Title: title,
				Md5Checksum:    fmt.Sprintf("md5-c-%d", idx),
				Sha512Checksum: fmt.Sprintf("sha512-c-%d", idx),
				OriginalType:   "application/pdf", FileSize: 100,
				OriginalPath: "/tmp/" + title, StoragePath: "/tmp/storage/" + title,
				TextContent: sql.NullString{String: "content", Valid: true},
				PageCount:   1, WordCount: 1, CharCount: 7, Language: "eng",
			})
			if err != nil {
				errCh <- fmt.Errorf("create %s: %w", title, err)
				return
			}
			doc, err := env.client.GetDocument(ctx, docID)
			if err != nil {
				errCh <- fmt.Errorf("get %s: %w", title, err)
				return
			}
			_ = dtID
			if doc.Title != title {
				errCh <- fmt.Errorf("title mismatch: %s", doc.Title)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestEnqueueBatchFilesDedup(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()

	cfg := config.DefaultConfig("/tmp/test")
	h := NewConsumeHandler(func() *config.Config { return cfg }, env.logger, env.enqueuer, env.client.Queries, nil)

	t.Run("enqueues new file", func(t *testing.T) {
		tmpDir := t.TempDir()
		filePath := filepath.Join(tmpDir, "new.pdf")
		if err := os.WriteFile(filePath, []byte("unique content"), 0644); err != nil {
			t.Fatal(err)
		}

		spec, err := task.NewBatchSpec(itypes.Batch.Origin.API, "")
		if err != nil {
			t.Fatal(err)
		}

		result, enqueued, err := h.enqueueBatchFiles(ctx, spec, []string{filePath}, "test-req")
		if err != nil {
			t.Fatal(err)
		}
		if result.BatchID == "" {
			t.Fatal("expected a batch")
		}
		if enqueued != 1 {
			t.Fatalf("expected 1 enqueued, got %d", enqueued)
		}
	})

	t.Run("skips file when document with same MD5 exists", func(t *testing.T) {
		tmpDir := t.TempDir()
		filePath := filepath.Join(tmpDir, "dup.pdf")
		content := "duplicate content"
		if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}

		md5hash, err := storage.CalculateMD5(filePath)
		if err != nil {
			t.Fatal(err)
		}

		docID := uuid.New().String()
		if _, err := h.queries.CreateDocument(ctx, database.CreateDocumentParams{
			DocumentID:     docID,
			Title:          "existing-doc.pdf",
			Md5Checksum:    md5hash,
			Sha512Checksum: "fake-sha512",
			OriginalType:   "application/pdf",
			FileSize:       100,
			OriginalPath:   "/tmp/orig.pdf",
			StoragePath:    "/tmp/storage.pdf",
			TextContent:    sql.NullString{String: "test", Valid: true},
			PageCount:      1,
			WordCount:      1,
			CharCount:      4,
		}); err != nil {
			t.Fatal(err)
		}

		spec, err := task.NewBatchSpec(itypes.Batch.Origin.API, "")
		if err != nil {
			t.Fatal(err)
		}

		result, enqueued, err := h.enqueueBatchFiles(ctx, spec, []string{filePath}, "test-req")
		if err != nil {
			t.Fatal(err)
		}
		if result.BatchID != "" {
			t.Fatalf("expected no batch when every file is skipped, got %s", result.BatchID)
		}
		if enqueued != 0 {
			t.Fatalf("expected 0 enqueued (skipped), got %d", enqueued)
		}
	})
}

func newUserHandler(env *handlerTestEnv) *UserHandler {
	return NewUserHandler(env.services, env.logger)
}

func TestUserCrud(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newUserHandler(env)

	// Seed a user via the handler so subsequent tests reference an existing user.
	var createdID int64
	var bobID int64

	t.Run("create user", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "alice", Password: "Password123!",
		})
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/users", body))
		testutil.AssertEqual(t, w.Code, http.StatusCreated, "status")

		var resp UserResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Username, "alice", "username")
		testutil.AssertEqual(t, resp.Role, "viewer", "default role")
		if resp.ID == 0 {
			t.Fatal("expected non-zero user id")
		}
		if resp.CreatedAt == "" {
			t.Fatal("expected created_at to be set")
		}
		if resp.HasAPIKey {
			t.Fatal("expected has_api_key to be false for new user")
		}
		createdID = resp.ID
	})

	t.Run("create duplicate username", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "alice", Password: "Password123!",
		})
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/users", body))
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "409 on duplicate")
	})

	t.Run("create empty username rejected", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "", Password: "password123",
		})
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/users", body))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "400 on empty username")
	})

	t.Run("create empty password rejected", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "bob", Password: "",
		})
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/users", body))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "400 on empty password")
	})

	t.Run("create short password rejected", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "bob", Password: "abc",
		})
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/users", body))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "400 on short password")
	})

	t.Run("get user", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/users/1", nil)
		r.SetPathValue("id", "1")
		h.Get(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp UserResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.ID, createdID, "id")
		testutil.AssertEqual(t, resp.Username, "alice", "username")
		// Ensure password_hash and api_key_hash are NOT leaked
		if raw, err := json.Marshal(resp); err == nil {
			if strings.Contains(string(raw), "password_hash") || strings.Contains(string(raw), "api_key_hash") {
				t.Fatal("response leaked password_hash or api_key_hash")
			}
		}
	})

	t.Run("get non-existent user", func(t *testing.T) {
		w := rec()
		r := req(t, "GET", "/api/v1/users/9999", nil)
		r.SetPathValue("id", "9999")
		h.Get(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "404 on missing user")
	})

	t.Run("list users", func(t *testing.T) {
		w := rec()
		h.List(w, req(t, "GET", "/api/v1/users?limit=10", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp UserListResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if len(resp.Users) == 0 {
			t.Fatal("expected at least 1 user")
		}
		if resp.Total < 1 {
			t.Fatalf("expected total >= 1, got %d", resp.Total)
		}
	})

	t.Run("update username", func(t *testing.T) {
		body, _ := json.Marshal(UpdateUserRequest{
			Username: "alicia",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/users/1", body)
		r.SetPathValue("id", "1")
		h.Update(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp UserResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Username, "alicia", "updated username")
		testutil.AssertEqual(t, resp.Role, "viewer", "role unchanged")
	})

	t.Run("update user role", func(t *testing.T) {
		body, _ := json.Marshal(UpdateUserRequest{
			Username: "alicia",
			Role:     "editor",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/users/1", body)
		r.SetPathValue("id", "1")
		h.Update(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp UserResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Username, "alicia", "username")
		testutil.AssertEqual(t, resp.Role, "editor", "updated role")
	})

	t.Run("update with invalid role rejected", func(t *testing.T) {
		body, _ := json.Marshal(UpdateUserRequest{
			Username: "alicia",
			Role:     "superadmin",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/users/1", body)
		r.SetPathValue("id", "1")
		h.Update(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "400 on invalid role")
	})

	t.Run("update non-existent user", func(t *testing.T) {
		body, _ := json.Marshal(UpdateUserRequest{
			Username: "ghost",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/users/9999", body)
		r.SetPathValue("id", "9999")
		h.Update(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "404 on missing user")
	})

	t.Run("update to duplicate username", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "bob", Password: "Password123!",
		})
		w := rec()
		h.Create(w, req(t, "POST", "/api/v1/users", body))
		testutil.AssertEqual(t, w.Code, http.StatusCreated, "create bob")
		var bobResp UserResponse
		json.NewDecoder(w.Body).Decode(&bobResp)
		bobID = bobResp.ID

		body2, _ := json.Marshal(UpdateUserRequest{
			Username: "bob",
		})
		w2 := rec()
		r := req(t, "PUT", fmt.Sprintf("/api/v1/users/%d", createdID), body2)
		r.SetPathValue("id", fmt.Sprintf("%d", createdID))
		h.Update(w2, r)
		testutil.AssertEqual(t, w2.Code, http.StatusConflict, "409 on duplicate username")
	})

	t.Run("delete user", func(t *testing.T) {
		bobIDStr := fmt.Sprintf("%d", bobID)
		w := rec()
		r := req(t, "DELETE", "/api/v1/users/"+bobIDStr, nil)
		r.SetPathValue("id", bobIDStr)
		h.Delete(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "204 on delete")

		w2 := rec()
		r2 := req(t, "GET", "/api/v1/users/"+bobIDStr, nil)
		r2.SetPathValue("id", bobIDStr)
		h.Get(w2, r2)
		testutil.AssertEqual(t, w2.Code, http.StatusNotFound, "404 after delete")
	})

	t.Run("delete non-existent user", func(t *testing.T) {
		w := rec()
		r := req(t, "DELETE", "/api/v1/users/9999", nil)
		r.SetPathValue("id", "9999")
		h.Delete(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "404 on missing delete")
	})
}

func newTestConfigHandler(cfg *config.Config, client *database.Client, logger *log.Logger, enqueuer *task.Enqueuer) *ConfigHandler {
	var ptr atomic.Pointer[config.Config]
	if cfg != nil {
		ptr.Store(cfg)
	}
	getConfig := func() *config.Config { return ptr.Load() }
	onConfigSet := func(c *config.Config) { ptr.Store(c) }
	return NewConfigHandler(getConfig, onConfigSet, client, logger, enqueuer, nil)
}

func TestConfigHandlerCreateAdminUser(t *testing.T) {
	env := newHandlerTestEnv(t)
	cfg := config.DefaultConfig("/tmp/test")
	h := newTestConfigHandler(cfg, env.client, env.logger, nil)
	h.SetServices(env.client, nil)

	t.Run("create admin user", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "admin-wizard", Password: "Password123!",
		})
		w := rec()
		h.CreateAdminUser(w, req(t, "POST", "/wizard/admin-user", body))
		testutil.AssertEqual(t, w.Code, http.StatusCreated, "status")

		var resp UserResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Username, "admin-wizard", "username")
		testutil.AssertEqual(t, resp.Role, "admin", "role")
		if resp.CreatedAt == "" {
			t.Fatal("expected created_at to be set")
		}
	})

	t.Run("duplicate username returns conflict", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "admin-wizard", Password: "Password123!",
		})
		w := rec()
		h.CreateAdminUser(w, req(t, "POST", "/wizard/admin-user", body))
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "409 on duplicate")

		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		if resp["error"] != "username already exists" {
			t.Fatalf("expected 'username already exists', got %q", resp["error"])
		}
	})

	t.Run("empty username rejected", func(t *testing.T) {
		body, _ := json.Marshal(CreateUserRequest{
			Username: "", Password: "Password123!",
		})
		w := rec()
		h.CreateAdminUser(w, req(t, "POST", "/wizard/admin-user", body))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "400 on empty username")
	})

	t.Run("nil services returns 400", func(t *testing.T) {
		h2 := newTestConfigHandler(cfg, env.client, env.logger, nil)
		body, _ := json.Marshal(CreateUserRequest{
			Username: "test", Password: "Password123!",
		})
		w := rec()
		h2.CreateAdminUser(w, req(t, "POST", "/wizard/admin-user", body))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "400 when services nil")
	})
}

func TestConfigHandlerGetConfig(t *testing.T) {
	env := newHandlerTestEnv(t)

	t.Run("nil config returns default", func(t *testing.T) {
		h := newTestConfigHandler(nil, env.client, env.logger, nil)
		w := rec()
		h.GetConfig(w, req(t, "GET", "/wizard/config", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ConfigResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Server.Host, "0.0.0.0", "default host")
		testutil.AssertEqual(t, resp.Server.AuthEnabled, true, "default auth_enabled")
	})

	t.Run("stored config is returned", func(t *testing.T) {
		stored := config.DefaultConfig("/tmp/test-config")
		stored.Srv.Port = 9999
		stored.Srv.AuthEnabled = false
		stored.Storage.ConsumptionDir = "/custom/inbox"
		stored.Storage.StorageDir = "/custom/storage"
		stored.Db.Host = "10.0.0.1"
		stored.Db.Port = 5433
		h := newTestConfigHandler(stored, env.client, env.logger, nil)
		w := rec()
		h.GetConfig(w, req(t, "GET", "/wizard/config", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ConfigResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Server.Port, 9999, "stored port")
		testutil.AssertEqual(t, resp.Server.AuthEnabled, false, "stored auth_enabled")
		testutil.AssertEqual(t, resp.Storage.ConsumptionDir, "/custom/inbox", "storage consumption_dir")
		testutil.AssertEqual(t, resp.Storage.StorageDir, "/custom/storage", "storage storage_dir")
		testutil.AssertEqual(t, resp.Database.Host, "10.0.0.1", "database host")
		testutil.AssertEqual(t, resp.Database.Port, 5433, "database port")
	})

	t.Run("setservices then getconfig", func(t *testing.T) {
		var ptr atomic.Pointer[config.Config]
		getConfig := func() *config.Config { return ptr.Load() }
		onConfigSet := func(c *config.Config) { ptr.Store(c) }
		h := NewConfigHandler(getConfig, onConfigSet, env.client, env.logger, nil, nil)
		bootstrapped := config.DefaultConfig("/tmp/boot")
		bootstrapped.Srv.Port = 7777
		onConfigSet(bootstrapped)
		h.SetServices(env.client, nil)

		w := rec()
		h.GetConfig(w, req(t, "GET", "/wizard/config", nil))
		var resp ConfigResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Server.Port, 7777, "bootstrapped port")
		testutil.AssertEqual(t, resp.Server.AuthEnabled, true, "auth_enabled from default")
	})
}

func TestConfigHandlerConfigStatus(t *testing.T) {
	env := newHandlerTestEnv(t)

	t.Run("nil config reports not configured", func(t *testing.T) {
		h := newTestConfigHandler(nil, env.client, env.logger, nil)
		w := rec()
		h.ConfigStatus(w, req(t, "GET", "/wizard/config/status", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ConfigStatusResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Configured, false, "not configured when nil")
	})
}

func TestBatchDeleteDocumentsMaxLimit(t *testing.T) {
	cfg := config.DefaultConfig("/tmp/test")
	cfg.Srv.MaxBatchDelete = 2

	env := newHandlerTestEnv(t)
	h := NewDocumentHandler(env.client, env.logger, env.engine, env.services, env.tagSvc, func() *config.Config { return cfg })

	body, _ := json.Marshal(BatchDeleteRequest{
		DocumentIDs: []string{"a", "b", "c"},
	})
	w := rec()
	h.BatchDeleteDocuments(w, req(t, "POST", "/api/v1/documents/batch-delete", body))
	testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "too many docs")

	var resp map[string]string
	json.NewDecoder(w.Body).Decode(&resp)
	if !strings.Contains(resp["error"], "too many") {
		t.Fatalf("expected 'too many' error, got: %s", resp["error"])
	}
}

// seedDocType inserts a custom document type and returns its assigned id.
// Seeded data only contains `undetermined` (id=1) so every test needs its own
// non-1 type to verify the handler actually changes `document_type_id`.
func seedDocType(t *testing.T, env *handlerTestEnv, name string) int64 {
	t.Helper()
	var id int64
	err := env.client.DB().QueryRowContext(
		context.Background(),
		`INSERT INTO document_type (name, description) VALUES ($1, '') RETURNING id`,
		name,
	).Scan(&id)
	testutil.AssertNoError(t, err, "seed doc type")
	return id
}

// createDocWith varied checksums avoids the sha512 UNIQUE collision built into
// `database.CreateTestDocument` (it always uses the same hardcoded pair).
func createDocWith(t *testing.T, env *handlerTestEnv, idSuffix, title string) string {
	t.Helper()
	docID := idSuffix + "-" + uuid.NewString()
	_, err := env.client.CreateDocument(context.Background(), database.CreateDocumentParams{
		DocumentID:     docID,
		Title:          title,
		Md5Checksum:    "m-" + idSuffix,
		Sha512Checksum: "s-" + idSuffix,
		OriginalType:   "application/pdf",
		FileSize:       1024,
		OriginalPath:   "/tmp/orig.pdf",
		StoragePath:    "/tmp/storage.pdf",
		TextContent:    sql.NullString{String: "test", Valid: true},
		PageCount:      1,
		WordCount:      1,
		CharCount:      4,
		Language:       "eng",
	})
	testutil.AssertNoError(t, err, "create doc "+idSuffix)
	return docID
}

func TestBatchSetDocumentType(t *testing.T) {
	ctx := context.Background()

	t.Run("happy path updates both docs and bumps modified_at", func(t *testing.T) {
		env := newHandlerTestEnv(t)
		h := newDocHandler(env)
		dID1 := docUUID(t, env.client.Queries, "type-a.pdf")
		dID2 := createDocWith(t, env, "b", "type-b.pdf")
		newType := seedDocType(t, env, "invoice")

		before, err := env.client.GetDocument(ctx, dID1)
		testutil.AssertNoError(t, err, "get before")

		body, _ := json.Marshal(BatchDocumentTypeRequest{
			DocumentIDs:    []string{dID1, dID2},
			DocumentTypeID: newType,
		})
		w := rec()
		h.BatchSetDocumentType(w, req(t, "POST", "/api/v1/documents/batch-type", body))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp BatchDocumentTypeResult
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Updated, 2, "updated count")
		testutil.AssertEqual(t, len(resp.Failed), 0, "no failures")

		doc1, _ := env.client.GetDocument(ctx, dID1)
		doc2, _ := env.client.GetDocument(ctx, dID2)
		testutil.AssertEqual(t, doc1.DocumentTypeID, newType, "doc1 type")
		testutil.AssertEqual(t, doc2.DocumentTypeID, newType, "doc2 type")
		bumped := !doc1.ModifiedAt.Time.Before(before.ModifiedAt.Time)
		testutil.AssertEqual(t, bumped, true, "modified_at not before")
	})

	t.Run("soft-deleted doc is reported not found, not silently modified", func(t *testing.T) {
		env := newHandlerTestEnv(t)
		h := newDocHandler(env)
		dAlive := docUUID(t, env.client.Queries, "alive.pdf")
		dGone := createDocWith(t, env, "g", "gone.pdf")
		newType := seedDocType(t, env, "receipt")

		err := env.client.SoftDeleteDocument(ctx, database.SoftDeleteDocumentParams{
			DocumentID:   dGone,
			OriginalPath: "/tmp/orig.pdf",
			StoragePath:  "/tmp/storage.pdf",
		})
		testutil.AssertNoError(t, err, "soft delete")

		body, _ := json.Marshal(BatchDocumentTypeRequest{
			DocumentIDs:    []string{dAlive, dGone},
			DocumentTypeID: newType,
		})
		w := rec()
		h.BatchSetDocumentType(w, req(t, "POST", "/api/v1/documents/batch-type", body))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "partial success stays 200")

		var resp BatchDocumentTypeResult
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Updated, 1, "only alive doc updated")
		testutil.AssertEqual(t, len(resp.Failed), 1, "soft-deleted reported")
		testutil.AssertEqual(t, resp.Failed[0].ID, dGone, "failed id")
		testutil.AssertEqual(t, resp.Failed[0].Error, "not found", "failed error")

		alive, _ := env.client.GetDocument(ctx, dAlive)
		testutil.AssertEqual(t, alive.DocumentTypeID, newType, "alive doc type changed")
	})

	t.Run("invalid type id rejected before any doc is modified", func(t *testing.T) {
		env := newHandlerTestEnv(t)
		h := newDocHandler(env)
		dID := docUUID(t, env.client.Queries, "guarded.pdf")
		const originalType = int64(1) // seeded undetermined, left untouched on rejection

		cases := []struct {
			name     string
			typeID   int64
			wantCode int
		}{
			{"type id 0", 0, http.StatusBadRequest},
			{"type id -1", -1, http.StatusBadRequest},
			{"non-existent type id", 999_999, http.StatusNotFound},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body, _ := json.Marshal(BatchDocumentTypeRequest{
					DocumentIDs:    []string{dID},
					DocumentTypeID: tc.typeID,
				})
				w := rec()
				h.BatchSetDocumentType(w, req(t, "POST", "/api/v1/documents/batch-type", body))
				testutil.AssertEqual(t, w.Code, tc.wantCode, "status")

				doc, _ := env.client.GetDocument(ctx, dID)
				testutil.AssertEqual(t, doc.DocumentTypeID, originalType, "doc not modified")
			})
		}
	})
}

func TestProcessingHealthMissingTools(t *testing.T) {
	env := newHandlerTestEnv(t)

	cfg := config.DefaultConfig("/tmp/test")
	cfg.Consumer.OCR.Engine = "ocrmypdf"
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return cfg }, env.tagSvc, nil)

	ctx := context.Background()
	err := env.client.CreateBatch(ctx, database.CreateBatchParams{ID: "mh-batch", Origin: itypes.Batch.Origin.CLI, Status: itypes.Batch.Status.Queued})
	testutil.AssertNoError(t, err, "create batch")

	ph, err := h.buildProcessingHealth(ctx)
	testutil.AssertNoError(t, err, "build health")

	if ph.MissingTools == 0 {
		t.Fatal("expected missing_tools > 0 when ocrmypdf is not installed")
	}
}

func newAuthHandler(env *handlerTestEnv) *AuthHandler {
	return NewAuthHandler(env.userSvc, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)
}

func TestAuthLogin(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newAuthHandler(env)

	// Ensure at least one user exists for login testing.
	ctx := context.Background()
	_, err := env.userSvc.Create(ctx, "logintest", "ValidPassword123!", "viewer")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("valid credentials return token", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{
			"username": "logintest", "password": "ValidPassword123!",
		})
		w := rec()
		h.Login(w, req(t, "POST", "/api/v1/auth/login", body))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp struct {
			Token string         `json:"token"`
			User  map[string]any `json:"user"`
		}
		json.NewDecoder(w.Body).Decode(&resp)
		if resp.Token == "" {
			t.Fatal("expected non-empty token")
		}
		if resp.User == nil {
			t.Fatal("expected user object")
		}
		if resp.User["username"] != "logintest" {
			t.Fatalf("expected username 'logintest', got %v", resp.User["username"])
		}
		if resp.User["role"] != "viewer" {
			t.Fatalf("expected role 'viewer', got %v", resp.User["role"])
		}

		cookies := w.Result().Cookies()
		var edubCookie *http.Cookie
		for _, c := range cookies {
			if c.Name == "edub_token" {
				edubCookie = c
				break
			}
		}
		if edubCookie == nil {
			t.Fatal("expected edub_token cookie in response")
		}
		if edubCookie.Value == "" {
			t.Fatal("expected non-empty cookie value")
		}
		if !edubCookie.HttpOnly {
			t.Fatal("expected HttpOnly cookie")
		}
		if edubCookie.MaxAge != 86400 {
			t.Fatalf("expected MaxAge 86400, got %d", edubCookie.MaxAge)
		}
		if edubCookie.SameSite != http.SameSiteLaxMode {
			t.Fatalf("expected SameSite=Lax, got %v", edubCookie.SameSite)
		}
		if edubCookie.Path != "/" {
			t.Fatalf("expected Path=/, got %q", edubCookie.Path)
		}
	})

	t.Run("wrong password returns 401", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{
			"username": "logintest", "password": "WrongPassword1!",
		})
		w := rec()
		h.Login(w, req(t, "POST", "/api/v1/auth/login", body))
		testutil.AssertEqual(t, w.Code, http.StatusUnauthorized, "status")
	})

	t.Run("non-existent user returns 401", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{
			"username": "nonexistent", "password": "SomePassword1!",
		})
		w := rec()
		h.Login(w, req(t, "POST", "/api/v1/auth/login", body))
		testutil.AssertEqual(t, w.Code, http.StatusUnauthorized, "status")
	})

	t.Run("empty request body returns 400", func(t *testing.T) {
		w := rec()
		h.Login(w, req(t, "POST", "/api/v1/auth/login", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})

	t.Run("token contains valid claims", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{
			"username": "logintest", "password": "ValidPassword123!",
		})
		w := rec()
		h.Login(w, req(t, "POST", "/api/v1/auth/login", body))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp loginResponse
		json.NewDecoder(w.Body).Decode(&resp)
		claims, err := auth.ValidateToken(resp.Token, config.DefaultConfig("/tmp/test").Srv.SessionSecret)
		if err != nil {
			t.Fatalf("ValidateToken: %v", err)
		}
		if claims.UserID == 0 {
			t.Error("expected non-zero user ID in token claims")
		}
		if claims.Username != "logintest" {
			t.Errorf("expected username 'logintest' in claims, got %q", claims.Username)
		}
	})

	t.Run("empty username returns 401", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{
			"username": "", "password": "ValidPassword123!",
		})
		w := rec()
		h.Login(w, req(t, "POST", "/api/v1/auth/login", body))
		testutil.AssertEqual(t, w.Code, http.StatusUnauthorized, "status")
	})

	t.Run("empty password returns 401", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{
			"username": "logintest", "password": "",
		})
		w := rec()
		h.Login(w, req(t, "POST", "/api/v1/auth/login", body))
		testutil.AssertEqual(t, w.Code, http.StatusUnauthorized, "status")
	})
}

func TestSanitizeConfigStrings(t *testing.T) {
	t.Run("prompt_template is preserved", func(t *testing.T) {
		input := map[string]any{
			"prompt_template": "Analyze <article> text",
			"engine":          "test",
		}
		sanitizeConfigStrings(input)
		if input["prompt_template"] != "Analyze <article> text" {
			t.Errorf("prompt_template = %q, want %q", input["prompt_template"], "Analyze <article> text")
		}
	})

	t.Run("other strings are sanitized", func(t *testing.T) {
		input := map[string]any{
			"engine": "test <b>value</b>",
		}
		sanitizeConfigStrings(input)
		if input["engine"] != "test value" {
			t.Errorf("engine = %q, want %q", input["engine"], "test value")
		}
	})
}

func TestAuthLogout(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newAuthHandler(env)

	w := rec()
	h.Logout(w, req(t, "POST", "/api/v1/auth/logout", nil))
	testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")

	cookies := w.Result().Cookies()
	var edubCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == "edub_token" {
			edubCookie = c
			break
		}
	}
	if edubCookie == nil {
		t.Fatal("expected edub_token cookie to clear in response")
	}
	if edubCookie.Value != "" {
		t.Fatalf("expected empty cookie value, got %q", edubCookie.Value)
	}
	if edubCookie.MaxAge != 0 {
		t.Fatalf("expected MaxAge 0, got %d", edubCookie.MaxAge)
	}
	if !edubCookie.HttpOnly {
		t.Fatal("expected HttpOnly on cleared cookie")
	}
	if edubCookie.Path != "/" {
		t.Fatalf("expected Path=/, got %q", edubCookie.Path)
	}
}

func TestAuthMeHandler(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newAuthHandler(env)

	ctx := context.Background()
	user, err := env.userSvc.Create(ctx, "meuser", "Password123!", "editor")
	testutil.AssertNoError(t, err, "create user")

	t.Run("returns current user profile", func(t *testing.T) {
		r := req(t, "GET", "/api/v1/me", nil)
		r = r.WithContext(context.WithValue(r.Context(), auth.UserIDKey, user.ID))
		w := rec()
		h.MeHandler(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp UserResponse
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp.Username, "meuser", "username")
		testutil.AssertEqual(t, resp.Role, "editor", "role")
	})

	t.Run("missing user id returns 401", func(t *testing.T) {
		r := req(t, "GET", "/api/v1/me", nil)
		w := rec()
		h.MeHandler(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusUnauthorized, "status")
	})

	t.Run("non-existent user returns 404", func(t *testing.T) {
		r := req(t, "GET", "/api/v1/me", nil)
		r = r.WithContext(context.WithValue(r.Context(), auth.UserIDKey, int64(9999)))
		w := rec()
		h.MeHandler(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "status")
	})
}

func TestErrorHelpers(t *testing.T) {
	env := newHandlerTestEnv(t)

	t.Run("sql no rows -> logs error", func(t *testing.T) {
		w := rec()
		writeServiceError(w, env.logger, "", "get", sql.ErrNoRows)
		// errs.FromDB may return 500 for generic errors, so just verify we get a response
		if w.Code != http.StatusNotFound && w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 404 or 500, got %d", w.Code)
		}
	})

	t.Run("generic error -> 500", func(t *testing.T) {
		w := rec()
		writeServiceError(w, env.logger, "", "do", fmt.Errorf("boom"))
		testutil.AssertEqual(t, w.Code, http.StatusInternalServerError, "500")
	})
}

func TestWriteServiceErrorReqID(t *testing.T) {
	logged := func(reqID string) string {
		var buf bytes.Buffer
		w := rec()
		writeServiceError(w, log.NewLoggerWithWriter(&buf), reqID, "do", fmt.Errorf("boom"))
		testutil.AssertEqual(t, w.Code, http.StatusInternalServerError, "status")
		return buf.String()
	}

	reqID := "req-42"
	if out := logged(reqID); !strings.Contains(out, "REQID=req-42 do: boom") {
		t.Errorf("expected the id in the log line, got:\n%s", out)
	}

	out := logged("")
	if strings.Contains(out, "REQID") {
		t.Errorf("expected no id prefix for an empty reqID, got:\n%s", out)
	}
	if !strings.Contains(out, ": do: boom") {
		t.Errorf("expected the message logged without an id, got:\n%s", out)
	}
}

func reqWithAuth(t *testing.T, method, path string, body []byte, userID int64) *http.Request {
	r := req(t, method, path, body)
	r = r.WithContext(context.WithValue(r.Context(), auth.UserIDKey, userID))
	return r
}

func TestAPIKeyHandler(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewAPIKeyHandler(env.userSvc, env.logger)

	ctx := context.Background()
	user, err := env.userSvc.Create(ctx, "keyuser", "Password123!", "viewer")
	testutil.AssertNoError(t, err, "create user")

	t.Run("generate key", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "POST", "/api/v1/users/1/api-key", nil, user.ID)
		r.SetPathValue("id", fmt.Sprintf("%d", user.ID))
		h.GenerateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusCreated, "status")

		var resp CreateAPIKeyResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.HasPrefix(resp.APIKey, "ek_") {
			t.Fatalf("expected api_key to start with ek_, got %q", resp.APIKey)
		}
		if resp.Prefix == "" {
			t.Fatal("expected prefix to be set")
		}
	})

	t.Run("get key status after generate", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "GET", "/api/v1/users/1/api-key", nil, user.ID)
		r.SetPathValue("id", fmt.Sprintf("%d", user.ID))
		h.GetKeyStatus(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp APIKeyStatusResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if !resp.HasAPIKey {
			t.Fatal("expected has_api_key to be true")
		}
		if resp.APIKeyPrefix == nil {
			t.Fatal("expected api_key_prefix to be set")
		}
		if resp.APIKeyCreatedAt == nil {
			t.Fatal("expected api_key_created_at to be set")
		}
	})

	t.Run("get key status wire format", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "GET", "/api/v1/users/1/api-key", nil, user.ID)
		r.SetPathValue("id", fmt.Sprintf("%d", user.ID))
		h.GetKeyStatus(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var body map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if _, ok := body["has_api_key"]; !ok {
			t.Fatal(`expected wire key "has_api_key"`)
		}
		if _, ok := body["has_key"]; ok {
			t.Fatal(`unexpected wire key "has_key"`)
		}
		if _, ok := body["api_key_prefix"]; !ok {
			t.Fatal(`expected wire key "api_key_prefix"`)
		}
	})

	t.Run("rotate key", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "PUT", "/api/v1/users/1/api-key", nil, user.ID)
		r.SetPathValue("id", fmt.Sprintf("%d", user.ID))
		h.RotateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp CreateAPIKeyResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.HasPrefix(resp.APIKey, "ek_") {
			t.Fatalf("expected rotated api_key to start with ek_, got %q", resp.APIKey)
		}
	})

	t.Run("revoke key", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "DELETE", "/api/v1/users/1/api-key", nil, user.ID)
		r.SetPathValue("id", fmt.Sprintf("%d", user.ID))
		h.RevokeKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")
	})

	t.Run("get key status after revoke", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "GET", "/api/v1/users/1/api-key", nil, user.ID)
		r.SetPathValue("id", fmt.Sprintf("%d", user.ID))
		h.GetKeyStatus(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp APIKeyStatusResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if resp.HasAPIKey {
			t.Fatal("expected has_api_key to be false after revoke")
		}
	})

	t.Run("generate for non-existent user", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "POST", "/api/v1/users/9999/api-key", nil, 9999)
		r.SetPathValue("id", "9999")
		h.GenerateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "status")
	})

	t.Run("rejects invalid id", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/users/abc/api-key", nil)
		r = r.WithContext(context.WithValue(r.Context(), auth.UserIDKey, int64(0)))
		r.SetPathValue("id", "abc")
		h.GenerateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})

	t.Run("forbidden for other user", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "POST", "/api/v1/users/1/api-key", nil, 999)
		r.SetPathValue("id", fmt.Sprintf("%d", user.ID))
		h.GenerateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusForbidden, "status")
	})
}

func TestMeAPIKeyHandler(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewAPIKeyHandler(env.userSvc, env.logger)

	ctx := context.Background()
	user, err := env.userSvc.Create(ctx, "mekeyuser", "Password123!", "viewer")
	testutil.AssertNoError(t, err, "create user")

	t.Run("me generate key", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "POST", "/api/v1/me/api-key", nil, user.ID)
		h.MeGenerateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusCreated, "status")

		var resp CreateAPIKeyResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.HasPrefix(resp.APIKey, "ek_") {
			t.Fatalf("expected api_key to start with ek_, got %q", resp.APIKey)
		}
	})

	t.Run("me get key status", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "GET", "/api/v1/me/api-key", nil, user.ID)
		h.MeGetKeyStatus(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp APIKeyStatusResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if !resp.HasAPIKey {
			t.Fatal("expected has_api_key to be true")
		}
	})

	t.Run("me get key status wire format", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "GET", "/api/v1/me/api-key", nil, user.ID)
		h.MeGetKeyStatus(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var body map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if _, ok := body["has_api_key"]; !ok {
			t.Fatal(`expected wire key "has_api_key"`)
		}
		if _, ok := body["has_key"]; ok {
			t.Fatal(`unexpected wire key "has_key"`)
		}
		if _, ok := body["api_key_prefix"]; !ok {
			t.Fatal(`expected wire key "api_key_prefix"`)
		}
	})

	t.Run("me rotate key", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "PUT", "/api/v1/me/api-key", nil, user.ID)
		h.MeRotateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp CreateAPIKeyResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if !strings.HasPrefix(resp.APIKey, "ek_") {
			t.Fatalf("expected api_key to start with ek_, got %q", resp.APIKey)
		}
	})

	t.Run("me revoke key", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "DELETE", "/api/v1/me/api-key", nil, user.ID)
		h.MeRevokeKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")
	})

	t.Run("me get key status after revoke", func(t *testing.T) {
		w := rec()
		r := reqWithAuth(t, "GET", "/api/v1/me/api-key", nil, user.ID)
		h.MeGetKeyStatus(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp APIKeyStatusResponse
		json.NewDecoder(w.Body).Decode(&resp)
		if resp.HasAPIKey {
			t.Fatal("expected has_api_key to be false after revoke")
		}
	})

	t.Run("me handlers unauthorized", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/me/api-key", nil)
		h.MeGenerateKey(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusUnauthorized, "status")
	})
}

func TestDocumentReEnrich(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	dID := docUUID(t, env.client.Queries, "reenrich-test.pdf")

	t.Run("success", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/documents/"+dID+"/reenrich", nil)
		r.SetPathValue("id", dID)
		h.ReEnrich(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")

		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		if resp["batch_id"] == nil || resp["batch_id"] == "" {
			t.Fatal("expected non-empty batch_id")
		}
		links, ok := resp["_links"].(map[string]any)
		if !ok {
			t.Fatal("expected _links object")
		}
		tasksLink := links["tasks"]
		link, ok := tasksLink.(string)
		if tasksLink == nil || !ok || !strings.HasPrefix(link, "/api/v1/tasks?batch=") {
			t.Fatalf("expected tasks link prefix, got %v", tasksLink)
		}
	})

	t.Run("not found", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/documents/no-such-id/reenrich", nil)
		r.SetPathValue("id", "no-such-id")
		h.ReEnrich(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "not found")
	})
}

func TestDocumentRegenerateThumbnail(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	dID := docUUID(t, env.client.Queries, "regen-thumbnail-test.pdf")

	t.Run("success", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/documents/"+dID+"/thumbnail", nil)
		r.SetPathValue("id", dID)
		h.RegenerateThumbnail(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")

		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		if resp["batch_id"] == nil || resp["batch_id"] == "" {
			t.Fatal("expected non-empty batch_id")
		}
		links, ok := resp["_links"].(map[string]any)
		if !ok {
			t.Fatal("expected _links object")
		}
		tasksLink := links["tasks"]
		link, ok := tasksLink.(string)
		if tasksLink == nil || !ok || !strings.HasPrefix(link, "/api/v1/tasks?batch=") {
			t.Fatalf("expected tasks link prefix, got %v", tasksLink)
		}
	})

	t.Run("not found", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/documents/no-such-id/thumbnail", nil)
		r.SetPathValue("id", "no-such-id")
		h.RegenerateThumbnail(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "not found")
	})

	t.Run("conflict when a thumbnail task is already queued", func(t *testing.T) {
		dConflict := createDocWith(t, env, "regen-conflict", "regen-thumbnail-conflict.pdf")
		payload, _ := json.Marshal(map[string]any{"document_id": dConflict})
		_, err := env.client.Queries.CreateTask(context.Background(), database.CreateTaskParams{
			TaskID:   "pre-existing-regen-thumb",
			TaskType: itypes.Task.Type.ThumbBackfill,
			Status:   itypes.Task.Status.Pending,
			Payload:  (*json.RawMessage)(&payload),
			DedupKey: sql.NullString{String: "thumbnail:doc:" + dConflict, Valid: true},
		})
		testutil.AssertNoError(t, err, "seed pending thumbnail task")

		w := rec()
		r := req(t, "POST", "/api/v1/documents/"+dConflict+"/thumbnail", nil)
		r.SetPathValue("id", dConflict)
		h.RegenerateThumbnail(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")

		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp["error"], "conflict", "conflict body")
	})
}

// disableAssetDownloads keeps a handler test offline: the real helpers would download multi-GB models into
// the test's temp config directory.
func disableAssetDownloads(h *ConfigHandler) *ConfigHandler {
	h.downloadTessdata = func(context.Context, *config.Config, string) error { return nil }
	h.downloadHugot = func(context.Context, *config.Config) error { return nil }
	return h
}

func TestPutConfig(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()

	setup := func(t *testing.T) (*ConfigHandler, string) {
		t.Helper()
		configDir := t.TempDir()
		oldStorage := filepath.Join(configDir, "storage")
		oldInbox := filepath.Join(configDir, "inbox")
		if err := os.MkdirAll(oldStorage, 0755); err != nil {
			t.Fatalf("create old storage: %v", err)
		}
		if err := os.MkdirAll(oldInbox, 0755); err != nil {
			t.Fatalf("create old inbox: %v", err)
		}
		if err := config.SaveMap(configDir, map[string]any{
			"database.host":           "localhost",
			"database.port":           5432,
			"database.user":           "edub",
			"database.password":       "edub",
			"database.database":       "edub",
			"database.sslmode":        "disable",
			"storage.storage_dir":     oldStorage,
			"storage.consumption_dir": oldInbox,
			"storage.migration_mode":  "copy",
		}); err != nil {
			t.Fatalf("seed config: %v", err)
		}
		cfg, err := config.Load(configDir)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		var setCfg atomic.Value
		setCfg.Store(cfg)
		return disableAssetDownloads(NewConfigHandler(
			func() *config.Config {
				cfg, ok := setCfg.Load().(*config.Config)
				if !ok {
					return nil
				}
				return cfg
			},
			func(c *config.Config) { setCfg.Store(c) },
			env.client,
			env.logger,
			env.enqueuer,
			env.services,
		)), configDir
	}

	countTasks := func(t *testing.T, taskType itypes.TaskType, dedupKey string) int64 {
		t.Helper()
		var count int64
		if err := env.client.DB().QueryRowContext(ctx,
			"SELECT COUNT(*) FROM task WHERE task_type = $1 AND dedup_key = $2",
			taskType, dedupKey,
		).Scan(&count); err != nil {
			t.Fatalf("count tasks: %v", err)
		}
		return count
	}

	t.Run("storage change enqueues migrate-storage and returns 202", func(t *testing.T) {
		fullResetDB(t, env.client.DB())
		h, configDir := setup(t)
		newStorage := filepath.Join(t.TempDir(), "moved-storage")

		body, _ := json.Marshal(map[string]any{
			"storage.storage_dir": newStorage,
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/config", body)
		h.PutConfig(w, r)

		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")
		var resp map[string]any
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		// pending counts the queued migration plus any asset downloads the save started
		if got, ok := resp["pending_tasks"].(float64); !ok || got < 1 {
			t.Errorf("pending_tasks = %v, want at least the queued migration", resp["pending_tasks"])
		}

		if got := countTasks(t, itypes.Task.Type.MigrateStorage, configtask.DedupKeyMigrateStorage); got != 1 {
			t.Errorf("migrate-storage task count = %d, want 1", got)
		}

		// Deferred keys must NOT be persisted yet; immediate keys (migration_mode) must be.
		reloaded, err := config.Load(configDir)
		if err != nil {
			t.Fatalf("reload config: %v", err)
		}
		if reloaded.Storage.StorageDir == newStorage {
			t.Error("storage_dir was persisted before the migration task completed")
		}
		if reloaded.Storage.MigrationMode != "copy" {
			t.Errorf("migration_mode = %q, want %q (immediate-save regression)", reloaded.Storage.MigrationMode, "copy")
		}
	})

	t.Run("non-migration change persists immediately and does not enqueue a migration task", func(t *testing.T) {
		fullResetDB(t, env.client.DB())
		h, configDir := setup(t)

		body, _ := json.Marshal(map[string]any{
			"app.log_level": "debug",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/config", body)
		h.PutConfig(w, r)

		if w.Code < 200 || w.Code >= 300 {
			t.Fatalf("status = %d, want 2xx", w.Code)
		}

		reloaded, err := config.Load(configDir)
		if err != nil {
			t.Fatalf("reload config: %v", err)
		}
		if reloaded.App.LogLevel != "debug" {
			t.Errorf("log_level = %q, want %q", reloaded.App.LogLevel, "debug")
		}
		if countTasks(t, itypes.Task.Type.MigrateStorage, configtask.DedupKeyMigrateStorage) != 0 {
			t.Error("a migrate-storage task was enqueued for a non-migration change")
		}
	})

	t.Run("runtime/container persist immediately when bundled with a db migration", func(t *testing.T) {
		fullResetDB(t, env.client.DB())
		h, configDir := setup(t)

		body, _ := json.Marshal(map[string]any{
			"database.host":      "127.0.0.1",
			"database.runtime":   "docker",
			"database.container": "edub-postgres",
		})
		w := rec()
		r := req(t, "PUT", "/api/v1/config", body)
		h.PutConfig(w, r)

		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")
		if countTasks(t, itypes.Task.Type.MigrateDB, configtask.DedupKeyMigrateDB) == 0 {
			t.Error("expected migrate-db task to be queued for the db.host change")
		}

		reloaded, err := config.Load(configDir)
		if err != nil {
			t.Fatalf("reload config: %v", err)
		}
		if reloaded.Db.Runtime != "docker" {
			t.Errorf("runtime = %q, want %q", reloaded.Db.Runtime, "docker")
		}
		if reloaded.Db.Container != "edub-postgres" {
			t.Errorf("container = %q, want %q", reloaded.Db.Container, "edub-postgres")
		}
	})

	t.Run("storage PUT while a migration is processing returns 409", func(t *testing.T) {
		fullResetDB(t, env.client.DB())
		h, _ := setup(t)
		newStorage := filepath.Join(t.TempDir(), "moved-storage")
		body, _ := json.Marshal(map[string]any{
			"storage.storage_dir": newStorage,
		})

		// Seed a migrate-storage task that's already in 'processing' so the
		// PUT must be rejected with 409.
		seeded := `{"config_dir":"` + strings.ReplaceAll(t.TempDir(), `"`, `\"`) + `","old_storage_dir":"` + strings.ReplaceAll(t.TempDir(), `"`, `\"`) + `","new_storage_dir":"` + strings.ReplaceAll(newStorage, `"`, `\"`) + `","old_consumption_dir":"","new_consumption_dir":""}`
		if _, err := env.client.DB().ExecContext(ctx, `
			INSERT INTO task (task_id, task_type, status, dedup_key, payload, started_at)
			VALUES ('seeded-processing', 'migrate-storage', 'processing', $1, $2::jsonb, CURRENT_TIMESTAMP)
		`, configtask.DedupKeyMigrateStorage, seeded); err != nil {
			t.Fatalf("seed processing task: %v", err)
		}

		w := rec()
		r := req(t, "PUT", "/api/v1/config", body)
		h.PutConfig(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
	})
}

// TestConfigUpdateAssetStatus pins the direct-download contract's status surface: required assets are no
// longer tasks, so ConfigStatus reports a missing asset as pending work while no config task or batch row
// exists, and a satisfied environment reports nothing pending.
func TestConfigUpdateAssetStatus(t *testing.T) {
	env := newHandlerTestEnv(t)

	buildHandler := func(t *testing.T, satisfied bool) (*ConfigHandler, string) {
		t.Helper()
		configDir := t.TempDir()
		storageDir := filepath.Join(configDir, "storage")
		inboxDir := filepath.Join(configDir, "inbox")
		tessDir := filepath.Join(configDir, "tessdata")
		hugotDir := filepath.Join(configDir, "tagmatcher", "hugot", "models", "bge-m3")
		for _, d := range []string{storageDir, inboxDir} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatalf("create dir: %v", err)
			}
		}
		body := map[string]any{
			"database.host":           "localhost",
			"database.port":           5432,
			"database.user":           "edub",
			"database.password":       "edub",
			"database.database":       "edub",
			"database.sslmode":        "disable",
			"storage.storage_dir":     storageDir,
			"storage.consumption_dir": inboxDir,
			// Place tessdata + hugot under the config dir so Missing* checks agree
			// with what we create on disk below.
			"consumer.ocr.engine":    "gosseract",
			"consumer.ocr.languages": []string{"eng"},
			"consumer.ocr.data_dir":  tessDir,
		}
		if satisfied {
			if err := os.MkdirAll(tessDir, 0755); err != nil {
				t.Fatalf("create tessdata dir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(tessDir, "eng.traineddata"), nil, 0644); err != nil {
				t.Fatalf("create tessdata file: %v", err)
			}
			if err := os.MkdirAll(hugotDir, 0755); err != nil {
				t.Fatalf("create hugot dir: %v", err)
			}
		}
		if err := config.SaveMap(configDir, body); err != nil {
			t.Fatalf("seed config: %v", err)
		}
		cfg, err := config.Load(configDir)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		var setCfg atomic.Value
		setCfg.Store(cfg)
		return disableAssetDownloads(NewConfigHandler(
			func() *config.Config {
				cfg, ok := setCfg.Load().(*config.Config)
				if !ok {
					return nil
				}
				return cfg
			},
			func(c *config.Config) { setCfg.Store(c) },
			env.client,
			env.logger,
			env.enqueuer,
			env.services,
		)), configDir
	}

	t.Run("nothing missing reports no pending work and creates no rows", func(t *testing.T) {
		fullResetDB(t, env.client.DB())
		satisfyPinnedOEWN(t, env.client.DB())
		// Tessdata file + hugot model dir both present: MissingTessdataLanguages
		// and MissingHugotModel both return nothing-to-do.
		h, _ := buildHandler(t, true)

		body, _ := json.Marshal(map[string]any{
			"app.log_level": "info",
		})
		w := rec()
		h.PutConfig(w, req(t, "PUT", "/api/v1/config", body))

		if w.Code < 200 || w.Code >= 300 {
			t.Fatalf("status = %d, want 2xx", w.Code)
		}
		status := rec()
		h.ConfigStatus(status, req(t, "GET", "/api/v1/config/status", nil))
		var resp ConfigStatusResponse
		if err := json.Unmarshal(status.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		testutil.AssertEqual(t, resp.PendingTasks, 0, "nothing pending when every asset is present")
		testutil.AssertEqual(t, countTaskRows(t, env), int64(0), "no config task rows")
	})

	t.Run("a missing asset counts as pending with no task or batch row", func(t *testing.T) {
		fullResetDB(t, env.client.DB())
		satisfyPinnedOEWN(t, env.client.DB())
		// No tessdata file and no hugot model: the status must report both as pending work.
		h, _ := buildHandler(t, false)

		status := rec()
		h.ConfigStatus(status, req(t, "GET", "/api/v1/config/status", nil))
		var resp ConfigStatusResponse
		if err := json.Unmarshal(status.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		testutil.AssertEqual(t, resp.PendingTasks, 2, "one tessdata language plus the hugot model")
		testutil.AssertEqual(t, resp.Configured, true, "configured environment")
		testutil.AssertEqual(t, countTaskRows(t, env), int64(0), "critically, not a task row")
		testutil.AssertEqual(t, countBatchRows(t, env), int64(0), "not a batch either")
	})
}

// countTaskRows counts every task row; the direct asset downloads must never create one.
func countTaskRows(t *testing.T, env *handlerTestEnv) int64 {
	t.Helper()
	var count int64
	if err := env.client.DB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM task`).Scan(&count); err != nil {
		t.Fatalf("count task rows: %v", err)
	}
	return count
}

// countBatchRows counts every batch row.
func countBatchRows(t *testing.T, env *handlerTestEnv) int64 {
	t.Helper()
	var count int64
	if err := env.client.DB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM batch`).Scan(&count); err != nil {
		t.Fatalf("count batch rows: %v", err)
	}
	return count
}

// TestSearchDocuments_OffsetBounds pins the GET-tier offset validation:
// huge values must return 400 (previously wrapped into a negative SQL
// OFFSET → 500). Negative values must also be rejected.
func TestSearchDocuments_OffsetBounds(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	docUUID(t, env.client.Queries, "stage0-offset.pdf")

	t.Run("offset above MaxInt32 returns 400", func(t *testing.T) {
		w := rec()
		// math.MaxInt32 + 1 = 2147483648 — would wrap to -2147483648 on
		// the int32 cast and trigger a 500 from PostgreSQL otherwise.
		h.SearchDocuments(w, req(t, "GET", "/api/v1/documents/search?q=stage0&offset=2147483648", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})

	t.Run("offset above MaxInt32 but parsable returns 400", func(t *testing.T) {
		// 3000000000 fits in int64 but exceeds math.MaxInt32 — this is the
		// exact wrap-around scenario the validation guards against.
		w := rec()
		h.SearchDocuments(w, req(t, "GET", "/api/v1/documents/search?q=stage0&offset=3000000000", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})

	t.Run("offset=0 succeeds", func(t *testing.T) {
		w := rec()
		h.SearchDocuments(w, req(t, "GET", "/api/v1/documents/search?q=stage0&offset=0", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	})
}

// TestSearchDocumentsStructured_OffsetBounds pins the same validation on
// the POST tier: filter.Offset is int32 so it cannot exceed MaxInt32, but
// a negative value must still be rejected.
func TestSearchDocumentsStructured_OffsetBounds(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)

	docUUID(t, env.client.Queries, "stage0-post-offset.pdf")

	t.Run("negative offset returns 400", func(t *testing.T) {
		w := rec()
		body := []byte(`{"query":"stage0","offset":-1}`)
		h.SearchDocumentsStructured(w, req(t, "POST", "/api/v1/documents/search", body))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})

	t.Run("offset=0 succeeds", func(t *testing.T) {
		w := rec()
		body := []byte(`{"query":"stage0","offset":0}`)
		h.SearchDocumentsStructured(w, req(t, "POST", "/api/v1/documents/search", body))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	})
}

// TestAddDocumentTag_ClearsOrphanMark pins the assignment-path contract the
// orphan sweep grace relies on: a manual assignment must drop the tag's
// orphaned_since marker so the grace window tracks real usage.
func TestAddDocumentTag_ClearsOrphanMark(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := newDocHandler(env)
	ctx := context.Background()

	tagID := database.MustCreateTag(t, env.client.Queries, "handler orphan clear")
	_, docUUID := database.CreateTestDocument(t, env.client.Queries, "handler-orphan-clear.pdf")

	if _, err := env.client.Queries.MarkOrphanTags(ctx); err != nil {
		t.Fatalf("MarkOrphanTags: %v", err)
	}
	var marked sql.NullTime
	if err := env.client.DB().QueryRowContext(ctx, "SELECT orphaned_since FROM tag WHERE id = $1", tagID).Scan(&marked); err != nil {
		t.Fatalf("read orphan mark: %v", err)
	}
	if !marked.Valid {
		t.Fatal("tag should be marked orphaned before assignment")
	}

	body, _ := json.Marshal(AddDocumentTagRequest{TagID: tagID})
	r := req(t, "POST", "/api/v1/documents/"+docUUID+"/tags", body)
	r.SetPathValue("id", docUUID)
	w := rec()
	h.AddDocumentTag(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")

	if err := env.client.DB().QueryRowContext(ctx, "SELECT orphaned_since FROM tag WHERE id = $1", tagID).Scan(&marked); err != nil {
		t.Fatalf("read orphan mark after assignment: %v", err)
	}
	if marked.Valid {
		t.Fatalf("manual assignment must clear the orphan mark, got %v", marked)
	}
}

func TestListProvisional(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	// Create a tag and manually set promoted_at = NULL to make it provisional.
	tagID := database.MustCreateTag(t, env.client.Queries, "prov-handler-tag")
	_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", tagID)
	testutil.AssertNoError(t, err, "set provisional")

	docID := database.CreateUniqueDocument(t, env.client.Queries, "prov-handler-doc")
	database.MustAddDocumentTag(t, env.client.Queries, docID, tagID)

	w := rec()
	r := req(t, "GET", "/api/v1/tags/provisional", nil)
	h.ListProvisional(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	if resp.Total < 1 {
		t.Errorf("Total = %d, want >= 1", resp.Total)
	}

	found := false
	for _, tag := range resp.Results {
		if tag.ID == tagID {
			found = true
			testutil.AssertEqual(t, tag.Name, "prov handler tag", "name")
			testutil.AssertEqual(t, tag.DocumentCount, int64(1), "document count")
		}
	}
	if !found {
		t.Errorf("tag %d not found in provisional list", tagID)
	}
}

func TestListProvisionalIdentityHold(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	database.MustCreateTag(t, env.client.Queries, "hold-anchor-tag")
	candidateID := database.MustCreateTag(t, env.client.Queries, "hold-candidate-tag")
	_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", candidateID)
	testutil.AssertNoError(t, err, "set provisional")

	docID := database.CreateUniqueDocument(t, env.client.Queries, "hold-candidate-doc")
	database.MustAddDocumentTag(t, env.client.Queries, docID, candidateID)

	_, err = env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "hold candidate tag",
		Criteria:       []byte(`{"proposed_fold":"hold anchor tag","fold_class":"relational_adjective"}`),
		Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
		RuleSetVersion: tags.IdentityRuleSetVersion,
	})
	testutil.AssertNoError(t, err, "seed refused fold gate")

	w := rec()
	r := req(t, "GET", "/api/v1/tags/provisional", nil)
	h.ListProvisional(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")

	found := false
	for _, tag := range resp.Results {
		if tag.ID == candidateID {
			found = true
			testutil.AssertEqual(t, tag.IdentityHold, "hold anchor tag", "identity hold anchor")
			testutil.AssertEqual(t, tag.IdentityFoldClass, "relational_adjective", "identity fold class")
		}
	}
	if !found {
		t.Errorf("tag %d not found in provisional list", candidateID)
	}
}

// TestListProvisionalIdentityHoldOldStamp pins the review badge for a hold minted under an older rule
// set: the response still names the refused anchor so the operator can arbitrate it — pre-v12 rows
// carry no fold class, so the field stays empty. Without the stamp-agnostic read the badge goes blank
// while the guards still withhold the value, hiding the hold from its only reviewer.
func TestListProvisionalIdentityHoldOldStamp(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	database.MustCreateTag(t, env.client.Queries, "old-hold-anchor-tag")
	candidateID := database.MustCreateTag(t, env.client.Queries, "old-hold-candidate-tag")
	_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", candidateID)
	testutil.AssertNoError(t, err, "set provisional")

	docID := database.CreateUniqueDocument(t, env.client.Queries, "old-hold-candidate-doc")
	database.MustAddDocumentTag(t, env.client.Queries, docID, candidateID)

	_, err = env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "old hold candidate tag",
		Criteria:       []byte(`{"proposed_fold":"old hold anchor tag"}`),
		Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
		RuleSetVersion: "v9",
	})
	testutil.AssertNoError(t, err, "seed old-stamp refused fold gate")

	w := rec()
	r := req(t, "GET", "/api/v1/tags/provisional", nil)
	h.ListProvisional(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")

	found := false
	for _, tag := range resp.Results {
		if tag.ID == candidateID {
			found = true
			testutil.AssertEqual(t, tag.IdentityHold, "old hold anchor tag", "identity hold anchor")
			testutil.AssertEqual(t, tag.IdentityFoldClass, "", "no fold class on a pre-class row")
		}
	}
	if !found {
		t.Errorf("tag %d not found in provisional list", candidateID)
	}
}

// TestListProvisionalIdentityPair pins the review surface's pair-relation contract: a decided same-intent
// pair surfaces its partner, judged relation and canonical winner label from both journal orientations and a
// tie, a mechanical fold and an older stamp leave the fields empty as the lookup rules them.
func TestListProvisionalIdentityPair(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	type pairWant struct {
		partner   string
		relation  string
		canonical string
	}
	seed := func(tag, candidate, partner, criteria, verdict, version string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, env.client.Queries, tag)
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set %q provisional: %v", tag, err)
		}
		docID := database.CreateUniqueDocument(t, env.client.Queries, tag+"-doc")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		if _, err := env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
			Kind:           tags.IdentityKindSameIntent,
			Candidate:      candidate,
			Partner:        sql.NullString{String: partner, Valid: true},
			Criteria:       []byte(criteria),
			Verdict:        sql.NullString{String: verdict, Valid: true},
			RuleSetVersion: version,
		}); err != nil {
			t.Fatalf("seed same_intent pair for %q: %v", tag, err)
		}
		return id
	}

	near := seed("pair-near-tag", "pair near tag", "pair far tag", `{"relation":"near_synonym","canonical":""}`, string(itypes.TagVerdicts.Variant), tags.IdentityRuleSetVersion)
	tie := seed("pair-tie-tag", "pair tie tag", "pair tie other", `{"relation":"same_concept","canonical":"tie"}`, string(itypes.TagVerdicts.Same), tags.IdentityRuleSetVersion)
	win := seed("pair-win-tag", "pair win tag", "pair usa tag", `{"relation":"same_concept","canonical":"query"}`, string(itypes.TagVerdicts.Same), tags.IdentityRuleSetVersion)
	aside := seed("pair-aside-tag", "pair cand tag", "pair aside tag", `{"relation":"same_concept","canonical":"query"}`, string(itypes.TagVerdicts.Same), tags.IdentityRuleSetVersion)
	det := seed("pair-det-tag", "pair det tag", "pair det other", `{"deterministic":"orthographic"}`, string(itypes.TagVerdicts.Same), tags.IdentityRuleSetVersion)
	oldStamp := seed("pair-old-tag", "pair old tag", "pair old other", `{"relation":"near_synonym","canonical":""}`, string(itypes.TagVerdicts.Variant), "v9")

	w := rec()
	r := req(t, "GET", "/api/v1/tags/provisional", nil)
	h.ListProvisional(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")

	want := map[int64]pairWant{
		near:     {partner: "pair far tag", relation: "near_synonym"},
		tie:      {partner: "pair tie other", relation: "same_concept"},
		win:      {partner: "pair usa tag", relation: "same_concept", canonical: "pair win tag"},
		aside:    {partner: "pair cand tag", relation: "same_concept", canonical: "pair cand tag"},
		det:      {},
		oldStamp: {},
	}
	checked := 0
	for _, tag := range resp.Results {
		expected, ok := want[tag.ID]
		if !ok {
			continue
		}
		checked++
		testutil.AssertEqual(t, tag.IdentityPairPartner, expected.partner, tag.Name+" pair partner")
		testutil.AssertEqual(t, tag.IdentityPairRelation, expected.relation, tag.Name+" pair relation")
		testutil.AssertEqual(t, tag.IdentityPairCanonical, expected.canonical, tag.Name+" pair canonical")
	}
	if checked != len(want) {
		t.Errorf("checked %d of %d seeded tags in the provisional list", checked, len(want))
	}
}

// TestListProvisionalComposition pins the review surface's composition contract: a held compound
// carries the reason that withholds promotion, and a degraded keep carries its latest composition
// reason and holds too — no promotion without a decision. The held event is written as the emitted
// "World War II" through the production write boundary while the tag is stored as "world war 2", so
// the API surfaces the hold only when the journal's house-form key matches the store-name lookup.
func TestListProvisionalComposition(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	heldID := database.MustCreateTag(t, env.client.Queries, "world war 2")
	degradedID := database.MustCreateTag(t, env.client.Queries, "degraded split compound")
	for _, id := range []int64{heldID, degradedID} {
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
	}
	docID := database.CreateUniqueDocument(t, env.client.Queries, "composition-review-doc")
	database.MustAddDocumentTag(t, env.client.Queries, docID, heldID)
	database.MustAddDocumentTag(t, env.client.Queries, docID, degradedID)

	tx, err := env.client.BeginTx(ctx, nil)
	testutil.AssertNoError(t, err, "begin tx")
	plan := tags.Plan{Composition: []tags.CompositionRow{
		{
			DocumentID:      docID,
			Candidate:       "World War II",
			Disposition:     tags.CompositionKeep,
			Reason:          tags.CompositionReasonSplitDefer,
			CriteriaVersion: analyzer.TagSplitVersion,
			Model:           "test-judge",
		},
		{
			DocumentID:      docID,
			Candidate:       "degraded split compound",
			Disposition:     tags.CompositionKeep,
			Reason:          tags.CompositionReasonJudgeUnavailable,
			CriteriaVersion: analyzer.TagSplitVersion,
		},
	}}
	_, _, err = env.tagSvc.CreatePlannedTx(ctx, env.client.WithTx(tx), plan, false, "auto")
	testutil.AssertNoError(t, err, "write composition events")
	testutil.AssertNoError(t, tx.Commit(), "commit composition events")

	w := rec()
	r := req(t, "GET", "/api/v1/tags/provisional", nil)
	h.ListProvisional(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")

	byID := make(map[int64]ProvisionalTagResponse, len(resp.Results))
	for _, result := range resp.Results {
		byID[result.ID] = result
	}

	held, ok := byID[heldID]
	if !ok {
		t.Fatalf("held tag %d not found in the provisional list", heldID)
	}
	testutil.AssertEqual(t, held.CompositionHold, tags.CompositionReasonSplitDefer, "hold reason")
	testutil.AssertEqual(t, held.CompositionReason, tags.CompositionReasonSplitDefer, "latest event reason")

	degraded, ok := byID[degradedID]
	if !ok {
		t.Fatalf("degraded tag %d not found in the provisional list", degradedID)
	}
	testutil.AssertEqual(t, degraded.CompositionHold, tags.CompositionReasonJudgeUnavailable, "a degraded keep holds until decided")
	testutil.AssertEqual(t, degraded.CompositionReason, tags.CompositionReasonJudgeUnavailable, "degraded reason")
}

// TestListProvisionalFilters pins the queue's filter contract: criteria
// and verdict narrow both the rows and the reported total, unknown filter
// values fail loudly at the boundary, and every response carries the
// queue-level pending identity count.
func TestListProvisionalFilters(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "prov-filter-doc")

	seedTag := func(name string) int64 {
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		return id
	}

	failID := seedTag("prov filter fail")
	tag, err := env.client.Queries.GetTag(ctx, failID)
	testutil.AssertNoError(t, err, "read fixture tag")
	_, err = env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       tag.Name,
		Criteria:      json.RawMessage(`{"atomic":false}`),
		Pass:          false,
		VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
		PolicyVersion: analyzer.TagQualityVersion,
		Fresh:         true,
	})
	testutil.AssertNoError(t, err, "insert quality event")

	unjudgedID := seedTag("prov filter unjudged")

	personID := seedTag("prov filter person")
	personTag, err := env.client.Queries.GetTag(ctx, personID)
	testutil.AssertNoError(t, err, "read fixture tag")
	_, err = env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       personTag.Name,
		Criteria:      json.RawMessage(`{"subject_matter":true,"dimension":true,"person_class":"real_individual","atomic":true,"not_form_genre":true,"defer":false}`),
		Pass:          false,
		VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
		PolicyVersion: analyzer.TagQualityVersion,
		Fresh:         true,
	})
	testutil.AssertNoError(t, err, "insert quality event")

	contains := func(results []ProvisionalTagResponse, id int64) bool {
		for _, r := range results {
			if r.ID == id {
				return true
			}
		}
		return false
	}

	t.Run("criteria narrows rows and total", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=atomic:fail", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "filtered total")
		if !contains(resp.Results, failID) {
			t.Errorf("atomic:fail must include tag %d", failID)
		}
		if contains(resp.Results, unjudgedID) {
			t.Errorf("atomic:fail must exclude the unjudged tag %d", unjudgedID)
		}
	})

	t.Run("verdict none keeps unjudged tags", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?verdict=none", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "filtered total")
		if !contains(resp.Results, unjudgedID) {
			t.Errorf("verdict=none must include the unjudged tag %d", unjudgedID)
		}
		if contains(resp.Results, failID) {
			t.Errorf("verdict=none must exclude the judged tag %d", failID)
		}
	})

	t.Run("criteria and verdict combine", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=atomic:fail&verdict=reject", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "filtered total")
		if !contains(resp.Results, failID) {
			t.Errorf("atomic:fail + verdict=reject must include tag %d", failID)
		}
	})

	t.Run("person_class narrows by class value", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=person_class:real_individual", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "filtered total")
		if !contains(resp.Results, personID) {
			t.Errorf("person_class:real_individual must include tag %d", personID)
		}
		if contains(resp.Results, failID) || contains(resp.Results, unjudgedID) {
			t.Errorf("person_class:real_individual must exclude the other fixture tags")
		}
	})

	t.Run("person_class absent keeps tags without a class", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=person_class:absent", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(2), "filtered total")
		if !contains(resp.Results, unjudgedID) {
			t.Errorf("person_class:absent must include the unjudged tag %d", unjudgedID)
		}
		if contains(resp.Results, personID) {
			t.Errorf("person_class:absent must exclude tag %d", personID)
		}
	})

	t.Run("person_class rejects a non-rubric class", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=person_class:maybe", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if !strings.Contains(w.Body.String(), "Invalid criteria filter") {
			t.Errorf("body = %q, want the criteria error", w.Body.String())
		}
	})

	t.Run("the retired not_person key is rejected", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=not_person:pass", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if !strings.Contains(w.Body.String(), "Invalid criteria filter") {
			t.Errorf("body = %q, want the criteria error", w.Body.String())
		}
	})

	t.Run("q narrows rows by name prefix", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?q=prov+filter+f", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "filtered total")
		if !contains(resp.Results, failID) {
			t.Errorf("q=prov filter f must include tag %d", failID)
		}
		if contains(resp.Results, unjudgedID) {
			t.Errorf("q=prov filter f must exclude tag %d", unjudgedID)
		}
	})

	t.Run("q matches a substring, not only the prefix", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?q=filter+f", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "substring total")
		if !contains(resp.Results, failID) {
			t.Errorf("q=filter f must include tag %d", failID)
		}
		if contains(resp.Results, unjudgedID) {
			t.Errorf("q=filter f must exclude tag %d", unjudgedID)
		}
	})

	t.Run("unknown criteria key is rejected", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=bogus:fail", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if !strings.Contains(w.Body.String(), "Invalid criteria filter") {
			t.Errorf("body = %q, want the criteria error", w.Body.String())
		}
	})

	t.Run("unknown criteria state is rejected", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=atomic:shiny", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if !strings.Contains(w.Body.String(), "Invalid criteria filter") {
			t.Errorf("body = %q, want the criteria error", w.Body.String())
		}
	})

	t.Run("unknown verdict is rejected", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?verdict=wat", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if !strings.Contains(w.Body.String(), "Invalid verdict filter") {
			t.Errorf("body = %q, want the verdict error", w.Body.String())
		}
	})

	t.Run("unknown sort is rejected", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?sort=sideways", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if !strings.Contains(w.Body.String(), "Invalid sort filter") {
			t.Errorf("body = %q, want the sort error", w.Body.String())
		}
	})

	t.Run("repeated criteria keys filter every entry", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?criteria=person_class:real_individual&criteria=atomic:pass", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "filtered total")
		if !contains(resp.Results, personID) {
			t.Errorf("repeated criteria must include tag %d", personID)
		}
		if contains(resp.Results, failID) || contains(resp.Results, unjudgedID) {
			t.Errorf("repeated criteria must exclude the other fixture tags")
		}
	})

	t.Run("repeated state keys filter every value", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?state=no_verdict&state=deferred", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "filtered total")
		if !contains(resp.Results, unjudgedID) {
			t.Errorf("repeated states must include the unjudged tag %d", unjudgedID)
		}
	})

	t.Run("response reports the queue-level pending identity total", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		body := w.Body.Bytes()
		var raw map[string]json.RawMessage
		testutil.AssertNoError(t, json.Unmarshal(body, &raw), "decode keys")
		if _, ok := raw["pending_identity_total"]; !ok {
			t.Error("response must carry pending_identity_total")
		}

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.Unmarshal(body, &resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(3), "unfiltered total counts only the linked fixtures")
		wantPending, err := env.client.Queries.CountPendingTagIdentityEvents(ctx)
		testutil.AssertNoError(t, err, "count pending identity events")
		if resp.PendingIdentityTotal != wantPending {
			t.Errorf("pending_identity_total = %d, want %d", resp.PendingIdentityTotal, wantPending)
		}
	})
}

func TestTagListCreatedAt(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	_, err := env.tagSvc.Create(ctx, []string{"created at tag"}, tags.StandingAuto)
	testutil.AssertNoError(t, err, "create")

	w := rec()
	h.List(w, req(t, "GET", "/api/v1/tags", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp TagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	created := -1
	for i := range resp.Results {
		if resp.Results[i].Name == "created at tag" {
			created = i
		}
	}
	if created == -1 {
		t.Fatal("created tag missing from the list")
	}
	if resp.Results[created].CreatedAt == nil {
		t.Fatal("created_at must be set for a fresh tag")
	}

	_, err = env.client.DB().ExecContext(ctx, "UPDATE tag SET created_at = NULL WHERE id = $1", resp.Results[created].ID)
	testutil.AssertNoError(t, err, "null created_at")

	w = rec()
	h.List(w, req(t, "GET", "/api/v1/tags", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var raw struct {
		Results []map[string]json.RawMessage `json:"results"`
	}
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&raw), "decode raw")
	found := false
	for _, r := range raw.Results {
		if string(r["name"]) != `"created at tag"` {
			continue
		}
		found = true
		if _, ok := r["created_at"]; ok {
			t.Error("created_at must be omitted when the column is null")
		}
	}
	if !found {
		t.Fatal("created tag missing from the list")
	}
}

// TestListProvisionalSortOrder pins the queue ordering plumbing: the default page lists the newer row
// before the older one and `sort=oldest` reverses it.
func TestListProvisionalSortOrder(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "prov-sort-doc")
	seed := func(name, createdAt string) {
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = NULL, created_at = $2::timestamptz WHERE id = $1", id, createdAt)
		testutil.AssertNoError(t, err, "set provisional and created_at")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
	}
	seed("prov sort older tag", "2026-01-01T00:00:00Z")
	seed("prov sort newer tag", "2026-02-01T00:00:00Z")

	position := func(rows []ProvisionalTagResponse, want string) int {
		for i, row := range rows {
			if row.Name == want {
				return i
			}
		}
		return -1
	}
	assertPositions := func(t *testing.T, oldest bool, olderPos, newerPos int) {
		t.Helper()
		if oldest {
			if olderPos < 0 || newerPos < 0 || olderPos > newerPos {
				t.Errorf("oldest-first positions older=%d newer=%d, want the older row before the newer one", olderPos, newerPos)
			}
			return
		}
		if olderPos < 0 || newerPos < 0 || olderPos < newerPos {
			t.Errorf("newest-first positions older=%d newer=%d, want the older row after the newer one", olderPos, newerPos)
		}
	}

	w := rec()
	h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?limit=100", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	var defaultPage ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&defaultPage), "decode default page")
	assertPositions(t, false, position(defaultPage.Results, "prov sort older tag"), position(defaultPage.Results, "prov sort newer tag"))

	w = rec()
	h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?limit=100&sort=oldest", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	var oldestPage ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&oldestPage), "decode oldest page")
	assertPositions(t, true, position(oldestPage.Results, "prov sort older tag"), position(oldestPage.Results, "prov sort newer tag"))
}

// TestTagListCompoundFlag pins the compound marker both list surfaces expose: a multi-word name reads
// as compound and a single word does not, so the split actions can gate on it.
func TestTagListCompoundFlag(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "compound flag doc")
	for _, name := range []string{"compound flag value", "solitude"} {
		id := database.MustCreateTag(t, env.client.Queries, name)
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
	}
	want := map[string]bool{"compound flag value": true, "solitude": false}

	w := rec()
	h.List(w, req(t, "GET", "/api/v1/tags", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	var list TagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&list), "decode list")
	for _, row := range list.Results {
		if expected, ok := want[row.Name]; ok && row.Compound != expected {
			t.Errorf("vocabulary compound for %q = %v, want %v", row.Name, row.Compound, expected)
		}
	}

	w = rec()
	h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?limit=100", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
	var provisional ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&provisional), "decode provisional")
	for _, row := range provisional.Results {
		if expected, ok := want[row.Name]; ok && row.Compound != expected {
			t.Errorf("provisional compound for %q = %v, want %v", row.Name, row.Compound, expected)
		}
	}
}

func TestListAuditFlagsCarriesDocumentUUID(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "audit-uuid-doc")
	var wantUUID string
	err := env.client.DB().QueryRowContext(ctx, "SELECT document_id FROM document WHERE id = $1", docID).Scan(&wantUUID)
	testutil.AssertNoError(t, err, "read document uuid")

	_, err = env.client.Queries.InsertTagCoverageEvent(ctx, database.InsertTagCoverageEventParams{
		DocumentID:      docID,
		TagName:         "audit-uuid-tag",
		Class:           string(tags.CoverageMissing),
		Source:          string(tags.CoverageSourceTrigger),
		Verdict:         json.RawMessage("{}"),
		CriteriaVersion: analyzer.TagQualityVersion,
		Action:          string(tags.CoverageActionProposal),
		RuleSetVersion:  "test",
	})
	testutil.AssertNoError(t, err, "insert coverage flag")

	tagID := database.MustCreateTag(t, env.client.Queries, "audit-uuid-carried")
	database.MustAddDocumentTag(t, env.client.Queries, docID, tagID)

	w := rec()
	h.ListAuditFlags(w, req(t, "GET", "/api/v1/tags/audit-flags", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp CoverageCardListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	if len(resp.Results) != 1 {
		t.Fatalf("got %d cards, want 1", len(resp.Results))
	}
	testutil.AssertEqual(t, resp.Results[0].DocumentID, docID, "internal document id")
	testutil.AssertEqual(t, resp.Results[0].DocumentUUID, wantUUID, "public document uuid")
	if len(resp.Results[0].Flags) != 1 || resp.Results[0].Flags[0].TagName != "audit-uuid-tag" {
		t.Errorf("flags = %+v, want the flagged dimension", resp.Results[0].Flags)
	}
	if len(resp.Results[0].CurrentTags) != 1 || resp.Results[0].CurrentTags[0] != "audit uuid carried" {
		t.Errorf("current tags = %+v, want the assigned tag", resp.Results[0].CurrentTags)
	}
	testutil.AssertEqual(t, resp.Total, int64(1), "document total")
	testutil.AssertEqual(t, resp.TotalFlags, int64(1), "flag total")
}

func TestPromoteTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	t.Run("promote provisional tag", func(t *testing.T) {
		// Create a tag and set promoted_at = NULL to make it provisional.
		tagID := database.MustCreateTag(t, env.client.Queries, "promote-handler-tag")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set provisional")

		w := rec()
		r := req(t, "POST", "/api/v1/tags/"+fmt.Sprintf("%d", tagID)+"/promote", nil)
		r.SetPathValue("id", fmt.Sprintf("%d", tagID))
		h.PromoteTag(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")
	})

	t.Run("already promoted returns 409", func(t *testing.T) {
		// a base-form name is not flagged by M2 and promotes at birth
		results, err := env.tagSvc.Create(ctx, []string{"promote-handler"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		tagID := results[0].Entity.ID

		w := rec()
		r := req(t, "POST", "/api/v1/tags/"+fmt.Sprintf("%d", tagID)+"/promote", nil)
		r.SetPathValue("id", fmt.Sprintf("%d", tagID))
		h.PromoteTag(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
	})

	t.Run("not found returns 404", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/999999/promote", nil)
		r.SetPathValue("id", "999999")
		h.PromoteTag(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "status")
	})

	t.Run("invalid id returns 400", func(t *testing.T) {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/abc/promote", nil)
		r.SetPathValue("id", "abc")
		h.PromoteTag(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})
}

func TestDemoteTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	demote := func(id string) *httptest.ResponseRecorder {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/"+id+"/demote", nil)
		r.SetPathValue("id", id)
		h.DemoteTag(w, r)
		return w
	}

	t.Run("demote a promoted tag", func(t *testing.T) {
		tagID := database.MustCreateTag(t, env.client.Queries, "demote-handler-tag")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set standing")
		testutil.AssertEqual(t, demote(fmt.Sprintf("%d", tagID)).Code, http.StatusNoContent, "status")

		var promoted bool
		testutil.AssertNoError(t,
			env.client.DB().QueryRowContext(ctx,
				"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", tagID).Scan(&promoted),
			"read promoted state")
		if promoted {
			t.Error("the tag should have lost its standing")
		}
	})

	t.Run("provisional tag returns 409", func(t *testing.T) {
		tagID := database.MustCreateTag(t, env.client.Queries, "demote-handler-pending")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set provisional")
		testutil.AssertEqual(t, demote(fmt.Sprintf("%d", tagID)).Code, http.StatusConflict, "status")
	})

	t.Run("seeded value returns 409", func(t *testing.T) {
		tagID := database.MustCreateTag(t, env.client.Queries, "demote-handler-seeded")
		_, err := env.client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = now(), seeded = true WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set standing and seeded")

		w := demote(fmt.Sprintf("%d", tagID))
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
		if !strings.Contains(w.Body.String(), "Seeded values cannot be demoted") {
			t.Errorf("body = %q, want the seeded refusal", w.Body.String())
		}
	})

	t.Run("not found returns 404", func(t *testing.T) {
		testutil.AssertEqual(t, demote("999999").Code, http.StatusNotFound, "status")
	})

	t.Run("invalid id returns 400", func(t *testing.T) {
		testutil.AssertEqual(t, demote("abc").Code, http.StatusBadRequest, "status")
	})
}

func TestReevaluateIdentity(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	type reevaluateResponse struct {
		BatchID       string `json:"batch_id"`
		AlreadyQueued bool   `json:"already_queued"`
	}

	post := func(t *testing.T) reevaluateResponse {
		t.Helper()
		w := rec()
		r := req(t, "POST", "/api/v1/tags/identity/reevaluate", nil)
		h.ReevaluateIdentity(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")
		var resp reevaluateResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		return resp
	}

	t.Run("first reevaluate queues a run", func(t *testing.T) {
		resp := post(t)
		testutil.AssertEqual(t, resp.BatchID != "", true, "batch id present")
		testutil.AssertEqual(t, resp.AlreadyQueued, false, "queues on a cold queue")
	})

	t.Run("repeated reevaluate reports the active run", func(t *testing.T) {
		resp := post(t)
		testutil.AssertEqual(t, resp.AlreadyQueued, true, "the first run is still active")
		testutil.AssertEqual(t, resp.BatchID, "", "no second batch")
	})
}

func TestTagSiblingsEndpoint(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	if _, err := env.client.DB().ExecContext(ctx, "DELETE FROM tag_measurement"); err != nil {
		t.Fatalf("clear measurement journal: %v", err)
	}
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	type reading struct {
		A    string `json:"a"`
		B    string `json:"b"`
		Gray bool   `json:"gray"`
	}
	type listing struct {
		Absent  bool      `json:"absent"`
		Total   int64     `json:"total"`
		Results []reading `json:"results"`
	}
	get := func(path string) listing {
		t.Helper()
		w := rec()
		h.ListSiblings(w, req(t, "GET", path, nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var page listing
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&page), "decode response")
		return page
	}

	absent := get("/api/v1/tags/siblings?limit=50&offset=0")
	testutil.AssertEqual(t, absent.Absent, true, "absent before any run")
	testutil.AssertEqual(t, absent.Total, int64(0), "total before any run")
	testutil.AssertEqual(t, len(absent.Results), 0, "results before any run")

	records := make([]tags.Record, 0, 3)
	for _, suffix := range []string{"1", "2", "3"} {
		records = append(records, tags.Record{
			Operator: tags.OperatorOverlap,
			Operands: []string{"broad topic", "inner " + suffix},
			Numbers: map[string]any{
				tags.NumberJaccard:      0.2,
				tags.NumberContainmentA: 0.1,
				tags.NumberContainmentB: 0.7,
				tags.NumberMassA:        int64(6),
				tags.NumberMassB:        int64(4),
			},
			State: tags.StateSufficient,
		})
	}
	if err := tags.NewStore(env.client.Queries).InsertRecords(ctx, uuid.New(), time.Now(), tags.RuleSetVersion, records); err != nil {
		t.Fatalf("insert run: %v", err)
	}

	page := get("/api/v1/tags/siblings?limit=1&offset=1")
	testutil.AssertEqual(t, page.Absent, false, "run present")
	testutil.AssertEqual(t, page.Total, int64(3), "total counts every pair in the run")
	testutil.AssertEqual(t, len(page.Results), 1, "one pair per page")
	testutil.AssertEqual(t, page.Results[0].B, "inner 2", "the second pair leads the page")
	testutil.AssertEqual(t, page.Results[0].Gray, true, "the pair carries its review band")

	filtered := get("/api/v1/tags/siblings?q=inner%202")
	testutil.AssertEqual(t, filtered.Absent, false, "run still present after filter")
	testutil.AssertEqual(t, filtered.Total, int64(1), "q filters to one pair")
	if len(filtered.Results) != 1 || filtered.Results[0].B != "inner 2" {
		t.Errorf("got %+v, want inner 2", filtered.Results)
	}

	all := get("/api/v1/tags/siblings")
	testutil.AssertEqual(t, all.Total, int64(3), "empty q returns every pair")
}

// TestResumeSurfaces pins the single resume surface: the retry intent is the retry_failed parameter, and
// each lifecycle sentinel maps to one status so the same failure is never reported differently by endpoint.
func TestResumeSurfaces(t *testing.T) {
	env := newHandlerTestEnv(t)
	cfg := config.DefaultConfig(t.TempDir())
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return cfg }, env.tagSvc, nil)
	ctx := context.Background()

	aliasBatch := func(t *testing.T, id string, status itypes.BatchStatus) {
		t.Helper()
		err := env.client.CreateBatch(ctx, database.CreateBatchParams{ID: id, Origin: itypes.Batch.Origin.CLI, Status: status})
		testutil.AssertNoError(t, err, "create batch "+id)
	}
	aliasTask := func(t *testing.T, taskID, batchID, status string) {
		t.Helper()
		payload := json.RawMessage(`{}`)
		_, err := env.client.CreateTask(ctx, database.CreateTaskParams{
			TaskID: taskID, TaskType: "consume", Status: itypes.TaskStatus(status), Payload: &payload,
			BatchID: sql.NullString{String: batchID, Valid: batchID != ""},
		})
		testutil.AssertNoError(t, err, "create task "+taskID)
	}

	t.Run("resume with retry_failed reports the retried count", func(t *testing.T) {
		aliasBatch(t, "alias-resume-retry-batch", itypes.Batch.Status.Failed)
		aliasTask(t, "alias-resume-retry-task", "alias-resume-retry-batch", "failed")

		w := rec()
		r := req(t, "POST", "/api/v1/batches/alias-resume-retry-batch/resume?retry_failed=true", nil)
		r.SetPathValue("id", "alias-resume-retry-batch")
		h.ResumeBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")

		var resp map[string]int64
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp["retried"], int64(1), "retried count")
	})

	t.Run("resume with pending work is accepted", func(t *testing.T) {
		aliasBatch(t, "alias-resume-batch", itypes.Batch.Status.Failed)
		aliasTask(t, "alias-resume-pending", "alias-resume-batch", "pending")

		w := rec()
		r := req(t, "PUT", "/api/v1/batches/alias-resume-batch/resume", nil)
		r.SetPathValue("id", "alias-resume-batch")
		h.ResumeBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")

		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		testutil.AssertEqual(t, resp["resumed"], true, "resumed")
	})

	t.Run("resume without retry_failed leaves failed tasks failed", func(t *testing.T) {
		aliasBatch(t, "alias-resume-plain-batch", itypes.Batch.Status.Failed)
		aliasTask(t, "alias-resume-plain-task", "alias-resume-plain-batch", "failed")

		w := rec()
		r := req(t, "PUT", "/api/v1/batches/alias-resume-plain-batch/resume", nil)
		r.SetPathValue("id", "alias-resume-plain-batch")
		h.ResumeBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "200: nothing to requeue without the flag")

		task, err := env.client.Queries.GetTaskByTaskID(ctx, "alias-resume-plain-task")
		testutil.AssertNoError(t, err, "read task")
		testutil.AssertEqual(t, task.Status, itypes.Task.Status.Failed, "failed task stays failed")
	})

	t.Run("resume of a processing batch conflicts", func(t *testing.T) {
		aliasBatch(t, "alias-resume-running", itypes.Batch.Status.Processing)

		w := rec()
		r := req(t, "PUT", "/api/v1/batches/alias-resume-running/resume", nil)
		r.SetPathValue("id", "alias-resume-running")
		h.ResumeBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
		if !strings.Contains(w.Body.String(), "not resumable") {
			t.Fatalf("body = %q, want the not-resumable message", w.Body.String())
		}
	})

	t.Run("resume of an unknown batch is not found", func(t *testing.T) {
		w := rec()
		r := req(t, "PUT", "/api/v1/batches/alias-resume-missing/resume", nil)
		r.SetPathValue("id", "alias-resume-missing")
		h.ResumeBatch(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "status")
	})
}

// TestBatchOverviewNotFound pins one not-found answer for the shared batch read model: the task list's
// summary and the single-batch endpoint answer 404 for an unknown id, never a server fault.
func TestBatchOverviewNotFound(t *testing.T) {
	env := newHandlerTestEnv(t)
	cfg := config.DefaultConfig(t.TempDir())
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return cfg }, env.tagSvc, nil)

	w := rec()
	h.ListTasks(w, req(t, "GET", "/api/v1/tasks?batch=missing-batch", nil))
	testutil.AssertEqual(t, w.Code, http.StatusNotFound, "task list summary of an unknown batch")

	w = rec()
	r := req(t, "GET", "/api/v1/batches/missing-batch", nil)
	r.SetPathValue("id", "missing-batch")
	h.GetBatchSummary(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusNotFound, "single-batch summary of an unknown batch")
}

// TestFoldTag pins the operator fold endpoint: a fold that applies answers 204 and removes the loser,
// a fold whose target is gone answers 409 rather than half-merging, an unknown loser answers 404, and
// a seeded loser answers 409 with the refusal, since the startup seeder would re-create the name.
func TestFoldTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	fold := func(body FoldTagRequest) *httptest.ResponseRecorder {
		w := rec()
		raw, err := json.Marshal(body)
		testutil.AssertNoError(t, err, "encode body")
		h.FoldTag(w, req(t, "POST", "/api/v1/tags/fold", raw))
		return w
	}

	t.Run("folds a tag onto its canonical value", func(t *testing.T) {
		database.MustCreateTag(t, env.client.Queries, "fold handler canonical")
		loserID := database.MustCreateTag(t, env.client.Queries, "fold handler loser")
		docID := database.CreateUniqueDocument(t, env.client.Queries, "fold handler doc")
		database.MustAddDocumentTag(t, env.client.Queries, docID, loserID)

		w := fold(FoldTagRequest{Alias: "fold handler loser", Canonical: "fold handler canonical"})
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")

		if _, err := env.client.Queries.GetTagByName(ctx, "fold handler loser"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the loser row should be gone, got err %v", err)
		}
	})

	t.Run("an unknown loser returns 404", func(t *testing.T) {
		testutil.AssertEqual(t,
			fold(FoldTagRequest{Alias: "ghost fold loser", Canonical: "fold handler canonical"}).Code,
			http.StatusNotFound, "status")
	})

	t.Run("a missing canonical returns 409", func(t *testing.T) {
		database.MustCreateTag(t, env.client.Queries, "fold handler orphan")

		w := fold(FoldTagRequest{Alias: "fold handler orphan", Canonical: "fold handler ghost"})
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")

		if _, err := env.client.Queries.GetTagByName(ctx, "fold handler orphan"); err != nil {
			t.Errorf("the loser must survive a refused fold: %v", err)
		}
	})

	t.Run("a seeded loser returns 409", func(t *testing.T) {
		tagID := database.MustCreateTag(t, env.client.Queries, "fold handler seeded")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET seeded = true WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "mark seeded")

		w := fold(FoldTagRequest{Alias: "fold handler seeded", Canonical: "fold handler canonical"})
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
		if !strings.Contains(w.Body.String(), "Seeded values cannot be folded") {
			t.Errorf("body = %q, want the seeded refusal", w.Body.String())
		}

		if _, err := env.client.Queries.GetTagByName(ctx, "fold handler seeded"); err != nil {
			t.Errorf("the seeded loser must survive a refused fold: %v", err)
		}
	})

	t.Run("blank names return 400", func(t *testing.T) {
		testutil.AssertEqual(t,
			fold(FoldTagRequest{Alias: "", Canonical: "fold handler canonical"}).Code,
			http.StatusBadRequest, "status")
	})

	t.Run("a malformed body returns 400", func(t *testing.T) {
		w := rec()
		h.FoldTag(w, req(t, "POST", "/api/v1/tags/fold", []byte("not json")))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})
}

// TestRetireTag pins the soft-delete endpoint: the row goes without a blocklist entry, a promoted tag
// is refused so only Demote drops standing, and an unknown id answers 404.
func TestRetireTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	retire := func(id string) *httptest.ResponseRecorder {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/"+id+"/retire", nil)
		r.SetPathValue("id", id)
		h.RetireTag(w, r)
		return w
	}

	t.Run("retires a provisional value without blocklisting it", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "retire handler value")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")

		testutil.AssertEqual(t, retire(fmt.Sprintf("%d", id)).Code, http.StatusNoContent, "status")
		if _, err := env.client.Queries.GetTagByName(ctx, "retire handler value"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the row should be gone, got err %v", err)
		}
		var blocked int
		testutil.AssertNoError(t,
			env.client.DB().QueryRowContext(ctx,
				"SELECT count(*) FROM deleted_tag WHERE name = $1", "retire handler value").Scan(&blocked),
			"count blocklist rows")
		testutil.AssertEqual(t, blocked, 0, "the name stays eligible for enrichment")
	})

	t.Run("a promoted value returns 409", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "retire handler promoted")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set standing")

		testutil.AssertEqual(t, retire(fmt.Sprintf("%d", id)).Code, http.StatusConflict, "status")
		if _, err := env.client.Queries.GetTagByName(ctx, "retire handler promoted"); err != nil {
			t.Errorf("a promoted value must survive a retire: %v", err)
		}
	})

	t.Run("not found returns 404", func(t *testing.T) {
		testutil.AssertEqual(t, retire("999999").Code, http.StatusNotFound, "status")
	})

	t.Run("invalid id returns 400", func(t *testing.T) {
		testutil.AssertEqual(t, retire("abc").Code, http.StatusBadRequest, "status")
	})
}

// TestAcceptTag pins the accept endpoint: a bare deferral answers 204 and stamps the acceptance,
// every guard answers 409 with a JSON error body the queue surfaces verbatim, and an unknown or
// malformed id answers 404/400.
func TestAcceptTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	accept := func(id string) *httptest.ResponseRecorder {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/"+id+"/accept", nil)
		r.SetPathValue("id", id)
		h.AcceptTag(w, r)
		return w
	}
	assertConflict := func(t *testing.T, w *httptest.ResponseRecorder, wantError string) {
		t.Helper()
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("409 body must be JSON: %v", err)
		}
		testutil.AssertEqual(t, body["error"], wantError, "conflict error text")
	}
	seedDeferred := func(t *testing.T, name, outcome string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, env.client.Queries, name)
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		docID := database.CreateUniqueDocument(t, env.client.Queries, name)
		database.MustInsertTagQualityEvent(t, env.client.Queries, docID, name,
			`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":false}`,
			outcome, analyzer.TagQualityVersion)
		return id
	}

	t.Run("accepting a bare deferral answers 204 and stamps accepted_at", func(t *testing.T) {
		id := seedDeferred(t, "accept handler value", "defer")

		testutil.AssertEqual(t, accept(fmt.Sprintf("%d", id)).Code, http.StatusNoContent, "status")
		var stamped bool
		testutil.AssertNoError(t,
			env.client.DB().QueryRowContext(ctx,
				"SELECT accepted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&stamped),
			"read accepted_at")
		testutil.AssertEqual(t, stamped, true, "accepted_at stamped")
	})

	t.Run("a promoted value answers 409", func(t *testing.T) {
		id := seedDeferred(t, "accept handler promoted", "defer")
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id); err != nil {
			t.Fatalf("set standing: %v", err)
		}

		assertConflict(t, accept(fmt.Sprintf("%d", id)), "Tag is already promoted")
	})

	t.Run("an already accepted value answers 409", func(t *testing.T) {
		id := seedDeferred(t, "accept handler twice", "defer")
		testutil.AssertEqual(t, accept(fmt.Sprintf("%d", id)).Code, http.StatusNoContent, "first accept")

		assertConflict(t, accept(fmt.Sprintf("%d", id)), "Tag is already accepted")
	})

	t.Run("a non-deferred verdict answers 409", func(t *testing.T) {
		id := seedDeferred(t, "accept handler admitted", "admit")

		assertConflict(t, accept(fmt.Sprintf("%d", id)), "Tag is not deferred to review")
	})

	t.Run("a held value answers 409", func(t *testing.T) {
		id := seedDeferred(t, "accept handler held", "defer")
		docID := database.CreateUniqueDocument(t, env.client.Queries, "accept handler held hold")
		if _, err := env.client.DB().ExecContext(ctx, `
			INSERT INTO tag_composition_event
			    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
			VALUES ($1, $2, '[]'::jsonb, 'keep', $3, $4, now())`,
			docID, "accept handler held", tags.CompositionReasonSplitDefer, analyzer.TagSplitVersion); err != nil {
			t.Fatalf("seed composition event: %v", err)
		}

		assertConflict(t, accept(fmt.Sprintf("%d", id)), "Another review concern still holds this tag")
	})

	t.Run("not found answers 404", func(t *testing.T) {
		testutil.AssertEqual(t, accept("999999").Code, http.StatusNotFound, "status")
	})

	t.Run("invalid id answers 400", func(t *testing.T) {
		testutil.AssertEqual(t, accept("abc").Code, http.StatusBadRequest, "status")
	})
}

func TestKeepDemotedTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	keepDemoted := func(id string) *httptest.ResponseRecorder {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/"+id+"/keep-demoted", nil)
		r.SetPathValue("id", id)
		h.KeepDemotedTag(w, r)
		return w
	}
	assertConflict := func(t *testing.T, w *httptest.ResponseRecorder, wantError string) {
		t.Helper()
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("409 body must be JSON: %v", err)
		}
		testutil.AssertEqual(t, body["error"], wantError, "conflict error text")
	}
	seedDemoted := func(t *testing.T, name string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, env.client.Queries, name)
		if _, err := env.client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = NULL, demoted_at = now(), demoted_reason = 'mass_decay' WHERE id = $1", id); err != nil {
			t.Fatalf("seed the demotion: %v", err)
		}
		return id
	}

	t.Run("keeping a demoted value answers 204 and stamps kept_demoted_at", func(t *testing.T) {
		id := seedDemoted(t, "keep demoted handler value")

		testutil.AssertEqual(t, keepDemoted(fmt.Sprintf("%d", id)).Code, http.StatusNoContent, "status")
		var stamped bool
		testutil.AssertNoError(t,
			env.client.DB().QueryRowContext(ctx,
				"SELECT kept_demoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&stamped),
			"read kept_demoted_at")
		testutil.AssertEqual(t, stamped, true, "kept_demoted_at stamped")
	})

	t.Run("a promoted value answers 409", func(t *testing.T) {
		id := seedDemoted(t, "keep demoted handler promoted")
		if _, err := env.client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = now(), demoted_at = NULL, demoted_reason = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set standing: %v", err)
		}

		assertConflict(t, keepDemoted(fmt.Sprintf("%d", id)), "Tag is not demoted")
	})

	t.Run("an operator demotion answers 409", func(t *testing.T) {
		id := seedDemoted(t, "keep demoted handler operator")
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET demoted_reason = 'operator' WHERE id = $1", id); err != nil {
			t.Fatalf("re-stamp the demotion: %v", err)
		}

		assertConflict(t, keepDemoted(fmt.Sprintf("%d", id)), "Operator demotions are never re-derived")
	})

	t.Run("an accepted value answers 409", func(t *testing.T) {
		id := seedDemoted(t, "keep demoted handler accepted")
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET accepted_at = now() WHERE id = $1", id); err != nil {
			t.Fatalf("set acceptance: %v", err)
		}

		assertConflict(t, keepDemoted(fmt.Sprintf("%d", id)), "Tag is accepted and awaiting promotion")
	})

	t.Run("a kept-demoted value answers 409", func(t *testing.T) {
		id := seedDemoted(t, "keep demoted handler twice")
		testutil.AssertEqual(t, keepDemoted(fmt.Sprintf("%d", id)).Code, http.StatusNoContent, "first keep")

		assertConflict(t, keepDemoted(fmt.Sprintf("%d", id)), "Tag is already kept demoted")
	})

	t.Run("not found answers 404", func(t *testing.T) {
		testutil.AssertEqual(t, keepDemoted("999999").Code, http.StatusNotFound, "status")
	})

	t.Run("invalid id answers 400", func(t *testing.T) {
		testutil.AssertEqual(t, keepDemoted("abc").Code, http.StatusBadRequest, "status")
	})
}

// TestSeparateTag pins the separation endpoint: a held value answers 204 and its hold clears, a
// promoted value and a value without a hold answer 409, and an unknown or malformed id answers
// 404/400 without touching the store.
func TestSeparateTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	separate := func(id string) *httptest.ResponseRecorder {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/"+id+"/separate", nil)
		r.SetPathValue("id", id)
		h.SeparateTag(w, r)
		return w
	}
	assertConflict := func(t *testing.T, w *httptest.ResponseRecorder, wantError string) {
		t.Helper()
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("409 body must be JSON: %v", err)
		}
		testutil.AssertEqual(t, body["error"], wantError, "conflict error text")
	}
	seedHeld := func(t *testing.T, anchor, name string) int64 {
		t.Helper()
		database.MustCreateTag(t, env.client.Queries, anchor)
		id := database.MustCreateTag(t, env.client.Queries, name)
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		if _, err := env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
			Kind:           tags.IdentityKindFoldGate,
			Candidate:      name,
			Criteria:       []byte(`{"proposed_fold":"` + anchor + `"}`),
			Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
			RuleSetVersion: tags.IdentityRuleSetVersion,
		}); err != nil {
			t.Fatalf("seed refused fold: %v", err)
		}
		return id
	}
	holds := func(t *testing.T, name string) bool {
		t.Helper()
		held, err := tags.IdentityHeldNames(ctx, env.client.Queries, []string{name})
		testutil.AssertNoError(t, err, "identity holds")
		return len(held) > 0
	}

	t.Run("separating a held value answers 204 and clears the hold", func(t *testing.T) {
		id := seedHeld(t, "separate handler anchor", "separate handler value")

		testutil.AssertEqual(t, separate(fmt.Sprintf("%d", id)).Code, http.StatusNoContent, "status")
		testutil.AssertEqual(t, holds(t, "separate handler value"), false, "hold cleared")
	})

	t.Run("a promoted value answers 409", func(t *testing.T) {
		id := seedHeld(t, "separate handler anchor p", "separate handler promoted")
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id); err != nil {
			t.Fatalf("set standing: %v", err)
		}

		assertConflict(t, separate(fmt.Sprintf("%d", id)), "Tag is already promoted")
		testutil.AssertEqual(t, holds(t, "separate handler promoted"), true, "hold untouched")
	})

	t.Run("a value without a hold answers 409", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "separate handler unheld")
		if _, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}

		assertConflict(t, separate(fmt.Sprintf("%d", id)), "No identity hold to separate from")
	})

	t.Run("not found answers 404", func(t *testing.T) {
		testutil.AssertEqual(t, separate("999999").Code, http.StatusNotFound, "status")
	})

	t.Run("invalid id answers 400", func(t *testing.T) {
		testutil.AssertEqual(t, separate("abc").Code, http.StatusBadRequest, "status")
	})
}

// TestCompositionDecision pins the operator decision endpoint: a valid split or keep answers 204, a
// compound that is no longer provisional is refused with 409, and a decision the boundary cannot
// accept answers 400 without touching the store.
func TestCompositionDecision(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	decide := func(id string, body CompositionDecisionRequest) *httptest.ResponseRecorder {
		w := rec()
		raw, err := json.Marshal(body)
		testutil.AssertNoError(t, err, "encode body")
		r := req(t, "POST", "/api/v1/tags/"+id+"/composition", raw)
		r.SetPathValue("id", id)
		h.CompositionDecision(w, r)
		return w
	}

	t.Run("a keep answers 204 and journals the decision", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "decision handler keep compound")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")

		w := decide(fmt.Sprintf("%d", id), CompositionDecisionRequest{Disposition: "keep"})
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")

		rows, err := env.client.Queries.LatestCompositionEventsForNames(ctx, []string{"decision handler keep compound"})
		testutil.AssertNoError(t, err, "read the journal")
		testutil.AssertEqual(t, len(rows), 1, "one journal row")
		testutil.AssertEqual(t, rows[0].Reason, tags.CompositionReasonOperatorKeep, "reason")
	})

	t.Run("a split answers 204 and removes the compound", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "decision handler split compound")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")

		w := decide(fmt.Sprintf("%d", id),
			CompositionDecisionRequest{Disposition: "split", Parts: []string{"decision handler part one"}})
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")

		if _, err := env.client.Queries.GetTagByName(ctx, "decision handler split compound"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the compound should be gone, got err %v", err)
		}
	})

	t.Run("a promoted compound returns 409", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "decision handler promoted compound")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set standing")

		w := decide(fmt.Sprintf("%d", id), CompositionDecisionRequest{Disposition: "keep"})
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
	})

	t.Run("a missing tag returns 404", func(t *testing.T) {
		testutil.AssertEqual(t,
			decide("999999", CompositionDecisionRequest{Disposition: "keep"}).Code,
			http.StatusNotFound, "status")
	})

	t.Run("an unknown disposition returns 400", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "decision handler bogus compound")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")

		w := decide(fmt.Sprintf("%d", id), CompositionDecisionRequest{Disposition: "bogus"})
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})

	t.Run("too many parts returns 400", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "decision handler huge compound")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")

		parts := make([]string, maxCompositionParts+1)
		for i := range parts {
			parts[i] = fmt.Sprintf("decision handler part %d", i)
		}
		w := decide(fmt.Sprintf("%d", id), CompositionDecisionRequest{Disposition: "split", Parts: parts})
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if _, err := env.client.Queries.GetTagByName(ctx, "decision handler part 0"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("no part may be created for a rejected request, got err %v", err)
		}
	})

	t.Run("an invalid id returns 400", func(t *testing.T) {
		w := rec()
		raw, err := json.Marshal(CompositionDecisionRequest{Disposition: "keep"})
		testutil.AssertNoError(t, err, "encode body")
		r := req(t, "POST", "/api/v1/tags/abc/composition", raw)
		r.SetPathValue("id", "abc")
		h.CompositionDecision(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})
}

// TestSplitTag pins the lifecycle split endpoint: a promoted compound answers 204 and is replaced by
// its parts, a seeded value answers 409, and the boundary refusals answer 404/400 without touching
// the store.
func TestSplitTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	split := func(body SplitTagRequest) *httptest.ResponseRecorder {
		w := rec()
		raw, err := json.Marshal(body)
		testutil.AssertNoError(t, err, "encode body")
		h.SplitTag(w, req(t, "POST", "/api/v1/tags/split", raw))
		return w
	}

	t.Run("a promoted compound answers 204 and is replaced by its parts", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "split handler promoted compound")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set standing")

		w := split(SplitTagRequest{Name: "split handler promoted compound", Parts: []string{"split handler part one"}})
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "status")

		if _, err := env.client.Queries.GetTagByName(ctx, "split handler promoted compound"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the compound should be gone, got err %v", err)
		}
		if _, err := env.client.Queries.GetTagByName(ctx, "split handler part one"); err != nil {
			t.Errorf("the part must exist: %v", err)
		}
	})

	t.Run("a seeded value answers 409", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "split handler seeded compound")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET seeded = true WHERE id = $1", id)
		testutil.AssertNoError(t, err, "mark seeded")

		w := split(SplitTagRequest{Name: "split handler seeded compound", Parts: []string{"split handler seeded part"}})
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
	})

	t.Run("a missing tag returns 404", func(t *testing.T) {
		w := split(SplitTagRequest{Name: "split handler missing compound", Parts: []string{"split handler missing part"}})
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "status")
	})

	t.Run("no valid parts returns 400", func(t *testing.T) {
		database.MustCreateTag(t, env.client.Queries, "split handler invalid compound")

		w := split(SplitTagRequest{Name: "split handler invalid compound", Parts: []string{"!!!"}})
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if _, err := env.client.Queries.GetTagByName(ctx, "split handler invalid compound"); err != nil {
			t.Errorf("the compound must survive an invalid split: %v", err)
		}
	})

	t.Run("a blank name returns 400", func(t *testing.T) {
		w := rec()
		raw, err := json.Marshal(SplitTagRequest{Name: "  ", Parts: []string{"split handler part"}})
		testutil.AssertNoError(t, err, "encode body")
		h.SplitTag(w, req(t, "POST", "/api/v1/tags/split", raw))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})
}

// TestSplitRuleHandlers pins the revert surface: a split leaves a rule the list endpoint shows, a revert
// answers 204 while dropping it, a second revert answers 404, and a blank name answers 400.
func TestSplitRuleHandlers(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	database.MustCreateTag(t, env.client.Queries, "split rule handler compound")
	w := rec()
	raw, err := json.Marshal(SplitTagRequest{Name: "split rule handler compound", Parts: []string{"split rule handler part"}})
	testutil.AssertNoError(t, err, "encode body")
	h.SplitTag(w, req(t, "POST", "/api/v1/tags/split", raw))
	testutil.AssertEqual(t, w.Code, http.StatusNoContent, "split status")

	revert := func(name string) *httptest.ResponseRecorder {
		w := rec()
		// the handler reads the name from the path value, so the request target stays a plain token
		r := req(t, "DELETE", "/api/v1/tags/split-rules/placeholder", nil)
		r.SetPathValue("name", name)
		h.RevertSplitRule(w, r)
		return w
	}
	findRule := func(t *testing.T) *SplitRuleResponse {
		t.Helper()
		w := rec()
		h.ListSplitRules(w, req(t, "GET", "/api/v1/tags/split-rules", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "list status")
		var list SplitRuleListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&list), "decode list")
		for i := range list.Results {
			if list.Results[i].Candidate == tags.StoredName("split rule handler compound") {
				return &list.Results[i]
			}
		}
		return nil
	}

	t.Run("the list endpoint shows the recorded rule", func(t *testing.T) {
		rule := findRule(t)
		if rule == nil {
			t.Fatal("the split must leave a rule the list endpoint shows")
		}
		testutil.AssertEqual(t, len(rule.Parts), 1, "rule parts count")
		testutil.AssertEqual(t, rule.Parts[0], "split rule handler part", "rule part")
	})

	t.Run("a revert answers 204 and removes the rule", func(t *testing.T) {
		w := revert("split rule handler compound")
		testutil.AssertEqual(t, w.Code, http.StatusNoContent, "revert status")
		if rule := findRule(t); rule != nil {
			t.Errorf("the rule should be gone after a revert, got %+v", rule)
		}
	})

	t.Run("reverting again answers 404", func(t *testing.T) {
		w := revert("split rule handler compound")
		testutil.AssertEqual(t, w.Code, http.StatusNotFound, "revert status")
	})

	t.Run("a blank name returns 400", func(t *testing.T) {
		w := revert("  ")
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "revert status")
	})
}

// TestRejudgeTag pins the re-judge endpoint: an accepted request enqueues once per tag and scope and
// answers 202, a repeat collapses into the active task, and a request with nothing to judge answers
// 409 instead of queueing noise.
func TestRejudgeTag(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	type rejudgeResponse struct {
		BatchID       string `json:"batch_id"`
		AlreadyQueued bool   `json:"already_queued"`
	}

	rejudge := func(id, scope string) *httptest.ResponseRecorder {
		w := rec()
		raw, err := json.Marshal(RejudgeTagRequest{Scope: scope})
		testutil.AssertNoError(t, err, "encode body")
		r := req(t, "POST", "/api/v1/tags/"+id+"/rejudge", raw)
		r.SetPathValue("id", id)
		h.RejudgeTag(w, r)
		return w
	}

	quality := func(t *testing.T, name string) (int64, rejudgeResponse) {
		t.Helper()
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		w := rejudge(fmt.Sprintf("%d", id), string(tags.RejudgeScopeQuality))
		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")
		var resp rejudgeResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		return id, resp
	}

	t.Run("a quality re-judge queues once per tag", func(t *testing.T) {
		id, first := quality(t, "rejudge handler unjudged")
		testutil.AssertEqual(t, first.BatchID != "", true, "batch id present")
		testutil.AssertEqual(t, first.AlreadyQueued, false, "queues on a cold queue")

		again := rejudge(fmt.Sprintf("%d", id), string(tags.RejudgeScopeQuality))
		testutil.AssertEqual(t, again.Code, http.StatusAccepted, "status")
		var second rejudgeResponse
		testutil.AssertNoError(t, json.NewDecoder(again.Body).Decode(&second), "decode")
		testutil.AssertEqual(t, second.AlreadyQueued, true, "the first re-judge is still active")
		testutil.AssertEqual(t, second.BatchID, "", "no second batch")
	})

	t.Run("a composition re-judge queues for a compound", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "rejudge bike repair")
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")

		w := rejudge(fmt.Sprintf("%d", id), string(tags.RejudgeScopeComposition))
		testutil.AssertEqual(t, w.Code, http.StatusAccepted, "status")
		var resp rejudgeResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.BatchID != "", true, "batch id present")
	})

	t.Run("a single-word tag has nothing to compose", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "rejudgesingle")
		w := rejudge(fmt.Sprintf("%d", id), string(tags.RejudgeScopeComposition))
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
	})

	t.Run("a judged tag has nothing to re-judge", func(t *testing.T) {
		id, _ := quality(t, "rejudge handler judged")
		docID := database.CreateUniqueDocument(t, env.client.Queries, "rejudge handler judged doc")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		tag, err := env.client.Queries.GetTag(ctx, id)
		testutil.AssertNoError(t, err, "read the tag")
		_, err = env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       tag.Name,
			Criteria:      json.RawMessage(`{"atomic":false}`),
			Pass:          false,
			VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		})
		testutil.AssertNoError(t, err, "insert the quality event")

		w := rejudge(fmt.Sprintf("%d", id), string(tags.RejudgeScopeQuality))
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
	})

	t.Run("an unknown scope returns 400", func(t *testing.T) {
		id := database.MustCreateTag(t, env.client.Queries, "rejudge handler bad scope")
		testutil.AssertEqual(t, rejudge(fmt.Sprintf("%d", id), "bogus").Code, http.StatusBadRequest, "status")
	})

	t.Run("an unknown tag returns 404", func(t *testing.T) {
		testutil.AssertEqual(t, rejudge("999999", string(tags.RejudgeScopeQuality)).Code, http.StatusNotFound, "status")
	})

	t.Run("an invalid id returns 400", func(t *testing.T) {
		testutil.AssertEqual(t, rejudge("abc", string(tags.RejudgeScopeQuality)).Code, http.StatusBadRequest, "status")
	})
}

// TestListProvisionalStateFilter pins the state contract the compact filter bar sends: every value
// narrows rows and total to exactly the fixtures carrying it, journal-backed states read the seeded
// identity and composition rows (including a degraded keep whose criteria version was superseded),
// values combine as alternatives, facets count the base set under the canonical vocabulary, and
// unknown values fail at the boundary.
func TestListProvisionalStateFilter(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	database.MustCreateTag(t, env.client.Queries, "state filter anchor")
	docID := database.CreateUniqueDocument(t, env.client.Queries, "state filter doc")

	seed := func(name string) int64 {
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		return id
	}
	seedVerdict := func(id int64, criteria string, pass bool, outcome string) {
		row, err := env.client.Queries.GetTag(ctx, id)
		testutil.AssertNoError(t, err, "read fixture tag")
		_, err = env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       row.Name,
			Criteria:      json.RawMessage(criteria),
			Pass:          pass,
			Outcome:       sql.NullString{String: outcome, Valid: outcome != ""},
			VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		})
		testutil.AssertNoError(t, err, "insert quality event")
	}
	allPass := `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`
	allDefer := `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":true}`

	deferredID := seed("state filter deferred")
	seedVerdict(deferredID, allDefer, false, "")
	admitID := seed("state filter admit")
	seedVerdict(admitID, allPass, true, "admit")
	acceptedID := seed("state filter accepted")
	seedVerdict(acceptedID, allDefer, false, "")
	demotedID := seed("state filter demoted")
	seedVerdict(demotedID, allPass, true, "admit")

	// the acceptance must postdate the verdict for the waiver to count as active
	_, err := env.client.DB().ExecContext(ctx,
		"UPDATE tag SET accepted_at = now() + interval '1 second' WHERE id = $1", acceptedID)
	testutil.AssertNoError(t, err, "accept the deferral")
	_, err = env.client.DB().ExecContext(ctx,
		"UPDATE tag SET demoted_at = now(), demoted_reason = 'mass_decay' WHERE id = $1", demotedID)
	testutil.AssertNoError(t, err, "demote the admitted tag")

	heldID := seed("state filter held")
	pendingID := seed("state filter pending")
	staleID := seed("state filter stale degraded")
	splitID := seed("state filter split")

	_, err = env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "state filter held",
		Criteria:       json.RawMessage(`{"proposed_fold":"state filter anchor"}`),
		Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
		Model:          sql.NullString{String: "test-judge", Valid: true},
		RuleSetVersion: tags.IdentityRuleSetVersion,
	})
	testutil.AssertNoError(t, err, "seed refused fold gate")

	_, err = env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "state filter pending",
		Criteria:       json.RawMessage(`{"proposed_fold":"state filter anchor"}`),
		RuleSetVersion: tags.IdentityRuleSetVersion,
	})
	testutil.AssertNoError(t, err, "seed unresolved identity judgment")

	tx, err := env.client.BeginTx(ctx, nil)
	testutil.AssertNoError(t, err, "begin tx")
	plan := tags.Plan{Composition: []tags.CompositionRow{{
		DocumentID:      docID,
		Candidate:       "state filter split",
		Disposition:     tags.CompositionKeep,
		Reason:          tags.CompositionReasonSplitDefer,
		CriteriaVersion: analyzer.TagSplitVersion,
		Model:           "test-judge",
	}}}
	_, _, err = env.tagSvc.CreatePlannedTx(ctx, env.client.WithTx(tx), plan, false, "auto")
	testutil.AssertNoError(t, err, "write composition events")
	testutil.AssertNoError(t, tx.Commit(), "commit composition events")

	// A degraded keep written under a superseded criteria version reads as degraded rather than
	// split hold: the current-version hold is gone, but the unversioned latest reason still says
	// no judge ever answered, which is what queues the re-judge.
	err = env.client.Queries.InsertTagCompositionEvent(ctx, database.InsertTagCompositionEventParams{
		DocumentID:      sql.NullInt64{Int64: docID, Valid: true},
		Candidate:       "state filter stale degraded",
		Parts:           json.RawMessage("[]"),
		Disposition:     string(tags.CompositionKeep),
		Reason:          tags.CompositionReasonJudgeUnavailable,
		CriteriaVersion: analyzer.TagSplitVersion + "-superseded",
	})
	testutil.AssertNoError(t, err, "seed stale degraded keep")

	fixtures := []int64{deferredID, admitID, acceptedID, demotedID, heldID, splitID, pendingID, staleID}
	inList := func(results []ProvisionalTagResponse, id int64) bool {
		for _, r := range results {
			if r.ID == id {
				return true
			}
		}
		return false
	}
	inWant := func(want []int64, id int64) bool {
		return slices.Contains(want, id)
	}

	cases := []struct {
		name  string
		state string
		want  []int64
	}{
		{name: "identity hold", state: "identity_hold", want: []int64{heldID}},
		{name: "identity pending", state: "identity_pending", want: []int64{pendingID}},
		{name: "split hold", state: "split_hold", want: []int64{splitID}},
		{name: "degraded composition", state: "degraded", want: []int64{staleID}},
		{name: "bare deferral needs the decision", state: "needs_decision", want: []int64{deferredID}},
		{name: "accepted deferral", state: "accepted", want: []int64{acceptedID}},
		{name: "demoted", state: "demoted", want: []int64{demotedID}},
		{name: "unblocked covers admitted and accepted", state: "unblocked", want: []int64{admitID, acceptedID}},
		{
			name:  "no verdict covers the unjudged",
			state: "no_verdict",
			want:  []int64{heldID, splitID, pendingID, staleID},
		},
		{
			name:  "admission survives a demotion",
			state: "admitted",
			want:  []int64{admitID, demotedID},
		},
		{name: "deferred drops the accepted deferral", state: "deferred", want: []int64{deferredID}},
		{name: "rejected has no fixture here", state: "rejected", want: nil},
		{name: "values combine as alternatives", state: "identity_hold,split_hold", want: []int64{heldID, splitID}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := rec()
			h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?state="+tc.state, nil))
			testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

			var resp ProvisionalTagListResponse
			testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
			if resp.Total != int64(len(tc.want)) {
				t.Errorf("total = %d, want %d", resp.Total, len(tc.want))
			}
			for _, id := range fixtures {
				got := inList(resp.Results, id)
				want := inWant(tc.want, id)
				if got != want {
					t.Errorf("fixture %d: present = %t, want %t", id, got, want)
				}
			}
		})
	}

	t.Run("unknown state is rejected", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?state=bogus", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
		if !strings.Contains(w.Body.String(), "Invalid state filter") {
			t.Errorf("body = %q, want the state error", w.Body.String())
		}
	})

	t.Run("repeated state keys combine as alternatives", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?state=identity_hold&state=split_hold", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		if resp.Total != int64(2) {
			t.Errorf("total = %d, want 2", resp.Total)
		}
		for _, id := range fixtures {
			got := inList(resp.Results, id)
			want := id == heldID || id == splitID
			if got != want {
				t.Errorf("fixture %d: present = %t, want %t", id, got, want)
			}
		}
	})

	t.Run("facets count the base set under the canonical vocabulary", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?facets=true", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(len(fixtures)), "base total")
		testutil.AssertEqual(t, resp.StateValues, curation.ProvisionalStateValues(), "state values")
		testutil.AssertEqual(t, resp.StateFacets, map[string]int64{
			"no_verdict":       4,
			"admitted":         2,
			"deferred":         1,
			"accepted":         1,
			"identity_pending": 1,
			"identity_hold":    1,
			"split_hold":       1,
			"degraded":         1,
			"demoted":          1,
			"needs_decision":   1,
			"unblocked":        2,
		}, "state facets")
	})

	t.Run("facets ignore the state filter", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?state=deferred&facets=true", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "states narrow the total")
		if resp.StateFacets["admitted"] != 2 {
			t.Errorf("facet admitted = %d, want the base-set count 2 while the total is narrowed", resp.StateFacets["admitted"])
		}
	})

	t.Run("state values are served without facets", func(t *testing.T) {
		w := rec()
		h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var raw map[string]json.RawMessage
		testutil.AssertNoError(t, json.Unmarshal(w.Body.Bytes(), &raw), "decode keys")
		if _, ok := raw["state_values"]; !ok {
			t.Error("response must always carry state_values")
		}
		if _, ok := raw["state_facets"]; ok {
			t.Error("state_facets must stay absent unless facets are requested")
		}
	})
}

// TestListProvisionalCounts pins the counts endpoint the Review state menu and the New tags badge read:
// it serves the filtered total and the queue-level pending identity count without a page, and the facet
// counts stay base-set while total narrows by the selected states, like the list endpoint's contract.
func TestListProvisionalCounts(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "counts doc")
	seed := func(name string) int64 {
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		return id
	}
	seedVerdict := func(name, criteria string, pass bool, outcome string) {
		seed(name)
		_, err := env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       name,
			Criteria:      json.RawMessage(criteria),
			Pass:          pass,
			Outcome:       sql.NullString{String: outcome, Valid: outcome != ""},
			VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		})
		testutil.AssertNoError(t, err, "insert quality event")
	}

	seedVerdict("counts admitted", `{"defer":false}`, true, "admit")
	seedVerdict("counts deferred", `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":true}`, false, "")
	seed("counts unjudged")

	_, err := env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "counts pending identity",
		Criteria:       json.RawMessage(`{"proposed_fold":"counts admitted"}`),
		RuleSetVersion: tags.IdentityRuleSetVersion,
	})
	testutil.AssertNoError(t, err, "seed pending identity judgment")

	t.Run("total and pending count without facets", func(t *testing.T) {
		w := rec()
		h.ListProvisionalCounts(w, req(t, "GET", "/api/v1/tags/provisional/counts", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var raw map[string]json.RawMessage
		testutil.AssertNoError(t, json.Unmarshal(w.Body.Bytes(), &raw), "decode keys")
		if _, ok := raw["state_facets"]; ok {
			t.Error("state_facets must stay absent unless facets are requested")
		}
		var resp ProvisionalTagCountsResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(3), "base total")
		testutil.AssertEqual(t, resp.PendingIdentityTotal, int64(1), "pending identity total")
	})

	t.Run("facets count the base set while total narrows", func(t *testing.T) {
		w := rec()
		h.ListProvisionalCounts(w, req(t, "GET", "/api/v1/tags/provisional/counts?state=deferred&facets=true", nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

		var resp ProvisionalTagCountsResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		testutil.AssertEqual(t, resp.Total, int64(1), "state-narrowed total")
		testutil.AssertEqual(t, resp.StateFacets, map[string]int64{
			"no_verdict":     1,
			"admitted":       1,
			"deferred":       1,
			"needs_decision": 1,
			"unblocked":      1,
		}, "state facets")
	})

	t.Run("invalid state fails at the boundary", func(t *testing.T) {
		w := rec()
		h.ListProvisionalCounts(w, req(t, "GET", "/api/v1/tags/provisional/counts?state=bogus", nil))
		testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "status")
	})
}

// TestListProvisionalFloorReachedHolds pins that the per-row recovery signal applies the holds: a held row
// must report no floor-reached recovery action while an unheld row does.
func TestListProvisionalFloorReachedHolds(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	cfg := config.DefaultConfig("/tmp/test")
	cfg.Enricher.TagReconcile.RecurrenceFloor = 1
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return cfg }, env.logger)

	database.MustCreateTag(t, env.client.Queries, "floor flag anchor")
	docID := database.CreateUniqueDocument(t, env.client.Queries, "floor flag doc")

	seed := func(name string) int64 {
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		row, err := env.client.Queries.GetTag(ctx, id)
		testutil.AssertNoError(t, err, "read fixture tag")
		_, err = env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       row.Name,
			Criteria:      json.RawMessage(`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":true}`),
			Pass:          false,
			Outcome:       sql.NullString{String: "defer", Valid: true},
			VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		})
		testutil.AssertNoError(t, err, "insert quality event")
		_, err = env.client.DB().ExecContext(ctx,
			"UPDATE tag SET demoted_at = now(), demoted_reason = 'mass_decay' WHERE id = $1", id)
		testutil.AssertNoError(t, err, "demote fixture")
		return id
	}

	heldID := seed("floor flag held")
	openID := seed("floor flag open")
	_, err := env.client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "floor flag held",
		Criteria:       json.RawMessage(`{"proposed_fold":"floor flag anchor"}`),
		Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
		RuleSetVersion: tags.IdentityRuleSetVersion,
	})
	testutil.AssertNoError(t, err, "seed refused fold gate")

	w := rec()
	h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional?q=floor%20flag", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	flags := make(map[int64]bool, len(resp.Results))
	for _, row := range resp.Results {
		flags[row.ID] = row.FloorReached
	}
	testutil.AssertEqual(t, flags[openID], true, "unheld row reaches the floor")
	testutil.AssertEqual(t, flags[heldID], false, "held row withholds the recovery actions")
}

// TestListProvisionalOutOfRangePageKeepsTotal pins the recovery path for an out-of-range page: when
// the window total has no row to ride on, the handler must recover it so the UI pager lands on the
// correct last page instead of snapping to page zero.
func TestListProvisionalOutOfRangePageKeepsTotal(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "page recovery doc")
	for _, name := range []string{"page recovery one", "page recovery two"} {
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
	}

	get := func(path string) ProvisionalTagListResponse {
		t.Helper()
		w := rec()
		h.ListProvisional(w, req(t, "GET", path, nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		return resp
	}

	first := get("/api/v1/tags/provisional?limit=1")
	testutil.AssertEqual(t, first.Total, int64(2), "first page total")
	testutil.AssertEqual(t, len(first.Results), 1, "first page rows")

	empty := get("/api/v1/tags/provisional?limit=1&offset=5")
	testutil.AssertEqual(t, empty.Total, int64(2), "out-of-range total")
	testutil.AssertEqual(t, len(empty.Results), 0, "out-of-range rows")
}

// TestListProvisionalCompositionAction pins the actionability class the queue derives from each
// journal row: it is what drives which inline actions an entry offers, so a policy change in Go must
// surface here.
func TestListProvisionalCompositionAction(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	cases := []struct {
		name        string
		disposition tags.CompositionDisposition
		reason      string
		reading     *tags.CompositionReading
		want        tags.CompositionAction
	}{
		{"action undecided split hold", tags.CompositionKeep, tags.CompositionReasonSplitDefer, nil, tags.CompositionActionUndecided},
		{"action reconstructible named unit keep is final", tags.CompositionKeep, tags.CompositionReasonNamedUnitReconstructible, nil, ""},
		{"action decided drop", tags.CompositionDrop, tags.CompositionReasonNoDimension, nil, tags.CompositionActionDrop},
		{"action degraded keep", tags.CompositionKeep, tags.CompositionReasonJudgeUnavailable, nil, tags.CompositionActionDegraded},
		{"action final keep", tags.CompositionKeep, tags.CompositionReasonOperatorKeep, nil, ""},
		{"action substrate relational keep applies parts", tags.CompositionKeep, tags.CompositionReasonRelationalKeep,
			&tags.CompositionReading{Source: tags.ReconstructibilitySourceSubstrate}, tags.CompositionActionKeep},
	}

	rows := make([]tags.CompositionRow, 0, len(cases))
	for _, tc := range cases {
		id := database.MustCreateTag(t, env.client.Queries, tc.name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		docID := database.CreateUniqueDocument(t, env.client.Queries, tc.name+" doc")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		_, err = env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       tc.name,
			Criteria:      json.RawMessage(`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":true}`),
			VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		})
		testutil.AssertNoError(t, err, "seed deferring verdict")
		row := tags.CompositionRow{
			DocumentID:      docID,
			Candidate:       tc.name,
			Disposition:     tc.disposition,
			Reason:          tc.reason,
			CriteriaVersion: analyzer.TagSplitVersion,
			Reading:         tc.reading,
		}
		if tc.reason != tags.CompositionReasonJudgeUnavailable {
			row.Model = "test-judge"
		}
		rows = append(rows, row)
	}
	testutil.AssertNoError(t, env.tagSvc.RecordCompositionEvidence(ctx, rows), "write composition events")

	w := rec()
	h.ListProvisional(w, req(t, "GET", "/api/v1/tags/provisional", nil))
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var resp ProvisionalTagListResponse
	testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	byName := make(map[string]ProvisionalTagResponse, len(resp.Results))
	for _, result := range resp.Results {
		byName[result.Name] = result
	}
	for _, tc := range cases {
		row, ok := byName[tc.name]
		if !ok {
			t.Errorf("tag %q missing from the queue", tc.name)
			continue
		}
		testutil.AssertEqual(t, row.CompositionAction, tc.want, "action for "+tc.name)
	}
}

// TestTagListAliases pins the alias surfacing on the listing: each row carries its recorded aliases
// with the seeded flag, and a name search marks the alias whose text the query matched.
func TestTagListAliases(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	database.MustCreateTag(t, env.client.Queries, "alias list canonical")
	database.MustCreateTag(t, env.client.Queries, "alias list loser")
	_, _, err := env.tagSvc.Fold(ctx, "alias list loser", "alias list canonical")
	testutil.AssertNoError(t, err, "fold")
	_, err = env.client.DB().ExecContext(ctx,
		"UPDATE tag_alias SET seeded = true WHERE alias_name = $1", "alias list loser")
	testutil.AssertNoError(t, err, "mark seeded")

	list := func(q string) TagListResponse {
		target := "/api/v1/tags"
		if q != "" {
			target += "?q=" + url.QueryEscape(q)
		}
		w := rec()
		h.List(w, req(t, "GET", target, nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "list status")
		var resp TagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		return resp
	}
	find := func(resp TagListResponse, name string) (TagResponse, bool) {
		for i := range resp.Results {
			if resp.Results[i].Name == name {
				return resp.Results[i], true
			}
		}
		return TagResponse{}, false
	}

	t.Run("the unfiltered listing carries each alias with its seeded flag", func(t *testing.T) {
		row, ok := find(list(""), "alias list canonical")
		if !ok {
			t.Fatal("canonical tag missing from the listing")
		}
		testutil.AssertEqual(t, len(row.Aliases), 1, "one alias")
		testutil.AssertEqual(t, row.Aliases[0].Name, "alias list loser", "alias name")
		testutil.AssertEqual(t, row.Aliases[0].Seeded, true, "seeded flag")
		testutil.AssertEqual(t, row.MatchedAlias, "", "no search, no match")
	})

	t.Run("a name search marks the alias the query matched", func(t *testing.T) {
		row, ok := find(list("alias list lo"), "alias list canonical")
		if !ok {
			t.Fatal("canonical tag missing from the alias search")
		}
		testutil.AssertEqual(t, row.MatchedAlias, "alias list loser", "matched alias")
	})

	t.Run("a direct name match carries no alias hint", func(t *testing.T) {
		row, ok := find(list("alias list c"), "alias list canonical")
		if !ok {
			t.Fatal("canonical tag missing from the name search")
		}
		testutil.AssertEqual(t, row.MatchedAlias, "", "matched alias")
	})

	t.Run("a name search matches a substring of the name", func(t *testing.T) {
		row, ok := find(list("list can"), "alias list canonical")
		if !ok {
			t.Fatal("canonical tag missing from the substring search")
		}
		testutil.AssertEqual(t, row.MatchedAlias, "", "a direct name match carries no alias hint")
	})

	t.Run("the alias hint matches text anywhere in the alias", func(t *testing.T) {
		// "st los" starts neither the canonical name nor the alias head, so only a
		// contains match can surface this row and the hint.
		row, ok := find(list("st los"), "alias list canonical")
		if !ok {
			t.Fatal("canonical tag missing from the alias substring search")
		}
		testutil.AssertEqual(t, row.MatchedAlias, "alias list loser", "matched alias")
	})
}

// TestRemoveAliasEndpoint pins the removal status contract: 204 for a live mapping, 409 for a seeded
// one the seeder would restore, and 404 for an absent name.
func TestRemoveAliasEndpoint(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	remove := func(name string) *httptest.ResponseRecorder {
		w := rec()
		r := req(t, "DELETE", "/api/v1/tags/aliases/placeholder", nil)
		r.SetPathValue("name", name)
		h.RemoveAlias(w, r)
		return w
	}

	t.Run("removes a live mapping", func(t *testing.T) {
		database.MustCreateTag(t, env.client.Queries, "alias remove canonical")
		database.MustCreateTag(t, env.client.Queries, "alias remove loser")
		_, _, err := env.tagSvc.Fold(ctx, "alias remove loser", "alias remove canonical")
		testutil.AssertNoError(t, err, "fold")

		testutil.AssertEqual(t, remove("alias remove loser").Code, http.StatusNoContent, "status")
		if _, err := env.client.Queries.GetTagAliasByName(ctx, "alias remove loser"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the alias row should be gone, got err %v", err)
		}
	})

	t.Run("a seeded mapping returns 409", func(t *testing.T) {
		database.MustCreateTag(t, env.client.Queries, "alias seeded canonical")
		database.MustCreateTag(t, env.client.Queries, "alias seeded loser")
		_, _, err := env.tagSvc.Fold(ctx, "alias seeded loser", "alias seeded canonical")
		testutil.AssertNoError(t, err, "fold")
		_, err = env.client.DB().ExecContext(ctx,
			"UPDATE tag_alias SET seeded = true WHERE alias_name = $1", "alias seeded loser")
		testutil.AssertNoError(t, err, "mark seeded")

		w := remove("alias seeded loser")
		testutil.AssertEqual(t, w.Code, http.StatusConflict, "status")
		if !strings.Contains(w.Body.String(), "Seeded aliases cannot be removed") {
			t.Errorf("body = %q, want the seeded refusal", w.Body.String())
		}
		if _, err := env.client.Queries.GetTagAliasByName(ctx, "alias seeded loser"); err != nil {
			t.Errorf("a refused removal may not delete the mapping: %v", err)
		}
	})

	t.Run("an absent name returns 404", func(t *testing.T) {
		testutil.AssertEqual(t, remove("ghost alias remove").Code, http.StatusNotFound, "status")
	})
}

// TestPromoteAliasEndpoint pins the promotion status contract: 201 with the created tag, 404 for an
// absent mapping, and 400 for a blank name.
func TestPromoteAliasEndpoint(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	promote := func(name string) *httptest.ResponseRecorder {
		w := rec()
		r := req(t, "POST", "/api/v1/tags/aliases/placeholder/promote", nil)
		r.SetPathValue("name", name)
		h.PromoteAlias(w, r)
		return w
	}

	t.Run("promotes a mapping into its own tag", func(t *testing.T) {
		database.MustCreateTag(t, env.client.Queries, "alias promote canonical")
		database.MustCreateTag(t, env.client.Queries, "alias promote loser")
		_, _, err := env.tagSvc.Fold(ctx, "alias promote loser", "alias promote canonical")
		testutil.AssertNoError(t, err, "fold")

		w := promote("alias promote loser")
		testutil.AssertEqual(t, w.Code, http.StatusCreated, "status")
		var created TagResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&created), "decode")
		testutil.AssertEqual(t, created.Name, "alias promote loser", "the created tag keeps the alias name")

		if _, err := env.client.Queries.GetTagAliasByName(ctx, "alias promote loser"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the alias row should be gone, got err %v", err)
		}
		if _, err := env.client.Queries.GetTagByName(ctx, "alias promote loser"); err != nil {
			t.Errorf("the promoted name must exist as a tag: %v", err)
		}
	})

	t.Run("an absent mapping returns 404", func(t *testing.T) {
		testutil.AssertEqual(t, promote("ghost alias promote").Code, http.StatusNotFound, "status")
	})

	t.Run("a blank name returns 400", func(t *testing.T) {
		testutil.AssertEqual(t, promote("").Code, http.StatusBadRequest, "status")
	})
}

// TestListProvisionalProxyKeepFacets pins the observable facet shift: a deferred compound whose latest
// composition row is a relational keep on the promoted-parts proxy is neither a review hold nor a
// composition action — the store-maturity wait leaves it in needs_decision, while a substrate relational
// keep on the same verdict still holds for review and offers the keep action.
func TestListProvisionalProxyKeepFacets(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge, func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "proxy facet doc")
	seed := func(name string, reading tags.CompositionReading) int64 {
		t.Helper()
		id := database.MustCreateTag(t, env.client.Queries, name)
		_, err := env.client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, env.client.Queries, docID, id)
		row, err := env.client.Queries.GetTag(ctx, id)
		testutil.AssertNoError(t, err, "read fixture tag")
		_, err = env.client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       row.Name,
			Criteria:      json.RawMessage(`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":true}`),
			Pass:          false,
			VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		})
		testutil.AssertNoError(t, err, "seed deferring verdict")
		testutil.AssertNoError(t, env.tagSvc.RecordCompositionEvidence(ctx, []tags.CompositionRow{{
			DocumentID:      docID,
			Candidate:       name,
			Disposition:     tags.CompositionKeep,
			Reason:          tags.CompositionReasonRelationalKeep,
			CriteriaVersion: analyzer.TagSplitVersion,
			Reading:         &reading,
			Model:           "test-judge",
		}}), "seed relational keep")
		return id
	}

	proxyID := seed("proxy facet provisional", tags.CompositionReading{Source: tags.ReconstructibilitySourceProxy})
	substrateID := seed("substrate facet provisional", tags.CompositionReading{Source: tags.ReconstructibilitySourceSubstrate})

	find := func(resp ProvisionalTagListResponse, id int64) (ProvisionalTagResponse, bool) {
		for _, r := range resp.Results {
			if r.ID == id {
				return r, true
			}
		}
		return ProvisionalTagResponse{}, false
	}
	list := func(state string) ProvisionalTagListResponse {
		t.Helper()
		target := "/api/v1/tags/provisional?facets=true"
		if state != "" {
			target += "&state=" + state
		}
		w := rec()
		h.ListProvisional(w, req(t, "GET", target, nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var resp ProvisionalTagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		return resp
	}

	t.Run("the proxy keep needs a decision rather than a review hold", func(t *testing.T) {
		resp := list("needs_decision")
		row, ok := find(resp, proxyID)
		if !ok {
			t.Errorf("proxy keep missing from needs_decision: %+v", resp.Results)
			return
		}
		testutil.AssertEqual(t, row.CompositionAction, tags.CompositionAction(""), "no composition action for a store-maturity wait")
		testutil.AssertEqual(t, row.CompositionReason, tags.CompositionReasonRelationalKeep, "the latest reason still reads")
		testutil.AssertEqual(t, resp.StateFacets["needs_decision"], int64(1), "the facet counts the proxy keep")
		testutil.AssertEqual(t, resp.StateFacets["split_hold"], int64(1), "only the substrate keep is a review hold")

		hold := list("split_hold")
		if _, ok := find(hold, proxyID); ok {
			t.Error("the proxy keep must not appear in split_hold")
		}
	})

	t.Run("a substrate relational keep still holds for review", func(t *testing.T) {
		resp := list("split_hold")
		row, ok := find(resp, substrateID)
		if !ok {
			t.Fatalf("substrate keep missing from split_hold: %+v", resp.Results)
		}
		testutil.AssertEqual(t, row.CompositionAction, tags.CompositionActionKeep, "the substrate keep offers its parts alongside")
	})
}

func TestGetDashboardReviewQueuesRoleGating(t *testing.T) {
	env := newHandlerTestEnv(t)
	h := NewTaskHandler(env.services, env.client, env.logger, func() *config.Config { return nil }, env.tagSvc, nil)

	docID, docUUID := database.CreateTestDocument(t, env.client.Queries, "rq-doc.pdf")
	seedPairRow(t, env.client, seedPairDoc(t, env.client, "rq-doc-a.pdf"), seedPairDoc(t, env.client, "rq-doc-b.pdf"))

	tagID := database.MustCreateTag(t, env.client.Queries, "rq provisional")
	if _, err := env.client.DB().ExecContext(context.Background(),
		"UPDATE tag SET promoted_at = NULL WHERE id = $1", tagID); err != nil {
		t.Fatalf("force the fixture tag provisional: %v", err)
	}
	database.MustAddDocumentTag(t, env.client.Queries, docID, tagID)

	for i := range 2 {
		if _, err := env.client.Queries.CreateOrphanedFile(context.Background(), database.CreateOrphanedFileParams{
			DocumentKey:     docUUID,
			DocumentKeyType: "uuid",
			FilePath:        fmt.Sprintf("quarantine/rq-orphan-%d", i),
			OriginalPath:    "originals/rq-orphan.pdf",
			SourceDir:       "originals",
			FileSize:        10,
			OriginalType:    "application/pdf",
		}); err != nil {
			t.Fatalf("seed orphaned record: %v", err)
		}
	}

	if _, err := env.client.DB().ExecContext(context.Background(),
		"UPDATE document SET deleted_at = CURRENT_TIMESTAMP WHERE id = $1", docID); err != nil {
		t.Fatalf("trash the fixture document: %v", err)
	}

	dashboard := func(role auth.Role) DashboardResponse {
		w := rec()
		r := req(t, "GET", "/api/v1/dashboard", nil)
		r = r.WithContext(context.WithValue(r.Context(), auth.RoleKey, string(role)))
		h.GetDashboard(w, r)
		testutil.AssertEqual(t, w.Code, http.StatusOK, "dashboard status")
		var resp DashboardResponse
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("decode dashboard: %v", err)
		}
		return resp
	}

	viewer := dashboard(auth.RoleViewer)
	if viewer.ReviewQueues == nil {
		t.Fatal("expected review_queues in the viewer response")
	}
	testutil.AssertEqual(t, viewer.ReviewQueues.ProvisionalTags, int64(1), "provisional tags are viewer-visible")
	testutil.AssertEqual(t, viewer.ReviewQueues.DuplicatesOpenPairs, int64(0), "duplicates are editor-gated")
	testutil.AssertEqual(t, viewer.ReviewQueues.OrphanedFiles, int64(0), "orphaned files are editor-gated")
	testutil.AssertEqual(t, viewer.ReviewQueues.ErroredFiles, int64(0), "errored files are editor-gated")
	testutil.AssertEqual(t, viewer.ReviewQueues.Trash, int64(0), "trash is editor-gated")
	if viewer.MatcherOnline != nil {
		t.Fatalf("matcher_online must be omitted for viewers, got %v", *viewer.MatcherOnline)
	}

	admin := dashboard(auth.RoleAdmin)
	testutil.AssertEqual(t, admin.ReviewQueues.ProvisionalTags, int64(1), "provisional tags count for admins")
	testutil.AssertEqual(t, admin.ReviewQueues.DuplicatesOpenPairs, int64(1), "the open pair counts for admins")
	testutil.AssertEqual(t, admin.ReviewQueues.OrphanedFiles, int64(2), "orphaned records count for admins")
	testutil.AssertEqual(t, admin.ReviewQueues.ErroredFiles, int64(0), "no errored files were seeded")
	testutil.AssertEqual(t, admin.ReviewQueues.Trash, int64(1), "the trashed document counts for admins")
	if admin.MatcherOnline == nil {
		t.Fatal("expected matcher_online for admins")
	}
	testutil.AssertEqual(t, *admin.MatcherOnline, false, "a nil matcher probe reports offline")
}
