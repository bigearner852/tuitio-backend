package api

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

const (
	defaultJWKSCacheTTL = 5 * time.Minute
	minJWKSRefresh      = 5 * time.Second
	maxJWKSBody         = 1 << 20
)

// APIKeyLookup resolves the digest of an API key to whether that key is active.
// *store.Store implements it against the api_keys table.
type APIKeyLookup interface {
	APIKeyValid(ctx context.Context, keyHash string) (bool, error)
}

// AuthConfig configures authentication for the /api/ routes. A bearer token is
// verified as an RS256 JWT against the keys published at JWKSURL; an X-API-Key
// header is looked up through APIKeys. An empty JWKSURL disables JWT checks (an
// API-key-only deployment), and an empty Issuer or Audience skips that check.
type AuthConfig struct {
	JWKSURL      string
	Issuer       string
	Audience     string
	APIKeys      APIKeyLookup
	Client       *http.Client
	JWKSCacheTTL time.Duration
	Now          func() time.Time
}

type authConfig struct {
	jwksURL  string
	issuer   string
	audience string
	keys     APIKeyLookup
	client   *http.Client
	ttl      time.Duration
	now      func() time.Time

	mu        sync.Mutex
	cached    map[string]*rsa.PublicKey
	fetchedAt time.Time
	attemptAt time.Time
}

func newAuthConfig(cfg AuthConfig) *authConfig {
	a := &authConfig{
		jwksURL:  strings.TrimSpace(cfg.JWKSURL),
		issuer:   strings.TrimSpace(cfg.Issuer),
		audience: strings.TrimSpace(cfg.Audience),
		keys:     cfg.APIKeys,
		client:   cfg.Client,
		ttl:      cfg.JWKSCacheTTL,
		now:      cfg.Now,
		cached:   make(map[string]*rsa.PublicKey),
	}
	if a.client == nil {
		a.client = &http.Client{Timeout: 5 * time.Second}
	}
	if a.ttl <= 0 {
		a.ttl = defaultJWKSCacheTTL
	}
	if a.now == nil {
		a.now = time.Now
	}
	return a
}

// authFailure is a rejected request: the status to return and a detail that is
// safe to show the caller (never an internal error cause).
type authFailure struct {
	status int
	detail string
}

func (e *authFailure) Error() string { return e.detail }

func unauthorized(detail string) *authFailure {
	return &authFailure{status: http.StatusUnauthorized, detail: detail}
}

// WithAuth sets the authentication configuration for /api/*. Authentication is
// already on by default (see New); this adds the JWT settings and keeps the
// server's store as the API-key lookup unless cfg.APIKeys is set.
func (s *Server) WithAuth(cfg AuthConfig) *Server {
	if cfg.APIKeys == nil && s.store != nil {
		cfg.APIKeys = s.store
	}
	s.auth = newAuthConfig(cfg)
	return s
}

// WithoutAuth turns authentication off so every route is public. It exists for
// local development stacks and tests; deployments should keep the default and
// configure credentials.
func (s *Server) WithoutAuth() *Server {
	s.auth = nil
	return s
}

