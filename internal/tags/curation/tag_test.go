package curation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/types"
)

func newTestTag(t *testing.T) (*Tag, *database.Client) {
	t.Helper()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })
	tag := NewTag(client, testutil.NewTestLogger(), testutil.NewMockEmbedder())
	return tag, client
}

func TestTag_NormalizeAtSave(t *testing.T) {
	svc, _ := newTestTag(t)
	ctx := context.Background()

	t.Run("create with symbols conflicts with seeded canonical", func(t *testing.T) {
		// seed-tags.sql seeds "c++"; submitting "C++ " (uppercase + trailing
		// space) must normalize to "c++" and surface as a conflict, proving
		// Create normalizes at the save chokepoint.
		results, err := svc.Create(ctx, []string{"C++ "}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		testutil.AssertEqual(t, len(results), 1, "one result")
		testutil.AssertEqual(t, results[0].Status, types.Conflict, "conflict against seeded c++")
		testutil.AssertEqual(t, results[0].Entity.Name, "c++", "conflict entity is seeded canonical name")
	})

	t.Run("update with equivalent form is a noop", func(t *testing.T) {
		// Create a fresh tag, then rename it to a form that normalizes to the
		// same stored name. Update must return Noop without touching the
		// embedding store (prevents store churn on equivalent renames).
		createResults, err := svc.Create(ctx, []string{"Machine Learning"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		testutil.AssertEqual(t, createResults[0].Status, types.Created, "created")
		id := createResults[0].Entity.ID

		updateResults, err := svc.Update(ctx, []tags.TagUpdatePair{
			{ID: id, Name: "machine learning"},
		})
		testutil.AssertNoError(t, err, "update")
		testutil.AssertEqual(t, updateResults[0].Status, types.Noop, "noop on equivalent rename")
	})
}

func TestTag_CreatePlannedTx_Rollback(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	tx, err := client.BeginTx(ctx, nil)
	testutil.AssertNoError(t, err, "begin tx")
	defer tx.Rollback()
	txQ := client.WithTx(tx)

	plan, err := svc.buildPlan(ctx, txQ, []string{"tx-test-1", "tx-test-2"}, false)
	testutil.AssertNoError(t, err, "build plan")
	results, newNames, err := svc.CreatePlannedTx(ctx, txQ, plan, false, "auto")
	testutil.AssertNoError(t, err, "create planned tx")
	testutil.AssertEqual(t, len(results), 2, "two results")
	testutil.AssertEqual(t, len(newNames), 2, "two new names")

	for i, r := range results {
		testutil.AssertEqual(t, r.Status, types.Created, "result status")
		if r.Entity.ID == 0 {
			t.Errorf("result[%d] has zero ID", i)
		}
	}

	// Rollback: the tags must not be visible to a new query outside the tx.
	tx.Rollback()
	results2, err := svc.Create(ctx, []string{"tx-test-1"}, tags.StandingAuto)
	testutil.AssertNoError(t, err, "re-create after rollback")
	// After rollback, the tags don't exist, so Create should create them fresh.
	if results2[0].Status != types.Created {
		t.Errorf("status after rollback = %v, want Created", results2[0].Status)
	}
}

func TestTag_AddToStore(t *testing.T) {
	svc, _ := newTestTag(t)
	ctx := context.Background()
	// Should not panic on empty list.
	svc.AddToStore(ctx, nil)
	svc.AddToStore(ctx, []string{})
}

func TestTag_RestoreDeleted_Blocked(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	// Seed a blocked deleted-tag entry with a name containing characters
	// that NormalizeTag transforms (hyphens → spaces).
	const tagDeleted = "restore-test-blocked"
	const tagNormalized = "restore test blocked"
	testutil.AssertNoError(t, client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
		Name: tagDeleted,
		Kind: "blocked",
	}), "seed blocked tag")

	// Restore should re-create the tag and delete the blocklist row.
	row, err := svc.RestoreDeleted(ctx, tagDeleted)
	testutil.AssertNoError(t, err, "restore blocked")
	testutil.AssertEqual(t, row.Name, tagDeleted, "restored name")
	testutil.AssertEqual(t, row.Kind, "blocked", "restored kind")

	// Blocklist entry must be gone (keyed by original name).
	_, err = client.Queries.GetDeletedTag(ctx, tagDeleted)
	testutil.AssertError(t, err, "blocklist row removed")

	// Tag must exist in the tag table under the normalized name.
	tag, err := client.Queries.GetTagByName(ctx, tagNormalized)
	testutil.AssertNoError(t, err, "tag exists after restore")
	testutil.AssertEqual(t, tag.Name, tagNormalized, "tag name")
}

func TestTag_RestoreDeleted_NotFound(t *testing.T) {
	svc, _ := newTestTag(t)
	ctx := context.Background()

	_, err := svc.RestoreDeleted(ctx, "nonexistent-tag")
	testutil.AssertError(t, err, "not found")
}

func TestTag_ListDeleted_NameFilter(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	const seeded = "list deleted needle"
	testutil.AssertNoError(t, client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
		Name: seeded,
		Kind: DeletedTagKindBlocked,
	}), "seed blocked tag")

	t.Run("a mid-name needle matches the seeded row", func(t *testing.T) {
		rows, total, err := svc.ListDeleted(ctx, "deleted needle", 10, 0)
		testutil.AssertNoError(t, err, "search blocked names")
		testutil.AssertEqual(t, total, int64(1), "filtered total")
		testutil.AssertEqual(t, len(rows), 1, "filtered rows")
		testutil.AssertEqual(t, rows[0].Name, seeded, "matched name")
	})

	t.Run("empty text keeps the listing unfiltered", func(t *testing.T) {
		rows, total, err := svc.ListDeleted(ctx, "", 10, 0)
		testutil.AssertNoError(t, err, "list blocked names")
		if total < 1 {
			t.Fatalf("total = %d, the unfiltered list must include the seeded row", total)
		}
		found := false
		for _, row := range rows {
			if row.Name == seeded {
				found = true
			}
		}
		if !found {
			t.Errorf("the seeded row %q is missing from the unfiltered list", seeded)
		}
	})
}

func TestTag_Create_PromotesBirth(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	results, err := svc.Create(ctx, []string{"promote-test-1", "promote-test-2"}, tags.StandingAuto)
	testutil.AssertNoError(t, err, "create")
	testutil.AssertEqual(t, len(results), 2, "two results")
	for _, r := range results {
		testutil.AssertEqual(t, r.Status, types.Created, "result status")
	}

	tag1, err := client.Queries.GetTagByName(ctx, "promote test 1")
	testutil.AssertNoError(t, err, "get tag 1")
	if !tag1.PromotedAt.Valid {
		t.Error("tag created via Create must have promoted_at set")
	}

	tag2, err := client.Queries.GetTagByName(ctx, "promote test 2")
	testutil.AssertNoError(t, err, "get tag 2")
	if !tag2.PromotedAt.Valid {
		t.Error("tag created via Create must have promoted_at set")
	}
}

// TestTag_Create_MidBatchFailureRollsBackWholeBatch pins Create's
// batch-atomic contract: one failing insert must roll back every tag of the
// batch, not just the failing one. Name content cannot make CreateTag fail
// (NormalizeTag strips disallowed characters; duplicates surface as
// conflicts), and Queries is not mockable, so the failure is injected at the
// DB seam with a CHECK constraint.
func TestTag_Create_MidBatchFailureRollsBackWholeBatch(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	_, err := client.DB().ExecContext(ctx,
		`ALTER TABLE tag ADD CONSTRAINT tag_rejects_poison CHECK (name <> 'poison tag')`)
	testutil.AssertNoError(t, err, "add fault-injection constraint")
	t.Cleanup(func() {
		_, _ = client.DB().ExecContext(context.Background(),
			`ALTER TABLE tag DROP CONSTRAINT IF EXISTS tag_rejects_poison`)
	})

	_, err = svc.Create(ctx, []string{"atomic rollback probe", "poison tag"}, tags.StandingAuto)
	testutil.AssertError(t, err, "create must surface the failing insert")

	_, err = client.Queries.GetTagByName(ctx, "atomic rollback probe")
	testutil.AssertError(t, err, "earlier insert in the failed batch must be rolled back")
}

func TestTag_CreatePlannedTx_Quarantined_LeavesProvisional(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	tx, err := client.BeginTx(ctx, nil)
	testutil.AssertNoError(t, err, "begin tx")
	defer tx.Rollback()
	txQ := client.WithTx(tx)

	plan, err := svc.buildPlan(ctx, txQ, []string{"quarantined-tag"}, false)
	testutil.AssertNoError(t, err, "build plan")
	results, newNames, err := svc.CreatePlannedTx(ctx, txQ, plan, true, "auto")
	testutil.AssertNoError(t, err, "create planned tx quarantined")
	testutil.AssertEqual(t, len(results), 1, "one result")
	testutil.AssertEqual(t, len(newNames), 1, "one new name")
	testutil.AssertEqual(t, results[0].Status, types.Created, "created")

	// The result entity for a quarantined birth must not have promoted_at set.
	if results[0].Entity.PromotedAt.Valid {
		t.Error("quarantined birth must have promoted_at NULL")
	}

	// Verify within the transaction (before rollback).
	tag, err := txQ.GetTagByName(ctx, "quarantined tag")
	testutil.AssertNoError(t, err, "get quarantined tag in tx")
	if tag.PromotedAt.Valid {
		t.Error("quarantined tag in DB must have promoted_at NULL")
	}
}

func TestTag_Update_OnlyReembedsPromotedTags(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()
	embedder, ok := svc.embedder.(*testutil.MockEmbedder)
	if !ok {
		t.Fatalf("unexpected embedder type %T", svc.embedder)
	}

	// Create a promoted tag (via Create, which promotes).
	createResults, err := svc.Create(ctx, []string{"update-reembed-src"}, tags.StandingAuto)
	testutil.AssertNoError(t, err, "create promoted tag")
	testutil.AssertEqual(t, createResults[0].Status, types.Created, "created")
	promotedID := createResults[0].Entity.ID

	// Verify the tag is promoted in the DB.
	tag, err := client.Queries.GetTag(ctx, promotedID)
	testutil.AssertNoError(t, err, "get created tag")
	if !tag.PromotedAt.Valid {
		t.Fatalf("created tag must be promoted, got promoted_at=%v", tag.PromotedAt)
	}

	// Rename the promoted tag — the new normalized name should enter the store.
	updateResults, err := svc.Update(ctx, []tags.TagUpdatePair{
		{ID: promotedID, Name: "update-reembed-dst"},
	})
	testutil.AssertNoError(t, err, "update promoted tag")
	testutil.AssertEqual(t, updateResults[0].Status, types.Updated, "updated")
	if !embedder.Has("update reembed dst") {
		t.Error("renamed promoted tag must be added to the embedder store")
	}
}

func TestTag_CreateAndUnblock(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	testutil.AssertNoError(t, client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
		Name: "recreate me",
		Kind: DeletedTagKindBlocked,
	}), "seed blocked tag")

	// Create alone must refuse a blocklisted name and keep the blocklist row:
	// the automatic paths rely on it to keep guarding a deleted name.
	results, err := svc.Create(ctx, []string{"recreate me"}, tags.StandingAuto)
	testutil.AssertNoError(t, err, "create")
	testutil.AssertEqual(t, results[0].Status, types.Invalid, "blocklisted name is not registered")
	if _, err := client.Queries.GetDeletedTag(ctx, "recreate me"); err != nil {
		t.Fatalf("Create must not clear the blocklist row: %v", err)
	}

	// CreateAndUnblock is the operator path: re-creating the name unblocks it.
	results, err = svc.CreateAndUnblock(ctx, []string{"Recreate Me"})
	testutil.AssertNoError(t, err, "create and unblock")
	testutil.AssertEqual(t, results[0].Status, types.Created, "created by the unblock path")
	if _, err := client.Queries.GetDeletedTag(ctx, "recreate me"); err == nil {
		t.Fatal("CreateAndUnblock must clear the blocklist row")
	}
}

