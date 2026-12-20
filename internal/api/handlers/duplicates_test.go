package handlers

import (
	"context"
	"crypto/md5"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/service"
	"github.com/wgomg/edub-kushim/internal/testutil"
)

func newDuplicatesHandlerTest(t *testing.T) (*DuplicatesHandler, *config.Config, *database.Client) {
	t.Helper()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })

	logger := testutil.NewTestLogger()
	configDir := t.TempDir()
	cfg := config.DefaultConfig(configDir)
	cfg.Storage.StorageDir = filepath.Join(configDir, "storage")
	cfg.Storage.ConsumptionDir = filepath.Join(configDir, "inbox")
	os.MkdirAll(cfg.Storage.StorageDir, 0755)
	os.MkdirAll(cfg.Storage.ConsumptionDir, 0755)

	svc := service.NewDuplicates(client, newHandlerTestEnqueuer(client), service.NewTrash(client, cfg, logger, nil))
	h := NewDuplicatesHandler(svc, logger, func() *config.Config { return cfg })
	return h, cfg, client
}

func seedPairDoc(t *testing.T, client *database.Client, title string) int64 {
	t.Helper()
	ctx := context.Background()
	sumMd5 := md5.Sum([]byte(uuid.New().String()))
	sumSha := sha512.Sum512([]byte(uuid.New().String()))
	id, err := client.Queries.CreateDocument(ctx, database.CreateDocumentParams{
		DocumentID:     uuid.New().String(),
		Title:          title,
		Md5Checksum:    hex.EncodeToString(sumMd5[:]),
		Sha512Checksum: hex.EncodeToString(sumSha[:]),
		OriginalType:   "application/pdf",
		FileSize:       2048,
		OriginalPath:   "dup-handler-test/original",
		StoragePath:    "dup-handler-test/processed",
		TextContent:    sql.NullString{Valid: false},
		PageCount:      3,
		WordCount:      0,
		CharCount:      0,
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("seed document: %v", err)
	}
	return id
}

func seedPairRow(t *testing.T, client *database.Client, a, b int64) {
	t.Helper()
	if a > b {
		a, b = b, a
	}
	if _, err := client.DB().ExecContext(context.Background(), `INSERT INTO document_duplicate_pair
		(doc_a_id, doc_b_id, jaccard, containment, title_jaccard, author_jaccard,
		 same_md5, same_sha512, same_text_hash, detector_fingerprint)
		VALUES ($1, $2, 0.8, 0.9, 0.7, NULL, FALSE, FALSE, FALSE, 'test-fingerprint')`, a, b); err != nil {
		t.Fatalf("seed pair: %v", err)
	}
}

func seedExactPairRow(t *testing.T, client *database.Client, a, b int64) {
	t.Helper()
	if a > b {
		a, b = b, a
	}
	if _, err := client.DB().ExecContext(context.Background(), `INSERT INTO document_duplicate_pair
		(doc_a_id, doc_b_id, jaccard, containment, title_jaccard, author_jaccard,
		 same_md5, same_sha512, same_text_hash, detector_fingerprint)
		VALUES ($1, $2, 1, 1, 1, NULL, TRUE, TRUE, TRUE, 'test-fingerprint')`, a, b); err != nil {
		t.Fatalf("seed exact pair: %v", err)
	}
}

func TestDuplicatesHandler_List(t *testing.T) {
	h, cfg, client := newDuplicatesHandlerTest(t)
	a := seedPairDoc(t, client, "Doc A")
	b := seedPairDoc(t, client, "Doc B")
	seedPairRow(t, client, a, b)

	w := rec()
	r := req(t, "GET", "/api/v1/duplicates", nil)
	h.List(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusOK, "status")

	var result struct {
		Results []map[string]any `json:"results"`
		Total   int64            `json:"total"`
		Scan    struct {
			State           string  `json:"state"`
			BatchID         string  `json:"batch_id"`
			LastCompletedAt *string `json:"last_completed_at"`
		} `json:"scan"`
		Threshold float64 `json:"threshold"`
	}
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	testutil.AssertEqual(t, result.Total, int64(1), "total")
	testutil.AssertEqual(t, len(result.Results), 1, "results length")

	pair := result.Results[0]
	testutil.AssertEqual(t, pair["doc_a_id"], float64(a), "doc a id")
	testutil.AssertEqual(t, pair["group_id"], float64(1), "group id")
	testutil.AssertEqual(t, pair["group_docs"], float64(2), "group docs")
	testutil.AssertEqual(t, pair["group_pairs"], float64(1), "group pairs")
	testutil.AssertEqual(t, pair["doc_a_original_type"], "application/pdf", "doc a original type")
	testutil.AssertEqual(t, pair["doc_a_file_size"], float64(2048), "doc a file size")
	testutil.AssertEqual(t, pair["doc_a_page_count"], float64(3), "doc a page count")
	testutil.AssertEqual(t, pair["doc_a_has_thumbnail"], false, "doc a has thumbnail")
	if _, ok := pair["doc_a_created_at"]; !ok {
		t.Fatal("doc_a_created_at missing from the list response")
	}
	for _, gone := range []string{"doc_a_char_count", "doc_b_char_count", "cluster"} {
		if _, ok := pair[gone]; ok {
			t.Fatalf("removed field %s still present in the list response", gone)
		}
	}

	testutil.AssertEqual(t, result.Scan.State, "idle", "scan state without a sweep")
	testutil.AssertEqual(t, result.Scan.BatchID, "", "scan batch id empty when idle")
	testutil.AssertEqual(t, result.Scan.LastCompletedAt, (*string)(nil), "no completed sweep yet")
	testutil.AssertEqual(t, result.Threshold, cfg.Duplicates.Threshold, "configured threshold")
}

func TestDuplicatesHandler_ListFilters(t *testing.T) {
	h, _, client := newDuplicatesHandlerTest(t)
	a := seedPairDoc(t, client, "Alpha doc")
	b := seedPairDoc(t, client, "Beta doc")
	c := seedPairDoc(t, client, "Gamma doc")
	d := seedPairDoc(t, client, "Delta doc")
	seedPairRow(t, client, a, b)
	seedExactPairRow(t, client, c, d)

	w := rec()
	r := req(t, "GET", "/api/v1/duplicates?q=alpha", nil)
	h.List(w, r)
	var filtered struct {
		Results []map[string]any `json:"results"`
		Total   int64            `json:"total"`
	}
	if err := json.NewDecoder(w.Body).Decode(&filtered); err != nil {
		t.Fatalf("decode filtered response: %v", err)
	}
	testutil.AssertEqual(t, filtered.Total, int64(1), "title-filtered total")
	testutil.AssertEqual(t, filtered.Results[0]["doc_a_title"], "Alpha doc", "title-filtered pair")

	w = rec()
	r = req(t, "GET", "/api/v1/duplicates?exact_only=1", nil)
	h.List(w, r)
	var exact struct {
		Results []map[string]any `json:"results"`
		Total   int64            `json:"total"`
	}
	if err := json.NewDecoder(w.Body).Decode(&exact); err != nil {
		t.Fatalf("decode exact-only response: %v", err)
	}
	testutil.AssertEqual(t, exact.Total, int64(1), "exact-only total")
	testutil.AssertEqual(t, exact.Results[0]["same_text_hash"], true, "exact-only pair flag")

	w = rec()
	r = req(t, "GET", "/api/v1/duplicates?min_score=0.85", nil)
	h.List(w, r)
	var strict struct {
		Results []map[string]any `json:"results"`
		Total   int64            `json:"total"`
	}
	if err := json.NewDecoder(w.Body).Decode(&strict); err != nil {
		t.Fatalf("decode min-score response: %v", err)
	}
	testutil.AssertEqual(t, strict.Total, int64(1), "min-score-filtered total")
	testutil.AssertEqual(t, strict.Results[0]["same_text_hash"], true, "min-score keeps the exact pair")
}

func TestDuplicatesHandler_Decide(t *testing.T) {
	h, _, client := newDuplicatesHandlerTest(t)
	a := seedPairDoc(t, client, "Doc A")
	b := seedPairDoc(t, client, "Doc B")
	seedPairRow(t, client, a, b)

	body, err := json.Marshal(map[string]any{"doc_a_id": a, "doc_b_id": b, "action": "keep_a"})
	if err != nil {
		t.Fatalf("marshal decision: %v", err)
	}
	w := rec()
	r := req(t, "POST", "/api/v1/duplicates/decision", body)
	h.Decide(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusNoContent, "decide status")

	unknown, err := json.Marshal(map[string]any{"doc_a_id": 900, "doc_b_id": 901, "action": "keep_a"})
	if err != nil {
		t.Fatalf("marshal unknown decision: %v", err)
	}
	w = rec()
	r = req(t, "POST", "/api/v1/duplicates/decision", unknown)
	h.Decide(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusNotFound, "unknown pair status")
	if !strings.Contains(w.Body.String(), "not found") {
		t.Fatalf("unknown pair body = %q, want a not-found message", w.Body.String())
	}

	w = rec()
	r = req(t, "POST", "/api/v1/duplicates/decision", body)
	h.Decide(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusConflict, "repeat decide status")
	var conflict map[string]string
	if err := json.NewDecoder(w.Body).Decode(&conflict); err != nil {
		t.Fatalf("decode conflict body: %v", err)
	}
	testutil.AssertEqual(t, conflict["error"], "conflict", "conflict body")

	invalid, err := json.Marshal(map[string]any{"doc_a_id": a, "doc_b_id": b, "action": "merge"})
	if err != nil {
		t.Fatalf("marshal invalid decision: %v", err)
	}
	w = rec()
	r = req(t, "POST", "/api/v1/duplicates/decision", invalid)
	h.Decide(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusBadRequest, "invalid action status")
	var invalidBody map[string]string
	if err := json.NewDecoder(w.Body).Decode(&invalidBody); err != nil {
		t.Fatalf("decode invalid body: %v", err)
	}
	testutil.AssertEqual(t, invalidBody["error"], "invalid", "invalid body")
}

func TestDuplicatesHandler_Scan(t *testing.T) {
	h, _, _ := newDuplicatesHandlerTest(t)

	w := rec()
	r := req(t, "POST", "/api/v1/duplicates/scan", nil)
	h.Scan(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusAccepted, "scan status")
	var queued map[string]any
	if err := json.NewDecoder(w.Body).Decode(&queued); err != nil {
		t.Fatalf("decode scan response: %v", err)
	}
	batchID, _ := queued["batch_id"].(string)
	if batchID == "" {
		t.Fatal("scan response missing batch_id")
	}

	w = rec()
	r = req(t, "POST", "/api/v1/duplicates/scan", nil)
	h.Scan(w, r)
	testutil.AssertEqual(t, w.Code, http.StatusConflict, "second scan while live")

	w = rec()
	r = req(t, "GET", "/api/v1/duplicates", nil)
	h.List(w, r)
	var result struct {
		Scan struct {
			State   string `json:"state"`
			BatchID string `json:"batch_id"`
		} `json:"scan"`
	}
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	testutil.AssertEqual(t, result.Scan.State, "queued", "scan state after enqueue")
	testutil.AssertEqual(t, result.Scan.BatchID, batchID, "queued batch id in the list")
}
