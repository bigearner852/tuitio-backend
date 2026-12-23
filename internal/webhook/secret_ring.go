// Package webhook implements HMAC-SHA256 request signing for outgoing webhook
// payloads and verification middleware for incoming signed requests.
//
// Two secrets can be active at the same time so integrations can rotate a
// shared secret without downtime. Outgoing requests carry one v1 signature per
// active secret; incoming verification accepts a signature made with either
// the current or the previous secret. See docs/webhooks.md for the protocol.
package webhook

import (
	"crypto/hmac"
	"errors"
	"strings"
	"sync"
)

var (
	// ErrEmptySecret is returned when a secret is blank.
	ErrEmptySecret = errors.New("webhook: secret must not be empty")
	// ErrUnchangedSecret is returned when Rotate is called with the current
	// secret, which would drop the previous secret for no reason.
	ErrUnchangedSecret = errors.New("webhook: new secret must differ from current secret")
)

// SecretRing holds the current signing secret and an optional previous secret
// kept during a rotation overlap window. It is safe for concurrent use.
type SecretRing struct {
	mu       sync.RWMutex
	current  []byte
	previous []byte
}

// NewSecretRing builds a ring with the current secret and an optional previous
// secret. A blank previous secret means no rotation overlap is in progress.
func NewSecretRing(current, previous string) (*SecretRing, error) {
	if strings.TrimSpace(current) == "" {
		return nil, ErrEmptySecret
	}
	r := &SecretRing{current: []byte(current)}
	if strings.TrimSpace(previous) != "" && previous != current {
		r.previous = []byte(previous)
	}
	return r, nil
}

// Rotate promotes newSecret to current and moves the old current secret to
// previous. The old previous secret is dropped. After Rotate both newSecret
// and the former current secret are active, so signers emit both signatures
// and verifiers accept either during the overlap window.
func (r *SecretRing) Rotate(newSecret string) error {
	if strings.TrimSpace(newSecret) == "" {
		return ErrEmptySecret
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if hmac.Equal([]byte(newSecret), r.current) {
		return ErrUnchangedSecret
	}
	r.previous = r.current
	r.current = []byte(newSecret)
	return nil
}

// ActiveSecrets returns a copy of the active secrets, current first. The
// result has at most two entries.
func (r *SecretRing) ActiveSecrets() [][]byte {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([][]byte, 0, 2)
	if len(r.current) > 0 {
		out = append(out, append([]byte(nil), r.current...))
	}
	if len(r.previous) > 0 && !hmac.Equal(r.previous, r.current) {
		out = append(out, append([]byte(nil), r.previous...))
	}
	return out
}