func TestTag_ListProvisional(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	// Create a tag and set promoted_at = NULL to make it provisional.
	tagID := database.MustCreateTag(t, client.Queries, "list-prov-tag")
	_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", tagID)
	testutil.AssertNoError(t, err, "set provisional")

	// Create a document and link it to the tag.
	docID := database.CreateUniqueDocument(t, client.Queries, "prov-doc")
	database.MustAddDocumentTag(t, client.Queries, docID, tagID)

	// ListProvisional must return the provisional tag.
	page, err := svc.ListProvisional(ctx, ProvisionalFilter{}, 0, 50, 0, false)
	testutil.AssertNoError(t, err, "list provisional")
	rows := page.Rows
	if len(rows) == 0 {
		t.Fatal("expected at least one provisional tag")
	}
	found := false
	for _, row := range rows {
		if row.ID == tagID {
			found = true
			if row.DocumentCount != 1 {
				t.Errorf("DocumentCount = %d, want 1", row.DocumentCount)
			}
		}
	}
	if !found {
		t.Errorf("tag %d not found in provisional list", tagID)
	}

	// CountProvisional must match.
	count, _, err := svc.CountProvisional(ctx, ProvisionalFilter{}, 0, false)
	testutil.AssertNoError(t, err, "count provisional")
	if count < 1 {
		t.Errorf("CountProvisional = %d, want >= 1", count)
	}
}

// TestTag_ListProvisionalOrder pins the newest/oldest page ordering: the default lists the newer row
// before the older one and OldestFirst reverses that.
func TestTag_ListProvisionalOrder(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	docID := database.CreateUniqueDocument(t, client.Queries, "prov-order-doc")
	seed := func(name, createdAt string) int64 {
		id := database.MustCreateTag(t, client.Queries, name)
		_, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = NULL, created_at = $2::timestamptz WHERE id = $1", id, createdAt)
		testutil.AssertNoError(t, err, "set provisional and created_at")
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		return id
	}
	olderID := seed("order older tag", "2026-01-01T00:00:00Z")
	newerID := seed("order newer tag", "2026-02-01T00:00:00Z")

	newestPage, err := svc.ListProvisional(ctx, ProvisionalFilter{}, 0, 1000, 0, false)
	testutil.AssertNoError(t, err, "list newest")
	oldestPage, err := svc.ListProvisional(ctx, ProvisionalFilter{OldestFirst: true}, 0, 1000, 0, false)
	testutil.AssertNoError(t, err, "list oldest")
	newest, oldest := newestPage.Rows, oldestPage.Rows

	position := func(rows []ProvisionalTag, id int64) int {
		for i, row := range rows {
			if row.ID == id {
				return i
			}
		}
		return -1
	}

	older, newer := position(newest, olderID), position(newest, newerID)
	if older < 0 || newer < 0 || older < newer {
		t.Errorf("newest-first positions older=%d newer=%d, want the older row after the newer one", older, newer)
	}
	older, newer = position(oldest, olderID), position(oldest, newerID)
	if older < 0 || newer < 0 || older > newer {
		t.Errorf("oldest-first positions older=%d newer=%d, want the older row before the newer one", older, newer)
	}

	// the unfiltered page is sliced in SQL, so the limit/offset pages pin that slice: each page returns the
	// next row of the requested order and every page carries the full queue total
	pageOne, err := svc.ListProvisional(ctx, ProvisionalFilter{}, 0, 1, 0, false)
	testutil.AssertNoError(t, err, "list newest page one")
	pageTwo, err := svc.ListProvisional(ctx, ProvisionalFilter{}, 0, 1, 1, false)
	testutil.AssertNoError(t, err, "list newest page two")
	oldestTail, err := svc.ListProvisional(ctx, ProvisionalFilter{OldestFirst: true}, 0, 1, 1, false)
	testutil.AssertNoError(t, err, "list oldest page two")
	if len(pageOne.Rows) != 1 || pageOne.Rows[0].ID != newerID {
		t.Errorf("newest-first page one = %v, want only the newer row", pageOne.Rows)
	}
	if len(pageTwo.Rows) != 1 || pageTwo.Rows[0].ID != olderID {
		t.Errorf("newest-first page two = %v, want only the older row", pageTwo.Rows)
	}
	if len(oldestTail.Rows) != 1 || oldestTail.Rows[0].ID != newerID {
		t.Errorf("oldest-first page two = %v, want only the newer row", oldestTail.Rows)
	}
	if pageOne.Total != 2 || pageTwo.Total != 2 {
		t.Errorf("page totals = %d %d, want the queue size on every page", pageOne.Total, pageTwo.Total)
	}
}

// completeDeferCriteria is a complete rubric whose judge abstained: the pinned rules derive defer from
// it, and its defer key reads true as a criterion state.
const completeDeferCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":true}`

// insertProvisionalVerdict records the judge's rubric answer for a
// provisional tag under the current policy version; an empty outcome
// leaves the row without one, matching the legacy rows the verdict
// filter must still classify.
func insertProvisionalVerdict(t *testing.T, client *database.Client, docID int64, tagName, criteria string, pass bool, outcome string) {
	t.Helper()
	_, err := client.Queries.InsertTagQualityEvent(context.Background(), database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       tagName,
		Criteria:      json.RawMessage(criteria),
		Pass:          pass,
		Outcome:       sql.NullString{String: outcome, Valid: outcome != ""},
		VerdictModel:  sql.NullString{String: "test-judge", Valid: true},
		PolicyVersion: analyzer.TagQualityVersion,
		Fresh:         true,
	})
	testutil.AssertNoError(t, err, "insert quality event")
}

func TestTag_ListProvisionalFilters(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	// All fixtures hang off one document: linking it makes each tag part
	// of the provisional queue, and an empty criteria skips the verdict
	// insert so the tag stays unjudged.
	docID := database.CreateUniqueDocument(t, client.Queries, "prov-filter-doc")

	seed := func(name, criteria string, pass bool, outcome string) int64 {
		id := database.MustCreateTag(t, client.Queries, name)
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		if criteria != "" {
			row, err := client.Queries.GetTag(ctx, id)
			testutil.AssertNoError(t, err, "read fixture tag")
			insertProvisionalVerdict(t, client, docID, row.Name, criteria, pass, outcome)
		}
		return id
	}

	admitID := seed("prov-filter-admit",
		`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`,
		true, "admit")
	failID := seed("prov-filter-fail", `{"atomic":false}`, false, "")
	deferredID := seed("prov-filter-deferred", completeDeferCriteria, false, "")
	rejectID := seed("prov-filter-reject", `{"atomic":false}`, false, "reject")
	unjudgedID := seed("prov-filter-unjudged", "", false, "")

	// Assertions stay scoped to this test's fixture ids and the limit
	// keeps the whole filtered set on one page: the package database is
	// shared with the other tests, so global counts are not stable.
	cases := []struct {
		name   string
		filter ProvisionalFilter
		want   []int64
		drop   []int64
	}{
		{
			name:   "unfiltered queue holds every fixture",
			filter: ProvisionalFilter{},
			want:   []int64{admitID, failID, deferredID, rejectID, unjudgedID},
		},
		{
			name:   "criterion fail matches only the failing verdict rows",
			filter: ProvisionalFilter{Atomic: "false"},
			want:   []int64{failID, rejectID},
			drop:   []int64{admitID, deferredID, unjudgedID},
		},
		{
			name:   "criterion absent covers missing keys and unjudged tags",
			filter: ProvisionalFilter{SubjectMatter: "absent"},
			want:   []int64{failID, rejectID, unjudgedID},
			drop:   []int64{admitID, deferredID},
		},
		{
			name:   "criterion pass matches the rubric answer",
			filter: ProvisionalFilter{Defer: "true"},
			want:   []int64{deferredID},
			drop:   []int64{admitID, failID, rejectID, unjudgedID},
		},
		{
			name:   "verdict none selects the tags without a verdict row",
			filter: ProvisionalFilter{Verdict: "none"},
			want:   []int64{unjudgedID},
			drop:   []int64{admitID, failID, deferredID, rejectID},
		},
		{
			name:   "verdict admit follows the pass flag",
			filter: ProvisionalFilter{Verdict: "admit"},
			want:   []int64{admitID},
			drop:   []int64{failID, deferredID, rejectID, unjudgedID},
		},
		{
			name:   "verdict defer derives from the rubric answers",
			filter: ProvisionalFilter{Verdict: "defer"},
			want:   []int64{deferredID},
			drop:   []int64{admitID, failID, rejectID, unjudgedID},
		},
		{
			name:   "verdict reject joins derived and recorded outcomes",
			filter: ProvisionalFilter{Verdict: "reject"},
			want:   []int64{failID, rejectID},
			drop:   []int64{admitID, deferredID, unjudgedID},
		},
		{
			name:   "criteria and verdict combine with AND",
			filter: ProvisionalFilter{Atomic: "false", Verdict: "reject"},
			want:   []int64{failID, rejectID},
			drop:   []int64{admitID, deferredID, unjudgedID},
		},
		{
			name:   "disagreeing criteria and verdict yield nothing",
			filter: ProvisionalFilter{Atomic: "false", Verdict: "none"},
			drop:   []int64{admitID, failID, deferredID, rejectID, unjudgedID},
		},
		{
			name:   "state no_verdict selects only the unjudged rows",
			filter: ProvisionalFilter{States: []string{"no_verdict"}},
			want:   []int64{unjudgedID},
			drop:   []int64{admitID, failID, deferredID, rejectID},
		},
		{
			name:   "state admitted follows the pass flag",
			filter: ProvisionalFilter{States: []string{"admitted"}},
			want:   []int64{admitID},
			drop:   []int64{failID, deferredID, rejectID, unjudgedID},
		},
		{
			name:   "state deferred matches the rubric abstention",
			filter: ProvisionalFilter{States: []string{"deferred"}},
			want:   []int64{deferredID},
			drop:   []int64{admitID, failID, rejectID, unjudgedID},
		},
		{
			name:   "state rejected joins derived and recorded outcomes",
			filter: ProvisionalFilter{States: []string{"rejected"}},
			want:   []int64{failID, rejectID},
			drop:   []int64{admitID, deferredID, unjudgedID},
		},
		{
			name:   "state values combine as alternatives",
			filter: ProvisionalFilter{States: []string{"deferred", "admitted"}},
			want:   []int64{admitID, deferredID},
			drop:   []int64{failID, rejectID, unjudgedID},
		},
		{
			name:   "state combines with criteria by AND",
			filter: ProvisionalFilter{States: []string{"rejected"}, Defer: "true"},
			drop:   []int64{admitID, failID, deferredID, rejectID, unjudgedID},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, err := svc.ListProvisional(ctx, tc.filter, 0, 500, 0, false)
			testutil.AssertNoError(t, err, "list provisional")
			rows := page.Rows
			count, _, err := svc.CountProvisional(ctx, tc.filter, 0, false)
			testutil.AssertNoError(t, err, "count provisional")
			if count != int64(len(rows)) {
				t.Errorf("filtered count = %d, len(rows) = %d, they must agree", count, len(rows))
			}

			present := make(map[int64]bool, len(rows))
			for _, row := range rows {
				present[row.ID] = true
			}
			for _, id := range tc.want {
				if !present[id] {
					t.Errorf("filter %+v: fixture %d missing from the list", tc.filter, id)
				}
			}
			for _, id := range tc.drop {
				if present[id] {
					t.Errorf("filter %+v: fixture %d must be excluded from the list", tc.filter, id)
				}
			}
		})
	}
}

