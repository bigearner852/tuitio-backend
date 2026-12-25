package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func corsServer(origins []string) http.Handler {
	srv := &Server{store: nil}
	return srv.RoutesWithCORS(origins)
}

// TestCORSOriginValidation is table-driven over the simple-request path:
// allowed origins get the exact origin echoed back (never a wildcard), and
// every unlisted or malformed origin gets no CORS headers at all.
func TestCORSOriginValidation(t *testing.T) {
	tests := []struct {
		name       string
		configured []string
		origin     string
		wantAllow  bool
	}{
		{
			name:       "exact origin allowed",
			configured: []string{"https://app.example.com"},
			origin:     "https://app.example.com",
			wantAllow:  true,
		},
		{
			name:       "exact origin with configured port allowed",
			configured: []string{"http://localhost:3000"},
			origin:     "http://localhost:3000",
			wantAllow:  true,
		},
		{
			name:       "unlisted origin blocked",
			configured: []string{"https://app.example.com"},
			origin:     "https://evil.example.net",
			wantAllow:  false,
		},
		{
			name:       "scheme mismatch blocked",
			configured: []string{"https://app.example.com"},
			origin:     "http://app.example.com",
			wantAllow:  false,
		},
		{
			name:       "port mismatch blocked",
			configured: []string{"http://localhost:3000"},
			origin:     "http://localhost:3001",
			wantAllow:  false,
		},
		{
			name:       "default port present blocked when configured without port",
			configured: []string{"https://app.example.com"},
			origin:     "https://app.example.com:8443",
			wantAllow:  false,
		},
		{
			name:       "configured default port matches omitted default port",
			configured: []string{"https://app.example.com:443"},
			origin:     "https://app.example.com",
			wantAllow:  true,
		},
		{
			name:       "null origin blocked",
			configured: []string{"https://app.example.com"},
			origin:     "null",
			wantAllow:  false,
		},
		{
			name:       "null origin blocked even if configured",
			configured: []string{"null"},
			origin:     "null",
			wantAllow:  false,
		},
		{
			name:       "wildcard subdomain allowed",
			configured: []string{"https://*.example.com"},
			origin:     "https://app.example.com",
			wantAllow:  true,
		},
		{
			name:       "nested wildcard subdomain allowed",
			configured: []string{"https://*.example.com"},
			origin:     "https://a.b.example.com",
			wantAllow:  true,
		},
		{
			name:       "wildcard does not match apex domain",
			configured: []string{"https://*.example.com"},
			origin:     "https://example.com",
			wantAllow:  false,
		},
		{
			name:       "wildcard does not match lookalike suffix",
			configured: []string{"https://*.example.com"},
			origin:     "https://evil-example.com",
			wantAllow:  false,
		},
		{
			name:       "wildcard does not match lookalike prefix attack",
			configured: []string{"https://*.example.com"},
			origin:     "https://app.example.com.evil.net",
			wantAllow:  false,
		},
		{
			name:       "wildcard respects scheme",
			configured: []string{"https://*.example.com"},
			origin:     "http://app.example.com",
			wantAllow:  false,
		},
		{
			name:       "wildcard with port matches same port",
			configured: []string{"http://*.example.com:3000"},
			origin:     "http://app.example.com:3000",
			wantAllow:  true,
		},
		{
			name:       "wildcard with port rejects different port",
			configured: []string{"http://*.example.com:3000"},
			origin:     "http://app.example.com:4000",
			wantAllow:  false,
		},
		{
			name:       "missing origin gets no headers",
			configured: []string{"https://app.example.com"},
			origin:     "",
			wantAllow:  false,
		},
		{
			name:       "origin with path rejected",
			configured: []string{"https://app.example.com"},
			origin:     "https://app.example.com/path",
			wantAllow:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := corsServer(tc.configured)
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			got := rec.Header().Get("Access-Control-Allow-Origin")
			if tc.wantAllow {
				if got != tc.origin {
					t.Errorf("allow-origin = %q, want %q", got, tc.origin)
				}
				if got == "*" {
					t.Errorf("allow-origin must never be a wildcard, got %q", got)
				}
				if rec.Header().Get("Vary") != "Origin" {
					t.Errorf("Vary = %q, want Origin", rec.Header().Get("Vary"))
				}
				if rec.Header().Get("Access-Control-Allow-Methods") != "GET, OPTIONS" {
					t.Errorf("allow-methods = %q", rec.Header().Get("Access-Control-Allow-Methods"))
				}
				return
			}
			if got != "" {
				t.Errorf("allow-origin leaked for blocked origin: %q", got)
			}
			for _, header := range []string{
				"Access-Control-Allow-Methods",
				"Access-Control-Allow-Headers",
				"Access-Control-Max-Age",
				"Vary",
			} {
				if v := rec.Header().Get(header); v != "" {
					t.Errorf("blocked origin got %s: %q", header, v)
				}
			}
		})
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "X-Request-Id" {
		t.Errorf("expose-headers = %q, want X-Request-Id", got)
	}
}

