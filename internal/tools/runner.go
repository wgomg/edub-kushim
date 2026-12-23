// Package tools is the runner facade over every external capability the pipelines need: text extraction,
// OCR, document conversion, PDF optimization, thumbnails, text reduction, tag matching, content analysis
// and the LLM tag judging endpoints. A Runner is constructed naming the capabilities it will use; the
// runner instantiates their adapters from the configuration, lets each LLM adapter bound its own HTTP
// round trip with the section's timeout, retries failures within the configured retry budget, and for the
// analyzer calls walks the configured fallback chain when an endpoint stays without success. A
// capability that was not requested has a nil adapter and its method fails fast. Construction never
// fails: an adapter whose constructor fails is logged with its cause and left nil, an unknown
// capability name is logged and skipped, and a model-catalog load failure leaves only the analyzer
// adapters unconfigured.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/documents/converter"
	"github.com/wgomg/edub-kushim/internal/documents/normalizer"
	"github.com/wgomg/edub-kushim/internal/documents/ocr"
	"github.com/wgomg/edub-kushim/internal/documents/pdfoptimizer"
	"github.com/wgomg/edub-kushim/internal/documents/textextractor"
	"github.com/wgomg/edub-kushim/internal/documents/thumbnail"
	"github.com/wgomg/edub-kushim/internal/llm"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tools/textreducer"
)

// Runner fronts the external capabilities a pipeline was built with. Construct it with NewRunner or
// NewRunnerWithMatcher naming the tools the pipeline needs; every method checks its own capability was
// requested, applies the tool's configured timeout (the LLM adapters bound their own HTTP round trip
// instead), keeps the role's retry budget around each call, and keeps the caller's context cancellation
// intact. A timeout hit abandons the underlying call, which may still be running; the runner logs that
// fact.
type Runner struct {
	logger            *log.Logger
	config            *config.Config
	textExtractor     textextractor.TextExtractor
	ocr               ocr.OCR
	languageDetector  *ocr.LanguageDetector
	pdfOptimizer      pdfoptimizer.PdfOptimizer
	thumbnailer       thumbnail.Thumbnailer
	documentConverter converter.DocumentConverter
	epubConverter     converter.DocumentConverter
	tagMatcher        matcher.Matcher
	contentAnalyzer   analyzer.Analyzer
	tagAdjudicator    analyzer.TagAdjudicator
	tagLexicalGate    analyzer.TagLexicalGate
	tagQualityJudge   analyzer.TagQualityJudge
	// the models the adjudicator, gate and quality judges were built with, so writers journal the provenance of
	// the judge that actually answered instead of re-reading live config
	tagAdjudicatorModel  string
	tagLexicalGateModel  string
	tagQualityJudgeModel string
	fallbackAnalyzers    []analyzer.Analyzer
	textReducer          textreducer.TextReducer
	reductionCache       *textreducer.ReductionCache
}

// TextExtractionResult carries the extracted text; nil when nothing could be extracted. Garbled marks text
// that looks like a wrong-charset decode and that no reversal could recover, so callers can fall back to OCR
// where the format allows it.
type TextExtractionResult struct {
	Text    *string
	Garbled bool
}

// OCRResult reports a run of OCR over a document: Success when it ran,
// TmpPath pointing at the generated searchable PDF (nil when no OCR was
// needed or it failed), and Confidence, the mean recognition confidence.
type OCRResult struct {
	Success    bool
	TmpPath    *string
	Confidence *float64
}

// PdfOptimizationResult reports an optimization run: Success and TmpPath,
// the rewritten file.
type PdfOptimizationResult struct {
	Success bool
	TmpPath *string
}

// ThumbnailResult reports the first-page thumbnail's success and pixel
// dimensions.
type ThumbnailResult struct {
	Success bool
	Width   int
	Height  int
}

// TextReducerResult is a reduction outcome: the text (reduced or original
// when no reduction was needed), its word and character counts, and the
// target the reduction aimed at.
type TextReducerResult struct {
	Text            string
	WordCount       int
	CharCount       int
	TargetWordCount int
}

// TagMatchResult carries the existing tags matched for a document, each
// with its similarity to the document text.
type TagMatchResult struct {
	Matches []matcher.Candidate
}

// ContentAnalysisResult is the LLM analysis of a document: title, type,
// tags with per-tag detail, people, language, raw provider stats, the
// prompt that produced it, and the pass context carried across the
// multi-pass refinement (never serialized).
type ContentAnalysisResult struct {
	Title       string                  `json:"title"`
	DocType     string                  `json:"type"`
	Tags        []string                `json:"tags"`
	TagDetails  []analyzer.TagDetail    `json:"tag_details,omitempty"`
	People      []analyzer.PeopleResult `json:"people"`
	Language    string                  `json:"language"`
	Stats       *json.RawMessage        `json:"stats"`
	Prompt      string                  `json:"prompt"`
	PassContext *json.RawMessage        `json:"-"`
}

