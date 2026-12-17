package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/log"

	"github.com/wgomg/edub-kushim/internal/documents/converter"
)

// selectableDocumentConverter is a mock engine whose CanHandle is a predicate, so dispatch tests can give
// the two converter fields distinct MIME claims.
type selectableDocumentConverter struct {
	name    string
	handles func(string) bool
}

func (m *selectableDocumentConverter) Convert(ctx context.Context, path string, mimeType string) (*string, error) {
	out := path + "." + m.name + ".pdf"
	return &out, nil
}

func (m *selectableDocumentConverter) CanHandle(mimeType string) bool { return m.handles(mimeType) }

func (m *selectableDocumentConverter) Name() string { return m.name }

var _ converter.DocumentConverter = (*selectableDocumentConverter)(nil)

// TestConvertToPdf_DispatchesByMimeType pins the MIME-based engine choice: EPUB goes to the built-in MuPDF
// engine, office documents to the configured LibreOffice converter.
func TestConvertToPdf_DispatchesByMimeType(t *testing.T) {
	epubMock := &selectableDocumentConverter{
		name:    "epub",
		handles: func(mimeType string) bool { return mimeType == "application/epub+zip" },
	}
	officeMock := &selectableDocumentConverter{
		name: "office",
		handles: func(mimeType string) bool {
			return mimeType == "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		},
	}
	r := &Runner{
		logger:            log.NewDiscardLogger(),
		config:            &config.Config{Consumer: config.ConsumerConfig{Converter: config.DocxOdtConverterConfig{Timeout: 0}}},
		documentConverter: officeMock,
		epubConverter:     epubMock,
	}

	epubResult, err := r.ConvertToPdf(context.Background(), newTestPDF(t), "application/epub+zip")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasSuffix(*epubResult, ".epub.pdf") {
		t.Errorf("EPUB MIME must dispatch to the epub engine, got %q", *epubResult)
	}

	officeResult, err := r.ConvertToPdf(context.Background(), newTestPDF(t), "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasSuffix(*officeResult, ".office.pdf") {
		t.Errorf("DOCX MIME must dispatch to the office engine, got %q", *officeResult)
	}
}
