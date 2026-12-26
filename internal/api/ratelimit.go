package api

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Rate limiting (#58): a per-client token bucket protects the free-tier demo
// backend from being trivially overwhelmed. The client is identified by an
// API token when one is presented (Authorization: Bearer … or X-API-Key), and
// by IP address otherwise. Exceeding the budget returns 429 with Retry-After.

// rateLimitExemptPaths are probe and scrape endpoints that must never be
// throttled: platform health checks and Prometheus scrapes come from a small
// set of addresses and would otherwise starve the very clients they monitor.
func rateLimitExemptPath(path string) bool {
	return path == "/healthz" || path == "/readyz" || path == "/metrics"
}

type rateBucket struct {
	tokens float64
	last   time.Time
	seen   time.Time
}

type rateLimitMiddleware struct {
	ratePerSec float64
	burst      float64
	next       http.Handler

	mu        sync.Mutex
	buckets   map[string]*rateBucket
	lastSweep time.Time
	now       func() time.Time
}

func newRateLimitMiddleware(perMinute, burst int, next http.Handler) *rateLimitMiddleware {
	m := &rateLimitMiddleware{
		ratePerSec: float64(perMinute) / 60.0,
		burst:      float64(burst),
		next:       next,
		buckets:    make(map[string]*rateBucket),
		now:        time.Now,
	}
	return m
}

func (m *rateLimitMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rateLimitExemptPath(r.URL.Path) {
		m.next.ServeHTTP(w, r)
		return
	}
	allowed, retryAfter := m.allow(clientKey(r))
	if !allowed {
		secs := int(math.Ceil(retryAfter.Seconds()))
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}
	m.next.ServeHTTP(w, r)
}

// allow consumes one token from the client's bucket, refilling it linearly at
// ratePerSec up to burst. When refused it returns how long until one token is
// available again.
func (m *rateLimitMiddleware) allow(key string) (bool, time.Duration) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.lastSweep.IsZero() {
		m.lastSweep = now
	}
	if now.Sub(m.lastSweep) > time.Minute {
		// Drop clients idle long enough to have refilled completely; without
		// this, a spray of distinct addresses would grow the map forever.
		for k, b := range m.buckets {
			if now.Sub(b.seen) > 10*time.Minute {
				delete(m.buckets, k)
			}
		}
		m.lastSweep = now
	}

	b := m.buckets[key]
	if b == nil {
		b = &rateBucket{tokens: m.burst, last: now}
		m.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(m.burst, b.tokens+elapsed*m.ratePerSec)
	}
	b.last = now
	b.seen = now

	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	waitSecs := (1 - b.tokens) / m.ratePerSec
	return false, time.Duration(waitSecs * float64(time.Second))
}

// clientKey identifies the caller for rate limiting. A presented token wins so
// a token holder's budget is independent of the shared IP it arrives from; the
// key is hashed so raw credentials are not kept in memory. Without a token the
// first X-Forwarded-For hop is used (the service sits behind a proxy on Render
// and similar hosts), falling back to the socket address.
func clientKey(r *http.Request) string {
	if key := r.Header.Get("X-API-Key"); key != "" {
		return "tok:" + hashToken(key)
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
			if tok := strings.TrimSpace(parts[1]); tok != "" {
				return "tok:" + hashToken(tok)
			}
		}
	}
	ip := ""
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		ip = strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	if ip == "" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			ip = host
		} else {
			ip = r.RemoteAddr
		}
	}
	return "ip:" + ip
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:8])
}
