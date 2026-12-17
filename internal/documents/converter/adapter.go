// Package converter turns documents into PDFs: office documents through LibreOffice headless and EPUB files
// through the built-in MuPDF library.
package converter

import (
	"context"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/log"
)

// DocumentConverter turns a document into a PDF.
type DocumentConverter interface {
	// Convert converts the document at path to PDF and returns the temp
	// path of the converted file; the original is untouched. The path must
	// be absolute.
	Convert(ctx context.Context, path string, mimeType string) (*string, error)
	// CanHandle reports whether the engine accepts the content type.
	CanHandle(mimeType string) bool
	// Name identifies the engine.
	Name() string
}

// NewDocumentConverter builds the office-document converter; LibreOffice is its only engine today.
func NewDocumentConverter(logger *log.Logger, cfg config.ToolConfig, binary string) (DocumentConverter, error) {
	return NewLibreOffice(logger, cfg, binary)
}