// runWithTimeout runs fn in a goroutine and returns its result,
// or ctx.Err() if the context expires first. This ensures timeout
// detection works for any adapter, regardless of whether it checks
// ctx internally (CommandContext, per-page selects, or none at all).
func runWithTimeout[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, e := fn()
		ch <- result{v, e}
	}()
	select {
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	case r := <-ch:
		return r.val, r.err
	}
}

// NewRunner instantiates the adapters for the named tools from cfg. The names are the capability keys
// below ("textextractor", "ocr", "ocrlangdetect", "converter", "pdfoptimizer", "thumbnail", "textreducer",
// "contentanalyzer", "tagjudge", "tagmatcher"); an unknown name is logged and skipped. "contentanalyzer"
// builds the document analyzer and its fallbacks; "tagjudge" builds the tag adjudicator and the quality
// judge. A requested adapter whose constructor fails is logged with its cause and left nil, so the later
// "not configured" failure traces back to a cause named here. The provider and model catalogs are loaded
// from the config directory; a load failure is logged, leaving the analyzer adapters unconfigured.
func NewRunner(logger *log.Logger, cfg *config.Config, tools []string) *Runner {
	r := &Runner{logger: logger, config: cfg}

	reg, err := llm.NewRegistry(cfg.App.ConfigDir)
	if err != nil {
		logger.Error("", "load model catalogs: %v", err)
	}

	for _, name := range tools {
		switch name {
		case "textextractor":
			toolCfg := config.ToolConfig{
				Command: cfg.Consumer.TextExtractor.Engine,
				Timeout: time.Duration(cfg.Consumer.TextExtractor.Timeout) * time.Second,
			}
			te, teErr := textextractor.NewTextExtractor(logger, toolCfg)
			if teErr != nil {
				logger.Error("", "create text extractor: %v", teErr)
			}
			r.textExtractor = te
		case "ocr":
			toolCfg := config.ToolConfig{
				Command: cfg.Consumer.OCR.Engine,
				Timeout: time.Duration(cfg.Consumer.OCR.Timeout) * time.Second,
			}
			ocrWorkers := cfg.Consumer.OCR.OcrWorkers
			if ocrWorkers <= 0 {
				ocrWorkers = config.LaneCPUShare(cfg)
			}
			o, oErr := ocr.NewOCR(logger, toolCfg, cfg.Consumer.PdfOptimizer.Engine, cfg.Consumer.OCR.Languages, cfg.Consumer.OCR.DataDir, ocrWorkers)
			if oErr != nil {
				logger.Error("", "create ocr: %v", oErr)
			}
			r.ocr = o
		case "ocrlangdetect":
			ld := &cfg.Consumer.OCR.LanguageDetection
			if ld.Enabled {
				va, vaErr := analyzer.NewVisionAnalyzer(logger, config.ToolConfig{Timeout: time.Duration(ld.Timeout) * time.Second}, &ld.Llm, reg)
				if vaErr != nil {
					logger.Error("", "create vision analyzer: %v", vaErr)
				} else {
					r.languageDetector = ocr.NewLanguageDetector(logger, cfg, visionClassifierAdapter{inner: va})
				}
			}
		case "pdfoptimizer":
			toolCfg := config.ToolConfig{
				Command: cfg.Consumer.PdfOptimizer.Engine,
				Timeout: time.Duration(cfg.Consumer.PdfOptimizer.Timeout) * time.Second,
			}
			po, poErr := pdfoptimizer.NewPdfOptimizer(logger, toolCfg)
			if poErr != nil {
				logger.Error("", "create pdf optimizer: %v", poErr)
			}
			r.pdfOptimizer = po
		case "thumbnail":
			toolCfg := config.ToolConfig{
				Command: cfg.Consumer.Thumbnail.Engine,
				Timeout: time.Duration(cfg.Consumer.Thumbnail.Timeout) * time.Second,
			}
			th, thErr := thumbnail.NewThumbnailer(logger, toolCfg, cfg.Consumer.Thumbnail.DPI, cfg.Consumer.Thumbnail.MaxWidth, cfg.Consumer.Thumbnail.Quality)
			if thErr != nil {
				logger.Error("", "create thumbnailer: %v", thErr)
			}
			r.thumbnailer = th
		case "converter":
			r.epubConverter = converter.NewMuPDF(logger)
			if cfg.Consumer.Converter.Enabled {
				dc, dcErr := converter.NewDocumentConverter(
					logger,
					config.ToolConfig{
						Command: cfg.Consumer.Converter.Binary,
						Timeout: time.Duration(cfg.Consumer.Converter.Timeout) * time.Second,
					},
					cfg.Consumer.Converter.Binary,
				)
				if dcErr != nil {
					logger.Error("", "create document converter: %v", dcErr)
				}
				r.documentConverter = dc
			}
		case "textreducer":
			toolCfg := config.ToolConfig{
				Command: cfg.Enricher.TextReducer.Engine,
				Timeout: time.Duration(cfg.Enricher.TextReducer.Timeout) * time.Second,
			}
			tr, trErr := textreducer.NewTextReducer(logger, toolCfg)
			if trErr != nil {
				logger.Error("", "create text reducer: %v", trErr)
			}
			r.textReducer = tr
		case "contentanalyzer":
			ca, caErr := analyzer.NewAnalyzer(logger, config.ToolConfig{Timeout: time.Duration(cfg.Enricher.ContentAnalyzer.Timeout) * time.Second}, &cfg.Enricher.ContentAnalyzer.Llm, cfg.Enricher.ContentAnalyzer.PromptTemplate, cfg.Enricher.ContentAnalyzer.MinTags, reg)
			if caErr != nil {
				logger.Error("", "create content analyzer: %v", caErr)
			}
			r.contentAnalyzer = ca
			for i := range cfg.Enricher.ContentAnalyzer.Fallbacks {
				fb := &cfg.Enricher.ContentAnalyzer.Fallbacks[i]
				if !fb.Enabled {
					continue
				}
				fbCa, fbErr := analyzer.NewAnalyzer(logger, config.ToolConfig{Timeout: time.Duration(cfg.Enricher.ContentAnalyzer.Timeout) * time.Second}, &fb.Llm, cfg.Enricher.ContentAnalyzer.PromptTemplate, cfg.Enricher.ContentAnalyzer.MinTags, reg)
				if fbErr != nil {
					logger.Error("", "create fallback content analyzer: %v", fbErr)
					continue
				}
				r.fallbackAnalyzers = append(r.fallbackAnalyzers, fbCa)
			}
		case "tagjudge":
			if cfg.Enricher.TagAdjudicator.Enabled {
				adjLlm := cfg.ResolvedAdjudicatorLlm()
				adj, adjErr := analyzer.NewTagAdjudicator(logger, config.ToolConfig{Timeout: time.Duration(cfg.Enricher.TagAdjudicator.Timeout) * time.Second}, &adjLlm, reg)
				if adjErr != nil {
					logger.Error("", "create tag adjudicator: %v", adjErr)
				} else {
					r.tagAdjudicator = adj
					r.tagAdjudicatorModel = adjLlm.Model
				}
				gateLlm := cfg.ResolvedLexicalGateLlm()
				gate, gateErr := analyzer.NewTagLexicalGate(logger, config.ToolConfig{Timeout: time.Duration(cfg.Enricher.TagLexicalGate.Timeout) * time.Second}, &gateLlm, reg)
				if gateErr != nil {
					logger.Error("", "create tag lexical gate: %v", gateErr)
				} else {
					r.tagLexicalGate = gate
					r.tagLexicalGateModel = gateLlm.Model
				}
			}
			if cfg.Enricher.TagQuality.Enabled || cfg.Enricher.TagAudit.Enabled || cfg.Enricher.TagMaintenance.Enabled {
				qLlm := cfg.ResolvedQualityLlm()
				if qLlm.Provider == "" || qLlm.Model == "" {
					// the audit and maintenance schedules run without a judge when no endpoint resolves;
					// only the quality gate hard-requires one at load
					logger.Info("", "tag quality judge not configured — judged tag steps stay deferred")
				} else {
					q, qErr := analyzer.NewTagQualityJudge(logger, config.ToolConfig{Timeout: time.Duration(cfg.Enricher.TagQuality.Timeout) * time.Second}, &qLlm, reg)
					if qErr != nil {
						logger.Error("", "create tag quality judge: %v", qErr)
					} else {
						r.tagQualityJudge = q
						r.tagQualityJudgeModel = qLlm.Model
					}
				}
			}
		case "tagmatcher":
			// no adapter to build: the matcher is injected by NewRunnerWithMatcher
		default:
			logger.Error("", "unknown capability %q — skipped", name)
		}
	}
	return r
}

