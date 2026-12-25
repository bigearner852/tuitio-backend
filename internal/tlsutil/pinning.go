package tlsutil

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/tetedu/tuitio-backend/internal/metrics"
)

// PinSet verifies SHA-256 pins for either leaf certificates (cert-sha256:)
// or Subject Public Key Info (spki-sha256:, or a bare pin for OpenSSL-style
// base64 SPKI pins). Pins may also be hexadecimal.
type PinSet struct {
	Cert []string
	SPKI []string
}

func ParsePins(raw string) (PinSet, error) {
	var pins PinSet
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		kind := "spki"
		value := item
		switch {
		case strings.HasPrefix(item, "cert-sha256:"):
			kind = "cert"
			value = strings.TrimPrefix(item, "cert-sha256:")
		case strings.HasPrefix(item, "spki-sha256:"):
			value = strings.TrimPrefix(item, "spki-sha256:")
		}
		if _, err := decodePin(value); err != nil {
			return PinSet{}, fmt.Errorf("invalid TLS pin %q: %w", item, err)
		}
		if kind == "cert" {
			pins.Cert = append(pins.Cert, value)
		} else {
			pins.SPKI = append(pins.SPKI, value)
		}
	}
	return pins, nil
}

func decodePin(pin string) ([]byte, error) {
	if decoded, err := hex.DecodeString(pin); err == nil && len(decoded) == sha256.Size {
		return decoded, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(pin)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(pin)
	}
	if err != nil || len(decoded) != sha256.Size {
		return nil, fmt.Errorf("pin must be a SHA-256 hex or base64 value")
	}
	return decoded, nil
}

func pinMatches(expected string, actual [sha256.Size]byte) bool {
	decoded, err := decodePin(expected)
	return err == nil && bytes.Equal(decoded, actual[:])
}

// Transport returns an HTTP transport that performs normal X509 verification
// and additionally requires at least one configured pin to match.
func (p PinSet) Transport(base *http.Transport) *http.Transport {
	tr := base.Clone()
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return fmt.Errorf("TLS peer has no certificates")
		}
		for _, cert := range cs.PeerCertificates {
			for _, pin := range p.Cert {
				sum := sha256.Sum256(cert.Raw)
				if pinMatches(pin, sum) {
					return nil
				}
			}
		}
		for _, cert := range cs.PeerCertificates {
			der, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(der)
			for _, pin := range p.SPKI {
				if pinMatches(pin, sum) {
					return nil
				}
			}
		}
		slog.Default().Error("stellar RPC TLS certificate pin mismatch")
		metrics.RecordTLSPinMismatch()
		return fmt.Errorf("stellar RPC TLS certificate pin mismatch")
	}
	return tr
}
