package curation

import (
	"encoding/json"
	"testing"

	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/types"
)

// TestReconcileSpecs_BracketsThePass pins the reconcile batch's task shape: the leading sweep is the
// pending root the pass waits on, the trailing sweep closes the chain, and both carry the reconcile
// family scope so the batch's leading sweep never collapses a differently scoped batch.
func TestReconcileSpecs_BracketsThePass(t *testing.T) {
	specs := ReconcileSpecs()
	testutil.AssertEqual(t, len(specs), 3, "the leading sweep, the pass and the trailing sweep")

	wantTypes := []types.TaskType{types.Task.Type.TagMeasure, types.Task.Type.TagReconcile, types.Task.Type.TagMeasure}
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
		if payload.Scope != TagReconcileDedupKey {
			t.Errorf("measure payload scope = %q, want %q", payload.Scope, TagReconcileDedupKey)
		}
	}
}
