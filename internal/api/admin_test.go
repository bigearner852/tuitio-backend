package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tetedu/tuitio-backend/internal/store"
)

var (
	aliceToken = strings.Repeat("a", 32)
	bobToken   = strings.Repeat("b", 32)
)

func adminRequest(method, path, token, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func auditEntries(t *testing.T, srv *Server) []store.AdminAudit {
	t.Helper()
	items, _, err := srv.store.AdminAuditPage(context.Background(), "", store.MaxPageLimit)
	if err != nil {
		t.Fatalf("read audit trail: %v", err)
	}
	return items
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestAdminAPIDisabledWithoutTokens pins the fail-closed default: a deployment
// that configures no identities exposes no admin action.
func TestAdminAPIDisabledWithoutTokens(t *testing.T) {
	srv := New(nil).WithReconcileTrigger(func() bool {
		t.Error("reconcile ran with the admin API disabled")
		return true
	})
	for _, rt := range srv.adminRoutes() {
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, adminRequest(rt.method, rt.pattern, "", ""))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s = %d, want 503", rt.method, rt.pattern, rec.Code)
		}
	}
}

// TestAuditTrailHasNoMutatingRoute checks that the trail can only be read over
// HTTP, and that no route under /api/admin/ is registered around adminRoutes,
// which is what applies authentication and auditing.
func TestAuditTrailHasNoMutatingRoute(t *testing.T) {
	srv := New(nil)
	wrapped := map[string]bool{}
	for _, rt := range srv.adminRoutes() {
		wrapped[rt.method+" "+rt.pattern] = true
	}
	for _, rt := range srv.routes() {
		if strings.HasPrefix(rt.pattern, "/api/admin") && !wrapped[rt.method+" "+rt.pattern] {
			t.Errorf("%s %s bypasses adminRoutes", rt.method, rt.pattern)
		}
	}
	for _, method := range []string{http.MethodDelete, http.MethodPut, http.MethodPatch, http.MethodPost} {
		for _, path := range []string{"/api/admin/audit", "/api/admin/audit/1"} {
			if _, pattern := srv.routesMux().Handler(httptest.NewRequest(method, path, nil)); pattern != "" {
				t.Errorf("%s %s is served by %q", method, path, pattern)
			}
		}
	}
}

