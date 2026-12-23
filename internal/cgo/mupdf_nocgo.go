//go:build !cgo

package cgo

import "errors"

// Stub implementations for non-CGo builds. ocr.CountPages returns 0 when these fail, so ingestion is not
// blocked.

type MuContext struct{}

type MuDocument struct{}

// Pixmap is the non-cgo stand-in for a rendered page; rendering always
// fails without CGo, so no value of it is ever produced.
type Pixmap struct{}

// CleanOptions is the non-cgo stand-in for the PDF rewrite options.
type CleanOptions struct{}

func NewMuContext() (*MuContext, error) {
	return nil, errors.New("MuPDF not available without CGo")
}

func (c *MuContext) OpenMuDocument(path string) (*MuDocument, error) {
	return nil, errors.New("MuPDF not available without CGo")
}

func (d *MuDocument) NumPages(ctx *MuContext) int {
	return 0
}

func (d *MuDocument) ExtractPageText(ctx *MuContext, pageNum int) (string, error) {
	return "", errors.New("MuPDF not available without CGo")
}

func (d *MuDocument) RenderPage(ctx *MuContext, pageNum int, dpi float64) (width, height int, samples []byte, pixmap *Pixmap, err error) {
	return 0, 0, nil, nil, errors.New("MuPDF not available without CGo")
}

func (d *MuDocument) PageSizePixels(ctx *MuContext, pageNum int, dpi float64) (width, height int, err error) {
	return 0, 0, errors.New("MuPDF not available without CGo")
}

func (d *MuDocument) PageBounds(ctx *MuContext, pageNum int) (width, height, userUnit float64, rotation int, err error) {
	return 0, 0, 0, 0, errors.New("MuPDF not available without CGo")
}

func (d *MuDocument) RenderTile(ctx *MuContext, pageNum int, dpi float64, x0, y0, x1, y1 int) (samples []byte, width, height, ox, oy int, err error) {
	return nil, 0, 0, 0, 0, errors.New("MuPDF not available without CGo")
}

func FreePixmap(ctx *MuContext, pixmap *Pixmap) {}

func (d *MuDocument) Close(ctx *MuContext) {}

func (c *MuContext) Close() {}

func (c *MuContext) ShrinkStore() {}

func (c *MuContext) PdfCleanFile(inputPath, outputPath string, opts *CleanOptions) error {
	return errors.New("MuPDF not available without CGo")
}

func (c *MuContext) RescaleFirstPage(inputPath, outputPath string, targetW, targetH float64) error {
	return errors.New("MuPDF not available without CGo")
}

func (c *MuContext) ConvertDocumentToPdf(inputPath, outputPath string) error {
	return errors.New("MuPDF not available without CGo")
}

func (c *MuContext) JoinPDFs(outputPath string, chunkPaths []string) error {
	return errors.New("MuPDF not available without CGo")
}

func NewCleanOptions() *CleanOptions {
	return nil
}
