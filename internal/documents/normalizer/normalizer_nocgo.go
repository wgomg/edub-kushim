//go:build !cgo

package normalizer

import (
	"context"
	"errors"

	"github.com/wgomg/edub-kushim/internal/log"
)

// errNoCgo is the error every normalizer call reports in CGo-less builds.
var errNoCgo = errors.New("MuPDF not available without CGo")

// detect requires CGo: the in-process MuPDF bounds scan is unavailable without it.
func detect(ctx context.Context, path string) (*Size, error) {
	return nil, errNoCgo
}

// NormalizePdf requires CGo: the rescale runs through MuPDF in the internal-normalize-pdf subcommand.
func NormalizePdf(ctx context.Context, logger *log.Logger, documentID, path string) (*string, error) {
	return nil, errNoCgo
}

// RunStandalone requires CGo: the rescale runs through MuPDF.
func RunStandalone(inputPath, outputPath string, targetW, targetH float64) error {
	return errNoCgo
}
