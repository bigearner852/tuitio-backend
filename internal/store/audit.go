package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// auditSchema holds the admin audit trail. The table is append-only at the
// database level, not just by convention: row triggers reject UPDATE and DELETE
// and a statement trigger rejects TRUNCATE, so neither a future handler nor a
// stray query through this service's connection can rewrite history. (The table
// owner can still drop the triggers; guarding against that needs a separate
// database role.)
const auditSchema = `
CREATE TABLE IF NOT EXISTS admin_audit (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor         TEXT NOT NULL,
    action        TEXT NOT NULL,
    method        TEXT NOT NULL,
    path          TEXT NOT NULL,
    ip            TEXT NOT NULL,
    forwarded_for TEXT NOT NULL DEFAULT '',
    request_id    TEXT NOT NULL DEFAULT '',
    body_sha256   TEXT NOT NULL,
    status        INT NOT NULL
);

CREATE OR REPLACE FUNCTION admin_audit_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'admin_audit is append-only: % is not allowed', TG_OP;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE TRIGGER admin_audit_no_change
    BEFORE UPDATE OR DELETE ON admin_audit
    FOR EACH ROW EXECUTE FUNCTION admin_audit_append_only();
CREATE OR REPLACE TRIGGER admin_audit_no_truncate
    BEFORE TRUNCATE ON admin_audit
    FOR EACH STATEMENT EXECUTE FUNCTION admin_audit_append_only();
`

// AdminAudit is one entry in the admin audit trail.
type AdminAudit struct {
	ID int64     `json:"id"`
	At time.Time `json:"at"`
	// Actor is the authenticated identity that made the request.
	Actor string `json:"actor"`
	// Action is the matched route, e.g. "POST /api/admin/reconcile".
	Action string `json:"action"`
	Method string `json:"method"`
	Path   string `json:"path"`
	// IP is the address of the TCP peer. Behind a reverse proxy that is the
	// proxy, so ForwardedFor keeps the X-Forwarded-For header alongside it. The
	// header is client-influenced and therefore a hint, not evidence.
	IP           string `json:"ip"`
	ForwardedFor string `json:"forwarded_for"`
	RequestID    string `json:"request_id"`
	BodySHA256   string `json:"body_sha256"`
	Status       int    `json:"status"`
}

// maxAuditText bounds each caller-influenced audit column, so a huge header
// cannot bloat a table that by design is never pruned.
const maxAuditText = 1024

// auditText makes s storable as Postgres text. Postgres rejects NUL and invalid
// UTF-8, and headers and decoded paths can carry both; without this a caller
// could suppress their own audit entry by sending a malformed header.
func auditText(s string) string {
	if len(s) > maxAuditText {
		s = s[:maxAuditText]
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
}

// RecordAdminAudit appends one entry to the audit trail. ID and At are assigned
// by the database. There is deliberately no update or delete counterpart.
func (s *Store) RecordAdminAudit(ctx context.Context, e AdminAudit) error {
	_, err := s.currentPool().Exec(ctx, `
		INSERT INTO admin_audit (actor, action, method, path, ip, forwarded_for, request_id, body_sha256, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		auditText(e.Actor), auditText(e.Action), auditText(e.Method), auditText(e.Path), auditText(e.IP),
		auditText(e.ForwardedFor), auditText(e.RequestID), auditText(e.BodySHA256), e.Status)
	return err
}

// DecodeAdminAuditCursor parses an audit-trail cursor into the entry id it
// points at.
func DecodeAdminAuditCursor(s string) (int64, error) {
	payload, err := decodeCursor(s)
	if err != nil {
		return 0, err
	}
	id, err := strconv.ParseInt(payload, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid cursor")
	}
	return id, nil
}

// AdminAuditPage returns up to limit audit entries, newest first,
// keyset-paginated on id.
func (s *Store) AdminAuditPage(ctx context.Context, cursor string, limit int) ([]AdminAudit, string, error) {
	args := []any{}
	query := `
		SELECT id, at, actor, action, method, path, ip, forwarded_for, request_id, body_sha256, status
		FROM admin_audit`
	if cursor != "" {
		id, err := DecodeAdminAuditCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		query += ` WHERE id < $1`
		args = append(args, id)
	}
	query += ` ORDER BY id DESC LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit+1)

	rows, err := s.currentPool().Query(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]AdminAudit, 0)
	for rows.Next() {
		var e AdminAudit
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.Action, &e.Method, &e.Path, &e.IP,
			&e.ForwardedFor, &e.RequestID, &e.BodySHA256, &e.Status); err != nil {
			return nil, "", err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	items, next := nextCursorFromOverflow(out, limit, func(e AdminAudit) string { return encodeCursorInt(e.ID) })
	return items, next, nil
}
