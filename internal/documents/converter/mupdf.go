package converter

import (
	"context"
	"os"

	"github.com/wgomg/edub-kushim/internal/documents/subcommand"
	"github.com/wgomg/edub-kushim/internal/log"

	_mime "github.com/wgomg/edub-kushim/internal/documents/mime"
)

// MuPDF converts EPUB files to PDFs through the linked MuPDF C library in a forked internal-epub-convert
// subprocess.
type MuPDF struct {
	logger *log.Logger
}

// NewMuPDF builds the engine; it resolves no external binary and cannot fail.
func NewMuPDF(logger *log.Logger) *MuPDF {
	return &MuPDF{logger: logger}
}

// CanHandle reports EPUB content types.
func (m *MuPDF) CanHandle(mimeType string) bool {
	return _mime.IsEPUB(mimeType)
}

// Name identifies the engine.
func (m *MuPDF) Name() string {
	return "mupdf"
}

// Convert runs the conversion in a child process and returns the produced PDF's path under the system
// temp directory.
func (m *MuPDF) Convert(ctx context.Context, path string, mimeType string) (*string, error) {
	m.logger.Debug("", "mupdf: converting %s (PID=%d)", path, os.Getpid())

	outputPath, err := subcommand.Run(ctx, "internal-epub-convert", "mupdf_epub", path)
	if err != nil {
		return nil, err
	}

	m.logger.Debug("", "mupdf converted %s -> %s", path, *outputPath)
	return outputPath, nil
}
