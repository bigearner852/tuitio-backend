package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

func postSubscription(t *testing.T, mux http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/subscriptions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestSubscriptionCreateListDeleteHandlers(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	// Create a webhook subscription on grant 0.
	body := `{"address":"GWATCHER","target_type":"grant","target_id":"0","channel":"webhook","webhook_url":"https://example.com/hook"}`
	rec := postSubscription(t, mux, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var sub store.Subscription
	if err := json.Unmarshal(rec.Body.Bytes(), &sub); err != nil {
		t.Fatalf("decode subscription: %v", err)
	}
	if sub.ID == 0 || sub.Address != "GWATCHER" || sub.TargetType != "grant" || sub.TargetID != "0" || sub.Channel != "webhook" {
		t.Fatalf("created subscription = %+v", sub)
	}
	if sub.WebhookURL != "https://example.com/hook" {
		t.Errorf("webhook_url = %q", sub.WebhookURL)
	}

	// Repeating the identical request is idempotent and returns 200 + same id.
	rec = postSubscription(t, mux, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var dup store.Subscription
	if err := json.Unmarshal(rec.Body.Bytes(), &dup); err != nil {
		t.Fatalf("decode duplicate: %v", err)
	}
	if dup.ID != sub.ID {
		t.Errorf("duplicate id = %d, want %d", dup.ID, sub.ID)
	}

	// Create an SSE subscription on the institution.
	rec = postSubscription(t, mux, `{"address":"GWATCHER","target_type":"institution","target_id":"GSCHOOL","channel":"sse"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create sse status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var sse store.Subscription
	if err := json.Unmarshal(rec.Body.Bytes(), &sse); err != nil {
		t.Fatalf("decode sse: %v", err)
	}
	if sse.WebhookURL != "" {
		t.Errorf("sse webhook_url = %q, want empty", sse.WebhookURL)
	}

	// List filtered by address returns both; another address returns none.
	req := httptest.NewRequest(http.MethodGet, "/api/subscriptions?address=GWATCHER", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Items []store.Subscription `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("list len = %d, want 2", len(list.Items))
	}

	req = httptest.NewRequest(http.MethodGet, "/api/subscriptions?address=GNOBODY", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode empty list: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("unknown address list len = %d, want 0", len(list.Items))
	}

	// Unsubscribe returns 204 and removes the row; a second delete 404s.
	req = httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/subscriptions/%d", sub.ID), nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body = %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/subscriptions/%d", sub.ID), nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("second delete status = %d, want 404", rec.Code)
	}

	// A malformed subscription id is a 400.
	req = httptest.NewRequest(http.MethodDelete, "/api/subscriptions/abc", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad id delete status = %d, want 400", rec.Code)
	}
}

func TestSubscriptionValidationErrors(t *testing.T) {
	srv := newTestServer(t)
	mux := srv.Routes()

	cases := []struct {
		name string
		body string
		want int
	}{
		{"invalid json", `{`, http.StatusBadRequest},
		{"missing address", `{"target_type":"grant","target_id":"0","channel":"sse"}`, http.StatusBadRequest},
		{"bad target type", `{"address":"G","target_type":"wallet","target_id":"0","channel":"sse"}`, http.StatusBadRequest},
		{"bad channel", `{"address":"G","target_type":"grant","target_id":"0","channel":"email"}`, http.StatusBadRequest},
		{"grant target not a number", `{"address":"G","target_type":"grant","target_id":"abc","channel":"sse"}`, http.StatusBadRequest},
		{"negative grant target", `{"address":"G","target_type":"grant","target_id":"-1","channel":"sse"}`, http.StatusBadRequest},
		{"webhook without url", `{"address":"G","target_type":"grant","target_id":"0","channel":"webhook"}`, http.StatusBadRequest},
		{"webhook bad url scheme", `{"address":"G","target_type":"grant","target_id":"0","channel":"webhook","webhook_url":"ftp://example.com"}`, http.StatusBadRequest},
		{"webhook relative url", `{"address":"G","target_type":"grant","target_id":"0","channel":"webhook","webhook_url":"/hook"}`, http.StatusBadRequest},
		{"unknown grant", `{"address":"G","target_type":"grant","target_id":"999","channel":"sse"}`, http.StatusNotFound},
		{"unknown institution", `{"address":"G","target_type":"institution","target_id":"NOPE","channel":"sse"}`, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := postSubscription(t, mux, c.body)
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

func TestSubscriptionStreamValidation(t *testing.T) {
	// Without a store the stream reports 503.
	srv := &Server{store: nil}
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/subscriptions/stream?address=G", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("nil store status = %d, want 503", rec.Code)
	}

	// A missing address is rejected before touching the store.
	srv = &Server{store: nil}
	rec = httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/subscriptions/stream", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing address status = %d, want 400", rec.Code)
	}
}

func TestSubscriptionStreamDeliversQueuedNotification(t *testing.T) {
	srv := newTestServer(t)
	ctx := context.Background()

	// Subscribe GWATCHER to grant 0 over SSE.
	rec := postSubscription(t, srv.Routes(), `{"address":"GWATCHER","target_type":"grant","target_id":"0","channel":"sse"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create sse subscription status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// An indexed term event on grant 0 queues a notification.
	if err := srv.store.Apply(ctx, []store.Applied{{
		Event: "term_attested", Ledger: 200, TxHash: "txsub", Contract: "escrow",
		Decoded: store.UpsertTerm{GrantID: 0, TermIndex: 0, Status: "attested", Institution: "GSCHOOL"},
	}}, 200); err != nil {
		t.Fatalf("apply event: %v", err)
	}

	// Connect through the full middleware chain: the cache middleware must not
	// buffer the stream (the activity stream had that regression).
	ts := httptest.NewServer(srv.RoutesWithCORS(nil))
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/subscriptions/stream?address=GWATCHER", nil)
	if err != nil {
		t.Fatal(err)
	}
	reqCtx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(reqCtx)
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

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	got := ""
	deadline := time.After(5 * time.Second)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") {
			got = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for subscription SSE notification")
		default:
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got == "" {
		t.Fatal("no data frame received")
	}
	var n store.Notification
	if err := json.Unmarshal([]byte(got), &n); err != nil {
		t.Fatalf("decode notification frame: %v (frame %q)", err, got)
	}
	if n.Event != "term_attested" || n.Ledger != 200 || n.TxHash != "txsub" {
		t.Errorf("notification = %+v", n)
	}

	// The delivered notification leaves the pending queue.
	deadlineAt := time.Now().Add(2 * time.Second)
	for {
		pending, err := srv.store.PendingSSENotifications(ctx, "GWATCHER", 0, 10)
		if err != nil {
			t.Fatalf("pending sse: %v", err)
		}
		if len(pending) == 0 {
			break
		}
		if time.Now().After(deadlineAt) {
			t.Fatalf("notification still pending after delivery: %+v", pending)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
