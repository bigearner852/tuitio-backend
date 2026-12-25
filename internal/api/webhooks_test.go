package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/tetedu/tuitio-backend/internal/store"
	"github.com/tetedu/tuitio-backend/internal/webhook"
)

func newWebhookAPIServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg := embeddedpostgres.DefaultConfig().
		RuntimePath(dir).
		DataPath(dir + "/data").
		Username("tuitio").Password("tuitio").Database("tuitio").
		Port(9895).
		Logger(io.Discard)
	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })

	st, err := store.Connect(context.Background(), "postgres://tuitio:tuitio@localhost:9895/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	return New(st), st
}

func TestWebhookRegistrationLifecycle(t *testing.T) {
	srv, st := newWebhookAPIServer(t)
	mux := srv.Routes()

	// Invalid URL is rejected.
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks", bytes.NewBufferString(`{"url":"not-a-url"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid url status = %d, want 400", rec.Code)
	}

	// Unknown event is rejected.
	req = httptest.NewRequest(http.MethodPost, "/api/webhooks",
		bytes.NewBufferString(`{"url":"https://example.com/hook","events":["grant.bogus"]}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid event status = %d, want 400", rec.Code)
	}

	// Valid registration returns 201 with a generated secret and defaults to all events.
	req = httptest.NewRequest(http.MethodPost, "/api/webhooks",
		bytes.NewBufferString(`{"url":"https://example.com/hook"}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created store.WebhookSubscription
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ID == 0 || created.URL != "https://example.com/hook" {
		t.Fatalf("created = %+v", created)
	}
	if created.Secret == "" {
		t.Error("secret was not returned on creation")
	}
	if len(created.Events) != len(webhook.GrantEvents) {
		t.Errorf("default events = %v", created.Events)
	}

	// List omits secrets.
	req = httptest.NewRequest(http.MethodGet, "/api/webhooks", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var list struct {
		Items []store.WebhookSubscription `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].Secret != "" {
		t.Errorf("list items = %+v", list.Items)
	}

	// Delivery log starts empty and exists for the subscription.
	req = httptest.NewRequest(http.MethodGet, "/api/webhooks/"+strconv.FormatInt(created.ID, 10)+"/deliveries", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("deliveries status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var deliveries struct {
		Items []store.WebhookDelivery `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &deliveries); err != nil {
		t.Fatalf("decode deliveries: %v", err)
	}
	if len(deliveries.Items) != 0 {
		t.Errorf("deliveries = %+v, want empty", deliveries.Items)
	}

	// Unknown subscription delivery log is 404.
	req = httptest.NewRequest(http.MethodGet, "/api/webhooks/99999/deliveries", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown subscription deliveries status = %d, want 404", rec.Code)
	}

	// Delete returns 204, then 404 on repeat and the subscription is gone.
	req = httptest.NewRequest(http.MethodDelete, "/api/webhooks/"+strconv.FormatInt(created.ID, 10), nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", rec.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/webhooks/"+strconv.FormatInt(created.ID, 10), nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("second delete status = %d, want 404", rec.Code)
	}
	subs, err := st.ListWebhookSubscriptions(context.Background())
	if err != nil || len(subs) != 0 {
		t.Errorf("subscriptions after delete = %v err=%v", subs, err)
	}
}

func TestWebhookRoutesInOpenAPI(t *testing.T) {
	paths, _ := openAPISpec()["paths"].(map[string]any)
	for _, p := range []string{"/api/webhooks", "/api/webhooks/{id}", "/api/webhooks/{id}/deliveries"} {
		if _, ok := paths[p]; !ok {
			t.Errorf("OpenAPI missing path %s", p)
		}
	}
}
