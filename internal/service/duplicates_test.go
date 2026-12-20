package service

import (
	"context"
	"crypto/md5"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/types"
)

func newDuplicatesEnv(t *testing.T) (*Duplicates, *database.Client, func()) {
	t.Helper()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	configDir := t.TempDir()
	cfg := config.DefaultConfig(configDir)
	cfg.Storage.StorageDir = filepath.Join(configDir, "storage")
	cfg.Storage.ConsumptionDir = filepath.Join(configDir, "inbox")
	os.MkdirAll(cfg.Storage.StorageDir, 0755)
	os.MkdirAll(cfg.Storage.ConsumptionDir, 0755)
	trash := NewTrash(client, cfg, testutil.NewTestLogger(), nil)
	svc := NewDuplicates(client, newServiceEnqueuer(t, client), trash)
	cleanup := func() { client.DB().Close() }
	return svc, client, cleanup
}

func seedDuplicateDoc(t *testing.T, client *database.Client, title string) int64 {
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
		FileSize:       1024,
		OriginalPath:   "dup-test/original",
		StoragePath:    "dup-test/processed",
		TextContent:    sql.NullString{Valid: false},
		PageCount:      1,
		WordCount:      0,
		CharCount:      0,
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("seed document: %v", err)
	}
	return id
}

func seedOpenPair(t *testing.T, client *database.Client, a, b int64) {
	t.Helper()
	if a > b {
		a, b = b, a
	}
	_, err := client.DB().ExecContext(context.Background(), `INSERT INTO document_duplicate_pair
		(doc_a_id, doc_b_id, jaccard, containment, title_jaccard, author_jaccard,
		 same_md5, same_sha512, same_text_hash, detector_fingerprint)
		VALUES ($1, $2, 0.8, 0.9, 0.7, NULL, FALSE, FALSE, FALSE, 'test-fingerprint')`, a, b)
	if err != nil {
		t.Fatalf("seed pair: %v", err)
	}
}

func seedOpenPairExact(t *testing.T, client *database.Client, a, b int64) {
	t.Helper()
	if a > b {
		a, b = b, a
	}
	_, err := client.DB().ExecContext(context.Background(), `INSERT INTO document_duplicate_pair
		(doc_a_id, doc_b_id, jaccard, containment, title_jaccard, author_jaccard,
		 same_md5, same_sha512, same_text_hash, detector_fingerprint)
		VALUES ($1, $2, 1, 1, 1, NULL, TRUE, TRUE, TRUE, 'test-fingerprint')`, a, b)
	if err != nil {
		t.Fatalf("seed exact pair: %v", err)
	}
}

func assertDocTrashed(t *testing.T, client *database.Client, id int64, want bool) {
	t.Helper()
	var trashed bool
	if err := client.DB().QueryRowContext(context.Background(),
		"SELECT deleted_at IS NOT NULL FROM document WHERE id = $1", id).Scan(&trashed); err != nil {
		t.Fatalf("read document %d: %v", id, err)
	}
	if trashed != want {
		t.Fatalf("document %d trashed = %v, want %v", id, trashed, want)
	}
}

func TestDuplicates_ListReturnsOpenPair(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()
	a := seedDuplicateDoc(t, client, "Doc A")
	b := seedDuplicateDoc(t, client, "Doc B")
	seedOpenPair(t, client, a, b)

	pairs, total, err := svc.List(ctx, "", 0, false, 50, 0)
	testutil.AssertNoError(t, err, "list")
	testutil.AssertEqual(t, total, int64(1), "open total")
	testutil.AssertEqual(t, len(pairs), 1, "page length")
	pair := pairs[0]
	testutil.AssertEqual(t, pair.DocAID, a, "doc a id")
	testutil.AssertEqual(t, pair.DocBID, b, "doc b id")
	testutil.AssertEqual(t, pair.GroupID, int32(1), "group id")
	testutil.AssertEqual(t, pair.GroupDocs, int32(2), "group docs")
	testutil.AssertEqual(t, pair.GroupPairs, int32(1), "group pairs")
	testutil.AssertEqual(t, pair.Jaccard, 0.8, "jaccard")
	testutil.AssertEqual(t, pair.AuthorJaccard.Valid, false, "author jaccard null")
	testutil.AssertEqual(t, pair.DocAOriginalType, "application/pdf", "doc a original type")
	testutil.AssertEqual(t, pair.DocAFileSize, int64(1024), "doc a file size")
	testutil.AssertEqual(t, pair.DocAPageCount, int32(1), "doc a page count")
	testutil.AssertEqual(t, pair.DocAHasThumbnail, false, "doc a has thumbnail")
	testutil.AssertEqual(t, pair.DocACreatedAt.Valid, true, "doc a created at set")
}

