package api

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

type grantLifecycleResponse struct {
	GrantID     int64                      `json:"grant_id"`
	Transitions []grantLifecycleTransition `json:"transitions"`
}

type grantLifecycleTransition struct {
	Entity          string    `json:"entity"`
	TermIndex       *int      `json:"term_index"`
	FromState       *string   `json:"from_state"`
	ToState         string    `json:"to_state"`
	Timestamp       time.Time `json:"timestamp"`
	TimestampSource string    `json:"timestamp_source"`
	Actor           *string   `json:"actor"`
	DurationSeconds *int64    `json:"duration_seconds"`
	Ledger          int64     `json:"ledger"`
	Event           string    `json:"event"`
	TxHash          string    `json:"tx_hash"`
}

type lifecyclePayload struct {
	Sponsor     string
	Institution string
	Payout      string
	TermIndex   int
	Released    bool
	AttestedAt  uint64
	DisputedAt  uint64
}

type lifecycleState struct {
	status    string
	timestamp time.Time
	accurate  bool
}

func buildGrantLifecycle(events []store.Activity) ([]grantLifecycleTransition, error) {
	refundActors := make(map[string]string)
	releaseActors := make(map[string]string)
	payloads := make([]lifecyclePayload, len(events))
	for i, event := range events {
		if !isLifecycleEvent(event.Event) {
			continue
		}
		if err := json.Unmarshal(event.Payload, &payloads[i]); err != nil {
			return nil, fmt.Errorf("decode %s payload at ledger %d: %w", event.Event, event.Ledger, err)
		}
		key := lifecycleTermKey(event.TxHash, payloads[i].TermIndex)
		if event.Event == "term_refunded" && payloads[i].Sponsor != "" {
			refundActors[key] = payloads[i].Sponsor
		}
		if event.Event == "term_released" && payloads[i].Payout != "" {
			releaseActors[key] = payloads[i].Payout
		}
	}

	transitions := make([]grantLifecycleTransition, 0, len(events))
	lastState := make(map[string]lifecycleState)
	for i, event := range events {
		entity, state, actor, termIndex, include := lifecycleEvent(event.Event, payloads[i], event.TxHash, refundActors, releaseActors)
		if !include {
			continue
		}

		timestamp, source, accurate := lifecycleTimestamp(event, payloads[i])
		stateKey := entity
		var termIndexValue *int
		if termIndex != nil {
			stateKey = lifecycleTermKey(entity, *termIndex)
			termIndexValue = termIndex
		}

		var fromState *string
		var durationSeconds *int64
		if previous, ok := lastState[stateKey]; ok {
			if previous.status == state {
				continue
			}
			fromState = stringPointer(previous.status)
			if accurate && previous.accurate && !timestamp.Before(previous.timestamp) {
				duration := int64(timestamp.Sub(previous.timestamp).Seconds())
				durationSeconds = &duration
			}
		} else if entity == "term" {
			pending := "pending"
			fromState = &pending
		}

		transitions = append(transitions, grantLifecycleTransition{
			Entity: entity, TermIndex: termIndexValue, FromState: fromState,
			ToState: state, Timestamp: timestamp, TimestampSource: source,
			Actor: actor, DurationSeconds: durationSeconds, Ledger: event.Ledger,
			Event: event.Event, TxHash: event.TxHash,
		})
		lastState[stateKey] = lifecycleState{status: state, timestamp: timestamp, accurate: accurate}
	}
	return transitions, nil
}

func isLifecycleEvent(event string) bool {
	switch event {
	case "grant_created", "grant_cancelled", "grant_completed",
		"term_attested", "term_disputed", "term_released", "term_refunded",
		"dispute_resolved":
		return true
	default:
		return false
	}
}

func lifecycleEvent(event string, payload lifecyclePayload, txHash string, refundActors, releaseActors map[string]string) (entity, state string, actor *string, termIndex *int, include bool) {
	switch event {
	case "grant_created":
		return "grant", "active", nonEmptyPointer(payload.Sponsor), nil, true
	case "grant_cancelled":
		return "grant", "cancelled", nonEmptyPointer(payload.Sponsor), nil, true
	case "grant_completed":
		return "grant", "completed", nil, nil, true
	case "term_attested":
		index := payload.TermIndex
		return "term", "attested", nonEmptyPointer(payload.Institution), &index, true
	case "term_disputed":
		index := payload.TermIndex
		return "term", "disputed", nonEmptyPointer(payload.Sponsor), &index, true
	case "term_released":
		index := payload.TermIndex
		return "term", "released", nonEmptyPointer(payload.Payout), &index, true
	case "dispute_resolved":
		index := payload.TermIndex
		state := "refunded"
		actor = nonEmptyPointer(refundActors[lifecycleTermKey(txHash, index)])
		if payload.Released {
			state = "released"
			actor = nonEmptyPointer(releaseActors[lifecycleTermKey(txHash, index)])
		}
		return "term", state, actor, &index, true
	default:
		return "", "", nil, nil, false
	}
}

func lifecycleTimestamp(event store.Activity, payload lifecyclePayload) (time.Time, string, bool) {
	if event.LedgerClosedAt != nil {
		return event.LedgerClosedAt.UTC(), "ledger", true
	}
	contractTime := payload.AttestedAt
	if contractTime == 0 {
		contractTime = payload.DisputedAt
	}
	if contractTime > 0 {
		return time.Unix(int64(contractTime), 0).UTC(), "contract", true
	}
	return event.SeenAt.UTC(), "observed", false
}

func lifecycleTermKey(entity string, termIndex int) string {
	return fmt.Sprintf("%s:%d", entity, termIndex)
}

func nonEmptyPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func stringPointer(value string) *string { return &value }
