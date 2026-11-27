package storage

import (
	"context"
	"io"
	"os"
	"path/filepath"
)

// The progress kinds a relocation reports: a directory entry it starts handling, a copied chunk of the
// current file, and a path it removed.
const (
	ProgressEntry   = "entry"
	ProgressChunk   = "chunk"
	ProgressRemoval = "removal"
)

// ProgressEvent is one filesystem activity a relocation reports. Kind is one of the Progress constants;
// Path is the source path the activity concerns; Copied is the number of bytes copied within the current
// file for chunk events and zero otherwise.
type ProgressEvent struct {
	Kind   string
	Path   string
	Copied int64
}

// ProgressFunc receives a relocation's progress events. Relocations call it from the goroutine that runs
// them, so an implementation that blocks slows the copy down; a nil func disables reporting.
type ProgressFunc func(ProgressEvent)

func reportProgress(progress ProgressFunc, event ProgressEvent) {
	if progress != nil {
		progress(event)
	}
}

// copyBufferSize is the read/write chunk of a file copy: small enough that a stalled read is bounded by
// the supervisor's stall window rather than by one long kernel call, large enough to keep the copy fast.
const copyBufferSize = 32 * 1024

// copyFile copies one file to dst, replacing whatever a previous attempt left there. The destination is
// removed and recreated so the copy writes a fresh inode: a killed previous attempt blocked in a write
// lands in the unlinked inode instead of corrupting the new copy when its syscall finally completes. The
// file is copied in explicit chunks, reporting each one, and a copy or context failure removes the partial
// destination so a retry starts clean. The context is checked between chunks; a read or write already
// blocked inside the kernel is not interruptible here and is bounded by the caller's supervision of this
// process.
func copyFile(ctx context.Context, src, dst string, progress ProgressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reportProgress(progress, ProgressEvent{Kind: ProgressEntry, Path: src})

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}

	buf := make([]byte, copyBufferSize)
	var copied int64
	var copyErr error
	for {
		if err := ctx.Err(); err != nil {
			copyErr = err
			break
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				copyErr = writeErr
				break
			}
			copied += int64(n)
			reportProgress(progress, ProgressEvent{Kind: ProgressChunk, Path: src, Copied: copied})
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			copyErr = readErr
			break
		}
	}
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil {
		copyErr = ctx.Err()
	}
	if copyErr != nil {
		// a partial destination must not be mistaken for a complete file
		_ = os.Remove(dst)
		return copyErr
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// CopyTree copies a file or a whole directory tree to dst, preserving modes and modification times, and
// aborts with ctx's error when the context ends; it is the fallback where a cross-device move cannot
// replace a copy. Every path it handles and every copied chunk is reported through progress.
func CopyTree(ctx context.Context, src, dst string, progress ProgressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyFile(ctx, src, dst, progress)
	}
	reportProgress(progress, ProgressEvent{Kind: ProgressEntry, Path: src})
	if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := CopyTree(ctx, filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), progress); err != nil {
			return err
		}
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}
