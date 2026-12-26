// Package api serves the Tuitio REST API from the indexed read model.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/tetedu/tuitio-backend/internal/activity"
	"github.com/tetedu/tuitio-backend/internal/chain"
	"github.com/tetedu/tuitio-backend/internal/metrics"
	"github.com/tetedu/tuitio-backend/internal/store"
)

// defaultReadyMaxStale is how long the indexer may go without advancing before
// the readiness probe reports not-ready. It is deliberately well above the
// default 10s poll so one slow RPC round-trip cannot flap readiness.
const defaultReadyMaxStale = 120 * time.Second

// rpcPinger is the one call the RPC healthcheck needs. It is a narrow
// interface (rather than *rpc.Client directly) so tests can fake an
// unreachable or slow RPC endpoint without an httptest server.
type rpcPinger interface {
	Ping(ctx context.Context) error
}

// rpcPingTimeout bounds how long GET /healthz/rpc waits on the RPC endpoint,
// so a hung upstream reports "unreachable" instead of hanging the health
// check itself.
const rpcPingTimeout = 5 * time.Second

// defaultReadyMaxLag is how many ledgers the indexer may trail the chain tip
// before the readiness probe reports not-ready. At roughly 5s per ledger it is
// about ten minutes of history: far more than a healthy poll ever trails, but
// low enough to hold traffic while a backfill is still catching up.
const defaultReadyMaxLag int64 = 120

// defaultStatsCacheTTL bounds how often GET /api/stats runs its aggregate
// query. The frontend polls it on the same cadence as every other dashboard
// endpoint; without a cache each poll re-scans institutions, grants and terms
// even though the underlying totals rarely change within a few seconds.
const defaultStatsCacheTTL = 2 * time.Second

type Server struct {
	store          apiStore
	broker         *activity.Broker
	auth           *authConfig
	readyMaxStale  time.Duration
	readyMaxLag    int64
	statsCacheTTL  time.Duration
	requestTimeout time.Duration
	grantReader    grantStateReader
	reload         func() error
	rpc            rpcPinger

	// accessLogSampleRate controls LoggingMiddleware's sampling of successful
	// requests; see WithAccessLogSampleRate. 0 behaves as 1 (log everything).
	accessLogSampleRate float64
	// rand overrides the sampling source in tests; nil uses rand.Float64.
	rand func() float64

	rateLimitPerMinute int
	rateLimitBurst     int

	admins           []adminIdentity
	triggerReconcile func() bool
}

type grantStateReader interface {
	Grant(context.Context, uint64) (chain.GrantState, error)
}

type apiStore interface {
	InstitutionsPage(context.Context, string, int) ([]store.Institution, string, error)
	Institution(context.Context, string) (store.Institution, error)
	InstitutionStats(context.Context, string) (store.InstitutionStats, error)
	InstitutionReviews(context.Context, string) ([]store.Review, store.InstitutionRating, error)
	SubmitReview(context.Context, string, string, int, string) (store.Review, error)
	GrantsPage(context.Context, string, string, string, string, int) ([]store.Grant, string, error)
	GrantsPageFiltered(context.Context, store.GrantFilter, string, int) ([]store.Grant, string, error)
	StatsTimeseries(context.Context, int) ([]store.TimeseriesPoint, error)
	RecordAdminAudit(context.Context, store.AdminAudit) error
	AdminAuditPage(context.Context, string, int) ([]store.AdminAudit, string, error)
	GrantActivityPage(context.Context, int64, string, int) ([]store.Activity, string, error)
	SearchAddresses(context.Context, string, int) (store.SearchResults, error)
	DueTerms(context.Context, int64, int) ([]store.DueTerm, error)
	Grant(context.Context, int64) (store.Grant, error)
	Terms(context.Context, int64) ([]store.Term, error)
	TermDetail(context.Context, int64, int) (store.TermDetail, error)
	GrantActivity(context.Context, int64) ([]store.Activity, error)
	ActivityPage(context.Context, string, int) ([]store.Activity, string, error)
	CachedStats(context.Context, time.Duration) (store.Stats, error)
	Stats(context.Context) (store.Stats, error)
	IndexerStatus(context.Context) (store.IndexerStatus, error)
	Apply(context.Context, []store.Applied, int64) error
	ImportGrants(context.Context, []store.Grant) error
	RecordProgress(context.Context, int64, int64) error
	Close()
	CreateSubscription(context.Context, store.Subscription) (store.Subscription, bool, error)
	ListSubscriptions(context.Context, string) ([]store.Subscription, error)
	DeleteSubscription(context.Context, int64) (bool, error)
	PendingSSENotifications(context.Context, string, int64, int) ([]store.Notification, error)
	MarkNotificationDelivered(context.Context, int64) error
	CreateWebhookSubscription(ctx context.Context, url, secret string, events []string) (store.WebhookSubscription, error)
	ListWebhookSubscriptions(context.Context) ([]store.WebhookSubscription, error)
	DeleteWebhookSubscription(context.Context, int64) (bool, error)
	WebhookDeliveries(context.Context, int64, int) ([]store.WebhookDelivery, error)
	NotificationPreferences(context.Context, string) (store.NotificationPreference, error)
	CreateNotificationPreferences(context.Context, store.NotificationPreference) (store.NotificationPreference, error)
	UpsertNotificationPreferences(context.Context, store.NotificationPreference) (store.NotificationPreference, error)
	DeleteNotificationPreferences(context.Context, string) error
	APIKeyValid(ctx context.Context, keyHash string) (bool, error)
}