// TestCORSPreflightAllowedOrigin checks the complete set of preflight headers
// for an allowed origin, including optional requested headers.
func TestCORSPreflightAllowedOrigin(t *testing.T) {
	h := corsServer([]string{"https://app.example.com"})
	req := httptest.NewRequest(http.MethodOptions, "/api/grants", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "Accept, X-Request-Id")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Errorf("allow-origin = %q", got)
	}
	if got := rec.Header().Get("Vary"); got != "Origin" {
		t.Errorf("Vary = %q, want Origin", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "GET, OPTIONS" {
		t.Errorf("allow-methods = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Max-Age"); got != "86400" {
		t.Errorf("max-age = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Accept, X-Request-Id" {
		t.Errorf("allow-headers = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("credentials header must not be set: %q", got)
	}
}

func TestCORSPreflightUnknownOriginIsForbidden(t *testing.T) {
	h := corsServer([]string{"https://app.example.com"})
	req := httptest.NewRequest(http.MethodOptions, "/api/grants", nil)
	req.Header.Set("Origin", "https://evil.example.net")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("preflight status = %d, want 403", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("blocked preflight leaked allow-origin: %q", got)
	}
}

func TestCORSPreflightNullOriginIsForbidden(t *testing.T) {
	h := corsServer([]string{"https://*.example.com"})
	req := httptest.NewRequest(http.MethodOptions, "/api/grants", nil)
	req.Header.Set("Origin", "null")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("preflight status = %d, want 403", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("null origin leaked allow-origin: %q", got)
	}
}

func TestCORSPreflightWildcardSubdomainAllowed(t *testing.T) {
	h := corsServer([]string{"https://*.example.com"})
	req := httptest.NewRequest(http.MethodOptions, "/api/grants", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Errorf("allow-origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "GET, POST, DELETE, OPTIONS" {
		t.Errorf("allow-methods = %q, want POST to be allowed", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Content-Type, X-Request-Id" {
		t.Errorf("allow-headers = %q, want Content-Type and X-Request-Id", got)
	}
}

func TestCORSPreflightDisallowedMethodIsForbidden(t *testing.T) {
	h := corsServer([]string{"https://app.example.com"})
	req := httptest.NewRequest(http.MethodOptions, "/api/grants", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "DELETE")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("preflight status = %d, want 403", rec.Code)
	}
}

func TestCORSPreflightMissingOriginIsForbidden(t *testing.T) {
	h := corsServer([]string{"https://app.example.com"})
	req := httptest.NewRequest(http.MethodOptions, "/api/grants", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("preflight status = %d, want 403", rec.Code)
	}
}

// TestCORSNoOriginsConfiguredEmitsNothing pins the default-deny behavior when
// ALLOWED_ORIGINS is empty.
func TestCORSNoOriginsConfiguredEmitsNothing(t *testing.T) {
	h := corsServer(nil)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Origin", "https://app.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("allow-origin emitted with no configuration: %q", got)
	}
}

// TestCORSConfiguredOriginsTrimmed verifies whitespace around comma-separated
// config values does not break matching.
func TestCORSConfiguredOriginsTrimmed(t *testing.T) {
	h := corsServer([]string{"  https://app.example.com  ", " https://*.example.org/ "})
	for _, origin := range []string{"https://app.example.com", "https://sub.example.org"} {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("origin %q: allow-origin = %q", origin, got)
		}
	}
}