// TestTag_CountProvisionalStateFacets pins the facet contract the review menu reads: counts are scoped
// by the same name filter as the list, keyed by the canonical state vocabulary with entries only for states
// that matched a row, and computed over the base set regardless of the state filter so the menu can show
// what each unselected value would add.
func TestTag_CountProvisionalStateFacets(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()
	docID := database.CreateUniqueDocument(t, client.Queries, "prov facets doc")

	seed := func(name, criteria string, pass bool, outcome string) {
		id := database.MustCreateTag(t, client.Queries, name)
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		if criteria != "" {
			row, err := client.Queries.GetTag(ctx, id)
			testutil.AssertNoError(t, err, "read fixture tag")
			insertProvisionalVerdict(t, client, docID, row.Name, criteria, pass, outcome)
		}
	}

	// MustCreateTag normalizes names, so the scope prefix carries spaces like the stored names.
	seed("prov facets admit",
		`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`,
		true, "admit")
	seed("prov facets deferred", completeDeferCriteria, false, "")
	seed("prov facets reject", `{"atomic":false}`, false, "reject")
	seed("prov facets unjudged", "", false, "")
	// an old-stamp hold exercises the stamp-agnostic identity hold read
	database.MustCreateTag(t, client.Queries, "provfacetsanchor")
	seed("prov facets old hold", "", false, "")
	if _, err := client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "prov facets old hold",
		Criteria:       []byte(`{"proposed_fold":"provfacetsanchor"}`),
		Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
		RuleSetVersion: "v9",
	}); err != nil {
		t.Fatalf("seed the old-stamp refused fold: %v", err)
	}

	filter := ProvisionalFilter{NameContains: "prov facets "}

	_, withoutFacets, err := svc.CountProvisional(ctx, filter, 0, false)
	testutil.AssertNoError(t, err, "count without facets")
	if withoutFacets != nil {
		t.Errorf("facets = %v, must stay nil when not requested", withoutFacets)
	}

	total, facets, err := svc.CountProvisional(ctx, filter, 0, true)
	testutil.AssertNoError(t, err, "count with facets")
	page, err := svc.ListProvisional(ctx, filter, 0, 500, 0, false)
	testutil.AssertNoError(t, err, "list scoped fixtures")
	rows := page.Rows
	if total != int64(len(rows)) {
		t.Errorf("facet total = %d, len(rows) = %d, they must agree", total, len(rows))
	}

	// the facet map carries one entry per state that matched at least one row; every other canonical state
	// reads zero through the map's missing-key value
	want := map[string]int64{
		"no_verdict":     2,
		"admitted":       1,
		"deferred":       1,
		"rejected":       1,
		"identity_hold":  1,
		"needs_decision": 1,
		"unblocked":      1,
	}
	if len(facets) != len(want) {
		t.Errorf("facet map has %d keys, want the %d states with rows: %v", len(facets), len(want), facets)
	}
	for _, value := range ProvisionalStateValues() {
		if facets[value] != want[value] {
			t.Errorf("facet %q = %d, want %d", value, facets[value], want[value])
		}
	}

	// Every state's own list must agree with the facet that reports it: one classifier feeds both the list
	// and the facet counts, so parity is the drift net.
	for _, value := range ProvisionalStateValues() {
		page, err := svc.ListProvisional(ctx, ProvisionalFilter{
			NameContains: filter.NameContains,
			States:       []string{value},
		}, 0, 500, 0, false)
		testutil.AssertNoError(t, err, "list by state")
		stateRows := page.Rows
		if int64(len(stateRows)) != facets[value] {
			t.Errorf("state %q: list returned %d rows, facet reports %d", value, len(stateRows), facets[value])
		}
	}

	// The state filter narrows the total but leaves the facet base untouched.
	narrowed, narrowedFacets, err := svc.CountProvisional(ctx, ProvisionalFilter{
		NameContains: filter.NameContains,
		States:       []string{"deferred"},
	}, 0, true)
	testutil.AssertNoError(t, err, "count narrowed by state")
	if narrowed != 1 {
		t.Errorf("narrowed total = %d, want 1", narrowed)
	}
	if narrowedFacets["admitted"] != 1 {
		t.Errorf("facet admitted = %d under a deferred filter, want the base-set count 1", narrowedFacets["admitted"])
	}
}

func TestTag_ProvisionalFloorReached(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	seed := func(name, reason string, docs int, keptDemoted bool) int64 {
		id := database.MustCreateTag(t, client.Queries, name)
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")
		row, err := client.Queries.GetTag(ctx, id)
		testutil.AssertNoError(t, err, "read fixture tag")
		var firstDocID int64
		for i := range docs {
			docID := database.CreateUniqueDocument(t, client.Queries, name)
			if i == 0 {
				firstDocID = docID
			}
			database.MustAddDocumentTag(t, client.Queries, docID, id)
		}
		insertProvisionalVerdict(t, client, firstDocID, row.Name, completeDeferCriteria, false, "")
		_, err = client.DB().ExecContext(ctx,
			"UPDATE tag SET demoted_at = now(), demoted_reason = $2 WHERE id = $1", id, reason)
		testutil.AssertNoError(t, err, "demote fixture")
		if keptDemoted {
			_, err = client.DB().ExecContext(ctx,
				"UPDATE tag SET kept_demoted_at = now() WHERE id = $1", id)
			testutil.AssertNoError(t, err, "keep-demoted fixture")
		}
		return id
	}

	reachedID := seed("prov floor reached", "mass_decay", 2, false)
	belowID := seed("prov floor below", "mass_decay", 1, false)
	operatorID := seed("prov floor operator", "operator", 2, false)
	keptDemotedID := seed("prov floor kept demoted", "mass_decay", 2, true)

	page, err := svc.ListProvisional(ctx, ProvisionalFilter{
		NameContains: "prov floor ",
		States:       []string{"floor_reached"},
	}, 2, 50, 0, false)
	testutil.AssertNoError(t, err, "list floor reached")
	rows := page.Rows
	if len(rows) != 1 || rows[0].ID != reachedID {
		t.Fatalf("floor_reached list = %v, want only %d", rows, reachedID)
	}
	if !rows[0].FloorReached {
		t.Errorf("the reported row's floor_reached column is false")
	}

	allPage, err := svc.ListProvisional(ctx, ProvisionalFilter{NameContains: "prov floor "}, 2, 50, 0, false)
	testutil.AssertNoError(t, err, "list all fixtures")
	all := allPage.Rows
	flags := make(map[int64]bool, len(all))
	for _, row := range all {
		flags[row.ID] = row.FloorReached
	}
	for id, want := range map[int64]bool{
		reachedID:     true,
		belowID:       false,
		operatorID:    false,
		keptDemotedID: false,
	} {
		if flags[id] != want {
			t.Errorf("tag %d floor_reached = %t, want %t", id, flags[id], want)
		}
	}

	total, facets, err := svc.CountProvisional(ctx, ProvisionalFilter{
		NameContains: "prov floor ",
		States:       []string{"floor_reached"},
	}, 2, true)
	testutil.AssertNoError(t, err, "count floor reached")
	testutil.AssertEqual(t, total, int64(1), "narrowed total")
	testutil.AssertEqual(t, facets["floor_reached"], int64(1), "floor reached facet")
}

func TestTag_LatestQualityEventsForNames(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	tagID := database.MustCreateTag(t, client.Queries, "quality-events-tag")
	docID := database.CreateUniqueDocument(t, client.Queries, "quality-test-doc")
	database.MustAddDocumentTag(t, client.Queries, docID, tagID)

	// Insert a quality event.
	criteria := []byte(`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`)
	_, err := client.Queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       "quality-events-tag",
		Criteria:      criteria,
		Pass:          true,
		VerdictModel:  sql.NullString{String: "test-model", Valid: true},
		PolicyVersion: analyzer.TagQualityVersion,
		Fresh:         true,
	})
	testutil.AssertNoError(t, err, "insert quality event")

	events, err := svc.LatestQualityEventsForNames(ctx, []string{"quality-events-tag"})
	testutil.AssertNoError(t, err, "latest events")
	testutil.AssertEqual(t, len(events), 1, "one event")
	testutil.AssertEqual(t, events[0].Pass, true, "pass")
	testutil.AssertEqual(t, events[0].VerdictModel.String, "test-model", "model")
	testutil.AssertEqual(t, events[0].TagName, "quality-events-tag", "tag name")

	// Non-existent name returns nothing.
	events, err = svc.LatestQualityEventsForNames(ctx, []string{"nonexistent"})
	testutil.AssertNoError(t, err, "nonexistent")
	testutil.AssertEqual(t, len(events), 0, "no events")
}

