package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/tetedu/tuitio-backend/internal/activity"
	"github.com/tetedu/tuitio-backend/internal/metrics"
	"github.com/tetedu/tuitio-backend/internal/rpc"
	"github.com/tetedu/tuitio-backend/internal/store"
	"github.com/tetedu/tuitio-backend/internal/webhook"
)

// Indexer polls the Soroban RPC for contract events and folds them into the
// read model. It is crash-safe: the cursor and the events it covers commit in
// one transaction, and every write is idempotent, so a replay after a crash
// converges to the same state.
type Indexer struct {
	rpc         *rpc.Client
	store       *store.Store
	contracts   []string
	poll        time.Duration
	startLedger uint32
	broker      *activity.Broker
	webhooks    *webhook.Service
	// onGap, if set, is invoked right after a skipped-history gap is detected
	// and recorded. It is the natural trigger for a reconciliation pass. The
	// indexer never blocks on it: handlers should return quickly (e.g. fire a
	// background pass) rather than do the work inline.
	onGap func(ctx context.Context)
}

func New(client *rpc.Client, st *store.Store, contracts []string, poll time.Duration, startLedger uint32) *Indexer {
	return &Indexer{rpc: client, store: st, contracts: contracts, poll: poll, startLedger: startLedger}
}

// SetBroker attaches the live-activity broker. When set, every activity the
// indexer records is also published to subscribers of GET /api/activity/stream.
func (ix *Indexer) SetBroker(b *activity.Broker) {
	ix.broker = b
}

// SetWebhookService attaches the webhook dispatcher. When set, every grant
// state change applied by the indexer is queued for webhook delivery.
func (ix *Indexer) SetWebhookService(s *webhook.Service) {
	ix.webhooks = s
}

// SetGapHandler registers a callback invoked when the indexer has to skip
// history it can no longer read. A nil handler (the default) disables it.
func (ix *Indexer) SetGapHandler(f func(ctx context.Context)) {
	ix.onGap = f
}

// Run blocks until the context is cancelled.
func (ix *Indexer) Run(ctx context.Context) {
	ix.initCursor(ctx)
	ticker := time.NewTicker(ix.poll)
	defer ticker.Stop()
	for {
		ix.pollOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// initCursor sets the starting ledger on first boot. With START_LEDGER=0 the
// indexer begins at the chain tip and skips history; set it below the first
// tracked event to backfill.
func (ix *Indexer) initCursor(ctx context.Context) {
	cursor, err := ix.store.Cursor(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "indexer read cursor", "error", err)
		os.Exit(1)
	}
	if cursor > 0 {
		return
	}
	if ix.startLedger > 0 {
		if err := ix.store.SetCursor(ctx, int64(ix.startLedger)); err != nil {
			slog.Default().ErrorContext(ctx, "indexer set cursor", "ledger", ix.startLedger, "error", err)
			os.Exit(1)
		}
		slog.Default().InfoContext(ctx, "indexer starting from configured ledger", "ledger", ix.startLedger)
		return
	}
	latest, err := ix.rpc.LatestLedger(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "indexer latest ledger", "error", err)
		os.Exit(1)
	}
	// Start one ledger back so the first poll has a range to read.
	if err := ix.store.SetCursor(ctx, int64(latest)-1); err != nil {
		slog.Default().ErrorContext(ctx, "indexer set cursor", "error", err)
		os.Exit(1)
	}
	slog.Default().InfoContext(ctx, "indexer no history requested, starting at chain tip", "ledger", latest)
}

