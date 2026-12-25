package testfixtures

import (
	"fmt"
	"math/rand"

	"github.com/tetedu/tuitio-backend/internal/store"
)

// The value sets the read model treats as valid. Generators only draw from
// these, so every generated instance is a record the contract could produce.
var (
	institutionStatuses = []string{"pending", "verified", "suspended"}
	grantStatuses       = []string{"active", "completed", "refunded"}
	termStatuses        = []string{"pending", "attested", "released", "disputed", "refunded"}
)

func pick(r *rand.Rand, values []string) string { return values[r.Intn(len(values))] }

func address(prefix string, seed int64) string {
	return fmt.Sprintf("%s%060d", prefix, seed%1000000000)
}

// RandomInstitution returns a valid institution. Addresses are derived from a
// random number so a test can hash or sort them without risk of losing the
// account format the API expects.
func RandomInstitution(r *rand.Rand) store.Institution {
	n := r.Int63n(1 << 40)
	return store.Institution{
		Address:      address("GINST", n),
		Payout:       address("GPAY", r.Int63n(1<<40)),
		Name:         fmt.Sprintf("Institution %d", n),
		Country:      fmt.Sprintf("%c%c", 'A'+r.Intn(26), 'A'+r.Intn(26)),
		Status:       pick(r, institutionStatuses),
		RegisteredAt: r.Int63n(1 << 32),
	}
}

// RandomGrant returns a valid grant: at least one term, next_term inside the
// term range, a positive per-term amount and a known status.
func RandomGrant(r *rand.Rand) store.Grant {
	id := r.Int63n(1 << 40)
	termsTotal := 1 + r.Intn(12)
	return store.Grant{
		GrantID:     id,
		Sponsor:     address("GSPONSOR", id),
		Beneficiary: address("GSTUDENT", r.Int63n(1<<40)),
		Institution: address("GINST", r.Int63n(1<<40)),
		Token:       address("CTOKEN", r.Int63n(1<<40)),
		TermAmount:  1 + r.Int63n(1<<40),
		TermsTotal:  termsTotal,
		NextTerm:    r.Intn(termsTotal + 1),
		Status:      pick(r, grantStatuses),
		CreatedAt:   r.Int63n(1 << 32),
	}
}

// RandomTerm returns a valid term for a grant with termsTotal terms: the index
// is inside the grant, and a pending term has no timestamps because the
// contract has not written one yet.
func RandomTerm(r *rand.Rand, grantID int64, termsTotal int) store.Term {
	if termsTotal < 1 {
		termsTotal = 1
	}
	index := r.Intn(termsTotal)
	status := pick(r, termStatuses)
	attestedAt := r.Int63n(1 << 32)
	releaseAfter := attestedAt + r.Int63n(1<<20)
	if status == "pending" {
		attestedAt, releaseAfter = 0, 0
	}
	return store.Term{
		GrantID:      grantID,
		TermIndex:    index,
		Status:       status,
		AttestedAt:   attestedAt,
		ReleaseAfter: releaseAfter,
	}
}

// RandomEvents returns a self-consistent batch of n grants, each with its
// institution, creation event and a term event. The batch is valid input for
// Store.Apply, and replaying it must not change the read model.
func RandomEvents(r *rand.Rand, n int) []store.Applied {
	if n < 1 {
		n = 1
	}
	events := make([]store.Applied, 0, n*3)
	ledger := r.Int63n(1 << 40)
	baseID := r.Int63n(1<<40 - int64(n))
	for i := 0; i < n; i++ {
		id := baseID + int64(i)
		inst := RandomInstitution(r)
		inst.Address = address("GINST", id)
		grant := RandomGrant(r)
		grant.GrantID = id
		grant.Institution = inst.Address
		term := RandomTerm(r, id, grant.TermsTotal)

		ledger++
		events = append(events, store.Applied{
			Event: "institution_registered", Ledger: ledger, TxHash: fmt.Sprintf("tx%d", ledger),
			Contract: "registry", Decoded: store.UpsertInstitution(inst),
		})
		ledger++
		events = append(events, store.Applied{
			Event: "grant_created", Ledger: ledger, TxHash: fmt.Sprintf("tx%d", ledger),
			Contract: "escrow", Decoded: store.UpsertGrant{
				GrantID: grant.GrantID, Sponsor: grant.Sponsor, Beneficiary: grant.Beneficiary,
				Institution: grant.Institution, Token: grant.Token, TermAmount: grant.TermAmount,
				TermsTotal: grant.TermsTotal, CreatedAt: grant.CreatedAt,
			},
		})
		ledger++
		events = append(events, store.Applied{
			Event: "term_attested", Ledger: ledger, TxHash: fmt.Sprintf("tx%d", ledger),
			Contract: "escrow", Decoded: store.UpsertTerm{
				GrantID:      term.GrantID,
				TermIndex:    term.TermIndex,
				Status:       term.Status,
				AttestedAt:   term.AttestedAt,
				ReleaseAfter: term.ReleaseAfter,
				Institution:  inst.Address,
			},
		})
	}
	return events
}
