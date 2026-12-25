package store_test

import (
	"context"
	"io"
	"math/rand"
	"reflect"
	"testing"
	"testing/quick"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/tetedu/tuitio-backend/internal/store"
	"github.com/tetedu/tuitio-backend/internal/testfixtures"
)

// newPropertyStore boots a throwaway Postgres on its own port for the property
// tests below, so they do not collide with the store package's own fixtures.
func newPropertyStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	cfg := embeddedpostgres.DefaultConfig().Version(embeddedpostgres.V17).
		RuntimePath(dir).DataPath(dir + "/data").
		Username("tuitio").Password("tuitio").Database("tuitio").
		Port(9893).Logger(io.Discard)
	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })

	st, err := store.Connect(context.Background(), "postgres://tuitio:tuitio@localhost:9893/tuitio?sslmode=disable")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

// 500 random grants per property, matching the "thousands of random inputs"
// scale the issue asks for across the three properties.
const propertyRuns = 500

// TestPropertyGrantRoundTrip: whatever ReconcileGrant writes, Grant returns.
func TestPropertyGrantRoundTrip(t *testing.T) {
	st := newPropertyStore(t)
	ctx := context.Background()

	prop := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		want := testfixtures.RandomGrant(r)
		if err := st.ReconcileGrant(ctx, want); err != nil {
			t.Logf("reconcile grant %d: %v", want.GrantID, err)
			return false
		}
		got, err := st.Grant(ctx, want.GrantID)
		if err != nil {
			t.Logf("get grant %d: %v", want.GrantID, err)
			return false
		}
		want.LockedAmount = 0
		if want.Status == "active" {
			want.LockedAmount = want.TermAmount * int64(want.TermsTotal-want.NextTerm)
		}
		if !reflect.DeepEqual(got, want) {
			t.Logf("round trip mismatch:\n got  %+v\n want %+v", got, want)
			return false
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: propertyRuns, Rand: rand.New(rand.NewSource(1))}); err != nil {
		t.Fatal(err)
	}
}

// TestPropertyInstitutionRoundTrip: whatever ReconcileInstitution writes,
// Institution returns.
func TestPropertyInstitutionRoundTrip(t *testing.T) {
	st := newPropertyStore(t)
	ctx := context.Background()

	prop := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		want := testfixtures.RandomInstitution(r)
		if err := st.ReconcileInstitution(ctx, want); err != nil {
			t.Logf("reconcile institution %s: %v", want.Address, err)
			return false
		}
		got, err := st.Institution(ctx, want.Address)
		if err != nil {
			t.Logf("get institution %s: %v", want.Address, err)
			return false
		}
		if !reflect.DeepEqual(got, want) {
			t.Logf("round trip mismatch:\n got  %+v\n want %+v", got, want)
			return false
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: propertyRuns, Rand: rand.New(rand.NewSource(2))}); err != nil {
		t.Fatal(err)
	}
}

// TestPropertyTermRoundTrip: a term written against a grant is returned at its
// index, and the untouched indices still default to pending.
func TestPropertyTermRoundTrip(t *testing.T) {
	st := newPropertyStore(t)
	ctx := context.Background()

	prop := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		grant := testfixtures.RandomGrant(r)
		term := testfixtures.RandomTerm(r, grant.GrantID, grant.TermsTotal)
		if err := st.ReconcileGrant(ctx, grant); err != nil {
			t.Logf("reconcile grant: %v", err)
			return false
		}
		if err := st.ReconcileTerm(ctx, term); err != nil {
			t.Logf("reconcile term: %v", err)
			return false
		}
		terms, err := st.Terms(ctx, grant.GrantID)
		if err != nil {
			t.Logf("list terms: %v", err)
			return false
		}
		if len(terms) != grant.TermsTotal {
			t.Logf("term count = %d, want %d", len(terms), grant.TermsTotal)
			return false
		}
		got := terms[term.TermIndex]
		if !reflect.DeepEqual(got, term) {
			t.Logf("term mismatch at %d:\n got  %+v\n want %+v", term.TermIndex, got, term)
			return false
		}
		for i, other := range terms {
			if i == term.TermIndex {
				continue
			}
			if other.Status != "pending" || other.AttestedAt != 0 || other.ReleaseAfter != 0 {
				t.Logf("unwritten term %d = %+v, want pending zero", i, other)
				return false
			}
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: propertyRuns, Rand: rand.New(rand.NewSource(3))}); err != nil {
		t.Fatal(err)
	}
}

// TestPropertyApplyIsIdempotentOnReplay: applying a generated event batch twice
// leaves the grant and term rows exactly as the first apply wrote them, so a
// crash mid-batch can safely replay.
func TestPropertyApplyIsIdempotentOnReplay(t *testing.T) {
	st := newPropertyStore(t)
	ctx := context.Background()

	prop := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		events := testfixtures.RandomEvents(r, 4)
		if err := st.Apply(ctx, events, 1); err != nil {
			t.Logf("first apply: %v", err)
			return false
		}
		ids := appliedGrantIDs(events)
		firstGrants, firstTerms := snapshot(t, st, ids)
		if err := st.Apply(ctx, events, 1); err != nil {
			t.Logf("replay: %v", err)
			return false
		}
		secondGrants, secondTerms := snapshot(t, st, ids)
		if !reflect.DeepEqual(firstGrants, secondGrants) {
			t.Logf("grant rows changed on replay")
			return false
		}
		if !reflect.DeepEqual(firstTerms, secondTerms) {
			t.Logf("term rows changed on replay")
			return false
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 100, Rand: rand.New(rand.NewSource(4))}); err != nil {
		t.Fatal(err)
	}
}

func appliedGrantIDs(events []store.Applied) []int64 {
	seen := map[int64]bool{}
	var ids []int64
	for _, e := range events {
		if g, ok := e.Decoded.(store.UpsertGrant); ok && !seen[g.GrantID] {
			seen[g.GrantID] = true
			ids = append(ids, g.GrantID)
		}
	}
	return ids
}

func snapshot(t *testing.T, st *store.Store, ids []int64) ([]store.Grant, [][]store.Term) {
	t.Helper()
	ctx := context.Background()
	grants := make([]store.Grant, 0, len(ids))
	terms := make([][]store.Term, 0, len(ids))
	for _, id := range ids {
		g, err := st.Grant(ctx, id)
		if err != nil {
			t.Logf("snapshot grant %d: %v", id, err)
			return nil, nil
		}
		grants = append(grants, g)
		ts, err := st.Terms(ctx, id)
		if err != nil {
			t.Logf("snapshot terms %d: %v", id, err)
			return nil, nil
		}
		terms = append(terms, ts)
	}
	return grants, terms
}
