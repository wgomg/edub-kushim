package storage

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunCopyStandalone_RelocatesBothPairs(t *testing.T) {
	root := t.TempDir()
	oldStorage := filepath.Join(root, "old-storage")
	oldConsumption := filepath.Join(root, "old-consumption")
	if err := os.MkdirAll(filepath.Join(oldStorage, "processed", "2026", "07"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(oldConsumption, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldStorage, "processed", "2026", "07", "doc.pdf"), []byte("pdf"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldStorage, "stray.txt"), []byte("stray"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldConsumption, "inbox.pdf"), []byte("inbox"), 0644); err != nil {
		t.Fatal(err)
	}

	newStorage := filepath.Join(root, "new-storage")
	newConsumption := filepath.Join(root, "new-consumption")
	if err := RunCopyStandalone(CopyRequest{
		OldStorageDir: oldStorage, NewStorageDir: newStorage,
		OldConsumptionDir: oldConsumption, NewConsumptionDir: newConsumption,
		Mode: "copy",
	}); err != nil {
		t.Fatalf("RunCopyStandalone: %v", err)
	}

	for _, path := range []string{
		filepath.Join(newStorage, "processed", "2026", "07", "doc.pdf"),
		filepath.Join(newConsumption, "inbox.pdf"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("relocated file %s missing: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(oldStorage, "processed")); !os.IsNotExist(err) {
		t.Errorf("relocated storage entry still in the old tree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldStorage, "stray.txt")); err != nil {
		t.Errorf("dirsOnly must leave a top-level file in the storage tree: %v", err)
	}
	if entries, err := os.ReadDir(oldConsumption); err != nil {
		t.Errorf("read old consumption dir: %v", err)
	} else if len(entries) != 0 {
		t.Errorf("old consumption dir still holds %d entries", len(entries))
	}
}

func TestRunCopyStandalone_RefusesIncompletePairs(t *testing.T) {
	root := t.TempDir()
	destination := filepath.Join(root, "dst")
	for _, tc := range []struct {
		name    string
		request CopyRequest
		want    string
	}{
		{
			name:    "no pair",
			request: CopyRequest{Mode: "copy"},
			want:    "no directory pair",
		},
		{
			name:    "half storage pair",
			request: CopyRequest{OldStorageDir: filepath.Join(root, "old")},
			want:    "must be given together",
		},
		{
			name:    "half consumption pair",
			request: CopyRequest{OldConsumptionDir: filepath.Join(root, "old")},
			want:    "must be given together",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := RunCopyStandalone(tc.request)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RunCopyStandalone = %v, want an error mentioning %q", err, tc.want)
			}
			if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Errorf("a refused request created the destination: %v", err)
			}
		})
	}
}

func TestNewLineProgress_EmitsKindPathAndCopiedBytes(t *testing.T) {
	var out bytes.Buffer
	report := newLineProgress(&out, 0)
	report(ProgressEvent{Kind: ProgressChunk, Path: "/storage/doc.pdf", Copied: 4096})

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("progress lines = %d, want 1", len(lines))
	}
	var event ProgressEvent
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatalf("decode progress line %q: %v", lines[0], err)
	}
	if event.Kind != ProgressChunk || event.Path != "/storage/doc.pdf" || event.Copied != 4096 {
		t.Errorf("progress event = %+v, want a chunk event with its path and byte count", event)
	}
}

func TestNewLineProgress_CoalescesWithinTheInterval(t *testing.T) {
	var out bytes.Buffer
	report := newLineProgress(&out, time.Hour)
	report(ProgressEvent{Kind: ProgressEntry, Path: "/a"})
	report(ProgressEvent{Kind: ProgressChunk, Path: "/a", Copied: 100})

	if lines := strings.Count(out.String(), "\n"); lines != 1 {
		t.Errorf("progress lines = %d, want 1 within the coalescing interval", lines)
	}
}
