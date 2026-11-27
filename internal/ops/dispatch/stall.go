package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/service"
	"github.com/wgomg/edub-kushim/internal/task"
)

// batchStallPollInterval is how often the foreground wait re-reads its batch's progress snapshot. The
// window it compares against is task.MigrationStallAfter, so the poll needs only to be fine-grained
// enough to notice the verdict within a tick or two.
const batchStallPollInterval = 5 * time.Second

// SuperviseStalledMigrations kills and recovers migration executions whose migrate-storage task has
// stopped reporting progress while its lease stays fresh: the child's heartbeat cannot even notice a
// filesystem call blocked inside the kernel, so the supervisor watches the progress clock instead and
// sends SIGKILL, which reaches the killable states. Recovery mirrors the reaper: guarded release of
// the lease first, then the reset pair that releases locks, charges the attempt and quarantines at the
// retry cap, then requeue or settle. A truly wedged process can even outlive SIGKILL in uninterruptible
// sleep; the database recovery is fenced by the guarded release, not by the process dying. The listing
// error is the only error returned; per-owner failures are logged and the next pass retries them.
func SuperviseStalledMigrations(ctx context.Context, client *database.Client, batchSvc *service.Batch, catalog task.TypeCatalog, logger *log.Logger) error {
	rows, err := client.Queries.ListActiveMigrationOwners(ctx, database.ListActiveMigrationOwnersParams{
		StallAfterSeconds: int32(task.MigrationStallAfter / time.Second),
		StaleAfterSeconds: task.LeaseStaleSeconds,
	})
	if err != nil {
		return fmt.Errorf("list active migration owners: %w", err)
	}
	for _, row := range rows {
		if !migrationStalled(row.StartStalled, row.Progress) {
			continue
		}
		logger.Info("", "migration batch %s made no progress for %s (owner=%s pid=%d) — killing and recovering",
			row.BatchID, task.MigrationStallAfter, row.OwnerID, row.Pid)
		recoverStalledMigration(ctx, client, batchSvc, catalog, logger, row)
	}
	return nil
}

// awaitBatchRun waits for one foreground execution's child, holding it to the same progress-stall rule as
// the queue host: when the batch's migrate-storage task stops reporting progress, the execution is killed
// and recovered, and the run reports the stall instead of waiting forever. Batches without a processing
// migration task only wait for the child. The context feeds the verdict reads only: the wait ends with the
// child, by exit or stall verdict, and is never abandoned on cancellation — a cancelled wait would leave
// the child running unsupervised.
func awaitBatchRun(ctx context.Context, client *database.Client, logger *log.Logger, catalog task.TypeCatalog, maxRetries int32, batchID string, cmd *exec.Cmd) error {
	batchSvc := service.NewBatch(client, int(maxRetries))
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	ticker := time.NewTicker(batchStallPollInterval)
	defer ticker.Stop()
	for {
		select {
		case waitErr := <-waitCh:
			if waitErr != nil {
				return fmt.Errorf("batch %s exited with error: %w", batchID, waitErr)
			}
			return nil
		case <-ticker.C:
			row, found, err := activeMigrationOwner(ctx, client, batchID)
			if err != nil {
				logger.Error("", "batch %s: read stall snapshot: %v", batchID, err)
				continue
			}
			if !found || !migrationStalled(row.StartStalled, row.Progress) {
				continue
			}
			recoverStalledMigration(ctx, client, batchSvc, catalog, logger, row)
			return fmt.Errorf("batch %s stalled on the filesystem and was killed and requeued", batchID)
		}
	}
}

// activeMigrationOwner finds the batch's adopted execution of a processing migrate-storage task in the
// supervisor's listing; found is false when the batch has none, either because it carries another task
// type or because the task has not started processing yet.
func activeMigrationOwner(ctx context.Context, client *database.Client, batchID string) (database.ListActiveMigrationOwnersRow, bool, error) {
	rows, err := client.Queries.ListActiveMigrationOwners(ctx, database.ListActiveMigrationOwnersParams{
		StallAfterSeconds: int32(task.MigrationStallAfter / time.Second),
		StaleAfterSeconds: task.LeaseStaleSeconds,
	})
	if err != nil {
		return database.ListActiveMigrationOwnersRow{}, false, err
	}
	for _, row := range rows {
		if row.BatchID == batchID {
			return row, true, nil
		}
	}
	return database.ListActiveMigrationOwnersRow{}, false, nil
}