func TestTag_Promote(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	t.Run("promote a provisional tag", func(t *testing.T) {
		// Create a tag and set promoted_at = NULL to make it provisional.
		tagID := database.MustCreateTag(t, client.Queries, "promote-me-tag")
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set provisional")

		tag, err := svc.Get(ctx, tagID)
		testutil.AssertNoError(t, err, "get tag")
		if tag.PromotedAt.Valid {
			t.Fatal("tag should not be promoted yet")
		}

		tag, status, err := svc.Promote(ctx, tagID, "test-reason")
		testutil.AssertNoError(t, err, "promote")
		testutil.AssertEqual(t, status, types.PromotePromoted, "promoted status")

		// Re-fetch to verify the update persisted.
		tag, err = svc.Get(ctx, tagID)
		testutil.AssertNoError(t, err, "re-fetch after promote")
		if !tag.PromotedAt.Valid {
			t.Error("tag should be promoted now")
		}
	})

	t.Run("already promoted", func(t *testing.T) {
		// a base-form name is not flagged by M2 and promotes at birth
		results, err := svc.Create(ctx, []string{"promote-tag"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		testutil.AssertEqual(t, results[0].Status, types.Created, "created")
		tagID := results[0].Entity.ID

		_, status, err := svc.Promote(ctx, tagID, "test-reason")
		testutil.AssertNoError(t, err, "promote again")
		testutil.AssertEqual(t, status, types.PromoteAlreadyPromoted, "already promoted")
	})

	t.Run("not found", func(t *testing.T) {
		_, status, err := svc.Promote(ctx, 999999, "test-reason")
		testutil.AssertNoError(t, err, "not found")
		testutil.AssertEqual(t, status, types.PromoteNotFound, "not found status")
	})
}

func TestTag_Demote(t *testing.T) {
	ctx := context.Background()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })
	embedder := testutil.NewMockEmbedder()
	svc := NewTag(client, testutil.NewTestLogger(), embedder)

	t.Run("demotion revokes the store copy and records why", func(t *testing.T) {
		results, err := svc.Create(ctx, []string{"demote-standings"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		tagID := results[0].Entity.ID
		name := results[0].Entity.Name
		_, err = client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set standing")
		testutil.AssertNoError(t, embedder.AddToStore(ctx, []string{name}), "seed the store copy")

		_, status, err := svc.Demote(ctx, tagID, "mass_decay")
		testutil.AssertNoError(t, err, "demote")
		testutil.AssertEqual(t, status, types.DemoteDemoted, "demoted status")

		if embedder.Has(name) {
			t.Error("the demoted name must leave the embedding store")
		}
		tag, err := svc.Get(ctx, tagID)
		testutil.AssertNoError(t, err, "re-fetch")
		if tag.PromotedAt.Valid {
			t.Error("the value should have lost its standing")
		}
		if !tag.DemotedAt.Valid {
			t.Error("the revocation should be recorded on the row")
		}
		testutil.AssertEqual(t, tag.DemotedReason.String, "mass_decay", "the row names the evidence")
	})

	t.Run("promoting again restores standing and clears the record", func(t *testing.T) {
		results, err := svc.Create(ctx, []string{"demote-restored"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		tagID := results[0].Entity.ID
		name := results[0].Entity.Name
		_, err = client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set standing")

		_, status, err := svc.Demote(ctx, tagID, "mass_decay")
		testutil.AssertNoError(t, err, "demote")
		testutil.AssertEqual(t, status, types.DemoteDemoted, "demoted status")

		_, promoteStatus, err := svc.Promote(ctx, tagID, "operator")
		testutil.AssertNoError(t, err, "promote")
		testutil.AssertEqual(t, promoteStatus, types.PromotePromoted, "re-admission")

		tag, err := svc.Get(ctx, tagID)
		testutil.AssertNoError(t, err, "re-fetch")
		if !tag.PromotedAt.Valid {
			t.Error("the value is promoted again")
		}
		if tag.DemotedAt.Valid || tag.DemotedReason.Valid {
			t.Error("re-admission must clear the demotion record")
		}
		if !embedder.Has(name) {
			t.Error("the restored value returns to the embedding store")
		}
	})

	t.Run("seeded values are refused", func(t *testing.T) {
		tagID := database.MustCreateTag(t, client.Queries, "demote-seeded")
		_, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = now(), seeded = true WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set standing and seeded")

		_, status, err := svc.Demote(ctx, tagID, "operator")
		testutil.AssertNoError(t, err, "demote seeded")
		testutil.AssertEqual(t, status, types.DemoteSeeded, "seeded status")

		tag, err := svc.Get(ctx, tagID)
		testutil.AssertNoError(t, err, "re-fetch")
		if !tag.PromotedAt.Valid {
			t.Error("an operator-owned value keeps its standing")
		}
		if tag.DemotedAt.Valid {
			t.Error("a refused demotion leaves no record")
		}
	})

	t.Run("not promoted", func(t *testing.T) {
		tagID := database.MustCreateTag(t, client.Queries, "demote-pending")
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", tagID)
		testutil.AssertNoError(t, err, "set provisional")

		_, status, err := svc.Demote(ctx, tagID, "operator")
		testutil.AssertNoError(t, err, "demote provisional")
		testutil.AssertEqual(t, status, types.DemoteNotPromoted, "not promoted status")

		tag, err := svc.Get(ctx, tagID)
		testutil.AssertNoError(t, err, "re-fetch")
		if tag.DemotedAt.Valid {
			t.Error("a provisional value has no standing to revoke")
		}
	})

	t.Run("not found", func(t *testing.T) {
		_, status, err := svc.Demote(ctx, 999999, "operator")
		testutil.AssertNoError(t, err, "not found")
		testutil.AssertEqual(t, status, types.DemoteNotFound, "not found status")
	})
}

func TestTag_ApplyAliasPlan(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	canonicalID := database.MustCreateTag(t, client.Queries, "alias canonical tag")
	loserID := database.MustCreateTag(t, client.Queries, "alias loser tag")

	onlyLoser := database.CreateUniqueDocument(t, client.Queries, "alias-doc-1")
	both := database.CreateUniqueDocument(t, client.Queries, "alias-doc-2")
	database.MustAddDocumentTag(t, client.Queries, onlyLoser, loserID)
	database.MustAddDocumentTag(t, client.Queries, both, loserID)
	database.MustAddDocumentTag(t, client.Queries, both, canonicalID)

	// the loser owns an alias: it must retarget onto the canonical, no chains
	_, err := client.Queries.InsertTagAlias(ctx, database.InsertTagAliasParams{
		AliasName:      "old loser alias",
		CanonicalTagID: loserID,
		RuleSetVersion: tags.IdentityRuleSetVersion,
	})
	testutil.AssertNoError(t, err, "seed alias on the loser")

	outcomes, err := svc.ApplyAliasPlan(ctx, []tags.AliasAction{
		{AliasName: "alias loser tag", Canonical: "alias canonical tag", RemoveExistingTag: true},
		{AliasName: "never a row", Canonical: "alias canonical tag"},
	})
	testutil.AssertNoError(t, err, "apply alias plan")
	testutil.AssertEqual(t, len(outcomes), 2, "one outcome per action")
	testutil.AssertEqual(t, outcomes[0].Applied, true, "the loser collapse applies")
	// only the loser-only document moves; the dual-tagged one already carries the canonical
	testutil.AssertEqual(t, outcomes[0].Reassigned, int64(1), "the plan counts the re-pointed documents")
	testutil.AssertEqual(t, outcomes[1].Applied, true, "the alias-only action applies")
	testutil.AssertEqual(t, outcomes[1].Reassigned, int64(0), "an alias-only action moves no documents")

	if _, err := client.Queries.GetTagByName(ctx, "alias loser tag"); err == nil {
		t.Error("loser tag row must be removed")
	}

	canonicalDocs, err := client.Queries.GetTagDocumentIDs(ctx, canonicalID)
	testutil.AssertNoError(t, err, "canonical assignments")
	testutil.AssertEqual(t, len(canonicalDocs), 2, "both documents re-point onto the canonical")
	loserDocs, err := client.Queries.GetTagDocumentIDs(ctx, loserID)
	testutil.AssertNoError(t, err, "loser assignments")
	testutil.AssertEqual(t, len(loserDocs), 0, "no assignment keeps pointing at the loser")

	alias, err := client.Queries.GetTagAliasByName(ctx, "alias loser tag")
	testutil.AssertNoError(t, err, "loser name becomes an alias")
	testutil.AssertEqual(t, alias.CanonicalTagID, canonicalID, "alias target")
	testutil.AssertEqual(t, alias.RuleSetVersion, tags.IdentityRuleSetVersion, "alias rule-set version")

	oldAlias, err := client.Queries.GetTagAliasByName(ctx, "old loser alias")
	testutil.AssertNoError(t, err, "the loser's own alias survives")
	testutil.AssertEqual(t, oldAlias.CanonicalTagID, canonicalID, "retargeted onto the canonical")

	neverAlias, err := client.Queries.GetTagAliasByName(ctx, "never a row")
	testutil.AssertNoError(t, err, "a never-registered name becomes an alias directly")
	testutil.AssertEqual(t, neverAlias.CanonicalTagID, canonicalID, "alias target")
	if _, err := client.Queries.GetTagByName(ctx, "never a row"); err == nil {
		t.Error("an alias name must not register a tag row")
	}

	t.Run("registration consults the alias", func(t *testing.T) {
		results, err := svc.Create(ctx, []string{"alias loser tag"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create through alias")
		testutil.AssertEqual(t, len(results), 1, "one result")
		testutil.AssertEqual(t, results[0].Status, types.Apply, "apply through alias")
		testutil.AssertEqual(t, results[0].Entity.ID, canonicalID, "canonical entity")
	})

	t.Run("blocked names are never aliased", func(t *testing.T) {
		testutil.AssertNoError(t, client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
			Name: "blocked loser",
			Kind: DeletedTagKindBlocked,
		}), "seed blocked tag")

		outcomes, err := svc.ApplyAliasPlan(ctx, []tags.AliasAction{
			{AliasName: "blocked loser", Canonical: "alias canonical tag"},
		})
		testutil.AssertNoError(t, err, "apply blocked alias")
		testutil.AssertEqual(t, outcomes[0].Applied, false, "a blocklisted name reports the action as not applied")

		if _, err := client.Queries.GetTagAliasByName(ctx, "blocked loser"); err == nil {
			t.Error("a blocklisted name must never be aliased")
		}
	})
}

func TestTag_CreatePlannedTx_StoresNormalizedName(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	tx, err := client.BeginTx(ctx, nil)
	testutil.AssertNoError(t, err, "begin tx")
	defer tx.Rollback()
	txQ := client.WithTx(tx)

	plan := tags.Plan{Registrations: []tags.Registration{{
		Input:       "Boundary Topic",
		Name:        "Boundary Topic",
		Disposition: tags.DispositionRegister,
	}}}
	results, _, err := svc.CreatePlannedTx(ctx, txQ, plan, false, "auto")
	testutil.AssertNoError(t, err, "create planned")
	testutil.AssertEqual(t, len(results), 1, "one result")
	testutil.AssertEqual(t, results[0].Status, types.Created, "created")
	testutil.AssertEqual(t, results[0].Entity.Name, "boundary topic", "entity carries the normalized name")

	if _, err := txQ.GetTagByName(ctx, "boundary topic"); err != nil {
		t.Errorf("stored row under the normalized name: %v", err)
	}
}

func TestTag_CreatePlannedTx_WritesCompositionEvidence(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()
	docID := database.CreateUniqueDocument(t, client.Queries, "composition-evidence")

	tx, err := client.BeginTx(ctx, nil)
	testutil.AssertNoError(t, err, "begin tx")
	defer tx.Rollback()
	txQ := client.WithTx(tx)

	// the row carries a parts reading when one exists, and none when it does not, so the nullable column
	// must distinguish a computed false from an absent reading rather than collapsing both to null
	reconstructible := true
	notReconstructible := false

	plan := tags.Plan{Composition: []tags.CompositionRow{
		{
			DocumentID:      docID,
			Candidate:       "  Russian History ",
			Parts:           []string{"Russia", "History"},
			Disposition:     tags.CompositionSplit,
			Reason:          tags.CompositionReasonJudge,
			CriteriaVersion: analyzer.TagSplitVersion,
			Model:           "judge-model",
			Reconstructible: &reconstructible,
		},
		{
			DocumentID:      docID,
			Candidate:       "Cold War",
			Disposition:     tags.CompositionKeep,
			Reason:          tags.CompositionReasonJudge,
			CriteriaVersion: analyzer.TagSplitVersion,
			Model:           "judge-model",
		},
		{
			DocumentID:      docID,
			Candidate:       "Social Ecology",
			Disposition:     tags.CompositionDrop,
			Reason:          tags.CompositionReasonPartRejected,
			CriteriaVersion: analyzer.TagSplitVersion,
			Reconstructible: &notReconstructible,
			Model:           "judge-model",
		},
	}}
	_, _, err = svc.CreatePlannedTx(ctx, txQ, plan, false, "auto")
	testutil.AssertNoError(t, err, "create planned tx")
	testutil.AssertNoError(t, tx.Commit(), "commit composition evidence")

	rows, err := client.DB().QueryContext(ctx,
		`SELECT candidate, parts::text, disposition, reason, criteria_version, model, reconstructible
		 FROM tag_composition_event WHERE document_id = $1 ORDER BY id`, docID)
	testutil.AssertNoError(t, err, "read composition evidence")
	defer rows.Close()

	type evidence struct {
		candidate, parts, disposition, reason, criteriaVersion string
		model                                                  sql.NullString
		reconstructible                                        sql.NullBool
	}
	var got []evidence
	for rows.Next() {
		var e evidence
		testutil.AssertNoError(t, rows.Scan(&e.candidate, &e.parts, &e.disposition, &e.reason, &e.criteriaVersion, &e.model, &e.reconstructible), "scan composition evidence")
		got = append(got, e)
	}
	testutil.AssertNoError(t, rows.Err(), "iterate composition evidence")
	testutil.AssertEqual(t, len(got), 3, "one row per verdict")

	// a NULL parts column would fail the scan: keep and drop rows encode
	// the empty array instead
	testutil.AssertEqual(t, got[0].candidate, "russian history", "candidate normalized at the write boundary")
	testutil.AssertEqual(t, got[0].disposition, tags.CompositionSplit, "split disposition")
	testutil.AssertEqual(t, got[0].reason, tags.CompositionReasonJudge, "split reason")
	testutil.AssertEqual(t, got[0].criteriaVersion, analyzer.TagSplitVersion, "criteria version")
	testutil.AssertEqual(t, got[0].model.Valid && got[0].model.String == "judge-model", true, "fresh verdict carries its model")
	if !slices.Equal(decodeParts(t, got[0].parts), []string{"russia", "history"}) {
		t.Errorf("split parts = %v, want [russia history]", decodeParts(t, got[0].parts))
	}

	testutil.AssertEqual(t, got[1].parts, "[]", "keep row encodes empty parts")
	testutil.AssertEqual(t, got[1].disposition, tags.CompositionKeep, "keep disposition")
	testutil.AssertEqual(t, got[1].model.Valid && got[1].model.String == "judge-model", true, "keep row carries its model")

	testutil.AssertEqual(t, got[2].parts, "[]", "drop row encodes empty parts")
	testutil.AssertEqual(t, got[2].disposition, tags.CompositionDrop, "part-rejected drop disposition")
	testutil.AssertEqual(t, got[2].reason, tags.CompositionReasonPartRejected, "drop reason")
	testutil.AssertEqual(t, got[2].model.Valid && got[2].model.String == "judge-model", true, "drop row carries its model")

	testutil.AssertEqual(t, got[0].reconstructible.Valid && got[0].reconstructible.Bool, true, "split row carries the reconstructibility signal")
	testutil.AssertEqual(t, got[1].reconstructible.Valid, false, "a row without a parts reading keeps the column null")
	testutil.AssertEqual(t, got[2].reconstructible.Valid && got[2].reconstructible.Bool, false, "a computed false stays false rather than becoming null")
}

// TestTag_CreatePlannedTx_HousesCompositionCandidate pins the store-name namespace for the
// composition journal: an emitted compound whose house form differs from its normalized form
// (roman numerals, ordinal words) must be persisted under the house form, so the composition
// state read — which looks a compound up by its store tag name — can match it.
func TestTag_CreatePlannedTx_HousesCompositionCandidate(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()
	docID := database.CreateUniqueDocument(t, client.Queries, "composition-house")

	tx, err := client.BeginTx(ctx, nil)
	testutil.AssertNoError(t, err, "begin tx")
	defer tx.Rollback()
	txQ := client.WithTx(tx)

	plan := tags.Plan{Composition: []tags.CompositionRow{{
		DocumentID:      docID,
		Candidate:       "World War II",
		Disposition:     tags.CompositionKeep,
		Reason:          tags.CompositionReasonNamedUnitReconstructible,
		CriteriaVersion: analyzer.TagSplitVersion,
		Model:           "judge-model",
	}}}
	_, _, err = svc.CreatePlannedTx(ctx, txQ, plan, false, "auto")
	testutil.AssertNoError(t, err, "create planned tx")
	testutil.AssertNoError(t, tx.Commit(), "commit composition evidence")

	var candidate string
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT candidate FROM tag_composition_event WHERE document_id = $1`, docID).Scan(&candidate),
		"read composition candidate")
	testutil.AssertEqual(t, candidate, "world war 2", "candidate keyed by the store house form")

	states, err := tags.CompositionStatesForNames(ctx, client.Queries, []string{"world war 2"}, analyzer.TagSplitVersion)
	testutil.AssertNoError(t, err, "composition states")
	state, ok := states["world war 2"]
	testutil.AssertEqual(t, ok, true, "the composition row is keyed by the compound's store tag name")
	testutil.AssertEqual(t, state.Disposition, tags.CompositionKeep, "the composition row reads as a keep")
	testutil.AssertEqual(t, state.Decided, true, "the composition row reads as a decision")
}

func decodeParts(t *testing.T, raw string) []string {
	t.Helper()
	var parts []string
	if err := json.Unmarshal([]byte(raw), &parts); err != nil {
		t.Fatalf("decode parts %q: %v", raw, err)
	}
	return parts
}

func TestTag_ApplyAliasPlan_StoresNormalizedName(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	canonicalID := database.MustCreateTag(t, client.Queries, "boundary canonical")

	if _, err := svc.ApplyAliasPlan(ctx, []tags.AliasAction{
		{AliasName: "Boundary Loser", Canonical: "Boundary Canonical"},
	}); err != nil {
		t.Fatalf("apply alias plan: %v", err)
	}

	alias, err := client.Queries.GetTagAliasByName(ctx, "boundary loser")
	testutil.AssertNoError(t, err, "alias stored under the normalized name")
	testutil.AssertEqual(t, alias.CanonicalTagID, canonicalID, "alias target")
}

func TestListSiblings(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()
	if _, err := client.DB().ExecContext(ctx, "DELETE FROM tag_measurement"); err != nil {
		t.Fatalf("clear measurement journal: %v", err)
	}

	absent, err := svc.ListSiblings(ctx, "")
	testutil.AssertNoError(t, err, "list before any run")
	testutil.AssertEqual(t, absent.Absent, true, "absent before any run")
	testutil.AssertEqual(t, len(absent.Readings), 0, "no readings before any run")

	runID := uuid.New()
	records := []tags.Record{
		{
			Operator: tags.OperatorOverlap,
			Operands: []string{"broad topic", "inner a"},
			Numbers: map[string]any{
				tags.NumberJaccard:      0.2,
				tags.NumberContainmentA: 0.1,
				tags.NumberContainmentB: 0.85,
				tags.NumberMassA:        int64(6),
				tags.NumberMassB:        int64(3),
			},
			State: tags.StateSufficient,
		},
		{
			Operator: tags.OperatorOverlap,
			Operands: []string{"broad topic", "inner b"},
			Numbers: map[string]any{
				tags.NumberJaccard:      0.2,
				tags.NumberContainmentA: 0.1,
				tags.NumberContainmentB: 0.7,
				tags.NumberMassA:        int64(6),
				tags.NumberMassB:        int64(4),
			},
			State: tags.StateSufficient,
		},
	}
	if err := tags.NewStore(client.Queries).InsertRecords(ctx, runID, time.Now(), tags.RuleSetVersion, records); err != nil {
		t.Fatalf("insert run: %v", err)
	}

	snapshot, err := svc.ListSiblings(ctx, "")
	testutil.AssertNoError(t, err, "list after a run")
	testutil.AssertEqual(t, snapshot.Absent, false, "run present")
	testutil.AssertEqual(t, snapshot.RunID, runID.String(), "run identity")
	testutil.AssertEqual(t, len(snapshot.Readings), 2, "both pairs read")
	testutil.AssertEqual(t, snapshot.Readings[0].Gray, true, "the firm record was inserted first, the gray pair leads anyway")
	testutil.AssertEqual(t, snapshot.Readings[0].B, "inner b", "the contained tag stays second")
	testutil.AssertEqual(t, snapshot.Readings[0].Containment, 0.7, "the contained ratio is carried")
	testutil.AssertEqual(t, snapshot.Readings[0].MassA, int64(6), "the container's mass follows its name")
	testutil.AssertEqual(t, snapshot.Readings[1].Gray, false, "the firm pair follows")

	t.Run("filters by tag name", func(t *testing.T) {
		filtered, err := svc.ListSiblings(ctx, "inner a")
		testutil.AssertNoError(t, err, "filter by inner a")
		testutil.AssertEqual(t, len(filtered.Readings), 1, "one pair matches")
		testutil.AssertEqual(t, filtered.Readings[0].B, "inner a", "matched pair stays second")

		filtered, err = svc.ListSiblings(ctx, "BROAD")
		testutil.AssertNoError(t, err, "filter case-insensitively")
		testutil.AssertEqual(t, len(filtered.Readings), 2, "both pairs match broad")
	})

	t.Run("no match returns empty list", func(t *testing.T) {
		filtered, err := svc.ListSiblings(ctx, "nomatch")
		testutil.AssertNoError(t, err, "filter with no match")
		testutil.AssertEqual(t, len(filtered.Readings), 0, "no pairs match")
		testutil.AssertEqual(t, filtered.Absent, false, "run still present")
	})
}

// TestTag_RecordIdentityEvidence pins the evidence writer's model guard: a pending mint (no verdict)
// lands with a NULL model, a decided row without a model is rejected and written nowhere, and a decided
// row with its model lands with both columns filled.
func TestTag_RecordIdentityEvidence(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	testutil.AssertNoError(t, svc.RecordIdentityEvidence(ctx, []tags.EvidenceRow{{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "pending mint candidate",
		RuleSetVersion: tags.IdentityRuleSetVersion,
	}}), "record pending mint")
	var verdict, model sql.NullString
	testutil.AssertNoError(t, client.DB().QueryRowContext(ctx,
		"SELECT verdict, model FROM tag_identity_event WHERE candidate = $1",
		"pending mint candidate").Scan(&verdict, &model), "read pending mint row")
	testutil.AssertEqual(t, verdict.Valid, false, "pending verdict stays NULL")
	testutil.AssertEqual(t, model.Valid, false, "pending model stays NULL")

	testutil.AssertNoError(t, svc.RecordIdentityEvidence(ctx, []tags.EvidenceRow{{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "modelless decided",
		Verdict:        tags.IdentityVerdictConfirmed,
		RuleSetVersion: tags.IdentityRuleSetVersion,
	}}), "recording a model-less decided row skips it without failing")
	var n int
	testutil.AssertNoError(t, client.DB().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tag_identity_event WHERE candidate = $1",
		"modelless decided").Scan(&n), "count model-less rows")
	testutil.AssertEqual(t, n, 0, "a decided row without a model is not written")

	testutil.AssertNoError(t, svc.RecordIdentityEvidence(ctx, []tags.EvidenceRow{{
		Kind:           tags.IdentityKindFoldGate,
		Candidate:      "decided candidate",
		Verdict:        tags.IdentityVerdictConfirmed,
		Model:          "judge-model",
		RuleSetVersion: tags.IdentityRuleSetVersion,
	}}), "record decided row")
	testutil.AssertNoError(t, client.DB().QueryRowContext(ctx,
		"SELECT verdict, model FROM tag_identity_event WHERE candidate = $1",
		"decided candidate").Scan(&verdict, &model), "read decided row")
	testutil.AssertEqual(t, verdict.String, tags.IdentityVerdictConfirmed, "decided verdict stored")
	testutil.AssertEqual(t, model.Valid && model.String == "judge-model", true, "decided row carries its model")
}

// TestTag_Fold pins the operator fold: the loser's documents move onto the canonical value, the loser
// row disappears, and the alias table records the collapse. A fold that cannot apply — a missing
// target or a seeded loser — leaves the store untouched instead of half-merging it.
func TestTag_Fold(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	t.Run("folds the loser onto the canonical value", func(t *testing.T) {
		canonicalID := database.MustCreateTag(t, client.Queries, "fold canonical value")
		loserID := database.MustCreateTag(t, client.Queries, "fold loser value")
		docID := database.CreateUniqueDocument(t, client.Queries, "fold loser doc")
		database.MustAddDocumentTag(t, client.Queries, docID, loserID)

		status, reassigned, err := svc.Fold(ctx, "fold loser value", "fold canonical value")
		testutil.AssertNoError(t, err, "fold")
		testutil.AssertEqual(t, status, types.FoldApplied, "status")
		testutil.AssertEqual(t, reassigned, int64(1), "documents re-pointed")

		if _, err := client.Queries.GetTagByName(ctx, "fold loser value"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the loser row should be gone, got err %v", err)
		}
		alias, err := client.Queries.GetTagAliasByName(ctx, "fold loser value")
		testutil.AssertNoError(t, err, "alias row")
		testutil.AssertEqual(t, alias.CanonicalTagID, canonicalID, "the alias points at the winner")

		var assigned int64
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT tag_id FROM document_tag WHERE document_id = $1", docID).Scan(&assigned),
			"read the document's tag")
		testutil.AssertEqual(t, assigned, canonicalID, "the document moved onto the winner")
	})

	t.Run("an unknown loser reports not found", func(t *testing.T) {
		status, _, err := svc.Fold(ctx, "ghost loser value", "fold canonical value")
		testutil.AssertNoError(t, err, "fold")
		testutil.AssertEqual(t, status, types.FoldNotFound, "status")
	})

	t.Run("a missing canonical leaves the loser untouched", func(t *testing.T) {
		database.MustCreateTag(t, client.Queries, "fold orphan value")

		status, _, err := svc.Fold(ctx, "fold orphan value", "fold ghost value")
		testutil.AssertNoError(t, err, "fold")
		testutil.AssertEqual(t, status, types.FoldNotApplied, "status")

		if _, err := client.Queries.GetTagByName(ctx, "fold orphan value"); err != nil {
			t.Errorf("the loser must survive a fold with no target: %v", err)
		}
	})

	t.Run("identical names are not applied", func(t *testing.T) {
		status, _, err := svc.Fold(ctx, "fold same value", "fold same value")
		testutil.AssertNoError(t, err, "fold")
		testutil.AssertEqual(t, status, types.FoldNotApplied, "status")
	})

	t.Run("a seeded loser is refused", func(t *testing.T) {
		loserID := database.MustCreateTag(t, client.Queries, "fold seeded value")
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET seeded = true WHERE id = $1", loserID)
		testutil.AssertNoError(t, err, "mark seeded")

		status, _, err := svc.Fold(ctx, "fold seeded value", "fold canonical value")
		testutil.AssertNoError(t, err, "fold")
		testutil.AssertEqual(t, status, types.FoldSeeded, "status")

		if _, err := client.Queries.GetTagByName(ctx, "fold seeded value"); err != nil {
			t.Errorf("the seeded loser must survive a refused fold: %v", err)
		}
		if _, err := client.Queries.GetTagAliasByName(ctx, "fold seeded value"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a refused fold may not record an alias, got err %v", err)
		}
	})
}

// TestTag_Retire pins the soft delete: the row goes, the name stays eligible for enrichment, and a
// promoted value is refused so standing is only ever dropped through Demote.
func TestTag_Retire(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	t.Run("removes a provisional value without blocklisting the name", func(t *testing.T) {
		id := database.MustCreateTag(t, client.Queries, "retire provisional value")
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set provisional")

		status, err := svc.Retire(ctx, id)
		testutil.AssertNoError(t, err, "retire")
		testutil.AssertEqual(t, status, types.RetireRetired, "status")

		if _, err := client.Queries.GetTagByName(ctx, "retire provisional value"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the row should be gone, got err %v", err)
		}
		var blocked int
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT count(*) FROM deleted_tag WHERE name = $1", "retire provisional value").Scan(&blocked),
			"count blocklist rows")
		testutil.AssertEqual(t, blocked, 0, "the name must stay eligible for enrichment")
	})

	t.Run("refuses a promoted value", func(t *testing.T) {
		id := database.MustCreateTag(t, client.Queries, "retire promoted value")
		_, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id)
		testutil.AssertNoError(t, err, "set standing")

		status, err := svc.Retire(ctx, id)
		testutil.AssertNoError(t, err, "retire")
		testutil.AssertEqual(t, status, types.RetirePromoted, "status")

		if _, err := client.Queries.GetTagByName(ctx, "retire promoted value"); err != nil {
			t.Errorf("a promoted value must survive a retire: %v", err)
		}
	})

	t.Run("reports a missing value", func(t *testing.T) {
		status, err := svc.Retire(ctx, 999999)
		testutil.AssertNoError(t, err, "retire")
		testutil.AssertEqual(t, status, types.RetireNotFound, "status")
	})
}

// kbNotSubjectCriteria is a complete rubric whose only failing answer is the document aboutness of the
// value, so the stored decision is the gray-band defer the KB retire converts.
const kbNotSubjectCriteria = `{"subject_matter":false,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true}`

func TestTag_RemoveKBNotSubject(t *testing.T) {
	ctx := context.Background()

	t.Run("skips a missing row", func(t *testing.T) {
		svc, client := newTestTag(t)
		_ = client

		outcome, err := svc.RemoveKBNotSubject(ctx, 999999)
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, outcome, tags.KBNotSubjectSkipped, "a missing row is a skip, not a failure")
	})

	t.Run("removes a stored kb term and its evidence", func(t *testing.T) {
		svc, client := newTestTag(t)
		id := seedKBOriginTag(t, client, "kb retired value")
		seedKBVerdict(ctx, t, client, "kb retired value", kbNotSubjectCriteria, "defer")

		outcome, err := svc.RemoveKBNotSubject(ctx, id)
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, outcome, tags.KBNotSubjectRemoved, "outcome")

		if _, err := client.Queries.GetTag(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the tag row should be gone, got err %v", err)
		}
		rows, err := client.Queries.LatestQualityEventsAnyVersionForNames(ctx, []string{"kb retired value"})
		testutil.AssertNoError(t, err, "read evidence")
		testutil.AssertEqual(t, len(rows), 0, "every verdict row for the name is deleted")

		var blocked int
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT count(*) FROM deleted_tag WHERE name = $1", "kb retired value").Scan(&blocked),
			"count blocklist rows")
		testutil.AssertEqual(t, blocked, 0, "the name must stay eligible for enrichment")
	})

	t.Run("leaves an accepted kb term untouched", func(t *testing.T) {
		svc, client := newTestTag(t)
		id := seedKBOriginTag(t, client, "kb accepted value")
		seedKBVerdict(ctx, t, client, "kb accepted value", kbNotSubjectCriteria, "defer")
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET accepted_at = now() WHERE id = $1", id); err != nil {
			t.Fatalf("stamp the acceptance: %v", err)
		}

		outcome, err := svc.RemoveKBNotSubject(ctx, id)
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, outcome, tags.KBNotSubjectProtected, "an operator decision protects the row")

		if _, err := client.Queries.GetTag(ctx, id); err != nil {
			t.Errorf("the accepted row must stay, got err %v", err)
		}
		rows, err := client.Queries.LatestQualityEventsAnyVersionForNames(ctx, []string{"kb accepted value"})
		testutil.AssertNoError(t, err, "read evidence")
		testutil.AssertEqual(t, len(rows), 1, "protected evidence stays readable")
	})

	t.Run("leaves an operator-standing kb term untouched", func(t *testing.T) {
		svc, client := newTestTag(t)
		id := seedKBOriginTag(t, client, "kb operator standing value")
		seedKBVerdict(ctx, t, client, "kb operator standing value", kbNotSubjectCriteria, "defer")
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = now(), standing_source = 'operator' WHERE id = $1", id); err != nil {
			t.Fatalf("set operator standing: %v", err)
		}

		outcome, err := svc.RemoveKBNotSubject(ctx, id)
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, outcome, tags.KBNotSubjectProtected, "operator standing protects the row")

		if _, err := client.Queries.GetTag(ctx, id); err != nil {
			t.Errorf("the operator-standing row must stay, got err %v", err)
		}
	})

	t.Run("skips a non-kb row without touching it", func(t *testing.T) {
		svc, client := newTestTag(t)
		id := database.MustCreateTag(t, client.Queries, "analyzer quiet value")
		verdictDoc := database.CreateUniqueDocument(t, client.Queries, "analyzer quiet value doc")
		database.MustInsertTagQualityEvent(t, client.Queries, verdictDoc, "analyzer quiet value",
			kbNotSubjectCriteria, "defer", analyzer.TagQualityVersion)

		outcome, err := svc.RemoveKBNotSubject(ctx, id)
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, outcome, tags.KBNotSubjectSkipped, "origin mismatch is a skip")

		if _, err := client.Queries.GetTag(ctx, id); err != nil {
			t.Errorf("the analyzer row must stay, got err %v", err)
		}
	})
}

func seedKBOriginTag(t *testing.T, client *database.Client, name string) int64 {
	t.Helper()
	id, err := client.Queries.CreateTagWithOrigin(context.Background(), database.CreateTagWithOriginParams{
		Name:   name,
		Origin: tags.TagOriginKB,
	})
	if err != nil {
		t.Fatalf("create kb tag %q: %v", name, err)
	}
	return id
}

// seedKBVerdict records a fresh current-version verdict for the name under its own document and attaches the
// document to the tag row when it exists, so the value under test keeps a live assignment like a stored value.
func seedKBVerdict(ctx context.Context, t *testing.T, client *database.Client, name, criteria, outcome string) {
	t.Helper()
	docID := database.CreateUniqueDocument(t, client.Queries, name+" doc")
	tagRow, err := client.Queries.GetTagByName(ctx, name)
	if err != nil {
		t.Fatalf("read kb tag %q: %v", name, err)
	}
	database.MustAddDocumentTag(t, client.Queries, docID, tagRow.ID)
	database.MustInsertTagQualityEvent(t, client.Queries, docID, name, criteria, outcome, analyzer.TagQualityVersion)
}

func TestTag_RemoveKBNotSubject_UnderVersionBump(t *testing.T) {
	ctx := context.Background()

	t.Run("an abstained latest verdict keeps the tag", func(t *testing.T) {
		svc, client := newTestTag(t)
		id := seedKBOriginTag(t, client, "kb abstained latest")
		seedKBVerdict(ctx, t, client, "kb abstained latest", `{"subject_matter":false,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":true}`, "defer")

		outcome, err := svc.RemoveKBNotSubject(ctx, id)
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, outcome, tags.KBNotSubjectSkipped, "an abstained verdict never fires the retire")

		if _, err := client.Queries.GetTag(ctx, id); err != nil {
			t.Errorf("the tag must stay, got err %v", err)
		}
	})
}

// deferCriteria is a complete rubric with exactly one failing answer, so
// DecisionFromStored re-derives the stored defer outcome it was written with.
const deferCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":false}`

func TestTag_Accept(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	// seedDeferred creates a provisional value carrying a fresh defer verdict
	// under the current quality version; verdictOutcome overrides the stored
	// outcome when a test needs a non-defer verdict instead. The subtest's t
	// is passed in so a failure aborts the subtest, not the parent.
	seedDeferred := func(t *testing.T, name, verdictOutcome string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		docID := database.CreateUniqueDocument(t, client.Queries, name)
		database.MustInsertTagQualityEvent(t, client.Queries, docID, name, deferCriteria,
			verdictOutcome, analyzer.TagQualityVersion)
		return id
	}
	acceptedAt := func(t *testing.T, id int64) bool {
		t.Helper()
		var ok bool
		if err := client.DB().QueryRowContext(ctx,
			"SELECT accepted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&ok); err != nil {
			t.Fatalf("read accepted_at: %v", err)
		}
		return ok
	}

	t.Run("waives the deferral of a provisional value and promotes clean", func(t *testing.T) {
		id := seedDeferred(t, "accept deferred value", "defer")

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptApplied, "status")
		testutil.AssertEqual(t, acceptedAt(t, id), true, "accepted_at stamped")

		if _, _, err := svc.Promote(ctx, id, "test"); err != nil {
			t.Fatalf("promote: %v", err)
		}
		testutil.AssertEqual(t, acceptedAt(t, id), false, "promote clears the acceptance")
	})

	t.Run("clears a keep-demoted stamp", func(t *testing.T) {
		id := seedDeferred(t, "accept kept demoted value", "defer")
		if _, err := client.DB().ExecContext(ctx, `
			UPDATE tag SET demoted_at = now(), demoted_reason = 'mass_decay',
			    kept_demoted_at = now() WHERE id = $1`, id); err != nil {
			t.Fatalf("seed the keep-demoted stamp: %v", err)
		}

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptApplied, "status")
		var keptDemoted bool
		if err := client.DB().QueryRowContext(ctx,
			"SELECT kept_demoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&keptDemoted); err != nil {
			t.Fatalf("read kept_demoted_at: %v", err)
		}
		testutil.AssertEqual(t, keptDemoted, false, "accept clears the keep-demoted stamp")
	})

	t.Run("refuses a promoted value", func(t *testing.T) {
		id := seedDeferred(t, "accept promoted value", "defer")
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id); err != nil {
			t.Fatalf("set standing: %v", err)
		}

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptNotProvisional, "status")
		testutil.AssertEqual(t, acceptedAt(t, id), false, "no stamp")
	})

	t.Run("refuses a value whose verdict is not a defer", func(t *testing.T) {
		id := seedDeferred(t, "accept admitted value", "admit")

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptNotDeferred, "status")
		testutil.AssertEqual(t, acceptedAt(t, id), false, "no stamp")
	})

	t.Run("refuses a value that was never judged", func(t *testing.T) {
		id := database.MustCreateTag(t, client.Queries, "accept unjudged value")
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptNotDeferred, "status")
	})

	t.Run("refuses a value already accepted", func(t *testing.T) {
		id := seedDeferred(t, "accept twice value", "defer")

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "first accept")
		testutil.AssertEqual(t, status, types.AcceptApplied, "first status")

		status, err = svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "second accept")
		testutil.AssertEqual(t, status, types.AcceptAlready, "second status")
	})

	t.Run("refuses a value a composition hold still withholds", func(t *testing.T) {
		id := seedDeferred(t, "accept held value", "defer")
		name := "accept held value"
		docID := database.CreateUniqueDocument(t, client.Queries, name+" hold")
		if _, err := client.DB().ExecContext(ctx, `
			INSERT INTO tag_composition_event
			    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
			VALUES ($1, $2, '[]'::jsonb, 'keep', $3, $4, now())`,
			docID, name, tags.CompositionReasonSplitDefer, analyzer.TagSplitVersion); err != nil {
			t.Fatalf("seed composition event: %v", err)
		}

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptHeld, "status")
		testutil.AssertEqual(t, acceptedAt(t, id), false, "no stamp")
	})

	t.Run("refuses a value an older rule-set identity hold still withholds", func(t *testing.T) {
		id := seedDeferred(t, "accept old held value", "defer")
		database.MustCreateTag(t, client.Queries, "accept old hold anchor")
		if _, err := client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
			Kind:           tags.IdentityKindFoldGate,
			Candidate:      "accept old held value",
			Criteria:       []byte(`{"proposed_fold":"accept old hold anchor"}`),
			Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
			RuleSetVersion: "v9",
		}); err != nil {
			t.Fatalf("seed the old-stamp refused fold: %v", err)
		}

		status, err := svc.Accept(ctx, id)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptHeld, "status")
		testutil.AssertEqual(t, acceptedAt(t, id), false, "no stamp")
	})

	t.Run("reports a missing value", func(t *testing.T) {
		status, err := svc.Accept(ctx, 999999)
		testutil.AssertNoError(t, err, "accept")
		testutil.AssertEqual(t, status, types.AcceptNotFound, "status")
	})
}

