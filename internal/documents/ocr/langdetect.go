package ocr

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/gabriel-vasile/mimetype"

	"github.com/wgomg/edub-kushim/internal/config"
	_mime "github.com/wgomg/edub-kushim/internal/documents/mime"
	"github.com/wgomg/edub-kushim/internal/log"

	_ "golang.org/x/image/tiff"
)

// PageImage is one page sample handed to the vision model: the wire media type and the raw encoded bytes.
type PageImage struct {
	// MediaType is the image's wire media type (image/jpeg, image/png).
	MediaType string
	// Data holds the encoded image bytes.
	Data []byte
}

// VisionClassifier sends page images with a text prompt to a vision-capable model and returns the reply
// text. The pre-OCR language detection consumes this seam; the runner injects the LLM adapter, keeping
// this package free of the analyzer dependency.
type VisionClassifier interface {
	// CompleteWithImages sends the prompts plus the images and returns the reply text. At least one image
	// is required and maxOutputTokens must be positive.
	CompleteWithImages(ctx context.Context, system, user string, images []PageImage, maxOutputTokens int) (string, error)
}

const (
	// languageDetectionMaxOutputTokens bounds the vision reply: a short comma-separated code list.
	languageDetectionMaxOutputTokens = 64

	languageDetectionSystemPrompt = "You identify the written language of document page images. " +
		"Reply with only a comma-separated list of three-letter ISO 639-2/T language codes " +
		"(Tesseract codes, e.g. eng, spa, deu), most frequent first. " +
		"Reply und when no written language can be determined."
	languageDetectionUserPrompt = "Which written languages appear in these pages?"
)

// LanguageDetector identifies a document's written languages before OCR by sending a few sampled body
// pages to a vision-capable model. PDF samples render through the internal-ocr child process (the ADR-0006
// isolation); a detected language outside the configured list is downloaded (gosseract engine) and persisted
// before use, and a failed or empty result leaves the caller on the full configured list.
type LanguageDetector struct {
	logger     *log.Logger
	config     *config.Config
	classifier VisionClassifier
}

// NewLanguageDetector builds the detector; it performs no vision-capability check here — the gate runs per
// call inside the classifier.
func NewLanguageDetector(logger *log.Logger, cfg *config.Config, classifier VisionClassifier) *LanguageDetector {
	return &LanguageDetector{logger: logger, config: cfg, classifier: classifier}
}

// SamplePageImages collects the page images the detection reads: the single image input itself, or the
// rendered body pages of a PDF. Rendering runs in the internal-ocr child process (ADR-0006), so this is
// the expensive half of a detection; a caller retrying ResolveLanguages does not sample again.
func (d *LanguageDetector) SamplePageImages(ctx context.Context, path string) ([]PageImage, error) {
	mtype, err := mimetype.DetectFile(path)
	if err != nil {
		return nil, fmt.Errorf("detect file type: %w", err)
	}

	if _mime.IsImage(mtype.String()) {
		page, err := imagePage(path, mtype.String())
		if err != nil {
			return nil, err
		}
		return []PageImage{page}, nil
	}

	numPages := CountPages(path)
	if numPages == 0 {
		return nil, fmt.Errorf("count pages: %s has no readable pages", path)
	}
	return renderSamplePages(ctx, path, samplePageIndices(numPages))
}

// ResolveLanguages sends the sampled pages to the vision model, parses the reply into Tesseract language
// codes, downloads and persists any code not yet configured (gosseract engine), and returns the set the
// OCR run should narrow to; empty when no usable language was found. Everything it changes is idempotent,
// so the whole call is safe to retry.
func (d *LanguageDetector) ResolveLanguages(ctx context.Context, documentID string, images []PageImage) ([]string, error) {
	if d.classifier == nil {
		return nil, fmt.Errorf("vision classifier not configured")
	}

	reply, err := d.classifier.CompleteWithImages(ctx, languageDetectionSystemPrompt,
		languageDetectionUserPrompt, images, languageDetectionMaxOutputTokens)
	if err != nil {
		return nil, fmt.Errorf("vision language detection: %w", err)
	}

	return d.keepLanguages(ctx, documentID, parseLanguageCodes(reply)), nil
}

// samplePageIndices picks the body pages the detection reads: the pages strictly between the first and
// the last, at roughly the quarter, middle and three-quarter positions of that span, deduplicated for
// short documents. Documents with two pages or fewer have no body and use every page.
func samplePageIndices(numPages int) []int {
	if numPages <= 2 {
		indices := make([]int, numPages)
		for i := range indices {
			indices[i] = i
		}
		return indices
	}

	distance := numPages - 3
	indices := make([]int, 0, 3)
	for k := 1; k <= 3; k++ {
		idx := 1 + int(math.Round(float64(distance*k)/4))
		if len(indices) > 0 && indices[len(indices)-1] == idx {
			continue
		}
		indices = append(indices, idx)
	}
	return indices
}

