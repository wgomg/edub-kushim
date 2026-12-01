package curation

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/types"
)

func TestListFlagsFiltersByTagName(t *testing.T) {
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

	flags, total, err := audit.ListFlags(ctx, "alpha", 10, 0)
	testutil.AssertNoError(t, err, "list flags filtered by alpha")
	testutil.AssertEqual(t, total, int64(1), "total filtered count")
	if len(flags) != 1 || flags[0].TagName != "alpha-flag" {
		t.Errorf("got flags %+v, want alpha-flag", flags)
	}

	flags, total, err = audit.ListFlags(ctx, "FLAG", 10, 0)
	testutil.AssertNoError(t, err, "list flags filtered case-insensitively")
	testutil.AssertEqual(t, total, int64(2), "total case-insensitive count")
	if len(flags) != 2 {
		t.Errorf("got %d flags, want 2", len(flags))
	}

	flags, total, err = audit.ListFlags(ctx, "nomatch", 10, 0)
	testutil.AssertNoError(t, err, "list flags with no match")
	testutil.AssertEqual(t, total, int64(0), "total no-match count")
	if len(flags) != 0 {
		t.Errorf("got %d flags, want 0", len(flags))
	}

	flags, total, err = audit.ListFlags(ctx, "", 10, 0)
	testutil.AssertNoError(t, err, "list flags unfiltered")
	testutil.AssertEqual(t, total, int64(2), "total unfiltered count")
	if len(flags) != 2 {
		t.Errorf("got %d flags, want 2", len(flags))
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
