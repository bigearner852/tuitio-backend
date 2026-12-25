// Package webhook delivers signed JSON webhooks for grant state changes.
//
// Subscriptions live in Postgres (see store.WebhookSubscription). When the
// indexer observes a grant state change it calls Service.Notify, which queues
// one delivery row per matching subscription. Service.Run drains due rows with
// exponential backoff retries and records every attempt in the delivery log.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

// Event types delivered for grant state changes.
const (
	EventGrantCreated   = "grant.created"
	EventGrantFunded    = "grant.funded"
	EventGrantAttested  = "grant.attested"
	EventGrantDisputed  = "grant.disputed"
	EventGrantReleased  = "grant.released"
	EventGrantCancelled = "grant.cancelled"
)

// GrantEvents lists every supported grant event in a stable order.
var GrantEvents = []string{
	EventGrantCreated,
	EventGrantFunded,
	EventGrantAttested,
	EventGrantDisputed,
	EventGrantReleased,
	EventGrantCancelled,
}

// ValidEvent reports whether e is a supported grant event or the "*" wildcard
// that subscribes to all of them.
func ValidEvent(e string) bool {
	if e == "*" {
		return true
	}
	for _, known := range GrantEvents {
		if e == known {
			return true
		}
	}
	return false
}

// Headers sent with every delivery. Subscribers verify X-Tuitio-Signature
// against the raw request body and X-Tuitio-Timestamp.
const (
	HeaderEvent     = "X-Tuitio-Event"
	HeaderDelivery  = "X-Tuitio-Delivery"
	HeaderTimestamp = "X-Tuitio-Timestamp"
	HeaderSignature = "X-Tuitio-Signature"
)

// Default delivery settings.
const (
	DefaultMaxAttempts = 5
	DefaultBaseBackoff = 5 * time.Second
	DefaultMaxBackoff  = time.Hour
	DefaultTimeout     = 10 * time.Second
	DefaultPoll        = 2 * time.Second
)

// Event is one grant state change produced by the indexer. Notify turns it
// into the JSON envelope stored on each delivery row.
type Event struct {
	Type     string
	GrantID  int64
	Ledger   int64
	TxHash   string
	Contract string
	Data     any
}

// Envelope is the JSON body POSTed to subscribers.
type Envelope struct {
	Event    string `json:"event"`
	GrantID  int64  `json:"grant_id"`
	Ledger   int64  `json:"ledger"`
	TxHash   string `json:"tx_hash"`
	Contract string `json:"contract"`
	Data     any    `json:"data"`
}

// Options tune the dispatcher. Zero values fall back to the defaults.
type Options struct {
	Client      *http.Client
	MaxAttempts int
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	Poll        time.Duration
	Now         func() time.Time
}

// Service queues and delivers webhooks.
type Service struct {
	store       *store.Store
	client      *http.Client
	maxAttempts int
	baseBackoff time.Duration
	maxBackoff  time.Duration
	poll        time.Duration
	now         func() time.Time
	wake        chan struct{}

	mu sync.Mutex // serializes ProcessDue so one row is not attempted twice concurrently
}

