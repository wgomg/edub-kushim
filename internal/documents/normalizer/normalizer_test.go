//go:build cgo

package normalizer

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/wgomg/edub-kushim/internal/cgo"
	"github.com/wgomg/edub-kushim/internal/testutil"
)

func writeTwoPagePDF(t *testing.T, firstWidth, firstHeight, secondWidth, secondHeight, firstRotation int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(path, testutil.TwoPagePDF(t, firstWidth, firstHeight, secondWidth, secondHeight, firstRotation), 0644); err != nil {
		t.Fatalf("write two-page pdf: %v", err)
	}
	return path
}

func TestDetect_OversizedFirstPage(t *testing.T) {
	path := writeTwoPagePDF(t, 9624, 14400, 432, 648, 0)

	target, err := detect(context.Background(), path)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if target == nil {
		t.Fatal("expected a target for a 9624x14400 first page over 432x648 rest, got nil")
	}
	if target.W != 432 || target.H != 648 {
		t.Fatalf("target = %vx%v, want 432x648", target.W, target.H)
	}
}

func TestDetect_UniformDocumentNeedsNoNormalization(t *testing.T) {
	path := writeTwoPagePDF(t, 432, 648, 432, 648, 0)

	target, err := detect(context.Background(), path)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if target != nil {
		t.Fatalf("uniform document must not normalize, got target %vx%v", target.W, target.H)
	}
}

func TestDetect_SinglePageHasNoPrevailingSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "single.pdf")
	testutil.CreateTestPDF(t, path, "only page")

	target, err := detect(context.Background(), path)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if target != nil {
		t.Fatalf("single-page document must not normalize, got target %vx%v", target.W, target.H)
	}
}

func TestRunStandalone_RescalesFirstPage(t *testing.T) {
	in := writeTwoPagePDF(t, 9624, 14400, 432, 648, 0)
	out := filepath.Join(t.TempDir(), "rescaled.pdf")

	if err := RunStandalone(in, out, 432, 648); err != nil {
		t.Fatalf("RunStandalone: %v", err)
	}
	if _, err := os.Stat(out); os.IsNotExist(err) {
		t.Fatal("RunStandalone wrote no output file")
	}

	mupdfCtx, err := cgo.NewMuContext()
	if err != nil {
		t.Fatalf("NewMuContext: %v", err)
	}
	defer mupdfCtx.Close()

	doc, err := mupdfCtx.OpenMuDocument(out)
	if err != nil {
		t.Fatalf("open rescaled output: %v", err)
	}
	defer doc.Close(mupdfCtx)

	if n := doc.NumPages(mupdfCtx); n != 2 {
		t.Fatalf("rescaled output has %d pages, want 2", n)
	}
	w, h, _, _, err := doc.PageBounds(mupdfCtx, 0)
	if err != nil {
		t.Fatalf("page 0 bounds: %v", err)
	}
	if math.Abs(w-432) > 0.01 || math.Abs(h-648) > 0.01 {
		t.Fatalf("rescaled page 0 = %vx%v, want the 432x648 target box", w, h)
	}
	w, h, _, _, err = doc.PageBounds(mupdfCtx, 1)
	if err != nil {
		t.Fatalf("page 1 bounds: %v", err)
	}
	if math.Abs(w-432) > 0.01 || math.Abs(h-648) > 0.01 {
		t.Fatalf("page 1 changed by the rescale: %vx%v, want 432x648", w, h)
	}
}

func TestRunStandalone_SkipsRotatedFirstPage(t *testing.T) {
	in := writeTwoPagePDF(t, 9624, 14400, 432, 648, 90)
	out := filepath.Join(t.TempDir(), "rescaled.pdf")

	if err := RunStandalone(in, out, 432, 648); err != nil {
		t.Fatalf("a rotated first page must pass through with no error, got %v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("a skipped page must not produce an output file")
	}
}
