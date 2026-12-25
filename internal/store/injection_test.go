package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// injectionSeeds are the adversarial strings every fuzz target starts from. A
// plain `go test` run replays all of them; `go test -fuzz` mutates them.
var injectionSeeds = []string{
	"",
	"GSPONSOR",
	// Quote breaking, tautologies and comments.
	"'", "''", `"`, `\`, `\'`, "`",
	"' OR '1'='1", "' OR 1=1 --", "') OR ('1'='1", "GSPONSOR' OR 'a'='a", "GSPONSOR'--", "GSPONSOR'/*", "*/",
	// Stacked queries and data-changing statements.
	"'; DROP TABLE grants; --", "'; DELETE FROM institutions; --", "'; UPDATE grants SET status='completed'; --",
	"1; TRUNCATE activity", "'; ALTER TABLE admin_audit DISABLE TRIGGER ALL; --",
	// Reading across tables, and time- and error-based probes.
	"' UNION SELECT address, payout, name, country, status, registered_at FROM institutions --",
	"'||(SELECT pg_sleep(30))||'", "' AND 1=CAST(version() AS int) --",
	// Postgres-specific quoting, placeholders, casts and COPY.
	"$1", "$2", "$$; DROP TABLE terms; $$", "$x$ OR 1=1 $x$", "E'\\x27'", `U&'\0027'`, "x'::text; --", "'; COPY grants TO PROGRAM 'id'; --",
	// Pattern and format metacharacters.
	"%", "_", "%'", "%s%d%n", "{}", "[]", "NULL", "null", "DEFAULT",
	// Control characters and escape sequences.
	"\x00", "a\x00' OR 1=1 --", "\n'; SELECT 1; --\n", "\r\n", "\t", "\x1b[31m", `\x27`, `\u0027`, "%27%20OR%201=1",
	// Unicode: quote look-alikes, combining and zero-width characters, bidi
	// overrides, a BOM, astral and boundary code points, normalization pairs.
	"\u02bc OR 1=1", "\u2019 OR \u20191\u2019=\u20191", "\uff07 OR 1=1 --", "e\u0301", "\u00e9", "G\u200bSPONSOR", "\u202e'--", "\ufeffGSPONSOR",
	"\U0001f393", "\uffff", "\U0010ffff", "\u0130", "GSPONSOR ",
	// Invalid UTF-8: overlong quote and NUL, a lone surrogate, truncation, and a
	// multibyte lead that would swallow a following quote if misread.
	"\xc0\xa7 OR 1=1", "\xc0\x80", "\xed\xa0\x80", "\xe2\x82", "\xbf' OR 1=1 --", "\xff",
}

// maxFuzzWrite keeps written values under the btree index row limit, which a
// long value hits whatever it contains.
const maxFuzzWrite = 512

// newFuzzStore boots a seeded Postgres on a free port. The port cannot be fixed
// as in newTestStore: `go test -fuzz` runs the target in several processes.
func newFuzzStore(f *testing.F) *Store {
	f.Helper()
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		f.Fatalf("find a free port: %v", err)
	}
	port := uint32(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()

	dir := f.TempDir()
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().Version(embeddedpostgres.V17).
		RuntimePath(dir).DataPath(dir + "/data").
		Username("tuitio").Password("tuitio").Database("tuitio").
		Port(port).Logger(io.Discard))
	if err := pg.Start(); err != nil {
		f.Fatalf("start embedded postgres: %v", err)
	}
	f.Cleanup(func() { _ = pg.Stop() })

	st, err := Connect(context.Background(), fmt.Sprintf("postgres://tuitio:tuitio@localhost:%d/tuitio?sslmode=disable", port))
	if err != nil {
		f.Fatalf("connect: %v", err)
	}
	f.Cleanup(st.Close)

	ctx := context.Background()
	// Institutions are seeded first: grants carry a foreign key to the
	// institution address, so the referenced rows must exist beforehand.
	for i, addr := range []string{"GSCHOOL", "GOTHER"} {
		if err := st.ReconcileInstitution(ctx, Institution{Address: addr, Payout: addr, Name: addr, Country: "RW", Status: "verified", RegisteredAt: int64(1000 * (i + 1))}); err != nil {
			f.Fatalf("seed institution: %v", err)
		}
	}
	for i, g := range []Grant{
		{Sponsor: "GSPONSOR", Institution: "GSCHOOL", Status: "active"},
		{Sponsor: "GSPONSOR", Institution: "GOTHER", Status: "completed"},
		{Sponsor: "GSECRET", Institution: "GSCHOOL", Status: "active"},
	} {
		g.GrantID, g.Beneficiary, g.Token, g.TermAmount, g.TermsTotal = int64(i), "GSTUDENT", "CTOKEN", 100, 2
		if err := st.ReconcileGrant(ctx, g); err != nil {
			f.Fatalf("seed grant: %v", err)
		}
		if err := st.ReconcileTerm(ctx, Term{GrantID: int64(i), Status: "attested", ReleaseAfter: 10}); err != nil {
			f.Fatalf("seed term: %v", err)
		}
	}
	if err := st.RecordActivity(ctx, 1, "evt", "tx", "registry", "seed", map[string]string{"k": "v"}, "", time.Time{}); err != nil {
		f.Fatalf("seed activity: %v", err)
	}
	if err := st.RecordAdminAudit(ctx, AdminAudit{Actor: "seed"}); err != nil {
		f.Fatalf("seed audit: %v", err)
	}
	return st
}