func TestDuplicates_DecideDismissesSticky(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()
	a := seedDuplicateDoc(t, client, "Doc A")
	b := seedDuplicateDoc(t, client, "Doc B")
	seedOpenPair(t, client, a, b)

	testutil.AssertNoError(t, svc.Decide(ctx, a, b, DuplicateActionNotDuplicate), "dismiss")
	_, total, err := svc.List(ctx, "", 0, false, 50, 0)
	testutil.AssertNoError(t, err, "list after dismiss")
	testutil.AssertEqual(t, total, int64(0), "pair suppressed after dismissal")

	err = svc.Decide(ctx, a, b, DuplicateActionNotDuplicate)
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("repeat decision err = %v, want a conflict", err)
	}
	err = svc.Decide(ctx, a, b, "merge")
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("unknown action err = %v, want invalid input", err)
	}
}

func TestDuplicates_KeepTrashesLoser(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()
	a := seedDuplicateDoc(t, client, "Doc A")
	b := seedDuplicateDoc(t, client, "Doc B")
	seedOpenPair(t, client, a, b)

	testutil.AssertNoError(t, svc.Decide(ctx, a, b, DuplicateActionKeepA), "keep a")
	assertDocTrashed(t, client, b, true)
	assertDocTrashed(t, client, a, false)

	_, total, err := svc.List(ctx, "", 0, false, 50, 0)
	testutil.AssertNoError(t, err, "list after keep")
	testutil.AssertEqual(t, total, int64(0), "pair closed after keep")

	var outcome string
	if err := client.DB().QueryRowContext(ctx,
		"SELECT outcome FROM document_duplicate_review WHERE doc_a_id = $1 AND doc_b_id = $2",
		a, b).Scan(&outcome); err != nil {
		t.Fatalf("read review: %v", err)
	}
	testutil.AssertEqual(t, outcome, "kept_a", "review outcome")
}

func TestDuplicates_ReversedIdsKeepSubmittedSide(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()
	a := seedDuplicateDoc(t, client, "Doc A")
	b := seedDuplicateDoc(t, client, "Doc B")
	seedOpenPair(t, client, a, b)

	// submitted doc_a_id is b: keep_a must keep b and trash a, recording kept_b on the canonical pair
	testutil.AssertNoError(t, svc.Decide(ctx, b, a, DuplicateActionKeepA), "reversed keep a")
	assertDocTrashed(t, client, a, true)
	assertDocTrashed(t, client, b, false)

	var outcome string
	if err := client.DB().QueryRowContext(ctx,
		"SELECT outcome FROM document_duplicate_review WHERE doc_a_id = $1 AND doc_b_id = $2",
		a, b).Scan(&outcome); err != nil {
		t.Fatalf("read review: %v", err)
	}
	testutil.AssertEqual(t, outcome, "kept_b", "mirrored review outcome")
}

