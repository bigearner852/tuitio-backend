package canary

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config controls traffic splitting and automatic canary rollback.
type Config struct {
	StableURL          string
	CanaryURL          string
	TrafficPercent     int
	ErrorWindow        time.Duration
	MinRequests        uint64
	ErrorRateTolerance float64
}

// Proxy routes requests to stable or canary and permanently disables canary
// traffic for this process when its rolling 5xx rate breaches the baseline.
type Proxy struct {
	mux                *http.ServeMux
	stable             *httputil.ReverseProxy
	canary             *httputil.ReverseProxy
	trafficPercent     int
	minRequests        uint64
	errorRateTolerance float64
	stableWindow       rollingWindow
	canaryWindow       rollingWindow
	mu                 sync.Mutex
	rolledBack         bool
	sequence           atomic.Uint64
}

// Status is a snapshot of the proxy's rollout and error-rate state.
type Status struct {
	State              string  `json:"state"`
	TrafficPercent     int     `json:"traffic_percent"`
	ErrorRateTolerance float64 `json:"error_rate_tolerance"`
	StableRequests     uint64  `json:"stable_requests"`
	StableErrorRate    float64 `json:"stable_error_rate"`
	CanaryRequests     uint64  `json:"canary_requests"`
	CanaryErrorRate    float64 `json:"canary_error_rate"`
}

func New(cfg Config) (*Proxy, error) {
	stableURL, err := parseUpstream("stable", cfg.StableURL, false)
	if err != nil {
		return nil, err
	}
	canaryURL, err := parseUpstream("canary", cfg.CanaryURL, true)
	if err != nil {
		return nil, err
	}
	if cfg.TrafficPercent < 0 || cfg.TrafficPercent > 100 {
		return nil, errors.New("canary traffic percent must be between 0 and 100")
	}
	if cfg.ErrorWindow < time.Second || cfg.ErrorWindow > time.Hour || cfg.ErrorWindow%time.Second != 0 {
		return nil, errors.New("canary error window must be a whole number of seconds between 1s and 1h")
	}
	if cfg.MinRequests == 0 {
		return nil, errors.New("canary minimum requests must be greater than zero")
	}
	if math.IsNaN(cfg.ErrorRateTolerance) || math.IsInf(cfg.ErrorRateTolerance, 0) ||
		cfg.ErrorRateTolerance < 0 || cfg.ErrorRateTolerance > 1 {
		return nil, errors.New("canary error-rate tolerance must be between 0 and 1")
	}

	windowSeconds := int(cfg.ErrorWindow / time.Second)
	p := &Proxy{
		trafficPercent:     cfg.TrafficPercent,
		minRequests:        cfg.MinRequests,
		errorRateTolerance: cfg.ErrorRateTolerance,
		stableWindow:       newRollingWindow(windowSeconds),
		canaryWindow:       newRollingWindow(windowSeconds),
	}
	p.stable = p.reverseProxy(stableURL, "stable")
	if canaryURL != nil {
		p.canary = p.reverseProxy(canaryURL, "canary")
	}

	p.mux = http.NewServeMux()
	p.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	p.mux.HandleFunc("GET /canary/status", p.status)
	p.mux.Handle("/", http.HandlerFunc(p.route))
	return p, nil
}

func parseUpstream(name, raw string, optional bool) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		if optional {
			return nil, nil
		}
		return nil, errors.New("stable upstream URL is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%s upstream must be an http(s) URL without credentials, query, or fragment", name)
	}
	return u, nil
}

func (p *Proxy) reverseProxy(target *url.URL, name string) *httputil.ReverseProxy {
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(response *http.Response) error {
		p.record(name, response.StatusCode, time.Now())
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		slog.Default().ErrorContext(r.Context(), "canary proxy upstream request failed", "upstream", name, "error", err)
		p.record(name, http.StatusBadGateway, time.Now())
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}
	return proxy
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mux.ServeHTTP(w, r)
}

func (p *Proxy) route(w http.ResponseWriter, r *http.Request) {
	if p.useCanary(time.Now()) {
		p.canary.ServeHTTP(w, r)
		return
	}
	p.stable.ServeHTTP(w, r)
}

func (p *Proxy) useCanary(now time.Time) bool {
	if p.canary == nil || p.trafficPercent == 0 {
		return false
	}
	p.mu.Lock()
	p.evaluateLocked(now)
	eligible := !p.rolledBack && p.stableWindow.requests >= p.minRequests
	p.mu.Unlock()
	if !eligible {
		return false
	}
	return p.sequence.Add(1)%100 < uint64(p.trafficPercent)
}

func (p *Proxy) record(name string, status int, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if name == "canary" {
		p.canaryWindow.record(status, now)
	} else {
		p.stableWindow.record(status, now)
	}
	p.evaluateLocked(now)
}

func (p *Proxy) evaluateLocked(now time.Time) {
	p.stableWindow.advance(now)
	p.canaryWindow.advance(now)
	if p.rolledBack || p.canary == nil ||
		p.stableWindow.requests < p.minRequests ||
		p.canaryWindow.requests < p.minRequests {
		return
	}
	stableRate := p.stableWindow.errorRate()
	canaryRate := p.canaryWindow.errorRate()
	if canaryRate > stableRate+p.errorRateTolerance {
		p.rolledBack = true
		slog.Default().Error("canary traffic automatically rolled back",
			"stable_error_rate", stableRate,
			"canary_error_rate", canaryRate,
			"allowed_error_rate", stableRate+p.errorRateTolerance,
		)
	}
}