// fingerprint summarizes everything an injected statement could disturb: each
// row the seed wrote, and the tables and enabled triggers that exist. Rows added
// by the write target use ids and keys outside the seeded set.
func fingerprint(t testing.TB, st *Store) string {
	t.Helper()
	var out string
	err := st.pool.QueryRow(context.Background(), `
		SELECT concat_ws(E'\n',
		  (SELECT string_agg(g::text, ';' ORDER BY grant_id) FROM grants g WHERE grant_id < 3),
		  (SELECT string_agg(x::text, ';' ORDER BY grant_id) FROM terms x WHERE grant_id < 3),
		  (SELECT string_agg(i::text, ';' ORDER BY address) FROM institutions i WHERE address IN ('GSCHOOL', 'GOTHER')),
		  (SELECT string_agg(a::text, ';') FROM activity a WHERE event = 'seed' AND ledger = 1),
		  (SELECT string_agg(l::text, ';') FROM admin_audit l WHERE id = 1),
		  (SELECT string_agg(relname, ',' ORDER BY relname) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'),
		  (SELECT string_agg(tgname || tgenabled::text, ',' ORDER BY tgname) FROM pg_trigger WHERE NOT tgisinternal))`).Scan(&out)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	return out
}

// storable reports whether Postgres text can hold s: valid UTF-8 without NUL.
func storable(s string) bool { return utf8.ValidString(s) && !strings.Contains(s, "\x00") }

// sameGrants compares two grant slices for the fuzz check. An empty result and
// a nil result mean the same thing here: the paginated query normalizes an
// empty page to a non-nil slice (so JSON renders "items": []), while the Go
// baseline leaves it nil. Any non-empty difference still fails, so an injected
// value that widened, narrowed or redirected the query is caught.
func sameGrants(got, want []Grant) bool {
	if len(got) == 0 && len(want) == 0 {
		return true
	}
	return reflect.DeepEqual(got, want)
}

