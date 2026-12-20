package dupscan

import (
	"context"
	"crypto/md5"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/documents/storage"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/testutil"
)

const sweepThreshold = 0.5

// newSweepEnv gives one sweep test its own scratch database, a handler pinned to the 0.50 reporting
// threshold, and a document seeder whose checksums derive from fresh UUIDs so identical texts never
// collide on the sha512 unique index.
func newSweepEnv(t *testing.T) (*database.Client, *TaskHandler) {
	t.Helper()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	cfg := &config.Config{Duplicates: config.DuplicatesConfig{Threshold: sweepThreshold}}
	handler := NewTaskHandler(func() *config.Config { return cfg }, testutil.NewTestLogger(), client)
	return client, handler
}

func seedScanDoc(t *testing.T, client *database.Client, title, text string) int64 {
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
		FileSize:       int64(len(text)),
		OriginalPath:   "sweep-test/original",
		StoragePath:    "sweep-test/processed",
		TextContent:    sql.NullString{String: text, Valid: true},
		PageCount:      1,
		WordCount:      int32(len(strings.Fields(text))),
		CharCount:      int32(len(text)),
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("seed document: %v", err)
	}
	if _, err := client.DB().ExecContext(ctx, "UPDATE document SET text_hash = $1 WHERE id = $2", storage.SHA256Hex(text), id); err != nil {
		t.Fatalf("set text hash: %v", err)
	}
	return id
}

func runSweep(t *testing.T, handler *TaskHandler) SweepReport {
	t.Helper()
	raw, err := handler.Handle(context.Background(), task.Task{TaskID: "sweep-test"})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	var report SweepReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	return report
}

func listOpenPairs(t *testing.T, client *database.Client) []database.ListOpenDocumentDuplicatePairsRow {
	t.Helper()
	rows, err := client.Queries.ListOpenDocumentDuplicatePairs(context.Background(), database.ListOpenDocumentDuplicatePairsParams{
		TitlePattern: "",
		MinJaccard:   0,
		LimitCount:   500,
		OffsetCount:  0,
	})
	if err != nil {
		t.Fatalf("list open pairs: %v", err)
	}
	return rows
}

const sweepTextA = "The quick brown fox jumps over the lazy dog near the river bank while the sun sets over the quiet valley and the wind carries the scent of pine trees across the meadow."

func seedFuzzyPair(t *testing.T, client *database.Client) (int64, int64) {
	t.Helper()
	a := seedScanDoc(t, client, "Fox Report", sweepTextA)
	b := seedScanDoc(t, client, "Fox Report Copy", strings.Replace(sweepTextA, "quiet", "still", 1))
	seedScanDoc(t, client, "Unrelated", "A completely different document about maritime navigation, compass bearings, tidal charts, and harbour approaches for vessels arriving at dawn.")
	return a, b
}

func TestSweep_ReportsFuzzyPair(t *testing.T) {
	client, handler := newSweepEnv(t)
	a, b := seedFuzzyPair(t, client)

	report := runSweep(t, handler)
	if report.Documents != 3 {
		t.Errorf("documents = %d, want 3", report.Documents)
	}
	if report.ReportedPairs != 1 || report.Tier0Pairs != 0 {
		t.Errorf("reported=%d tier0=%d, want 1/0", report.ReportedPairs, report.Tier0Pairs)
	}

	rows := listOpenPairs(t, client)
	if len(rows) != 1 {
		t.Fatalf("open pairs = %d, want 1", len(rows))
	}
	pair := rows[0]
	if pair.DocAID >= pair.DocBID {
		t.Error("pair must be stored in canonical order")
	}
	if !(a < b) || pair.DocAID != a || pair.DocBID != b {
		t.Errorf("pair = %d-%d, want %d-%d", pair.DocAID, pair.DocBID, a, b)
	}
	if pair.Jaccard <= sweepThreshold || pair.Jaccard > 1 {
		t.Errorf("jaccard = %v, want in (0.5, 1]", pair.Jaccard)
	}
	if pair.SameMd5 || pair.SameSha512 || pair.SameTextHash {
		t.Error("fuzzy pair must not carry exact-identity flags")
	}
	if pair.AuthorJaccard.Valid {
		t.Error("documents without author rows must leave author jaccard null")
	}
	if pair.DetectorFingerprint != DetectorFingerprint {
		t.Error("pair must record the running detector fingerprint")
	}
}

