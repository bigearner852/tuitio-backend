package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/tetedu/tuitio-backend/internal/httpx"
	"github.com/tetedu/tuitio-backend/internal/log"
)

// statusRecorder is an alias for the shared httpx wrapper, which records the
// response status code while preserving Flusher, Hijacker and ReadFrom.
type statusRecorder = httpx.ResponseWriter

// RequestIDMiddleware assigns (or forwards) a request id, stores it in the
// request context, and echoes it back as the X-Request-Id header so clients can
// correlate their request with server-side logs.
func (s *Server) RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			id = log.NewRequestID()
		}
		r = r.WithContext(log.WithRequestID(r.Context(), id))
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r)
	})
}

// SecurityHeadersMiddleware sets a standard set of hardening headers on every
// response so a browser client gets safe defaults even if it never checks
// them. These are static across the whole API (there is no inline script or
// cross-origin embedding to special-case), so one shared set covers every
// route.
func (s *Server) SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'")
		next.ServeHTTP(w, r)
	})
}

// LoggingMiddleware emits one structured line per request carrying the request
// id, method, path, status, and duration.
func (s *Server) LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := httpx.New(w)
		next.ServeHTTP(rec, r)
		slog.Default().InfoContext(r.Context(), "http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.Status(),
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}
