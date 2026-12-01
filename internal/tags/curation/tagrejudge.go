package curation

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// measureScopeRejudge scopes the re-judge batch's closing sweep: it dedups only other re-judge sweeps, so
// the sweep that observes a promotion is never collapsed by another composite's measurement.
const measureScopeRejudge = "tagrejudge"

// TagRejudgeDedupKey derives the re-judge task's dedup key from its payload: one live re-judge per
// tag and scope, so a repeated click collapses while two different tags still queue.
func TagRejudgeDedupKey(payload json.RawMessage) string {
	var p struct {
		TagID int64  `json:"tag_id"`
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal(payload, &p); err != nil || p.TagID <= 0 || p.Scope == "" {
		return ""
	}
	return fmt.Sprintf("tagrejudge:%d:%s", p.TagID, p.Scope)
}

// TagRejudge enqueues one on-demand re-judge of a stored value: the quality judge over its first live
// document, or the composition judge over its compound, so the review queue can refresh a verdict
// without waiting for the next enrichment or reconciliation pass.
type TagRejudge struct {
	enqueuer *task.Enqueuer
}

// NewTagRejudge wires the enqueue path to the transactional enqueuer.
func NewTagRejudge(enqueuer *task.Enqueuer) *TagRejudge {
	return &TagRejudge{enqueuer: enqueuer}
}

// rejudgeTask builds one re-judge task with its payload and a fresh task id, so a closing measurement can
// chain behind it.
func rejudgeTask(tagID int64, scope tags.RejudgeScope) (task.TaskSpec, error) {
	payload, err := json.Marshal(map[string]any{"tag_id": tagID, "scope": string(scope)})
	if err != nil {
		return task.TaskSpec{}, fmt.Errorf("marshal tag rejudge payload: %w", err)
	}
	return task.TaskSpec{
		Type:    types.Task.Type.TagRejudge,
		TaskID:  uuid.New().String(),
		Payload: payload,
		Status:  types.Task.Status.Pending,
	}, nil
}

// RejudgeSpecs returns the task set one re-judge enqueues: the re-judge and the measurement sweep that
// follows it as a waiting child, because a promoting re-judge updates the tag row the measurement's
// store-changed trigger covers.
func RejudgeSpecs(tagID int64, scope tags.RejudgeScope) ([]task.TaskSpec, error) {
	spec, err := rejudgeTask(tagID, scope)
	if err != nil {
		return nil, err
	}
	return []task.TaskSpec{spec, {
		Type:         types.Task.Type.TagMeasure,
		ParentTaskID: spec.TaskID,
		Payload:      json.RawMessage(`{"scope":"` + measureScopeRejudge + `"}`),
		Status:       types.Task.Status.Waiting,
	}}, nil
}

// Enqueue queues one re-judge and reports alreadyQueued when the same tag and scope already has live
// work; the task dedup index owns that decision.
func (s *TagRejudge) Enqueue(ctx context.Context, spec task.BatchSpec, tagID int64, scope tags.RejudgeScope) (batchID string, alreadyQueued bool, err error) {
	specs, err := RejudgeSpecs(tagID, scope)
	if err != nil {
		return "", false, err
	}
	result, err := s.enqueuer.EnqueueBatch(ctx, spec, specs)
	if err != nil {
		return "", false, errs.FromDB(err, "create tag rejudge task")
	}
	if result.BatchID == "" {
		return "", true, nil
	}
	return result.BatchID, false, nil
}

// EnqueueMany queues a re-judge per tag as independent pending tasks and reports alreadyQueued when every
// requested tag already has live work for the scope; the dedup index decides per task, so a partially
// covered batch still creates the missing ones and one duplicate can never take the others with it. The
// closing measurement sweep is the batch's follow-up task: it is created when the batch settles, after
// every re-judge, whether the batch completed or failed.
func (s *TagRejudge) EnqueueMany(ctx context.Context, spec task.BatchSpec, tagIDs []int64, scope tags.RejudgeScope) (batchID string, alreadyQueued bool, err error) {
	if len(tagIDs) == 0 {
		return "", true, nil
	}
	specs := make([]task.TaskSpec, 0, len(tagIDs))
	for _, id := range tagIDs {
		taskSpec, err := rejudgeTask(id, scope)
		if err != nil {
			return "", false, err
		}
		specs = append(specs, taskSpec)
	}
	spec, err = task.WithFollowUp(spec, []task.TaskSpec{{
		Type:    types.Task.Type.TagMeasure,
		Payload: json.RawMessage(`{"scope":"` + measureScopeRejudge + `"}`),
		Status:  types.Task.Status.Pending,
	}})
	if err != nil {
		return "", false, err
	}
	result, err := s.enqueuer.EnqueueBatch(ctx, spec, specs)
	if err != nil {
		return "", false, errs.FromDB(err, "create tag rejudge tasks")
	}
	if result.BatchID == "" {
		return "", true, nil
	}
	return result.BatchID, false, nil
}
