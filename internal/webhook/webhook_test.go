package webhook

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestRing(t *testing.T, current, previous string) *SecretRing {
	t.Helper()
	ring, err := NewSecretRing(current, previous)
	if err != nil {
		t.Fatalf("NewSecretRing: %v", err)
	}
	return ring
}

func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

func signedRequest(t *testing.T, signer *Signer, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/callback", bytes.NewReader(body))
	signer.SignRequest(req, body)
	return req
}

func TestSecretRingInitialAndRotation(t *testing.T) {
	if _, err := NewSecretRing("", ""); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("NewSecretRing empty err = %v, want ErrEmptySecret", err)
	}
	if _, err := NewSecretRing("   ", "prev"); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("NewSecretRing blank err = %v, want ErrEmptySecret", err)
	}

	ring := newTestRing(t, "secret-a", "secret-b")
	sec := ring.ActiveSecrets()
	if len(sec) != 2 || string(sec[0]) != "secret-a" || string(sec[1]) != "secret-b" {
		t.Fatalf("active secrets = %q, want [secret-a secret-b]", sec)
	}

	// Duplicate previous is not a separate active secret.
	dup := newTestRing(t, "same", "same")
	if sec := dup.ActiveSecrets(); len(sec) != 1 || string(sec[0]) != "same" {
		t.Fatalf("duplicate previous active = %q, want [same]", sec)
	}

	if err := ring.Rotate("secret-c"); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	sec = ring.ActiveSecrets()
	if len(sec) != 2 || string(sec[0]) != "secret-c" || string(sec[1]) != "secret-a" {
		t.Fatalf("active secrets after rotate = %q, want [secret-c secret-a]", sec)
	}

	if err := ring.Rotate("secret-c"); !errors.Is(err, ErrUnchangedSecret) {
		t.Fatalf("Rotate same err = %v, want ErrUnchangedSecret", err)
	}
	if err := ring.Rotate("  "); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("Rotate empty err = %v, want ErrEmptySecret", err)
	}
}

func TestSignProducesOneSignaturePerActiveSecret(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ring := newTestRing(t, "secret-a", "secret-b")
	signer := NewSigner(ring)
	signer.now = fixedClock(now)

	body := []byte(`{"event":"grant.created","id":7}`)
	ts, sig := signer.Sign(body)
	if ts != "1700000000" {
		t.Fatalf("timestamp = %q, want 1700000000", ts)
	}
	parts := strings.Split(sig, ",")
	if len(parts) != 2 {
		t.Fatalf("signature entries = %d (%q), want 2", len(parts), sig)
	}
	for _, p := range parts {
		if !strings.HasPrefix(p, "v1=") {
			t.Errorf("signature entry %q missing v1= prefix", p)
		}
	}
}

func TestSignAndVerifyRoundTrip(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ring := newTestRing(t, "secret-a", "")
	signer := NewSigner(ring)
	signer.now = fixedClock(now)
	verifier := NewVerifier(ring, time.Minute)
	verifier.now = fixedClock(now)

	body := []byte(`{"event":"term.released","grant_id":42}`)
	req := signedRequest(t, signer, body)

	got, err := verifier.VerifyRequest(req)
	if err != nil {
		t.Fatalf("VerifyRequest: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("verified body = %q, want %q", got, body)
	}
	// The body must be restored for the downstream handler.
	restored, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read restored body: %v", err)
	}
	if !bytes.Equal(restored, body) {
		t.Fatalf("restored body = %q, want %q", restored, body)
	}
}

func TestSignHeadersMatchesSignRequest(t *testing.T) {
	now := time.Unix(1700000000, 0)
	signer := NewSigner(newTestRing(t, "secret-a", ""))
	signer.now = fixedClock(now)
	body := []byte("payload")

	headers := signer.SignHeaders(body)
	req := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(body))
	signer.SignRequest(req, body)

	if got := headers.Get(HeaderTimestamp); got != req.Header.Get(HeaderTimestamp) {
		t.Errorf("timestamp header = %q, request = %q", got, req.Header.Get(HeaderTimestamp))
	}
	if got := headers.Get(HeaderSignature); got != req.Header.Get(HeaderSignature) {
		t.Errorf("signature header = %q, request = %q", got, req.Header.Get(HeaderSignature))
	}
}