// New builds a webhook service backed by st.
func New(st *store.Store, opts Options) *Service {
	s := &Service{
		store:       st,
		client:      opts.Client,
		maxAttempts: opts.MaxAttempts,
		baseBackoff: opts.BaseBackoff,
		maxBackoff:  opts.MaxBackoff,
		poll:        opts.Poll,
		now:         opts.Now,
		wake:        make(chan struct{}, 1),
	}
	if s.client == nil {
		s.client = &http.Client{Timeout: DefaultTimeout}
	}
	if s.maxAttempts < 1 {
		s.maxAttempts = DefaultMaxAttempts
	}
	if s.baseBackoff <= 0 {
		s.baseBackoff = DefaultBaseBackoff
	}
	if s.maxBackoff <= 0 {
		s.maxBackoff = DefaultMaxBackoff
	}
	if s.poll <= 0 {
		s.poll = DefaultPoll
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// Sign returns the hex HMAC-SHA256 of "<timestamp>.<payload>". The header value
// is "sha256=" + Sign(...).
func Sign(secret string, payload []byte, timestamp int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// SignatureHeader returns the full X-Tuitio-Signature header value.
func SignatureHeader(secret string, payload []byte, timestamp int64) string {
	return "sha256=" + Sign(secret, payload, timestamp)
}

// VerifySignature checks a received signature header in constant time.
func VerifySignature(secret string, payload []byte, timestamp int64, header string) bool {
	expected := SignatureHeader(secret, payload, timestamp)
	return hmac.Equal([]byte(expected), []byte(header))
}

// Backoff returns the delay before retry number attempt (1-based), doubling
// each time up to max.
func Backoff(attempt int, base, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

// Notify queues a delivery for every matching subscription and wakes the
// dispatcher. The event is ignored when no subscription matches.
func (s *Service) Notify(ctx context.Context, ev Event) error {
	body, err := json.Marshal(Envelope{
		Event:    ev.Type,
		GrantID:  ev.GrantID,
		Ledger:   ev.Ledger,
		TxHash:   ev.TxHash,
		Contract: ev.Contract,
		Data:     ev.Data,
	})
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%s|%s", ev.Ledger, ev.TxHash, ev.Contract, ev.Type, body)))
	key := hex.EncodeToString(sum[:])
	n, err := s.store.EnqueueWebhookDeliveries(ctx, key, ev.Type, ev.GrantID, body)
	if err != nil {
		return err
	}
	if n > 0 {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// Run drains due deliveries until ctx is cancelled. Notify wakes it right away
// instead of waiting for the next poll tick.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.poll)
	defer ticker.Stop()
	for {
		if _, err := s.ProcessDue(ctx); err != nil && ctx.Err() == nil {
			slog.Default().ErrorContext(ctx, "webhook process due", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

// ProcessDue attempts every delivery whose next_attempt_at has passed and
// returns how many were attempted. Each delivery gets one attempt per call.
func (s *Service) ProcessDue(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	due, err := s.store.DueWebhookDeliveries(ctx, 50)
	if err != nil {
		return 0, err
	}
	attempted := 0
	for _, d := range due {
		if err := s.deliver(ctx, d); err != nil {
			slog.Default().ErrorContext(ctx, "webhook deliver", "delivery_id", d.ID, "error", err)
		}
		attempted++
	}
	return attempted, nil
}

// deliver performs one HTTP attempt for d and records the outcome.
func (s *Service) deliver(ctx context.Context, d store.WebhookDelivery) error {
	now := s.now()
	ts := now.Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(d.Payload))
	if err != nil {
		return s.recordFailure(ctx, d, nil, fmt.Sprintf("build request: %v", err), now)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "tuitio-webhook/1.0")
	req.Header.Set(HeaderEvent, d.Event)
	req.Header.Set(HeaderDelivery, strconv.FormatInt(d.ID, 10))
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderSignature, SignatureHeader(d.Secret, d.Payload, ts))

	resp, err := s.client.Do(req)
	if err != nil {
		return s.recordFailure(ctx, d, nil, err.Error(), now)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := resp.StatusCode
		return s.recordFailure(ctx, d, &code, fmt.Sprintf("unexpected status %d", resp.StatusCode), now)
	}
	return s.store.RecordWebhookAttempt(ctx, d.ID, "delivered", &resp.StatusCode, nil, nil)
}

// recordFailure advances a failed attempt: it schedules a retry with
// exponential backoff, or marks the delivery "failed" once maxAttempts is hit.
func (s *Service) recordFailure(ctx context.Context, d store.WebhookDelivery, statusCode *int, msg string, now time.Time) error {
	nextAttempt := d.Attempts + 1
	status := "retrying"
	var nextAt *time.Time
	if nextAttempt >= s.maxAttempts {
		status = "failed"
	} else {
		t := now.Add(Backoff(nextAttempt, s.baseBackoff, s.maxBackoff))
		nextAt = &t
	}
	return s.store.RecordWebhookAttempt(ctx, d.ID, status, statusCode, &msg, nextAt)
}