// NewRunnerWithMatcher is NewRunner plus an explicit Matcher and reduction cache, for callers that already
// hold the right matcher implementation and the cache bound to their database: the engine in-process in
// the daemon, or the socket client in the API process. A nil cache disables reduction caching.
func NewRunnerWithMatcher(logger *log.Logger, cfg *config.Config, tools []string, matcher matcher.Matcher, reductionCache *textreducer.ReductionCache) *Runner {
	r := NewRunner(logger, cfg, tools)
	if matcher != nil && slices.Contains(tools, "tagmatcher") {
		r.tagMatcher = matcher
	}
	r.reductionCache = reductionCache
	return r
}

// ExtractText extracts a document's text with the configured extractor chain for its MIME type and repairs
// invalid UTF-8: CESU-8 surrogate pairs recombine into proper characters and every remaining invalid sequence
// becomes U+FFFD. Text that still looks like a wrong-charset decode gets one lossless reversal attempt; when
// no candidate is confident the result is flagged Garbled. The path must exist; the returned Text pointer is
// nil when the document yields no text.
func (r *Runner) ExtractText(ctx context.Context, path string, mimeType string) (*TextExtractionResult, error) {
	if r.textExtractor == nil {
		return nil, fmt.Errorf("text extractor not configured")
	}
	timeout := time.Duration(r.config.Consumer.TextExtractor.Timeout) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("file does not exist: %s", path)
	}

	text, err := runWithTimeout(ctx, func() (*string, error) {
		return r.textExtractor.Extract(ctx, path, mimeType)
	})
	if err != nil {
		return nil, fmt.Errorf("text extractor: %w", err)
	}

	garbled := false
	if text != nil {
		repaired, pairs, replaced := repairUTF8(*text)
		if pairs+replaced > 0 {
			r.logger.Debug("", "text extractor: repaired invalid utf-8 in %s: %d surrogate pairs recombined, %d sequences replaced with U+FFFD", path, pairs, replaced)
			*text = repaired
		}

		repaired, outcome, rev := repairGarbledText(*text)
		switch outcome {
		case garbleRepaired:
			r.logger.Info("", "text extractor: repaired garbled text in %s: %s -> %s (score %.2f)", path, rev.wrong, rev.trueCharset, rev.score)
			*text = repaired
		case garbleUnrecoverable:
			r.logger.Debug("", "text extractor: %s yielded garbled text that no candidate charset reversed", path)
			garbled = true
		}
	}

	result := TextExtractionResult{Text: text, Garbled: garbled}

	return &result, nil
}