// checkErr asserts the only two outcomes a bound parameter may have. A storable
// string succeeds; any other is refused as bad *data* (SQLSTATE 22021). Anything
// else, a syntax error above all, means the value was parsed as SQL.
func checkErr(t *testing.T, op, s string, err error) {
	t.Helper()
	if storable(s) {
		if err != nil {
			t.Fatalf("%s(%q): %v", op, s, err)
		}
		return
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "22021" {
		t.Fatalf("%s(%q): error %v, want SQLSTATE 22021", op, s, err)
	}
}

// FuzzReadParams feeds one adversarial string into every string parameter of
// every read query and compares each result with the same filter computed in Go,
// so a value that widened, narrowed or redirected a query is caught.
func FuzzReadParams(f *testing.F) {
	for _, s := range injectionSeeds {
		f.Add(s)
	}
	st := newFuzzStore(f)
	baseline := fingerprint(f, st)
	all, err := st.Grants(context.Background(), "", "", "")
	if err != nil {
		f.Fatalf("list grants: %v", err)
	}

	f.Fuzz(func(t *testing.T, s string) {
		// Also bounds pg_sleep: a sleeping query surfaces as an error.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		for _, p := range []struct {
			name                         string
			sponsor, institution, status string
			match                        func(Grant) bool
		}{
			{"sponsor", s, "", "", func(g Grant) bool { return g.Sponsor == s }},
			{"institution", "", s, "", func(g Grant) bool { return g.Institution == s }},
			{"status", "", "", s, func(g Grant) bool { return g.Status == s }},
		} {
			var want []Grant
			for _, g := range all {
				if s == "" || p.match(g) {
					want = append(want, g)
				}
			}
			got, err := st.Grants(ctx, p.sponsor, p.institution, p.status)
			checkErr(t, "Grants "+p.name, s, err)
			if err == nil && !sameGrants(got, want) {
				t.Fatalf("Grants %s=%q returned %v, want %v", p.name, s, got, want)
			}
			// A cursor above every id switches GrantsPage to its other SQL shape.
			for _, cursor := range []string{"", encodeCursorInt(100)} {
				got, _, err := st.GrantsPage(ctx, p.sponsor, p.institution, p.status, cursor, 10)
				checkErr(t, "GrantsPage "+p.name, s, err)
				if err == nil && !sameGrants(got, want) {
					t.Fatalf("GrantsPage %s=%q cursor=%q returned %v, want %v", p.name, s, cursor, got, want)
				}
			}
		}

		// A single-row lookup finds a row only for exactly its own address.
		known := s == "GSCHOOL" || s == "GOTHER"
		inst, err := st.Institution(ctx, s)
		if known || !storable(s) {
			checkErr(t, "Institution", s, err)
		} else if !isNoRows(err) {
			t.Fatalf("Institution(%q) = %+v, %v; want no rows", s, inst, err)
		}
		stats, err := st.InstitutionStats(ctx, s)
		if known || !storable(s) {
			checkErr(t, "InstitutionStats", s, err)
		} else if !isNoRows(err) {
			t.Fatalf("InstitutionStats(%q) = %+v, %v; want no rows", s, stats, err)
		}

		// The address inside an institution cursor is client-controlled text. The
		// timestamp sits between the two schools', so it alone decides the page.
		page, _, err := st.InstitutionsPage(ctx, encodeInstitutionCursor(Institution{RegisteredAt: 1500, Address: s}), 10)
		checkErr(t, "InstitutionsPage cursor address", s, err)
		if err == nil && (len(page) != 1 || page[0].Address != "GSCHOOL") {
			t.Fatalf("InstitutionsPage with cursor address %q returned %v", s, page)
		}

		// Raw and wrapped strings as whole cursors: whatever the decoder accepts
		// must also run cleanly, and whatever it rejects must not reach SQL.
		for _, cursor := range []string{s, encodeCursor(s), encodeCursor("1|" + s), encodeCursor("1." + s)} {
			checkCursor(t, "GrantsPage", cursor, decodeErr(DecodeGrantCursor(cursor)), func() error {
				_, _, err := st.GrantsPage(ctx, "", "", "", cursor, 10)
				return err
			})
			checkCursor(t, "AdminAuditPage", cursor, decodeErr(DecodeAdminAuditCursor(cursor)), func() error {
				_, _, err := st.AdminAuditPage(ctx, cursor, 10)
				return err
			})
			_, _, actErr := DecodeActivityCursor(cursor)
			checkCursor(t, "ActivityPage", cursor, actErr, func() error {
				_, _, err := st.ActivityPage(ctx, cursor, 10)
				return err
			})
			_, addr, instErr := DecodeInstitutionCursor(cursor)
			if instErr != nil || storable(addr) {
				checkCursor(t, "InstitutionsPage", cursor, instErr, func() error {
					_, _, err := st.InstitutionsPage(ctx, cursor, 10)
					return err
				})
			}
		}

		// limit reaches SQL only as an integer inside the page bounds.
		if n, err := ParsePageLimit(s); err == nil && (n < 1 || n > MaxPageLimit) {
			t.Fatalf("ParsePageLimit(%q) = %d, outside [1, %d]", s, n, MaxPageLimit)
		}

		if got := fingerprint(t, st); got != baseline {
			t.Fatalf("reading with %q changed the database:\n%s\nwas:\n%s", s, got, baseline)
		}
	})
}

