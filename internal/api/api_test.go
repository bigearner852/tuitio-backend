package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/tetedu/tuitio-backend/internal/activity"
	"github.com/tetedu/tuitio-backend/internal/store"
)

// TestRoutesAreWired verifies every advertised route resolves to a handler
// rather than a 404 from an unregistered pattern.
func TestRoutesAreWired(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.routesMux()
	paths := []string{
		"/healthz", "/readyz", "/api/institutions", "/api/institutions/GTEST",
		"/api/institutions/GTEST/stats",
		"/api/institutions/GTEST/grants",
		"/api/grants", "/api/grants/due", "/api/grants/0", "/api/grants/0/terms",
		"/api/activity", "/api/activity/stream", "/api/stats",
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		_, pattern := mux.Handler(req)
		if pattern == "" {
			t.Errorf("%s: no route registered", p)
		}
	}
}

// TestUnknownQueryParamRejected asserts a typo'd or unrecognized query
// parameter fails loudly with 400 instead of being silently ignored.
func TestUnknownQueryParamRejected(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.routesMux()

	paths := []string{
		"/api/institutions?limti=5",
		"/api/institutions/GTEST?foo=bar",
		"/api/institutions/GTEST/stats?foo=bar",
		"/api/grants?institutons=GTEST",
		"/api/grants/due?asof=5000",
		"/api/grants/0?foo=bar",
		"/api/grants/0/terms?foo=bar",
		"/api/activity?foo=bar",
		"/api/activity/stream?foo=bar",
		"/api/stats?foo=bar",
		"/api/indexer?foo=bar",
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", p, rec.Code)
		}
	}
}

// TestKnownQueryParamsAccepted asserts the allowlist does not reject the
// documented parameters for a filtered list endpoint.
func TestKnownQueryParamsAccepted(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/grants?sponsor=S&institution=I&status=active&limit=10&cursor=c", nil)
	rec := httptest.NewRecorder()
	if !allowQueryParams(rec, req, "sponsor", "institution", "status", "limit", "cursor") {
		t.Fatalf("documented query params rejected: %s", rec.Body.String())
	}
}

// newTestServer boots a throwaway Postgres, seeds it with an institution and
// a couple of grants/terms, and returns an API server backed by it.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	// One port per test file, because `go test ./...` runs packages in
	// parallel: 9876 store, 9877 indexer/live, 9878-9879 indexer/recovery,
	// 9881 reconcile, 9882 here.
	cfg := embeddedpostgres.DefaultConfig().
		RuntimePath(dir).
		DataPath(dir + "/data").
		Username("tuitio").Password("tuitio").Database("tuitio").
		Port(9882).
		Logger(io.Discard)
	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })

	st, err := store.Connect(context.Background(), "postgres://tuitio:tuitio@localhost:9882/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	events := []store.Applied{
		{Event: "institution_registered", Ledger: 100, TxHash: "tx1", Contract: "registry", Decoded: store.UpsertInstitution{
			Address: "GSCHOOL", Payout: "GSCHOOL", Name: "Kigali Technical College", Country: "RW", Status: "verified", RegisteredAt: 1000,
		}},
		{Event: "grant_created", Ledger: 102, TxHash: "tx3", Contract: "escrow", Decoded: store.UpsertGrant{
			GrantID: 0, Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 3, CreatedAt: 2000,
		}},
		{Event: "grant_created", Ledger: 103, TxHash: "tx4", Contract: "escrow", Decoded: store.UpsertGrant{
			GrantID: 1, Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 2, CreatedAt: 2100,
		}},
		{Event: "term_attested", Ledger: 104, TxHash: "tx5", Contract: "escrow", Decoded: store.UpsertTerm{
			GrantID: 0, TermIndex: 0, Status: "released", AttestedAt: 3000, ReleaseAfter: 3600,
		}},
		{Event: "term_attested", Ledger: 105, TxHash: "tx6", Contract: "escrow", Decoded: store.UpsertTerm{
			GrantID: 1, TermIndex: 0, Status: "disputed", AttestedAt: 3100, ReleaseAfter: 3700,
		}},
	}
	if err := st.Apply(context.Background(), events, 105); err != nil {
		t.Fatalf("apply: %v", err)
	}
	return New(st)
}

