// Package metrics exposes Prometheus instrumentation for the Tuitio backend.
//
// A dedicated registry is used (rather than the process-wide default) so the
// collectors can be exercised by unit tests without colliding with the global
// default registry or triggering duplicate-registration panics.
package metrics

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/tetedu/tuitio-backend/internal/httpx"
)

// Registry holds Tuitio's collectors. It is intentionally not the global
// default registry so tests can scrape it in isolation.
var Registry = prometheus.NewRegistry()

var (
	lastSuccessfulPollMu sync.Mutex
	lastSuccessfulPoll   time.Time

	indexerCursorLedger = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_indexer_cursor_ledger",
		Help: "Ledger the indexer has read up to.",
	})
	indexerChainTip = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_indexer_chain_tip",
		Help: "Latest ledger reported by the chain (network tip).",
	})
	indexerChainTipLedger = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_indexer_chain_tip_ledger",
		Help: "Latest ledger reported by the chain (network tip).",
	})
	indexerLag = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_indexer_lag_ledgers",
		Help: "How many ledgers the indexer is behind the network tip.",
	})
	indexerLastProgress = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_indexer_last_progress_unix_seconds",
		Help: "Unix time of the indexer's last recorded progress, or 0 if never.",
	})
	indexerLastSuccessfulPollUnix = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_indexer_last_successful_poll_unix_seconds",
		Help: "Unix time of the indexer's last successful poll, or 0 if never.",
	})
	indexerSecondsSinceLastSuccessfulPoll = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "tuitio_indexer_seconds_since_last_successful_poll",
		Help: "Seconds elapsed since the indexer's last successful poll.",
	}, func() float64 {
		lastSuccessfulPollMu.Lock()
		defer lastSuccessfulPollMu.Unlock()
		if lastSuccessfulPoll.IsZero() {
			return 0
		}
		return time.Since(lastSuccessfulPoll).Seconds()
	})

	httpInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_http_requests_in_flight",
		Help: "Number of API requests currently being handled.",
	})
	httpRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tuitio_http_requests_total",
		Help: "Total number of API requests handled, labelled by method and status code.",
	}, []string{"method", "code"})
	httpRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tuitio_http_request_duration_seconds",
		Help:    "API request latency in seconds, labelled by route pattern.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1},
	}, []string{"route"})

	indexerDecodeFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tuitio_indexer_decode_failures_total",
		Help: "Total number of contract events that failed to decode and were written to the dead-letter table.",
	})

	eventsAppliedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tuitio_indexer_events_applied_total",
		Help: "Events applied by type.",
	}, []string{"type"})
	eventsAppliedByType = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tuitio_events_applied_total",
		Help: "Events applied by type.",
	}, []string{"type"})

	rpcErrorsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tuitio_rpc_errors_total",
		Help: "Total RPC errors encountered by the indexer.",
	})
	indexerRpcErrorsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tuitio_indexer_rpc_errors_total",
		Help: "Total RPC errors encountered by the indexer.",
	})

	retentionGapsRecoveredTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tuitio_retention_gaps_recovered_total",
		Help: "Retention gaps recovered by the indexer.",
	})
	indexerRetentionGapsRecoveredTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tuitio_indexer_retention_gaps_recovered_total",
		Help: "Retention gaps recovered by the indexer.",
	})
	retentionGapsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tuitio_retention_gaps_total",
		Help: "Retention gaps recovered by the indexer.",
	})
	dbPoolAcquired = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_db_pool_acquired_connections",
		Help: "Number of database connections currently acquired from the pool.",
	})
	dbPoolMax = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tuitio_db_pool_max_connections",
		Help: "Maximum number of database connections available in the pool.",
	})
	tlsPinMismatches = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tuitio_stellar_rpc_tls_pin_mismatches_total",
		Help: "Total number of Stellar RPC TLS certificate pin mismatches.",
	})
)

