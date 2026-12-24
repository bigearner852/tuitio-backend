// Package api serves the Tuitio REST API from the indexed read model.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/tetedu/tuitio-backend/internal/activity"
	"github.com/tetedu/tuitio-backend/internal/metrics"
	"github.com/tetedu/tuitio-backend/internal/store"
)

// defaultReadyMaxStale is how long the indexer may go without advancing before
// the readiness probe reports not-ready. It is deliberately well above the
// default 10s poll so one slow RPC round-trip cannot flap readiness.
const defaultReadyMaxStale = 120 * time.Second

// defaultStatsCacheTTL bounds how often GET /api/stats runs its aggregate
// query. The frontend polls it on the same cadence as every other dashboard
// endpoint; without a cache each poll re-scans institutions, grants and terms
// even though the underlying totals rarely change within a few seconds.
const defaultStatsCacheTTL = 2 * time.Second

type Server struct {
	store         *store.Store
	broker        *activity.Broker
	readyMaxStale time.Duration
	statsCacheTTL time.Duration
}

func New(st *store.Store) *Server {
	return &Server{store: st, readyMaxStale: defaultReadyMaxStale, statsCacheTTL: defaultStatsCacheTTL}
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

// SetActivityBroker attaches the live-activity broker that powers the SSE
// stream at GET /api/activity/stream. Without it the endpoint reports 503.
func (s *Server) SetActivityBroker(b *activity.Broker) *Server {
	s.broker = b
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

func (s *Server) routes() []route {
	return []route{
		{"GET", "/{$}", s.index},
		{"GET", "/healthz", s.health},
		{"GET", "/readyz", s.ready},
		{"GET", "/api/institutions", s.institutions},
		{"GET", "/api/institutions/{address}", s.institution},
		{"GET", "/api/institutions/{address}/stats", s.institutionStats},
		{"GET", "/api/institutions/{address}/grants", s.institutionGrants},
		{"GET", "/api/grants", s.grants},
		{"GET", "/api/grants/due", s.dueTerms},
		{"GET", "/api/grants/{id}", s.grant},
		{"GET", "/api/grants/{id}/terms", s.terms},
		{"GET", "/api/grants/{id}/terms/{index}", s.term},
		{"GET", "/api/activity", s.activity},
		{"GET", "/api/activity/stream", s.activityStream},
		{"GET", "/api/subscriptions", s.subscriptions},
		{"POST", "/api/subscriptions", s.createSubscription},
		{"GET", "/api/subscriptions/stream", s.subscriptionStream},
		{"DELETE", "/api/subscriptions/{id}", s.unsubscribe},
		{"GET", "/api/stats", s.stats},
		{"GET", "/api/indexer", s.indexer},
		{"GET", "/openapi.json", s.openapi},
	}
}

// routesMux builds the route table without the metrics wrapper, so tests can
// assert wiring without executing handlers against a nil store. The Prometheus
// scrape endpoint at /metrics is served alongside the API routes.
func (s *Server) routesMux() *http.ServeMux {
	mux := http.NewServeMux()
	// "/{$}" matches the root path exactly, so unknown paths still 404
	// rather than falling through to this handler.
	mux.Handle("GET /metrics", metrics.Handler())
	for _, r := range s.routes() {
		mux.HandleFunc(r.method+" "+r.pattern, r.handler)
	}
	return mux
}

// Routes returns the instrumented API route table. Every request is timed and
// the Prometheus scrape endpoint at /metrics is served alongside the API.
func (s *Server) Routes() http.Handler {
	return metrics.MetricsMiddleware(s.routesMux())
}

// index describes the service at the root path. This API is headless, so
// without it the root returns a bare "404 page not found", which reads as a
// broken deployment to anyone opening the URL directly.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"service":     "tuitio-backend",
		"description": "Indexer and REST API for Tuitio, a milestone-gated tuition escrow on Stellar",
		"network":     "testnet",
		"endpoints": []string{
			"GET /healthz",
			"GET /readyz",
			"GET /api/institutions",
			"GET /api/institutions/{address}",
			"GET /api/institutions/{address}/stats",
			"GET /api/institutions/{address}/grants?status=&limit=&cursor=",
			"GET /api/grants?sponsor=&institution=&status=&limit=&cursor=",
			"GET /api/grants/due?as_of=&limit=",
			"GET /api/grants/{id}",
			"GET /api/grants/{id}/terms",
			"GET /api/grants/{id}/terms/{index}",
			"GET /api/activity?limit=&cursor=",
			"GET /api/activity/stream",
			"GET /api/subscriptions?address=",
			"POST /api/subscriptions",
			"DELETE /api/subscriptions/{id}",
			"GET /api/subscriptions/stream?address=",
			"GET /api/stats",
			"GET /api/indexer",
			"GET /metrics",
			"GET /openapi.json",
		},
		"app":        "https://tuitio-frontend.vercel.app",
		"repository": "https://github.com/tetedu/tuitio-backend",
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store not ready")
		return
	}
	if _, err := s.store.Stats(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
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
// and the indexer has advanced within readyMaxStale.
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
	if reason := readinessReason(st, s.readyMaxStale); reason != "" {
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
// not an empty just-booted state) and advanced within maxStale (so a wedged or
// dead indexer loop is caught instead of serving confidently stale data).
func readinessReason(st store.IndexerStatus, maxStale time.Duration) string {
	if st.UpdatedAt == nil {
		return "indexer has not synced yet"
	}
	if st.StaleSeconds != nil && *st.StaleSeconds > int64(maxStale.Seconds()) {
		return "indexer stale"
	}
	return ""
}

func (s *Server) institutions(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "limit", "cursor") {
		return
	}
	limit, cursor, ok := s.pageParams(w, r)
	if !ok {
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
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)})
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

// institutionGrants is the resource-shaped form of
// GET /api/grants?institution={address}: clients that already hold an
// institution address get its grants without assembling a query filter. It
// returns the same {items, next_cursor, next_url} envelope as every other list
// endpoint, honours ?status= the same way, and 404s for an address that is not
// a known institution rather than returning an empty list that looks like a
// school with no grants.
func (s *Server) institutionGrants(w http.ResponseWriter, r *http.Request) {
	address := r.PathValue("address")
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
	if _, err := s.store.Institution(r.Context(), address); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "institution not found")
			return
		}
		writeInternal(w, r, "get institution", err)
		return
	}
	items, next, err := s.store.GrantsPage(r.Context(), "", address, r.URL.Query().Get("status"), cursor, limit)
	if err != nil {
		writeInternal(w, r, "list institution grants", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)})
}