func TestAdminAudit(t *testing.T) {
	triggered, running := 0, false
	srv := newTestServer(t).
		WithAdminTokens(map[string]string{"alice": aliceToken, "bob": bobToken}).
		WithReconcileTrigger(func() bool { triggered++; return !running })
	h := srv.RoutesWithCORS(nil)
	do := func(req *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("rejects bad credentials without acting", func(t *testing.T) {
		before := len(auditEntries(t, srv))
		for _, auth := range []string{"", "Bearer", "Bearer ", "Bearer wrong", "Basic " + aliceToken, "Bearer " + aliceToken + "x", aliceToken} {
			req := adminRequest(http.MethodPost, "/api/admin/reconcile", "", "")
			req.Header.Set("Authorization", auth)
			if rec := do(req); rec.Code != http.StatusUnauthorized {
				t.Errorf("Authorization %q = %d, want 401", auth, rec.Code)
			}
		}
		if triggered != 0 {
			t.Errorf("reconcile ran %d times for unauthenticated callers", triggered)
		}
		if after := len(auditEntries(t, srv)); after != before {
			t.Errorf("anonymous requests added %d audit rows", after-before)
		}
	})

	t.Run("records every field", func(t *testing.T) {
		body := `{"reason":"gap at ledger 42"}`
		req := adminRequest(http.MethodPost, "/api/admin/reconcile", bobToken, body)
		req.RemoteAddr = "203.0.113.7:5555"
		req.Header.Set("X-Forwarded-For", "198.51.100.9")
		req.Header.Set("X-Request-Id", "req-1")
		rec := do(req)
		if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), "started") {
			t.Fatalf("reconcile = %d %s", rec.Code, rec.Body)
		}
		got := auditEntries(t, srv)[0]
		if got.ID == 0 || got.At.IsZero() {
			t.Errorf("entry has no id or time: %+v", got)
		}
		want := store.AdminAudit{
			ID: got.ID, At: got.At,
			Actor: "bob", Action: "POST /api/admin/reconcile", Method: "POST", Path: "/api/admin/reconcile",
			IP: "203.0.113.7", ForwardedFor: "198.51.100.9", RequestID: "req-1",
			BodySHA256: sha256Hex(body), Status: http.StatusAccepted,
		}
		if got != want {
			t.Errorf("entry = %+v\nwant    %+v", got, want)
		}
	})

	t.Run("reports a pass already in flight", func(t *testing.T) {
		running = true
		defer func() { running = false }()
		if rec := do(adminRequest(http.MethodPost, "/api/admin/reconcile", aliceToken, "")); !strings.Contains(rec.Body.String(), "already_running") {
			t.Errorf("body = %s", rec.Body)
		}
	})

	t.Run("every admin route is audited", func(t *testing.T) {
		for _, rt := range srv.adminRoutes() {
			before := len(auditEntries(t, srv))
			rec := do(adminRequest(rt.method, rt.pattern, aliceToken, ""))
			entries := auditEntries(t, srv)
			if len(entries) != before+1 {
				t.Errorf("%s %s added %d entries, want 1", rt.method, rt.pattern, len(entries)-before)
				continue
			}
			if e := entries[0]; e.Actor != "alice" || e.Status != rec.Code || e.BodySHA256 != sha256Hex("") {
				t.Errorf("%s %s entry = %+v, response status %d", rt.method, rt.pattern, e, rec.Code)
			}
		}
	})

	t.Run("client errors are audited with their status", func(t *testing.T) {
		if rec := do(adminRequest(http.MethodGet, "/api/admin/audit?cursor=!!", aliceToken, "")); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad cursor = %d, want 400", rec.Code)
		}
		if e := auditEntries(t, srv)[0]; e.Status != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", e.Status)
		}

		before := triggered
		if rec := do(adminRequest(http.MethodPost, "/api/admin/reconcile", aliceToken, strings.Repeat("x", maxAdminBody+1))); rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized body = %d, want 413", rec.Code)
		}
		if triggered != before {
			t.Error("handler ran for an oversized body")
		}
		if e := auditEntries(t, srv)[0]; e.Status != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", e.Status)
		}
	})

	t.Run("a malformed header cannot suppress the entry", func(t *testing.T) {
		before := len(auditEntries(t, srv))
		req := adminRequest(http.MethodPost, "/api/admin/reconcile", aliceToken, "")
		req.Header.Set("X-Forwarded-For", "\xff\x00'; DROP TABLE admin_audit; --")
		if rec := do(req); rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d", rec.Code)
		}
		if after := len(auditEntries(t, srv)); after != before+1 {
			t.Errorf("added %d entries, want 1", after-before)
		}
	})

	t.Run("a disconnected client is still audited", func(t *testing.T) {
		before := len(auditEntries(t, srv))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		do(adminRequest(http.MethodPost, "/api/admin/reconcile", aliceToken, "").WithContext(ctx))
		if after := len(auditEntries(t, srv)); after != before+1 {
			t.Errorf("added %d entries, want 1", after-before)
		}
	})

	t.Run("handler sees the body and a panic is audited", func(t *testing.T) {
		var seen string
		boom := srv.admin(route{"POST", "/api/admin/boom", func(_ http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			seen = string(b)
			panic("boom")
		}})
		func() {
			defer func() {
				if p := recover(); p != "boom" {
					t.Errorf("recovered %v, want the handler's panic", p)
				}
			}()
			boom(httptest.NewRecorder(), adminRequest(http.MethodPost, "/api/admin/boom", aliceToken, "payload"))
		}()
		if seen != "payload" {
			t.Errorf("handler read %q", seen)
		}
		if e := auditEntries(t, srv)[0]; e.Action != "POST /api/admin/boom" || e.Status != http.StatusInternalServerError {
			t.Errorf("entry = %+v", e)
		}
	})

	t.Run("feed paginates and is never cached", func(t *testing.T) {
		rec := do(adminRequest(http.MethodGet, "/api/admin/audit?limit=2", aliceToken, ""))
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		var page struct {
			Items []store.AdminAudit `json:"items"`
			Next  string             `json:"next_cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(page.Items) != 2 || page.Next == "" {
			t.Fatalf("page = %+v", page)
		}
		last := page.Items[1].ID
		rec = do(adminRequest(http.MethodGet, "/api/admin/audit?limit=2&cursor="+page.Next, aliceToken, ""))
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(page.Items) != 2 || page.Items[0].ID >= last {
			t.Errorf("second page = %+v, want ids below %d", page.Items, last)
		}
	})

	// Last, because it closes the store.
	t.Run("success is withheld when the entry cannot be written", func(t *testing.T) {
		srv.store.Close()
		rec := do(adminRequest(http.MethodPost, "/api/admin/reconcile", aliceToken, ""))
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "started") {
			t.Errorf("response = %d %s, want a bare 500", rec.Code, rec.Body)
		}
	})
}