// OCR runs OCR over a PDF, rendering pages and writing an invisible-text overlay so the result is searchable.
// The path must exist; mode selects how pages that already carry text are treated. languages narrows the
// run to the detected set and nil or empty uses the engine's configured list. TmpPath in the result points
// at the generated PDF.
func (r *Runner) OCR(ctx context.Context, docId, path string, mode ocr.Mode, languages []string) (*OCRResult, error) {
	if r.ocr == nil {
		return nil, fmt.Errorf("OCR not configured")
	}
	timeout := time.Duration(r.config.Consumer.OCR.Timeout) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("file does not exist: %s", path)
	}

	outputPath, err := runWithTimeout(ctx, func() (*string, error) {
		return r.ocr.Process(ctx, docId, path, mode, languages)
	})
	if err != nil {
		return nil, fmt.Errorf("ocr: %w", err)
	}

	result := OCRResult{
		Success: true,
		TmpPath: outputPath,
	}

	return &result, nil
}

// visionClassifierAdapter maps the analyzer's image contract onto the language detector's local seam, which
// keeps the OCR package free of the analyzer dependency.
type visionClassifierAdapter struct {
	inner analyzer.VisionAnalyzer
}

// CompleteWithImages forwards the prompts and page images to the vision analyzer.
func (v visionClassifierAdapter) CompleteWithImages(ctx context.Context, system, user string, images []ocr.PageImage, maxOutputTokens int) (string, error) {
	inputs := make([]analyzer.ImageInput, len(images))
	for i, image := range images {
		inputs[i] = analyzer.ImageInput{MediaType: image.MediaType, Data: image.Data}
	}
	return v.inner.CompleteWithImages(ctx, system, user, inputs, maxOutputTokens)
}

// DetectLanguages runs the pre-OCR vision language detection over the document at path and returns the
// Tesseract codes the OCR run should narrow to; nil when detection is disabled or found nothing usable.
// The pages are sampled once — rendering is the expensive half — and only the vision call consumes the
// section's retry budget; the section's timeout bounds the whole call.
func (r *Runner) DetectLanguages(ctx context.Context, documentID, path string) ([]string, error) {
	if r.languageDetector == nil {
		return nil, nil
	}
	timeout := time.Duration(r.config.Consumer.OCR.LanguageDetection.Timeout) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	images, err := r.languageDetector.SamplePageImages(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("sample pages: %w", err)
	}
	return runJudged(ctx, r.config.Consumer.OCR.LanguageDetection.MaxRetries, func(ctx context.Context) ([]string, error) {
		return r.languageDetector.ResolveLanguages(ctx, documentID, images)
	})
}

// ConvertToPdf converts a supported document to PDF and returns the converted PDF's path — under the
// system temp directory for EPUB, beside the source file for office documents. The path must exist.
func (r *Runner) ConvertToPdf(ctx context.Context, path string, mimeType string) (*string, error) {
	var dc converter.DocumentConverter
	if r.epubConverter != nil && r.epubConverter.CanHandle(mimeType) {
		dc = r.epubConverter
	} else if r.documentConverter != nil && r.documentConverter.CanHandle(mimeType) {
		dc = r.documentConverter
	}
	if dc == nil {
		return nil, fmt.Errorf("document converter not configured")
	}
	timeout := time.Duration(r.config.Consumer.Converter.Timeout) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("file does not exist: %s", path)
	}

	outputPath, err := runWithTimeout(ctx, func() (*string, error) {
		return dc.Convert(ctx, path, mimeType)
	})
	if err != nil {
		return nil, fmt.Errorf("document converter: %w", err)
	}

	return outputPath, nil
}