// migrationStalled decides the stall verdict: the task's own progress snapshot is the liveness clock, and
// start_stalled is the database-clock fallback for a task that has not written one yet. A snapshot that
// does not decode falls back the same way, so neither a missing nor a corrupt snapshot can keep a stalled
// execution alive forever.
func migrationStalled(startStalled bool, progress *json.RawMessage) bool {
	if progress == nil {
		return startStalled
	}
	var snapshot task.ProgressSnapshot
	if err := json.Unmarshal(*progress, &snapshot); err != nil || snapshot.UpdatedAt == "" {
		return startStalled
	}
	updated, err := time.Parse(time.RFC3339, snapshot.UpdatedAt)
	if err != nil {
		return startStalled
	}
	return time.Since(updated) > task.MigrationStallAfter
}

// recoverStalledMigration kills one stalled execution and hands its batch back to the regular retry
// path. The guarded release runs first, so a batch that changed hands since the snapshot is left to
// its own new execution and the terminated pid is the one whose lease this pass actually held.
func recoverStalledMigration(ctx context.Context, client *database.Client, batchSvc *service.Batch, catalog task.TypeCatalog, logger *log.Logger, row database.ListActiveMigrationOwnersRow) {
	released, err := client.Queries.ReleaseLiveBatchOwner(ctx, database.ReleaseLiveBatchOwnerParams{
		BatchID:           row.BatchID,
		OwnerID:           row.OwnerID,
		Pid:               row.Pid,
		StaleAfterSeconds: task.LeaseStaleSeconds,
	})
	if err != nil {
		logger.Error("", "release stalled batch owner for batch %s: %v", row.BatchID, err)
		return
	}
	if released == 0 {
		logger.Info("", "stalled batch %s changed hands — leaving it to the new execution", row.BatchID)
		return
	}
	if task.IsAlive(row.Pid) {
		if err := syscall.Kill(int(row.Pid), syscall.SIGKILL); err != nil {
			logger.Error("", "signal SIGKILL to PID %d for batch %s: %v", row.Pid, row.BatchID, err)
		}
	}

	reset, err := batchSvc.ResetProcessingTasksByBatch(ctx, row.BatchID)
	if err != nil {
		logger.Error("", "reset stalled batch %s: %v", row.BatchID, err)
		task.RequeueReleasedBatch(ctx, client, logger, row.BatchID)
		return
	}
	if len(reset.Quarantined) > 0 {
		logger.Info("", "stalled batch %s: %d tasks exhausted their attempts", row.BatchID, len(reset.Quarantined))
	}

	hasWork, err := batchSvc.HasPendingWork(ctx, row.BatchID)
	if err != nil {
		logger.Error("", "check pending work for stalled batch %s: %v", row.BatchID, err)
		task.RequeueReleasedBatch(ctx, client, logger, row.BatchID)
		return
	}
	if hasWork {
		if _, err := client.Queries.RequeueProcessingBatch(ctx, row.BatchID); err != nil {
			logger.Error("", "requeue stalled batch %s: %v", row.BatchID, err)
			return
		}
		logger.Info("", "stalled batch %s requeued after its retry budget was charged", row.BatchID)
		return
	}
	status, settleErr := task.SettleBatch(ctx, client, logger, catalog, task.Execution{BatchID: row.BatchID})
	if settleErr != nil {
		logger.Error("", "settle stalled batch %s: %v", row.BatchID, settleErr)
		task.RequeueReleasedBatch(ctx, client, logger, row.BatchID)
		return
	}
	if status.Terminal() {
		logger.Info("", "stalled batch %s settled as %s", row.BatchID, status)
		return
	}
	logger.Info("", "stalled batch %s could not settle (%s) — requeueing", row.BatchID, status)
	task.RequeueReleasedBatch(ctx, client, logger, row.BatchID)
}
