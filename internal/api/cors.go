package api

import (
	"net/http"
	"net/url"
	"strings"
)

// corsMiddleware handles cross-origin requests from configured origins.
// With no ALLOWED_ORIGINS set, no CORS headers are emitted and browsers
// treat the API as same-origin only.
//
// Configured patterns may be exact origins ("https://app.example.com",
// "http://localhost:3000") or wildcard subdomain patterns
// ("https://*.example.com"). Wildcards match one or more subdomain labels
// only: "https://*.example.com" matches "https://app.example.com" and
// "https://a.b.example.com", but not "https://example.com" or
// "https://evil-example.com". The opaque "null" origin is always rejected.
type corsMiddleware struct {
	patterns []originPattern
	next     http.Handler
}

type originPattern struct {
	scheme   string
	host     string // exact host, or base host when wildcard is set
	port     string // empty means the scheme's default port
	wildcard bool
}

type parsedOrigin struct {
	scheme string
	host   string
	port   string
}

func newCORSMiddleware(origins []string, next http.Handler) *corsMiddleware {
	patterns := make([]originPattern, 0, len(origins))
	for _, raw := range origins {
		if p, ok := parseOriginPattern(raw); ok {
			patterns = append(patterns, p)
		}
	}
	return &corsMiddleware{patterns: patterns, next: next}
}

// parseOriginPattern parses one configured origin. Invalid entries, including
// the opaque "null" origin, are ignored rather than opening the policy.
func parseOriginPattern(raw string) (originPattern, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "null") {
		return originPattern{}, false
	}
	// Be forgiving of a trailing slash in configuration; browser Origin
	// headers never include one, but .env files often do.
	raw = strings.TrimSuffix(raw, "/")

	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return originPattern{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := normalizePort(scheme, u.Port())
	if host == "" {
		return originPattern{}, false
	}

	p := originPattern{scheme: scheme, host: host, port: port}
	if strings.HasPrefix(host, "*.") {
		base := strings.TrimPrefix(host, "*.")
		// A wildcard must cover a real domain, not a bare TLD or another
		// wildcard, and cannot appear anywhere except the leftmost label.
		if base == "" || strings.Contains(base, "*") || !strings.Contains(base, ".") {
			return originPattern{}, false
		}
		p.host = base
		p.wildcard = true
	} else if strings.Contains(host, "*") {
		return originPattern{}, false
	}
	return p, true
}

// parseOrigin parses an Origin header value. It rejects opaque ("null"),
// malformed, and non-origin values (paths, credentials, queries).
func parseOrigin(raw string) (parsedOrigin, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "null") {
		return parsedOrigin{}, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return parsedOrigin{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.Contains(host, "*") {
		return parsedOrigin{}, false
	}
	return parsedOrigin{
		scheme: scheme,
		host:   host,
		port:   normalizePort(scheme, u.Port()),
	}, true
}

// normalizePort treats the default port for a scheme as no port so
// "https://example.com" and "https://example.com:443" compare equal.
func normalizePort(scheme, port string) string {
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		return ""
	}
	return port
}

func (p originPattern) matches(o parsedOrigin) bool {
	if p.scheme != o.scheme || p.port != o.port {
		return false
	}
	if !p.wildcard {
		return p.host == o.host
	}
	// Require a dot boundary and a non-empty subdomain label so lookalike
	// hosts such as "evil-example.com" or "example.com" never match.
	suffix := "." + p.host
	return strings.HasSuffix(o.host, suffix) && len(o.host) > len(suffix)
}

func (m *corsMiddleware) allowedOrigin(origin string) bool {
	o, ok := parseOrigin(origin)
	if !ok {
		return false
	}
	for _, p := range m.patterns {
		if p.matches(o) {
			return true
		}
	}
	return false
}

func (m *corsMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	allowed := m.allowedOrigin(origin)
	if allowed {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Request-Id")
		w.Header().Set("Access-Control-Expose-Headers", "X-Request-Id")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if reqHeaders := strings.TrimSpace(r.Header.Get("Access-Control-Request-Headers")); reqHeaders != "" {
			w.Header().Set("Access-Control-Allow-Headers", reqHeaders)
		}
	}
	if r.Method == http.MethodOptions {
		// Preflight: answer only allowed origins requesting an allowed
		// method; everything else gets the browser's default rejection.
		if !allowed {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if method := r.Header.Get("Access-Control-Request-Method"); method != "" &&
			method != http.MethodGet && method != http.MethodOptions {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		writeError(w, http.StatusForbidden, "origin not allowed")
		return
	}
	m.next.ServeHTTP(w, r)
}

// RoutesWithCORS wraps the mux with request-id assignment, structured request
// logging, CORS handling, gzip compression and short-lived ETag caching for the
// given allowed origins. The request-id middleware is outermost so the id is on the context
// for everything inside it. maxAge is optional; when omitted the default of
// defaultCacheMaxAge seconds applies.
func (s *Server) RoutesWithCORS(origins []string, maxAge ...int) http.Handler {
	return NewHandler(s, origins, maxAge...)
}

// NewHandler assembles the HTTP handler stack used by the API commands.
// maxAge is optional; when omitted the default of defaultCacheMaxAge applies.
func NewHandler(s *Server, origins []string, maxAge ...int) http.Handler {
	age := defaultCacheMaxAge
	if len(maxAge) > 0 {
		age = maxAge[0]
	}
	var handler http.Handler = newCORSMiddleware(origins, newCacheMiddleware(age, s.Routes()))
	// Auth sits inside request-id/logging (so a rejected request is still
	// logged) but outside CORS and the cache, so a conditional request can
	// never receive a 304 for an endpoint it is not allowed to read.
	handler = s.AuthMiddleware(handler)
	handler = s.SecurityHeadersMiddleware(handler)
	handler = s.LoggingMiddleware(handler)
	handler = s.RequestIDMiddleware(handler)
	return handler
}

type cspHandler struct{ next http.Handler }

func cspMiddleware(next http.Handler) http.Handler { return &cspHandler{next: next} }

func (h *cspHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	policy := "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	if r.URL.Path == "/openapi.json" {
		// The JSON document is not rendered; it remains restricted from all
		// active and framing contexts.
		policy = "default-src 'none'; frame-ancestors 'none'; base-uri 'none'"
	}
	w.Header().Set("Content-Security-Policy", policy)
	h.next.ServeHTTP(w, r)
}
