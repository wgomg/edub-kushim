package ocr

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/tiff"

	"github.com/wgomg/edub-kushim/internal/config"
	_mime "github.com/wgomg/edub-kushim/internal/documents/mime"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/testutil"
)

// fakeClassifier returns a canned reply and counts how often it was called.
type fakeClassifier struct {
	reply string
	err   error
	calls int
}

func (f *fakeClassifier) CompleteWithImages(ctx context.Context, system, user string, images []PageImage, maxOutputTokens int) (string, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	return f.reply, nil
}

func TestParseLanguageCodes(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  []string
	}{
		{"comma list", "eng, spa", []string{"eng", "spa"}},
		{"space list", "eng spa", []string{"eng", "spa"}},
		{"case folded", "ENG, Spa", []string{"eng", "spa"}},
		{"duplicates dropped", "eng, eng, spa", []string{"eng", "spa"}},
		{"punctuation ignored", "fra.", []string{"fra"}},
		{"und dropped", "und", []string{}},
		{"non-three-letter runs dropped", "ab, abcd", []string{}},
		{"empty reply", "", []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseLanguageCodes(tt.reply)
			if len(got) != len(tt.want) {
				t.Fatalf("parseLanguageCodes(%q) = %v, want %v", tt.reply, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("parseLanguageCodes(%q) = %v, want %v", tt.reply, got, tt.want)
				}
			}
		})
	}
}

func TestSamplePageIndices(t *testing.T) {
	tests := []struct {
		name     string
		numPages int
		want     []int
	}{
		{"single page uses the page", 1, []int{0}},
		{"two pages use both", 2, []int{0, 1}},
		{"three pages use the body", 3, []int{1}},
		{"four pages deduplicate", 4, []int{1, 2}},
		{"five pages", 5, []int{2, 3}},
		{"twelve pages spread", 12, []int{3, 6, 8}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := samplePageIndices(tt.numPages)
			if len(got) != len(tt.want) {
				t.Fatalf("samplePageIndices(%d) = %v, want %v", tt.numPages, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("samplePageIndices(%d) = %v, want %v", tt.numPages, got, tt.want)
				}
			}
		})
	}
}

func writeSample(t *testing.T, dir, name string, img image.Image, encode func(io.Writer, image.Image) error) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := encode(f, img); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSamplePageImagesFromImageFile(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 255, A: 255})
	det := NewLanguageDetector(log.NewDiscardLogger(), nil, nil)

	t.Run("png passes through with its own bytes", func(t *testing.T) {
		p := writeSample(t, t.TempDir(), "page.png", img, func(w io.Writer, i image.Image) error {
			return png.Encode(w, i)
		})
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		images, err := det.SamplePageImages(context.Background(), p)
		if err != nil {
			t.Fatalf("SamplePageImages: %v", err)
		}
		if len(images) != 1 {
			t.Fatalf("got %d images, want 1", len(images))
		}
		if images[0].MediaType != _mime.PNG {
			t.Errorf("MediaType = %q, want %q", images[0].MediaType, _mime.PNG)
		}
		if string(images[0].Data) != string(raw) {
			t.Error("png bytes must pass through unchanged")
		}
	})

	t.Run("jpeg passes through with its own bytes", func(t *testing.T) {
		p := writeSample(t, t.TempDir(), "page.jpg", img, func(w io.Writer, i image.Image) error {
			return jpeg.Encode(w, i, &jpeg.Options{Quality: 80})
		})
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		images, err := det.SamplePageImages(context.Background(), p)
		if err != nil {
			t.Fatalf("SamplePageImages: %v", err)
		}
		if images[0].MediaType != _mime.JPEG {
			t.Errorf("MediaType = %q, want %q", images[0].MediaType, _mime.JPEG)
		}
		if string(images[0].Data) != string(raw) {
			t.Error("jpeg bytes must pass through unchanged")
		}
	})

	t.Run("tiff is transcoded to jpeg", func(t *testing.T) {
		p := writeSample(t, t.TempDir(), "page.tiff", img, func(w io.Writer, i image.Image) error {
			return tiff.Encode(w, i, nil)
		})
		images, err := det.SamplePageImages(context.Background(), p)
		if err != nil {
			t.Fatalf("SamplePageImages: %v", err)
		}
		if images[0].MediaType != _mime.JPEG {
			t.Errorf("MediaType = %q, want %q", images[0].MediaType, _mime.JPEG)
		}
		if _, _, err := image.Decode(bytes.NewReader(images[0].Data)); err != nil {
			t.Fatalf("transcoded sample is not a decodable image: %v", err)
		}
	})
}