// New returns a Server whose /api/* routes require credentials: an API key in
// the store's api_keys table, or a JWT once WithAuth sets a JWKS endpoint. Use
// WithoutAuth only for a deliberately public server.
func New(st *store.Store) *Server {
	var s *Server
	if st == nil {
		s = newServer(nil)
	} else {
		s = newServer(st)
	}
	cfg := AuthConfig{}
	if st != nil {
		cfg.APIKeys = st
	}
	s.auth = newAuthConfig(cfg)
	return s
}

func newServer(st apiStore) *Server {
	return &Server{
		store:               st,
		readyMaxStale:       defaultReadyMaxStale,
		readyMaxLag:         defaultReadyMaxLag,
		statsCacheTTL:       defaultStatsCacheTTL,
		requestTimeout:      defaultRequestTimeout,
		accessLogSampleRate: 1,
	}
}

// SetGrantStateReader attaches the contract reader used to validate imported
// grants against authoritative escrow state.
func (s *Server) SetGrantStateReader(reader grantStateReader) *Server {
	s.grantReader = reader
	return s
}

// WithAccessLogSampleRate sets the fraction of successful (status < 400)
// requests LoggingMiddleware logs; errors are always logged regardless. A
// value outside (0, 1] keeps the default of 1 (log everything), so this is
// opt-in and never silently drops logs an operator has not asked to sample.
func (s *Server) WithAccessLogSampleRate(rate float64) *Server {
	if rate > 0 && rate <= 1 {
		s.accessLogSampleRate = rate
	}
	return s
}

// SetRPCClient attaches the Soroban RPC client that backs GET /healthz/rpc.
// Without it the endpoint reports 503, matching how GET /healthz reports 503
// without a store.
func (s *Server) SetRPCClient(c rpcPinger) *Server {
	s.rpc = c
	return s
}

// WithStatsCacheTTL sets how long GET /api/stats may serve a cached aggregate
// before recomputing it. A zero or negative value disables the cache.
func (s *Server) WithStatsCacheTTL(d time.Duration) *Server {
	s.statsCacheTTL = d
	return s
}

// WithReadinessMaxStale sets how stale the indexer may be and still report
// ready at GET /readyz. A non-positive value keeps the default.
func (s *Server) WithReadinessMaxStale(d time.Duration) *Server {
	if d > 0 {
		s.readyMaxStale = d
	}
	return s
}

// WithReadinessMaxLag sets how many ledgers the indexer may trail the chain tip
// and still report ready at GET /readyz. A non-positive value disables the lag
// check, leaving staleness as the only freshness signal.
func (s *Server) WithReadinessMaxLag(ledgers int64) *Server {
	s.readyMaxLag = ledgers
	return s
}

// WithRequestTimeout sets the maximum time API handlers may spend on a
// request. A non-positive value keeps the default. The activity stream is
// exempt because it is intentionally long-lived.
func (s *Server) WithRequestTimeout(d time.Duration) *Server {
	if d > 0 {
		s.requestTimeout = d
	}
	return s
}

// SetActivityBroker attaches the live-activity broker that powers the SSE
// stream at GET /api/activity/stream. Without it the endpoint reports 503.
func (s *Server) SetActivityBroker(b *activity.Broker) *Server {
	s.broker = b
	return s
}

// WithRateLimit enables per-client token-bucket rate limiting on the handler
// built by RoutesWithCORS. perMinute is the sustained request budget per
// client and burst is the bucket size; a non-positive perMinute disables
// limiting. A non-positive burst falls back to perMinute.
func (s *Server) WithRateLimit(perMinute, burst int) *Server {
	if perMinute <= 0 {
		s.rateLimitPerMinute = 0
		s.rateLimitBurst = 0
		return s
	}
	if burst < 1 {
		burst = perMinute
	}
	s.rateLimitPerMinute = perMinute
	s.rateLimitBurst = burst
	return s
}

func (s *Server) SetReloadFunc(reload func() error) *Server {
	s.reload = reload
	return s
}

// route is one method+pattern+handler binding. Keeping the full list in one
// place lets routesMux register them and the OpenAPI drift test enumerate the
// exact set that must appear in the spec.
type route struct {
	method  string
	pattern string
	handler http.HandlerFunc
}

// rootRoutes are the routes that are not part of the versioned API surface:
// the service descriptor, probes and the OpenAPI document.
func (s *Server) rootRoutes() []route {
	return []route{
		{"GET", "/{$}", s.index},
		{"GET", "/healthz", s.health},
		{"GET", "/healthz/rpc", s.healthRPC},
		{"GET", "/readyz", s.ready},
		{"GET", "/openapi.json", s.openapi},
	}
}

func (s *Server) reloadConfig(w http.ResponseWriter, r *http.Request) {
	if s.reload == nil {
		writeError(w, http.StatusServiceUnavailable, "config reload is disabled")
		return
	}
	if err := s.reload(); err != nil {
		writeInternal(w, r, "reload config", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "reloaded"})
}