func (ix *Indexer) pollOnce(ctx context.Context) {
	jumped := false
	for {
		cursor, err := ix.store.Cursor(ctx)
		if err != nil {
			slog.Default().ErrorContext(ctx, "indexer read cursor", "cursor", cursor, "error", err)
			return
		}

		events, latest, err := ix.rpc.Events(ctx, uint32(cursor+1), ix.contracts)
		if err != nil {
			metrics.RecordRPCError()
			var re *rpc.RangeError
			// The cursor has fallen outside the window of history the RPC
			// retains — typically after the service was stopped for a while.
			// Skip forward to the oldest readable ledger; without this the
			// same doomed range is retried forever and the read model
			// silently freezes.
			if errors.As(err, &re) && !jumped {
				slog.Default().WarnContext(ctx, "indexer cursor outside retention window; skipping forward",
					"cursor", cursor, "oldest", re.Oldest, "newest", re.Newest, "new_cursor", int64(re.Oldest)-1)
				if err := ix.store.SetCursor(ctx, int64(re.Oldest)-1); err != nil {
					slog.Default().ErrorContext(ctx, "indexer set cursor", "cursor", int64(re.Oldest)-1, "error", err)
					return
				}
				if err := ix.store.RecordGap(ctx, cursor, int64(re.Oldest)); err != nil {
					slog.Default().ErrorContext(ctx, "indexer record gap", "error", err)
				}
				metrics.RecordRetentionGapRecovered()
				// The gap is the exact moment a reconciliation pass is needed;
				// surface it to a registered handler (e.g. to trigger one)
				// without blocking the indexer loop.
				if ix.onGap != nil {
					ix.onGap(ctx)
				}
				// Only one jump per poll, so a persistently bad range cannot
				// spin this loop.
				jumped = true
				continue
			}
			slog.Default().ErrorContext(ctx, "indexer get events", "cursor", cursor, "error", err)
			return
		}

		if len(events) == 0 {
			next := cursor
			if latest > uint32(cursor) {
				next = int64(latest)
			}
			if err := ix.store.RecordProgress(ctx, next, int64(latest)); err != nil {
				slog.Default().ErrorContext(ctx, "indexer record progress", "error", err)
			}
			slog.Default().DebugContext(ctx, "indexer no new events", "cursor", cursor, "latest", int64(latest))
			metrics.RecordIndexerProgress(next, int64(latest))
			return
		}

		var applied []store.Applied
		maxLedger := int64(0)
		for _, ev := range events {
			if int64(ev.Ledger) > maxLedger {
				maxLedger = int64(ev.Ledger)
			}
			decoded, err := decodeEvent(ev)
			if err != nil {
				slog.Default().WarnContext(ctx, "indexer skipping undecodable event", "ledger", ev.Ledger, "error", err)
				metrics.IncDecodeFailure()
				if dlErr := ix.store.RecordDeadLetter(ctx, int64(ev.Ledger), ev.TxHash, ev.ContractID, ev, err.Error()); dlErr != nil {
					slog.Default().ErrorContext(ctx, "indexer record dead letter", "ledger", ev.Ledger, "error", dlErr)
				}
				continue
			}
			if decoded == nil {
				continue
			}
			applied = append(applied, store.Applied{
				Event: eventName(ev), Ledger: int64(ev.Ledger),
				TxHash: ev.TxHash, Contract: ev.ContractID, Decoded: decoded,
			})
		}

		if err := ix.store.Apply(ctx, applied, maxLedger); err != nil {
			slog.Default().ErrorContext(ctx, "indexer apply events", "ledger", maxLedger, "count", len(applied), "error", err)
			return
		}
		for _, a := range applied {
			metrics.RecordEventApplied(a.Event)
		}
		if err := ix.store.RecordProgress(ctx, maxLedger, int64(latest)); err != nil {
			slog.Default().ErrorContext(ctx, "indexer record progress", "error", err)
		}
		metrics.RecordIndexerProgress(maxLedger, int64(latest))

		slog.Default().InfoContext(ctx, "indexer applied events",
			"ledger", maxLedger, "cursor", cursor, "events", len(events), "applied", len(applied), "latest", int64(latest))

		ix.recordActivity(ctx, events)
		ix.dispatchWebhooks(ctx, events)

		if len(events) < 100 {
			return // caught up
		}
		// Full page: keep paging from past the highest ledger seen.
	}
}

