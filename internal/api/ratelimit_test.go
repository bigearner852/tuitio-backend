package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func okHandler(calls *int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		w.WriteHeader(http.StatusOK)
	})
}

func fixedClock(t time.Time) (func() time.Time, func(time.Duration)) {
	now := t
	return func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) }
}

func TestRateLimitBurstAndRetryAfter(t *testing.T) {
	var calls int
	m := newRateLimitMiddleware(60, 2, okHandler(&calls)) // 1 token/sec, burst 2
	clock, advance := fixedClock(time.Unix(1000, 0))
	m.now = clock

	newReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/grants", nil)
		req.RemoteAddr = "203.0.113.5:40000"
		return req
	}

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, newReq())
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200", i+1, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, newReq())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want \"1\"", got)
	}
	if !strings.Contains(rec.Body.String(), "rate limit exceeded") {
		t.Errorf("429 body = %q, want a rate limit error", rec.Body.String())
	}
	if calls != 2 {
		t.Errorf("next called %d times, want 2", calls)
	}

	// After one token refills, the next request is allowed again.
	advance(time.Second)
	rec = httptest.NewRecorder()
	m.ServeHTTP(rec, newReq())
	if rec.Code != http.StatusOK {
		t.Errorf("after refill status = %d, want 200", rec.Code)
	}
}

func TestRateLimitSeparatesClients(t *testing.T) {
	var calls int
	m := newRateLimitMiddleware(60, 1, okHandler(&calls))
	clock, _ := fixedClock(time.Unix(1000, 0))
	m.now = clock

	do := func(remote, xff, auth, apiKey string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/grants", nil)
		req.RemoteAddr = remote
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if apiKey != "" {
			req.Header.Set("X-API-Key", apiKey)
		}
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, req)
		return rec.Code
	}

	// Same IP shares one bucket; a different IP has its own.
	if code := do("198.51.100.1:1111", "", "", ""); code != http.StatusOK {
		t.Fatalf("first IP request = %d, want 200", code)
	}
	if code := do("198.51.100.1:2222", "", "", ""); code != http.StatusTooManyRequests {
		t.Errorf("second request from same IP = %d, want 429", code)
	}
	if code := do("198.51.100.1:1111", "198.51.100.2, 10.0.0.1", "", ""); code != http.StatusOK {
		t.Errorf("request from forwarded IP = %d, want 200", code)
	}
	// Tokens get their own bucket regardless of IP, and are isolated from each other.
	if code := do("198.51.100.1:1111", "", "Bearer token-one", ""); code != http.StatusOK {
		t.Errorf("first bearer token request = %d, want 200", code)
	}
	if code := do("198.51.100.9:1111", "", "Bearer token-one", ""); code != http.StatusTooManyRequests {
		t.Errorf("same bearer token from another IP = %d, want 429", code)
	}
	if code := do("198.51.100.1:1111", "", "", "key-two"); code != http.StatusOK {
		t.Errorf("first API key request = %d, want 200", code)
	}
	if code := do("198.51.100.1:1111", "", "", "key-three"); code != http.StatusOK {
		t.Errorf("different API key = %d, want 200", code)
	}
}

func TestRateLimitExemptPaths(t *testing.T) {
	var calls int
	m := newRateLimitMiddleware(60, 1, okHandler(&calls))
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		for i := 0; i < 5; i++ {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.RemoteAddr = "203.0.113.7:1234"
			rec := httptest.NewRecorder()
			m.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s request %d: status = %d, want 200", path, i+1, rec.Code)
			}
		}
	}
	if calls != 15 {
		t.Errorf("next called %d times, want 15", calls)
	}
}

func TestRateLimitThroughRoutesWithCORS(t *testing.T) {
	srv := New(nil).WithRateLimit(6000, 2)
	h := srv.RoutesWithCORS([]string{"https://app.example"}, 5)

	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
		req.RemoteAddr = "203.0.113.20:1234"
		req.Header.Set("Origin", "https://app.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := do(); rec.Code != http.StatusOK {
		t.Fatalf("request 1 status = %d, want 200", rec.Code)
	}
	if rec := do(); rec.Code != http.StatusOK {
		t.Fatalf("request 2 status = %d, want 200", rec.Code)
	}
	rec := do()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request 3 status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 response missing Retry-After")
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("429 Access-Control-Allow-Origin = %q, want https://app.example", got)
	}
}

func TestRateLimitDisabledByDefault(t *testing.T) {
	srv := New(nil)
	h := srv.RoutesWithCORS(nil)
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
		req.RemoteAddr = "203.0.113.21:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, rec.Code)
		}
	}
}
