package curation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/types"
)

func TestListCardsFiltersByTagName(t *testing.T) {
	client := newEnqueueTestClient(t)
	ctx := context.Background()
	audit := NewTagAudit(client.Queries, newCurationEnqueuer(client))

	docID := database.CreateUniqueDocument(t, client.Queries, "audit-filter-doc")
	insertFlag := func(tagName string) {
		t.Helper()
		_, err := client.Queries.InsertTagCoverageEvent(ctx, database.InsertTagCoverageEventParams{
			DocumentID:      docID,
			TagName:         tagName,
			Class:           string(tags.CoverageMissing),
			Source:          string(tags.CoverageSourceTrigger),
			Verdict:         json.RawMessage("{}"),
			CriteriaVersion: analyzer.TagQualityVersion,
			Action:          string(tags.CoverageActionProposal),
			RuleSetVersion:  "test",
		})
		testutil.AssertNoError(t, err, "insert coverage flag")
	}
	insertFlag("alpha-flag")
	insertFlag("beta-flag")

	cards, totals, err := audit.ListCards(ctx, "alpha", "", "", 10, 0)
	testutil.AssertNoError(t, err, "list cards filtered by alpha")
	testutil.AssertEqual(t, totals.DocumentCount, int64(1), "filtered document count")
	testutil.AssertEqual(t, totals.FlagCount, int64(1), "filtered flag count")
	if len(cards) != 1 || len(cards[0].Flags) != 1 || cards[0].Flags[0].TagName != "alpha-flag" {
		t.Errorf("got cards %+v, want one alpha-flag card", cards)
	}

	cards, totals, err = audit.ListCards(ctx, "FLAG", "", "", 10, 0)
	testutil.AssertNoError(t, err, "list cards filtered case-insensitively")
	testutil.AssertEqual(t, totals.DocumentCount, int64(1), "case-insensitive document count")
	testutil.AssertEqual(t, totals.FlagCount, int64(2), "case-insensitive flag count")
	if len(cards) != 1 || len(cards[0].Flags) != 2 {
		t.Errorf("got cards %+v, want one card with two flags", cards)
	}

	cards, totals, err = audit.ListCards(ctx, "nomatch", "", "", 10, 0)
	testutil.AssertNoError(t, err, "list cards with no match")
	testutil.AssertEqual(t, totals.DocumentCount, int64(0), "no-match document count")
	testutil.AssertEqual(t, totals.FlagCount, int64(0), "no-match flag count")
	if len(cards) != 0 {
		t.Errorf("got %d cards, want 0", len(cards))
	}

	cards, totals, err = audit.ListCards(ctx, "", "", "", 10, 0)
	testutil.AssertNoError(t, err, "list cards unfiltered")
	testutil.AssertEqual(t, totals.DocumentCount, int64(1), "unfiltered document count")
	testutil.AssertEqual(t, totals.FlagCount, int64(2), "unfiltered flag count")
	if len(cards) != 1 || len(cards[0].Flags) != 2 {
		t.Errorf("got cards %+v, want one card with two flags", cards)
	}

	cards, totals, err = audit.ListCards(ctx, "", string(tags.CoverageMissing), string(tags.CoverageSourceTrigger), 10, 0)
	testutil.AssertNoError(t, err, "list cards filtered by class and source")
	testutil.AssertEqual(t, totals.DocumentCount, int64(1), "class and source document count")
	testutil.AssertEqual(t, totals.FlagCount, int64(2), "class and source flag count")
	if len(cards) != 1 || len(cards[0].Flags) != 2 {
		t.Errorf("got cards %+v, want one card with two flags", cards)
	}

	cards, totals, err = audit.ListCards(ctx, "", string(tags.CoverageGray), "", 10, 0)
	testutil.AssertNoError(t, err, "list cards filtered by gray class")
	testutil.AssertEqual(t, totals.DocumentCount, int64(0), "gray document count")
	testutil.AssertEqual(t, totals.FlagCount, int64(0), "gray flag count")
	if len(cards) != 0 {
		t.Errorf("got %d cards, want 0", len(cards))
	}
}

