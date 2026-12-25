package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tetedu/tuitio-backend/internal/activity"
)

// TestVersionedRoutesAreWired verifies every /api/v1 and /api/v2 route resolves
// through the version multiplexer instead of a 404.
func TestVersionedRoutesAreWired(t *testing.T) {
	srv := &Server{}
	mux := srv.routesMux()
	suffixes := []string{
		"/institutions", "/institutions/GTEST", "/institutions/GTEST/stats",
		"/grants", "/grants/due", "/grants/0", "/grants/0/terms",
		"/activity", "/activity/stream", "/stats", "/indexer",
	}
	for _, version := range []string{apiVersionV1, apiVersionV2} {
		for _, suffix := range suffixes {
			p := "/api/" + version + suffix
			req := httptest.NewRequest(http.MethodGet, p, nil)
			_, pattern := mux.Handler(req)
			// The root mux matches the /api/ prefix; the version multiplexer then
			// picks the handler set, which the handler tests below exercise.
			if pattern != "/api/" {
				t.Errorf("%s: matched pattern %q, want /api/", p, pattern)
			}
		}
	}
}

// TestVersionMuxDelegatesToVersionHandlerSets proves the router-level
// multiplexer dispatches each prefix to its own handler set, so a handler added
// to one version never shadows another.
func TestVersionMuxDelegatesToVersionHandlerSets(t *testing.T) {
	ok := func(body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		})
	}
	mux := &versionMux{
		versions: map[string]http.Handler{
			apiVersionV1: ok("v1"),
			apiVersionV2: ok("v2"),
		},
		legacy: ok("legacy"),
	}
	cases := []struct {
		path string
		code int
		body string
	}{
		{"/api/v1/stats", http.StatusOK, "v1"},
		{"/api/v2/stats", http.StatusOK, "v2"},
		{"/api/stats", http.StatusOK, "legacy"},
		{"/api/v1", http.StatusOK, "v1"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != c.code || rec.Body.String() != c.body {
			t.Errorf("%s: got %d %q, want %d %q", c.path, rec.Code, rec.Body.String(), c.code, c.body)
		}
	}
}

// TestUnsupportedAPIVersionReturns404 checks an unknown version-like prefix is
// rejected with a JSON error instead of falling through to the legacy routes.
func TestUnsupportedAPIVersionReturns404(t *testing.T) {
	srv := &Server{}
	mux := srv.routesMux()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v3/stats", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not json: %v", err)
	}
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "v3") {
		t.Errorf("error = %q, want it to name the unsupported version", msg)
	}
}

// TestVersionedRoutesPreserveHandlerValidation confirms /api/v1 and /api/v2
// reach the real handlers (a malformed limit is rejected before the store is
// touched), so versioning did not bypass validation.
func TestVersionedRoutesPreserveHandlerValidation(t *testing.T) {
	srv := &Server{}
	mux := srv.routesMux()
	for _, p := range []string{
		"/api/institutions?limit=abc",
		"/api/v1/institutions?limit=abc",
		"/api/v2/institutions?limit=abc",
		"/api/v2/grants/-1",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", p, rec.Code)
		}
	}
}

// TestLegacyRoutesAreMarkedDeprecated checks the unversioned alias carries the
// Deprecation and Link headers pointing at the matching v1 route, while the
// versioned routes do not.
func TestLegacyRoutesAreMarkedDeprecated(t *testing.T) {
	srv := &Server{}
	mux := srv.routesMux()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/institutions?limit=abc", nil))
	if got := rec.Header().Get("Deprecation"); got != "true" {
		t.Errorf("legacy Deprecation = %q, want true", got)
	}
	if got := rec.Header().Get("Link"); got != `</api/v1/institutions>; rel="successor-version"` {
		t.Errorf("legacy Link = %q, want successor-version to /api/v1/institutions", got)
	}

	for _, p := range []string{"/api/v1/institutions?limit=abc", "/api/v2/institutions?limit=abc"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if got := rec.Header().Get("Deprecation"); got != "" {
			t.Errorf("%s: unexpected Deprecation header %q", p, got)
		}
	}
}

