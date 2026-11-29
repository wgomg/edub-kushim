package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/time/rate"

	"github.com/wgomg/edub-kushim/internal/auth"
)

func okHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
}

func newTestLimiter(rps float64, burst int) *rateLimiter {
	return newRateLimiter(func() (rate.Limit, int) { return rate.Limit(rps), burst })
}

func TestRateLimit_AllowsRequestsWithinBurst(t *testing.T) {
	lim := newTestLimiter(1000, 3)
	handler := rateLimitMiddleware(lim, okHandler())

	for i := range 3 {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d", i+1, rec.Code)
		}
	}
}

func TestRateLimit_ExhaustedBucketReturns429(t *testing.T) {
	lim := newTestLimiter(1000, 1)
	handler := rateLimitMiddleware(lim, okHandler())

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first request: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request: expected 429, got %d", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Errorf("expected Retry-After header on 429 response")
	}
}

func TestRateLimit_DisabledLimiterPassesThrough(t *testing.T) {
	lim := newTestLimiter(0, 0)
	handler := rateLimitMiddleware(lim, okHandler())

	for i := range 5 {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200 when disabled, got %d", i+1, rec.Code)
		}
	}
}

func TestRateLimit_KeysAreIsolatedByIdentity(t *testing.T) {
	lim := newTestLimiter(1000, 1)
	handler := rateLimitMiddleware(lim, okHandler())

	reqA := requestWithIdentity("session", 1)
	reqB := requestWithIdentity("session", 2)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, reqA)
	if rec.Code != http.StatusOK {
		t.Fatalf("first identity A: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, reqB)
	if rec.Code != http.StatusOK {
		t.Fatalf("first identity B: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, reqA)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second identity A: expected 429, got %d", rec.Code)
	}
}

func TestRateLimit_FallsBackToIPWithoutAuthSource(t *testing.T) {
	lim := newTestLimiter(1000, 1)
	handler := rateLimitMiddleware(lim, okHandler())

	ctx := context.WithValue(context.Background(), auth.UserIDKey, int64(7))
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	req.RemoteAddr = "10.0.0.1:1234"

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first request: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	req.RemoteAddr = "10.0.0.1:5678"
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("same IP without auth source: expected 429, got %d", rec.Code)
	}
}

func TestRateLimit_IPKeysAreIsolatedByClientAddress(t *testing.T) {
	lim := newTestLimiter(1000, 1)
	handler := rateLimitMiddleware(lim, okHandler())

	req1 := httptest.NewRequest("GET", "/", nil)
	req1.RemoteAddr = "192.168.1.1:1111"
	req2 := httptest.NewRequest("GET", "/", nil)
	req2.RemoteAddr = "192.168.1.2:1111"

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req1)
	if rec.Code != http.StatusOK {
		t.Fatalf("first IP: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req2)
	if rec.Code != http.StatusOK {
		t.Fatalf("different IP: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req1)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request from first IP: expected 429, got %d", rec.Code)
	}
}

func TestRateLimit_SupplierChangeDisablesLimiter(t *testing.T) {
	enabled := true
	lim := newRateLimiter(func() (rate.Limit, int) {
		if enabled {
			return rate.Limit(1000), 1
		}
		return 0, 0
	})
	handler := rateLimitMiddleware(lim, okHandler())

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first request: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("enabled limiter: expected 429, got %d", rec.Code)
	}

	enabled = false
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled limiter: expected 200, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled limiter second request: expected 200, got %d", rec.Code)
	}
}

func requestWithIdentity(source string, id int64) *http.Request {
	ctx := context.WithValue(context.Background(), auth.AuthSourceKey, source)
	ctx = context.WithValue(ctx, auth.UserIDKey, id)
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	req.RemoteAddr = "10.0.0.1:1234"
	return req
}
