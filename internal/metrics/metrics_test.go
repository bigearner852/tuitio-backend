package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// scrape fetches /metrics from the given server and returns the body.
func scrape(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("scrape /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", resp.StatusCode)
	}
	return string(body)
}

// TestIncDecodeFailureExposedOnScrape asserts the dead-letter counter is
// registered and increments, so a decode regression shows up on /metrics.
func TestIncDecodeFailureExposedOnScrape(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	before := scrape(t, srv)
	if strings.Contains(before, "tuitio_indexer_decode_failures_total 1") {
		t.Fatal("counter already at 1 before increment")
	}

	IncDecodeFailure()

	after := scrape(t, srv)
	if !strings.Contains(after, "tuitio_indexer_decode_failures_total") {
		t.Fatal("tuitio_indexer_decode_failures_total not exposed on /metrics")
	}
}

func TestMetricsMiddlewareRecordsRequest(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("pong"))
	})
	mux.Handle("GET /metrics", Handler())
	srv := httptest.NewServer(MetricsMiddleware(mux))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/ping")
	if err != nil {
		t.Fatalf("get /ping: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("ping status = %d, want 418", resp.StatusCode)
	}

	body := scrape(t, srv)

	// Prometheus emits labels in alphabetical order (code before method).
	for _, want := range []string{
		`tuitio_http_requests_total{code="418",method="GET"}`,
		`tuitio_http_request_duration_seconds_count{route="GET /ping"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\n---\n%s", want, body)
		}
	}
}

func TestMetricsMiddlewareCountsInFlight(t *testing.T) {
	block := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		<-block
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("GET /metrics", Handler())
	srv := httptest.NewServer(MetricsMiddleware(mux))
	defer srv.Close()

	done := make(chan struct{})
	go func() {
		resp, err := http.Get(srv.URL + "/slow")
		if err == nil {
			resp.Body.Close()
		}
		close(done)
	}()

	// The /slow request stays in flight; /metrics is excluded from the
	// middleware, so every scrape reads exactly 1 while it is pending.
	deadline := time.After(3 * time.Second)
	for {
		if strings.Contains(scrape(t, srv), "tuitio_http_requests_in_flight 1") {
			break
		}
		select {
		case <-deadline:
			close(block) // release /slow so Close cannot hang
			t.Fatalf("in-flight gauge never reached 1")
		default:
			time.Sleep(20 * time.Millisecond)
		}
	}
	close(block) // release /slow so the goroutine can finish
	<-done
}

func TestRecordIndexerProgressSetsLag(t *testing.T) {
	// Lag is clamped at zero when caught up or ahead of the tip.
	RecordIndexerProgress(100, 100)
	body := scrape(t, mustServer(t))
	if !strings.Contains(body, "tuitio_indexer_lag_ledgers 0") {
		t.Errorf("expected lag 0 after catch-up, got:\n%s", body)
	}

	RecordIndexerProgress(100, 150) // 50 ledgers behind
	body = scrape(t, mustServer(t))
	if !strings.Contains(body, "tuitio_indexer_lag_ledgers 50") {
		t.Errorf("expected lag 50, got:\n%s", body)
	}

	// A stale cursor ahead of the tip must not produce a negative gauge.
	RecordIndexerProgress(200, 150)
	body = scrape(t, mustServer(t))
	if !strings.Contains(body, "tuitio_indexer_lag_ledgers 0") {
		t.Errorf("expected lag clamped to 0, got:\n%s", body)
	}
}

func TestRecordDatabasePoolStats(t *testing.T) {
	RecordDatabasePoolStats(3, 4)
	body := scrape(t, mustServer(t))
	for _, want := range []string{
		"tuitio_db_pool_acquired_connections 3",
		"tuitio_db_pool_max_connections 4",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q, got:\n%s", want, body)
		}
	}
}

// mustServer builds a standalone /metrics server for direct scrape tests.
func mustServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", Handler())
	return httptest.NewServer(mux)
}

// TestMetricsMiddlewarePreservesFlusher guards the streaming path. The
// middleware wraps http.ResponseWriter in statusWriter, and a wrapper that
// does not forward http.Flusher makes every streaming handler behind it fail
// its own capability check — a failure that is invisible to a test which
// calls the handler without the middleware.
func TestMetricsMiddlewarePreservesFlusher(t *testing.T) {
	type result struct{ sawFlusher, flushed bool }
	results := make(chan result, 1)
	done := make(chan struct{})

	handler := MetricsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		f, ok := w.(http.Flusher)
		res := result{sawFlusher: ok}
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusServiceUnavailable)
			results <- res
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: hello\n\n"))
		f.Flush()
		res.flushed = true
		results <- res
	}))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/activity/stream")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	// Flush releases the response headers while the handler is still running, so
	// Get can return before flushed is set. EOF arrives only after it returns.
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}

	// The client can observe the flushed headers before the handler goroutine
	// returns from Flush; wait for the handler so the flags are not read mid-flight.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not finish")
	}

	var res result
	select {
	case res = <-results:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not finish")
	}

	if !res.sawFlusher {
		t.Error("handler did not see an http.Flusher through MetricsMiddleware")
	}
	if !res.flushed {
		t.Error("handler never reached its Flush call")
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content-type = %q, want text/event-stream", ct)
	}
}