// TestRotationOverlapAcceptsBothSecrets verifies that signing emits signatures
// for both the current and previous secret, and that verifiers holding either
// secret accept the request during the overlap window.
func TestRotationOverlapAcceptsBothSecrets(t *testing.T) {
	now := time.Unix(1700000000, 0)
	body := []byte(`{"event":"institution.verified"}`)

	senderRing := newTestRing(t, "old-secret", "")
	signer := NewSigner(senderRing)
	signer.now = fixedClock(now)
	if err := senderRing.Rotate("new-secret"); err != nil {
		t.Fatalf("Rotate: %v", err)
	}

	req := signedRequest(t, signer, body)
	parts := strings.Split(req.Header.Get(HeaderSignature), ",")
	if len(parts) != 2 {
		t.Fatalf("rotated signer emitted %d signatures, want 2: %q", len(parts), req.Header.Get(HeaderSignature))
	}

	for _, secret := range []string{"new-secret", "old-secret"} {
		verifier := NewVerifier(newTestRing(t, secret, ""), time.Minute)
		verifier.now = fixedClock(now)
		// Each verifier only knows one secret, so copy the request because
		// VerifyRequest consumes the body.
		r := req.Clone(req.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
		if _, err := verifier.VerifyRequest(r); err != nil {
			t.Errorf("verifier with %s rejected rotated signature: %v", secret, err)
		}
	}
}

func TestVerifierAcceptsPreviousSecretAndDropsOlderOne(t *testing.T) {
	now := time.Unix(1700000000, 0)
	body := []byte("payload")
	clock := fixedClock(now)

	receiver := NewVerifier(newTestRing(t, "new-secret", "old-secret"), time.Minute)
	receiver.now = clock

	for _, secret := range []struct {
		name   string
		secret string
		ok     bool
	}{
		{name: "current", secret: "new-secret", ok: true},
		{name: "previous", secret: "old-secret", ok: true},
		{name: "dropped", secret: "ancient-secret", ok: false},
	} {
		t.Run(secret.name, func(t *testing.T) {
			signer := NewSigner(newTestRing(t, secret.secret, ""))
			signer.now = clock
			req := signedRequest(t, signer, body)
			_, err := receiver.VerifyRequest(req)
			if secret.ok && err != nil {
				t.Fatalf("VerifyRequest err = %v, want nil", err)
			}
			if !secret.ok && !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("VerifyRequest err = %v, want ErrInvalidSignature", err)
			}
		})
	}
}