// NormalizePdf rescales a grossly oversized first page of the PDF at path onto the document's prevailing page
// size in a temp working copy and returns its path; nil when no normalization is needed. The path must exist.
func (r *Runner) NormalizePdf(ctx context.Context, documentID, path string) (*string, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("file does not exist: %s", path)
	}
	normalizedPath, err := normalizer.NormalizePdf(ctx, r.logger, documentID, path)
	if err != nil {
		return nil, fmt.Errorf("pdf normalizer: %w", err)
	}
	return normalizedPath, nil
}

// OptimizePdf rewrites a PDF through the configured optimizer into a temp
// path. When the primary engine fails and a fallback is configured, the
// fallback runs on its own fresh timeout; both failures are returned
// together. The path must exist.
func (r *Runner) OptimizePdf(ctx context.Context, docId, path string) (*PdfOptimizationResult, error) {
	if r.pdfOptimizer == nil {
		return nil, fmt.Errorf("PDF optimizer not configured")
	}

	timeout := time.Duration(r.config.Consumer.PdfOptimizer.Timeout) * time.Second

	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("file does not exist: %s", path)
	}

	primaryCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		primaryCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	outputPath, err := runWithTimeout(primaryCtx, func() (*string, error) {
		return r.pdfOptimizer.Optimize(primaryCtx, docId, path)
	})
	if errors.Is(err, context.DeadlineExceeded) {
		r.logger.Error(docId, "pdf optimizer (%s) timed out after %ds — underlying call abandoned, may still be running",
			r.config.Consumer.PdfOptimizer.Engine, r.config.Consumer.PdfOptimizer.Timeout)
	}
	if err != nil {
		if r.config.Consumer.PdfOptimizer.Fallback == "" {
			return nil, fmt.Errorf("pdf optimizer: %w", err)
		}
		r.logger.Info("", "primary optimizer (%s) failed: %v — falling back to %s",
			r.config.Consumer.PdfOptimizer.Engine, err, r.config.Consumer.PdfOptimizer.Fallback)
		fbCfg := config.ToolConfig{
			Command: r.config.Consumer.PdfOptimizer.Fallback,
			Timeout: time.Duration(r.config.Consumer.PdfOptimizer.Timeout) * time.Second,
		}
		fbOptimizer, fbErr := pdfoptimizer.NewPdfOptimizer(r.logger, fbCfg)
		if fbErr != nil {
			return nil, fmt.Errorf("%s: %w; fallback %s: %w",
				r.config.Consumer.PdfOptimizer.Engine, err, r.config.Consumer.PdfOptimizer.Fallback, fbErr)
		}

		fbCtx := ctx
		if timeout > 0 {
			var fbCancel context.CancelFunc
			fbCtx, fbCancel = context.WithTimeout(ctx, timeout)
			defer fbCancel()
		}
		outputPath, err = runWithTimeout(fbCtx, func() (*string, error) {
			return fbOptimizer.Optimize(fbCtx, docId, path)
		})
		if errors.Is(err, context.DeadlineExceeded) {
			r.logger.Error(docId, "pdf optimizer fallback (%s) timed out after %ds — underlying call abandoned, may still be running",
				r.config.Consumer.PdfOptimizer.Fallback, r.config.Consumer.PdfOptimizer.Timeout)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w; fallback %s: %w",
				r.config.Consumer.PdfOptimizer.Engine, err, r.config.Consumer.PdfOptimizer.Fallback, err)
		}
	}

	return &PdfOptimizationResult{
		Success: true,
		TmpPath: outputPath,
	}, nil
}

// GenerateThumbnail renders the document's first page as a thumbnail at
// outputPath, removing the output file when rendering fails. The path must
// exist.
func (r *Runner) GenerateThumbnail(ctx context.Context, docId, path, outputPath string) (*ThumbnailResult, error) {
	if r.thumbnailer == nil {
		return nil, fmt.Errorf("thumbnailer not configured")
	}

	timeout := time.Duration(r.config.Consumer.Thumbnail.Timeout) * time.Second

	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("file does not exist: %s", path)
	}

	primaryCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		primaryCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	type thumbDims struct {
		width, height int
	}
	dims, err := runWithTimeout(primaryCtx, func() (thumbDims, error) {
		w, h, err := r.thumbnailer.Generate(primaryCtx, docId, path, outputPath)
		return thumbDims{w, h}, err
	})
	if err != nil {
		_ = os.Remove(outputPath)
		return nil, fmt.Errorf("thumbnail: %w", err)
	}

	return &ThumbnailResult{
		Success: true,
		Width:   dims.width,
		Height:  dims.height,
	}, nil
}

