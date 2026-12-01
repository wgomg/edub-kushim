package curation

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/types"
)

// TestTagRejudgeEnqueueMany pins the bulk re-judge enqueue: the re-judges are independent pending roots
// the dedup index judges per tag, so one duplicate skips only its own tag, and the closing measurement is
// the batch's follow-up task, created when the batch settles.
func TestTagRejudgeEnqueueMany(t *testing.T) {
	ctx := context.Background()

	t.Run("queues independent roots and declares the closing sweep", func(t *testing.T) {
		client := newEnqueueTestClient(t)
		svc := NewTagRejudge(newCurationEnqueuer(client))

		batchID, alreadyQueued, err := svc.EnqueueMany(ctx, curationBatchSpec(t, types.Batch.Origin.CLI), []int64{11, 22}, tags.RejudgeScopeQuality)
		testutil.AssertNoError(t, err, "enqueue")
		if batchID == "" {
			t.Fatal("expected non-empty batch ID")
		}
		testutil.AssertEqual(t, alreadyQueued, false, "first call is not already queued")

		tasks, err := client.Queries.ListTasksByBatch(ctx, database.ListTasksByBatchParams{
			BatchID: sql.NullString{String: batchID, Valid: true},
			Limit:   10,
		})
		testutil.AssertNoError(t, err, "list tasks")
		testutil.AssertEqual(t, len(tasks), 2, "one root per tag, no chained sweep")

		byKey := map[string]database.Task{}
		for _, task := range tasks {
			if task.ParentTaskID.String != "" {
				t.Errorf("task %s carries parent %q; the roots must be independent", task.TaskID, task.ParentTaskID.String)
			}
			testutil.AssertEqual(t, string(task.Status), "pending", "root status")
			byKey[task.DedupKey.String] = task
		}
		for _, id := range []int64{11, 22} {
			want := fmt.Sprintf("tagrejudge:%d:quality", id)
			if _, ok := byKey[want]; !ok {
				t.Fatalf("no re-judge root keyed %q; got %v", want, byKey)
			}
		}

		batch, err := client.Queries.GetBatch(ctx, batchID)
		testutil.AssertNoError(t, err, "get batch")
		if batch.FollowUp == nil {
			t.Fatal("the batch must declare the closing measurement follow-up")
		}
		var declared []struct {
			Type    types.TaskType  `json:"task_type"`
			Payload json.RawMessage `json:"payload"`
		}
		testutil.AssertNoError(t, json.Unmarshal(*batch.FollowUp, &declared), "decode declaration")
		testutil.AssertEqual(t, len(declared), 1, "one declared task")
		testutil.AssertEqual(t, string(declared[0].Type), "tagmeasure", "the closing sweep is declared")
		var followUp struct {
			Scope string `json:"scope"`
		}
		testutil.AssertNoError(t, json.Unmarshal(declared[0].Payload, &followUp), "decode sweep payload")
		testutil.AssertEqual(t, followUp.Scope, measureScopeRejudge, "the declared sweep carries the re-judge family scope")
	})

	t.Run("a duplicate skips only its own tag", func(t *testing.T) {
		client := newEnqueueTestClient(t)
		svc := NewTagRejudge(newCurationEnqueuer(client))
		seedPendingTagTask(t, client, types.Task.Type.TagRejudge, "tagrejudge:11:quality")

		batchID, alreadyQueued, err := svc.EnqueueMany(ctx, curationBatchSpec(t, types.Batch.Origin.CLI), []int64{11, 22}, tags.RejudgeScopeQuality)
		testutil.AssertNoError(t, err, "enqueue")
		testutil.AssertEqual(t, alreadyQueued, false, "the second tag still queues")
		if batchID == "" {
			t.Fatal("a partially covered batch still creates the missing ones")
		}

		tasks, err := client.Queries.ListTasksByBatch(ctx, database.ListTasksByBatchParams{
			BatchID: sql.NullString{String: batchID, Valid: true},
			Limit:   10,
		})
		testutil.AssertNoError(t, err, "list tasks")
		testutil.AssertEqual(t, len(tasks), 1, "only the uncovered tag's root")
		testutil.AssertEqual(t, tasks[0].DedupKey.String, "tagrejudge:22:quality", "the surviving root")

		batch, err := client.Queries.GetBatch(ctx, batchID)
		testutil.AssertNoError(t, err, "get batch")
		if batch.FollowUp == nil {
			t.Fatal("the closing sweep must still be declared for the surviving batch")
		}
	})

	t.Run("every tag already queued reports already queued without a batch", func(t *testing.T) {
		client := newEnqueueTestClient(t)
		seedPendingTagTask(t, client, types.Task.Type.TagRejudge, "tagrejudge:11:quality")
		seedPendingTagTask(t, client, types.Task.Type.TagRejudge, "tagrejudge:22:quality")
		svc := NewTagRejudge(newCurationEnqueuer(client))

		batchID, alreadyQueued, err := svc.EnqueueMany(ctx, curationBatchSpec(t, types.Batch.Origin.CLI), []int64{11, 22}, tags.RejudgeScopeQuality)
		testutil.AssertNoError(t, err, "enqueue")
		testutil.AssertEqual(t, alreadyQueued, true, "already queued")
		testutil.AssertEqual(t, batchID, "", "no batch when everything is queued")
	})
}
