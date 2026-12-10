package config

import (
	"runtime"
	"testing"
)

// TestLaneCPUShare pins the shared OCR and matcher CPU budget: the per-unit share divides the process
// GOMAXPROCS by max_concurrent_batches × (consumer.workers + enricher.workers); every divisor and the result
// floor at one, and zero or negative counts act as one so an unvalidated config still progresses.
func TestLaneCPUShare(t *testing.T) {
	orig := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(orig)

	tests := []struct {
		name      string
		procs     int
		batches   int
		workers   int
		enrichers int
		want      int
	}{
		{"defaults on a 16-core host", 16, 4, 1, 1, 2},
		{"floor keeps a small host moving", 2, 4, 1, 1, 1},
		{"unit divisors absorb zero counts", 8, 0, 0, 0, 4},
		{"negative counts floor at one", 6, -2, -1, -1, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runtime.GOMAXPROCS(tt.procs)
			cfg := &Config{}
			cfg.Srv.MaxConcurrentBatches = tt.batches
			cfg.Consumer.Workers = tt.workers
			cfg.Enricher.Workers = tt.enrichers
			if got := LaneCPUShare(cfg); got != tt.want {
				t.Errorf("LaneCPUShare = %d, want %d", got, tt.want)
			}
		})
	}
}
