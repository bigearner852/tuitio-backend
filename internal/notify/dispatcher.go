// Package notify delivers queued subscription notifications to webhooks.
// SSE notifications are delivered by the stream endpoint, which reads the same
// queue; the dispatcher owns only webhook delivery.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

const (
	defaultPollInterval = time.Second
	defaultBatchSize    = 50
	maxAttempts         = 3
)

// Dispatcher polls the notifications queue and POSTs pending webhook
// notifications to their configured URLs.
type Dispatcher struct {
	store    *store.Store
	client   *http.Client
	poll     time.Duration
	batch    int
	attempts int
}

// NewDispatcher returns a dispatcher with production defaults.
func NewDispatcher(st *store.Store) *Dispatcher {
	return &Dispatcher{
		store:    st,
		client:   &http.Client{Timeout: 5 * time.Second},
		poll:     defaultPollInterval,
		batch:    defaultBatchSize,
		attempts: maxAttempts,
	}
}

// WithPollInterval sets the queue poll cadence. A non-positive value keeps
// the default.
func (d *Dispatcher) WithPollInterval(p time.Duration) *Dispatcher {
	if p > 0 {
		d.poll = p
	}
	return d
}

// Run polls the queue until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(d.poll)
	defer ticker.Stop()
	for {
		if _, err := d.ProcessOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Default().ErrorContext(ctx, "notification dispatch", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ProcessOnce delivers one batch of pending webhook notifications and returns
// how many were processed. Failed deliveries are retried on later polls up to
// maxAttempts.
func (d *Dispatcher) ProcessOnce(ctx context.Context) (int, error) {
	pending, err := d.store.PendingWebhookNotifications(ctx, d.batch)
	if err != nil {
		return 0, err
	}
	for _, n := range pending {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		err := d.deliverWebhook(ctx, n)
		if err != nil {
			if recErr := d.store.RecordNotificationFailure(ctx, n.ID, err.Error(), d.attempts); recErr != nil {
				return 0, fmt.Errorf("record failure for notification %d: %w", n.ID, recErr)
			}
			continue
		}
		if err := d.store.MarkNotificationDelivered(ctx, n.ID); err != nil {
			return 0, fmt.Errorf("mark notification %d delivered: %w", n.ID, err)
		}
	}
	return len(pending), nil
}

func (d *Dispatcher) deliverWebhook(ctx context.Context, n store.Notification) error {
	if n.WebhookURL == "" {
		return fmt.Errorf("webhook url is empty")
	}
	body, err := json.Marshal(n)
	if err != nil {
		return fmt.Errorf("marshal notification: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Drain a bounded amount so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned status %d", resp.StatusCode)
	}
	return nil
}
