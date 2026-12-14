//go:build cgo

package ocr

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/documents/pdfoptimizer"
	"github.com/wgomg/edub-kushim/internal/log"

	_mime "github.com/wgomg/edub-kushim/internal/documents/mime"
)

// Gosseract implements OCR using Tesseract (gosseract) with MuPDF for page
// rendering via the custom CGo wrapper (mupdf_wrapper.go). Process forks
// this same binary as "kushim internal-ocr", so page-level parallelism
// lives in a child process and the parent stays responsive.
type Gosseract struct {
	logger     *log.Logger
	config     config.ToolConfig
	optimizer  pdfoptimizer.PdfOptimizer
	ocrWorkers int

	languages []string
	dataDir   string
}

// NewGosseract wires the engine: the optimizer renders pages, the
// tessdata directory is self-healed on first Process, and an empty
// language list defaults to English.
func NewGosseract(logger *log.Logger, cfg config.ToolConfig, optimizerCmd string, languages []string, dataDir string, ocrWorkers int) (*Gosseract, error) {
	optCfg := config.ToolConfig{Command: optimizerCmd, Timeout: cfg.Timeout}
	optimizer, err := pdfoptimizer.NewPdfOptimizer(logger, optCfg)
	if err != nil {
		return nil, fmt.Errorf("create optimizer: %w", err)
	}

	if len(languages) == 0 {
		languages = []string{"eng"}
	}

	return &Gosseract{logger: logger, config: cfg, optimizer: optimizer, languages: languages, dataDir: dataDir, ocrWorkers: ocrWorkers}, nil
}

// Process forks the internal-ocr verb over the document and returns the searchable PDF's temp path. PDFs
// only; the internal-ocr verb accepts images directly. languages narrows the run to the detected set and
// nil or empty uses the configured list; the tessdata setup always ensures the configured superset, so a
// fallback run still finds every pack. The engine rasterizes every page and rebuilds the text layer, so
// both modes behave as force.
func (o *Gosseract) Process(ctx context.Context, docId, path string, _ Mode, languages []string) (*string, error) {
	if err := EnsureLanguages(o.logger, o.dataDir, o.languages); err != nil {
		return nil, fmt.Errorf("tessdata setup: %w", err)
	}

	outPath := filepath.Join(os.TempDir(), "ocr_"+uuid.New().String()+".pdf")

	langStr := LangString(effectiveLanguages(o.languages, languages))
	cmd := exec.CommandContext(ctx, os.Args[0], "internal-ocr",
		"--input", path,
		"--output", outPath,
		"--languages", langStr,
		"--datadir", o.dataDir,
		"--ocr-workers", strconv.Itoa(o.ocrWorkers),
	)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	// Parallelism comes from the page-worker pool, not intra-Tesseract OpenMP threads; the malloc settings
	// cap glibc arenas and force the large tile buffers onto mmap so they return to the OS on free
	cmd.Env = append(os.Environ(),
		"OMP_THREAD_LIMIT=1",
		"MALLOC_ARENA_MAX=4",
		"MALLOC_MMAP_THRESHOLD_=1048576",
	)

	if err := cmd.Start(); err != nil {
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("start OCR subprocess: %w", err)
	}

	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			o.logger.Info(docId, "%s", scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			o.logger.Warn(docId, "read OCR subprocess stdout: %v", err)
		}
	}()

	if err := cmd.Wait(); err != nil {
		_, isExit := err.(*exec.ExitError)
		_, outExists := os.Stat(outPath)
		if isExit && outExists == nil && isNonFatalStderr(stderr.String()) {
			o.logger.Warn(docId, "OCR subprocess had non-fatal errors: %v (stderr: %s)", err, stderr.String())
		} else {
			_ = os.Remove(outPath)
			return nil, fmt.Errorf("gosseract OCR: %w (stderr: %s)", err, stderr.String())
		}
	}

	if _, err := os.Stat(outPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("OCR did not create output file")
	}

	o.logger.Info(docId, "created searchable PDF: %s", outPath)

	optResult, err := o.optimizer.Optimize(ctx, docId, outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("optimize OCR output: %w", err)
	}
	_ = os.Remove(outPath)
	o.logger.Debug(docId, "optimized OCR output: %s -> %s", outPath, *optResult)
	return optResult, nil
}

// CanHandle reports PDF content types.
func (o *Gosseract) CanHandle(mimeType string) bool {
	return _mime.IsPDF(mimeType)
}

// Name identifies the engine.
func (o *Gosseract) Name() string {
	return config.OCR.Gosseract
}

func isNonFatalStderr(stderr string) bool {
	patterns := []string{
		"pixReadMemTiff: function not present",
		"font pixa not made",
		"bmfCreate",
	}
	lower := strings.ToLower(stderr)
	for _, p := range patterns {
		if strings.Contains(lower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

func init() {
	newGosseract = func(logger *log.Logger, cfg config.ToolConfig, optimizerCmd string, languages []string, dataDir string, ocrWorkers int) (OCR, error) {
		return NewGosseract(logger, cfg, optimizerCmd, languages, dataDir, ocrWorkers)
	}
}
