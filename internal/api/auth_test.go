package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

// fakeKeys is an APIKeyLookup backed by a map, so middleware tests do not need
// a database.
type fakeKeys struct {
	valid map[string]bool
	err   error
}

func (f fakeKeys) APIKeyValid(_ context.Context, keyHash string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.valid[keyHash], nil
}

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

// jwksServer publishes pub at /jwks.json and counts the fetches it serves.
func jwksServer(t *testing.T, kid string, pub *rsa.PublicKey) (*httptest.Server, *int32) {
	t.Helper()
	fetches := new(int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(fetches, 1)
		body := map[string]any{"keys": []map[string]any{{
			"kty": "RSA",
			"kid": kid,
			"use": "sig",
			"alg": "RS256",
			"n":   b64(pub.N.Bytes()),
			"e":   b64(big.NewInt(int64(pub.E)).Bytes()),
		}}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv, fetches
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func signToken(t *testing.T, key *rsa.PrivateKey, kid string, alg string, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]any{"alg": alg, "typ": "JWT", "kid": kid})
	payload, _ := json.Marshal(claims)
	input := b64(header) + "." + b64(payload)
	if alg == "HS256" {
		// Stand-in for an algorithm-confusion attempt: sign with the public
		// bookkeeping only, which the middleware must reject on alg alone.
		return input + "." + b64([]byte("not-a-real-signature"))
	}
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return input + "." + b64(sig)
}

func validClaims() map[string]any {
	return map[string]any{
		"sub": "user-1",
		"iss": "https://issuer.example",
		"aud": "tuitio-api",
		"exp": time.Now().Add(time.Hour).Unix(),
	}
}

// authTestServer builds a Server with auth enabled and a trivial handler that
// returns 200, so only the middleware decides the status.
func authTestServer(t *testing.T, cfg AuthConfig, next http.Handler) http.Handler {
	t.Helper()
	if next == nil {
		next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	}
	srv := New(nil).WithAuth(cfg)
	return srv.AuthMiddleware(next)
}

func doAuthRequest(t *testing.T, h http.Handler, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthRejectsMissingCredentials(t *testing.T) {
	h := authTestServer(t, AuthConfig{APIKeys: fakeKeys{}}, nil)
	rec := doAuthRequest(t, h, "/api/stats", nil)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("content-type = %q, want application/problem+json", ct)
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Error("401 missing WWW-Authenticate")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if body["status"] != float64(http.StatusUnauthorized) || body["title"] == nil || body["detail"] == nil {
		t.Errorf("problem body = %+v", body)
	}
}

func TestAuthAllowsValidJWT(t *testing.T) {
	key := testKey(t)
	jwks, _ := jwksServer(t, "key-1", &key.PublicKey)
	h := authTestServer(t, AuthConfig{
		JWKSURL:  jwks.URL,
		Issuer:   "https://issuer.example",
		Audience: "tuitio-api",
	}, nil)

	token := signToken(t, key, "key-1", "RS256", validClaims())
	rec := doAuthRequest(t, h, "/api/stats", map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAuthRejectsBadJWTs(t *testing.T) {
	key := testKey(t)
	other := testKey(t)
	jwks, _ := jwksServer(t, "key-1", &key.PublicKey)
	cfg := AuthConfig{JWKSURL: jwks.URL, Issuer: "https://issuer.example", Audience: "tuitio-api"}

	cases := []struct {
		name   string
		header string
	}{
		{"expired", "Bearer " + signToken(t, key, "key-1", "RS256", map[string]any{"exp": time.Now().Add(-time.Minute).Unix()})},
		{"no exp", "Bearer " + signToken(t, key, "key-1", "RS256", map[string]any{"sub": "u"})},
		{"wrong issuer", "Bearer " + signToken(t, key, "key-1", "RS256", map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "iss": "https://evil.example", "aud": "tuitio-api"})},
		{"wrong audience", "Bearer " + signToken(t, key, "key-1", "RS256", map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "iss": "https://issuer.example", "aud": "other"})},
		{"wrong signing key", "Bearer " + signToken(t, other, "key-1", "RS256", validClaims())},
		{"unknown kid", "Bearer " + signToken(t, key, "key-9", "RS256", validClaims())},
		{"hs256", "Bearer " + signToken(t, key, "key-1", "HS256", validClaims())},
		{"malformed", "Bearer not.a.jwt"},
		{"wrong scheme", "Basic dXNlcjpwYXNz"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := authTestServer(t, cfg, nil)
			rec := doAuthRequest(t, h, "/api/stats", map[string]string{"Authorization": c.header})
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401 (body %s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAuthAllowsAPIKeyAndRejectsUnknown(t *testing.T) {
	keys := fakeKeys{valid: map[string]bool{store.HashAPIKey("good-key"): true}}
	h := authTestServer(t, AuthConfig{APIKeys: keys}, nil)

	rec := doAuthRequest(t, h, "/api/grants", map[string]string{"X-API-Key": "good-key"})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid key status = %d, want 200", rec.Code)
	}

	rec = doAuthRequest(t, h, "/api/grants", map[string]string{"X-API-Key": "bad-key"})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown key status = %d, want 401", rec.Code)
	}
}

func TestAuthAPIKeyLookupFailureIsUnavailable(t *testing.T) {
	h := authTestServer(t, AuthConfig{APIKeys: fakeKeys{err: errors.New("db down")}}, nil)
	rec := doAuthRequest(t, h, "/api/grants", map[string]string{"X-API-Key": "any"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestAuthAcceptsAPIKeyWhenJWTIsInvalid(t *testing.T) {
	keys := fakeKeys{valid: map[string]bool{store.HashAPIKey("good-key"): true}}
	h := authTestServer(t, AuthConfig{APIKeys: keys}, nil)
	rec := doAuthRequest(t, h, "/api/grants", map[string]string{
		"Authorization": "Bearer not.a.jwt",
		"X-API-Key":     "good-key",
	})
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}

func TestAuthLeavesNonAPIRoutesPublic(t *testing.T) {
	h := authTestServer(t, AuthConfig{APIKeys: fakeKeys{}}, nil)
	for _, path := range []string{"/", "/healthz", "/readyz", "/openapi.json", "/metrics"} {
		rec := doAuthRequest(t, h, path, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", path, rec.Code)
		}
	}
}

func TestAuthRequiredByDefault(t *testing.T) {
	srv := New(nil)
	h := srv.AuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := doAuthRequest(t, h, "/api/stats", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 on a default server", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("content-type = %q, want application/problem+json", ct)
	}
}

func TestAuthDefaultChainProtectsAPIRoutesOnly(t *testing.T) {
	h := New(nil).RoutesWithCORS(nil)
	if rec := doAuthRequest(t, h, "/api/stats", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("/api/stats: status = %d, want 401", rec.Code)
	}
	for _, path := range []string{"/", "/openapi.json"} {
		if rec := doAuthRequest(t, h, path, nil); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", path, rec.Code)
		}
	}
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		if rec := doAuthRequest(t, h, path, nil); rec.Code == http.StatusUnauthorized {
			t.Errorf("%s: status = 401, want public", path)
		}
	}
}

func TestAuthWithoutAuthMakesRoutesPublic(t *testing.T) {
	srv := New(nil).WithoutAuth()
	h := srv.AuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if rec := doAuthRequest(t, h, "/api/stats", nil); rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 when auth is explicitly disabled", rec.Code)
	}
}

func TestAuthJWKSIsCached(t *testing.T) {
	key := testKey(t)
	jwks, fetches := jwksServer(t, "key-1", &key.PublicKey)
	h := authTestServer(t, AuthConfig{JWKSURL: jwks.URL}, nil)
	token := signToken(t, key, "key-1", "RS256", validClaims())

	for i := 0; i < 3; i++ {
		if rec := doAuthRequest(t, h, "/api/stats", map[string]string{"Authorization": "Bearer " + token}); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d", i, rec.Code)
		}
	}
	if got := atomic.LoadInt32(fetches); got != 1 {
		t.Errorf("jwks fetches = %d, want 1 (cache should serve repeats)", got)
	}
}
