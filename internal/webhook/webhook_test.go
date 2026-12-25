package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/tetedu/tuitio-backend/internal/store"
)

func newWebhookStore(t *testing.T, port int) *store.Store {
	t.Helper()
	dir := t.TempDir()
	cfg := embeddedpostgres.DefaultConfig().Version(embeddedpostgres.V17).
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

	st, err := store.Connect(context.Background(),
		"postgres://tuitio:tuitio@localhost:"+strconv.Itoa(port)+"/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

func TestSignVerifySignature(t *testing.T) {
	secret := "top-secret"
	payload := []byte(`{"event":"grant.created"}`)
	const ts = int64(1700000000)

	sig := SignatureHeader(secret, payload, ts)
	if sig[:7] != "sha256=" {
		t.Fatalf("signature = %q, want sha256= prefix", sig)
	}
	if !VerifySignature(secret, payload, ts, sig) {
		t.Fatal("valid signature failed verification")
	}
	if VerifySignature("other-secret", payload, ts, sig) {
		t.Error("wrong secret verified")
	}
	if VerifySignature(secret, []byte(`{"event":"grant.released"}`), ts, sig) {
		t.Error("tampered payload verified")
	}
	if VerifySignature(secret, payload, ts+1, sig) {
		t.Error("wrong timestamp verified")
	}
}

func TestBackoffDoublesAndCaps(t *testing.T) {
	base := 10 * time.Second
	max := 45 * time.Second
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 45 * time.Second, 45 * time.Second}
	for i, w := range want {
		if got := Backoff(i+1, base, max); got != w {
			t.Errorf("Backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
}

func TestValidEvent(t *testing.T) {
	for _, e := range GrantEvents {
		if !ValidEvent(e) {
			t.Errorf("%q should be valid", e)
		}
	}
	if !ValidEvent("*") {
		t.Error("wildcard should be valid")
	}
	if ValidEvent("grant.unknown") {
		t.Error("unknown event should be invalid")
	}
}

func TestNotifyDeliversSignedPayload(t *testing.T) {
	st := newWebhookStore(t, 9891)
	ctx := context.Background()

	const secret = "subscriber-secret"
	sub, err := st.CreateWebhookSubscription(ctx, "https://example.invalid/hook", secret, GrantEvents)
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	var gotBody []byte
	var gotSig, gotTS, gotEvent, gotDelivery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotSig = r.Header.Get(HeaderSignature)
		gotTS = r.Header.Get(HeaderTimestamp)
		gotEvent = r.Header.Get(HeaderEvent)
		gotDelivery = r.Header.Get(HeaderDelivery)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	// Point the subscription at the test server.
	if _, err := st.DeleteWebhookSubscription(ctx, sub.ID); err != nil {
		t.Fatalf("delete placeholder: %v", err)
	}
	sub, err = st.CreateWebhookSubscription(ctx, ts.URL, secret, GrantEvents)
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	svc := New(st, Options{BaseBackoff: time.Millisecond, Poll: time.Hour})
	ev := Event{
		Type: EventGrantCreated, GrantID: 7, Ledger: 123, TxHash: "tx-abc", Contract: "C-ESCROW",
		Data: map[string]any{"grant_id": 7},
	}
	if err := svc.Notify(ctx, ev); err != nil {
		t.Fatalf("notify: %v", err)
	}
	// Replaying the same event must not queue a second delivery.
	if err := svc.Notify(ctx, ev); err != nil {
		t.Fatalf("notify replay: %v", err)
	}

	n, err := svc.ProcessDue(ctx)
	if err != nil {
		t.Fatalf("process due: %v", err)
	}
	if n != 1 {
		t.Fatalf("attempted = %d, want 1", n)
	}
	if gotEvent != EventGrantCreated {
		t.Errorf("event header = %q", gotEvent)
	}
	if gotDelivery == "" {
		t.Error("missing delivery header")
	}
	tsNum, err := strconv.ParseInt(gotTS, 10, 64)
	if err != nil {
		t.Fatalf("timestamp header %q: %v", gotTS, err)
	}
	if !VerifySignature(secret, gotBody, tsNum, gotSig) {
		t.Errorf("signature %q does not verify for body %s", gotSig, gotBody)
	}
	var env Envelope
	if err := json.Unmarshal(gotBody, &env); err != nil {
		t.Fatalf("payload not JSON: %v", err)
	}
	if env.Event != EventGrantCreated || env.GrantID != 7 || env.Ledger != 123 || env.TxHash != "tx-abc" {
		t.Errorf("envelope = %+v", env)
	}

	// No second attempt: already delivered, and replay was deduped.
	if n, err := svc.ProcessDue(ctx); err != nil || n != 0 {
		t.Errorf("second process: n=%d err=%v, want 0 nil", n, err)
	}
	deliveries, err := st.WebhookDeliveries(ctx, sub.ID, 50)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(deliveries))
	}
	d := deliveries[0]
	if d.Status != "delivered" || d.Attempts != 1 {
		t.Errorf("delivery = %+v, want delivered after 1 attempt", d)
	}
	if d.LastStatusCode == nil || *d.LastStatusCode != 200 {
		t.Errorf("last_status_code = %v, want 200", d.LastStatusCode)
	}
	if d.DeliveredAt == nil {
		t.Error("delivered_at not set")
	}
}

func TestRetrySchedulesBackoffAndEventuallyFails(t *testing.T) {
	st := newWebhookStore(t, 9892)
	ctx := context.Background()

	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	sub, err := st.CreateWebhookSubscription(ctx, ts.URL, "secret", []string{EventGrantReleased})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	// Put the service clock in the past so every computed next_attempt_at is
	// already due in real database time, letting the test drive retries
	// without sleeping.
	clock := time.Now().Add(-time.Hour)
	svc := New(st, Options{
		MaxAttempts: 3,
		BaseBackoff: 10 * time.Second,
		MaxBackoff:  time.Hour,
		Now:         func() time.Time { return clock },
	})
	if err := svc.Notify(ctx, Event{Type: EventGrantReleased, GrantID: 1, Ledger: 1, TxHash: "t"}); err != nil {
		t.Fatalf("notify: %v", err)
	}

	if n, err := svc.ProcessDue(ctx); err != nil || n != 1 {
		t.Fatalf("first attempt: n=%d err=%v", n, err)
	}
	ds, err := st.WebhookDeliveries(ctx, sub.ID, 10)
	if err != nil || len(ds) != 1 {
		t.Fatalf("deliveries: %v %v", ds, err)
	}
	d := ds[0]
	if d.Status != "retrying" || d.Attempts != 1 {
		t.Fatalf("after first failure = %+v", d)
	}
	if d.LastStatusCode == nil || *d.LastStatusCode != 500 {
		t.Errorf("last_status_code = %v, want 500", d.LastStatusCode)
	}
	if d.LastError == nil || *d.LastError == "" {
		t.Error("last_error not recorded")
	}
	// First retry is scheduled 10s after the failure (allowing for Postgres
	// timestamptz microsecond rounding).
	if got := d.NextAttemptAt.Sub(clock); got < 9*time.Second+900*time.Millisecond || got > 10*time.Second {
		t.Errorf("first backoff = %v, want 10s", got)
	}

	// Second attempt: backoff doubles to 20s.
	if n, err := svc.ProcessDue(ctx); err != nil || n != 1 {
		t.Fatalf("second attempt: n=%d err=%v", n, err)
	}
	ds, err = st.WebhookDeliveries(ctx, sub.ID, 10)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	if ds[0].Status != "retrying" || ds[0].Attempts != 2 {
		t.Fatalf("after second failure = %+v", ds[0])
	}
	if got := ds[0].NextAttemptAt.Sub(clock); got < 19*time.Second+900*time.Millisecond || got > 20*time.Second {
		t.Errorf("second backoff = %v, want 20s", got)
	}

	// Third attempt hits maxAttempts and becomes permanently failed.
	if n, err := svc.ProcessDue(ctx); err != nil || n != 1 {
		t.Fatalf("third attempt: n=%d err=%v", n, err)
	}
	ds, err = st.WebhookDeliveries(ctx, sub.ID, 10)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	if ds[0].Status != "failed" || ds[0].Attempts != 3 {
		t.Errorf("final delivery = %+v, want failed after 3 attempts", ds[0])
	}
	if n, err := svc.ProcessDue(ctx); err != nil || n != 0 {
		t.Errorf("failed delivery retried again: n=%d err=%v", n, err)
	}
	if calls.Load() != 3 {
		t.Errorf("http calls = %d, want 3", calls.Load())
	}
}

func TestRetryRecoversOnSecondAttempt(t *testing.T) {
	st := newWebhookStore(t, 9893)
	ctx := context.Background()

	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	sub, err := st.CreateWebhookSubscription(ctx, ts.URL, "secret", []string{"*"})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	svc := New(st, Options{MaxAttempts: 3, BaseBackoff: time.Millisecond})
	if err := svc.Notify(ctx, Event{Type: EventGrantCreated, GrantID: 2, Ledger: 2, TxHash: "t2"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if n, err := svc.ProcessDue(ctx); err != nil || n != 1 {
		t.Fatalf("first: n=%d err=%v", n, err)
	}
	time.Sleep(20 * time.Millisecond)
	if n, err := svc.ProcessDue(ctx); err != nil || n != 1 {
		t.Fatalf("second: n=%d err=%v", n, err)
	}
	ds, err := st.WebhookDeliveries(ctx, sub.ID, 10)
	if err != nil || len(ds) != 1 {
		t.Fatalf("deliveries: %v %v", ds, err)
	}
	if ds[0].Status != "delivered" || ds[0].Attempts != 2 {
		t.Errorf("delivery = %+v, want delivered on attempt 2", ds[0])
	}
	if ds[0].LastStatusCode == nil || *ds[0].LastStatusCode != 204 {
		t.Errorf("last_status_code = %v, want 204", ds[0].LastStatusCode)
	}
}

func TestWildcardAndEventFiltering(t *testing.T) {
	st := newWebhookStore(t, 9894)
	ctx := context.Background()
	_, err := st.CreateWebhookSubscription(ctx, "https://a.invalid/h", "s", []string{EventGrantCreated})
	if err != nil {
		t.Fatalf("create all: %v", err)
	}
	_, err = st.CreateWebhookSubscription(ctx, "https://b.invalid/h", "s", []string{EventGrantReleased})
	if err != nil {
		t.Fatalf("create released: %v", err)
	}
	svc := New(st, Options{})
	if err := svc.Notify(ctx, Event{Type: EventGrantCreated, GrantID: 1, Ledger: 1, TxHash: "t"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	due, err := st.DueWebhookDeliveries(ctx, 50)
	if err != nil {
		t.Fatalf("due: %v", err)
	}
	if len(due) != 1 || due[0].URL != "https://a.invalid/h" {
		t.Errorf("due = %+v, want only grant.created subscriber", due)
	}
}