// AuthMiddleware requires valid credentials on /api/* requests: either an
// RS256 bearer JWT or an X-API-Key header. It is installed by default in New.
// Probes, the service descriptor, the OpenAPI document and /metrics stay public
// so platform health checks and docs do not need credentials.
func (s *Server) AuthMiddleware(next http.Handler) http.Handler {
	if s.auth == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		if err := s.auth.authorize(r); err != nil {
			f := unauthorized("invalid or missing credentials")
			var af *authFailure
			if errors.As(err, &af) {
				f = af
			}
			if f.status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Bearer realm="tuitio"`)
			}
			writeProblem(w, f.status, f.detail)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authorize accepts a request when any credential it presents succeeds, so a
// client can send both headers during a migration without the weaker one
// breaking the request. When every presented credential fails, the first
// failure is reported so the caller learns what was actually wrong.
func (a *authConfig) authorize(r *http.Request) error {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	apiKey := strings.TrimSpace(r.Header.Get("X-API-Key"))
	if authz == "" && apiKey == "" {
		return unauthorized("missing credentials: send an Authorization: Bearer <JWT> header or an X-API-Key header")
	}

	var firstErr error
	if authz != "" {
		token, err := bearerToken(authz)
		if err != nil {
			firstErr = err
		} else if err := a.verifyJWT(r.Context(), token); err != nil {
			firstErr = err
		} else {
			return nil
		}
	}
	if apiKey != "" {
		return a.checkAPIKey(r.Context(), apiKey, firstErr)
	}
	return firstErr
}

func bearerToken(header string) (string, error) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", unauthorized("Authorization header must be: Bearer <token>")
	}
	return parts[1], nil
}

func (a *authConfig) checkAPIKey(ctx context.Context, key string, prev error) error {
	if a.keys == nil {
		if prev != nil {
			return prev
		}
		return unauthorized("API-key authentication is not configured")
	}
	ok, err := a.keys.APIKeyValid(ctx, store.HashAPIKey(key))
	if err != nil {
		return &authFailure{status: http.StatusServiceUnavailable, detail: "credential lookup failed"}
	}
	if ok {
		return nil
	}
	if prev != nil {
		return prev
	}
	return unauthorized("unknown API key")
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type jwtClaims struct {
	Exp *int64          `json:"exp"`
	Nbf *int64          `json:"nbf"`
	Iss string          `json:"iss"`
	Aud json.RawMessage `json:"aud"`
}

// audiences accepts both RFC 7519 forms of aud: a single string or an array of
// strings.
func (c jwtClaims) audiences() []string {
	if len(c.Aud) == 0 {
		return nil
	}
	var one string
	if err := json.Unmarshal(c.Aud, &one); err == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(c.Aud, &many)
	return many
}

// verifyJWT checks the signature first, then the registered claims, so a token
// with a bad signature never reaches claim handling. Only RS256 is accepted:
// honouring the token's own alg would allow an algorithm-confusion attack, such
// as an HS256 token verified with the public key as the HMAC secret.
func (a *authConfig) verifyJWT(ctx context.Context, token string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return unauthorized("malformed token")
	}

	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return unauthorized("malformed token header")
	}
	var header jwtHeader
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return unauthorized("malformed token header")
	}
	if header.Alg != "RS256" {
		return unauthorized(fmt.Sprintf("unsupported signing algorithm %q; only RS256 is accepted", header.Alg))
	}

	pub, err := a.signingKey(ctx, header.Kid)
	if err != nil {
		return err
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return unauthorized("malformed token signature")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], signature); err != nil {
		return unauthorized("invalid token signature")
	}

	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return unauthorized("malformed token claims")
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		return unauthorized("malformed token claims")
	}

	now := a.now().Unix()
	if claims.Exp == nil {
		return unauthorized("token has no exp claim")
	}
	if now >= *claims.Exp {
		return unauthorized("token expired")
	}
	if claims.Nbf != nil && now < *claims.Nbf {
		return unauthorized("token is not valid yet")
	}
	if a.issuer != "" && claims.Iss != a.issuer {
		return unauthorized("wrong token issuer")
	}
	if a.audience != "" && !containsString(claims.audiences(), a.audience) {
		return unauthorized("wrong token audience")
	}
	return nil
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// signingKey returns the cached RSA key for kid, refreshing the JWKS when the
// cache is stale or the key is unknown. The mutex covers the fetch too, so a
// burst of requests misses the cache once rather than stampeding the endpoint.
func (a *authConfig) signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if kid == "" {
		return nil, unauthorized("token has no kid")
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if k, ok := a.cached[kid]; ok && a.now().Sub(a.fetchedAt) < a.ttl {
		return k, nil
	}
	if a.jwksURL == "" {
		if k, ok := a.cached[kid]; ok {
			return k, nil
		}
		return nil, unauthorized("JWT authentication is not configured")
	}
	// Never hammer the JWKS endpoint: a token with an unknown kid after a very
	// recent fetch is rejected instead of triggering another outbound call.
	if a.now().Sub(a.attemptAt) < minJWKSRefresh {
		if k, ok := a.cached[kid]; ok {
			return k, nil
		}
		return nil, unauthorized("unknown signing key")
	}
	a.attemptAt = a.now()
	if err := a.refreshLocked(ctx); err != nil {
		if k, ok := a.cached[kid]; ok {
			return k, nil
		}
		return nil, &authFailure{status: http.StatusServiceUnavailable, detail: "signing keys unavailable"}
	}
	if k, ok := a.cached[kid]; ok {
		return k, nil
	}
	return nil, unauthorized("unknown signing key")
}

func (a *authConfig) refreshLocked(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.jwksURL, nil)
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxJWKSBody))
		return fmt.Errorf("jwks: unexpected status %d", resp.StatusCode)
	}
	var doc struct {
		Keys []jwkKey `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJWKSBody)).Decode(&doc); err != nil {
		return fmt.Errorf("decode jwks: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		pub, err := k.publicKey()
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return errors.New("jwks contains no usable RSA keys")
	}
	a.cached = keys
	a.fetchedAt = a.now()
	return nil
}

// jwkKey is one RSA signing key from a JWKS document.
type jwkKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func (k jwkKey) publicKey() (*rsa.PublicKey, error) {
	modulus, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, err
	}
	exponent, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, err
	}
	if len(modulus) == 0 || len(exponent) == 0 || len(exponent) > 4 {
		return nil, errors.New("invalid RSA key")
	}
	e := 0
	for _, b := range exponent {
		e = e<<8 | int(b)
	}
	if e < 3 {
		return nil, errors.New("invalid RSA exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: e}, nil
}