// apiRoutes maps each endpoint suffix to its handler. Consistent with the
// versioning rule that a published version never changes, versionedRoutes
// clones this set under the version prefix, and a breaking change gets its own
// handler set under the new version instead of editing this list.
func (s *Server) apiRoutes() []route {
	return []route{
		{"GET", "/institutions", s.institutions},
		{"GET", "/institutions/{address}", s.institution},
		{"GET", "/institutions/{address}/stats", s.institutionStats},
		{"GET", "/institutions/{address}/grants", s.institutionGrants},
		{"GET", "/institutions/{address}/reviews", s.institutionReviews},
		{"POST", "/institutions/{address}/reviews", s.submitInstitutionReview},
		{"POST", "/reviews", s.submitReview},
		{"GET", "/grants", s.grants},
		{"GET", "/grants/due", s.dueTerms},
		{"GET", "/grants/{id}", s.grant},
		{"GET", "/grants/{id}/terms", s.terms},
		{"GET", "/grants/{id}/terms/{index}", s.term},
		{"GET", "/grants/{id}/lifecycle", s.grantLifecycle},
		{"GET", "/grants/{id}/activity", s.grantActivity},
		{"POST", "/admin/grants/import", s.importGrants},
		{"GET", "/search", s.search},
		{"GET", "/activity", s.activity},
		{"GET", "/activity/stream", s.activityStream},
		{"GET", "/subscriptions", s.subscriptions},
		{"POST", "/subscriptions", s.createSubscription},
		{"GET", "/subscriptions/stream", s.subscriptionStream},
		{"DELETE", "/subscriptions/{id}", s.unsubscribe},
		{"GET", "/stats", s.stats},
		{"GET", "/stats/timeseries", s.statsTimeseries},
		{"GET", "/indexer", s.indexer},
		{"GET", "/webhooks", s.listWebhooks},
		{"POST", "/webhooks", s.createWebhook},
		{"DELETE", "/webhooks/{id}", s.deleteWebhook},
		{"GET", "/webhooks/{id}/deliveries", s.webhookDeliveries},
		{"GET", "/notification-preferences/{address}", s.getNotificationPreferences},
		{"POST", "/notification-preferences", s.createNotificationPreferences},
		{"PUT", "/notification-preferences/{address}", s.updateNotificationPreferences},
		{"DELETE", "/notification-preferences/{address}", s.deleteNotificationPreferences},
	}
}

// legacyAPIRoutes mounts the API handlers at the deprecated unversioned
// /api/* prefix (an alias of /api/v1) and marks their responses deprecated.
func (s *Server) legacyAPIRoutes() []route {
	routes := s.apiRoutes()
	for i, r := range routes {
		r.pattern = "/api" + r.pattern
		r.handler = legacyDeprecationHeader(r.handler)
		routes[i] = r
	}
	return routes
}

// versionedRoutes mounts the API handler set under /api/<version>.
func (s *Server) versionedRoutes(version string) []route {
	routes := s.apiRoutes()
	for i, r := range routes {
		r.pattern = "/api/" + version + r.pattern
		routes[i] = r
	}
	return routes
}

// routes is the full route table: root routes, the deprecated unversioned
// alias, and every versioned handler set. The OpenAPI drift test enumerates
// this list against the spec.
func (s *Server) routes() []route {
	routes := s.rootRoutes()
	routes = append(routes, s.adminRoutes()...)
	routes = append(routes, s.legacyAPIRoutes()...)
	routes = append(routes, s.versionedRoutes(apiVersionV1)...)
	routes = append(routes, s.versionedRoutes(apiVersionV2)...)
	return routes
}

// routesMux builds the route table without the metrics wrapper, so tests can
// assert wiring without executing handlers against a nil store. The Prometheus
// scrape endpoint at /metrics is served alongside the API routes. All /api/*
// traffic goes through the version multiplexer, which delegates to the handler
// set for the requested API version.
func (s *Server) routesMux() *http.ServeMux {
	mux := http.NewServeMux()
	// "/{$}" matches the root path exactly, so unknown paths still 404
	// rather than falling through to this handler.
	mux.Handle("GET /metrics", metrics.Handler())
	for _, r := range s.rootRoutes() {
		mux.HandleFunc(r.method+" "+r.pattern, r.handler)
	}
	// Admin routes live at fixed, unversioned /api/admin/* paths and carry the
	// authentication + audit wrapper. They are registered as more specific
	// patterns than "/api/", so they take precedence over the version mux.
	for _, r := range s.adminRoutes() {
		mux.HandleFunc(r.method+" "+r.pattern, s.admin(r))
	}
	mux.Handle("/api/", s.newVersionMux())
	return mux
}