// TestAuditSpecs_BracketsThePass pins the audit batch's task shape: the leading sweep is the pending root
// the pass waits on, the trailing sweep closes the chain, and both carry the audit family scope so the
// batch's leading sweep never collapses a differently scoped batch.
func TestAuditSpecs_BracketsThePass(t *testing.T) {
	specs := AuditSpecs()
	testutil.AssertEqual(t, len(specs), 3, "the leading sweep, the pass and the trailing sweep")

	wantTypes := []types.TaskType{types.Task.Type.TagMeasure, types.Task.Type.TagAudit, types.Task.Type.TagMeasure}
	for i, spec := range specs {
		testutil.AssertEqual(t, spec.Type, wantTypes[i], "pass order")
	}
	if specs[0].Status != types.Task.Status.Pending {
		t.Errorf("leading measure status = %s, want pending (the batch's root)", specs[0].Status)
	}
	if specs[0].ParentTaskID != "" {
		t.Errorf("leading measure parent = %q, want empty (root)", specs[0].ParentTaskID)
	}
	for i := 1; i < len(specs); i++ {
		if specs[i].Status != types.Task.Status.Waiting {
			t.Errorf("%s status = %s, want waiting", wantTypes[i], specs[i].Status)
		}
		if specs[i].ParentTaskID != specs[i-1].TaskID {
			t.Errorf("%s parent = %q, want the predecessor %q", wantTypes[i], specs[i].ParentTaskID, specs[i-1].TaskID)
		}
	}

	for _, i := range []int{0, 2} {
		var payload struct {
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal(specs[i].Payload, &payload); err != nil {
			t.Fatalf("decode measure payload: %v", err)
		}
		if payload.Scope != TagAuditDedupKey {
			t.Errorf("measure payload scope = %q, want %q", payload.Scope, TagAuditDedupKey)
		}
	}
}

// TestListCardsPagesDocuments pins the card list's paging contract: limit and offset page documents, a
// document's flags never split across pages, and each card carries the document's assigned tags.
func TestListCardsPagesDocuments(t *testing.T) {
	client := newEnqueueTestClient(t)
	ctx := context.Background()
	audit := NewTagAudit(client.Queries, newCurationEnqueuer(client))

	first := database.CreateUniqueDocument(t, client.Queries, "audit-page-first")
	second := database.CreateUniqueDocument(t, client.Queries, "audit-page-second")
	insertFlag := func(docID int64, tagName string) {
		t.Helper()
		_, err := client.Queries.InsertTagCoverageEvent(ctx, database.InsertTagCoverageEventParams{
			DocumentID:      docID,
			TagName:         tagName,
			Class:           string(tags.CoverageMissing),
			Source:          string(tags.CoverageSourceTrigger),
			Verdict:         json.RawMessage("{}"),
			CriteriaVersion: analyzer.TagQualityVersion,
			Action:          string(tags.CoverageActionProposal),
			RuleSetVersion:  "test",
		})
		testutil.AssertNoError(t, err, "insert coverage flag")
	}
	insertFlag(first, "first-one")
	insertFlag(first, "first-two")
	insertFlag(second, "second-one")
	insertFlag(second, "second-two")

	carried := database.MustCreateTag(t, client.Queries, "page-carried")
	database.MustAddDocumentTag(t, client.Queries, first, carried)
	database.MustAddDocumentTag(t, client.Queries, second, carried)

	docPrefix := map[int64]string{first: "first-", second: "second-"}

	cards, totals, err := audit.ListCards(ctx, "", "", "", 1, 0)
	testutil.AssertNoError(t, err, "list the first page")
	testutil.AssertEqual(t, totals.DocumentCount, int64(2), "document total")
	testutil.AssertEqual(t, totals.FlagCount, int64(4), "flag total")
	if len(cards) != 1 || len(cards[0].Flags) != 2 {
		t.Fatalf("cards = %+v, want one card with two flags", cards)
	}
	firstPage := cards[0].DocumentID
	prefix := docPrefix[cards[0].DocumentID]
	if prefix == "" {
		t.Fatalf("card document %d, want one of the flagged documents", cards[0].DocumentID)
	}
	for _, flag := range cards[0].Flags {
		if !strings.HasPrefix(flag.TagName, prefix) {
			t.Errorf("flag %q does not belong to the paged document", flag.TagName)
		}
	}
	if len(cards[0].CurrentTags) != 1 || cards[0].CurrentTags[0] != "page carried" {
		t.Errorf("current tags = %+v, want the assigned tag", cards[0].CurrentTags)
	}

	// pages hold whole documents in newest-flag order; the second page returns the other document with
	// its own two flags, so no document's flags split across pages
	cards, totals, err = audit.ListCards(ctx, "", "", "", 1, 1)
	testutil.AssertNoError(t, err, "list the second page")
	if len(cards) != 1 || len(cards[0].Flags) != 2 || cards[0].DocumentID == firstPage {
		t.Fatalf("cards = %+v, want the other document with its two flags", cards)
	}
	prefix = docPrefix[cards[0].DocumentID]
	for _, flag := range cards[0].Flags {
		if !strings.HasPrefix(flag.TagName, prefix) {
			t.Errorf("flag %q does not belong to the paged document", flag.TagName)
		}
	}
	if len(cards[0].CurrentTags) != 1 || cards[0].CurrentTags[0] != "page carried" {
		t.Errorf("current tags = %+v, want the assigned tag", cards[0].CurrentTags)
	}

	cards, totals, err = audit.ListCards(ctx, "", "", "", 1, 2)
	testutil.AssertNoError(t, err, "list past the last page")
	if len(cards) != 0 {
		t.Fatalf("cards = %+v, want an empty page past the end", cards)
	}
	if totals.DocumentCount != 2 || totals.FlagCount != 4 {
		t.Errorf("totals = %+v, want the unfiltered counts", totals)
	}
}