func TestSweep_SkipsDecidedPairsUntilTextChanges(t *testing.T) {
	client, handler := newSweepEnv(t)
	ctx := context.Background()
	a, b := seedFuzzyPair(t, client)
	runSweep(t, handler)

	var hashA, hashB string
	if err := client.DB().QueryRowContext(ctx, "SELECT text_hash FROM document WHERE id = $1", a).Scan(&hashA); err != nil {
		t.Fatalf("read text hash: %v", err)
	}
	if err := client.DB().QueryRowContext(ctx, "SELECT text_hash FROM document WHERE id = $1", b).Scan(&hashB); err != nil {
		t.Fatalf("read text hash: %v", err)
	}
	if _, err := client.Queries.InsertDocumentDuplicateReview(ctx, database.InsertDocumentDuplicateReviewParams{
		DocAID:    a,
		DocBID:    b,
		Outcome:   "not_duplicate",
		TextHashA: hashA,
		TextHashB: hashB,
	}); err != nil {
		t.Fatalf("record decision: %v", err)
	}

	report := runSweep(t, handler)
	if report.SkippedDecided != 1 || report.ReportedPairs != 0 {
		t.Errorf("skipped=%d reported=%d, want the decided pair skipped", report.SkippedDecided, report.ReportedPairs)
	}

	if _, err := client.DB().ExecContext(ctx, "UPDATE document SET text_hash = 'changed' WHERE id = $1", b); err != nil {
		t.Fatalf("change text hash: %v", err)
	}
	report = runSweep(t, handler)
	if report.ReportedPairs != 1 {
		t.Errorf("reported=%d, want the pair re-flagged after a text change", report.ReportedPairs)
	}
}

func TestSweep_RecordsExactTextPairBelowThreshold(t *testing.T) {
	client, handler := newSweepEnv(t)
	seedScanDoc(t, client, "Brief A", "quarterly report")
	seedScanDoc(t, client, "Brief B", "quarterly report")

	report := runSweep(t, handler)
	if report.ReportedPairs != 1 || report.Tier0Pairs != 1 {
		t.Fatalf("reported=%d tier0=%d, want the exact-text pair recorded despite zero shingle overlap",
			report.ReportedPairs, report.Tier0Pairs)
	}
	rows := listOpenPairs(t, client)
	if len(rows) != 1 {
		t.Fatalf("open pairs = %d, want 1", len(rows))
	}
	if rows[0].Jaccard != 0 {
		t.Errorf("jaccard = %v, want 0 for text without shingles", rows[0].Jaccard)
	}
	if !rows[0].SameTextHash {
		t.Error("identical extracted text must flag same_text_hash")
	}
	if rows[0].SameMd5 || rows[0].SameSha512 {
		t.Error("distinct files must not flag byte-identity")
	}
}

func TestSweep_BoundsOversizedIdenticalGroup(t *testing.T) {
	client, handler := newSweepEnv(t)
	groupText := "Annual safety bulletin reiterating evacuation routes, assembly points, equipment inspection schedules, incident reporting steps, and emergency contact details for every facility."
	for i := range 100 {
		seedScanDoc(t, client, fmt.Sprintf("Bulletin %03d", i), groupText)
	}

	report := runSweep(t, handler)
	if report.CandidatePairs > 250 {
		t.Errorf("candidate pairs = %d, want the bounded star-and-chain expansion", report.CandidatePairs)
	}
	if report.ReportedPairs != 197 {
		t.Errorf("reported pairs = %d, want 197 (star plus chain over 100 documents)", report.ReportedPairs)
	}
	if got := len(listOpenPairs(t, client)); got != 197 {
		t.Errorf("open pairs = %d, want 197", got)
	}
}

func TestSweep_EmptyCorpus(t *testing.T) {
	_, handler := newSweepEnv(t)
	report := runSweep(t, handler)
	if report.Documents != 0 || report.ReportedPairs != 0 {
		t.Errorf("report = %+v, want an empty corpus scanned with no pairs", report)
	}
}
