package config

import "testing"

func TestDefaultConfig_TagMeasure(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	if cfg.Enricher.TagMeasure.KeepRuns != 10 {
		t.Errorf("TagMeasure.KeepRuns = %d, want 10", cfg.Enricher.TagMeasure.KeepRuns)
	}
}

func TestFinalizeConfig_TagMeasure(t *testing.T) {
	t.Run("explicit value preserved", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Enricher.TagMeasure.KeepRuns = 5
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
		if cfg.Enricher.TagMeasure.KeepRuns != 5 {
			t.Fatalf("explicit value overwritten: %+v", cfg.Enricher.TagMeasure)
		}
	})

	t.Run("negative value recovers the default", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Enricher.TagMeasure.KeepRuns = -3
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
		if cfg.Enricher.TagMeasure.KeepRuns != 10 {
			t.Errorf("KeepRuns = %d, want 10", cfg.Enricher.TagMeasure.KeepRuns)
		}
	})

	t.Run("zero is preserved to keep every run", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Enricher.TagMeasure.KeepRuns = 0
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
		if cfg.Enricher.TagMeasure.KeepRuns != 0 {
			t.Errorf("KeepRuns = %d, want 0 (zero keeps every run)", cfg.Enricher.TagMeasure.KeepRuns)
		}
	})
}