// ReduceContent compresses content toward targetWordCount words in the fixed ReduceChunkSize window with
// the configured TextRank reducer, so the window and the reduction cache fingerprint cannot drift apart.
// Content already at or below the target, or a zero target, is returned unchanged with a nil error; a
// missing reducer is an error only when reduction was needed. A reduction cached at exactly targetWordCount
// is reused; a miss reduces and stores the result.
func (r *Runner) ReduceContent(ctx context.Context, content string, targetWordCount int) (*TextReducerResult, error) {
	result := reducedResult(content, targetWordCount)
	if targetWordCount == 0 || result.WordCount < targetWordCount {
		return result, nil
	}
	if cached, ok := r.reductionCache.GetExact(ctx, content, targetWordCount); ok {
		return reducedResult(cached, targetWordCount), nil
	}
	if r.textReducer == nil {
		return result, fmt.Errorf("text reducer not configured")
	}
	callerCtx := ctx
	timeout := time.Duration(r.config.Enricher.TextReducer.Timeout) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(callerCtx, timeout)
		defer cancel()
	}
	reducedContent, err := runWithTimeout(ctx, func() (*string, error) {
		return r.textReducer.Reduce(ctx, content, textreducer.ReduceChunkSize, targetWordCount)
	})
	if err != nil {
		return result, fmt.Errorf("text reducer: %w", err)
	}
	r.reductionCache.Put(callerCtx, content, targetWordCount, *reducedContent)
	return reducedResult(*reducedContent, targetWordCount), nil
}

// reducedResult reports a reduced text with the word and character counts its callers log.
func reducedResult(text string, targetWordCount int) *TextReducerResult {
	return &TextReducerResult{
		Text:            text,
		WordCount:       len(strings.Fields(text)),
		CharCount:       utf8.RuneCountInString(text),
		TargetWordCount: targetWordCount,
	}
}

// MatchTags matches a document's reduced text against the stored tag
// vocabulary.
func (r *Runner) MatchTags(ctx context.Context, docId, input string) (*TagMatchResult, error) {
	if r.tagMatcher == nil {
		return nil, fmt.Errorf("tag matcher not configured")
	}
	timeout := time.Duration(r.config.Enricher.TagMatcher.Timeout) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	tags, err := runWithTimeout(ctx, func() ([]matcher.Candidate, error) {
		return r.tagMatcher.Match(ctx, docId, input)
	})
	if err != nil {
		return nil, fmt.Errorf("tag matcher: %w", err)
	}
	return &TagMatchResult{Matches: tags}, nil
}

// RankTags ranks candidate tag names against the stored vocabulary, returning, per query, the ranked
// candidates for the identity gate.
func (r *Runner) RankTags(ctx context.Context, docId string, queries []string) ([]matcher.RankResult, error) {
	if r.tagMatcher == nil {
		return nil, fmt.Errorf("tag matcher not configured")
	}
	timeout := time.Duration(r.config.Enricher.TagMatcher.Timeout) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	results, err := runWithTimeout(ctx, func() ([]matcher.RankResult, error) {
		return r.tagMatcher.Rank(ctx, docId, queries)
	})
	if err != nil {
		return nil, fmt.Errorf("tag rank: %w", err)
	}
	return results, nil
}

// HasTagAdjudicator reports whether an LLM tag adjudicator is configured;
// callers gate the judging steps on it.
func (r *Runner) HasTagAdjudicator() bool {
	return r.tagAdjudicator != nil
}

// runJudged runs one LLM-backed step under the role's retry budget: the adapter bounds each HTTP round trip
// with the section's timeout, and only failures the classifier marks retryable consume budget. On
// failure the last attempt's results and error are returned unchanged: an incomplete reply carries the
// entries it did answer for the caller's salvage logic.
func runJudged[T any](ctx context.Context, maxRetries int, call func(context.Context) ([]T, error)) ([]T, error) {
	var results []T
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		attemptResults, err := call(ctx)
		if err == nil {
			return attemptResults, nil
		}
		results, lastErr = attemptResults, err
		if analyzer.ClassifyLlmError(err) != analyzer.LlmRetry {
			break
		}
	}
	return results, lastErr
}

// AdjudicateTags asks the LLM adjudicator to decide a set of tag pairs
// (which of two similar tags to keep). Returns an error when no adjudicator
// was configured.
func (r *Runner) AdjudicateTags(ctx context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
	if r.tagAdjudicator == nil {
		return nil, fmt.Errorf("tag adjudicator not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagAdjudicator.MaxRetries, func(ctx context.Context) ([]analyzer.TagVerdictResult, error) {
		return r.tagAdjudicator.Adjudicate(ctx, pairs)
	})
}

// JudgeTagParts asks the LLM gate whether each value, on its own, names a subject a searcher would
// filter by. Returns an error when no gate was configured.
func (r *Runner) JudgeTagParts(ctx context.Context, values []string) ([]analyzer.TagPartResult, error) {
	if r.tagLexicalGate == nil {
		return nil, fmt.Errorf("tag lexical gate not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagLexicalGate.MaxRetries, func(ctx context.Context) ([]analyzer.TagPartResult, error) {
		return r.tagLexicalGate.JudgeTagParts(ctx, values)
	})
}

