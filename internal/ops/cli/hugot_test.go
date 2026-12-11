package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/ops/container"
)

type deadlineWriter struct {
	header   http.Header
	deadline time.Time
	set      bool
}

func (w *deadlineWriter) Header() http.Header { return w.header }

func (w *deadlineWriter) Write(p []byte) (int, error) { return len(p), nil }

func (w *deadlineWriter) WriteHeader(int) {}

func (w *deadlineWriter) SetWriteDeadline(t time.Time) error {
	w.deadline = t
	w.set = true
	return nil
}

func TestWithMatcherWriteTimeout(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	c := container.NewContainer(cfg, log.NewDiscardLogger())
	handler := withMatcherWriteTimeout(c, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	deadline := func() (time.Time, bool) {
		w := &deadlineWriter{header: http.Header{}}
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/rpc/v1/match", nil))
		return w.deadline, w.set
	}
	expect := func(want time.Duration) {
		t.Helper()
		got, set := deadline()
		if !set {
			t.Fatalf("SetWriteDeadline not called, want deadline within one second of %s", want)
		}
		if d := time.Until(got); d <= want-time.Second || d >= want+time.Second {
			t.Fatalf("deadline in %s, want within one second of %s", d, want)
		}
	}

	expect(120 * time.Second)

	zero := *cfg
	zero.Enricher.TagMatcher.Timeout = 0
	c.SetConfig(&zero)
	if _, set := deadline(); set {
		t.Fatal("SetWriteDeadline called with timeout 0, want no deadline")
	}

	sixty := zero
	sixty.Enricher.TagMatcher.Timeout = 60
	c.SetConfig(&sixty)
	expect(60 * time.Second)
}

// h stays nil: an oversized body fails at json decode before the handler ever touches the matcher engine
func TestHandleMatchRejectsBodyAbovePerRequestCap(t *testing.T) {
	var h *matcher.Hugot
	calls := 0
	bodyCap := func() int {
		calls++
		return 64
	}
	handler := handleMatch(h, log.NewDiscardLogger(), bodyCap)
	body := `{"doc_id":"d","input":"` + strings.Repeat("x", 300) + `"}`
	for i := range 2 {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodPost, "/rpc/v1/match", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("request %d: status = %d, want %d", i+1, rec.Code, http.StatusBadRequest)
		}
	}
	if calls != 2 {
		t.Fatalf("bodyCap called %d times, want once per request", calls)
	}
}
