package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// NotificationPreference is one sponsor's choice of which grant events trigger
// a notification. A missing row means the sponsor has not configured anything
// yet; the API treats that as "not found" rather than inventing a record.
type NotificationPreference struct {
	SponsorAddress string    `json:"sponsor_address"`
	Attestation    bool      `json:"attestation"`
	Dispute        bool      `json:"dispute"`
	Release        bool      `json:"release"`
	Expiry         bool      `json:"expiry"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// ErrAlreadyExists is returned when a create hits an existing sponsor row.
var ErrAlreadyExists = errors.New("notification preferences already exist")

// ErrNotFound is returned when a sponsor has no notification preferences.
var ErrNotFound = errors.New("notification preferences not found")

const notificationPreferenceColumns = `sponsor_address, attestation, dispute, release, expiry, updated_at`

func scanNotificationPreference(row pgx.Row) (NotificationPreference, error) {
	var p NotificationPreference
	err := row.Scan(&p.SponsorAddress, &p.Attestation, &p.Dispute, &p.Release, &p.Expiry, &p.UpdatedAt)
	return p, err
}

// NotificationPreferences returns a sponsor's preferences. It reports
// ErrNotFound when the sponsor has no row.
func (s *Store) NotificationPreferences(ctx context.Context, address string) (NotificationPreference, error) {
	p, err := scanNotificationPreference(s.currentPool().QueryRow(ctx,
		`SELECT `+notificationPreferenceColumns+` FROM notification_preferences WHERE sponsor_address = $1`, address))
	if errors.Is(err, pgx.ErrNoRows) {
		return NotificationPreference{}, ErrNotFound
	}
	return p, err
}

// CreateNotificationPreferences inserts preferences for a sponsor. It reports
// ErrAlreadyExists when a row for the sponsor already exists, so a duplicate
// create is a conflict rather than a silent overwrite.
func (s *Store) CreateNotificationPreferences(ctx context.Context, p NotificationPreference) (NotificationPreference, error) {
	row := s.currentPool().QueryRow(ctx, `
		INSERT INTO notification_preferences (sponsor_address, attestation, dispute, release, expiry)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (sponsor_address) DO NOTHING
		RETURNING `+notificationPreferenceColumns,
		p.SponsorAddress, p.Attestation, p.Dispute, p.Release, p.Expiry)
	out, err := scanNotificationPreference(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return NotificationPreference{}, ErrAlreadyExists
	}
	return out, err
}

// UpsertNotificationPreferences creates or replaces a sponsor's preferences and
// returns the stored row with its refreshed updated_at.
func (s *Store) UpsertNotificationPreferences(ctx context.Context, p NotificationPreference) (NotificationPreference, error) {
	row := s.currentPool().QueryRow(ctx, `
		INSERT INTO notification_preferences (sponsor_address, attestation, dispute, release, expiry)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (sponsor_address) DO UPDATE SET
		  attestation = EXCLUDED.attestation,
		  dispute = EXCLUDED.dispute,
		  release = EXCLUDED.release,
		  expiry = EXCLUDED.expiry,
		  updated_at = now()
		RETURNING `+notificationPreferenceColumns,
		p.SponsorAddress, p.Attestation, p.Dispute, p.Release, p.Expiry)
	return scanNotificationPreference(row)
}

// DeleteNotificationPreferences removes a sponsor's preferences. It reports
// ErrNotFound when there was no row to delete.
func (s *Store) DeleteNotificationPreferences(ctx context.Context, address string) error {
	tag, err := s.currentPool().Exec(ctx, `DELETE FROM notification_preferences WHERE sponsor_address = $1`, address)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