// index describes the service at the root path. This API is headless, so
// without it the root returns a bare "404 page not found", which reads as a
// broken deployment to anyone opening the URL directly.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"service":             "tuitio-backend",
		"description":         "Indexer and REST API for Tuitio, a milestone-gated tuition escrow on Stellar",
		"network":             "testnet",
		"api_versions":        []string{apiVersionV1, apiVersionV2},
		"default_api_version": apiVersionV1,
		"deprecation_policy":  "breaking changes ship under a new /api/vN prefix; the previous version stays unchanged for at least 90 days",
		"endpoints": []string{
			"GET /healthz",
			"GET /healthz/rpc",
			"GET /readyz",
			"GET /api/v1/institutions",
			"GET /api/v1/institutions/{address}",
			"GET /api/v1/institutions/{address}/stats",
			"GET /api/v1/institutions/{address}/grants?status=&limit=&cursor=",
			"GET /api/v1/institutions/{address}/reviews",
			"POST /api/v1/institutions/{address}/reviews",
			"POST /api/v1/reviews",
			"GET /api/v1/grants?sponsor=&institution=&status=&beneficiary=&token=&limit=&cursor=",
			"GET /api/v1/grants/due?as_of=&limit=",
			"GET /api/v1/grants/{id}",
			"GET /api/v1/grants/{id}/terms",
			"GET /api/v1/grants/{id}/terms/{index}",
			"GET /api/v1/grants/{id}/lifecycle",
			"GET /api/v1/grants/{id}/activity?limit=&cursor=",
			"GET /api/v1/search?q=&limit=",
			"GET /api/v1/activity?limit=&cursor=",
			"GET /api/v1/activity/stream",
			"GET /api/v1/subscriptions?address=",
			"POST /api/v1/subscriptions",
			"DELETE /api/v1/subscriptions/{id}",
			"GET /api/v1/subscriptions/stream?address=",
			"GET /api/v1/stats",
			"GET /api/v1/stats/timeseries?days=",
			"GET /api/v1/indexer",
			"POST /api/v1/admin/grants/import",
			"GET /api/v1/webhooks",
			"POST /api/v1/webhooks",
			"DELETE /api/v1/webhooks/{id}",
			"GET /api/v1/webhooks/{id}/deliveries",
			"GET /api/v1/notification-preferences/{address}",
			"POST /api/v1/notification-preferences",
			"PUT /api/v1/notification-preferences/{address}",
			"DELETE /api/v1/notification-preferences/{address}",
			"GET /api/v2/* (same routes, next breaking-change line)",
			"POST /api/admin/reconcile",
			"GET /api/admin/audit?limit=&cursor=",
			"POST /api/admin/reload",
			"GET /metrics",
			"GET /openapi.json",
		},
		"app":        "https://tuitio-frontend.vercel.app",
		"repository": "https://github.com/tetedu/tuitio-backend",
	})
}

// health is a pure liveness probe: it answers 200 whenever the process can
// serve HTTP and deliberately checks no dependency. A platform restarts an
// instance that fails liveness, and a restart cannot fix an unreachable
// database, so that condition is reported by /readyz instead.
func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// healthRPC reports whether the Soroban RPC endpoint is reachable, distinct
// from GET /healthz's database check. The two fail independently — an RPC
// outage leaves the database and read model fine, but the indexer cannot make
// progress — so folding this into /healthz would mask which dependency is
// actually down.
func (s *Server) healthRPC(w http.ResponseWriter, r *http.Request) {
	if s.rpc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not configured"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), rpcPingTimeout)
	defer cancel()
	if err := s.rpc.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unreachable", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ready is a readiness probe, distinct from the /healthz liveness probe. The
// process can be alive and the database reachable while the read model it
// serves is stale — the indexer loop wedged, or the service only just started
// and has not synced once. A platform health check pointed at /readyz will
// then hold traffic off, or mark the instance unhealthy, instead of serving
// confidently stale data. It reports ready only when the database is reachable
// and the indexer has polled within readyMaxStale and trails the chain tip by
// at most readyMaxLag ledgers.
func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not ready", "reason": "store not ready"})
		return
	}
	st, err := s.store.IndexerStatus(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not ready", "reason": "database unavailable"})
		return
	}
	body := map[string]any{"lag_ledgers": st.LagLedgers, "stale_seconds": st.StaleSeconds}
	if reason := readinessReason(st, s.readyMaxStale, s.readyMaxLag); reason != "" {
		body["status"] = "not ready"
		body["reason"] = reason
		writeJSON(w, http.StatusServiceUnavailable, body)
		return
	}
	body["status"] = "ready"
	writeJSON(w, http.StatusOK, body)
}

// readinessReason reports why the read model is not ready to serve fresh data,
// or "" when it is. The indexer must have synced at least once (so the data is
// not an empty just-booted state), polled within maxStale (so a wedged or dead
// indexer loop is caught instead of serving confidently stale data), and be
// within maxLag ledgers of the chain tip (so an indexer that polls happily but
// is still working through a backfill is not mistaken for a caught-up one).
func readinessReason(st store.IndexerStatus, maxStale time.Duration, maxLag int64) string {
	if st.UpdatedAt == nil {
		return "indexer has not synced yet"
	}
	if st.StaleSeconds != nil && *st.StaleSeconds > int64(maxStale.Seconds()) {
		return "indexer stale"
	}
	if maxLag > 0 && st.LagLedgers > maxLag {
		return "indexer lagging behind chain tip"
	}
	return ""
}