func init() {
	Registry.MustRegister(
		indexerCursorLedger,
		indexerChainTip,
		indexerChainTipLedger,
		indexerLag,
		indexerLastProgress,
		indexerLastSuccessfulPollUnix,
		indexerSecondsSinceLastSuccessfulPoll,
		httpInFlight,
		httpRequestsTotal,
		httpRequestDuration,
		indexerDecodeFailures,
		eventsAppliedTotal,
		eventsAppliedByType,
		rpcErrorsTotal,
		indexerRpcErrorsTotal,
		retentionGapsRecoveredTotal,
		indexerRetentionGapsRecoveredTotal,
		retentionGapsTotal,
		dbPoolAcquired,
		dbPoolMax,
		tlsPinMismatches,
		// Go runtime and process collectors: goroutine count, GC pause/heap
		// stats, and process CPU/memory/fd usage. Without these a goroutine
		// leak or GC pressure building up in production is invisible until it
		// causes an outage; with them it shows up on the same /metrics scrape
		// as the app's own gauges.
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
}

// IncDecodeFailure records one event that failed to decode. Call this
// alongside persisting the event to the dead-letter table, so a spike here
// always has a corresponding row to inspect.
func IncDecodeFailure() {
	indexerDecodeFailures.Inc()
}

// RecordTLSPinMismatch increments the alertable Stellar RPC pin mismatch
// counter used by Prometheus alerting rules.
func RecordTLSPinMismatch() {
	tlsPinMismatches.Inc()
}

// RecordDatabasePoolStats records the number of acquired and maximum pool
// connections so sustained pool saturation can be alerted on.
func RecordDatabasePoolStats(acquired, maximum int32) {
	dbPoolAcquired.Set(float64(acquired))
	dbPoolMax.Set(float64(maximum))
}

// SetIndexerLag records how far the indexer is behind. A negative lag (the
// cursor has caught up with or passed the tip) is clamped to zero.
func SetIndexerLag(ledgersBehind int64) {
	if ledgersBehind < 0 {
		ledgersBehind = 0
	}
	indexerLag.Set(float64(ledgersBehind))
}

// SetIndexerCursor records the cursor ledger.
func SetIndexerCursor(cursor int64) {
	indexerCursorLedger.Set(float64(cursor))
}

// SetChainTip records the chain tip ledger.
func SetChainTip(tip int64) {
	indexerChainTip.Set(float64(tip))
	indexerChainTipLedger.Set(float64(tip))
}

// RecordIndexerProgress updates the indexer lag and last-progress timestamp.
func RecordIndexerProgress(cursor, latest int64) {
	SetIndexerLag(latest - cursor)
	SetIndexerCursor(cursor)
	SetChainTip(latest)
	indexerLastProgress.Set(float64(time.Now().Unix()))
	lastSuccessfulPollMu.Lock()
	lastSuccessfulPoll = time.Now()
	lastSuccessfulPollMu.Unlock()
	indexerLastSuccessfulPollUnix.Set(float64(time.Now().Unix()))
}

// RecordSuccessfulPoll marks a successful poll now.
func RecordSuccessfulPoll() {
	lastSuccessfulPollMu.Lock()
	lastSuccessfulPoll = time.Now()
	lastSuccessfulPollMu.Unlock()
	indexerLastSuccessfulPollUnix.Set(float64(time.Now().Unix()))
}

// RecordEventApplied increments the events-applied counter for eventType.
func RecordEventApplied(eventType string) {
	eventsAppliedTotal.WithLabelValues(eventType).Inc()
	eventsAppliedByType.WithLabelValues(eventType).Inc()
}

// IncEventApplied is an alias.
func IncEventApplied(eventType string) { RecordEventApplied(eventType) }

// RecordEventsApplied is an alias.
func RecordEventsApplied(eventType string, n int) {
	for i := 0; i < n; i++ {
		RecordEventApplied(eventType)
	}
}

// RecordRPCError increments the RPC error counter.
func RecordRPCError() {
	rpcErrorsTotal.Inc()
	indexerRpcErrorsTotal.Inc()
}

// IncRPCError is an alias.
func IncRPCError() { RecordRPCError() }

// RecordRetentionGapRecovered increments the retention-gap counter.
func RecordRetentionGapRecovered() {
	retentionGapsRecoveredTotal.Inc()
	indexerRetentionGapsRecoveredTotal.Inc()
	retentionGapsTotal.Inc()
}

// RecordRetentionGap is an alias.
func RecordRetentionGap() { RecordRetentionGapRecovered() }

// RecordRetentionGapsRecovered increments n times.
func RecordRetentionGapsRecovered(n int) {
	for i := 0; i < n; i++ {
		RecordRetentionGapRecovered()
	}
}

// Handler returns the Prometheus scrape endpoint handler bound to Registry.
func Handler() http.Handler {
	return promhttp.HandlerFor(Registry, promhttp.HandlerOpts{})
}

// MetricsMiddleware records latency, in-flight count, and totals for every
// request handled by the wrapped handler. The /metrics scrape endpoint is
// passed through untouched so it never measures itself.
func MetricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		httpInFlight.Inc()
		defer httpInFlight.Dec()

		start := time.Now()
		sw := httpx.New(w)
		next.ServeHTTP(sw, r)
		elapsed := time.Since(start).Seconds()

		code := strconv.Itoa(sw.Status())
		httpRequestsTotal.WithLabelValues(r.Method, code).Inc()

		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		httpRequestDuration.WithLabelValues(route).Observe(elapsed)
	})
}
