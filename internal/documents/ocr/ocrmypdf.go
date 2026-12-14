package ocr

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/log"

	_mime "github.com/wgomg/edub-kushim/internal/documents/mime"
)

// OcrMyPdf wraps the external ocrmypdf binary.
type OcrMyPdf struct {
	logger    *log.Logger
	config    config.ToolConfig
	languages []string
}

// NewOcrMyPdf verifies the binary is on PATH, erroring with install
// hints when it is not; an empty language list defaults to English.
func NewOcrMyPdf(logger *log.Logger, cfg config.ToolConfig, languages []string) (*OcrMyPdf, error) {
	if _, err := exec.LookPath(cfg.Command); err != nil {
		return nil, fmt.Errorf("%s not found in PATH: %w\nInstall it (e.g. 'sudo apt install ocrmypdf' or 'brew install ocrmypdf') or switch to the built-in 'gosseract' engine", cfg.Command, err)
	}

	if len(languages) == 0 {
		languages = []string{"eng"}
	}

	return &OcrMyPdf{logger: logger, config: cfg, languages: languages}, nil
}

// Process shells out to ocrmypdf and returns the searchable PDF's temp path. mode maps to the page-mode flag:
// --skip-text leaves pages that already carry text untouched, --force-ocr discards the existing layer and
// re-OCRs every page. languages narrows the run to the detected set and nil or empty uses the configured
// list. The path must be absolute.
func (o *OcrMyPdf) Process(ctx context.Context, docId, path string, mode Mode, languages []string) (*string, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s: input path must be absolute, got %q", o.Name(), path)
	}

	langs := effectiveLanguages(o.languages, languages)

	tmpDir := os.TempDir()
	ogName := filepath.Base(path)
	outputName := fmt.Sprintf(
		"ocr_%s_%d.pdf",
		strings.TrimSuffix(ogName, filepath.Ext(ogName)),
		time.Now().Unix(),
	)
	outputPath := filepath.Join(tmpDir, outputName)

	pageMode := "--skip-text"
	if mode == ModeForce {
		pageMode = "--force-ocr"
	}

	args := []string{
		"--language", strings.Join(langs, "+"),
		"--output-type", "pdfa-2",
		"--optimize", "2",
		"--rotate-pages",
		"--deskew",
		"--clean",
		"--pdfa-image-compression", "jpeg",
		"--jpeg-quality", "85",
		"--png-quality", "85",
		"--oversample", "150",
		pageMode,
		path,
		outputPath,
	}

	cmd := exec.CommandContext(ctx, o.config.Command, args...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if _, statErr := os.Stat(outputPath); statErr == nil {
			_ = os.Remove(outputPath)
		}
		stderrStr := stderr.String()
		hint := ""
		if strings.Contains(stderrStr, "read_params_file") || strings.Contains(stderrStr, "couldn't load languages") || strings.Contains(stderrStr, "Can't open") {
			hint = fmt.Sprintf("ensure the tesseract language packs are installed for %v (e.g. 'sudo apt install tesseract-ocr-eng')", langs)
		} else if strings.Contains(stderrStr, "unpaper") || strings.Contains(stderrStr, "--clean") {
			hint = "install unpaper (e.g. 'sudo apt install unpaper') or disable the --clean option"
		} else if strings.Contains(stderrStr, "pngquant") || strings.Contains(stderrStr, "optipng") || strings.Contains(stderrStr, "jbig2") || strings.Contains(stderrStr, "--optimize") {
			hint = "install pngquant (e.g. 'sudo apt install pngquant') for image optimization, or ocrmypdf will skip it"
		} else if strings.Contains(stderrStr, "tesseract") && strings.Contains(stderrStr, "not found") {
			hint = "install tesseract (e.g. 'sudo apt install tesseract-ocr')"
		} else if strings.Contains(stderrStr, "already has text") || strings.Contains(stderrStr, "prior OCR found") || strings.Contains(stderrStr, "already contains text") {
			hint = fmt.Sprintf("the input already carries a text layer ocrmypdf refused to touch; it was invoked with %s", pageMode)
		}
		if hint != "" {
			return nil, fmt.Errorf("%s failed: %w, stderr: %s\n... %s", o.Name(), err, stderrStr, hint)
		}
		return nil, fmt.Errorf("%s failed: %w, stderr: %s", o.Name(), err, stderrStr)
	}

	if _, err := os.Stat(outputPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("%s did not create output file", o.Name())
	}

	o.logger.Debug(docId, "%s processed %s -> %s", o.Name(), path, outputPath)
	return &outputPath, nil
}

// CanHandle reports PDF content types.
func (o *OcrMyPdf) CanHandle(mimeType string) bool {
	return _mime.IsPDF(mimeType)
}

// Name identifies the engine.
func (o *OcrMyPdf) Name() string {
	return config.OCR.OcrMyPdf
}
