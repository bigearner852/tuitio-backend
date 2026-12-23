package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// HeaderTimestamp carries the Unix time in seconds at which the payload
	// was signed.
	HeaderTimestamp = "X-Tuitio-Timestamp"
	// HeaderSignature carries one or more comma-separated "v1=<hex>" HMAC
	// signatures, one per active secret.
	HeaderSignature = "X-Tuitio-Signature"
	// SignatureVersion is the signature scheme version prefix.
	SignatureVersion = "v1"
)

// Signer signs outgoing webhook payloads with every active secret in its ring.
type Signer struct {
	ring *SecretRing
	now  func() time.Time
}

// NewSigner returns a signer backed by ring.
func NewSigner(ring *SecretRing) *Signer {
	return &Signer{ring: ring, now: time.Now}
}

// Sign returns the Unix timestamp and signature header value for body. The
// canonical message is "<timestamp>.<body>" and each signature is the
// lowercase hex HMAC-SHA256 of that message keyed with an active secret.
func (s *Signer) Sign(body []byte) (timestamp string, signature string) {
	ts := s.now().Unix()
	return strconv.FormatInt(ts, 10), s.signatureHeader(ts, body)
}

// SignHeaders builds the headers for an outgoing signed request.
func (s *Signer) SignHeaders(body []byte) http.Header {
	ts, sig := s.Sign(body)
	h := make(http.Header)
	h.Set(HeaderTimestamp, ts)
	h.Set(HeaderSignature, sig)
	return h
}

// SignRequest adds the timestamp and signature headers to req for body.
func (s *Signer) SignRequest(req *http.Request, body []byte) {
	ts, sig := s.Sign(body)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderSignature, sig)
}

func (s *Signer) signatureHeader(ts int64, body []byte) string {
	secrets := s.ring.ActiveSecrets()
	parts := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		parts = append(parts, SignatureVersion+"="+signHex(secret, ts, body))
	}
	return strings.Join(parts, ",")
}

func signHex(secret []byte, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