func (s *Server) grants(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "sponsor", "institution", "status", "limit", "cursor") {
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
	q := r.URL.Query()
	items, next, err := s.store.GrantsPage(r.Context(), q.Get("sponsor"), q.Get("institution"), q.Get("status"), cursor, limit)
	if err != nil {
		writeInternal(w, r, "list grants", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)})
}

// dueTerms serves the settlement queue: the terms releasable as of now (or a
// caller-supplied ?as_of= unix timestamp, which lets an operator preview what
// will be due later). The response echoes the as_of it evaluated so a client
// knows the time basis of the list. This reads the indexed model only; the
// authoritative check still happens on-chain when sweep runs.
func (s *Server) dueTerms(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "as_of", "limit") {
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
	items, err := s.store.DueTerms(r.Context(), now, limit)
	if err != nil {
		writeInternal(w, r, "due terms", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "as_of": now})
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
	if !allowQueryParams(w, r) {
		return
	}
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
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
	writeJSON(w, http.StatusOK, list)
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

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	if !allowQueryParams(w, r, "limit", "cursor") {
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
	items, next, err := s.store.ActivityPage(r.Context(), cursor, limit)
	if err != nil {
		writeInternal(w, r, "list activity", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "next_url": nextPageURL(r, next)})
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
			flusher.Flush()
		}
	}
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

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeInternal(w http.ResponseWriter, r *http.Request, op string, err error) {
	slog.Default().ErrorContext(r.Context(), op, "error", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}
