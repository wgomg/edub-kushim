package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// RelocateEntries moves every top-level entry of oldDir into newDir, preserving each entry's tree, modes
// and modification times. In mode "move" an entry is renamed when the filesystems allow it and copied then
// deleted otherwise; any other mode copies then deletes. dirsOnly skips non-directory entries, which the
// document storage tree keeps but an inbox does not. A missing oldDir is not an error: a fresh installation
// has nothing to relocate. The context is checked between entries, and every entry, copied chunk and
// removed path is reported through progress.
func RelocateEntries(ctx context.Context, oldDir, newDir, mode string, dirsOnly bool, progress ProgressFunc) error {
	entries, err := os.ReadDir(oldDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read old dir %s: %w", oldDir, err)
	}
	for _, e := range entries {
		if dirsOnly && !e.IsDir() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		src := filepath.Join(oldDir, e.Name())
		dst := filepath.Join(newDir, e.Name())
		if err := relocatePath(ctx, src, dst, mode, progress); err != nil {
			return fmt.Errorf("relocate %s: %w", e.Name(), err)
		}
	}
	return nil
}

// relocatePath moves one path, falling back to a copy and a removal when a rename fails: a directory rename
// across devices is the expected fallback, and any other rename failure would fail the copy too, so the
// copy's error is what surfaces.
func relocatePath(ctx context.Context, src, dst, mode string, progress ProgressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reportProgress(progress, ProgressEvent{Kind: ProgressEntry, Path: src})
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return fmt.Errorf("create destination parent: %w", err)
	}
	if mode == "move" {
		if err := os.Rename(src, dst); err == nil {
			return nil
		}
	}
	if err := CopyTree(ctx, src, dst, progress); err != nil {
		return err
	}
	return removeTree(ctx, src, progress)
}

// removeTree deletes path and everything below it, reporting every path it removes. It mirrors the exact
// os.RemoveAll contract for the kushim-owned storage tree: a missing path is not an error, symbolic
// links are removed without being followed, and the first failure stops the removal. Unlike os.RemoveAll
// it reports each removal, so a removal blocked on a stalled filesystem is visible to the caller's own
// liveness supervision.
func removeTree(ctx context.Context, path string, progress ProgressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		reportProgress(progress, ProgressEvent{Kind: ProgressRemoval, Path: path})
		return os.Remove(path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := removeTree(ctx, filepath.Join(path, e.Name()), progress); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	reportProgress(progress, ProgressEvent{Kind: ProgressRemoval, Path: path})
	return os.Remove(path)
}
