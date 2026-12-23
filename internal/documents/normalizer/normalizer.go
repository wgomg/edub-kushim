//go:build cgo

package normalizer

import (
	"context"
	"fmt"
	"strconv"

	"github.com/wgomg/edub-kushim/internal/cgo"
	"github.com/wgomg/edub-kushim/internal/documents/subcommand"
	"github.com/wgomg/edub-kushim/internal/log"
)

// detect opens the PDF at path in-process (a thin MuPDF bounds scan, no rendering) and decides whether its
// first page is grossly oversized; when it is, the prevailing page size to rescale it onto is returned,
// otherwise nil. A document with fewer than two pages has no prevailing size and returns nil. Pages are
// scanned until the modal size is decided, and ctx cancellation is checked between pages.
func detect(ctx context.Context, path string) (*Size, error) {
	mupdfCtx, err := cgo.NewMuContext()
	if err != nil {
		return nil, fmt.Errorf("mupdf context: %w", err)
	}
	defer mupdfCtx.Close()

	doc, err := mupdfCtx.OpenMuDocument(path)
	if err != nil {
		return nil, fmt.Errorf("open PDF: %w", err)
	}
	defer doc.Close(mupdfCtx)

	numPages := doc.NumPages(mupdfCtx)
	if numPages < 2 {
		return nil, nil
	}

	w0, h0, uu0, rot0, err := doc.PageBounds(mupdfCtx, 0)
	if err != nil {
		return nil, fmt.Errorf("page 0: %w", err)
	}

	tally := &pageTally{}
	for i := 1; i < numPages; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		w, h, _, _, err := doc.PageBounds(mupdfCtx, i)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", i, err)
		}
		tally.add(Size{W: w, H: h})
		if tally.decisive(numPages - 1 - i) {
			break
		}
	}
	prevailing, ok := tally.mode()
	if !ok {
		return nil, nil
	}

	return firstPageTarget(Size{W: w0, H: h0}, rot0, uu0, prevailing), nil
}

// NormalizePdf detects whether the PDF at path has a grossly oversized first page and, when it does, forks
// the internal-normalize-pdf subcommand to rescale page 0 into a temp working copy whose path is returned.
// It returns nil when no normalization is needed. The path must be absolute.
func NormalizePdf(ctx context.Context, logger *log.Logger, documentID, path string) (*string, error) {
	target, err := detect(ctx, path)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, nil
	}

	outputPath, err := subcommand.Run(ctx, "internal-normalize-pdf", "normalized", path,
		"--target-w", strconv.FormatFloat(target.W, 'f', -1, 64),
		"--target-h", strconv.FormatFloat(target.H, 'f', -1, 64),
	)
	if err != nil {
		return nil, err
	}

	logger.Debug(documentID, "normalized oversized first page of %s to %s (%gx%g pt)", path, *outputPath, target.W, target.H)
	return outputPath, nil
}

// RunStandalone rescales page 0 of the PDF at inputPath onto a targetW x targetH point page and writes the
// result to outputPath; it is the body of the internal-normalize-pdf subcommand. Nothing is written when the
// page is skipped (rotated or non-default UserUnit).
func RunStandalone(inputPath, outputPath string, targetW, targetH float64) error {
	mupdfCtx, err := cgo.NewMuContext()
	if err != nil {
		return fmt.Errorf("mupdf context: %w", err)
	}
	defer mupdfCtx.Close()

	if err := mupdfCtx.RescaleFirstPage(inputPath, outputPath, targetW, targetH); err != nil {
		return fmt.Errorf("rescale first page: %w", err)
	}
	return nil
}