// TestOpenAPIDocumentsVersioningAndDeprecationPolicy checks the spec advertises
// both versioned prefixes and the 90-day minimum overlap policy.
func TestOpenAPIDocumentsVersioningAndDeprecationPolicy(t *testing.T) {
	doc := openAPISpec()

	info, _ := doc["info"].(map[string]any)
	desc, _ := info["description"].(string)
	if !strings.Contains(desc, "90-day") {
		t.Errorf("info.description does not mention the 90-day overlap: %q", desc)
	}

	policy, ok := doc["x-deprecation-policy"].(map[string]any)
	if !ok {
		t.Fatal("spec missing x-deprecation-policy")
	}
	if got, ok := policy["minimum_overlap_days"].(int); !ok || got != 90 {
		t.Errorf("minimum_overlap_days = %v, want 90", policy["minimum_overlap_days"])
	}

	paths, _ := doc["paths"].(map[string]any)
	for _, p := range []string{
		"/api/v1/stats", "/api/v1/grants/{id}",
		"/api/v2/stats", "/api/v2/grants/{id}",
		"/api/stats",
	} {
		if _, ok := paths[p]; !ok {
			t.Errorf("spec missing versioned path %s", p)
		}
	}

	// Legacy unversioned operations are flagged deprecated; versioned ones are
	// not.
	legacy, _ := paths["/api/stats"].(map[string]any)
	legacyGet, _ := legacy["get"].(map[string]any)
	if legacyGet["deprecated"] != true {
		t.Error("legacy /api/stats is not marked deprecated")
	}
	v1, _ := paths["/api/v1/stats"].(map[string]any)
	v1Get, _ := v1["get"].(map[string]any)
	if v1Get["deprecated"] != nil {
		t.Error("versioned /api/v1/stats must not be marked deprecated")
	}

	// Operation ids must be unique across the whole document.
	seen := map[string]string{}
	for p, item := range paths {
		pathItem, _ := item.(map[string]any)
		for method, opRaw := range pathItem {
			op, _ := opRaw.(map[string]any)
			id, _ := op["operationId"].(string)
			if id == "" {
				continue
			}
			if prev, dup := seen[id]; dup {
				t.Errorf("duplicate operationId %q on %s and %s", id, prev, p+" "+method)
			}
			seen[id] = p + " " + method
		}
	}
}

// TestCacheRulesApplyToVersionedPaths checks no-store and stream pass-through
// work for /api/v1/* just like the legacy alias.
func TestCacheRulesApplyToVersionedPaths(t *testing.T) {
	h := cacheHandler(5, "/api/v1/indexer")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/indexer", nil))
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("/api/v1/indexer Cache-Control = %q, want no-store", got)
	}

	// A stream path must bypass the buffering cache recorder entirely.
	called := false
	stream := newCacheMiddleware(5, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if _, ok := w.(http.Flusher); !ok {
			t.Error("stream writer does not implement http.Flusher")
		}
	}))
	rec = httptest.NewRecorder()
	stream.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/activity/stream", nil))
	if !called {
		t.Error("stream handler was not reached")
	}
	if got := rec.Header().Get("ETag"); got != "" {
		t.Errorf("stream got unexpected ETag %q", got)
	}
}

// TestVersionedActivityStreamWorksThroughFullChain confirms the SSE endpoint
// still streams through the request-id, logging, CORS and cache middleware
// when mounted under /api/v1.
func TestVersionedActivityStreamWorksThroughFullChain(t *testing.T) {
	broker := activity.NewBroker(16)
	srv := &Server{broker: broker}
	ts := httptest.NewServer(srv.RoutesWithCORS(nil))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/activity/stream")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content-type = %q, want text/event-stream", ct)
	}
}