func TestResolveLanguagesPersistsAndKeeps(t *testing.T) {
	cfg, cleanup := testutil.NewTestConfig(t)
	defer cleanup()
	cfg.Consumer.OCR.Engine = config.OCR.OcrMyPdf
	cfg.Consumer.OCR.Languages = []string{"eng"}
	images := []PageImage{{MediaType: _mime.JPEG, Data: []byte("x")}}

	t.Run("new codes are kept and appended to the config", func(t *testing.T) {
		cls := &fakeClassifier{reply: "eng, spa, und"}
		det := NewLanguageDetector(log.NewDiscardLogger(), cfg, cls)

		got, err := det.ResolveLanguages(context.Background(), "doc-1", images)
		if err != nil {
			t.Fatalf("ResolveLanguages: %v", err)
		}
		if len(got) != 2 || got[0] != "eng" || got[1] != "spa" {
			t.Fatalf("ResolveLanguages = %v, want [eng spa]", got)
		}
		if len(cfg.Consumer.OCR.Languages) != 2 {
			t.Fatalf("config languages = %v, want [eng spa]", cfg.Consumer.OCR.Languages)
		}
	})

	t.Run("already configured codes pass through without growth", func(t *testing.T) {
		cls := &fakeClassifier{reply: "eng, spa"}
		det := NewLanguageDetector(log.NewDiscardLogger(), cfg, cls)

		got, err := det.ResolveLanguages(context.Background(), "doc-1", images)
		if err != nil {
			t.Fatalf("ResolveLanguages: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("ResolveLanguages = %v, want [eng spa]", got)
		}
		if len(cfg.Consumer.OCR.Languages) != 2 {
			t.Fatalf("config languages grew: %v", cfg.Consumer.OCR.Languages)
		}
	})

	t.Run("undetectable reply narrows nothing", func(t *testing.T) {
		cls := &fakeClassifier{reply: "und"}
		det := NewLanguageDetector(log.NewDiscardLogger(), cfg, cls)

		got, err := det.ResolveLanguages(context.Background(), "doc-1", images)
		if err != nil {
			t.Fatalf("ResolveLanguages: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("ResolveLanguages = %v, want empty", got)
		}
	})
}

func TestResolveLanguagesDropsOnPersistFailure(t *testing.T) {
	cfg, cleanup := testutil.NewTestConfig(t)
	cfg.Consumer.OCR.Engine = config.OCR.OcrMyPdf
	cfg.Consumer.OCR.Languages = []string{"eng"}

	if err := os.Chmod(cfg.App.ConfigDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(cfg.App.ConfigDir, 0o755)
		cleanup()
	})

	cls := &fakeClassifier{reply: "eng, spa"}
	det := NewLanguageDetector(log.NewDiscardLogger(), cfg, cls)

	got, err := det.ResolveLanguages(context.Background(), "doc-1", nil)
	if err != nil {
		t.Fatalf("ResolveLanguages: %v", err)
	}
	if len(got) != 1 || got[0] != "eng" {
		t.Fatalf("ResolveLanguages = %v, want [eng] with the unpersistable code dropped", got)
	}
	if len(cfg.Consumer.OCR.Languages) != 2 {
		t.Fatalf("in-memory languages = %v, want the append to stand [eng spa]", cfg.Consumer.OCR.Languages)
	}
}

func TestResolveLanguagesRequiresClassifier(t *testing.T) {
	det := NewLanguageDetector(log.NewDiscardLogger(), nil, nil)
	_, err := det.ResolveLanguages(context.Background(), "doc-1", nil)
	if err == nil {
		t.Fatal("expected an error without a classifier")
	}
	if !strings.Contains(err.Error(), "vision classifier not configured") {
		t.Fatalf("error = %v, want the classifier-missing cause", err)
	}
}
