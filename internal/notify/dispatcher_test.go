package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/tetedu/tuitio-backend/internal/store"
)

func newNotifyTestStore(t *testing.T) *store.Store {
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
	t.Cleanup(st.Close)
	return st
}

func seedMatchingEvent(t *testing.T, st *store.Store, webhookURL string) {
	t.Helper()
	ctx := context.Background()
	if err := st.Apply(ctx, []store.Applied{
		{Event: "institution_registered", Ledger: 1, TxHash: "i1", Contract: "registry", Decoded: store.UpsertInstitution{
			Address: "GSCHOOL", Payout: "GSCHOOL", Name: "Kigali Technical College", Country: "RW", Status: "verified", RegisteredAt: 10,
		}},
		{Event: "grant_created", Ledger: 2, TxHash: "g0", Contract: "escrow", Decoded: store.UpsertGrant{
			GrantID: 0, Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 3, CreatedAt: 100,
		}},
	}, 2); err != nil {
		t.Fatalf("seed fixture: %v", err)
	}
	if _, _, err := st.CreateSubscription(ctx, store.Subscription{
		Address: "GWATCHER", TargetType: store.TargetGrant, TargetID: "0",
		Channel: store.ChannelWebhook, WebhookURL: webhookURL,
	}); err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	if err := st.Apply(ctx, []store.Applied{{
		Event: "term_attested", Ledger: 3, TxHash: "t0", Contract: "escrow",
		Decoded: store.UpsertTerm{GrantID: 0, TermIndex: 0, Status: "attested", AttestedAt: 200, ReleaseAfter: 1000},
	}}, 3); err != nil {
		t.Fatalf("apply matching event: %v", err)
	}
}

func TestDispatcherDeliversWebhook(t *testing.T) {
	st := newNotifyTestStore(t)
	ctx := context.Background()

	received := make(chan store.Notification, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("content-type = %q, want application/json", ct)
		}
		var n store.Notification
		if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		received <- n
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()

	seedMatchingEvent(t, st, hook.URL)
	d := NewDispatcher(st).WithPollInterval(time.Hour)
	processed, err := d.ProcessOnce(ctx)
	if err != nil {
		t.Fatalf("process once: %v", err)
	}
	if processed != 1 {
		t.Fatalf("processed = %d, want 1", processed)
	}
	select {
	case n := <-received:
		if n.Event != "term_attested" || n.Ledger != 3 || n.TxHash != "t0" {
			t.Errorf("webhook payload = %+v", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook was not called")
	}

	pending, err := st.PendingWebhookNotifications(ctx, 10)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending after delivery = %d, want 0", len(pending))
	}
}

func TestDispatcherRetriesAndFailsOnError(t *testing.T) {
	st := newNotifyTestStore(t)
	ctx := context.Background()

	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hook.Close()

	seedMatchingEvent(t, st, hook.URL)
	d := NewDispatcher(st).WithPollInterval(time.Hour)

	// The first two failures leave the notification pending for retry.
	for i := 1; i <= 2; i++ {
		if _, err := d.ProcessOnce(ctx); err != nil {
			t.Fatalf("process %d: %v", i, err)
		}
		pending, err := st.PendingWebhookNotifications(ctx, 10)
		if err != nil {
			t.Fatalf("pending after attempt %d: %v", i, err)
		}
		if len(pending) != 1 {
			t.Fatalf("pending after attempt %d = %d, want 1", i, len(pending))
		}
		if pending[0].Attempts != i {
			t.Errorf("attempts after attempt %d = %d, want %d", i, pending[0].Attempts, i)
		}
	}

	// The third failure reaches maxAttempts and removes it from the queue.
	if _, err := d.ProcessOnce(ctx); err != nil {
		t.Fatalf("process 3: %v", err)
	}
	pending, err := st.PendingWebhookNotifications(ctx, 10)
	if err != nil {
		t.Fatalf("pending after cap: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending after cap = %d, want 0", len(pending))
	}
}
