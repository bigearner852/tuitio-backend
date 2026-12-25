package store

import (
	"context"
	"strings"
	"testing"
)

// TestAdminAuditIsAppendOnly proves the database itself refuses to rewrite the
// trail, and that re-running the migration neither fails nor loses entries.
func TestAdminAuditIsAppendOnly(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	ctx := context.Background()
	if err := st.RecordAdminAudit(ctx, AdminAudit{Actor: "alice", Status: 202}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := st.migrate(ctx); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	for _, stmt := range []string{
		`UPDATE admin_audit SET actor = 'mallory'`,
		`DELETE FROM admin_audit`,
		`TRUNCATE admin_audit`,
	} {
		if _, err := st.pool.Exec(ctx, stmt); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v, want an append-only refusal", stmt, err)
		}
	}
	items, _, err := st.AdminAuditPage(ctx, "", 10)
	if err != nil || len(items) != 1 || items[0].Actor != "alice" {
		t.Errorf("trail = %+v, %v; want the original entry", items, err)
	}
}
