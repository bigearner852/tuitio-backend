package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// HashAPIKey returns the stored lookup form of an API key: the hex-encoded
// SHA-256 digest of the raw key. Only the digest is kept, so a database leak
// does not hand out usable keys, and lookups compare fixed-length values.
func HashAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// AddAPIKey registers an API key under a human-readable name. The raw key is
// never stored, only its digest. Re-adding a key revives it if it had been
// revoked, which keeps key rotation idempotent.
func (s *Store) AddAPIKey(ctx context.Context, name, rawKey string) error {
	rawKey = strings.TrimSpace(rawKey)
	if rawKey == "" {
		return errors.New("api key must not be empty")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("api key name must not be empty")
	}
	_, err := s.currentPool().Exec(ctx, `
		INSERT INTO api_keys (key_hash, name)
		VALUES ($1, $2)
		ON CONFLICT (key_hash) DO UPDATE
		  SET name = EXCLUDED.name,
		      revoked_at = NULL`,
		HashAPIKey(rawKey), name)
	if err != nil {
		return fmt.Errorf("add api key: %w", err)
	}
	return nil
}

// RevokeAPIKey makes a key stop authenticating without deleting its row, so
// the audit trail of when it was issued stays intact. Revoking an unknown key
// is a no-op.
func (s *Store) RevokeAPIKey(ctx context.Context, rawKey string) error {
	_, err := s.currentPool().Exec(ctx, `
		UPDATE api_keys SET revoked_at = now()
		WHERE key_hash = $1 AND revoked_at IS NULL`,
		HashAPIKey(strings.TrimSpace(rawKey)))
	if err != nil {
		return fmt.Errorf("revoke api key: %w", err)
	}
	return nil
}

// APIKeyValid reports whether keyHash belongs to a key that exists and has not
// been revoked. It is the lookup the API's X-API-Key authentication uses.
func (s *Store) APIKeyValid(ctx context.Context, keyHash string) (bool, error) {
	var ok bool
	err := s.currentPool().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM api_keys WHERE key_hash = $1 AND revoked_at IS NULL
		)`, keyHash).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("look up api key: %w", err)
	}
	return ok, nil
}
