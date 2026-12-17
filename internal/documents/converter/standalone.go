//go:build cgo

package converter

import (
	"fmt"

	"github.com/wgomg/edub-kushim/internal/cgo"
)

// RunStandalone converts the document at inputPath to a PDF at outputPath through the linked MuPDF library,
// using its default page geometry. It is the body of the internal-epub-convert verb.
func RunStandalone(inputPath, outputPath string) error {
	mupdfCtx, err := cgo.NewMuContext()
	if err != nil {
		return fmt.Errorf("mupdf context: %w", err)
	}
	defer mupdfCtx.Close()

	return mupdfCtx.ConvertDocumentToPdf(inputPath, outputPath)
}