// parseLanguageCodes extracts the three-letter codes from the vision reply: lowercase letter runs, dropping
// und and duplicates, order preserved.
func parseLanguageCodes(reply string) []string {
	codes := make([]string, 0, 3)
	seen := make(map[string]struct{}, 3)
	for _, field := range strings.FieldsFunc(strings.ToLower(reply), func(r rune) bool {
		return r < 'a' || r > 'z'
	}) {
		if len(field) != 3 || field == "und" {
			continue
		}
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		codes = append(codes, field)
	}
	return codes
}

// keepLanguages validates the parsed codes against the configured list: a configured code passes straight
// through, a new one is downloaded first on the gosseract engine and persisted with the others, and it is
// dropped when the download or the save fails.
func (d *LanguageDetector) keepLanguages(ctx context.Context, documentID string, codes []string) []string {
	kept := make([]string, 0, len(codes))
	for _, code := range codes {
		if slices.Contains(d.config.Consumer.OCR.Languages, code) {
			kept = append(kept, code)
			continue
		}

		if d.config.Consumer.OCR.Engine == config.OCR.Gosseract {
			if err := config.DownloadTessdataLanguage(ctx, d.config, code); err != nil {
				d.logger.Warn(documentID, "language detection: tessdata download for %q failed: %v", code, err)
				continue
			}
		}

		added, err := config.AddOCRLanguage(d.config, code)
		if err != nil {
			d.logger.Error(documentID, "language detection: persist %q failed: %v", code, err)
			continue
		}
		if added {
			d.logger.Info(documentID, "language detection: added %q to consumer.ocr.languages", code)
		}
		kept = append(kept, code)
	}
	return kept
}

// samplePageFile names one rendered sample page file; the render child writes it and the detector reads
// it back.
func samplePageFile(dir string, page int) string {
	return filepath.Join(dir, fmt.Sprintf("page-%d.jpg", page))
}

// renderSamplePages forks the internal-ocr render mode and reads back one JPEG per page, so page rendering
// for the detection stays out of the consuming process.
func renderSamplePages(ctx context.Context, path string, pages []int) ([]PageImage, error) {
	dir, err := os.MkdirTemp("", "ocr-langdetect-")
	if err != nil {
		return nil, fmt.Errorf("create sample dir: %w", err)
	}
	defer os.RemoveAll(dir)

	csv := make([]string, len(pages))
	for i, page := range pages {
		csv[i] = strconv.Itoa(page)
	}

	cmd := exec.CommandContext(ctx, os.Args[0], "internal-ocr",
		"--input", path,
		"--render-pages", strings.Join(csv, ","),
		"--output-dir", dir,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("render sample pages: %w (stderr: %s)", err, stderr.String())
	}

	images := make([]PageImage, 0, len(pages))
	for _, page := range pages {
		data, err := os.ReadFile(samplePageFile(dir, page))
		if err != nil {
			return nil, fmt.Errorf("read page %d sample: %w", page, err)
		}
		images = append(images, PageImage{MediaType: _mime.JPEG, Data: data})
	}
	return images, nil
}

// imagePage turns a standalone image input into one page sample: a JPEG or PNG file passes through as-is,
// anything else is decoded and re-encoded as JPEG.
func imagePage(path, mimeType string) (PageImage, error) {
	if mimeType == _mime.JPEG || mimeType == _mime.PNG {
		data, err := os.ReadFile(path)
		if err != nil {
			return PageImage{}, fmt.Errorf("read image: %w", err)
		}
		return PageImage{MediaType: mimeType, Data: data}, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return PageImage{}, fmt.Errorf("open image: %w", err)
	}
	img, _, err := image.Decode(f)
	_ = f.Close()
	if err != nil {
		return PageImage{}, fmt.Errorf("decode image: %w", err)
	}
	data, err := encodeJPEG(img, 80)
	if err != nil {
		return PageImage{}, fmt.Errorf("JPEG encode image: %w", err)
	}
	return PageImage{MediaType: _mime.JPEG, Data: data}, nil
}

// encodeJPEG encodes img as a JPEG at the given quality. It lives in this file rather than in the CGo-gated
// standalone pipeline because this package compiles into the CGo-less binary too, and the OCR overlay
// shares the helper from the CGo build.
func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
