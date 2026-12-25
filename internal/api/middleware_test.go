package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tetedu/tuitio-backend/internal/log"
)

func TestCSPHeaderOnEveryResponse(t *testing.T) {
	srv := &Server{store: nil}
	handler := srv.RoutesWithCORS(nil)
	for _, path := range []string{"/", "/healthz", "/openapi.json", "/metrics", "/does-not-exist"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Security-Policy"); got == "" {
			t.Errorf("GET %s missing Content-Security-Policy", path)
		}
	}
}

// TestRequestIDHeaderSet asserts the middleware assigns a fresh X-Request-Id when
// the client does not supply one.
func TestRequestIDHeaderSet(t *testing.T) {
	srv := &Server{store: nil}
	handler := srv.RoutesWithCORS(nil)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	id := rec.Header().Get("X-Request-Id")
	if id == "" {
		t.Fatal("X-Request-Id header not set")
	}
	if len(id) != 32 {
		t.Fatalf("expected 32-char request id, got %d: %q", len(id), id)
	}
}

// TestRequestIDForwarded asserts an incoming X-Request-Id is preserved and echoed
// back, so upstream proxies keep their correlation id.
func TestRequestIDForwarded(t *testing.T) {
	srv := &Server{store: nil}
	handler := srv.RoutesWithCORS(nil)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-Id", "upstream-42")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("X-Request-Id"); got != "upstream-42" {
		t.Fatalf("expected forwarded id upstream-42, got %q", got)
	}
}

func TestRequestIDCorrelatesAccessLog(t *testing.T) {
	old := log.Default()
	defer log.SetDefault(old)

	var logs bytes.Buffer
	log.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	srv := &Server{}
	handler := srv.RequestIDMiddleware(srv.LoggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("X-Request-Id", "trace-123")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("X-Request-Id"); got != "trace-123" {
		t.Fatalf("response request id = %q, want trace-123", got)
	}
	var record map[string]any
	if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
		t.Fatalf("decode access log: %v\n%s", err, logs.String())
	}
	if got := record["request_id"]; got != "trace-123" {
		t.Fatalf("access log request_id = %v, want trace-123", got)
	}
}