func TestDuplicates_TextHashChangeReopens(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()
	a := seedDuplicateDoc(t, client, "Doc A")
	b := seedDuplicateDoc(t, client, "Doc B")
	seedOpenPair(t, client, a, b)

	testutil.AssertNoError(t, svc.Decide(ctx, a, b, DuplicateActionNotDuplicate), "dismiss")
	_, total, err := svc.List(ctx, "", 0, false, 50, 0)
	testutil.AssertNoError(t, err, "list after dismiss")
	testutil.AssertEqual(t, total, int64(0), "pair suppressed")

	if _, err := client.DB().ExecContext(ctx,
		"UPDATE document SET text_hash = 'changed' WHERE id = $1", a); err != nil {
		t.Fatalf("change text hash: %v", err)
	}
	_, total, err = svc.List(ctx, "", 0, false, 50, 0)
	testutil.AssertNoError(t, err, "list after text change")
	testutil.AssertEqual(t, total, int64(1), "pair re-opened by a text change")
}

func TestDuplicates_EnqueueScanSingleFlight(t *testing.T) {
	svc, _, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()

	batchID, err := svc.EnqueueScan(ctx, testBatchSpec(t, types.Batch.Origin.API))
	testutil.AssertNoError(t, err, "enqueue scan")
	if batchID == "" {
		t.Fatal("enqueue scan returned no batch id")
	}

	_, err = svc.EnqueueScan(ctx, testBatchSpec(t, types.Batch.Origin.API))
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("second enqueue err = %v, want a conflict while the sweep is live", err)
	}
}

func TestDuplicates_ListGroupsSpanQueue(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()
	a := seedDuplicateDoc(t, client, "Doc A")
	b := seedDuplicateDoc(t, client, "Doc B")
	c := seedDuplicateDoc(t, client, "Doc C")
	d := seedDuplicateDoc(t, client, "Doc D")
	e := seedDuplicateDoc(t, client, "Doc E")
	seedOpenPair(t, client, a, b)
	seedOpenPair(t, client, a, c)
	seedOpenPair(t, client, b, c)
	seedOpenPair(t, client, d, e)

	pairs, total, err := svc.List(ctx, "", 0, false, 50, 0)
	testutil.AssertNoError(t, err, "list")
	testutil.AssertEqual(t, total, int64(4), "open total")
	testutil.AssertEqual(t, len(pairs), 4, "page length")
	for i := range 3 {
		testutil.AssertEqual(t, pairs[i].GroupID, int32(1), "chain group id")
		testutil.AssertEqual(t, pairs[i].GroupDocs, int32(3), "chain group docs")
		testutil.AssertEqual(t, pairs[i].GroupPairs, int32(3), "chain group pairs")
	}
	testutil.AssertEqual(t, pairs[3].GroupID, int32(2), "separate group id")
	testutil.AssertEqual(t, pairs[3].GroupDocs, int32(2), "separate group docs")
	testutil.AssertEqual(t, pairs[3].GroupPairs, int32(1), "separate group pairs")

	one, _, err := svc.List(ctx, "", 0, false, 1, 0)
	testutil.AssertNoError(t, err, "single-pair page")
	testutil.AssertEqual(t, len(one), 1, "single-pair page length")
	testutil.AssertEqual(t, one[0].GroupDocs, int32(3), "chain group docs on one-pair page")
	testutil.AssertEqual(t, one[0].GroupPairs, int32(3), "chain group pairs on one-pair page")

	filtered, total, err := svc.List(ctx, database.LikeContains("Doc C"), 0, false, 50, 0)
	testutil.AssertNoError(t, err, "title-filtered list")
	testutil.AssertEqual(t, total, int64(2), "title-filtered total")
	for _, pair := range filtered {
		testutil.AssertEqual(t, pair.GroupID, int32(1), "filtered group id")
		testutil.AssertEqual(t, pair.GroupDocs, int32(3), "filtered group docs")
		testutil.AssertEqual(t, pair.GroupPairs, int32(2), "filtered group pairs")
	}
}

