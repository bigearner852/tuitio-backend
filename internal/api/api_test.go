package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"
	"github.com/tetedu/tuitio-backend/internal/activity"
	"github.com/tetedu/tuitio-backend/internal/chain"
	"github.com/tetedu/tuitio-backend/internal/log"
	"github.com/tetedu/tuitio-backend/internal/store"
	"github.com/tetedu/tuitio-backend/internal/testfixtures"
)

// fakeRPC is a minimal rpcPinger for exercising GET /healthz/rpc without a
// real Soroban RPC endpoint.
type fakeRPC struct{ err error }

func (f fakeRPC) Ping(ctx context.Context) error { return f.err }

// TestHealthRPCUnconfiguredReports503 asserts the endpoint fails closed when
// no RPC client was attached, matching how /healthz behaves without a store.
func TestHealthRPCUnconfiguredReports503(t *testing.T) {
	srv := &Server{}
	rec := httptest.NewRecorder()
	srv.healthRPC(rec, httptest.NewRequest(http.MethodGet, "/healthz/rpc", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

// TestHealthRPCReachable asserts a healthy RPC client reports 200, distinct
// from the database check in /healthz.
func TestHealthRPCReachable(t *testing.T) {
	srv := &Server{rpc: fakeRPC{}}
	rec := httptest.NewRecorder()
	srv.healthRPC(rec, httptest.NewRequest(http.MethodGet, "/healthz/rpc", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

// TestHealthRPCUnreachableReports503 asserts an RPC error — the scenario this
// issue exists to diagnose — surfaces as 503 with the error visible in the body,
// without touching the database check at all.
func TestHealthRPCUnreachableReports503(t *testing.T) {
	srv := &Server{rpc: fakeRPC{err: errors.New("dial tcp: connection refused")}}
	rec := httptest.NewRecorder()
	srv.healthRPC(rec, httptest.NewRequest(http.MethodGet, "/healthz/rpc", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["status"] != "unreachable" {
		t.Errorf("status field = %q, want unreachable", body["status"])
	}
	if !strings.Contains(body["error"], "connection refused") {
		t.Errorf("error field = %q, want it to mention the underlying error", body["error"])
	}
}

// TestRoutesAreWired verifies every advertised route resolves to a handler
// rather than a 404 from an unregistered pattern.
func TestRoutesAreWired(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.routesMux()
	paths := []string{
		"/healthz", "/healthz/rpc", "/readyz", "/api/institutions", "/api/institutions/GTEST",
		"/api/institutions/GTEST/stats",
		"/api/institutions/GTEST/grants",
		"/api/grants", "/api/grants/due", "/api/grants/0", "/api/grants/0/terms",
		"/api/grants/0/activity", "/api/search",
		"/api/grants/0/lifecycle",
		"/api/activity", "/api/activity/stream", "/api/stats",
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		_, pattern := mux.Handler(req)
		if pattern == "" {
			t.Errorf("%s: no route registered", p)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/admin/grants/import", nil)
	if _, pattern := mux.Handler(req); pattern == "" {
		t.Error("POST /api/admin/grants/import: no route registered")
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
	// Each package uses a separate embedded-Postgres port so package tests can
	// run concurrently locally and in separate CI jobs.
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

	if err := testfixtures.Seed(context.Background(), st, testfixtures.Basic()); err != nil {
		t.Fatalf("seed fixture: %v", err)
	}
	return New(st).WithoutAuth()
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
	fixture := testfixtures.DueTerms()
	fixture.Institutions = fixture.Institutions[:1]
	fixture.Grants = fixture.Grants[:1]
	fixture.Terms = fixture.Terms[:1]
	if err := testfixtures.Seed(context.Background(), st, fixture); err != nil {
		t.Fatalf("seed due-terms fixture: %v", err)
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

type grantStateReaderFunc func(context.Context, uint64) (chain.GrantState, error)

func (f grantStateReaderFunc) Grant(ctx context.Context, id uint64) (chain.GrantState, error) {
	return f(ctx, id)
}

func TestImportGrantsValidatesAndUpsertsPerRecord(t *testing.T) {
	srv := newTestServer(t)
	states := map[uint64]chain.GrantState{
		0: {
			Sponsor: "GSPONSOR2", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 600, TermsTotal: 4, NextTerm: 1,
			Status: chain.GrantActive, CreatedAt: 2200,
		},
		2: {
			Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT2", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 300, TermsTotal: 2, NextTerm: 0,
			Status: chain.GrantActive, CreatedAt: 2300,
		},
		3: {
			Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 900, TermsTotal: 2, NextTerm: 0,
			Status: chain.GrantActive, CreatedAt: 2400,
		},
	}
	srv.SetGrantStateReader(grantStateReaderFunc(func(_ context.Context, id uint64) (chain.GrantState, error) {
		state, ok := states[id]
		if !ok {
			return chain.GrantState{}, chain.ErrNotFound
		}
		return state, nil
	}))

	body := `[
		{"grant_id":0,"sponsor":"GSPONSOR2","beneficiary":"GSTUDENT","institution":"GSCHOOL","token":"CTOKEN","term_amount":600,"terms_total":4,"next_term":1,"status":"active","created_at":2200},
		{"grant_id":2,"sponsor":"GSPONSOR","beneficiary":"GSTUDENT2","institution":"GSCHOOL","token":"CTOKEN","term_amount":300,"terms_total":2,"next_term":0,"status":"active","created_at":2300},
		{"grant_id":3,"sponsor":"GSPONSOR","beneficiary":"GSTUDENT","institution":"GSCHOOL","token":"CTOKEN","term_amount":901,"terms_total":2,"next_term":0,"status":"active","created_at":2400},
		{"grant_id":99,"sponsor":"GSPONSOR","beneficiary":"GSTUDENT","institution":"GSCHOOL","token":"CTOKEN","term_amount":100,"terms_total":1,"next_term":0,"status":"active","created_at":2500}
	]`
	req := httptest.NewRequest(http.MethodPost, "/api/admin/grants/import", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var result grantImportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if result.Total != 4 || result.Succeeded != 2 || result.Failed != 2 {
		t.Fatalf("result counts = %+v, want total 4, succeeded 2, failed 2", result)
	}
	if result.Results[0].Status != "success" || result.Results[1].Status != "success" {
		t.Fatalf("valid record results = %+v", result.Results[:2])
	}
	if result.Results[2].Status != "failure" || result.Results[2].Error != "grant fields do not match contract state: term_amount" {
		t.Errorf("mismatch result = %+v", result.Results[2])
	}
	if result.Results[3].Status != "failure" || result.Results[3].Error != "grant not found in contract state" {
		t.Errorf("missing grant result = %+v", result.Results[3])
	}

	updated, err := srv.store.Grant(context.Background(), 0)
	if err != nil {
		t.Fatalf("read updated grant: %v", err)
	}
	if updated.Sponsor != "GSPONSOR2" || updated.TermAmount != 600 || updated.NextTerm != 1 {
		t.Errorf("existing grant was not upserted: %+v", updated)
	}
	inserted, err := srv.store.Grant(context.Background(), 2)
	if err != nil {
		t.Fatalf("read imported grant: %v", err)
	}
	if inserted.Beneficiary != "GSTUDENT2" || inserted.CreatedAt != 2300 {
		t.Errorf("imported grant differs: %+v", inserted)
	}
	if _, err := srv.store.Grant(context.Background(), 3); err == nil {
		t.Error("mismatched grant was inserted")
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

// TestAPIGoldenResponseShapes snapshots seeded JSON response bodies so public
// response shapes are reviewed deliberately rather than drifting silently.
func TestAPIGoldenResponseShapes(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "health",
			path: "/healthz",
			want: `{"status":"ok"}`,
		},
		{
			name: "institutions",
			path: "/api/institutions",
			want: `{"items":[{"address":"GSCHOOL","payout":"GSCHOOL","name":"Kigali Technical College","country":"RW","status":"verified","registered_at":1000}],"next_cursor":"","next_url":""}`,
		},
		{
			name: "institution",
			path: "/api/institutions/GSCHOOL",
			want: `{"address":"GSCHOOL","payout":"GSCHOOL","name":"Kigali Technical College","country":"RW","status":"verified","registered_at":1000}`,
		},
		{
			name: "institution_stats",
			path: "/api/institutions/GSCHOOL/stats",
			want: `{"address":"GSCHOOL","grants_total":2,"terms_released":1,"terms_refunded":0,"total_released":500000000,"dispute_rate":0.5}`,
		},
		{
			name: "grant",
			path: "/api/grants/0",
			want: `{"grant_id":0,"sponsor":"GSPONSOR","beneficiary":"GSTUDENT","institution":"GSCHOOL","token":"CTOKEN","term_amount":500000000,"terms_total":3,"next_term":0,"status":"active","created_at":2000,"locked_amount":1500000000}`,
		},
		{
			name: "terms",
			path: "/api/grants/0/terms",
			want: `[{"grant_id":0,"term_index":0,"status":"released","attested_at":3000,"release_after":3600},{"grant_id":0,"term_index":1,"status":"pending","attested_at":0,"release_after":0},{"grant_id":0,"term_index":2,"status":"pending","attested_at":0,"release_after":0}]`,
		},
		{
			name: "due_terms",
			path: "/api/grants/due?as_of=5000",
			want: `{"items":[],"as_of":5000}`,
		},
		{
			name: "stats",
			path: "/api/stats",
			want: `{"institutions_total":1,"institutions_live":1,"grants_total":2,"grants_active":2,"terms_released":1,"terms_disputed":1,"terms_refunded":0}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}

			var got any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			var want any
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatalf("decode golden: %v", err)
			}
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("response mismatch\n got: %s\nwant: %s", gotJSON, wantJSON)
			}
		})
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
		maxLag   int64
		want     string
	}{
		{"never synced", store.IndexerStatus{UpdatedAt: nil}, 120 * time.Second, 120, "indexer has not synced yet"},
		{"fresh", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(5)}, 120 * time.Second, 120, ""},
		{"at the boundary is still ready", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(120)}, 120 * time.Second, 120, ""},
		{"past the boundary is stale", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(121)}, 120 * time.Second, 120, "indexer stale"},
		{"lag at the threshold is still ready", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(5), LagLedgers: 120}, 120 * time.Second, 120, ""},
		{"lag past the threshold", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(5), LagLedgers: 121}, 120 * time.Second, 120, "indexer lagging behind chain tip"},
		{"zero threshold disables the lag check", store.IndexerStatus{UpdatedAt: &now, StaleSeconds: secs(5), LagLedgers: 1 << 30}, 120 * time.Second, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := readinessReason(c.st, c.maxStale, c.maxLag); got != c.want {
				t.Errorf("readinessReason = %q, want %q", got, c.want)
			}
		})
	}
}

// TestHealthzIsPureLiveness pins that /healthz checks no dependency: with no
// store at all the process is still alive, even though it is not ready.
func TestHealthzIsPureLiveness(t *testing.T) {
	rec := httptest.NewRecorder()
	New(nil).Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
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

// TestReadyzReflectsIndexerProgress walks the probe through the states a
// platform health check has to tell apart: never synced, ready, lagging, stale,
// and database down.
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
	if err := srv.store.(*store.Store).RecordProgress(context.Background(), 105, 105); err != nil {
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

	expectNotReady := func(want string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if rec.Code != http.StatusServiceUnavailable || body["reason"] != want {
			t.Errorf("got %d with reason %v, want 503 with %q", rec.Code, body["reason"], want)
		}
	}

	// Still polling, but far behind the tip.
	ctx := context.Background()
	if err := srv.store.RecordProgress(ctx, 105, 105+defaultReadyMaxLag+1); err != nil {
		t.Fatalf("record progress: %v", err)
	}
	expectNotReady("indexer lagging behind chain tip")

	// Caught up, but the last successful poll was too long ago.
	if err := srv.store.RecordProgress(ctx, 105+defaultReadyMaxLag+1, 0); err != nil {
		t.Fatalf("record progress: %v", err)
	}
	conn, err := pgx.Connect(ctx, "postgres://tuitio:tuitio@localhost:9882/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `UPDATE indexer_state SET updated_at = now() - interval '10 minutes' WHERE id = 1`); err != nil {
		t.Fatalf("age updated_at: %v", err)
	}
	expectNotReady("indexer stale")

	// Losing the database fails readiness but not liveness.
	srv.store.Close()
	expectNotReady("database unavailable")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("healthz with the database down = %d, want 200", rec.Code)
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
		var body problem
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Errorf("id %q: body not json: %v", id, err)
		}
		if body.Status != http.StatusBadRequest || body.Detail == "" {
			t.Errorf("id %q: problem = %+v, want status 400 with detail", id, body)
		}
	}
}

// TestProblemJSONError checks an error response uses the RFC 7807 shape and
// media type instead of the old {error} object.
func TestProblemJSONError(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/institutions/UNKNOWN", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("content-type = %q, want application/problem+json", ct)
	}
	var body problem
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode problem: %v", err)
	}
	if body.Type != "about:blank" || body.Title != "Not Found" || body.Status != 404 || body.Detail != "institution not found" {
		t.Errorf("problem = %+v", body)
	}
}

// TestGrantsFilterByBeneficiaryAndToken checks the grants list narrows on the
// two new filters, alone and combined, without disturbing the older ones.
func TestGrantsFilterByBeneficiaryAndToken(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	cases := []struct {
		query string
		want  int
	}{
		{"beneficiary=GSTUDENT", 2},
		{"beneficiary=GNOBODY", 0},
		{"token=CTOKEN", 2},
		{"token=COTHER", 0},
		{"beneficiary=GSTUDENT&token=CTOKEN", 2},
		{"beneficiary=GSTUDENT&status=disputed", 0},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/grants?"+c.query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", c.query, rec.Code, rec.Body.String())
		}
		var body struct {
			Items []store.Grant `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode: %v", c.query, err)
		}
		if len(body.Items) != c.want {
			t.Errorf("%s: items = %d, want %d", c.query, len(body.Items), c.want)
		}
	}
}

// TestSearchAddressPrefix checks the search endpoint matches institutions and
// grants by address prefix, rejects an empty query, and treats wildcards as
// literal characters.
func TestSearchAddressPrefix(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	casePrefix := func(q string) store.SearchResults {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search?q="+q, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("q=%s: status = %d, body = %s", q, rec.Code, rec.Body.String())
		}
		var res store.SearchResults
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("q=%s: decode: %v", q, err)
		}
		return res
	}

	if got := casePrefix("GSC"); len(got.Institutions) != 1 || len(got.Grants) != 2 {
		t.Errorf("q=GSC: institutions = %d grants = %d, want 1 and 2", len(got.Institutions), len(got.Grants))
	}
	if got := casePrefix("gst"); len(got.Institutions) != 0 || len(got.Grants) != 2 {
		t.Errorf("q=gst: institutions = %d grants = %d, want 0 and 2", len(got.Institutions), len(got.Grants))
	}
	if got := casePrefix("ZZZ"); len(got.Institutions) != 0 || len(got.Grants) != 0 {
		t.Errorf("q=ZZZ: got %+v, want empty", got)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing q: status = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search?q=G%25", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("wildcard q: status = %d, want 400", rec.Code)
	}
}

// TestGrantActivityScoped checks the per-grant activity feed returns only that
// grant's events and follows pagination, and that unknown grants 404.
func TestGrantActivityScoped(t *testing.T) {
	srv := newTestServer(t)
	ctx := context.Background()
	for _, ev := range []struct {
		ledger  int64
		tx      string
		grantID int64
	}{
		{200, "a1", 0}, {201, "a2", 1}, {202, "a3", 0},
	} {
		if err := srv.store.(*store.Store).RecordActivity(ctx, ev.ledger, "evt-"+ev.tx, ev.tx, "escrow", "grant_created", map[string]any{"GrantID": ev.grantID}, "", time.Time{}); err != nil {
			t.Fatalf("record activity: %v", err)
		}
	}

	mux := srv.Routes()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/grants/0/activity?limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Items      []store.Activity `json:"items"`
		NextCursor string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].TxHash != "a3" {
		t.Fatalf("first page = %+v, want one row a3", page.Items)
	}
	if page.NextCursor == "" {
		t.Fatal("expected a next cursor for the second grant-0 event")
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/grants/0/activity?cursor="+page.NextCursor, nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page 2: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].TxHash != "a1" {
		t.Errorf("second page = %+v, want one row a1", page.Items)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/grants/999/activity", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown grant: status = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/grants/0/activity?cursor=bad", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad cursor: status = %d, want 400", rec.Code)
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
	oldLogger := log.Default()
	defer log.SetDefault(oldLogger)
	var logs bytes.Buffer
	log.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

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
	req.Header.Set("X-Request-Id", "trace-activity-9")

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
	if got := resp.Header.Get("X-Request-Id"); got != "trace-activity-9" {
		t.Errorf("response request id = %q, want trace-activity-9", got)
	}
	for _, field := range []string{
		`"request_id":"trace-activity-9"`,
		`"tx_hash":"0xdef"`,
		`"msg":"activity event streamed"`,
	} {
		if !bytes.Contains(logs.Bytes(), []byte(field)) {
			t.Errorf("correlated activity log missing %s: %s", field, logs.String())
		}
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