func (s *Server) institutions(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "limit", "cursor", "fields") {
		return
	}
	limit, cursor, ok := s.pageParams(w, r)
	if !ok {
		return
	}
	fields, err := parseFields(r.URL.Query().Get("fields"), jsonFieldNames(store.Institution{}))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if cursor != "" {
		if _, _, err := store.DecodeInstitutionCursor(cursor); err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	items, next, err := s.store.InstitutionsPage(r.Context(), cursor, limit)
	if err != nil {
		writeInternal(w, r, "list institutions", err)
		return
	}
	body := map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)}
	if fields != nil {
		body["items"] = projectFields(items, fields)
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) institution(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r) {
		return
	}
	one, err := s.store.Institution(r.Context(), r.PathValue("address"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "institution not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "get institution", err)
		return
	}
	writeJSON(w, http.StatusOK, one)
}

// institutionStats serves per-school grant and term totals aggregated in SQL,
// replacing the N+1 queries the institution page would otherwise run.
func (s *Server) institutionStats(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r) {
		return
	}
	st, err := s.store.InstitutionStats(r.Context(), r.PathValue("address"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "institution not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "institution stats", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// institutionGrants lists the grants directed at one institution. It is sugar
// over GET /api/grants?institution=<address> that first confirms the
// institution exists so an unknown address returns 404 rather than an empty
// page.
func (s *Server) institutionGrants(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "status", "limit", "cursor") {
		return
	}
	address := r.PathValue("address")
	if _, err := s.store.Institution(r.Context(), address); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "institution not found")
		return
	} else if err != nil {
		writeInternal(w, r, "institution grants", err)
		return
	}
	limit, cursor, ok := s.pageParams(w, r)
	if !ok {
		return
	}
	if cursor != "" {
		if _, err := store.DecodeGrantCursor(cursor); err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	items, next, err := s.store.GrantsPage(r.Context(), "", address, r.URL.Query().Get("status"), cursor, limit)
	if err != nil {
		writeInternal(w, r, "institution grants", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)})
}

type reviewRequest struct {
	Sponsor     string `json:"sponsor"`
	Institution string `json:"institution"`
	Rating      int    `json:"rating"`
	Text        string `json:"text"`
	Review      string `json:"review"`
}

func (s *Server) institutionReviews(w http.ResponseWriter, r *http.Request) {
	reviews, rating, err := s.store.InstitutionReviews(r.Context(), r.PathValue("address"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "institution not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "get institution reviews", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reviews": reviews, "rating": rating})
}

func (s *Server) submitInstitutionReview(w http.ResponseWriter, r *http.Request) {
	var req reviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Institution = r.PathValue("address")
	s.submitReviewRequest(w, r, req)
}

func (s *Server) submitReview(w http.ResponseWriter, r *http.Request) {
	var req reviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	s.submitReviewRequest(w, r, req)
}

func (s *Server) submitReviewRequest(w http.ResponseWriter, r *http.Request, req reviewRequest) {
	if req.Text == "" {
		req.Text = req.Review
	}
	if req.Sponsor == "" || req.Institution == "" {
		writeError(w, http.StatusBadRequest, "sponsor and institution are required")
		return
	}
	review, err := s.store.SubmitReview(r.Context(), req.Institution, req.Sponsor, req.Rating, req.Text)
	if errors.Is(err, store.ErrNoCompletedGrant) {
		writeError(w, http.StatusForbidden, "sponsor has no completed grant for institution")
		return
	}
	if errors.Is(err, store.ErrReviewExists) {
		writeError(w, http.StatusConflict, "review already exists")
		return
	}
	if err != nil {
		writeInternal(w, r, "submit review", err)
		return
	}
	writeJSON(w, http.StatusCreated, review)
}

func (s *Server) grants(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "sponsor", "institution", "status", "beneficiary", "token", "limit", "cursor", "fields") {
		return
	}
	limit, cursor, ok := s.pageParams(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	fields, err := parseFields(q.Get("fields"), jsonFieldNames(store.Grant{}))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if cursor != "" {
		if _, err := store.DecodeGrantCursor(cursor); err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	filter := store.GrantFilter{
		Sponsor:     q.Get("sponsor"),
		Institution: q.Get("institution"),
		Status:      q.Get("status"),
		Beneficiary: q.Get("beneficiary"),
		Token:       q.Get("token"),
	}
	items, next, err := s.store.GrantsPageFiltered(r.Context(), filter, cursor, limit)
	if err != nil {
		writeInternal(w, r, "list grants", err)
		return
	}
	body := map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)}
	if fields != nil {
		body["items"] = projectFields(items, fields)
	}
	writeJSON(w, http.StatusOK, body)
}