// TestTag_KeepDemoted pins the operator's keep-demoted decision: a demoted unaccepted non-operator value
// gets stamped and leaves the automatic promotion worklist, every value outside the class is refused
// through the status without touching its stamps, and a missing row reports not found.
func TestTag_KeepDemoted(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	seedDemoted := func(t *testing.T, name, reason string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = NULL, demoted_at = now(), demoted_reason = $2 WHERE id = $1", id, reason); err != nil {
			t.Fatalf("seed the demotion: %v", err)
		}
		return id
	}
	keptDemotedAt := func(t *testing.T, id int64) bool {
		t.Helper()
		var ok bool
		if err := client.DB().QueryRowContext(ctx,
			"SELECT kept_demoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&ok); err != nil {
			t.Fatalf("read kept_demoted_at: %v", err)
		}
		return ok
	}

	t.Run("stamps a demoted value", func(t *testing.T) {
		id := seedDemoted(t, "keep demoted value", "mass_decay")

		status, err := svc.KeepDemoted(ctx, id)
		testutil.AssertNoError(t, err, "keep demoted")
		testutil.AssertEqual(t, status, types.KeepDemotedApplied, "status")
		testutil.AssertEqual(t, keptDemotedAt(t, id), true, "kept_demoted_at stamped")
	})

	t.Run("refuses values outside the class", func(t *testing.T) {
		promoted := seedDemoted(t, "keep demoted promoted", "mass_decay")
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = now(), demoted_at = NULL, demoted_reason = NULL WHERE id = $1", promoted); err != nil {
			t.Fatalf("set standing: %v", err)
		}
		undemoted := database.MustCreateTag(t, client.Queries, "keep demoted undemoted")
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", undemoted); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		operator := seedDemoted(t, "keep demoted operator", "operator")
		accepted := seedDemoted(t, "keep demoted accepted", "mass_decay")
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET accepted_at = now() WHERE id = $1", accepted); err != nil {
			t.Fatalf("set acceptance: %v", err)
		}

		status, err := svc.KeepDemoted(ctx, promoted)
		testutil.AssertNoError(t, err, "keep demoted")
		testutil.AssertEqual(t, status, types.KeepDemotedNotDemoted, "promoted status")
		testutil.AssertEqual(t, keptDemotedAt(t, promoted), false, "no stamp on a promoted value")

		status, err = svc.KeepDemoted(ctx, undemoted)
		testutil.AssertNoError(t, err, "keep demoted")
		testutil.AssertEqual(t, status, types.KeepDemotedNotDemoted, "undemoted status")

		status, err = svc.KeepDemoted(ctx, operator)
		testutil.AssertNoError(t, err, "keep demoted")
		testutil.AssertEqual(t, status, types.KeepDemotedNotEligible, "operator status")

		status, err = svc.KeepDemoted(ctx, accepted)
		testutil.AssertNoError(t, err, "keep demoted")
		testutil.AssertEqual(t, status, types.KeepDemotedAccepted, "accepted status")

		kept := seedDemoted(t, "keep demoted twice", "mass_decay")
		if _, err := svc.KeepDemoted(ctx, kept); err != nil {
			t.Fatalf("first keep demoted: %v", err)
		}
		status, err = svc.KeepDemoted(ctx, kept)
		testutil.AssertNoError(t, err, "keep demoted")
		testutil.AssertEqual(t, status, types.KeepDemotedAlready, "already status")
	})

	t.Run("reports a missing value", func(t *testing.T) {
		status, err := svc.KeepDemoted(ctx, 999999)
		testutil.AssertNoError(t, err, "keep demoted")
		testutil.AssertEqual(t, status, types.KeepDemotedNotFound, "status")
	})
}