// TestInstitutionGrantsHandler verifies the resource-shaped listing returns
// only the named institution's grants, in the same envelope and order as
// /api/grants?institution=..., and that its cursor can be followed.
func TestInstitutionGrantsHandler(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	get := func(target string) (*httptest.ResponseRecorder, struct {
		Items      []store.Grant `json:"items"`
		NextCursor string        `json:"next_cursor"`
		NextURL    string        `json:"next_url"`
	}) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		var body struct {
			Items      []store.Grant `json:"items"`
			NextCursor string        `json:"next_cursor"`
			NextURL    string        `json:"next_url"`
		}
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("%s: decode: %v", target, err)
			}
		}
		return rec, body
	}

	rec, body := get("/api/institutions/GSCHOOL/grants")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(body.Items))
	}
	// Newest first, matching GET /api/grants.
	if body.Items[0].GrantID != 1 || body.Items[1].GrantID != 0 {
		t.Errorf("order = [%d %d], want [1 0]", body.Items[0].GrantID, body.Items[1].GrantID)
	}
	for _, g := range body.Items {
		if g.Institution != "GSCHOOL" {
			t.Errorf("grant %d institution = %q, want GSCHOOL", g.GrantID, g.Institution)
		}
	}
	if body.NextCursor != "" || body.NextURL != "" {
		t.Errorf("single page returned next_cursor = %q, next_url = %q", body.NextCursor, body.NextURL)
	}

	// limit=1 pages, and the next_url yields the remaining grant.
	rec, body = get("/api/institutions/GSCHOOL/grants?limit=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=1: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(body.Items) != 1 || body.Items[0].GrantID != 1 {
		t.Fatalf("limit=1: items = %+v, want grant 1", body.Items)
	}
	if body.NextCursor == "" || body.NextURL == "" {
		t.Fatalf("limit=1: next_cursor = %q, next_url = %q, want both set", body.NextCursor, body.NextURL)
	}
	rec, body = get(body.NextURL)
	if rec.Code != http.StatusOK {
		t.Fatalf("next page: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(body.Items) != 1 || body.Items[0].GrantID != 0 {
		t.Fatalf("next page: items = %+v, want grant 0", body.Items)
	}

	// ?status= filters the same way as /api/grants.
	rec, body = get("/api/institutions/GSCHOOL/grants?status=disputed")
	if rec.Code != http.StatusOK || len(body.Items) != 0 {
		t.Errorf("status=disputed: code = %d, items = %d, want 200 and 0", rec.Code, len(body.Items))
	}

	// Malformed paging input is a client error before any store query.
	rec, _ = get("/api/institutions/GSCHOOL/grants?cursor=not-a-cursor")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad cursor: status = %d, want 400", rec.Code)
	}
	rec, _ = get("/api/institutions/GSCHOOL/grants?limit=abc")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad limit: status = %d, want 400", rec.Code)
	}

	// An unknown address is a missing resource, not an institution with no grants.
	rec, _ = get("/api/institutions/UNKNOWN/grants")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown institution: status = %d, want 404", rec.Code)
	}
}

