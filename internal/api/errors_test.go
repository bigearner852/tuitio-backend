package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// assertProblem asserts an RFC 7807 problem details response: the status code,
// the content type, and the type/title/status/detail members. The detail
// substring is checked when non-empty.
func assertProblem(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantDetail string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body %s)", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	var p struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Status int    `json:"status"`
		Detail string `json:"detail"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode problem body %q: %v", rec.Body.String(), err)
	}
	if p.Type != "about:blank" {
		t.Errorf("type = %q, want about:blank", p.Type)
	}
	if wantTitle := http.StatusText(wantStatus); p.Title != wantTitle {
		t.Errorf("title = %q, want %q", p.Title, wantTitle)
	}
	if p.Status != wantStatus {
		t.Errorf("body status = %d, want %d", p.Status, wantStatus)
	}
	if p.Detail == "" {
		t.Error("problem body has empty detail")
	}
	if p.Error != p.Detail {
		t.Errorf("error extension = %q, want it to mirror detail %q", p.Error, p.Detail)
	}
	if wantDetail != "" && !strings.Contains(p.Detail, wantDetail) {
		t.Errorf("detail = %q, want it to contain %q", p.Detail, wantDetail)
	}
}

// TestErrorPathsValidation covers client-error paths that fail before a store
// round-trip: malformed JSON, missing required fields, and invalid query or
// path parameters.
func TestErrorPathsValidation(t *testing.T) {
	mux := New(nil).Routes()

	cases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantStatus int
		wantDetail string
	}{
		{"malformed json truncated", http.MethodPost, "/api/subscriptions", `{`, http.StatusBadRequest, "invalid JSON body"},
		{"malformed json garbage", http.MethodPost, "/api/subscriptions", `not json`, http.StatusBadRequest, "invalid JSON body"},
		{"malformed json wrong field type", http.MethodPost, "/api/subscriptions", `{"address":123}`, http.StatusBadRequest, "invalid JSON body"},
		{"missing address", http.MethodPost, "/api/subscriptions", `{}`, http.StatusBadRequest, "address is required"},
		{"missing target_id", http.MethodPost, "/api/subscriptions", `{"address":"G","target_type":"grant","channel":"sse"}`, http.StatusBadRequest, "target_id is required"},
		{"missing channel", http.MethodPost, "/api/subscriptions", `{"address":"G","target_type":"grant","target_id":"0"}`, http.StatusBadRequest, "channel must be webhook or sse"},
		{"webhook missing url", http.MethodPost, "/api/subscriptions", `{"address":"G","target_type":"grant","target_id":"0","channel":"webhook"}`, http.StatusBadRequest, "webhook_url is required"},
		{"unknown query param", http.MethodGet, "/api/grants?foo=bar", "", http.StatusBadRequest, "unknown query parameter: foo"},
		{"invalid limit non-numeric", http.MethodGet, "/api/grants?limit=abc", "", http.StatusBadRequest, "limit must be"},
		{"invalid cursor", http.MethodGet, "/api/grants?cursor=not-a-cursor", "", http.StatusBadRequest, "invalid cursor"},
		{"invalid due as_of", http.MethodGet, "/api/grants/due?as_of=soon", "", http.StatusBadRequest, "as_of"},
		{"negative due as_of", http.MethodGet, "/api/grants/due?as_of=-1", "", http.StatusBadRequest, "as_of"},
		{"invalid grant id", http.MethodGet, "/api/grants/abc", "", http.StatusBadRequest, "grant id"},
		{"invalid term index", http.MethodGet, "/api/grants/0/terms/abc", "", http.StatusBadRequest, "term index"},
		{"invalid subscription id", http.MethodDelete, "/api/subscriptions/abc", "", http.StatusBadRequest, "subscription id"},
		{"missing stream address", http.MethodGet, "/api/subscriptions/stream", "", http.StatusBadRequest, "address is required"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var req *http.Request
			if c.body != "" {
				req = httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(c.method, c.target, nil)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			assertProblem(t, rec, c.wantStatus, c.wantDetail)
		})
	}
}

// TestErrorPathsCrossOriginForbidden covers the access-control failure path:
// a browser preflight from an origin not on the allowlist is rejected with a
// 403 problem body and no allow-origin header.
func TestErrorPathsCrossOriginForbidden(t *testing.T) {
	h := New(nil).WithoutAuth().RoutesWithCORS([]string{"https://allowed.example"})

	req := httptest.NewRequest(http.MethodOptions, "/api/grants", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertProblem(t, rec, http.StatusForbidden, "origin not allowed")
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want empty for a rejected origin", got)
	}
}

// TestErrorPathsNotFound covers every endpoint that reports a missing resource.
func TestErrorPathsNotFound(t *testing.T) {
	srv := newTestServer(t)
	t.Cleanup(srv.store.Close)
	mux := srv.Routes()

	cases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantDetail string
	}{
		{"unknown institution", http.MethodGet, "/api/institutions/UNKNOWN", "", "institution not found"},
		{"unknown institution stats", http.MethodGet, "/api/institutions/UNKNOWN/stats", "", "institution not found"},
		{"unknown institution grants", http.MethodGet, "/api/institutions/UNKNOWN/grants", "", "institution not found"},
		{"unknown grant", http.MethodGet, "/api/grants/999", "", "grant not found"},
		{"unknown grant terms", http.MethodGet, "/api/grants/999/terms", "", "grant not found"},
		{"unknown term", http.MethodGet, "/api/grants/0/terms/99", "", "term not found"},
		{"unknown subscription delete", http.MethodDelete, "/api/subscriptions/999", "", "subscription not found"},
		{"subscription unknown grant", http.MethodPost, "/api/subscriptions", `{"address":"G","target_type":"grant","target_id":"999","channel":"sse"}`, "grant not found"},
		{"subscription unknown institution", http.MethodPost, "/api/subscriptions", `{"address":"G","target_type":"institution","target_id":"NOPE","channel":"sse"}`, "institution not found"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var req *http.Request
			if c.body != "" {
				req = httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(c.method, c.target, nil)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			assertProblem(t, rec, http.StatusNotFound, c.wantDetail)
		})
	}
}

// TestErrorPathsDatabaseFailure covers handlers that fail when the database is
// unavailable. A closed pool fails every query, which exercises the same
// internal-error branch as an unreachable database without stopping Postgres.
func TestErrorPathsDatabaseFailure(t *testing.T) {
	srv := newTestServer(t)
	t.Cleanup(srv.store.Close)
	mux := srv.Routes()
	srv.store.Close()

	// Liveness reports the database failure as 503, not 500.
	t.Run("healthz", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		assertProblem(t, rec, http.StatusServiceUnavailable, "database unavailable")
	})

	cases := []struct {
		name   string
		method string
		target string
		body   string
	}{
		{"list institutions", http.MethodGet, "/api/institutions", ""},
		{"get institution", http.MethodGet, "/api/institutions/GSCHOOL", ""},
		{"institution stats", http.MethodGet, "/api/institutions/GSCHOOL/stats", ""},
		{"institution grants", http.MethodGet, "/api/institutions/GSCHOOL/grants", ""},
		{"list grants", http.MethodGet, "/api/grants", ""},
		{"due terms", http.MethodGet, "/api/grants/due", ""},
		{"get grant", http.MethodGet, "/api/grants/0", ""},
		{"list terms", http.MethodGet, "/api/grants/0/terms", ""},
		{"get term", http.MethodGet, "/api/grants/0/terms/0", ""},
		{"list activity", http.MethodGet, "/api/activity", ""},
		{"list subscriptions", http.MethodGet, "/api/subscriptions", ""},
		{"create subscription", http.MethodPost, "/api/subscriptions", `{"address":"G","target_type":"grant","target_id":"0","channel":"sse"}`},
		{"delete subscription", http.MethodDelete, "/api/subscriptions/1", ""},
		{"stats", http.MethodGet, "/api/stats", ""},
		{"indexer status", http.MethodGet, "/api/indexer", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var req *http.Request
			if c.body != "" {
				req = httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(c.method, c.target, nil)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			assertProblem(t, rec, http.StatusInternalServerError, "internal error")
		})
	}
}