func TestDuplicates_ListExactOnly(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()
	a := seedDuplicateDoc(t, client, "Doc A")
	b := seedDuplicateDoc(t, client, "Doc B")
	c := seedDuplicateDoc(t, client, "Doc C")
	d := seedDuplicateDoc(t, client, "Doc D")
	seedOpenPair(t, client, a, b)
	seedOpenPairExact(t, client, c, d)

	_, total, err := svc.List(ctx, "", 0, false, 50, 0)
	testutil.AssertNoError(t, err, "list without the exact filter")
	testutil.AssertEqual(t, total, int64(2), "total without the exact filter")

	exact, total, err := svc.List(ctx, "", 0, true, 50, 0)
	testutil.AssertNoError(t, err, "exact-only list")
	testutil.AssertEqual(t, total, int64(1), "exact-only total")
	testutil.AssertEqual(t, len(exact), 1, "exact-only page length")
	testutil.AssertEqual(t, exact[0].DocAID, c, "exact pair doc a")
	testutil.AssertEqual(t, exact[0].SameTextHash, true, "exact pair text hash flag")
}

func TestDuplicates_ScanStatusTracksSweep(t *testing.T) {
	svc, client, cleanup := newDuplicatesEnv(t)
	defer cleanup()
	ctx := context.Background()

	status, err := svc.ScanStatus(ctx)
	testutil.AssertNoError(t, err, "scan status without any sweep")
	testutil.AssertEqual(t, status.State, DuplicateScanStateIdle, "initial state")
	testutil.AssertEqual(t, status.BatchID, "", "initial batch id")
	testutil.AssertEqual(t, status.LastCompletedAt.Valid, false, "initial last completed")

	batchID, err := svc.EnqueueScan(ctx, testBatchSpec(t, types.Batch.Origin.API))
	testutil.AssertNoError(t, err, "enqueue first sweep")
	status, err = svc.ScanStatus(ctx)
	testutil.AssertNoError(t, err, "scan status while queued")
	testutil.AssertEqual(t, status.State, DuplicateScanStateQueued, "queued state")
	testutil.AssertEqual(t, status.BatchID, batchID, "queued batch id")

	if _, err := client.DB().ExecContext(ctx,
		"UPDATE task SET status = 'processing' WHERE task_type = 'dupscan'"); err != nil {
		t.Fatalf("start sweep: %v", err)
	}
	status, err = svc.ScanStatus(ctx)
	testutil.AssertNoError(t, err, "scan status while running")
	testutil.AssertEqual(t, status.State, DuplicateScanStateRunning, "running state")

	if _, err := client.DB().ExecContext(ctx,
		"UPDATE task SET status = 'completed', completed_at = now() WHERE task_type = 'dupscan'"); err != nil {
		t.Fatalf("complete sweep: %v", err)
	}
	status, err = svc.ScanStatus(ctx)
	testutil.AssertNoError(t, err, "scan status after completion")
	testutil.AssertEqual(t, status.State, DuplicateScanStateIdle, "idle after completion")
	testutil.AssertEqual(t, status.LastCompletedAt.Valid, true, "last completed set")

	batchID, err = svc.EnqueueScan(ctx, testBatchSpec(t, types.Batch.Origin.API))
	testutil.AssertNoError(t, err, "enqueue second sweep")
	status, err = svc.ScanStatus(ctx)
	testutil.AssertNoError(t, err, "scan status for the second sweep")
	testutil.AssertEqual(t, status.State, DuplicateScanStateQueued, "second sweep queued")
	testutil.AssertEqual(t, status.BatchID, batchID, "second sweep batch id")
	testutil.AssertEqual(t, status.LastCompletedAt.Valid, true, "last completed survives a live sweep")

	if _, err := client.DB().ExecContext(ctx,
		"UPDATE task SET status = 'failed' WHERE task_type = 'dupscan' AND status = 'pending'"); err != nil {
		t.Fatalf("fail sweep: %v", err)
	}
	status, err = svc.ScanStatus(ctx)
	testutil.AssertNoError(t, err, "scan status after failure")
	testutil.AssertEqual(t, status.State, DuplicateScanStateIdle, "idle after failure")
	testutil.AssertEqual(t, status.LastCompletedAt.Valid, true, "last completed survives a failure")
}
