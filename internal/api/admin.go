package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/tetedu/tuitio-backend/internal/log"
	"github.com/tetedu/tuitio-backend/internal/store"
)

const (
	// maxAdminBody caps an admin request body, which is read in full so it can
	// be hashed before the handler runs.
	maxAdminBody = 1 << 20
	// auditWriteTimeout bounds the audit insert, which runs detached from the
	// request context.
	auditWriteTimeout = 5 * time.Second
)

// adminIdentity is a named admin credential. Only the token's hash is kept.
type adminIdentity struct {
	name      string
	tokenHash [sha256.Size]byte
}

// WithAdminTokens enables the /api/admin routes for the given identities, a map
// of identity name to bearer token. With none configured those routes answer
// 503, so a deployment that forgets to set them is closed rather than open.
func (s *Server) WithAdminTokens(tokens map[string]string) *Server {
	s.admins = nil
	for name, token := range tokens {
		s.admins = append(s.admins, adminIdentity{name: name, tokenHash: sha256.Sum256([]byte(token))})
	}
	return s
}

// WithReconcileTrigger attaches the function POST /api/admin/reconcile calls to
// start a pass. It must not block, and reports false when a pass was already in
// flight.
func (s *Server) WithReconcileTrigger(trigger func() bool) *Server {
	s.triggerReconcile = trigger
	return s
}

// adminRoutes lists every admin-only endpoint. routes wraps each one in admin,
// so adding a route here is all it takes to get it authenticated and audited.
func (s *Server) adminRoutes() []route {
	return []route{
		{"POST", "/api/admin/reconcile", s.adminReconcile},
		{"GET", "/api/admin/audit", s.adminAudit},
		{"POST", "/api/admin/reload", s.reloadConfig},
	}
}

// admin authenticates a request, runs the handler, and appends an audit entry
// before any of the response reaches the client. If the entry cannot be written
// the client gets a 500 in place of the handler's response: the action may have
// taken effect, but it is never reported as a success without a record of it.
//
// Requests that fail authentication are logged but not written to the table.
// They have no identity to record, and the table is never pruned, so storing
// them would let anonymous callers fill the database.
func (s *Server) admin(rt route) http.HandlerFunc {
	action := rt.method + " " + rt.pattern
	return func(w http.ResponseWriter, r *http.Request) {
		if len(s.admins) == 0 {
			writeError(w, http.StatusServiceUnavailable, "admin API is disabled")
			return
		}
		actor, ok := s.authenticateAdmin(r)
		if !ok {
			slog.Default().WarnContext(r.Context(), "admin authentication failed",
				"action", action, "ip", peerIP(r), "forwarded_for", r.Header.Get("X-Forwarded-For"))
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "missing or invalid admin token")
			return
		}

		rec := &bodyRecorder{ResponseWriter: w}
		// On a read error this holds what arrived before it, so an oversized
		// body is recorded by the hash of its first maxAdminBody bytes.
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAdminBody))
		var panicked any
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			writeError(rec, http.StatusRequestEntityTooLarge, "request body too large")
		case err != nil:
			writeError(rec, http.StatusBadRequest, "could not read request body")
		default:
			r.Body = io.NopCloser(bytes.NewReader(body))
			panicked = runRecovered(rt.handler, rec, r)
		}
		switch {
		case panicked != nil:
			rec.status = http.StatusInternalServerError
		case rec.status == 0:
			rec.status = http.StatusOK
		}

		sum := sha256.Sum256(body)
		entry := store.AdminAudit{
			Actor:        actor,
			Action:       action,
			Method:       r.Method,
			Path:         r.URL.Path,
			IP:           peerIP(r),
			ForwardedFor: strings.Join(r.Header.Values("X-Forwarded-For"), ", "),
			RequestID:    log.RequestID(r.Context()),
			BodySHA256:   hex.EncodeToString(sum[:]),
			Status:       rec.status,
		}
		// Detached from the request so a client that disconnects after acting
		// cannot cancel the record of it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), auditWriteTimeout)
		defer cancel()
		auditErr := s.store.RecordAdminAudit(ctx, entry)
		if auditErr != nil {
			// The log line is the fallback record, so it carries the whole entry.
			slog.Default().ErrorContext(ctx, "admin audit write failed", "error", auditErr, "entry", entry)
		}
		if panicked != nil {
			panic(panicked)
		}
		if auditErr != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.body)
	}
}

// runRecovered calls h and returns the value it panicked with, if any, so the
// caller can audit the request before letting the panic continue.
func runRecovered(h http.HandlerFunc, w http.ResponseWriter, r *http.Request) (panicked any) {
	defer func() { panicked = recover() }()
	h(w, r)
	return nil
}

// authenticateAdmin resolves the request's bearer token to an identity. Every
// configured token is compared, in constant time, so timing reveals neither a
// near miss nor which identity matched.
func (s *Server) authenticateAdmin(r *http.Request) (string, bool) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	got := sha256.Sum256([]byte(token))
	name, ok := "", false
	for _, a := range s.admins {
		if subtle.ConstantTimeCompare(got[:], a.tokenHash[:]) == 1 {
			name, ok = a.name, true
		}
	}
	return name, ok
}

// peerIP is the address of the TCP peer, which behind a proxy is the proxy.
func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// adminReconcile starts a reconciliation pass in the background. Its outcome is
// reported by GET /api/indexer once it finishes.
func (s *Server) adminReconcile(w http.ResponseWriter, _ *http.Request) {
	if s.triggerReconcile == nil {
		writeError(w, http.StatusServiceUnavailable, "reconciliation is not available")
		return
	}
	status := "started"
	if !s.triggerReconcile() {
		status = "already_running"
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": status})
}

// adminAudit serves the audit trail, newest first. Reading it is itself an
// admin action, so each read appends an entry too.
func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request) {
	limit, cursor, ok := s.pageParams(w, r)
	if !ok {
		return
	}
	if cursor != "" {
		if _, err := store.DecodeAdminAuditCursor(cursor); err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	items, next, err := s.store.AdminAuditPage(r.Context(), cursor, limit)
	if err != nil {
		writeInternal(w, r, "list admin audit", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)})
}
