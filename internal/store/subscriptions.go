package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Subscription target types.
const (
	TargetGrant       = "grant"
	TargetInstitution = "institution"
)

// Notification delivery channels.
const (
	ChannelWebhook = "webhook"
	ChannelSSE     = "sse"
)

// Notification delivery states.
const (
	NotificationPending   = "pending"
	NotificationDelivered = "delivered"
	NotificationFailed    = "failed"
)

// Subscription registers an address to receive notifications about one grant
// or one institution over a webhook or the SSE stream.
type Subscription struct {
	ID         int64     `json:"id"`
	Address    string    `json:"address"`
	TargetType string    `json:"target_type"`
	TargetID   string    `json:"target_id"`
	Channel    string    `json:"channel"`
	WebhookURL string    `json:"webhook_url,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Notification is one queued delivery for a matching indexed event.
type Notification struct {
	ID             int64           `json:"id"`
	SubscriptionID int64           `json:"subscription_id"`
	EventKey       string          `json:"-"`
	Ledger         int64           `json:"ledger"`
	TxHash         string          `json:"tx_hash"`
	Contract       string          `json:"contract"`
	Event          string          `json:"event"`
	Payload        json.RawMessage `json:"payload"`
	Channel        string          `json:"channel"`
	WebhookURL     string          `json:"webhook_url,omitempty"`
	Status         string          `json:"status"`
	Attempts       int             `json:"attempts"`
	LastError      string          `json:"last_error,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	DeliveredAt    *time.Time      `json:"delivered_at,omitempty"`
}

// CreateSubscription stores a subscription if an identical one does not
// already exist. The boolean is true when a new row was inserted, false when
// the existing subscription was returned.
func (s *Store) CreateSubscription(ctx context.Context, sub Subscription) (Subscription, bool, error) {
	var out Subscription
	err := s.currentPool().QueryRow(ctx, `
		INSERT INTO subscriptions (address, target_type, target_id, channel, webhook_url)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (address, target_type, target_id, channel, webhook_url) DO NOTHING
		RETURNING id, address, target_type, target_id, channel, webhook_url, created_at`,
		sub.Address, sub.TargetType, sub.TargetID, sub.Channel, sub.WebhookURL,
	).Scan(&out.ID, &out.Address, &out.TargetType, &out.TargetID, &out.Channel, &out.WebhookURL, &out.CreatedAt)
	if err == nil {
		return out, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, false, err
	}

	err = s.currentPool().QueryRow(ctx, `
		SELECT id, address, target_type, target_id, channel, webhook_url, created_at
		FROM subscriptions
		WHERE address = $1 AND target_type = $2 AND target_id = $3 AND channel = $4 AND webhook_url = $5`,
		sub.Address, sub.TargetType, sub.TargetID, sub.Channel, sub.WebhookURL,
	).Scan(&out.ID, &out.Address, &out.TargetType, &out.TargetID, &out.Channel, &out.WebhookURL, &out.CreatedAt)
	if err != nil {
		return Subscription{}, false, err
	}
	return out, false, nil
}