// JudgeTagCompounds asks the LLM gate what each compound phrase denotes. Returns an error when no gate
// was configured.
func (r *Runner) JudgeTagCompounds(ctx context.Context, candidates []string) ([]analyzer.TagCompoundResult, error) {
	if r.tagLexicalGate == nil {
		return nil, fmt.Errorf("tag lexical gate not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagLexicalGate.MaxRetries, func(ctx context.Context) ([]analyzer.TagCompoundResult, error) {
		return r.tagLexicalGate.JudgeTagCompounds(ctx, candidates)
	})
}

// JudgeTagConflicts asks the LLM adjudicator to arbitrate the compounds whose constituent verdicts
// disagree with the compound reading. Returns an error when no adjudicator was configured.
func (r *Runner) JudgeTagConflicts(ctx context.Context, candidates []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
	if r.tagAdjudicator == nil {
		return nil, fmt.Errorf("tag adjudicator not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagAdjudicator.MaxRetries, func(ctx context.Context) ([]analyzer.TagConflictResult, error) {
		return r.tagAdjudicator.JudgeTagConflicts(ctx, candidates)
	})
}

// HasTagQualityJudge reports whether a tag quality judge is configured; it serves the quality rubric
// and the coverage audit.
func (r *Runner) HasTagQualityJudge() bool {
	return r.tagQualityJudge != nil
}

// TagAdjudicatorModel returns the model the tag adjudicator was built with, empty when none is configured.
// Writers journal this value so a verdict row records the judge that actually answered.
func (r *Runner) TagAdjudicatorModel() string {
	return r.tagAdjudicatorModel
}

// TagLexicalGateModel returns the model the tag lexical gate was built with, empty when none is configured.
// Writers journal this value as the gate's verdict provenance.
func (r *Runner) TagLexicalGateModel() string {
	return r.tagLexicalGateModel
}

// TagQualityJudgeModel returns the model the tag quality judge was built with, empty when none is configured.
// Writers journal this value as the quality verdict and audit provenance.
func (r *Runner) TagQualityJudgeModel() string {
	return r.tagQualityJudgeModel
}

// JudgeTagQuality scores candidate tags against a document's text.
// Returns an error when no judge was configured.
func (r *Runner) JudgeTagQuality(ctx context.Context, text string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
	if r.tagQualityJudge == nil {
		return nil, fmt.Errorf("tag quality judge not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagQuality.MaxRetries, func(ctx context.Context) ([]analyzer.TagQualityResult, error) {
		return r.tagQualityJudge.JudgeTagQuality(ctx, text, candidates)
	})
}

// JudgeTagTranslations asks the LLM gate for each value's English canonical form — the language guard's
// judged translation. Returns an error when no gate was configured.
func (r *Runner) JudgeTagTranslations(ctx context.Context, values []string) ([]analyzer.TagTranslationResult, error) {
	if r.tagLexicalGate == nil {
		return nil, fmt.Errorf("tag lexical gate not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagLexicalGate.MaxRetries, func(ctx context.Context) ([]analyzer.TagTranslationResult, error) {
		return r.tagLexicalGate.JudgeTagTranslations(ctx, values)
	})
}

// JudgeTagAudit asks the LLM quality judge whether each flagged dimension is a subject the document is
// about — the completeness audit's applicability call. Returns an error when no judge was configured.
func (r *Runner) JudgeTagAudit(ctx context.Context, text string, candidates []analyzer.TagAuditCandidate) ([]analyzer.TagAuditResult, error) {
	if r.tagQualityJudge == nil {
		return nil, fmt.Errorf("tag quality judge not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagQuality.MaxRetries, func(ctx context.Context) ([]analyzer.TagAuditResult, error) {
		return r.tagQualityJudge.JudgeTagAudit(ctx, text, candidates)
	})
}

// JudgeTagPhraseFolds asks the LLM adjudicator whether each part, in the context of its phrase, denotes
// the candidate anchor value — the residual phrase-context fold. Returns an error when no
// adjudicator was configured.
func (r *Runner) JudgeTagPhraseFolds(ctx context.Context, candidates []analyzer.TagPhraseFoldCandidate) ([]analyzer.TagPhraseFoldResult, error) {
	if r.tagAdjudicator == nil {
		return nil, fmt.Errorf("tag adjudicator not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagAdjudicator.MaxRetries, func(ctx context.Context) ([]analyzer.TagPhraseFoldResult, error) {
		return r.tagAdjudicator.JudgeTagPhraseFolds(ctx, candidates)
	})
}

// JudgeTagIdentity lets the LLM adjudicator judge the identity of candidate tags against the existing
// vocabulary. Returns an error when no adjudicator was configured.
func (r *Runner) JudgeTagIdentity(ctx context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
	if r.tagAdjudicator == nil {
		return nil, fmt.Errorf("tag adjudicator not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagAdjudicator.MaxRetries, func(ctx context.Context) ([]analyzer.TagIdentityResult, error) {
		return r.tagAdjudicator.JudgeTagIdentity(ctx, candidates)
	})
}