// TestTag_Separate pins the operator's identity separation: a held value's hold clears while the value
// stays provisional and answers again only when a new hold appears, and a promoted value, a value
// without a hold, and a missing row are refused through the status.
func TestTag_Separate(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	seedHeld := func(t *testing.T, anchor, name string) int64 {
		t.Helper()
		database.MustCreateTag(t, client.Queries, anchor)
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		if _, err := client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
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
	seedProvisional := func(t *testing.T, name string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		return id
	}
	holds := func(t *testing.T, name string) bool {
		t.Helper()
		held, err := tags.IdentityHeldNames(ctx, client.Queries, []string{name})
		testutil.AssertNoError(t, err, "identity holds")
		return len(held) > 0
	}
	provisional := func(t *testing.T, id int64) bool {
		t.Helper()
		var standing bool
		testutil.AssertNoError(t, client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&standing), "read promoted_at")
		return !standing
	}

	t.Run("clears the identity hold of a held value", func(t *testing.T) {
		id := seedHeld(t, "separate anchor value", "separate held value")
		if !holds(t, "separate held value") {
			t.Fatal("the seed must hold the value before the separation")
		}

		status, err := svc.Separate(ctx, id)
		testutil.AssertNoError(t, err, "separate")
		testutil.AssertEqual(t, status, types.SeparateApplied, "status")
		testutil.AssertEqual(t, holds(t, "separate held value"), false, "hold cleared")
		testutil.AssertEqual(t, provisional(t, id), true, "value stays provisional")

		status, err = svc.Separate(ctx, id)
		testutil.AssertNoError(t, err, "second separate")
		testutil.AssertEqual(t, status, types.SeparateWithoutHold, "second status")
	})

	t.Run("refuses a promoted value and leaves its hold", func(t *testing.T) {
		id := seedHeld(t, "separate anchor promoted", "separate promoted value")
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = now() WHERE id = $1", id); err != nil {
			t.Fatalf("set standing: %v", err)
		}

		status, err := svc.Separate(ctx, id)
		testutil.AssertNoError(t, err, "separate")
		testutil.AssertEqual(t, status, types.SeparateNotProvisional, "status")
		testutil.AssertEqual(t, holds(t, "separate promoted value"), true, "hold untouched")
	})

	t.Run("refuses a value without an identity hold", func(t *testing.T) {
		id := seedProvisional(t, "separate unheld value")

		status, err := svc.Separate(ctx, id)
		testutil.AssertNoError(t, err, "separate")
		testutil.AssertEqual(t, status, types.SeparateWithoutHold, "status")
	})

	t.Run("reports a missing value", func(t *testing.T) {
		status, err := svc.Separate(ctx, 999999)
		testutil.AssertNoError(t, err, "separate")
		testutil.AssertEqual(t, status, types.SeparateNotFound, "status")
	})

	t.Run("clears a hold minted under an older rule set", func(t *testing.T) {
		anchor := "separate old anchor value"
		name := "separate old held value"
		database.MustCreateTag(t, client.Queries, anchor)
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		if _, err := client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
			Kind:           tags.IdentityKindFoldGate,
			Candidate:      name,
			Criteria:       []byte(`{"proposed_fold":"` + anchor + `"}`),
			Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
			RuleSetVersion: "v9",
		}); err != nil {
			t.Fatalf("seed the old-stamp refused fold: %v", err)
		}
		before, err := tags.IdentityHeldNamesAnyVersion(ctx, client.Queries, []string{name})
		testutil.AssertNoError(t, err, "identity holds")
		if len(before) == 0 {
			t.Fatal("the old-stamp seed must hold the value before the separation")
		}

		status, err := svc.Separate(ctx, id)
		testutil.AssertNoError(t, err, "separate")
		testutil.AssertEqual(t, status, types.SeparateApplied, "status")

		after, err := tags.IdentityHeldNamesAnyVersion(ctx, client.Queries, []string{name})
		testutil.AssertNoError(t, err, "identity holds")
		if len(after) != 0 {
			t.Errorf("holds = %v, the separation must clear the old-stamp hold", after)
		}
		testutil.AssertEqual(t, provisional(t, id), true, "value stays provisional")

		status, err = svc.Separate(ctx, id)
		testutil.AssertNoError(t, err, "second separate")
		testutil.AssertEqual(t, status, types.SeparateWithoutHold, "second status")
	})
}

