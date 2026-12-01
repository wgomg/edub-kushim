package curation

import (
	"encoding/json"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// measureScopeMaintenance scopes the routine's measurement sweeps: the family key keeps them distinct from
// the standalone sweep and from another composite's sweeps, so the routine's leading sweep never collapses
// a separately queued reconcile or audit batch.
const measureScopeMaintenance = "tagmaintenance"

// MaintenanceSpecs returns the task set one maintenance routine enqueues: a leading measurement sweep,
// because the reconciliation gate and sweeps and the coverage audit read measurement records, then the
// passes chained in order — split re-ask, reconciliation, identity, coverage audit — and a trailing
// measurement sweep, because the passes' writes arm the measurement's store-changed signal. Re-asking
// early refreshes the abstentions the reconciliation sweep reads, so the compounds it releases are
// re-disposed in the same routine. Every chained child references its predecessor's task id, because task
// ids are unique across the task table, and the payloads are non-nil JSON objects, because the enqueue
// discards a waiting child whose payload is nil. Both sweeps carry the maintenance family scope.
func MaintenanceSpecs() []task.TaskSpec {
	measureID := uuid.New().String()
	reaskID := uuid.New().String()
	reconcileID := uuid.New().String()
	identityID := uuid.New().String()
	auditID := uuid.New().String()
	measurePayload := json.RawMessage(`{"scope":"` + measureScopeMaintenance + `"}`)
	return []task.TaskSpec{
		{
			Type:    types.Task.Type.TagMeasure,
			TaskID:  measureID,
			Payload: measurePayload,
			Status:  types.Task.Status.Pending,
		},
		{
			Type:         types.Task.Type.TagSplitReask,
			TaskID:       reaskID,
			ParentTaskID: measureID,
			Payload:      json.RawMessage("{}"),
			Status:       types.Task.Status.Waiting,
		},
		{
			Type:         types.Task.Type.TagReconcile,
			TaskID:       reconcileID,
			ParentTaskID: reaskID,
			Payload:      json.RawMessage("{}"),
			Status:       types.Task.Status.Waiting,
		},
		{
			Type:         types.Task.Type.TagIdentity,
			TaskID:       identityID,
			ParentTaskID: reconcileID,
			Payload:      json.RawMessage("{}"),
			Status:       types.Task.Status.Waiting,
		},
		{
			Type:         types.Task.Type.TagAudit,
			TaskID:       auditID,
			ParentTaskID: identityID,
			Payload:      json.RawMessage("{}"),
			Status:       types.Task.Status.Waiting,
		},
		{
			Type:         types.Task.Type.TagMeasure,
			ParentTaskID: auditID,
			Payload:      measurePayload,
			Status:       types.Task.Status.Waiting,
		},
	}
}
