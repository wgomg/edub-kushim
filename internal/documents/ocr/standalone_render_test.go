//go:build cgo

package ocr

import (
	"bytes"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"github.com/wgomg/edub-kushim/internal/testutil"
)

func TestRenderSamplePages(t *testing.T) {
	pdf := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(pdf, testutil.MinimalTextPDF("ocr sample render"), 0644); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	if err := RenderSamplePages(pdf, []int{0}, outDir); err != nil {
		t.Fatalf("RenderSamplePages: %v", err)
	}
	data, err := os.ReadFile(samplePageFile(outDir, 0))
	if err != nil {
		t.Fatalf("read rendered sample: %v", err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("rendered sample is not a decodable JPEG: %v", err)
	}

	if err := RenderSamplePages(pdf, []int{7}, t.TempDir()); err == nil {
		t.Fatal("expected an error for an out-of-range page")
	}
	if err := RenderSamplePages(pdf, nil, t.TempDir()); err == nil {
		t.Fatal("expected an error for an empty page list")
	}
}