func TestVerifierRejections(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ring := newTestRing(t, "secret-a", "")
	body := []byte(`{"ok":true}`)

	newVerifier := func() *Verifier {
		v := NewVerifier(ring, time.Minute)
		v.now = fixedClock(now)
		return v
	}
	signer := NewSigner(ring)
	signer.now = fixedClock(now)
	validTS, validSig := signer.Sign(body)

	makeReq := func(ts, sig string, payload []byte) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(payload))
		if ts != "" {
			r.Header.Set(HeaderTimestamp, ts)
		}
		if sig != "" {
			r.Header.Set(HeaderSignature, sig)
		}
		return r
	}

	tests := []struct {
		name string
		req  *http.Request
		want error
	}{
		{
			name: "missing timestamp",
			req:  makeReq("", validSig, body),
			want: ErrMissingSignature,
		},
		{
			name: "missing signature",
			req:  makeReq(validTS, "", body),
			want: ErrMissingSignature,
		},
		{
			name: "non-numeric timestamp",
			req:  makeReq("not-a-number", validSig, body),
			want: ErrInvalidTimestamp,
		},
		{
			name: "too old",
			req: func() *http.Request {
				old := NewSigner(ring)
				old.now = fixedClock(now.Add(-2 * time.Minute))
				ts, sig := old.Sign(body)
				return makeReq(ts, sig, body)
			}(),
			want: ErrTimestampOutOfRange,
		},
		{
			name: "too far in future",
			req: func() *http.Request {
				future := NewSigner(ring)
				future.now = fixedClock(now.Add(2 * time.Minute))
				ts, sig := future.Sign(body)
				return makeReq(ts, sig, body)
			}(),
			want: ErrTimestampOutOfRange,
		},
		{
			name: "tampered body",
			req:  makeReq(validTS, validSig, []byte(`{"ok":false}`)),
			want: ErrInvalidSignature,
		},
		{
			name: "tampered signature",
			req:  makeReq(validTS, "v1="+strings.Repeat("0", 64), body),
			want: ErrInvalidSignature,
		},
		{
			name: "unknown signature version",
			req:  makeReq(validTS, "v2="+strings.TrimPrefix(validSig, "v1="), body),
			want: ErrInvalidSignature,
		},
		{
			name: "empty v1 digest",
			req:  makeReq(validTS, "v1=", body),
			want: ErrInvalidSignature,
		},
		{
			name: "wrong secret",
			req: func() *http.Request {
				other := NewSigner(newTestRing(t, "other-secret", ""))
				other.now = fixedClock(now)
				return signedRequest(t, other, body)
			}(),
			want: ErrInvalidSignature,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newVerifier().VerifyRequest(tc.req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("VerifyRequest err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestVerifierToleranceBoundary(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ring := newTestRing(t, "secret-a", "")
	body := []byte("payload")

	for _, offset := range []time.Duration{-time.Minute, time.Minute} {
		signer := NewSigner(ring)
		signer.now = fixedClock(now.Add(offset))
		req := signedRequest(t, signer, body)

		v := NewVerifier(ring, time.Minute)
		v.now = fixedClock(now)
		if _, err := v.VerifyRequest(req); err != nil {
			t.Errorf("timestamp at %s boundary rejected: %v", offset, err)
		}
	}

	for _, offset := range []time.Duration{-time.Minute - time.Second, time.Minute + time.Second} {
		signer := NewSigner(ring)
		signer.now = fixedClock(now.Add(offset))
		req := signedRequest(t, signer, body)

		v := NewVerifier(ring, time.Minute)
		v.now = fixedClock(now)
		if _, err := v.VerifyRequest(req); !errors.Is(err, ErrTimestampOutOfRange) {
			t.Errorf("timestamp at %s err = %v, want ErrTimestampOutOfRange", offset, err)
		}
	}
}

func TestVerifierMiddleware(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ring := newTestRing(t, "secret-a", "")
	body := []byte(`{"event":"grant.created"}`)

	signer := NewSigner(ring)
	signer.now = fixedClock(now)
	verifier := NewVerifier(ring, time.Minute)
	verifier.now = fixedClock(now)

	var gotBody []byte
	var called bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("handler read body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	h := verifier.Middleware(next)

	t.Run("valid request reaches handler with body", func(t *testing.T) {
		called, gotBody = false, nil
		req := signedRequest(t, signer, body)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !called {
			t.Fatal("handler was not called")
		}
		if rec.Code != http.StatusNoContent {
			t.Errorf("status = %d, want 204", rec.Code)
		}
		if !bytes.Equal(gotBody, body) {
			t.Errorf("handler body = %q, want %q", gotBody, body)
		}
	})

	t.Run("invalid request rejected before handler", func(t *testing.T) {
		called = false
		req := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(body))
		req.Header.Set(HeaderTimestamp, "1700000000")
		req.Header.Set(HeaderSignature, "v1=deadbeef")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if called {
			t.Fatal("handler was called for an invalid signature")
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		if !strings.Contains(rec.Body.String(), `"invalid signature"`) {
			t.Errorf("body = %q", rec.Body.String())
		}
	})

	t.Run("missing signature message", func(t *testing.T) {
		called = false
		req := httptest.NewRequest(http.MethodPost, "/hook", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if called {
			t.Fatal("handler was called without a signature")
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"missing signature"`) {
			t.Errorf("body = %q", rec.Body.String())
		}
	})

	t.Run("expired timestamp message", func(t *testing.T) {
		called = false
		old := NewSigner(ring)
		old.now = fixedClock(now.Add(-10 * time.Minute))
		req := signedRequest(t, old, body)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if called {
			t.Fatal("handler was called with an expired signature")
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"invalid timestamp"`) {
			t.Errorf("body = %q", rec.Body.String())
		}
	})

	t.Run("oversized body rejected with 413", func(t *testing.T) {
		called = false
		v := NewVerifier(ring, time.Minute)
		v.now = fixedClock(now)
		v.maxBodyBytes = 4
		h := v.Middleware(next)
		req := signedRequest(t, signer, body)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if called {
			t.Fatal("handler was called with an oversized body")
		}
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"request body too large"`) {
			t.Errorf("body = %q", rec.Body.String())
		}
	})
}

func TestVerifierDefaultTolerance(t *testing.T) {
	v := NewVerifier(newTestRing(t, "secret", ""), 0)
	if v.tolerance != DefaultTolerance {
		t.Errorf("tolerance = %s, want %s", v.tolerance, DefaultTolerance)
	}
	neg := NewVerifier(newTestRing(t, "secret", ""), -time.Second)
	if neg.tolerance != DefaultTolerance {
		t.Errorf("negative tolerance = %s, want %s", neg.tolerance, DefaultTolerance)
	}
}