// TestTag_RemoveAlias pins the operator removal: the mapping goes while the canonical keeps its
// documents, a seeded mapping is refused because the startup seeder would restore it, and an absent
// name reports not found rather than failing.
func TestTag_RemoveAlias(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	t.Run("removes the mapping and leaves the canonical documents", func(t *testing.T) {
		database.MustCreateTag(t, client.Queries, "remove alias canonical")
		loserID := database.MustCreateTag(t, client.Queries, "remove alias loser")
		docID := database.CreateUniqueDocument(t, client.Queries, "remove alias doc")
		database.MustAddDocumentTag(t, client.Queries, docID, loserID)
		_, _, err := svc.Fold(ctx, "remove alias loser", "remove alias canonical")
		testutil.AssertNoError(t, err, "fold")

		status, err := svc.RemoveAlias(ctx, "remove alias loser")
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, status, types.AliasRemoveRemoved, "status")

		if _, err := client.Queries.GetTagAliasByName(ctx, "remove alias loser"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the alias row should be gone, got err %v", err)
		}
		canonical, err := client.Queries.GetTagByName(ctx, "remove alias canonical")
		testutil.AssertNoError(t, err, "the canonical survives the removal")
		var assigned int64
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT tag_id FROM document_tag WHERE document_id = $1", docID).Scan(&assigned),
			"read the document's tag")
		testutil.AssertEqual(t, assigned, canonical.ID, "the document stays on the canonical")
	})

	t.Run("a seeded mapping is refused", func(t *testing.T) {
		database.MustCreateTag(t, client.Queries, "remove seeded canonical")
		database.MustCreateTag(t, client.Queries, "remove seeded loser")
		_, _, err := svc.Fold(ctx, "remove seeded loser", "remove seeded canonical")
		testutil.AssertNoError(t, err, "fold")
		_, err = client.DB().ExecContext(ctx,
			"UPDATE tag_alias SET seeded = true WHERE alias_name = $1", "remove seeded loser")
		testutil.AssertNoError(t, err, "mark seeded")

		status, err := svc.RemoveAlias(ctx, "remove seeded loser")
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, status, types.AliasRemoveSeeded, "status")

		if _, err := client.Queries.GetTagAliasByName(ctx, "remove seeded loser"); err != nil {
			t.Errorf("a refused removal may not delete the mapping: %v", err)
		}
	})

	t.Run("an absent name reports not found", func(t *testing.T) {
		status, err := svc.RemoveAlias(ctx, "ghost alias value")
		testutil.AssertNoError(t, err, "remove")
		testutil.AssertEqual(t, status, types.AliasRemoveNotFound, "status")
	})
}

