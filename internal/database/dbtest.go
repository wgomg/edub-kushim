package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/wgomg/edub-kushim/internal/textnorm"
)

// TB is the minimal testing surface the helpers need, so they work with
// *testing.T and *testing.B alike.
type TB interface {
	Fatalf(format string, args ...any)
	Skipf(format string, args ...any)
	Helper()
	Cleanup(func())
}

var (
	testDBRefCounts   = make(map[string]int)
	testDBRefCountsMu sync.Mutex
)

// NewTestDB gives the test its own per-package database, initialized with the schema and shared by a
// reference-counting scheme across parallel tests; it is dropped with FORCE when its last user releases it.
// Skips the test when TEST_DATABASE_URL is unset.
func NewTestDB(t TB) *sql.DB {
	t.Helper()
	baseDSN := os.Getenv("TEST_DATABASE_URL")
	if baseDSN == "" {
		t.Skipf("TEST_DATABASE_URL not set — skipping database test")
	}
	dir := testPackageDir()
	dbName := "edub_test_" + dir
	release := acquireTestDB(baseDSN, dbName)

	testDSN := replaceDBName(baseDSN, dbName)
	db, err := NewPostgresDB(testDSN, DefaultMaxOpenConns)
	if err != nil {
		release()
		t.Fatalf("failed to open test database: %v", err)
	}
	if err := InitializeSchema(context.Background(), db); err != nil {
		_ = db.Close()
		release()
		t.Fatalf("failed to initialize schema: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()
		release()
	})
	return db
}

// TestDSN returns the DSN of the calling package's test database — the TEST_DATABASE_URL connection
// string with the database name replaced — skipping the test when the variable is not set.
func TestDSN(t TB) string {
	t.Helper()
	baseDSN := os.Getenv("TEST_DATABASE_URL")
	if baseDSN == "" {
		t.Skipf("TEST_DATABASE_URL not set — skipping database test")
	}
	return replaceDBName(baseDSN, "edub_test_"+testPackageDir())
}

// acquireTestDB registers a reference to the named test database and returns
// a release function. When the last reference is released, the database is
// dropped using DROP DATABASE ... WITH (FORCE) to terminate any lingering
// connections.
func acquireTestDB(baseDSN, dbName string) (release func()) {
	testDBRefCountsMu.Lock()
	testDBRefCounts[dbName]++
	testDBRefCountsMu.Unlock()

	return func() {
		testDBRefCountsMu.Lock()
		testDBRefCounts[dbName]--
		if testDBRefCounts[dbName] <= 0 {
			delete(testDBRefCounts, dbName)
			dropTestDatabase(baseDSN, dbName)
		}
		testDBRefCountsMu.Unlock()
	}
}

func dropTestDatabase(baseDSN, dbName string) {
	adminDSN := replaceDBName(baseDSN, "postgres")
	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return
	}
	defer adminDB.Close()
	_, _ = adminDB.ExecContext(context.Background(),
		fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", quoteIdent(dbName)))
}

func testPackageDir() string {
	for i := 1; i < 32; i++ {
		_, file, _, ok := runtime.Caller(i)
		if !ok {
			break
		}
		if filepath.Base(file) != "dbtest.go" {
			return filepath.Base(filepath.Dir(file))
		}
	}
	return "unknown"
}

// NewTestQueries returns the queries and the DB they run over.
func NewTestQueries(t TB) (*Queries, *sql.DB) {
	t.Helper()
	db := NewTestDB(t)
	return New(db), db
}

// NewTestClient returns the client over its own per-package test
// database.
func NewTestClient(t TB) *Client {
	t.Helper()
	q, db := NewTestQueries(t)
	return &Client{Queries: q, db: db}
}