// TestInstitutionStatsHandler verifies the per-school stats endpoint aggregates
// grants and terms in one query and reports the expected totals.
func TestInstitutionStatsHandler(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	req := httptest.NewRequest(http.MethodGet, "/api/institutions/GSCHOOL/stats", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var st store.InstitutionStats
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.Address != "GSCHOOL" {
		t.Errorf("address = %q, want GSCHOOL", st.Address)
	}
	if st.GrantsTotal != 2 {
		t.Errorf("grants_total = %d, want 2", st.GrantsTotal)
	}
	if st.TermsReleased != 1 {
		t.Errorf("terms_released = %d, want 1", st.TermsReleased)
	}
	if st.TermsRefunded != 0 {
		t.Errorf("terms_refunded = %d, want 0", st.TermsRefunded)
	}
	if st.TotalReleased != 500000000 {
		t.Errorf("total_released = %d, want 500000000", st.TotalReleased)
	}
	// grant 1 term 0 is disputed; grant 0 term 0 is released -> 1 of 2 terms disputed.
	if st.DisputeRate != 0.5 {
		t.Errorf("dispute_rate = %v, want 0.5", st.DisputeRate)
	}
}

// TestDueTermsHandler verifies the settlement-queue endpoint returns the
// {items, as_of} envelope, honours ?as_of= as the time basis, and rejects a
// malformed timestamp. It boots its own store so it can seed a due grant
// without perturbing the counts the shared fixture's tests assert.
func TestDueTermsHandler(t *testing.T) {
	dir := t.TempDir()
	cfg := embeddedpostgres.DefaultConfig().
		RuntimePath(dir).DataPath(dir + "/data").
		Username("tuitio").Password("tuitio").Database("tuitio").
		Port(9882).Logger(io.Discard)
	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })

	st, err := store.Connect(context.Background(), "postgres://tuitio:tuitio@localhost:9882/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	events := []store.Applied{
		{Event: "institution_registered", Ledger: 1, TxHash: "i1", Contract: "registry", Decoded: store.UpsertInstitution{
			Address: "GSCHOOL", Payout: "GSCHOOL", Name: "Kigali Technical College", Country: "RW", Status: "verified", RegisteredAt: 10,
		}},
		{Event: "grant_created", Ledger: 2, TxHash: "g0", Contract: "escrow", Decoded: store.UpsertGrant{
			GrantID: 0, Sponsor: "GSP", Beneficiary: "GST", Institution: "GSCHOOL", Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 3, CreatedAt: 100,
		}},
		{Event: "term_attested", Ledger: 3, TxHash: "t0", Contract: "escrow", Decoded: store.UpsertTerm{
			GrantID: 0, TermIndex: 0, Status: "attested", AttestedAt: 200, ReleaseAfter: 1000,
		}},
	}
	if err := st.Apply(context.Background(), events, 3); err != nil {
		t.Fatalf("apply: %v", err)
	}
	mux := New(st).Routes()

	// as_of well past the window: the one attested grant is due, and as_of echoes back.
	req := httptest.NewRequest(http.MethodGet, "/api/grants/due?as_of=5000", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []store.DueTerm `json:"items"`
		AsOf  int64           `json:"as_of"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.AsOf != 5000 {
		t.Errorf("as_of = %d, want 5000", body.AsOf)
	}
	if len(body.Items) != 1 || body.Items[0].GrantID != 0 || body.Items[0].ReleaseAfter != 1000 {
		t.Fatalf("items = %+v, want one due grant 0", body.Items)
	}

	// as_of before the window closes: the queue is empty but still well-formed.
	req = httptest.NewRequest(http.MethodGet, "/api/grants/due?as_of=999", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body.Items = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Items) != 0 {
		t.Errorf("as_of=999: items = %+v, want empty", body.Items)
	}

	// A non-numeric as_of is a client error.
	req = httptest.NewRequest(http.MethodGet, "/api/grants/due?as_of=soon", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad as_of: status = %d, want 400", rec.Code)
	}
}

// TestInstitutionStatsNotFound confirms an unknown institution 404s rather than
// returning a fabricated zero record.
func TestInstitutionStatsNotFound(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	req := httptest.NewRequest(http.MethodGet, "/api/institutions/UNKNOWN/stats", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

// TestReadinessReason exercises the readiness decision across its branches
// without a database, including the staleness boundary.
func TestReadinessReason(t *testing.T) {
	now := time.Now()
	secs := func(n int64) *int64 { return &n }

	cases := []struct {
		name     string
		st       store.IndexerStatus
		maxStale time.Duration
		want     string
	}{
		{"never synced", store.IndexerStatus{UpdatedAt: nil}, 120 * time.Second, "indexer has not synced yet"},
		{"fresh", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(5)}, 120 * time.Second, ""},
		{"at the boundary is still ready", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(120)}, 120 * time.Second, ""},
		{"past the boundary is stale", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(121)}, 120 * time.Second, "indexer stale"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := readinessReason(c.st, c.maxStale); got != c.want {
				t.Errorf("readinessReason = %q, want %q", got, c.want)
			}
		})
	}
}

// TestReadyzNilStore confirms the readiness probe reports not-ready without a
// store, and without touching a database.
func TestReadyzNilStore(t *testing.T) {
	srv := New(nil)
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "not ready" {
		t.Errorf("status = %v, want \"not ready\"", body["status"])
	}
}

// TestReadyzReflectsIndexerProgress checks the probe reports not-ready before
// the indexer has recorded any progress, then ready once it has advanced
// recently — the distinction a platform health check needs.
func TestReadyzReflectsIndexerProgress(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	// The seed applies events (setting the cursor) but records no poll progress,
	// so updated_at is still null: the service is alive but not yet ready.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("pre-sync status = %d, want 503 (body %s)", rec.Code, rec.Body.String())
	}
	var pre map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pre); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if pre["reason"] != "indexer has not synced yet" {
		t.Errorf("reason = %v, want \"indexer has not synced yet\"", pre["reason"])
	}

	// A recorded poll stamps updated_at = now(), so the probe flips to ready.
	if err := srv.store.RecordProgress(context.Background(), 105, 105); err != nil {
		t.Fatalf("record progress: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("post-sync status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var post map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &post); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if post["status"] != "ready" {
		t.Errorf("status = %v, want \"ready\"", post["status"])
	}
}

// TestGrantIDValidation checks malformed ids are rejected before hitting the store.
func TestGrantIDValidation(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.routesMux()
	for _, id := range []string{"abc", "-1", "1.5"} {
		req := httptest.NewRequest(http.MethodGet, "/api/grants/"+id, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("id %q: expected 400, got %d", id, rec.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Errorf("id %q: body not json: %v", id, err)
		}
	}
}

// TestIndexDescribesService checks the root path returns a service descriptor
// instead of a bare 404, and that unknown paths still 404.
func TestIndexDescribesService(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.routesMux()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("root status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("root body not json: %v", err)
	}
	if body["service"] != "tuitio-backend" {
		t.Errorf("service = %v", body["service"])
	}
	if _, ok := body["endpoints"]; !ok {
		t.Error("no endpoints listed")
	}
}

func TestUnknownPathStillNotFound(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.routesMux()
	req := httptest.NewRequest(http.MethodGet, "/nope", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown path status = %d, want 404", rec.Code)
	}
}

// TestActivityStreamDisabledReturns503 checks the endpoint degrades cleanly
// when no broker is attached.
func TestActivityStreamDisabledReturns503(t *testing.T) {
	srv := &Server{store: nil}
	req := httptest.NewRequest(http.MethodGet, "/api/activity/stream", nil)
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

// TestActivityStreamDeliversEvent exercises the full SSE path with a real HTTP
// server and a broker: an event published after connect must arrive as a
// "data:" frame and the contract must match store.Activity's shape.
func TestActivityStreamDeliversEvent(t *testing.T) {
	broker := activity.NewBroker(16)
	srv := &Server{store: nil, broker: broker}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/activity/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}

	broker.Publish(activity.Event{
		Ledger:   7,
		TxHash:   "0xabc",
		Contract: "C",
		Event:    "GrantCreated",
		Payload:  json.RawMessage(`{"grant_id":1}`),
		SeenAt:   time.Now(),
	})

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	got := ""
	deadline := time.After(3 * time.Second)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") {
			got = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for SSE event")
		default:
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got == "" {
		t.Fatal("no data frame received")
	}
	if !strings.Contains(got, "GrantCreated") {
		t.Errorf("event missing GrantCreated: %s", got)
	}
	if !strings.Contains(got, `"ledger":7`) {
		t.Errorf("event missing ledger field: %s", got)
	}
}

// TestActivityStreamThroughFullChain is the production regression test: the SSE
// stream must work through the full RoutesWithCORS middleware chain (request id,
// logging, CORS, caching), not only through the bare Routes() mux. The cache
// middleware used to wrap the stream in a buffering recorder that never flushed
// and never returned, so the live endpoint hung and sent nothing even though
// the bare-mux test passed.
func TestActivityStreamThroughFullChain(t *testing.T) {
	broker := activity.NewBroker(16)
	srv := &Server{store: nil, broker: broker}
	ts := httptest.NewServer(srv.RoutesWithCORS(nil))
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/activity/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}

	broker.Publish(activity.Event{
		Ledger: 9, TxHash: "0xdef", Contract: "C", Event: "TermAttested",
		Payload: json.RawMessage(`{"grant_id":2}`), SeenAt: time.Now(),
	})

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	got := ""
	deadline := time.After(3 * time.Second)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") {
			got = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for SSE event through the full chain")
		default:
		}
	}
	if !strings.Contains(got, "TermAttested") {
		t.Errorf("event missing TermAttested: %q", got)
	}
}

// failingWriter is a Flusher-capable ResponseWriter whose writes fail after a
// set number of successes, standing in for a client that disconnected
// mid-stream.
type failingWriter struct {
	header    http.Header
	failAfter int
	writes    int
}

func (f *failingWriter) Header() http.Header {
	if f.header == nil {
		f.header = http.Header{}
	}
	return f.header
}
func (f *failingWriter) WriteHeader(int) {}
func (f *failingWriter) Flush()          {}
func (f *failingWriter) Write(b []byte) (int, error) {
	f.writes++
	if f.writes > f.failAfter {
		return 0, errors.New("client gone")
	}
	return len(b), nil
}

// TestActivityStreamStopsWhenClientWriteFails ensures a broken connection ends
// the stream instead of spinning. The request context never cancels here, so
// before write errors were checked this handler would block forever; it must
// now return promptly once a write fails.
func TestActivityStreamStopsWhenClientWriteFails(t *testing.T) {
	srv := &Server{broker: activity.NewBroker(16)}
	req := httptest.NewRequest(http.MethodGet, "/api/activity/stream", nil)
	w := &failingWriter{failAfter: 0} // fail on the opening ": connected" write

	done := make(chan struct{})
	go func() {
		srv.activityStream(w, req)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("activityStream did not return after a failed client write")
	}
}
