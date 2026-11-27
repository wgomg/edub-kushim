package dispatch

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/service"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/types"
)

// seedStalledMigration creates a claimed migration batch with a processing task whose progress snapshot
// carries updatedAt from the given time, so the supervisor's verdict can be exercised against a fresh
// lease without a real child to kill (the owner's pid is one no live process holds).
func seedStalledMigration(t *testing.T, client *database.Client, batchID string, updatedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	seedClaimedBatch(t, client, batchID, "stall-owner", 999999999, types.Task.Type.MigrateStorage)

	taskID := batchID + "-t"
	row, err := client.Queries.GetTaskByTaskID(ctx, taskID)
	if err != nil {
		t.Fatalf("read seeded task: %v", err)
	}
	if _, err := client.Queries.ClaimTask(ctx, row.ID); err != nil {
		t.Fatalf("claim seeded task: %v", err)
	}
	snapshot := task.ProgressSnapshot{
		Step:      "migrate-storage",
		Detail:    "relocate files",
		Pct:       0,
		UpdatedAt: updatedAt.UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal progress snapshot: %v", err)
	}
	progress := json.RawMessage(raw)
	if err := client.Queries.UpdateTaskProgress(ctx, database.UpdateTaskProgressParams{
		TaskID: taskID, Progress: &progress,
	}); err != nil {
		t.Fatalf("write progress snapshot: %v", err)
	}
}

func TestSuperviseStalledMigrations_RecoversStaleProgress(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	ctx := context.Background()
	seedStalledMigration(t, client, "stall-stale", time.Now().Add(-30*time.Minute))

	if err := SuperviseStalledMigrations(ctx, client, service.NewBatch(client, 3), dispatchCatalog(t), testutil.NewTestLogger()); err != nil {
		t.Fatalf("SuperviseStalledMigrations: %v", err)
	}

	if hasLeaseRow(ctx, t, client, "stall-stale") {
		t.Error("stale-progress owner must be released")
	}
	batch, err := client.Queries.GetBatch(ctx, "stall-stale")
	if err != nil {
		t.Fatalf("read batch: %v", err)
	}
	if batch.Status != types.Batch.Status.Queued {
		t.Errorf("batch status = %s, want queued for retry", batch.Status)
	}
	row, err := client.Queries.GetTaskByTaskID(ctx, "stall-stale-t")
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if row.Status != types.Task.Status.Pending {
		t.Errorf("task status = %s, want pending", row.Status)
	}
	if row.Attempts != 1 {
		t.Errorf("task attempts = %d, want 1 (the stall charges an attempt)", row.Attempts)
	}
	if row.Progress != nil {
		t.Errorf("reset task must have its progress cleared, got %s", string(*row.Progress))
	}
}

func TestSuperviseStalledMigrations_LeavesFreshProgressUntouched(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	ctx := context.Background()
	seedStalledMigration(t, client, "stall-fresh", time.Now())

	if err := SuperviseStalledMigrations(ctx, client, service.NewBatch(client, 3), dispatchCatalog(t), testutil.NewTestLogger()); err != nil {
		t.Fatalf("SuperviseStalledMigrations: %v", err)
	}

	if !hasLeaseRow(ctx, t, client, "stall-fresh") {
		t.Error("a fresh-progress owner must keep its lease")
	}
	batch, err := client.Queries.GetBatch(ctx, "stall-fresh")
	if err != nil {
		t.Fatalf("read batch: %v", err)
	}
	if batch.Status != types.Batch.Status.Processing {
		t.Errorf("batch status = %s, want processing", batch.Status)
	}
	row, err := client.Queries.GetTaskByTaskID(ctx, "stall-fresh-t")
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if row.Status != types.Task.Status.Processing || row.Attempts != 0 {
		t.Errorf("fresh task = %s with %d attempts, want processing with 0", row.Status, row.Attempts)
	}
}