// search matches an address prefix against institution addresses and against
// the sponsor, beneficiary and institution addresses of grants, so a UI search
// box can resolve any known account with one request.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("q")))
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required")
		return
	}
	if !isAddressPrefix(q) {
		writeError(w, http.StatusBadRequest, "q must contain only letters and digits")
		return
	}
	limit, err := store.ParsePageLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "limit must be an integer between 1 and 200")
		return
	}
	res, err := s.store.SearchAddresses(r.Context(), q, limit)
	if err != nil {
		writeInternal(w, r, "search addresses", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// isAddressPrefix reports whether q is made only of letters and digits, the
// character set of a Stellar address. This keeps SQL LIKE wildcards out of the
// prefix and returns a clear 400 for junk input.
func isAddressPrefix(q string) bool {
	for _, c := range q {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// dueTerms serves the settlement queue: the terms releasable as of now (or a
// caller-supplied ?as_of= unix timestamp, which lets an operator preview what
// will be due later). The response echoes the as_of it evaluated so a client
// knows the time basis of the list. This reads the indexed model only; the
// authoritative check still happens on-chain when sweep runs.
func (s *Server) dueTerms(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "as_of", "limit", "fields") {
		return
	}
	now := time.Now().Unix()
	if raw := r.URL.Query().Get("as_of"); raw != "" {
		ts, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || ts < 0 {
			writeError(w, http.StatusBadRequest, "as_of must be a non-negative unix timestamp")
			return
		}
		now = ts
	}
	limit, err := store.ParsePageLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "limit must be an integer between 1 and 200")
		return
	}
	fields, err := parseFields(r.URL.Query().Get("fields"), jsonFieldNames(store.DueTerm{}))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := s.store.DueTerms(r.Context(), now, limit)
	if err != nil {
		writeInternal(w, r, "due terms", err)
		return
	}
	body := map[string]any{"items": items, "as_of": now}
	if fields != nil {
		body["items"] = projectFields(items, fields)
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) grant(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r) {
		return
	}
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	one, err := s.store.Grant(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "grant not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "get grant", err)
		return
	}
	writeJSON(w, http.StatusOK, one)
}

func (s *Server) terms(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "fields") {
		return
	}
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	fields, err := parseFields(r.URL.Query().Get("fields"), jsonFieldNames(store.Term{}))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.store.Grant(r.Context(), id); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "grant not found")
		return
	}
	list, err := s.store.Terms(r.Context(), id)
	if err != nil {
		writeInternal(w, r, "list terms", err)
		return
	}
	if fields != nil {
		writeJSON(w, http.StatusOK, projectFields(list, fields))
		return
	}
	writeJSON(w, http.StatusOK, list)
}

type grantImportInput struct {
	GrantID     *int64  `json:"grant_id"`
	Sponsor     *string `json:"sponsor"`
	Beneficiary *string `json:"beneficiary"`
	Institution *string `json:"institution"`
	Token       *string `json:"token"`
	TermAmount  *int64  `json:"term_amount"`
	TermsTotal  *int    `json:"terms_total"`
	NextTerm    *int    `json:"next_term"`
	Status      *string `json:"status"`
	CreatedAt   *int64  `json:"created_at"`
}

type grantImportResult struct {
	Index   int    `json:"index"`
	GrantID *int64 `json:"grant_id,omitempty"`
	Status  string `json:"status"`
	Error   string `json:"error,omitempty"`
}

type grantImportResponse struct {
	Total     int                 `json:"total"`
	Succeeded int                 `json:"succeeded"`
	Failed    int                 `json:"failed"`
	Results   []grantImportResult `json:"results"`
}

