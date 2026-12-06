package tagmaintenance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/ops/container"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
)

// TestRoutineDedupKeysAreScoped pins the routine's activation-key vocabulary: each chained step keeps a key
// distinct from the daily or manually enqueued pass, so a pending pass of that type cannot collide with the
// routine's activation and discard the step together with its waiting branch.
func TestRoutineDedupKeysAreScoped(t *testing.T) {
	tests := []struct {
		name      string
		got       string
		want      string
		sharedKey string
	}{
		{"reconcile", routineReconcileDedupKey, "tagmaintenance:tagreconcile", curation.TagReconcileDedupKey},
		{"identity", routineIdentityDedupKey, "tagmaintenance:tagidentity", curation.TagIdentityDedupKey},
		{"audit", routineAuditDedupKey, "tagmaintenance:tagaudit", curation.TagAuditDedupKey},
		{"measure", tags.MeasureDedupKey(json.RawMessage(`{"scope":"tagmaintenance"}`)), "tagmeasure:tagmaintenance", tags.TagMeasureDedupKey},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Fatalf("%s scoped key = %q, want %q", tt.name, tt.got, tt.want)
			}
			if tt.got == tt.sharedKey {
				t.Fatalf("%s scoped key %q equals the shared pass key: activation could discard the branch",
					tt.name, tt.got)
			}
		})
	}
}

// TestRunRejectsInvalidExecTokenBeforeDatabase pins the batch-mode contract's ordering: a malformed or
// missing execution token is rejected before any database access. The container points at a dead port, so
// reaching the database would fail the test with a connection error instead of the token error.
func TestRunRejectsInvalidExecTokenBeforeDatabase(t *testing.T) {
	configDir := t.TempDir()
	yaml := "consumer:\n  ocr:\n    languages:\n      - eng\ndatabase:\n  host: 127.0.0.1\n  port: 1\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configDir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	c := container.NewContainer(cfg, log.NewLogger("error"))
	t.Cleanup(func() { c.Close() })

	err = Run(c, []string{"--from-batch", "batch-1", "--exec-token", "not-a-uuid"})
	if err == nil || !strings.Contains(err.Error(), "invalid exec token") {
		t.Errorf("--exec-token with a non-uuid: got %v, want an invalid-token error", err)
	}

	err = Run(c, []string{"--from-batch", "batch-1"})
	if err == nil || !strings.Contains(err.Error(), "--from-batch requires --exec-token") {
		t.Errorf("--from-batch without a token: got %v, want the token-required error", err)
	}
}