// CreateTestDocument inserts one live document row with unique values
// and its storage files laid out on disk; returns the id and the
// document UUID.
func CreateTestDocument(t TB, queries *Queries, title string) (int64, string) {
	t.Helper()
	ctx := context.Background()

	docTypes, err := queries.ListAllDocumentTypes(ctx)
	if err != nil {
		t.Fatalf("list document types: %v", err)
	}
	if len(docTypes) == 0 {
		t.Fatalf("no document types found (seeds not loaded?)")
	}

	docID := newTestUUID()
	id, err := queries.CreateDocument(ctx, CreateDocumentParams{
		DocumentID:     docID,
		Title:          title,
		Md5Checksum:    "d41d8cd98f00b204e9800998ecf8427e",
		Sha512Checksum: "cf83e1357eefb8bdf1542850d66d8007d620e4050b5715dc83f4a921d36ce9ce47d0d13c5d85f2b0ff8318d2877eec2f63b931bd47417a81a538327af927da3e",
		OriginalType:   "application/pdf",
		FileSize:       1024,
		OriginalPath:   "/tmp/orig.pdf",
		StoragePath:    "/tmp/storage.pdf",
		TextContent:    sql.NullString{String: "test content for full-text search", Valid: true},
		PageCount:      1,
		WordCount:      5,
		CharCount:      35,
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("create document: %v", err)
	}
	return id, docID
}

// SeedTagByName inserts a promoted tag under the normalized name,
// skipping when it exists, and returns its id.
func SeedTagByName(t TB, queries *Queries, name string) Tag {
	t.Helper()
	ctx := context.Background()
	if name == "" {
		tags, err := queries.ListTags(ctx, ListTagsParams{Limit: 1, Offset: 0})
		if err != nil {
			t.Fatalf("list tags: %v", err)
		}
		if len(tags) == 0 {
			t.Fatalf("no seeded tags found")
		}
		return tags[0]
	}
	tag, err := queries.GetTagByName(ctx, name)
	if err != nil {
		t.Fatalf("get tag by name %q: %v", name, err)
	}
	return tag
}

// testTagOrigin is the origin a test-born tag records: the value the analyzer birth path stamps and the
// column default backfills.
const testTagOrigin = "analyzer"

// MustCreateTag creates a tag or fatals.
func MustCreateTag(t TB, queries *Queries, name string) int64 {
	t.Helper()
	id, err := queries.CreateTagWithOrigin(context.Background(), CreateTagWithOriginParams{
		Name:   textnorm.NormalizeTag(name),
		Origin: testTagOrigin,
	})
	if err != nil {
		t.Fatalf("create tag %q: %v", name, err)
	}
	return id
}

// MustAddDocumentTag attaches a tag to a document or fatals.
func MustAddDocumentTag(t TB, queries *Queries, documentID, tagID int64) {
	t.Helper()
	if err := queries.AddDocumentTag(context.Background(), AddDocumentTagParams{
		DocumentID: documentID, TagID: tagID, Source: "enrich",
	}); err != nil {
		t.Fatalf("add document_tag: %v", err)
	}
}

// MustInsertTagQualityEvent records one fresh quality verdict for the name under policyVersion: the
// criteria JSON carries the rubric answers, outcome is the stored admission outcome ("admit", "defer"
// or "reject"), and the verdict model marks the row as the fresh verdict of its (name, version) slot.
// The verdict is stamped at insert time; a test that compares it against another timestamp backdates
// it with its own UPDATE.
func MustInsertTagQualityEvent(t TB, queries *Queries, documentID int64, name, criteria, outcome, policyVersion string) {
	t.Helper()
	if _, err := queries.InsertTagQualityEvent(context.Background(), InsertTagQualityEventParams{
		DocumentID:    documentID,
		TagName:       textnorm.NormalizeTag(name),
		Criteria:      json.RawMessage(criteria),
		Pass:          outcome == "admit",
		Outcome:       sql.NullString{String: outcome, Valid: true},
		VerdictModel:  sql.NullString{String: "judge", Valid: true},
		PolicyVersion: policyVersion,
		Fresh:         true,
	}); err != nil {
		t.Fatalf("insert tag quality event %q: %v", name, err)
	}
}

// CreateUniqueDocument inserts one document with a unique title and
// stored text, reusing CreateTestDocument.
func CreateUniqueDocument(t TB, queries *Queries, title string) int64 {
	t.Helper()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	id, err := queries.CreateDocument(context.Background(), CreateDocumentParams{
		DocumentID:     "ud-" + suffix,
		Title:          title,
		Md5Checksum:    "md5-" + suffix,
		Sha512Checksum: "sha512-" + suffix,
		OriginalType:   "application/pdf",
		FileSize:       100,
		OriginalPath:   "/tmp/" + title,
		StoragePath:    "/tmp/storage/" + title,
		TextContent:    sql.NullString{String: "content", Valid: true},
		PageCount:      1, WordCount: 1, CharCount: 7, Language: "eng",
	})
	if err != nil {
		t.Fatalf("create document %q: %v", title, err)
	}
	return id
}

// ResetTestDatabase drops and re-creates the test database named by the
// DSN, for cross-test isolation.
func ResetTestDatabase(db *sql.DB) {
	ctx := context.Background()
	tables := []string{
		"orphaned_file", "batch_owner", "batch",
		"document_tag", "document_people", "document",
		"task", "saved_search", `"user"`,
		"tag", "people", "people_type", "document_type",
	}
	for _, tbl := range tables {
		if _, err := db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s", tbl)); err != nil {
			panic(fmt.Sprintf("reset table %s: %v", tbl, err))
		}
	}
	for _, tbl := range []string{"document_type", "people_type", "tag"} {
		if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN id RESTART WITH 1", tbl)); err != nil {
			panic(fmt.Sprintf("reset sequence of %s: %v", tbl, err))
		}
	}
	seeds := []string{"document-types", "people-types", "tags", "tag-aliases"}
	for _, seed := range seeds {
		data, err := SchemaFS.ReadFile(fmt.Sprintf("sql/schema/seed-%s.sql", seed))
		if err != nil {
			panic(fmt.Sprintf("read seed %s: %v", seed, err))
		}
		if _, err := db.ExecContext(ctx, string(data)); err != nil {
			panic(fmt.Sprintf("seed %s: %v", seed, err))
		}
	}
}

func newTestUUID() string {
	now := time.Now().UnixNano()
	return fmt.Sprintf("%08x-%04x-4%03x-%04x-%012x",
		uint32(now>>32), uint16(now>>16), uint16(now), uint16(now>>48), uint64(now))
}
