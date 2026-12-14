// Package ocr turns scanned or empty-text documents into searchable PDFs.
// The gosseract engine renders pages through MuPDF, recognizes word boxes
// with Tesseract, and writes an invisible-text overlay so the result stays
// a searchable PDF; the ocrmypdf engine wraps the external tool. The
// gosseract constructor is wired in through init when CGo is available,
// so CGO_ENABLED=0 builds still compile.
package ocr

import (
	"context"
	"fmt"

	"github.com/wgomg/edub-kushim/internal/cgo"
	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/log"
)

// Mode selects how an engine treats pages that already carry a text layer.
type Mode int

const (
	// ModeMissingText OCRs only the pages without text and passes the rest through unchanged; it suits scans and
	// mixed documents whose layers are missing rather than broken.
	ModeMissingText Mode = iota
	// ModeForce discards the existing text layer and rebuilds it from the rendered pages; it suits layers whose
	// glyph mapping is unusable and rasterizes born-digital content.
	ModeForce
)

// OCR is the optical-character-recognition seam: Process runs one
// document through the engine and returns the searchable PDF's path when
// one was produced.
type OCR interface {
	// Process recognizes the document at path and returns the searchable PDF's path; nil when nothing was
	// recognized. mode selects how pages that already carry text are treated. languages narrows the run to
	// the given Tesseract codes; nil or empty uses the engine's configured list. Every code in languages
	// must be loadable by the engine — gosseract needs the traineddata file present in its tessdata dir,
	// ocrmypdf a system-installed pack; the engines never fetch a per-call set.
	Process(ctx context.Context, docId, path string, mode Mode, languages []string) (*string, error)
	// CanHandle reports whether the engine accepts the content type.
	CanHandle(mimeType string) bool
	// Name identifies the engine.
	Name() string
}

// newGosseract is overridden by gosseract.go via init() when CGo is
// available. The default returns an error.
var newGosseract = func(logger *log.Logger, cfg config.ToolConfig, optimizerCmd string, languages []string, dataDir string, ocrWorkers int) (OCR, error) {
	return nil, fmt.Errorf("gosseract OCR requires CGo — rebuild with CGO_ENABLED=1 and install the Tesseract dev headers")
}

// NewOCR builds the configured engine; the gosseract engine requires a
// CGo build and its optimizer command for rendering pages.
func NewOCR(logger *log.Logger, cfg config.ToolConfig, pdfOptimizerCmd string, languages []string, dataDir string, ocrWorkers int) (OCR, error) {
	switch cfg.Command {
	case config.OCR.OcrMyPdf:
		return NewOcrMyPdf(logger, cfg, languages)
	case config.OCR.Gosseract:
		return newGosseract(logger, cfg, pdfOptimizerCmd, languages, dataDir, ocrWorkers)
	default:
		return newGosseract(logger, cfg, pdfOptimizerCmd, languages, dataDir, ocrWorkers)
	}
}

// CountPages reports a PDF's page count through a thin in-process MuPDF call; it returns zero when the
// document cannot be opened. Rendering itself stays in the forked children (ADR-0006), so this is safe to
// call from a consuming process; in a CGo-less build the underlying call fails and the count is zero.
func CountPages(path string) int {
	mupdfCtx, err := cgo.NewMuContext()
	if err != nil {
		return 0
	}
	defer mupdfCtx.Close()

	doc, err := mupdfCtx.OpenMuDocument(path)
	if err != nil {
		return 0
	}
	defer doc.Close(mupdfCtx)

	return doc.NumPages(mupdfCtx)
}
