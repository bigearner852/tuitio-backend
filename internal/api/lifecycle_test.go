package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

func TestGrantLifecycleHandler(t *testing.T) {
	srv := newTestServer(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	events := []struct {
		id, tx, name string
		ledger       int64
		offset       time.Duration
		payload      map[string]any
	}{
		{"evt-001", "tx-create", "grant_created", 200, 0, map[string]any{
			"GrantID": 0, "Sponsor": "GSPONSOR",
		}},
		{"evt-002", "tx-attest", "term_attested", 201, 10 * time.Second, map[string]any{
			"GrantID": 0, "TermIndex": 0, "Institution": "GSCHOOL", "AttestedAt": start.Add(10 * time.Second).Unix(),
		}},
		{"evt-003", "tx-dispute", "term_disputed", 202, 70 * time.Second, map[string]any{
			"GrantID": 0, "TermIndex": 0, "Sponsor": "GSPONSOR", "DisputedAt": start.Add(70 * time.Second).Unix(),
		}},
		{"evt-004", "tx-refund", "term_refunded", 203, 100 * time.Second, map[string]any{
			"GrantID": 0, "TermIndex": 0, "Sponsor": "GSPONSOR",
		}},
		{"evt-005", "tx-refund", "dispute_resolved", 203, 100 * time.Second, map[string]any{
			"GrantID": 0, "TermIndex": 0, "Released": false,
		}},
	}
	for _, event := range events {
		closedAt := start.Add(event.offset)
		if err := srv.store.(*store.Store).RecordActivity(ctx, event.ledger, event.id, event.tx, "escrow", event.name, event.payload, "", closedAt); err != nil {
			t.Fatalf("record %s: %v", event.name, err)
		}
	}

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/grants/0/lifecycle", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body grantLifecycleResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.GrantID != 0 || len(body.Transitions) != 4 {
		t.Fatalf("lifecycle = %+v, want grant 0 with four state transitions", body)
	}
	created, attested, disputed, refunded := body.Transitions[0], body.Transitions[1], body.Transitions[2], body.Transitions[3]
	if created.Entity != "grant" || created.ToState != "active" || created.Actor == nil || *created.Actor != "GSPONSOR" {
		t.Errorf("grant creation transition = %+v", created)
	}
	if attested.Entity != "term" || attested.FromState == nil || *attested.FromState != "pending" ||
		attested.ToState != "attested" || attested.Actor == nil || *attested.Actor != "GSCHOOL" {
		t.Errorf("attestation transition = %+v", attested)
	}
	if disputed.FromState == nil || *disputed.FromState != "attested" || disputed.ToState != "disputed" ||
		disputed.DurationSeconds == nil || *disputed.DurationSeconds != 60 {
		t.Errorf("dispute transition = %+v, want duration 60 seconds", disputed)
	}
	if refunded.FromState == nil || *refunded.FromState != "disputed" || refunded.ToState != "refunded" ||
		refunded.DurationSeconds == nil || *refunded.DurationSeconds != 30 ||
		refunded.Actor == nil || *refunded.Actor != "GSPONSOR" {
		t.Errorf("resolution transition = %+v, want refund by sponsor after 30 seconds", refunded)
	}
	if refunded.TimestampSource != "ledger" || !refunded.Timestamp.Equal(start.Add(100*time.Second)) {
		t.Errorf("resolution timestamp/source = %s/%s", refunded.Timestamp, refunded.TimestampSource)
	}

	rec = httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/grants/99/lifecycle", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing grant status = %d, want 404", rec.Code)
	}
}
