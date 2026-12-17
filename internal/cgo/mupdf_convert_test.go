//go:build cgo

package cgo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wgomg/edub-kushim/internal/testutil"
)

// TestConvertDocumentToPdf_ProducesReadablePdf converts a minimal EPUB and pins the output: it opens with
// MuPDF's default A5 layout and the chapter text survives extraction.
func TestConvertDocumentToPdf_ProducesReadablePdf(t *testing.T) {
	ctx, err := NewMuContext()
	if err != nil {
		t.Fatalf("NewMuContext: %v", err)
	}
	defer ctx.Close()

	in := filepath.Join(t.TempDir(), "book.epub")
	testutil.CreateMinimalEpub(t, in, "the quick brown fox jumps over the lazy dog")
	out := filepath.Join(t.TempDir(), "book.pdf")
	if err := ctx.ConvertDocumentToPdf(in, out); err != nil {
		t.Fatalf("ConvertDocumentToPdf: %v", err)
	}

	doc, err := ctx.OpenMuDocument(out)
	if err != nil {
		t.Fatalf("OpenMuDocument: %v", err)
	}
	defer doc.Close(ctx)

	if got := doc.NumPages(ctx); got != 1 {
		t.Fatalf("NumPages = %d, want 1", got)
	}

	// a reflowable EPUB is laid out with MuPDF's default A5 page: 420x595pt, and 1pt = 1px at 72dpi
	w, h, err := doc.PageSizePixels(ctx, 0, 72)
	if err != nil {
		t.Fatalf("PageSizePixels: %v", err)
	}
	if w != 420 || h != 595 {
		t.Fatalf("PageSizePixels = %dx%d, want 420x595", w, h)
	}

	text, err := doc.ExtractPageText(ctx, 0)
	if err != nil {
		t.Fatalf("ExtractPageText: %v", err)
	}
	if !strings.Contains(text, "the quick brown fox jumps over the lazy dog") {
		t.Fatalf("ExtractPageText lost the chapter text: %q", text)
	}
}

// TestConvertDocumentToPdf_FailsOnUnrecognizedFile checks the failure contract: the error names the input
// and no output file is left behind.
func TestConvertDocumentToPdf_FailsOnUnrecognizedFile(t *testing.T) {
	ctx, err := NewMuContext()
	if err != nil {
		t.Fatalf("NewMuContext: %v", err)
	}
	defer ctx.Close()

	in := filepath.Join(t.TempDir(), "garbage.bin")
	if err := os.WriteFile(in, []byte("not an epub"), 0644); err != nil {
		t.Fatalf("write garbage: %v", err)
	}

	out := filepath.Join(t.TempDir(), "book.pdf")
	if err := ctx.ConvertDocumentToPdf(in, out); err == nil {
		t.Fatal("expected ConvertDocumentToPdf to fail on an unrecognized file, got nil error")
	} else if !strings.Contains(err.Error(), in) {
		t.Errorf("error must name the input path, got: %v", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("failed conversion must not produce an output file, stat: %v", statErr)
	}
}
