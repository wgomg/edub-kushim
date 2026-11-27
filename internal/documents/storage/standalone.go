package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// CopyRequest names the directory pairs one storage relocation moves and the configured migration mode. An
// empty pair is unchanged and skipped; the storage pair moves only directories and the consumption pair
// moves every entry.
type CopyRequest struct {
	OldStorageDir     string
	NewStorageDir     string
	OldConsumptionDir string
	NewConsumptionDir string
	Mode              string
}

// progressLineInterval throttles the standalone relocation's stdout lines: the watching parent needs a
// liveness signal and the path being copied, and a fast copy must not flood the very pipe it is watched
// through.
const progressLineInterval = 200 * time.Millisecond

// RunCopyStandalone runs the relocation for request, writing one JSON-encoded ProgressEvent per line to
// stdout so the parent process can follow the copy without reading this process's memory. The helper owns
// no database, config or signal handling: its parent bounds it by killing the process. At least one
// complete directory pair is required, and an incomplete pair is refused.
func RunCopyStandalone(request CopyRequest) error {
	storagePair := request.OldStorageDir != "" || request.NewStorageDir != ""
	consumptionPair := request.OldConsumptionDir != "" || request.NewConsumptionDir != ""
	switch {
	case !storagePair && !consumptionPair:
		return fmt.Errorf("no directory pair to relocate")
	case (request.OldStorageDir == "") != (request.NewStorageDir == ""):
		return fmt.Errorf("--old-storage and --new-storage must be given together")
	case (request.OldConsumptionDir == "") != (request.NewConsumptionDir == ""):
		return fmt.Errorf("--old-consumption and --new-consumption must be given together")
	}
	mode := strings.ToLower(request.Mode)
	if mode != "move" {
		mode = "copy"
	}

	progress := newLineProgress(os.Stdout, progressLineInterval)
	ctx := context.Background()
	if storagePair {
		if err := RelocateEntries(ctx, request.OldStorageDir, request.NewStorageDir, mode, true, progress); err != nil {
			return err
		}
	}
	if consumptionPair {
		if err := RelocateEntries(ctx, request.OldConsumptionDir, request.NewConsumptionDir, mode, false, progress); err != nil {
			return err
		}
	}
	return nil
}

// newLineProgress returns a ProgressFunc that writes at most one event line per interval to w. It is meant
// for the goroutine that drives a relocation, so it keeps its clock without locking.
func newLineProgress(w io.Writer, interval time.Duration) ProgressFunc {
	var last time.Time
	return func(event ProgressEvent) {
		now := time.Now()
		if now.Sub(last) < interval {
			return
		}
		last = now
		raw, err := json.Marshal(event)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintln(w, string(raw))
	}
}