// decodeEvent turns a raw RPC event into a store write (or nil for the
// informational events whose state change is carried by another event).
func decodeEvent(ev rpc.Event) (any, error) {
	if len(ev.Topic) == 0 {
		return nil, nil
	}
	nameVal, err := decodeScVal(ev.Topic[0])
	if err != nil {
		return nil, err
	}
	name, err := symbolString(nameVal)
	if err != nil {
		return nil, err
	}

	decoded, err := Decode(name, ev.Topic, ev.Value)
	if err != nil {
		return nil, err
	}

	switch d := decoded.(type) {
	case InstitutionRegistered:
		return store.UpsertInstitution{
			Address: d.Institution, Payout: d.Payout, Name: d.Name,
			Country: d.Country, Status: "pending", RegisteredAt: int64(d.RegisteredAt),
		}, nil
	case InstitutionVerified:
		return store.SetInstitutionStatus{Address: d.Institution, Status: "verified"}, nil
	case InstitutionSuspended:
		return store.SetInstitutionStatus{Address: d.Institution, Status: "suspended"}, nil
	case PayoutUpdated:
		return store.SetPayout{Address: d.Institution, Payout: d.NewPayout}, nil
	case GrantCreated:
		return store.UpsertGrant{
			GrantID: int64(d.GrantID), Sponsor: d.Sponsor, Beneficiary: d.Beneficiary,
			Institution: d.Institution, Token: d.Token, TermAmount: d.TermAmount,
			TermsTotal: int(d.TermsTotal), CreatedAt: createdAtUnix(ev.LedgerClosedAt),
		}, nil
	case TermAttested:
		return store.UpsertTerm{
			GrantID: int64(d.GrantID), TermIndex: int(d.TermIndex), Status: "attested",
			AttestedAt: int64(d.AttestedAt), ReleaseAfter: int64(d.ReleaseAfter),
			Institution: d.Institution,
		}, nil
	case TermReleased:
		return store.Composite{
			Writes: []any{
				store.UpsertTerm{GrantID: int64(d.GrantID), TermIndex: int(d.TermIndex), Status: "released"},
				store.AdvanceTerm{GrantID: int64(d.GrantID), NextTerm: int(d.TermIndex) + 1, StatusIfDone: "completed"},
			},
		}, nil
	case TermDisputed:
		return store.UpsertTerm{
			GrantID: int64(d.GrantID), TermIndex: int(d.TermIndex), Status: "disputed",
		}, nil
	case DisputeResolved:
		status := "refunded"
		if d.Released {
			status = "released"
		}
		return store.Composite{
			Writes: []any{
				store.UpsertTerm{GrantID: int64(d.GrantID), TermIndex: int(d.TermIndex), Status: status},
				store.AdvanceTerm{GrantID: int64(d.GrantID), NextTerm: int(d.TermIndex) + 1, StatusIfDone: "completed"},
			},
		}, nil
	case TermRefunded:
		// Informational: the refund's authoritative state change arrives in
		// the DisputeResolved event of the same transaction. Record the term
		// status only; the advance comes with DisputeResolved.
		return store.UpsertTerm{
			GrantID: int64(d.GrantID), TermIndex: int(d.TermIndex), Status: "refunded",
		}, nil
	case GrantCancelled:
		return store.SetGrantStatus{GrantID: int64(d.GrantID), Status: "cancelled"}, nil
	case GrantCompleted:
		// Informational: AdvanceTerm already completes the grant when the
		// final term settles. Recorded for the activity feed only.
		return nil, nil
	}
	return nil, nil
}

// createdAtUnix converts the RPC's ledger close time to unix seconds.
func createdAtUnix(closedAt string) int64 {
	if closedAt == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, closedAt)
	if err != nil {
		return 0
	}
	return t.Unix()
}

func eventName(ev rpc.Event) string {
	if len(ev.Topic) == 0 {
		return ""
	}
	nameVal, err := decodeScVal(ev.Topic[0])
	if err != nil {
		return ""
	}
	name, err := symbolString(nameVal)
	if err != nil {
		return ""
	}
	return name
}