func (s *Server) importGrants(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.grantReader == nil {
		writeError(w, http.StatusServiceUnavailable, "grant import dependencies not configured")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input []grantImportInput
	if err := decoder.Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, "body must be a JSON array of grant records")
		return
	}
	if input == nil {
		writeError(w, http.StatusBadRequest, "body must be a JSON array of grant records")
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeError(w, http.StatusBadRequest, "body must contain exactly one JSON array")
		return
	}

	response := grantImportResponse{Total: len(input), Results: make([]grantImportResult, 0, len(input))}
	validated := make([]store.Grant, 0, len(input))
	for i, record := range input {
		result, grant, err := s.validateImportedGrant(r.Context(), i, record)
		if err != nil {
			result.Status = "failure"
			result.Error = err.Error()
			response.Failed++
		} else {
			result.Status = "success"
			validated = append(validated, grant)
			response.Succeeded++
		}
		response.Results = append(response.Results, result)
	}
	if len(validated) > 0 {
		if err := s.store.ImportGrants(r.Context(), validated); err != nil {
			writeInternal(w, r, "import grants", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) validateImportedGrant(ctx context.Context, index int, record grantImportInput) (grantImportResult, store.Grant, error) {
	result := grantImportResult{Index: index, GrantID: record.GrantID}
	if record.GrantID == nil || record.Sponsor == nil || record.Beneficiary == nil ||
		record.Institution == nil || record.Token == nil || record.TermAmount == nil ||
		record.TermsTotal == nil || record.NextTerm == nil || record.Status == nil || record.CreatedAt == nil {
		return result, store.Grant{}, errors.New("all grant fields are required")
	}
	if *record.GrantID < 0 {
		return result, store.Grant{}, errors.New("grant_id must be non-negative")
	}

	onChain, err := s.grantReader.Grant(ctx, uint64(*record.GrantID))
	if errors.Is(err, chain.ErrNotFound) {
		return result, store.Grant{}, errors.New("grant not found in contract state")
	}
	if err != nil {
		slog.Default().WarnContext(ctx, "grant import contract validation failed", "grant_id", *record.GrantID, "error", err)
		return result, store.Grant{}, errors.New("failed to read grant from contract state")
	}
	const maxDatabaseInt = uint32(1<<31 - 1)
	if onChain.Status > chain.GrantCancelled ||
		onChain.CreatedAt > uint64(^uint64(0)>>1) ||
		onChain.TermsTotal > maxDatabaseInt ||
		onChain.NextTerm > maxDatabaseInt {
		return result, store.Grant{}, errors.New("contract state contains unsupported grant values")
	}

	grant := store.Grant{
		GrantID:     *record.GrantID,
		Sponsor:     *record.Sponsor,
		Beneficiary: *record.Beneficiary,
		Institution: *record.Institution,
		Token:       *record.Token,
		TermAmount:  *record.TermAmount,
		TermsTotal:  *record.TermsTotal,
		NextTerm:    *record.NextTerm,
		Status:      *record.Status,
		CreatedAt:   *record.CreatedAt,
	}
	var mismatches []string
	if grant.Sponsor != onChain.Sponsor {
		mismatches = append(mismatches, "sponsor")
	}
	if grant.Beneficiary != onChain.Beneficiary {
		mismatches = append(mismatches, "beneficiary")
	}
	if grant.Institution != onChain.Institution {
		mismatches = append(mismatches, "institution")
	}
	if grant.Token != onChain.Token {
		mismatches = append(mismatches, "token")
	}
	if grant.TermAmount != onChain.TermAmount {
		mismatches = append(mismatches, "term_amount")
	}
	if grant.TermsTotal != int(onChain.TermsTotal) {
		mismatches = append(mismatches, "terms_total")
	}
	if grant.NextTerm != int(onChain.NextTerm) {
		mismatches = append(mismatches, "next_term")
	}
	if grant.Status != chain.GrantStatusName(onChain.Status) {
		mismatches = append(mismatches, "status")
	}
	if grant.CreatedAt != int64(onChain.CreatedAt) {
		mismatches = append(mismatches, "created_at")
	}
	if len(mismatches) > 0 {
		return result, store.Grant{}, fmt.Errorf("grant fields do not match contract state: %s", strings.Join(mismatches, ", "))
	}
	return result, grant, nil
}

func (s *Server) term(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		writeError(w, http.StatusBadRequest, "term index must be a non-negative integer")
		return
	}
	detail, err := s.store.TermDetail(r.Context(), id, index)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "term not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "get term", err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// grantActivity serves the audit events of a single grant, so the grant detail
// page gets its own history without client-side filtering of /api/activity.
func (s *Server) grantActivity(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	if _, err := s.store.Grant(r.Context(), id); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "grant not found")
		return
	} else if err != nil {
		writeInternal(w, r, "get grant for activity", err)
		return
	}
	limit, cursor, ok := s.pageParams(w, r)
	if !ok {
		return
	}
	if cursor != "" {
		if _, _, err := store.DecodeActivityCursor(cursor); err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	items, next, err := s.store.GrantActivityPage(r.Context(), id, cursor, limit)
	if err != nil {
		writeInternal(w, r, "list grant activity", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)})
}

func (s *Server) grantLifecycle(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	if _, err := s.store.Grant(r.Context(), id); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "grant not found")
		return
	} else if err != nil {
		writeInternal(w, r, "get grant for lifecycle", err)
		return
	}
	events, err := s.store.GrantActivity(r.Context(), id)
	if err != nil {
		writeInternal(w, r, "grant lifecycle", err)
		return
	}
	transitions, err := buildGrantLifecycle(events)
	if err != nil {
		writeInternal(w, r, "build grant lifecycle", err)
		return
	}
	writeJSON(w, http.StatusOK, grantLifecycleResponse{GrantID: id, Transitions: transitions})
}

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "limit", "cursor", "fields") {
		return
	}
	limit, cursor, ok := s.pageParams(w, r)
	if !ok {
		return
	}
	fields, err := parseFields(r.URL.Query().Get("fields"), jsonFieldNames(store.Activity{}))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if cursor != "" {
		if _, _, err := store.DecodeActivityCursor(cursor); err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	items, next, err := s.store.ActivityPage(r.Context(), cursor, limit)
	if err != nil {
		writeInternal(w, r, "list activity", err)
		return
	}
	for _, item := range items {
		logActivityCorrelation(r.Context(), "activity event served",
			item.Ledger, item.TxHash, item.Contract, item.Event)
	}
	body := map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)}
	if fields != nil {
		body["items"] = projectFields(items, fields)
	}
	writeJSON(w, http.StatusOK, body)
}

// activityStream streams indexed activity as Server-Sent Events. Each event
// carries the same shape as the rows returned by GET /api/activity, so a client
// can fall back to polling the identical contract. The connection closes when
// the client disconnects or the server shuts down.
func (s *Server) activityStream(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r) {
		return
	}
	if s.broker == nil {
		writeError(w, http.StatusServiceUnavailable, "live activity stream is disabled")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil &&
		!errors.Is(err, http.ErrNotSupported) {
		writeInternal(w, r, "disable stream write deadline", err)
		return
	}
	ch, cancel := s.broker.Subscribe()
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Opening comment proves the stream is live to proxies that buffer the
	// first bytes; it is not a data frame a client should parse. A failed write
	// means the client is already gone, so there is nothing left to stream.
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			// Write the whole SSE frame in one call so a failed write is caught:
			// a broken connection should end the stream and release the broker
			// subscription now, not spin until the request context cancels.
			frame := append([]byte("data: "), data...)
			frame = append(frame, '\n', '\n')
			if _, err := w.Write(frame); err != nil {
				return
			}
			logActivityCorrelation(ctx, "activity event streamed",
				ev.Ledger, ev.TxHash, ev.Contract, ev.Event)
			flusher.Flush()
		}
	}
}