func decodeErr(_ int64, err error) error { return err }

// checkCursor asserts that a query succeeds exactly when its cursor decodes, and
// that a refusal comes from the decoder rather than from Postgres. An empty
// cursor is not decoded at all: it asks for the first page.
func checkCursor(t *testing.T, op, cursor string, decode error, query func() error) {
	t.Helper()
	if cursor == "" {
		decode = nil
	}
	err := query()
	if (err == nil) != (decode == nil) {
		t.Fatalf("%s(cursor %q): query error %v, decode error %v", op, cursor, err, decode)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		t.Fatalf("%s(cursor %q): cursor text reached Postgres: %v", op, cursor, err)
	}
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// FuzzWriteParams feeds one adversarial string into every string parameter of
// every write, then checks that it was stored byte for byte and that no other
// row, table or trigger changed.
func FuzzWriteParams(f *testing.F) {
	for _, s := range injectionSeeds {
		f.Add(s)
	}
	st := newFuzzStore(f)
	baseline := fingerprint(f, st)

	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > maxFuzzWrite || s == "GSCHOOL" || s == "GOTHER" {
			t.Skip()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		const id = 900

		cleanup := func() {
			if _, err := st.pool.Exec(ctx, `DELETE FROM grants WHERE grant_id = $1`, id); err != nil {
				t.Fatalf("cleanup grants: %v", err)
			}
			if _, err := st.pool.Exec(ctx, `DELETE FROM terms WHERE grant_id = $1`, id); err != nil {
				t.Fatalf("cleanup terms: %v", err)
			}
			if _, err := st.pool.Exec(ctx, `DELETE FROM institutions WHERE address NOT IN ('GSCHOOL', 'GOTHER')`); err != nil {
				t.Fatalf("cleanup institutions: %v", err)
			}
			if _, err := st.pool.Exec(ctx, `DELETE FROM activity WHERE ledger = $1`, id); err != nil {
				t.Fatalf("cleanup activity: %v", err)
			}
		}
		cleanup()

		// Indexer writes. Each runs alone so one rejection cannot mask another.
		// Status columns are constrained to a fixed enum by CHECK constraints, so
		// an arbitrary value there is rejected as out-of-range data rather than
		// stored; they are therefore not an injection surface and carry valid
		// values here so the rows round-trip. Every unconstrained text column
		// still carries the adversarial string s.
		inst := Institution{Address: s, Payout: s, Name: s, Country: s, Status: "verified", RegisteredAt: 1}
		grant := Grant{GrantID: id, Sponsor: s, Beneficiary: s, Institution: s, Token: s, TermAmount: 1, TermsTotal: 1, NextTerm: 1, Status: "completed", CreatedAt: 1}
		term := Term{GrantID: id, Status: "attested", AttestedAt: 1, ReleaseAfter: 1}
		for _, w := range []any{
			UpsertInstitution{Address: s, Payout: "p", Name: s, Country: s, Status: "pending", RegisteredAt: 1},
			SetInstitutionStatus{Address: s, Status: "verified"},
			SetPayout{Address: s, Payout: s},
			UpsertGrant{GrantID: id, Sponsor: s, Beneficiary: s, Institution: s, Token: s, TermAmount: 1, TermsTotal: 1, CreatedAt: 1},
			UpsertTerm{GrantID: id, Status: "attested", AttestedAt: 1, ReleaseAfter: 1},
			AdvanceTerm{GrantID: id, NextTerm: 1, StatusIfDone: "completed"},
		} {
			checkErr(t, fmt.Sprintf("Apply %T", w), s, st.Apply(ctx, []Applied{{Event: s, TxHash: s, Contract: s, Decoded: w}}, 1))
		}
		verifyWritten(ctx, t, st, inst, grant, term)
		checkErr(t, "Apply SetGrantStatus", s, st.Apply(ctx, []Applied{{Decoded: SetGrantStatus{GrantID: id, Status: "completed"}}}, 1))
		verifyWritten(ctx, t, st, inst, grant, term)

		// Reconciliation writes the same columns through different statements.
		cleanup()
		checkErr(t, "ReconcileInstitution", s, st.ReconcileInstitution(ctx, inst))
		checkErr(t, "ReconcileGrant", s, st.ReconcileGrant(ctx, grant))
		checkErr(t, "ReconcileTerm", s, st.ReconcileTerm(ctx, term))
		verifyWritten(ctx, t, st, inst, grant, term)

		checkErr(t, "RecordActivity", s, st.RecordActivity(ctx, id, s, s, s, s, map[string]string{"k": s}, s, time.Time{}))
		if storable(s) {
			var a Activity
			if err := st.pool.QueryRow(ctx, `SELECT tx_hash, contract, event, payload, COALESCE(event_xdr, '') FROM activity WHERE ledger = $1`, id).
				Scan(&a.TxHash, &a.Contract, &a.Event, &a.Payload, &a.EventXDR); err != nil {
				t.Fatalf("read activity for %q: %v", s, err)
			}
			var payload map[string]string
			if err := json.Unmarshal(a.Payload, &payload); err != nil {
				t.Fatalf("payload for %q: %v", s, err)
			}
			if a.TxHash != s || a.Contract != s || a.Event != s || *a.EventXDR != s || payload["k"] != s {
				t.Fatalf("activity for %q stored as %+v", s, a)
			}
		}

		// The audit trail must accept anything, since a rejected insert would be
		// a missing record. It stores a sanitized copy of what Postgres cannot.
		if err := st.RecordAdminAudit(ctx, AdminAudit{Actor: s, Action: s, Method: s, Path: s, IP: s, ForwardedFor: s, RequestID: s, BodySHA256: s, Status: 200}); err != nil {
			t.Fatalf("RecordAdminAudit(%q): %v", s, err)
		}
		entries, _, err := st.AdminAuditPage(ctx, "", 1)
		if err != nil || len(entries) != 1 {
			t.Fatalf("read audit entry for %q: %v, %v", s, entries, err)
		}
		e, v := entries[0], auditText(s)
		if storable(s) && v != s {
			t.Fatalf("auditText changed storable %q to %q", s, v)
		}
		if want := (AdminAudit{ID: e.ID, At: e.At, Actor: v, Action: v, Method: v, Path: v, IP: v, ForwardedFor: v, RequestID: v, BodySHA256: v, Status: 200}); e != want {
			t.Fatalf("audit entry for %q = %+v, want %+v", s, e, want)
		}

		if got := fingerprint(t, st); got != baseline {
			t.Fatalf("writing %q changed other data:\n%s\nwas:\n%s", s, got, baseline)
		}
	})
}