// ListSubscriptions returns subscriptions newest first. When address is
// non-empty it only returns subscriptions for that address.
func (s *Store) ListSubscriptions(ctx context.Context, address string) ([]Subscription, error) {
	rows, err := s.currentPool().Query(ctx, `
		SELECT id, address, target_type, target_id, channel, webhook_url, created_at
		FROM subscriptions
		WHERE ($1 = '' OR address = $1)
		ORDER BY created_at DESC, id DESC`, address)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Subscription, 0)
	for rows.Next() {
		var sub Subscription
		if err := rows.Scan(&sub.ID, &sub.Address, &sub.TargetType, &sub.TargetID, &sub.Channel, &sub.WebhookURL, &sub.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// DeleteSubscription removes a subscription and, by cascade, its queued
// notifications. The boolean reports whether a row existed.
func (s *Store) DeleteSubscription(ctx context.Context, id int64) (bool, error) {
	tag, err := s.currentPool().Exec(ctx, `DELETE FROM subscriptions WHERE id = $1`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// PendingWebhookNotifications returns queued webhook notifications awaiting
// delivery, oldest first.
func (s *Store) PendingWebhookNotifications(ctx context.Context, limit int) ([]Notification, error) {
	rows, err := s.currentPool().Query(ctx, `
		SELECT id, subscription_id, event_key, ledger, tx_hash, contract, event, payload,
		       channel, webhook_url, status, attempts, last_error, created_at, delivered_at
		FROM notifications
		WHERE channel = 'webhook' AND status = 'pending'
		ORDER BY id ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNotifications(rows)
}

// PendingSSENotifications returns queued SSE notifications for the given
// subscriber address with id greater than afterID, oldest first.
func (s *Store) PendingSSENotifications(ctx context.Context, address string, afterID int64, limit int) ([]Notification, error) {
	rows, err := s.currentPool().Query(ctx, `
		SELECT n.id, n.subscription_id, n.event_key, n.ledger, n.tx_hash, n.contract, n.event, n.payload,
		       n.channel, n.webhook_url, n.status, n.attempts, n.last_error, n.created_at, n.delivered_at
		FROM notifications n
		JOIN subscriptions s ON s.id = n.subscription_id
		WHERE n.channel = 'sse' AND n.status = 'pending' AND s.address = $1 AND n.id > $2
		ORDER BY n.id ASC
		LIMIT $3`, address, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNotifications(rows)
}

func scanNotifications(rows pgx.Rows) ([]Notification, error) {
	out := make([]Notification, 0)
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.SubscriptionID, &n.EventKey, &n.Ledger, &n.TxHash, &n.Contract,
			&n.Event, &n.Payload, &n.Channel, &n.WebhookURL, &n.Status, &n.Attempts,
			&n.LastError, &n.CreatedAt, &n.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkNotificationDelivered records a successful delivery and clears any
// previous error.
func (s *Store) MarkNotificationDelivered(ctx context.Context, id int64) error {
	_, err := s.currentPool().Exec(ctx, `
		UPDATE notifications
		SET status = 'delivered', delivered_at = now(), attempts = attempts + 1, last_error = ''
		WHERE id = $1`, id)
	return err
}

// RecordNotificationFailure counts one failed delivery attempt. Once attempts
// reaches maxAttempts the notification moves to 'failed'; before that it stays
// pending so the dispatcher retries it.
func (s *Store) RecordNotificationFailure(ctx context.Context, id int64, errMsg string, maxAttempts int) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	_, err := s.currentPool().Exec(ctx, `
		UPDATE notifications
		SET attempts = attempts + 1,
		    last_error = $2,
		    status = CASE WHEN attempts + 1 >= $3 THEN 'failed' ELSE status END
		WHERE id = $1`, id, errMsg, maxAttempts)
	return err
}

// enqueueNotifications inserts one queued notification per matching
// subscription for the event being applied. It runs inside Apply's
// transaction, so the cursor and its notifications commit together and a
// replay cannot enqueue duplicates.
func enqueueNotifications(ctx context.Context, tx pgx.Tx, e Applied) error {
	grantIDs, institutions := eventTargets(e.Decoded)
	if len(grantIDs) == 0 && len(institutions) == 0 {
		return nil
	}

	// A term event may not carry its institution, so resolve it from the read
	// model (which already contains the grant by the time this runs).
	seen := map[string]bool{}
	for _, in := range institutions {
		seen[in] = true
	}
	for _, gid := range grantIDs {
		var in string
		err := tx.QueryRow(ctx, `SELECT institution FROM grants WHERE grant_id = $1`, gid).Scan(&in)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if in != "" && !seen[in] {
			seen[in] = true
			institutions = append(institutions, in)
		}
	}

	grants := make([]string, 0, len(grantIDs))
	for _, gid := range grantIDs {
		grants = append(grants, fmt.Sprintf("%d", gid))
	}

	raw, err := json.Marshal(e.Decoded)
	if err != nil {
		return err
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%s|%s", e.Ledger, e.TxHash, e.Contract, e.Event, raw)))

	_, err = tx.Exec(ctx, `
		INSERT INTO notifications (subscription_id, event_key, ledger, tx_hash, contract, event, payload, channel, webhook_url)
		SELECT s.id, $1, $2, $3, $4, $5, $6, s.channel, s.webhook_url
		FROM subscriptions s
		WHERE (s.target_type = 'grant' AND s.target_id = ANY($7))
		   OR (s.target_type = 'institution' AND s.target_id = ANY($8))
		ON CONFLICT (subscription_id, event_key) DO NOTHING`,
		hex.EncodeToString(key[:]), e.Ledger, e.TxHash, e.Contract, e.Event, raw, grants, institutions)
	return err
}

// eventTargets extracts the grant ids and institution addresses an applied
// event concerns. A composite event (for example term_released, which updates
// a term and advances the grant) yields both targets without duplicates.
func eventTargets(d any) (grants []int64, institutions []string) {
	seenGrant := map[int64]bool{}
	seenInstitution := map[string]bool{}
	addGrant := func(id int64) {
		if !seenGrant[id] {
			seenGrant[id] = true
			grants = append(grants, id)
		}
	}
	addInstitution := func(addr string) {
		if addr != "" && !seenInstitution[addr] {
			seenInstitution[addr] = true
			institutions = append(institutions, addr)
		}
	}

	switch v := d.(type) {
	case Composite:
		for _, w := range v.Writes {
			g, i := eventTargets(w)
			for _, id := range g {
				addGrant(id)
			}
			for _, addr := range i {
				addInstitution(addr)
			}
		}
	case UpsertInstitution:
		addInstitution(v.Address)
	case SetInstitutionStatus:
		addInstitution(v.Address)
	case SetPayout:
		addInstitution(v.Address)
	case UpsertGrant:
		addGrant(v.GrantID)
		addInstitution(v.Institution)
	case UpsertTerm:
		addGrant(v.GrantID)
		addInstitution(v.Institution)
	case AdvanceTerm:
		addGrant(v.GrantID)
	case SetGrantStatus:
		addGrant(v.GrantID)
	}
	return grants, institutions
}