func logActivityCorrelation(ctx context.Context, msg string, ledger int64, txHash, contract, event string) {
	slog.Default().DebugContext(ctx, msg,
		"ledger", ledger,
		"tx_hash", txHash,
		"contract", contract,
		"event", event,
	)
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r) {
		return
	}
	st, err := s.store.CachedStats(r.Context(), s.statsCacheTTL)
	if err != nil {
		writeInternal(w, r, "stats", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// statsTimeseries returns per-day counts of released, disputed and refunded
// term events for the last ?days= days (default 30, capped at 365), so the
// frontend can chart protocol activity over time. The series is contiguous and
// oldest-first, with zeros for days that had no event.
func (s *Server) statsTimeseries(w http.ResponseWriter, r *http.Request) {
	days, err := store.ParseTimeseriesDays(r.URL.Query().Get("days"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "days must be an integer between 1 and 365")
		return
	}
	series, err := s.store.StatsTimeseries(r.Context(), days)
	if err != nil {
		writeInternal(w, r, "stats timeseries", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "series": series})
}

// indexer reports how far the event indexer has read and whether it ever had
// to skip history, so a frozen or incomplete read model is visible instead of
// silently serving stale data.
func (s *Server) indexer(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r) {
		return
	}
	st, err := s.store.IndexerStatus(r.Context())
	if err != nil {
		writeInternal(w, r, "indexer status", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// ----- helpers ---------------------------------------------------------------

// pageParams reads ?limit= and ?cursor=, validating the limit. An invalid
// limit is a client error and short-circuits the handler before it touches the
// store; the cursor itself is validated later by the store's decoder, which is
// what lets a malformed cursor return 400 without a database round-trip.
func (s *Server) pageParams(w http.ResponseWriter, r *http.Request) (limit int, cursor string, ok bool) {
	limit, err := store.ParsePageLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "limit must be an integer between 1 and 200")
		return 0, "", false
	}
	return limit, r.URL.Query().Get("cursor"), true
}

// allowQueryParams rejects any query parameter not named in allowed, writing a
// 400 and returning false if it finds one. A typo'd filter (?institutons= for
// ?institution=) is otherwise silently ignored by url.Values.Get and the
// caller gets an unfiltered page back with no indication anything was wrong;
// this makes that fail loudly instead.
func allowQueryParams(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	allow := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		allow[a] = true
	}
	for key := range r.URL.Query() {
		if !allow[key] {
			writeError(w, http.StatusBadRequest, "unknown query parameter: "+key)
			return false
		}
	}
	return true
}

// nextPageURL builds the absolute URL a client can follow to fetch the next
// page, so it does not need to reconstruct the request's other query
// parameters (sponsor, institution, status, limit, ...) around the opaque
// cursor itself. It returns "" when there is no next page. The scheme is
// inferred from the request: https when TLS terminated here, or when a
// reverse proxy recorded it in X-Forwarded-Proto (Render and most platforms
// terminate TLS in front of the service).
func nextPageURL(r *http.Request, nextCursor string) string {
	if nextCursor == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	}
	q := r.URL.Query()
	q.Set("cursor", nextCursor)
	u := *r.URL
	u.Scheme = scheme
	u.Host = r.Host
	u.RawQuery = q.Encode()
	return u.String()
}

func parseID(w http.ResponseWriter, raw string) (int64, bool) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 {
		writeError(w, http.StatusBadRequest, "grant id must be a non-negative integer")
		return 0, false
	}
	return id, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v == nil {
		v = struct{}{}
	}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Default().Error("write response", "error", err)
	}
}

// problem is an RFC 7807 problem details body. error is kept as an extension
// member so older clients that read {"error": ...} keep working.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
	Error  string `json:"error"`
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(problem{
		Type:   "about:blank",
		Title:  http.StatusText(code),
		Status: code,
		Detail: msg,
		Error:  msg,
	}); err != nil {
		slog.Default().Error("write error response", "error", err)
	}
}

// writeProblem returns an RFC 9457 problem-details body. Authentication
// failures use it so a client gets one predictable shape (type, title, status,
// detail) instead of guessing at the API's error envelope.
func writeProblem(w http.ResponseWriter, code int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(code)
	title := http.StatusText(code)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"type":   "about:blank",
		"title":  title,
		"status": code,
		"detail": detail,
	}); err != nil {
		slog.Default().Error("write problem response", "error", err)
	}
}

func writeInternal(w http.ResponseWriter, r *http.Request, op string, err error) {
	slog.Default().ErrorContext(r.Context(), op, "error", err)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		writeError(w, http.StatusGatewayTimeout, "request timed out")
		return
	}
	writeError(w, http.StatusInternalServerError, "internal error")
}
