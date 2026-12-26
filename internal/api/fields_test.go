package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/tetedu/tuitio-backend/internal/store"
)

// newTestStoreOnPort boots an isolated embedded Postgres on a dedicated port
// so these tests never collide with the other API tests that share port 9877.
func newTestStoreOnPort(t *testing.T, port int) *store.Store {
	t.Helper()
	dir := t.TempDir()
	cfg := embeddedpostgres.DefaultConfig().
		RuntimePath(dir).
		DataPath(dir + "/data").
		Username("tuitio").Password("tuitio").Database("tuitio").
		Port(uint32(port)).
		Logger(io.Discard)
	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })
	st, err := store.Connect(context.Background(), "postgres://tuitio:tuitio@localhost:"+strconv.Itoa(port)+"/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	return st
}

func TestParseFields(t *testing.T) {
	allowed := []string{"address", "name", "status"}

	if got, err := parseFields("", allowed); err != nil || got != nil {
		t.Errorf("empty fields = %v, %v; want nil, nil", got, err)
	}
	if got, err := parseFields("   ", allowed); err != nil || got != nil {
		t.Errorf("blank fields = %v, %v; want nil, nil", got, err)
	}

	got, err := parseFields("address, name ,address", allowed)
	if err != nil {
		t.Fatalf("valid fields: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("deduped field set = %v, want 2 entries", got)
	}
	for _, name := range []string{"address", "name"} {
		if _, ok := got[name]; !ok {
			t.Errorf("field %q missing", name)
		}
	}

	for _, bad := range []string{"address,", ",address", "address,,name", "nope", "address,nope"} {
		if _, err := parseFields(bad, allowed); err == nil {
			t.Errorf("parseFields(%q): expected error", bad)
		}
	}
}

func TestProjectFieldsPreservesTypesAndNil(t *testing.T) {
	items := []store.Grant{{
		GrantID: 7, Sponsor: "GS", Institution: "GI",
		TermAmount: 5000000000, LockedAmount: 9000000000,
	}}
	m, err := parseFields("grant_id,term_amount", jsonFieldNames(store.Grant{}))
	if err != nil {
		t.Fatal(err)
	}
	out := projectFields(items, m)
	if len(out) != 1 {
		t.Fatalf("len = %d, want 1", len(out))
	}
	if len(out[0]) != 2 {
		t.Errorf("projected keys = %v, want only grant_id and term_amount", out[0])
	}
	if v, ok := out[0]["term_amount"].(int64); !ok || v != 5000000000 {
		t.Errorf("term_amount = %#v, want int64(5000000000)", out[0]["term_amount"])
	}

	var nilItems []store.Grant
	if got := projectFields(nilItems, m); got != nil {
		t.Errorf("nil slice projected to %v, want nil", got)
	}
}

// decodeItemKeys returns the set of JSON keys present on each item in a list
// response's "items" array (or on the root array for bare-list endpoints).
func decodeItemKeys(t *testing.T, body []byte, bare bool) []map[string]bool {
	t.Helper()
	var raw []map[string]json.RawMessage
	if bare {
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("decode bare list: %v (%s)", err, body)
		}
	} else {
		var env struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatalf("decode envelope: %v (%s)", err, body)
		}
		raw = env.Items
	}
	keys := make([]map[string]bool, len(raw))
	for i, item := range raw {
		keys[i] = map[string]bool{}
		for k := range item {
			keys[i][k] = true
		}
	}
	return keys
}

func assertKeys(t *testing.T, label string, got []map[string]bool, want ...string) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("%s: no items returned", label)
	}
	wantSet := map[string]bool{}
	for _, k := range want {
		wantSet[k] = true
	}
	for i, keys := range got {
		if !reflect.DeepEqual(keys, wantSet) {
			t.Errorf("%s item %d keys = %v, want %v", label, i, keys, wantSet)
		}
	}
}

func TestSparseFieldsOnListEndpoints(t *testing.T) {
	st := newTestStoreOnPort(t, 9883)
	seedPaginationData(t, st)
	// Make grant 0's first term due so /api/grants/due has an item to project.
	ctx := context.Background()
	if err := st.Apply(ctx, []store.Applied{{
		Event: "term_attested", Ledger: 500, TxHash: "txDue", Contract: "escrow",
		Decoded: store.UpsertTerm{GrantID: 0, TermIndex: 0, Status: "attested", AttestedAt: 1, ReleaseAfter: 1},
	}}, 500); err != nil {
		t.Fatalf("seed due term: %v", err)
	}
	mux := New(st).Routes()

	cases := []struct {
		path string
		bare bool
		want []string
	}{
		{"/api/institutions?fields=address,name", false, []string{"address", "name"}},
		{"/api/grants?fields=grant_id,status", false, []string{"grant_id", "status"}},
		{"/api/activity?fields=ledger,event", false, []string{"ledger", "event"}},
		{"/api/grants/due?fields=grant_id,term_amount", false, []string{"grant_id", "term_amount"}},
		{"/api/grants/0/terms?fields=term_index,status", true, []string{"term_index", "status"}},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", c.path, rec.Code, rec.Body.String())
		}
		assertKeys(t, c.path, decodeItemKeys(t, rec.Body.Bytes(), c.bare), c.want...)
	}
}

func TestSparseFieldsEmptyReturnsFullItem(t *testing.T) {
	st := newTestStoreOnPort(t, 9883)
	seedPaginationData(t, st)
	mux := New(st).Routes()

	req := httptest.NewRequest(http.MethodGet, "/api/institutions?limit=1&fields=", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got := decodeItemKeys(t, rec.Body.Bytes(), false)[0]
	for _, field := range []string{"address", "payout", "name", "country", "status", "registered_at"} {
		if !got[field] {
			t.Errorf("fields= should return the full item; missing %q in %v", field, got)
		}
	}
}

func TestSparseFieldsUnknownRejectedBeforeStore(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.Routes()
	for _, path := range []string{
		"/api/institutions?fields=nope",
		"/api/grants?fields=grant_id,nope",
		"/api/activity?fields=nope",
		"/api/grants/due?fields=nope",
		"/api/grants/0/terms?fields=nope",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, rec.Code)
		}
	}
}
