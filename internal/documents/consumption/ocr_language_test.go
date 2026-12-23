package consumption

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/documents/ocr"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/tools"
)

// languageRunner records the language set each stage received and fakes OCR plus extraction.
type languageRunner struct {
	detectErr   error
	detectLangs []string
	detectCalls int
	ocrLangs    []string
}

func (r *languageRunner) ExtractText(ctx context.Context, path string, mimeType string) (*tools.TextExtractionResult, error) {
	text := "recognized text after OCR"
	return &tools.TextExtractionResult{Text: &text}, nil
}

func (r *languageRunner) DetectLanguages(ctx context.Context, documentID, path string) ([]string, error) {
	r.detectCalls++
	return r.detectLangs, r.detectErr
}

func (r *languageRunner) OCR(ctx context.Context, docId, path string, mode ocr.Mode, languages []string) (*tools.OCRResult, error) {
	r.ocrLangs = languages
	p := filepath.Join(os.TempDir(), "ocr-language-test.pdf")
	if err := os.WriteFile(p, testutil.MinimalTextPDF("ocr result"), 0644); err != nil {
		return nil, err
	}
	return &tools.OCRResult{Success: true, TmpPath: &p}, nil
}

func (r *languageRunner) OptimizePdf(ctx context.Context, docId, path string) (*tools.PdfOptimizationResult, error) {
	return nil, errors.New("not expected in these tests")
}

func (r *languageRunner) ConvertToPdf(ctx context.Context, path string, mimeType string) (*string, error) {
	return nil, errors.New("not expected in these tests")
}

func (r *languageRunner) NormalizePdf(ctx context.Context, documentID, path string) (*string, error) {
	return nil, nil
}

func newLanguageTestConsumer(cfg *config.Config, runner *languageRunner) *Consumer {
	return &Consumer{
		config: cfg,
		logger: log.NewDiscardLogger(),
		runner: runner,
	}
}

func runOcrStage(t *testing.T, c *Consumer, file File) File {
	t.Helper()
	file.PageCount = 3
	file, err := c.ocrAndReextract(context.Background(), file, "doc-1", "",
		log.ReadMemSnapshot(), log.ReadMemSnapshot(), task.NoopProgress, ocr.ModeMissingText)
	if err != nil {
		t.Fatalf("ocrAndReextract: %v", err)
	}
	return file
}

func TestOcrAndReextractPassesDetectedLanguagesToOcr(t *testing.T) {
	cfg, cleanup := testutil.NewTestConfig(t)
	defer cleanup()

	pdfPath := filepath.Join(cfg.Storage.ConsumptionDir, "doc.pdf")
	testutil.CreateTestPDF(t, pdfPath, "no text layer")
	file, err := FileFromPath(pdfPath)
	if err != nil {
		t.Fatal(err)
	}
	runner := &languageRunner{detectLangs: []string{"spa", "deu"}}

	got := runOcrStage(t, newLanguageTestConsumer(cfg, runner), file)

	if runner.detectCalls != 1 {
		t.Fatalf("detection ran %d times, want 1", runner.detectCalls)
	}
	if len(runner.ocrLangs) != 2 || runner.ocrLangs[0] != "spa" || runner.ocrLangs[1] != "deu" {
		t.Fatalf("OCR received %v, want the detected set [spa deu]", runner.ocrLangs)
	}
	if len(got.DetectedLanguages) != 2 || got.DetectedLanguages[0] != "spa" {
		t.Fatalf("file.DetectedLanguages = %v, want [spa deu]", got.DetectedLanguages)
	}
	if got.OCRTmpPath == nil {
		t.Error("expected the OCR output path on the file")
	}
}

func TestOcrAndReextractFallsBackOnDetectionError(t *testing.T) {
	cfg, cleanup := testutil.NewTestConfig(t)
	defer cleanup()

	pdfPath := filepath.Join(cfg.Storage.ConsumptionDir, "doc.pdf")
	testutil.CreateTestPDF(t, pdfPath, "no text layer")
	file, err := FileFromPath(pdfPath)
	if err != nil {
		t.Fatal(err)
	}
	runner := &languageRunner{detectErr: errors.New("vision endpoint down")}

	got := runOcrStage(t, newLanguageTestConsumer(cfg, runner), file)

	if runner.ocrLangs != nil {
		t.Fatalf("OCR received %v, want nil so the full configured list runs", runner.ocrLangs)
	}
	if got.DetectedLanguages != nil {
		t.Fatalf("file.DetectedLanguages = %v, want nil after a failed detection", got.DetectedLanguages)
	}
}

func TestOcrAndReextractReusesPreviouslyDetectedLanguages(t *testing.T) {
	cfg, cleanup := testutil.NewTestConfig(t)
	defer cleanup()

	runner := &languageRunner{}
	pdfPath := filepath.Join(cfg.Storage.ConsumptionDir, "doc.pdf")
	testutil.CreateTestPDF(t, pdfPath, "no text layer")
	file, err := FileFromPath(pdfPath)
	if err != nil {
		t.Fatal(err)
	}
	file.DetectedLanguages = []string{"eng", "fra"}

	got := runOcrStage(t, newLanguageTestConsumer(cfg, runner), file)

	if runner.detectCalls != 0 {
		t.Fatalf("detection ran %d times, want 0 when a previous set exists", runner.detectCalls)
	}
	if len(runner.ocrLangs) != 2 || runner.ocrLangs[0] != "eng" || runner.ocrLangs[1] != "fra" {
		t.Fatalf("OCR received %v, want the stored set [eng fra]", runner.ocrLangs)
	}
	if len(got.DetectedLanguages) != 2 || got.DetectedLanguages[0] != "eng" {
		t.Fatalf("file.DetectedLanguages = %v, want [eng fra]", got.DetectedLanguages)
	}
}
