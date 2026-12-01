package curation

import (
	"encoding/json"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// TagReconcileDedupKey is the active-dedup key shared by the enqueue path and the task handler so they agree.
const TagReconcileDedupKey = "tagreconcile"

// ReconcileSpecs returns the task set a tag reconcile run enqueues: a leading measurement sweep, because
// the reconcile gate and the sweeps read measurement records, the reconcile pass, and a trailing
// measurement sweep, because the pass's retags, demotions and deletions arm the measurement's
// store-changed signal. Both sweeps carry the reconcile family scope, so the batch's leading sweep dedups
// only other reconcile sweeps and never suppresses an audit or maintenance batch.
func ReconcileSpecs() []task.TaskSpec {
	measureID := uuid.New().String()
	reconcileID := uuid.New().String()
	measurePayload := json.RawMessage(`{"scope":"` + TagReconcileDedupKey + `"}`)
	return []task.TaskSpec{
		{
			Type:    types.Task.Type.TagMeasure,
			TaskID:  measureID,
			Payload: measurePayload,
			Status:  types.Task.Status.Pending,
		},
		{
			Type:         types.Task.Type.TagReconcile,
			TaskID:       reconcileID,
			ParentTaskID: measureID,
			Payload:      json.RawMessage("{}"),
			Status:       types.Task.Status.Waiting,
		},
		{
			Type:         types.Task.Type.TagMeasure,
			ParentTaskID: reconcileID,
			Payload:      measurePayload,
			Status:       types.Task.Status.Waiting,
		},
	}
}
