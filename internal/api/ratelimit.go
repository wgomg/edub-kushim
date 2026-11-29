package api

import (
	"encoding/json"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/wgomg/edub-kushim/internal/auth"
)

const (
	// maxLimiterBuckets caps the bucket map at all times; a new key at the cap evicts another existing bucket.
	maxLimiterBuckets = 10000
	// limiterIdleTTL is how long a bucket may stay idle before the time-gated sweep removes it from the map.
	limiterIdleTTL = 30 * time.Minute
	// limiterPruneInterval bounds how often an admission runs the idle sweep, amortizing the map scan.
	limiterPruneInterval = time.Minute
)

// rateLimiter charges one token bucket per caller key and re-reads the configured limit on every inbound
// request, so a hot-reloaded limit applies without dropping the accumulated bucket state.
type rateLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*bucketEntry
	limits    func() (rate.Limit, int)
	epoch     uint64
	lastLimit rate.Limit
	lastBurst int
	lastPrune time.Time
}

// bucketEntry is one key's token bucket plus the limit generation it was tuned to and its last use,
// which prices re-tuning after a config reload and pruning of idle callers.
type bucketEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
	epoch    uint64
}

// newRateLimiter builds a limiter over the supplied limit supplier, sharing one bucket map across all keys.
func newRateLimiter(limits func() (rate.Limit, int)) *rateLimiter {
	l := &rateLimiter{
		buckets: make(map[string]*bucketEntry),
		limits:  limits,
	}
	l.lastLimit, l.lastBurst = limits()
	return l
}

// allow admits one request for key. A disabled limit pair (either value non-positive) always admits.
// Otherwise it reports whether the request may proceed and, when it may not, the delay until the bucket
// refills; the rejected request keeps its reservation, so a sustained burst tightens its own bucket and
// the delay is a lower bound.
func (l *rateLimiter) allow(key string) (bool, time.Duration) {
	limit, burst := l.limits()
	if limit <= 0 || burst <= 0 {
		return true, 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if limit != l.lastLimit || burst != l.lastBurst {
		l.lastLimit = limit
		l.lastBurst = burst
		l.epoch++
	}

	now := time.Now()
	if now.Sub(l.lastPrune) >= limiterPruneInterval {
		l.lastPrune = now
		l.pruneLocked(now)
	}

	entry, ok := l.buckets[key]
	if !ok {
		for len(l.buckets) >= maxLimiterBuckets {
			l.evictLocked()
		}
		entry = &bucketEntry{limiter: rate.NewLimiter(limit, burst), epoch: l.epoch}
		l.buckets[key] = entry
	} else if entry.epoch != l.epoch {
		entry.limiter.SetLimit(limit)
		entry.limiter.SetBurst(burst)
		entry.epoch = l.epoch
	}
	entry.lastSeen = now

	if entry.limiter.Allow() {
		return true, 0
	}

	res := entry.limiter.Reserve()
	if !res.OK() {
		return false, time.Second
	}
	return false, res.Delay()
}

// pruneLocked removes buckets idle past limiterIdleTTL; callers run it at most once per interval so the
// full-map scan stays amortized.
func (l *rateLimiter) pruneLocked(now time.Time) {
	for key, entry := range l.buckets {
		if now.Sub(entry.lastSeen) > limiterIdleTTL {
			delete(l.buckets, key)
		}
	}
}

// evictLocked drops one arbitrary bucket so the map stays bounded even when every entry is fresh; under
// a flood of unique keys every eviction policy behaves alike, and a priority eviction would reintroduce
// the per-request scan this cap exists to avoid.
func (l *rateLimiter) evictLocked() {
	for key := range l.buckets {
		delete(l.buckets, key)
		return
	}
}

// rateLimitMiddleware admits each request through lim, keyed by the authenticated identity resolved by
// AuthMiddleware or, without one, by the client IP. Exhausted buckets answer 429 with a Retry-After.
// A disabled limit pair lets every request through untouched.
func rateLimitMiddleware(lim *rateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !lim.charge(w, limiterKey(r)) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// charge admits one request for key, answering 429 with Retry-After when the bucket is exhausted and
// reporting whether the caller may proceed.
func (l *rateLimiter) charge(w http.ResponseWriter, key string) bool {
	ok, retryAfter := l.allow(key)
	if ok {
		return true
	}
	writeRateLimited(w, retryAfter)
	return false
}

// chargeIP admits one request for the caller's client IP. It pre-charges credential validation, whose
// API-key check costs a database lookup, so garbage-token floods cannot reach the database unthrottled;
// requests that pass authentication are then charged by identity in rateLimitMiddleware.
func (l *rateLimiter) chargeIP(w http.ResponseWriter, r *http.Request) bool {
	return l.charge(w, ipKey(r))
}

// writeRateLimited answers 429 with Retry-After in whole seconds (minimum one) and a JSON error body.
func writeRateLimited(w http.ResponseWriter, retryAfter time.Duration) {
	seconds := max(int(math.Ceil(retryAfter.Seconds())), 1)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.WriteHeader(http.StatusTooManyRequests)
	json.NewEncoder(w).Encode(map[string]string{"error": "rate limit exceeded"})
}

// limiterKey identifies the bucket a request charges: the authenticated user's identity when the request
// carries one, the client IP otherwise (public endpoints and auth-disabled deployments, whose synthetic admin
// identity would otherwise collapse every caller into one bucket).
func limiterKey(r *http.Request) string {
	ctx := r.Context()
	if source, _ := ctx.Value(auth.AuthSourceKey).(string); source != "" {
		if id, _ := ctx.Value(auth.UserIDKey).(int64); id != 0 {
			return source + ":" + strconv.FormatInt(id, 10)
		}
	}
	return ipKey(r)
}

// ipKey returns the bucket key shared by unauthenticated requests and pre-auth attempt charges, so both
// charge the same per-IP budget.
func ipKey(r *http.Request) string {
	return "ip:" + clientIP(r)
}

// clientIP returns the host part of the request's remote address, or the raw address when it does not
// parse as host:port. Forwarded headers are deliberately ignored: without a trusted-proxy configuration
// they are client-controlled and would let a caller pick its own bucket.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
