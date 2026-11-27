package configtask

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wgomg/edub-kushim/internal/documents/storage"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/task"
)

// relocateFiles is the file-relocation runner the migrate-storage handler delegates to. It is a variable
// so tests substitute an in-process runner instead of forking the test binary as the helper.
var relocateFiles = runCopyHelper

// copyStallCheckInterval is how often the handler samples the helper's last progress line against the
// stall window.
const copyStallCheckInterval = 10 * time.Second

// relocation names the directory pairs one migrate-storage run moves and the configured mode; an empty
// pair is unchanged.
type relocation struct {
	oldStorageDir     string
	newStorageDir     string
	oldConsumptionDir string
	newConsumptionDir string
	mode              string
}

// runCopyHelper runs the relocation in a fork of this binary and supervises its liveness. The helper
// streams one storage.ProgressEvent per line, which becomes task progress; a context that ends, or a full
// task.MigrationStallAfter without a line, kills the helper with SIGKILL, which reaches the states a
// context cannot: a read or write blocked inside the kernel. The killed helper's exit cannot be waited on
// from here (a process in uninterruptible sleep outlives SIGKILL until its syscall returns), so the wait
// runs in a parked goroutine while the handler returns its error into the regular retry path. The helper's
// error output, when any, becomes part of the returned error. A progress stream that ends with a read
// error is logged: the stream is advisory, and the supervisor's verdict comes from the child's exit.
func runCopyHelper(ctx context.Context, logger *log.Logger, rel relocation, report task.ProgressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(os.Args[0],
		"internal-copy",
		"--old-storage", rel.oldStorageDir,
		"--new-storage", rel.newStorageDir,
		"--old-consumption", rel.oldConsumptionDir,
		"--new-consumption", rel.newConsumptionDir,
		"--mode", rel.mode,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("copy helper stdout: %w", err)
	}
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start copy helper: %w", err)
	}

	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			// any line is liveness: the helper writes progress right after a filesystem event
			lastActivity.Store(time.Now().UnixNano())
			var event storage.ProgressEvent
			if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
				continue
			}
			report("migrate-storage", copyProgressDetail(event), 0)
		}
		// a closed stream is the expected shape of every teardown path (the helper exited and Wait
		// closed the pipe, or this side closed it on kill); any other read error is diagnostic only
		if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) && ctx.Err() == nil {
			logger.Warn("", "copy helper progress stream: %v", err)
		}
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	stopHelper := func() {
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		// closing the read end unblocks the scanner even when the process cannot die
		_ = stdout.Close()
	}

	ticker := time.NewTicker(copyStallCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case waitErr := <-waitCh:
			if waitErr == nil {
				return nil
			}
			if message := strings.TrimSpace(stderr.String()); message != "" {
				return fmt.Errorf("copy helper: %w: %s", waitErr, message)
			}
			return fmt.Errorf("copy helper: %w", waitErr)
		case <-ctx.Done():
			stopHelper()
			return ctx.Err()
		case <-ticker.C:
			if time.Since(time.Unix(0, lastActivity.Load())) > task.MigrationStallAfter {
				stopHelper()
				return fmt.Errorf("copy helper made no filesystem progress for %s", task.MigrationStallAfter)
			}
		}
	}
}

// copyProgressDetail renders one helper progress event as the task progress detail the API and CLI show;
// a chunk event carries the bytes copied so far within the current file, which keeps the detail useful
// while a single large file is in flight.
func copyProgressDetail(event storage.ProgressEvent) string {
	if event.Kind == storage.ProgressRemoval {
		return "remove " + event.Path
	}
	if event.Copied > 0 {
		return fmt.Sprintf("copy %s (%s)", event.Path, formatByteCount(event.Copied))
	}
	return "copy " + event.Path
}

// formatByteCount renders a byte count in a compact binary unit for progress details.
func formatByteCount(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 2; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMG"[exp])
}

// lockedBuffer collects the helper's error output while the supervising goroutine may read it, so the
// copy goroutine exec runs for a non-file writer and the reader never race on the buffer.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
