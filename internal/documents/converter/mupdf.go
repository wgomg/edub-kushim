package converter

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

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
	tmpDir := os.TempDir()
	ogName := filepath.Base(path)
	outputName := fmt.Sprintf(
		"mupdf_epub_%s_%d.pdf",
		strings.TrimSuffix(ogName, filepath.Ext(ogName)),
		time.Now().Unix(),
	)
	outputPath := filepath.Join(tmpDir, outputName)

	m.logger.Debug("", "mupdf: converting %s -> %s (PID=%d)", path, outputPath, os.Getpid())

	cmd := exec.CommandContext(ctx, os.Args[0], "internal-epub-convert", "--input", path, "--output", outputPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(outputPath)
		return nil, fmt.Errorf("mupdf epub convert: %w (stderr: %s)", err, stderr.String())
	}

	if _, err := os.Stat(outputPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("mupdf did not create output file")
	}

	m.logger.Debug("", "mupdf converted %s -> %s", path, outputPath)
	return &outputPath, nil
}
