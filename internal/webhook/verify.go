package webhook

import (
	"bytes"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultTolerance is the default maximum clock skew allowed between the
	// signing timestamp and the verifier's clock.
	DefaultTolerance = 5 * time.Minute
	// MaxBodyBytes is the default maximum request body size read for
	// verification.
	MaxBodyBytes int64 = 1 << 20 // 1 MiB
)

var (
	// ErrMissingSignature is returned when either signature header is absent.
	ErrMissingSignature = errors.New("webhook: missing signature")
	// ErrInvalidTimestamp is returned when the timestamp header is not an
	// integer Unix time.
	ErrInvalidTimestamp = errors.New("webhook: invalid timestamp")
	// ErrTimestampOutOfRange is returned when the timestamp is outside the
	// allowed tolerance window.
	ErrTimestampOutOfRange = errors.New("webhook: timestamp outside allowed tolerance")
	// ErrInvalidSignature is returned when no provided signature matches an
	// active secret.
	ErrInvalidSignature = errors.New("webhook: invalid signature")
	// ErrBodyTooLarge is returned when the request body exceeds the limit.
	ErrBodyTooLarge = errors.New("webhook: request body too large")
)

// Verifier verifies incoming signed requests against a SecretRing.
type Verifier struct {
	ring         *SecretRing
	tolerance    time.Duration
	maxBodyBytes int64
	now          func() time.Time
}

// NewVerifier returns a verifier backed by ring. A non-positive tolerance uses
// DefaultTolerance.
func NewVerifier(ring *SecretRing, tolerance time.Duration) *Verifier {
	if tolerance <= 0 {
		tolerance = DefaultTolerance
	}
	return &Verifier{
		ring:         ring,
		tolerance:    tolerance,
		maxBodyBytes: MaxBodyBytes,
		now:          time.Now,
	}
}

// VerifyRequest checks the timestamp and signature headers of r against the
// request body. On success it restores r.Body so the downstream handler can
// read the payload, and returns the verified body bytes.
func (v *Verifier) VerifyRequest(r *http.Request) ([]byte, error) {
	tsHeader := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
	sigHeader := strings.TrimSpace(r.Header.Get(HeaderSignature))
	if tsHeader == "" || sigHeader == "" {
		return nil, ErrMissingSignature
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return nil, ErrInvalidTimestamp
	}
	if delta := v.now().Sub(time.Unix(ts, 0)); delta > v.tolerance || delta < -v.tolerance {
		return nil, ErrTimestampOutOfRange
	}

	var body []byte
	if r.Body != nil {
		limit := v.maxBodyBytes
		if limit <= 0 {
			limit = MaxBodyBytes
		}
		body, err = io.ReadAll(io.LimitReader(r.Body, limit+1))
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		if int64(len(body)) > limit {
			return nil, ErrBodyTooLarge
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	if !v.verifySignature(sigHeader, ts, body) {
		return nil, ErrInvalidSignature
	}
	return body, nil
}

func (v *Verifier) verifySignature(header string, ts int64, body []byte) bool {
	provided := parseSignatures(header)
	if len(provided) == 0 {
		return false
	}
	for _, secret := range v.ring.ActiveSecrets() {
		expected := []byte(signHex(secret, ts, body))
		for _, got := range provided {
			if hmac.Equal(expected, []byte(got)) {
				return true
			}
		}
	}
	return false
}

// parseSignatures extracts the lowercase hex digest from each "v1=<hex>"
// entry in a signature header. Unknown versions and malformed entries are
// skipped.
func parseSignatures(header string) []string {
	var out []string
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.HasPrefix(part, SignatureVersion+"=") {
			continue
		}
		digest := strings.TrimPrefix(part, SignatureVersion+"=")
		if digest == "" {
			continue
		}
		out = append(out, strings.ToLower(digest))
	}
	return out
}

// Middleware wraps next with signature verification. Unsigned, malformed,
// expired, or tampered requests are rejected before next runs. Rejected
// requests receive a JSON error body.
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := v.VerifyRequest(r); err != nil {
			status, message := http.StatusUnauthorized, "invalid signature"
			switch {
			case errors.Is(err, ErrBodyTooLarge):
				status, message = http.StatusRequestEntityTooLarge, "request body too large"
			case errors.Is(err, ErrMissingSignature):
				message = "missing signature"
			case errors.Is(err, ErrInvalidTimestamp), errors.Is(err, ErrTimestampOutOfRange):
				message = "invalid timestamp"
			}
			writeJSONError(w, status, message)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
