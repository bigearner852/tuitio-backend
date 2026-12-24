package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/tetedu/tuitio-backend/internal/store"
)

// createSubscriptionRequest is the POST /api/subscriptions body.
type createSubscriptionRequest struct {
	Address    string `json:"address"`
	TargetType string `json:"target_type"`
	TargetID   string `json:"target_id"`
	Channel    string `json:"channel"`
	WebhookURL string `json:"webhook_url"`
}

// subscriptions lists subscriptions, optionally filtered by ?address=.
func (s *Server) subscriptions(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListSubscriptions(r.Context(), strings.TrimSpace(r.URL.Query().Get("address")))
	if err != nil {
		writeInternal(w, r, "list subscriptions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// createSubscription registers an address for updates on one grant or one
// institution. Repeating an identical subscription is idempotent: it returns
// the existing row with 200 instead of inserting a duplicate.
func (s *Server) createSubscription(w http.ResponseWriter, r *http.Request) {
	var req createSubscriptionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	sub := store.Subscription{
		Address:    strings.TrimSpace(req.Address),
		TargetType: strings.TrimSpace(req.TargetType),
		TargetID:   strings.TrimSpace(req.TargetID),
		Channel:    strings.TrimSpace(req.Channel),
		WebhookURL: strings.TrimSpace(req.WebhookURL),
	}
	if msg := validateSubscription(&sub); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	// A subscription must target something that exists in the read model.
	switch sub.TargetType {
	case store.TargetGrant:
		id, _ := strconv.ParseInt(sub.TargetID, 10, 64)
		if _, err := s.store.Grant(r.Context(), id); errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "grant not found")
			return
		} else if err != nil {
			writeInternal(w, r, "check grant for subscription", err)
			return
		}
	case store.TargetInstitution:
		if _, err := s.store.Institution(r.Context(), sub.TargetID); errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "institution not found")
			return
		} else if err != nil {
			writeInternal(w, r, "check institution for subscription", err)
			return
		}
	}

	created, isNew, err := s.store.CreateSubscription(r.Context(), sub)
	if err != nil {
		writeInternal(w, r, "create subscription", err)
		return
	}
	code := http.StatusOK
	if isNew {
		code = http.StatusCreated
	}
	writeJSON(w, code, created)
}

// validateSubscription checks the request fields and normalizes grant target
// ids. It returns an error message, or "" when valid.
func validateSubscription(sub *store.Subscription) string {
	if sub.Address == "" {
		return "address is required"
	}
	if sub.TargetID == "" {
		return "target_id is required"
	}
	switch sub.TargetType {
	case store.TargetGrant:
		id, err := strconv.ParseInt(sub.TargetID, 10, 64)
		if err != nil || id < 0 {
			return "target_id must be a non-negative integer for target_type grant"
		}
		sub.TargetID = strconv.FormatInt(id, 10)
	case store.TargetInstitution:
		// Any non-empty institution address is accepted; existence is checked
		// by the handler.
	default:
		return "target_type must be grant or institution"
	}
	switch sub.Channel {
	case store.ChannelWebhook:
		if sub.WebhookURL == "" {
			return "webhook_url is required for channel webhook"
		}
		u, err := url.Parse(sub.WebhookURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "webhook_url must be an absolute http or https URL"
		}
	case store.ChannelSSE:
		// The SSE channel streams to the subscriber's address; a webhook URL
		// is not used.
		sub.WebhookURL = ""
	default:
		return "channel must be webhook or sse"
	}
	return ""
}

// unsubscribe deletes a subscription by id. Its queued notifications are
// removed by the foreign-key cascade.
func (s *Server) unsubscribe(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 0 {
		writeError(w, http.StatusBadRequest, "subscription id must be a non-negative integer")
		return
	}
	found, err := s.store.DeleteSubscription(r.Context(), id)
	if err != nil {
		writeInternal(w, r, "delete subscription", err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "subscription not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// subscriptionStream streams queued notifications for one subscriber address
// as Server-Sent Events. Each frame uses the same Notification shape stored in
// the queue. A delivered notification is marked so it is not sent again.
func (s *Server) subscriptionStream(w http.ResponseWriter, r *http.Request) {
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	if address == "" {
		writeError(w, http.StatusBadRequest, "address is required")
		return
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "subscription stream is disabled")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	ctx := r.Context()
	var lastID int64
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		sent, err := s.flushSubscriptionNotifications(ctx, w, flusher, address, &lastID)
		if err != nil {
			return
		}
		if sent {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// flushSubscriptionNotifications writes one batch of pending SSE notifications
// for address. It reports whether any were sent so the caller can drain a
// backlog without waiting for the next tick.
func (s *Server) flushSubscriptionNotifications(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, address string, lastID *int64) (bool, error) {
	pending, err := s.store.PendingSSENotifications(ctx, address, *lastID, 50)
	if err != nil {
		slog.Default().ErrorContext(ctx, "subscription stream query", "error", err)
		return false, err
	}
	sent := false
	for _, n := range pending {
		data, err := json.Marshal(n)
		if err != nil {
			continue
		}
		frame := append([]byte("data: "), data...)
		frame = append(frame, '\n', '\n')
		if _, err := w.Write(frame); err != nil {
			return false, err
		}
		flusher.Flush()
		if err := s.store.MarkNotificationDelivered(ctx, n.ID); err != nil {
			slog.Default().ErrorContext(ctx, "mark subscription notification delivered", "id", n.ID, "error", err)
			return false, err
		}
		*lastID = n.ID
		sent = true
	}
	if len(pending) == 50 {
		return true, nil
	}
	return sent, nil
}
