package converter

import (
	"testing"

	_mime "github.com/wgomg/edub-kushim/internal/documents/mime"
)

func TestMuPDFCanHandle(t *testing.T) {
	m := &MuPDF{}
	tests := []struct {
		mimeType string
		want     bool
	}{
		{_mime.EPUB, true},
		{_mime.DOCX, false},
		{_mime.ODT, false},
		{_mime.PDF, false},
		{_mime.PNG, false},
		{"", false},
	}
	for _, tt := range tests {
		if got := m.CanHandle(tt.mimeType); got != tt.want {
			t.Errorf("CanHandle(%q) = %v, want %v", tt.mimeType, got, tt.want)
		}
	}
}

func TestMuPDFName(t *testing.T) {
	m := &MuPDF{}
	if got := m.Name(); got != "mupdf" {
		t.Errorf("Name() = %q, want %q", got, "mupdf")
	}
}
