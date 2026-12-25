// Package testfixtures seeds the embedded-Postgres read model with known data
// sets, so tests assert against fixtures instead of each building rows by hand.
package testfixtures

import (
	"context"
	"fmt"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

// ActivityEvent is one audit-feed row a seed writes.
type ActivityEvent struct {
	Ledger   int64
	TxHash   string
	Contract string
	Event    string
	Payload  any
}

// Set is a known read-model state: the rows to write and the audit events to
// record. A zero-valued slice means "write none".
type Set struct {
	Institutions []store.Institution
	Grants       []store.Grant
	Terms        []store.Term
	Activity     []ActivityEvent
}

// Seed writes the set into st. It uses the reconciliation writes, which
// overwrite and therefore make the seeded state exact regardless of what was
// in the database before.
func Seed(ctx context.Context, st *store.Store, set Set) error {
	for _, i := range set.Institutions {
		if err := st.ReconcileInstitution(ctx, i); err != nil {
			return fmt.Errorf("seed institution %s: %w", i.Address, err)
		}
	}
	for _, g := range set.Grants {
		if err := st.ReconcileGrant(ctx, g); err != nil {
			return fmt.Errorf("seed grant %d: %w", g.GrantID, err)
		}
	}
	for _, t := range set.Terms {
		if err := st.ReconcileTerm(ctx, t); err != nil {
			return fmt.Errorf("seed term %d/%d: %w", t.GrantID, t.TermIndex, err)
		}
	}
	for _, a := range set.Activity {
		if err := st.RecordActivity(ctx, a.Ledger, "evt-"+a.TxHash, a.TxHash, a.Contract, a.Event, a.Payload, "", time.Time{}); err != nil {
			return fmt.Errorf("seed activity %s: %w", a.TxHash, err)
		}
	}
	return nil
}

// Basic is the small, stable data set handler tests assert exact totals on: one
// verified institution with two active grants, one released term and one
// disputed term.
func Basic() Set {
	return Set{
		Institutions: []store.Institution{
			{
				Address: "GSCHOOL", Payout: "GSCHOOL", Name: "Kigali Technical College",
				Country: "RW", Status: "verified", RegisteredAt: 1000,
			},
		},
		Grants: []store.Grant{
			{
				GrantID: 0, Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
				Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 3, NextTerm: 0,
				Status: "active", CreatedAt: 2000,
			},
			{
				GrantID: 1, Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
				Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 2, NextTerm: 0,
				Status: "active", CreatedAt: 2100,
			},
		},
		Terms: []store.Term{
			{GrantID: 0, TermIndex: 0, Status: "released", AttestedAt: 3000, ReleaseAfter: 3600},
			{GrantID: 1, TermIndex: 0, Status: "disputed", AttestedAt: 3100, ReleaseAfter: 3700},
		},
	}
}

// Standard is Basic plus rows for every other lifecycle state, so a test can
// cover pending, suspended, completed and refunded records without inventing
// them.
func Standard() Set {
	set := Basic()
	set.Institutions = append(set.Institutions,
		store.Institution{
			Address: "GPENDING", Payout: "GPENDING", Name: "Pending College",
			Country: "NG", Status: "pending", RegisteredAt: 900,
		},
		store.Institution{
			Address: "GSUSPENDED", Payout: "GSUSPENDED", Name: "Suspended College",
			Country: "KE", Status: "suspended", RegisteredAt: 800,
		},
	)
	set.Grants = append(set.Grants,
		store.Grant{
			GrantID: 2, Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 250000000, TermsTotal: 2, NextTerm: 2,
			Status: "completed", CreatedAt: 2200,
		},
		store.Grant{
			GrantID: 3, Sponsor: "GSPONSOR2", Beneficiary: "GSTUDENT2", Institution: "GSUSPENDED",
			Token: "CTOKEN", TermAmount: 100000000, TermsTotal: 1, NextTerm: 1,
			Status: "refunded", CreatedAt: 2300,
		},
	)
	set.Terms = append(set.Terms,
		// grant 2 completed: both terms released.
		store.Term{GrantID: 2, TermIndex: 0, Status: "released", AttestedAt: 3200, ReleaseAfter: 3800},
		store.Term{GrantID: 2, TermIndex: 1, Status: "released", AttestedAt: 3300, ReleaseAfter: 3900},
		// grant 3 refunded: its only term was refunded after being attested.
		store.Term{GrantID: 3, TermIndex: 0, Status: "refunded", AttestedAt: 3400, ReleaseAfter: 4000},
		// grant 0 has an attested next term waiting for its window to close.
		store.Term{GrantID: 0, TermIndex: 1, Status: "attested", AttestedAt: 3500, ReleaseAfter: 4600},
	)
	set.Activity = []ActivityEvent{
		{Ledger: 100, TxHash: "tx1", Contract: "registry", Event: "institution_registered", Payload: map[string]any{"address": "GSCHOOL"}},
		{Ledger: 101, TxHash: "tx2", Contract: "escrow", Event: "grant_created", Payload: map[string]any{"grant_id": 0}},
		{Ledger: 102, TxHash: "tx3", Contract: "escrow", Event: "term_released", Payload: map[string]any{"grant_id": 0, "term_index": 0}},
	}
	return set
}

// Paginated is the known list state the cursor tests walk: five institutions,
// five grants and five activity rows, all distinct.
func Paginated() Set {
	set := Set{}
	for i := 0; i < 5; i++ {
		letter := string(rune('A' + i))
		set.Institutions = append(set.Institutions, store.Institution{
			Address: "INST" + letter, Payout: "P" + letter, Name: "Institution " + letter,
			Country: "RW", Status: "verified", RegisteredAt: int64(1000 + i),
		})
	}
	for i := 0; i < 5; i++ {
		set.Grants = append(set.Grants, store.Grant{
			GrantID: int64(i), Sponsor: "SPONSOR", Beneficiary: "STUDENT", Institution: "INSTA",
			Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 3, NextTerm: 0,
			Status: "active", CreatedAt: int64(2000 + i),
		})
	}
	for i := 0; i < 5; i++ {
		letter := string(rune('a' + i))
		set.Activity = append(set.Activity, ActivityEvent{
			Ledger: int64(300 + i), TxHash: "txA" + letter, Contract: "registry",
			Event: "institution_registered", Payload: map[string]any{"n": i},
		})
	}
	return set
}

// DueTerms is the settlement-queue state: one verified and one suspended
// institution; due, not-yet-due, suspended and unattested grants.
func DueTerms() Set {
	return Set{
		Institutions: []store.Institution{
			{Address: "GOOD", Payout: "GOOD", Name: "Good College", Country: "RW", Status: "verified", RegisteredAt: 10},
			{Address: "BAD", Payout: "BAD", Name: "Bad College", Country: "NG", Status: "suspended", RegisteredAt: 20},
		},
		Grants: []store.Grant{
			{GrantID: 0, Sponsor: "GSP", Beneficiary: "GST", Institution: "GOOD", Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 3, NextTerm: 0, Status: "active", CreatedAt: 100},
			{GrantID: 1, Sponsor: "GSP", Beneficiary: "GST", Institution: "GOOD", Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 2, NextTerm: 0, Status: "active", CreatedAt: 110},
			{GrantID: 2, Sponsor: "GSP", Beneficiary: "GST", Institution: "BAD", Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 2, NextTerm: 0, Status: "active", CreatedAt: 120},
			{GrantID: 3, Sponsor: "GSP", Beneficiary: "GST", Institution: "GOOD", Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 2, NextTerm: 0, Status: "active", CreatedAt: 130},
		},
		Terms: []store.Term{
			{GrantID: 0, TermIndex: 0, Status: "attested", AttestedAt: 200, ReleaseAfter: 1000},
			{GrantID: 1, TermIndex: 0, Status: "attested", AttestedAt: 210, ReleaseAfter: 5000},
			{GrantID: 2, TermIndex: 0, Status: "attested", AttestedAt: 220, ReleaseAfter: 1000},
		},
	}
}