// dispatchWebhooks queues webhook events for every grant state change in the
// batch that was just applied. The store dedupes by event identity, so a
// replayed batch never queues duplicates.
func (ix *Indexer) dispatchWebhooks(ctx context.Context, events []rpc.Event) {
	if ix.webhooks == nil {
		return
	}
	for _, ev := range events {
		named := eventName(ev)
		if named == "" {
			continue
		}
		decoded, err := Decode(named, ev.Topic, ev.Value)
		if err != nil || decoded == nil {
			continue
		}
		types, grantID := webhookTypes(decoded)
		for _, typ := range types {
			if err := ix.webhooks.Notify(ctx, webhook.Event{
				Type: typ, GrantID: grantID, Ledger: int64(ev.Ledger),
				TxHash: ev.TxHash, Contract: ev.ContractID, Data: decoded,
			}); err != nil {
				slog.Default().ErrorContext(ctx, "indexer queue webhook",
					"event", typ, "ledger", ev.Ledger, "error", err)
			}
		}
	}
}

// webhookTypes maps a decoded contract event to the grant state change
// webhook event types it produces, plus the grant id. Grant creation also
// funds the escrow, so it emits both created and funded.
func webhookTypes(decoded any) ([]string, int64) {
	switch d := decoded.(type) {
	case GrantCreated:
		return []string{webhook.EventGrantCreated, webhook.EventGrantFunded}, int64(d.GrantID)
	case TermAttested:
		return []string{webhook.EventGrantAttested}, int64(d.GrantID)
	case TermDisputed:
		return []string{webhook.EventGrantDisputed}, int64(d.GrantID)
	case TermReleased:
		return []string{webhook.EventGrantReleased}, int64(d.GrantID)
	case DisputeResolved:
		if d.Released {
			return []string{webhook.EventGrantReleased}, int64(d.GrantID)
		}
	case GrantCancelled:
		return []string{webhook.EventGrantCancelled}, int64(d.GrantID)
	}
	return nil, 0
}

func (ix *Indexer) recordActivity(ctx context.Context, events []rpc.Event) {
	for _, ev := range events {
		name := eventName(ev)
		if name == "" {
			continue
		}
		decoded, err := Decode(name, ev.Topic, ev.Value)
		if err != nil || decoded == nil {
			continue
		}
		var ledgerClosedAt time.Time
		if ev.LedgerClosedAt != "" {
			parsed, err := time.Parse(time.RFC3339Nano, ev.LedgerClosedAt)
			if err != nil {
				slog.Default().WarnContext(ctx, "indexer invalid ledger close time",
					"ledger", ev.Ledger, "event_id", ev.ID, "value", ev.LedgerClosedAt, "error", err)
			} else {
				ledgerClosedAt = parsed
			}
		}
		// GrantCreated arrives without a timestamp; use the attested-free
		// fields as-is. The activity row keeps the raw payload.
		if err := ix.store.RecordActivity(ctx, int64(ev.Ledger), ev.ID, ev.TxHash, ev.ContractID, name, decoded, ev.Value, ledgerClosedAt); err != nil {
			slog.Default().ErrorContext(ctx, "indexer record activity", "ledger", ev.Ledger, "error", err)
			return
		}
		slog.Default().DebugContext(ctx, "indexer event recorded",
			"ledger", ev.Ledger,
			"tx_hash", ev.TxHash,
			"contract", ev.ContractID,
			"event", name,
		)
		if ix.broker != nil {
			if raw, mErr := json.Marshal(decoded); mErr == nil {
				ix.broker.Publish(activity.Event{
					Ledger:   int64(ev.Ledger),
					TxHash:   ev.TxHash,
					Contract: ev.ContractID,
					Event:    name,
					Payload:  raw,
					SeenAt:   time.Now().UTC(),
				})
			}
		}
	}
}
