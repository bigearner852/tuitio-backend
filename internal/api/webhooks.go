package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/tetedu/tuitio-backend/internal/store"
	"github.com/tetedu/tuitio-backend/internal/webhook"
)

const maxWebhookBody = 64 << 10

type webhookCreateRequest struct {
	URL    string   `json:"url"`
	Events []string `json:"events"`
	Secret string   `json:"secret"`
}

// createWebhook registers a callback URL. The signing secret is generated when
// the caller omits it and is returned only in this response.
func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request) {
	var req webhookCreateRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	rawURL := strings.TrimSpace(req.URL)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeError(w, http.StatusBadRequest, "url must be an absolute http or https URL")
		return
	}
	if len(rawURL) > 2048 {
		writeError(w, http.StatusBadRequest, "url is too long")
		return
	}

	events := make([]string, 0, len(req.Events))
	seen := make(map[string]bool, len(req.Events))
	for _, e := range req.Events {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !webhook.ValidEvent(e) {
			writeError(w, http.StatusBadRequest, "unknown event: "+e)
			return
		}
		if !seen[e] {
			seen[e] = true
			events = append(events, e)
		}
	}
	if len(events) == 0 {
		events = append(events, webhook.GrantEvents...)
	}

	secret := req.Secret
	if secret == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			writeInternal(w, r, "generate webhook secret", err)
			return
		}
		secret = hex.EncodeToString(buf)
	}
	if len(secret) > 256 {
		writeError(w, http.StatusBadRequest, "secret is too long")
		return
	}

	sub, err := s.store.CreateWebhookSubscription(r.Context(), rawURL, secret, events)
	if err != nil {
		writeInternal(w, r, "create webhook subscription", err)
		return
	}
	writeJSON(w, http.StatusCreated, sub)
}

// listWebhooks returns every registered subscription, without secrets.
func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListWebhookSubscriptions(r.Context())
	if err != nil {
		writeInternal(w, r, "list webhook subscriptions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// deleteWebhook removes a subscription and its delivery log.
func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	deleted, err := s.store.DeleteWebhookSubscription(r.Context(), id)
	if err != nil {
		writeInternal(w, r, "delete webhook subscription", err)
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "webhook subscription not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// webhookDeliveries returns the delivery log for one subscription so an
// operator can debug failed or retried deliveries.
func (s *Server) webhookDeliveries(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	limit, err := store.ParsePageLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "limit must be an integer between 1 and 200")
		return
	}
	items, err := s.store.WebhookDeliveries(r.Context(), id, limit)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "webhook subscription not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "list webhook deliveries", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
