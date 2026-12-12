//go:build cgo

package thumbnail

import (
	"bytes"
	"fmt"
	"image"
	_ "image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// minimalPDF builds a syntactically valid single-page PDF with the given MediaBox dimensions in points,
// an empty content stream and xref byte offsets computed from the buffer length, following the fixture
// pattern of internal/cgo/mupdf_wrapper_test.go
func minimalPDF(t *testing.T, width, height int) []byte {
	t.Helper()

	var buf bytes.Buffer
	offsets := make([]int, 5)

	buf.WriteString("%PDF-1.4\n")

	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Contents 4 0 R /Resources << >> >>", width, height),
		"<< /Length 0 >>\nstream\nendstream",
	}

	for i, body := range objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}

	xrefOffset := buf.Len()
	buf.WriteString("xref\n0 5\n")
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= 4; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	buf.WriteString("trailer\n<< /Size 5 /Root 1 0 R >>\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF", xrefOffset)

	return buf.Bytes()
}

func writeTestPDF(t *testing.T, data []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "input.pdf")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write input pdf: %v", err)
	}
	return path
}

func thumbnailDimensions(t *testing.T, path string) (int, int) {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open thumbnail: %v", err)
	}
	defer f.Close()

	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatalf("decode thumbnail: %v", err)
	}
	return cfg.Width, cfg.Height
}

func TestRunStandalone_RendersOversizedFirstPage(t *testing.T) {
	// 9624x14400pt is the real failing sample's first page: 138.6MP of pixels at 72 DPI, over the 100MP
	// render cap that unclamped RenderPage trips, so the probe must land on a fitting DPI
	input := writeTestPDF(t, minimalPDF(t, 9624, 14400))
	out := filepath.Join(t.TempDir(), "thumb.jpg")

	if err := RunStandalone(input, out, 72, 400, 80); err != nil {
		t.Fatalf("RunStandalone: %v", err)
	}
	if w, h := thumbnailDimensions(t, out); w != 400 || h != 533 {
		t.Fatalf("thumbnail = %dx%d, want 400x533", w, h)
	}
}

func TestRunStandalone_NormalPageRendersAtConfiguredDPI(t *testing.T) {
	// a page fitting the cap at the configured DPI renders at exactly that DPI, the unchanged path
	input := writeTestPDF(t, minimalPDF(t, 612, 792))
	out := filepath.Join(t.TempDir(), "thumb.jpg")

	if err := RunStandalone(input, out, 72, 400, 80); err != nil {
		t.Fatalf("RunStandalone: %v", err)
	}
	if w, h := thumbnailDimensions(t, out); w != 400 || h != 533 {
		t.Fatalf("thumbnail = %dx%d, want 400x533", w, h)
	}
}

func TestRunStandalone_UnmeasurablePageFails(t *testing.T) {
	// 800000x800000pt stays over the 100MP cap even at the DPI-1 floor, so every halved probe fails and
	// the run errors out without leaving an output file
	input := writeTestPDF(t, minimalPDF(t, 800000, 800000))
	out := filepath.Join(t.TempDir(), "thumb.jpg")

	err := RunStandalone(input, out, 72, 400, 80)
	if err == nil {
		t.Fatal("expected RunStandalone to fail on a page unmeasurable even at the DPI-1 floor, got nil error")
	}
	if !strings.Contains(err.Error(), "render page 0") {
		t.Fatalf("error lost the render page 0 wrap: %v", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("failed run must not produce an output file, stat: %v", statErr)
	}
}
