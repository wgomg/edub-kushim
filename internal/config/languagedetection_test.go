package config

import (
	"strings"
	"testing"
)

// TestFinalizeConfig_LanguageDetectionValidation pins the load-time contract of the pre-OCR language
// detection section: a disabled section loads with a partial stanza, an enabled section requires provider
// and model, and the timeout and retry bounds match the judged sections.
func TestFinalizeConfig_LanguageDetectionValidation(t *testing.T) {
	t.Run("disabled section loads with defaults", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
		if cfg.Consumer.OCR.LanguageDetection.Enabled {
			t.Error("language detection must default to disabled")
		}
		if cfg.Consumer.OCR.LanguageDetection.Timeout != 30 {
			t.Errorf("Timeout = %d, want 30", cfg.Consumer.OCR.LanguageDetection.Timeout)
		}
		if cfg.Consumer.OCR.LanguageDetection.MaxRetries != 3 {
			t.Errorf("MaxRetries = %d, want 3", cfg.Consumer.OCR.LanguageDetection.MaxRetries)
		}
	})

	t.Run("enabled without provider or model is rejected", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Consumer.OCR.LanguageDetection.Enabled = true
		err := finalizeConfig(cfg, t.TempDir())
		if err == nil {
			t.Fatal("expected an error for an enabled section without a model")
		}
		if !strings.Contains(err.Error(), "consumer.ocr.language_detection.llm.provider is required") {
			t.Fatalf("error = %v, want the missing-provider cause", err)
		}
	})

	t.Run("provider-only stanza is rejected", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Consumer.OCR.LanguageDetection.Enabled = true
		cfg.Consumer.OCR.LanguageDetection.Llm.Provider = "test"
		err := finalizeConfig(cfg, t.TempDir())
		if err == nil {
			t.Fatal("expected an error for a provider-only stanza")
		}
		if !strings.Contains(err.Error(), "requires both provider and model") {
			t.Fatalf("error = %v, want the partial-stanza cause", err)
		}
	})

	t.Run("full stanza without adapter loads", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Consumer.OCR.LanguageDetection.Enabled = true
		cfg.Consumer.OCR.LanguageDetection.Llm.Provider = "test"
		cfg.Consumer.OCR.LanguageDetection.Llm.Model = "test-model"
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
	})

	t.Run("negative timeout is rejected", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Consumer.OCR.LanguageDetection.Timeout = -1
		err := finalizeConfig(cfg, t.TempDir())
		if err == nil {
			t.Fatal("expected an error for a negative timeout")
		}
		if !strings.Contains(err.Error(), "consumer.ocr.language_detection.timeout must be >= 0") {
			t.Fatalf("error = %v, want the timeout cause", err)
		}
	})

	t.Run("retry count beyond the bound is rejected", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Consumer.OCR.LanguageDetection.MaxRetries = maxLlmRetries + 1
		err := finalizeConfig(cfg, t.TempDir())
		if err == nil {
			t.Fatal("expected an error for a retry count beyond the bound")
		}
		if !strings.Contains(err.Error(), "consumer.ocr.language_detection.max_retries must be between 0 and") {
			t.Fatalf("error = %v, want the retry-bound cause", err)
		}
	})
}