// verifyWritten checks the fuzzed rows hold exactly the values written, or do
// not exist at all when Postgres refused the string.
func verifyWritten(ctx context.Context, t *testing.T, st *Store, inst Institution, grant Grant, term Term) {
	t.Helper()
	s := inst.Address
	if !storable(s) {
		var n int
		if err := st.pool.QueryRow(ctx, `
			SELECT (SELECT COUNT(*) FROM grants WHERE grant_id = $1)
			     + (SELECT COUNT(*) FROM terms WHERE grant_id = $1)
			     + (SELECT COUNT(*) FROM institutions WHERE address NOT IN ('GSCHOOL', 'GOTHER'))`, grant.GrantID).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 0 {
			t.Fatalf("%d rows written for unstorable %q", n, s)
		}
		return
	}
	if got, err := st.Institution(ctx, s); err != nil || got != inst {
		t.Fatalf("institution = %+v, %v; want %+v", got, err, inst)
	}
	if got, err := st.Grant(ctx, grant.GrantID); err != nil || got != grant {
		t.Fatalf("grant = %+v, %v; want %+v", got, err, grant)
	}
	if got, err := st.Terms(ctx, grant.GrantID); err != nil || len(got) != 1 || got[0] != term {
		t.Fatalf("terms = %+v, %v; want %+v", got, err, term)
	}
}
