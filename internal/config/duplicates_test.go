package config

import (
	"strings"
	"testing"
)

func TestDefaultConfig_Duplicates(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	if !cfg.Duplicates.Enabled {
		t.Error("Duplicates.Enabled should default to true")
	}
	if cfg.Duplicates.Interval != 7 {
		t.Errorf("Duplicates.Interval = %v, want 7", cfg.Duplicates.Interval)
	}
	if cfg.Duplicates.Time != "03:00" {
		t.Errorf("Duplicates.Time = %q, want 03:00", cfg.Duplicates.Time)
	}
	if cfg.Duplicates.Threshold != 0.50 {
		t.Errorf("Duplicates.Threshold = %v, want 0.50", cfg.Duplicates.Threshold)
	}
}

func TestFinalizeConfig_Duplicates(t *testing.T) {
	t.Run("non-positive interval resets to the default", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Duplicates.Interval = 0
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
		if cfg.Duplicates.Interval != 7 {
			t.Errorf("Interval = %v, want 7 after an explicit 0", cfg.Duplicates.Interval)
		}
	})

	t.Run("empty time resets to the default", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Duplicates.Time = ""
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
		if cfg.Duplicates.Time != "03:00" {
			t.Errorf("Time = %q, want 03:00 after clearing", cfg.Duplicates.Time)
		}
	})

	t.Run("out-of-range threshold resets to the default", func(t *testing.T) {
		for _, threshold := range []float64{0, 1.5} {
			cfg := DefaultConfig(t.TempDir())
			cfg.Duplicates.Threshold = threshold
			if err := finalizeConfig(cfg, t.TempDir()); err != nil {
				t.Fatalf("finalizeConfig: %v", err)
			}
			if cfg.Duplicates.Threshold != 0.50 {
				t.Errorf("Threshold = %v, want 0.50 after an explicit %v", cfg.Duplicates.Threshold, threshold)
			}
		}
	})

	t.Run("explicit schedule and threshold preserved", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Duplicates.Interval = 3
		cfg.Duplicates.Time = "05:15"
		cfg.Duplicates.Threshold = 0.8
		if err := finalizeConfig(cfg, t.TempDir()); err != nil {
			t.Fatalf("finalizeConfig: %v", err)
		}
		if cfg.Duplicates.Interval != 3 || cfg.Duplicates.Time != "05:15" || cfg.Duplicates.Threshold != 0.8 {
			t.Errorf("duplicates = %v %q %v, want 3 05:15 0.8",
				cfg.Duplicates.Interval, cfg.Duplicates.Time, cfg.Duplicates.Threshold)
		}
	})

	t.Run("unparsable time refuses the configuration", func(t *testing.T) {
		cfg := DefaultConfig(t.TempDir())
		cfg.Duplicates.Time = "25:00"
		err := finalizeConfig(cfg, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "duplicates.time") {
			t.Fatalf("finalizeConfig err = %v, want a duplicates.time failure", err)
		}
	})
}
