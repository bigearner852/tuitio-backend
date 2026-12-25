package canary

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxySplitsConfiguredPercentageAfterStableWarmup(t *testing.T) {
	var stableRequests, canaryRequests atomic.Uint64
	stable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stableRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer stable.Close()
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		canaryRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer canary.Close()

	proxy := newTestProxy(t, stable.URL, canary.URL, 25, 1, 0)
	makeRequest(t, proxy)
	for range 100 {
		makeRequest(t, proxy)
	}

	if got := canaryRequests.Load(); got != 25 {
		t.Errorf("canary requests = %d, want 25", got)
	}
	if got := stableRequests.Load(); got != 76 {
		t.Errorf("stable requests = %d, want 76 (including warmup)", got)
	}
}

func TestProxyRollsBackWhenCanaryExceedsStableBaseline(t *testing.T) {
	var stableRequests atomic.Uint64
	stable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stableRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer stable.Close()
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer canary.Close()

	proxy := newTestProxy(t, stable.URL, canary.URL, 100, 2, 0.05)
	makeRequest(t, proxy)
	makeRequest(t, proxy)
	makeRequest(t, proxy)
	makeRequest(t, proxy)

	status := readStatus(t, proxy)
	if status.State != "rolled_back" {
		t.Fatalf("state = %q, want rolled_back", status.State)
	}
	if status.StableErrorRate != 0 || status.CanaryErrorRate != 1 {
		t.Fatalf("error rates stable=%v canary=%v, want 0 and 1", status.StableErrorRate, status.CanaryErrorRate)
	}

	makeRequest(t, proxy)
	if got := stableRequests.Load(); got != 3 {
		t.Errorf("stable requests after rollback = %d, want 3", got)
	}
}

func TestProxyComparesCanaryErrorRateToBaseline(t *testing.T) {
	var stableRequests atomic.Uint64
	stable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stableRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer stable.Close()
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer canary.Close()

	proxy := newTestProxy(t, stable.URL, canary.URL, 100, 2, 0.05)
	makeRequest(t, proxy)
	makeRequest(t, proxy)
	makeRequest(t, proxy)
	makeRequest(t, proxy)

	status := readStatus(t, proxy)
	if status.State != "active" {
		t.Fatalf("state = %q, want active for equal error rates", status.State)
	}
	if got := stableRequests.Load(); got != 2 {
		t.Errorf("stable requests = %d, want 2", got)
	}
}

func TestRollingWindowExpiresOldSamples(t *testing.T) {
	start := time.Unix(1_000, 0)
	window := newRollingWindow(2)
	window.record(http.StatusInternalServerError, start)
	window.record(http.StatusOK, start.Add(time.Second))

	requests, rate := window.snapshot(start.Add(2 * time.Second))
	if requests != 1 || rate != 0 {
		t.Fatalf("snapshot = (%d requests, %v error rate), want (1, 0)", requests, rate)
	}
}

func TestNewRejectsInvalidConfiguration(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{
			name: "invalid traffic percent",
			cfg:  Config{StableURL: "http://stable", TrafficPercent: 101, ErrorWindow: time.Minute, MinRequests: 1},
		},
		{
			name: "invalid upstream scheme",
			cfg:  Config{StableURL: "ftp://stable", ErrorWindow: time.Minute, MinRequests: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := New(tt.cfg); err == nil {
				t.Fatal("New() error = nil, want configuration error")
			}
		})
	}
}

func TestNewAcceptsRenderPrivateHostPort(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	hostPort := strings.TrimPrefix(upstream.URL, "http://")
	proxy, err := New(Config{
		StableURL:      hostPort,
		TrafficPercent: 0,
		ErrorWindow:    time.Minute,
		MinRequests:    1,
	})
	if err != nil {
		t.Fatalf("New() with Render private host:port returned error: %v", err)
	}
	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz-from-proxy", nil))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("proxy status = %d, want %d", recorder.Code, http.StatusNoContent)
	}
}

func newTestProxy(t *testing.T, stableURL, canaryURL string, percent int, minRequests uint64, tolerance float64) *Proxy {
	t.Helper()
	proxy, err := New(Config{
		StableURL:          stableURL,
		CanaryURL:          canaryURL,
		TrafficPercent:     percent,
		ErrorWindow:        time.Minute,
		MinRequests:        minRequests,
		ErrorRateTolerance: tolerance,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return proxy
}

func makeRequest(t *testing.T, proxy *Proxy) {
	t.Helper()
	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/test", nil))
	if recorder.Code == 0 {
		t.Fatal("proxy did not write a response status")
	}
}

func readStatus(t *testing.T, proxy *Proxy) Status {
	t.Helper()
	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/canary/status", nil))
	var status Status
	if err := json.Unmarshal(recorder.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status %q: %v", recorder.Body.String(), err)
	}
	return status
}

func TestParseConfigRejectsInvalidPort(t *testing.T) {
	_, _, err := ParseConfig(func(key string) string {
		if key == "PORT" {
			return fmt.Sprint(65536)
		}
		return ""
	})
	if err == nil {
		t.Fatal("ParseConfig() error = nil, want invalid PORT error")
	}
}

func TestParseConfigDefaultsToBaselineRollback(t *testing.T) {
	cfg, port, err := ParseConfig(func(string) string { return "" })
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}
	if port != "8080" || cfg.TrafficPercent != 5 || cfg.ErrorRateTolerance != 0 {
		t.Fatalf("defaults = (port %q, traffic %d%%, tolerance %v), want (8080, 5%%, 0)",
			port, cfg.TrafficPercent, cfg.ErrorRateTolerance)
	}
}