// TestTag_PromoteAlias pins the promotion's ordering: the alias row leaves before the plan resolves
// the name, so the name registers as its own promoted tag instead of collapsing back onto the
// canonical; the documents stay on the canonical, the matcher store receives the name, and a seeded
// alias remains promotable.
func TestTag_PromoteAlias(t *testing.T) {
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })
	embedder := testutil.NewMockEmbedder()
	svc := NewTag(client, testutil.NewTestLogger(), embedder)
	ctx := context.Background()

	t.Run("promotes the alias into its own tag", func(t *testing.T) {
		canonicalID := database.MustCreateTag(t, client.Queries, "promote alias canonical")
		loserID := database.MustCreateTag(t, client.Queries, "promote alias loser")
		docID := database.CreateUniqueDocument(t, client.Queries, "promote alias doc")
		database.MustAddDocumentTag(t, client.Queries, docID, loserID)
		_, _, err := svc.Fold(ctx, "promote alias loser", "promote alias canonical")
		testutil.AssertNoError(t, err, "fold")

		promotion, err := svc.PromoteAlias(ctx, "promote alias loser")
		testutil.AssertNoError(t, err, "promote")
		testutil.AssertEqual(t, promotion.Status, types.AliasPromotePromoted, "status")
		testutil.AssertEqual(t, promotion.Tag.Name, "promote alias loser", "the created tag carries the alias name")

		if _, err := client.Queries.GetTagAliasByName(ctx, "promote alias loser"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("the alias row should be gone, got err %v", err)
		}
		promoted, err := client.Queries.GetTagByName(ctx, "promote alias loser")
		testutil.AssertNoError(t, err, "the name registers as its own tag")
		if promoted.ID == canonicalID {
			t.Error("the name must not resolve back onto the canonical")
		}
		if !promoted.PromotedAt.Valid {
			t.Error("the operator create path promotes the new tag")
		}
		if !embedder.Has("promote alias loser") {
			t.Error("the matcher store must receive the promoted name")
		}
		var assigned int64
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT tag_id FROM document_tag WHERE document_id = $1", docID).Scan(&assigned),
			"read the document's tag")
		testutil.AssertEqual(t, assigned, canonicalID, "the document stays on the canonical")
	})

	t.Run("a seeded mapping is promotable", func(t *testing.T) {
		database.MustCreateTag(t, client.Queries, "promote seeded canonical")
		database.MustCreateTag(t, client.Queries, "promote seeded loser")
		_, _, err := svc.Fold(ctx, "promote seeded loser", "promote seeded canonical")
		testutil.AssertNoError(t, err, "fold")
		_, err = client.DB().ExecContext(ctx,
			"UPDATE tag_alias SET seeded = true WHERE alias_name = $1", "promote seeded loser")
		testutil.AssertNoError(t, err, "mark seeded")

		promotion, err := svc.PromoteAlias(ctx, "promote seeded loser")
		testutil.AssertNoError(t, err, "promote")
		testutil.AssertEqual(t, promotion.Status, types.AliasPromotePromoted, "status")

		if _, err := client.Queries.GetTagByName(ctx, "promote seeded loser"); err != nil {
			t.Errorf("the seeded alias must exist as a tag after promotion: %v", err)
		}
	})

	t.Run("an absent name reports not found", func(t *testing.T) {
		promotion, err := svc.PromoteAlias(ctx, "ghost promote value")
		testutil.AssertNoError(t, err, "promote")
		testutil.AssertEqual(t, promotion.Status, types.AliasPromoteNotFound, "status")
	})
}

// TestTag_Restore pins the restore contract: a rule-driven demotion is cleared with its current-version
// judge rows, the caller's re-judge is enqueued before the commit, and a failed enqueue rolls the restore
// back. Operator and mass-decay demotions are not restorable, and a promoted value has nothing to clear.
func TestTag_Restore(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	const admitCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true}`

	seedDemoted := func(t *testing.T, name, reason string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = now(), standing_source = 'operator' WHERE id = $1", id); err != nil {
			t.Fatalf("set standing: %v", err)
		}
		docID := database.CreateUniqueDocument(t, client.Queries, name+" doc")
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		database.MustInsertTagQualityEvent(t, client.Queries, docID, name, admitCriteria, "admit", analyzer.TagQualityVersion)
		if _, status, err := svc.Demote(ctx, id, reason); err != nil || status != types.DemoteDemoted {
			t.Fatalf("demote %q: status=%v err=%v", name, status, err)
		}
		return id
	}

	t.Run("clears the demotion and the current-version verdicts", func(t *testing.T) {
		name := "restore rule driven"
		id := seedDemoted(t, name, tags.ReasonSingleSignal)
		enqueued := false

		status, err := svc.Restore(ctx, id, func() error {
			enqueued = true
			return nil
		})
		testutil.AssertNoError(t, err, "restore")
		testutil.AssertEqual(t, status, types.RestoreApplied, "applied")
		if !enqueued {
			t.Error("the restore enqueues the fresh re-judge")
		}

		tag, err := svc.Get(ctx, id)
		testutil.AssertNoError(t, err, "re-fetch")
		if tag.PromotedAt.Valid || tag.DemotedAt.Valid || tag.DemotedReason.Valid {
			t.Error("the value returns to plain provisional standing")
		}
		testutil.AssertEqual(t, tag.StandingSource, tags.StandingAuto, "the demotion reset the provenance")

		events, err := svc.LatestQualityEventsForNames(ctx, []string{name})
		testutil.AssertNoError(t, err, "latest verdicts")
		testutil.AssertEqual(t, len(events), 0, "the current-version verdict is deleted for a fresh judgment")
	})

	t.Run("a failed enqueue rolls the restore back", func(t *testing.T) {
		id := seedDemoted(t, "restore enqueue failure", tags.ReasonSingleSignal)

		_, err := svc.Restore(ctx, id, func() error { return errors.New("enqueue boom") })
		if err == nil {
			t.Fatal("the enqueue failure must surface")
		}

		var demoted bool
		var reason string
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT demoted_at IS NOT NULL, coalesce(demoted_reason, '') FROM tag WHERE id = $1", id).
				Scan(&demoted, &reason),
			"read the row")
		if !demoted {
			t.Error("the rollback keeps the demotion")
		}
		testutil.AssertEqual(t, reason, tags.ReasonSingleSignal, "the trigger survives the rollback")
	})

	t.Run("an operator demotion is not restorable", func(t *testing.T) {
		id := seedDemoted(t, "restore operator demotion", "operator")

		status, err := svc.Restore(ctx, id, func() error { return nil })
		testutil.AssertNoError(t, err, "restore")
		testutil.AssertEqual(t, status, types.RestoreNotApplicable, "not applicable")
	})

	t.Run("a promoted value has nothing to clear", func(t *testing.T) {
		results, err := svc.Create(ctx, []string{"restorepromotedvalue"}, tags.StandingAuto)
		testutil.AssertNoError(t, err, "create")
		testutil.AssertEqual(t, results[0].Status, types.Created, "created")

		status, err := svc.Restore(ctx, results[0].Entity.ID, func() error { return nil })
		testutil.AssertNoError(t, err, "restore")
		testutil.AssertEqual(t, status, types.RestoreNotDemoted, "not demoted")
	})
}

// TestTag_RestoreVerdictDemoted pins the bulk restore's page bound, remaining backlog, and reason filter:
// only rule-driven demotions are selected, one call restores at most the requested page, and the returned
// remainder drains on the next call.
func TestTag_RestoreVerdictDemoted(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	const admitCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true}`
	seed := func(t *testing.T, name, reason, age string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = now() WHERE id = $1", id); err != nil {
			t.Fatalf("set standing: %v", err)
		}
		docID := database.CreateUniqueDocument(t, client.Queries, name+" doc")
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		database.MustInsertTagQualityEvent(t, client.Queries, docID, name, admitCriteria, "admit", analyzer.TagQualityVersion)
		if _, status, err := svc.Demote(ctx, id, reason); err != nil || status != types.DemoteDemoted {
			t.Fatalf("demote %q: status=%v err=%v", name, status, err)
		}
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET demoted_at = now() - $2::interval WHERE id = $1", id, age); err != nil {
			t.Fatalf("stagger the demotion: %v", err)
		}
		return id
	}

	first := seed(t, "restore page first", tags.ReasonSingleSignal, "3 minutes")
	excluded := seed(t, "restore page excluded", tags.DemotionMassDecay, "2 minutes")
	second := seed(t, "restore page second", tags.ReasonJudgeDefer, "1 minute")

	var enqueued [][]int64
	collect := func(ids []int64) error {
		enqueued = append(enqueued, append([]int64(nil), ids...))
		return nil
	}

	restored, remaining, err := svc.RestoreVerdictDemoted(ctx, 1, collect)
	testutil.AssertNoError(t, err, "first page")
	testutil.AssertEqual(t, restored, 1, "one row per page")
	testutil.AssertEqual(t, remaining, int64(1), "one rule-driven demotion still waits")
	if len(enqueued) != 1 || len(enqueued[0]) != 1 || enqueued[0][0] != first {
		t.Fatalf("enqueued = %v, want the oldest rule-driven row", enqueued)
	}

	restored, remaining, err = svc.RestoreVerdictDemoted(ctx, 1, collect)
	testutil.AssertNoError(t, err, "second page")
	testutil.AssertEqual(t, restored, 1, "the remainder drains")
	testutil.AssertEqual(t, remaining, int64(0), "nothing left")
	if len(enqueued) != 2 || enqueued[1][0] != second {
		t.Fatalf("enqueued = %v, want the second rule-driven row", enqueued)
	}

	restored, remaining, err = svc.RestoreVerdictDemoted(ctx, 1, collect)
	testutil.AssertNoError(t, err, "empty page")
	testutil.AssertEqual(t, restored, 0, "nothing to restore")
	testutil.AssertEqual(t, remaining, int64(0), "nothing left")
	testutil.AssertEqual(t, len(enqueued), 2, "an empty page enqueues nothing")

	for _, id := range []int64{first, second} {
		var demoted bool
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx, "SELECT demoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&demoted),
			"read the restored row")
		if demoted {
			t.Error("the restored value keeps no demotion stamp")
		}
	}
	var excludedDemoted bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx, "SELECT demoted_at IS NOT NULL FROM tag WHERE id = $1", excluded).
			Scan(&excludedDemoted),
		"read the excluded row")
	if !excludedDemoted {
		t.Error("a mass-decay demotion is not a rule-driven restore target")
	}
}

// TestTag_Promote_StandingProvenance pins the provenance mapping: an approval keeps its standing through
// later criteria-version re-judgments, while a sweep promotion stays open to the ordinary demotion rules.
func TestTag_Promote_StandingProvenance(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()

	id := database.MustCreateTag(t, client.Queries, "provenance value")
	if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
		t.Fatalf("set provisional: %v", err)
	}
	if _, status, err := svc.Promote(ctx, id, tags.PromoteReasonHumanApprove); err != nil || status != types.PromotePromoted {
		t.Fatalf("promote as operator: status=%v err=%v", status, err)
	}
	tag, err := svc.Get(ctx, id)
	testutil.AssertNoError(t, err, "read the approved row")
	testutil.AssertEqual(t, tag.StandingSource, tags.StandingOperator, "an approval pins the standing")

	if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
		t.Fatalf("set provisional again: %v", err)
	}
	if _, status, err := svc.Promote(ctx, id, tags.PromoteReasonSweep); err != nil || status != types.PromotePromoted {
		t.Fatalf("promote by sweep: status=%v err=%v", status, err)
	}
	tag, err = svc.Get(ctx, id)
	testutil.AssertNoError(t, err, "read the swept row")
	testutil.AssertEqual(t, tag.StandingSource, tags.StandingAuto, "a sweep promotion stays re-judgeable")
}

func TestTag_CountProvisionalTotalMatchesQueue(t *testing.T) {
	svc, client := newTestTag(t)
	ctx := context.Background()
	docID := database.CreateUniqueDocument(t, client.Queries, "badge total doc")

	seed := func(name string) {
		id := database.MustCreateTag(t, client.Queries, name)
		database.MustAddDocumentTag(t, client.Queries, docID, id)
	}
	seed("rqbadge alpha")
	seed("rqbadge beta")

	// a promoted tag and an unattached tag both stay out of the queue the badge reports
	promoted := database.MustCreateTag(t, client.Queries, "rqbadge promoted")
	database.MustAddDocumentTag(t, client.Queries, docID, promoted)
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = CURRENT_TIMESTAMP WHERE id = $1", promoted); err != nil {
		t.Fatalf("promote the fixture tag: %v", err)
	}
	database.MustCreateTag(t, client.Queries, "rqbadge unattached")

	page, err := svc.ListProvisional(ctx, ProvisionalFilter{NameContains: "rqbadge "}, 0, 500, 0, false)
	testutil.AssertNoError(t, err, "list scoped fixtures")
	rows := page.Rows
	if len(rows) != 2 {
		t.Fatalf("queue holds %d rqbadge rows, want exactly alpha and beta", len(rows))
	}

	badge, err := svc.CountProvisionalTotal(ctx)
	testutil.AssertNoError(t, err, "badge total")
	if badge < 2 {
		t.Fatalf("badge = %d, must include the two seeded queue tags", badge)
	}

	queueTotal, _, err := svc.CountProvisional(ctx, ProvisionalFilter{}, 0, false)
	testutil.AssertNoError(t, err, "unfiltered queue total")
	testutil.AssertEqual(t, badge, queueTotal, "the badge must equal the unfiltered queue total")

	narrowed, _, err := svc.CountProvisional(ctx, ProvisionalFilter{NameContains: "rqbadge alpha"}, 0, false)
	testutil.AssertNoError(t, err, "narrowed total")
	testutil.AssertEqual(t, narrowed, int64(1), "the badge stays unfiltered while counts narrow")
}
