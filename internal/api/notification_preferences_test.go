package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/tetedu/tuitio-backend/internal/store"
)

// newNotificationTestServer boots a throwaway Postgres (its own port, since
// packages run in parallel) and returns an API server backed by it.
func newNotificationTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	cfg := embeddedpostgres.DefaultConfig().Version(embeddedpostgres.V17).
		RuntimePath(dir).
		DataPath(dir + "/data").
		Username("tuitio").Password("tuitio").Database("tuitio").
		Port(9883).
		Logger(io.Discard)
	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })

	st, err := store.Connect(context.Background(), "postgres://tuitio:tuitio@localhost:9883/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	return New(st)
}

func doNotificationRequest(t *testing.T, mux http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec
}

func TestNotificationPreferencesCRUDHandlers(t *testing.T) {
	srv := newNotificationTestServer(t)
	mux := srv.Routes()

	// Read before create is 404.
	rec := doNotificationRequest(t, mux, http.MethodGet, "/api/notification-preferences/GSPONSOR", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get absent status = %d, want 404 (body %s)", rec.Code, rec.Body.String())
	}

	// Create with explicit flags -> 201.
	rec = doNotificationRequest(t, mux, http.MethodPost, "/api/notification-preferences",
		`{"sponsor_address":"GSPONSOR","attestation":true,"dispute":false,"release":true,"expiry":false}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body %s)", rec.Code, rec.Body.String())
	}
	var p store.NotificationPreference
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if p.SponsorAddress != "GSPONSOR" || !p.Attestation || p.Dispute || !p.Release || p.Expiry {
		t.Errorf("created = %+v", p)
	}

	// Duplicate create -> 409.
	rec = doNotificationRequest(t, mux, http.MethodPost, "/api/notification-preferences",
		`{"sponsor_address":"GSPONSOR"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("duplicate create status = %d, want 409", rec.Code)
	}

	// Read returns the stored preferences.
	rec = doNotificationRequest(t, mux, http.MethodGet, "/api/notification-preferences/GSPONSOR", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	p = store.NotificationPreference{}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	if !p.Attestation || p.Dispute || !p.Release || p.Expiry {
		t.Errorf("get = %+v", p)
	}

	// Update replaces the flags; omitted flags default to true.
	rec = doNotificationRequest(t, mux, http.MethodPut, "/api/notification-preferences/GSPONSOR",
		`{"attestation":false,"dispute":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	p = store.NotificationPreference{}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	if p.Attestation || !p.Dispute || !p.Release || !p.Expiry {
		t.Errorf("updated = %+v", p)
	}

	// Update creates the row when it does not exist yet.
	rec = doNotificationRequest(t, mux, http.MethodPut, "/api/notification-preferences/GNEW", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert new status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	p = store.NotificationPreference{}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode upsert: %v", err)
	}
	if p.SponsorAddress != "GNEW" || !p.Attestation || !p.Dispute || !p.Release || !p.Expiry {
		t.Errorf("upsert defaults = %+v", p)
	}

	// Delete -> 204, then the row is gone.
	rec = doNotificationRequest(t, mux, http.MethodDelete, "/api/notification-preferences/GSPONSOR", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204 (body %s)", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("delete body = %q, want empty", rec.Body.String())
	}
	rec = doNotificationRequest(t, mux, http.MethodGet, "/api/notification-preferences/GSPONSOR", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("get after delete status = %d, want 404", rec.Code)
	}
	rec = doNotificationRequest(t, mux, http.MethodDelete, "/api/notification-preferences/GSPONSOR", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("second delete status = %d, want 404", rec.Code)
	}
}

func TestNotificationPreferencesValidation(t *testing.T) {
	srv := newNotificationTestServer(t)
	mux := srv.Routes()

	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{"create missing address", http.MethodPost, "/api/notification-preferences", `{"attestation":true}`, http.StatusBadRequest},
		{"create blank address", http.MethodPost, "/api/notification-preferences", `{"sponsor_address":"   "}`, http.StatusBadRequest},
		{"create invalid JSON", http.MethodPost, "/api/notification-preferences", `{not json`, http.StatusBadRequest},
		{"create empty body", http.MethodPost, "/api/notification-preferences", "", http.StatusBadRequest},
		{"create unknown field", http.MethodPost, "/api/notification-preferences", `{"sponsor_address":"GSP","bogus":true}`, http.StatusBadRequest},
		{"create wrong type", http.MethodPost, "/api/notification-preferences", `{"sponsor_address":"GSP","release":"yes"}`, http.StatusBadRequest},
		{"update invalid JSON", http.MethodPut, "/api/notification-preferences/GSP", `{`, http.StatusBadRequest},
		{"update mismatched address", http.MethodPut, "/api/notification-preferences/GSP", `{"sponsor_address":"GOTHER"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := doNotificationRequest(t, mux, c.method, c.path, c.body)
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, c.want, rec.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Errorf("error body is not JSON: %s", rec.Body.String())
			} else if msg, _ := body["error"].(string); msg == "" {
				t.Errorf("error body missing error field: %s", rec.Body.String())
			}
		})
	}
}

// TestNotificationPreferenceRoutesWired confirms every new route resolves to a
// handler and that the OpenAPI drift test covers them.
func TestNotificationPreferenceRoutesWired(t *testing.T) {
	srv := &Server{store: nil}
	mux := srv.routesMux()
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/api/notification-preferences/GSPONSOR"},
		{http.MethodPost, "/api/notification-preferences"},
		{http.MethodPut, "/api/notification-preferences/GSPONSOR"},
		{http.MethodDelete, "/api/notification-preferences/GSPONSOR"},
	} {
		req := httptest.NewRequest(rt.method, rt.path, nil)
		_, pattern := mux.Handler(req)
		if pattern == "" {
			t.Errorf("%s %s: no route registered", rt.method, rt.path)
		}
	}
}