// JudgeTagRelations gates fold proposals against the existing vocabulary through the same adjudicator the
// identity step uses, so both share a single adjudicator configuration and timeout; it returns an error
// when no adjudicator was configured.
func (r *Runner) JudgeTagRelations(ctx context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
	if r.tagAdjudicator == nil {
		return nil, fmt.Errorf("tag adjudicator not configured")
	}
	return runJudged(ctx, r.config.Enricher.TagAdjudicator.MaxRetries, func(ctx context.Context) ([]analyzer.TagRelationResult, error) {
		return r.tagAdjudicator.JudgeTagRelations(ctx, candidates)
	})
}

// analyzeWithEndpoints runs call against r's primary analyzer and then each fallback. The adapter
// bounds each HTTP round trip with the section's timeout. A retryable failure consumes that endpoint's
// retry budget before the walk moves on; a credit error skips the rest of that endpoint's retry budget;
// a non-retryable failure stops the walk. When every endpoint fails, the last failed endpoint's error is
// returned.
func analyzeWithEndpoints[T any](ctx context.Context, r *Runner, call func(context.Context, analyzer.Analyzer) (T, error)) (T, error) {
	maxRetries := r.config.Enricher.ContentAnalyzer.MaxRetries
	reqID := log.ReqIDFrom(ctx)

	endpoints := make([]analyzer.Analyzer, 0, 1+len(r.fallbackAnalyzers))
	endpoints = append(endpoints, r.contentAnalyzer)
	endpoints = append(endpoints, r.fallbackAnalyzers...)

	var zero T
	var lastErr error
	for idx, ep := range endpoints {
		label := "primary analyzer"
		if idx > 0 {
			label = "fallback analyzer"
		}
		provider, model := ep.Endpoint()
		if idx > 0 {
			r.logger.Info(reqID, "trying fallback analyzer (%s/%s)", provider, model)
		}
		for attempt := 0; attempt <= maxRetries; attempt++ {
			result, err := call(ctx, ep)
			if err == nil {
				return result, nil
			}
			lastErr = err
			r.logger.Warn(reqID, "%s (%s/%s) attempt %d/%d failed: %v",
				label, provider, model, attempt+1, maxRetries+1, err)
			action := analyzer.ClassifyLlmError(err)
			if action == analyzer.LlmAbort {
				return zero, err
			}
			if action == analyzer.LlmNextEndpoint {
				break
			}
		}
	}
	return zero, lastErr
}

// AnalyzeContent analyzes a document's reduced text with the primary analyzer: title, doc type, tags,
// people and language. Provider-level failures are retried up to the section's max_retries per endpoint
// and then walked through the configured fallback analyzers, returning the last endpoint's failure when
// none succeeds. Content-too-large, token-limit, cancellation and deadline errors stop the walk immediately.
func (r *Runner) AnalyzeContent(ctx context.Context, text string, docTypes []analyzer.TypeRef, peopleTypes []analyzer.TypeRef, tagSuggestions []string) (*ContentAnalysisResult, error) {
	if r.contentAnalyzer == nil {
		return nil, fmt.Errorf("content analyzer not configured")
	}
	result, err := analyzeWithEndpoints(ctx, r, func(ctx context.Context, a analyzer.Analyzer) (*analyzer.AnalysisResult, error) {
		return a.Analyze(ctx, text, docTypes, peopleTypes, tagSuggestions)
	})
	if err != nil {
		return nil, fmt.Errorf("content analyzer: %w", err)
	}

	return &ContentAnalysisResult{
		Title:       result.Title,
		DocType:     result.DocType,
		Tags:        result.Tags,
		TagDetails:  result.TagDetails,
		People:      result.People,
		Language:    result.Language,
		Stats:       result.Stats,
		Prompt:      result.Prompt,
		PassContext: result.PassContext,
	}, nil
}

// AnalyzeDocType refines the document type from the head and tail of the text, given the previous analysis
// pass. It follows the same retry and fallback chain rules as AnalyzeContent.
func (r *Runner) AnalyzeDocType(ctx context.Context, prevResult *ContentAnalysisResult, headTailText string, docTypes []analyzer.TypeRef, metadata analyzer.DocMetadata) (string, error) {
	if r.contentAnalyzer == nil {
		return "", fmt.Errorf("content analyzer not configured")
	}
	prev := &analyzer.AnalysisResult{
		PassContext: prevResult.PassContext,
		Title:       prevResult.Title,
		DocType:     prevResult.DocType,
		Tags:        prevResult.Tags,
		People:      prevResult.People,
		Language:    prevResult.Language,
	}
	result, err := analyzeWithEndpoints(ctx, r, func(ctx context.Context, a analyzer.Analyzer) (string, error) {
		return a.AnalyzeDocType(ctx, prev, headTailText, docTypes, metadata)
	})
	if err != nil {
		return "", fmt.Errorf("doc type refinement: %w", err)
	}
	return result, nil
}