func (p *Proxy) status(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.evaluateLocked(time.Now())
	stableRequests, stableRate := p.stableWindow.snapshot(time.Now())
	canaryRequests, canaryRate := p.canaryWindow.snapshot(time.Now())
	state := "active"
	switch {
	case p.canary == nil || p.trafficPercent == 0:
		state = "disabled"
	case p.rolledBack:
		state = "rolled_back"
	case stableRequests < p.minRequests:
		state = "warming"
	}
	status := Status{
		State:              state,
		TrafficPercent:     p.trafficPercent,
		ErrorRateTolerance: p.errorRateTolerance,
		StableRequests:     stableRequests,
		StableErrorRate:    stableRate,
		CanaryRequests:     canaryRequests,
		CanaryErrorRate:    canaryRate,
	}
	p.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(status); err != nil {
		slog.Default().ErrorContext(r.Context(), "write canary status", "error", err)
	}
}

type sampleBucket struct {
	second   int64
	requests uint64
	errors   uint64
}

type rollingWindow struct {
	buckets       []sampleBucket
	currentSecond int64
	requests      uint64
	errors        uint64
}

func newRollingWindow(seconds int) rollingWindow {
	return rollingWindow{buckets: make([]sampleBucket, seconds)}
}

func (w *rollingWindow) advance(now time.Time) {
	second := now.Unix()
	if w.currentSecond == 0 {
		w.currentSecond = second
		return
	}
	if second <= w.currentSecond {
		return
	}
	if second-w.currentSecond >= int64(len(w.buckets)) {
		clear(w.buckets)
		w.requests = 0
		w.errors = 0
		w.currentSecond = second
		return
	}
	for next := w.currentSecond + 1; next <= second; next++ {
		expired := next - int64(len(w.buckets))
		index := windowIndex(expired, len(w.buckets))
		bucket := &w.buckets[index]
		if bucket.second == expired {
			w.requests -= bucket.requests
			w.errors -= bucket.errors
			*bucket = sampleBucket{}
		}
	}
	w.currentSecond = second
}

func (w *rollingWindow) record(status int, now time.Time) {
	w.advance(now)
	second := now.Unix()
	bucket := &w.buckets[windowIndex(second, len(w.buckets))]
	if bucket.second != second {
		if bucket.second != 0 {
			w.requests -= bucket.requests
			w.errors -= bucket.errors
		}
		*bucket = sampleBucket{second: second}
	}
	bucket.requests++
	w.requests++
	if status >= http.StatusInternalServerError {
		bucket.errors++
		w.errors++
	}
}

func (w *rollingWindow) snapshot(now time.Time) (uint64, float64) {
	w.advance(now)
	return w.requests, w.errorRate()
}

func (w *rollingWindow) errorRate() float64 {
	if w.requests == 0 {
		return 0
	}
	return float64(w.errors) / float64(w.requests)
}

func windowIndex(second int64, size int) int {
	index := second % int64(size)
	if index < 0 {
		index += int64(size)
	}
	return int(index)
}

// ParseConfig reads the proxy configuration from environment variables.
func ParseConfig(getenv func(string) string) (Config, string, error) {
	port := getenv("PORT")
	if port == "" {
		port = "8080"
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return Config{}, "", errors.New("PORT must be an integer between 1 and 65535")
	}

	percent := 5
	if raw := getenv("CANARY_TRAFFIC_PERCENT"); raw != "" {
		percent, err = strconv.Atoi(raw)
		if err != nil {
			return Config{}, "", errors.New("CANARY_TRAFFIC_PERCENT must be an integer")
		}
	}
	window := 5 * time.Minute
	if raw := getenv("CANARY_ERROR_WINDOW"); raw != "" {
		window, err = time.ParseDuration(raw)
		if err != nil {
			return Config{}, "", errors.New("CANARY_ERROR_WINDOW must be a Go duration such as 5m")
		}
	}
	minRequests := uint64(20)
	if raw := getenv("CANARY_MIN_REQUESTS"); raw != "" {
		minRequests, err = strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return Config{}, "", errors.New("CANARY_MIN_REQUESTS must be a positive integer")
		}
	}
	tolerance := 0.0
	if raw := getenv("CANARY_ERROR_RATE_TOLERANCE"); raw != "" {
		tolerance, err = strconv.ParseFloat(raw, 64)
		if err != nil {
			return Config{}, "", errors.New("CANARY_ERROR_RATE_TOLERANCE must be a decimal between 0 and 1")
		}
	}

	return Config{
		StableURL:          getenv("STABLE_UPSTREAM_URL"),
		CanaryURL:          getenv("CANARY_UPSTREAM_URL"),
		TrafficPercent:     percent,
		ErrorWindow:        window,
		MinRequests:        minRequests,
		ErrorRateTolerance: tolerance,
	}, port, nil
}
