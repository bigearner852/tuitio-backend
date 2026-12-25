package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tetedu/tuitio-backend/internal/activity"
)

var largeBody = `{"items":["` + strings.Repeat("tuitio", 1000) + `"]}`

// gzipChain is the production ordering: compression outside the ETag cache.
func gzipChain(body string, status int) http.Handler {
	return newGzipMiddleware(newCacheMiddleware(5, stubHandler(body, status)))
}

func get(h http.Handler, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func gunzip(t *testing.T, r io.Reader) string {
	t.Helper()
	zr, err := gzip.NewReader(r)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return string(out)
}

func TestGzipCompressesLargeResponse(t *testing.T) {
	rec := get(gzipChain(largeBody, http.StatusOK), "/api/grants", map[string]string{"Accept-Encoding": "gzip"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Errorf("Vary = %q, want Accept-Encoding", got)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
		t.Errorf("Content-Length = %q, want %d", got, rec.Body.Len())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=5" {
		t.Errorf("Cache-Control = %q, want it preserved", got)
	}
	if got := rec.Header().Get("ETag"); !strings.HasPrefix(got, `W/"`) {
		t.Errorf("ETag = %q, want a weak validator on the gzip variant", got)
	}
	if rec.Body.Len() >= len(largeBody) {
		t.Errorf("compressed size %d is not below %d", rec.Body.Len(), len(largeBody))
	}
	if got := gunzip(t, rec.Body); got != largeBody {
		t.Error("decompressed body differs from the original")
	}
}

func TestGzipNotNegotiated(t *testing.T) {
	for _, accept := range []string{"", "br", "gzip;q=0", "*, gzip;q=0"} {
		rec := get(gzipChain(largeBody, http.StatusOK), "/api/grants", map[string]string{"Accept-Encoding": accept})

		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("Accept-Encoding %q: Content-Encoding = %q, want none", accept, got)
		}
		if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Errorf("Accept-Encoding %q: Vary = %q, want Accept-Encoding", accept, got)
		}
		if got := rec.Header().Get("ETag"); !strings.HasPrefix(got, `"`) {
			t.Errorf("Accept-Encoding %q: ETag = %q, want it left strong", accept, got)
		}
		if rec.Body.String() != largeBody {
			t.Errorf("Accept-Encoding %q: body was altered", accept)
		}
	}
}

func TestGzipSizeThreshold(t *testing.T) {
	for _, c := range []struct {
		size int
		want string
	}{
		{0, ""},
		{gzipMinSize - 1, ""},
		{gzipMinSize, "gzip"},
	} {
		body := strings.Repeat("a", c.size)
		rec := get(gzipChain(body, http.StatusOK), "/api/stats", map[string]string{"Accept-Encoding": "gzip"})
		if got := rec.Header().Get("Content-Encoding"); got != c.want {
			t.Errorf("%d bytes: Content-Encoding = %q, want %q", c.size, got, c.want)
		}
		if c.want == "" && rec.Body.String() != body {
			t.Errorf("%d bytes: body was altered", c.size)
		}
	}
}

func TestGzipPreservesErrorStatus(t *testing.T) {
	rec := get(gzipChain(largeBody, http.StatusBadRequest), "/api/grants", map[string]string{"Accept-Encoding": "gzip"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
	if gunzip(t, rec.Body) != largeBody {
		t.Error("decompressed body differs from the original")
	}
}

// TestGzipConditionalRequest revalidates with both the weak ETag from a gzip
// response and the strong one from an identity response; each must get a 304
// that echoes the same validator.
func TestGzipConditionalRequest(t *testing.T) {
	h := gzipChain(largeBody, http.StatusOK)
	for _, firstAccept := range []string{"gzip", "identity"} {
		etag := get(h, "/api/grants", map[string]string{"Accept-Encoding": firstAccept}).Header().Get("ETag")
		if etag == "" {
			t.Fatalf("%s: no ETag on the first response", firstAccept)
		}

		rec := get(h, "/api/grants", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etag})
		if rec.Code != http.StatusNotModified {
			t.Fatalf("%s: status = %d, want 304", firstAccept, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("%s: 304 carried %d body bytes", firstAccept, rec.Body.Len())
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("%s: 304 Content-Encoding = %q, want none", firstAccept, got)
		}
		if got := rec.Header().Get("ETag"); got != etag {
			t.Errorf("%s: 304 ETag = %q, want %q", firstAccept, got, etag)
		}
		if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Errorf("%s: 304 Vary = %q, want Accept-Encoding", firstAccept, got)
		}
	}
}

// TestGzipSkipsPathsOutsideAPI pins that the middleware adds nothing to
// /metrics and the probes, even for a body it would otherwise compress.
func TestGzipSkipsPathsOutsideAPI(t *testing.T) {
	for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
		rec := get(gzipChain(largeBody, http.StatusOK), path, map[string]string{"Accept-Encoding": "gzip"})
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("%s: Content-Encoding = %q, want none", path, got)
		}
		if got := rec.Header().Get("Vary"); got != "" {
			t.Errorf("%s: Vary = %q, want none", path, got)
		}
		if rec.Body.String() != largeBody {
			t.Errorf("%s: body was altered", path)
		}
	}
}

func TestGzipKeepsCORSVary(t *testing.T) {
	h := newCORSMiddleware([]string{"https://app.example"}, gzipChain(largeBody, http.StatusOK))
	rec := get(h, "/api/grants", map[string]string{"Accept-Encoding": "gzip", "Origin": "https://app.example"})

	vary := rec.Header().Values("Vary")
	for _, want := range []string{"Origin", "Accept-Encoding"} {
		if !slices.Contains(vary, want) {
			t.Errorf("Vary = %q, missing %q", vary, want)
		}
	}
}

// TestGzipLeavesActivityStreamAlone runs the SSE stream through the full
// production chain with gzip accepted: the event must arrive while the
// connection is still open, as plain text.
func TestGzipLeavesActivityStreamAlone(t *testing.T) {
	broker := activity.NewBroker(16)
	srv := &Server{broker: broker}
	ts := httptest.NewServer(srv.RoutesWithCORS(nil))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/activity/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Setting the header explicitly also turns off the client's transparent
	// decompression, so the raw encoding is visible here.
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want none on the stream", got)
	}

	broker.Publish(activity.Event{Event: "TermAttested", Payload: json.RawMessage(`{}`), SeenAt: time.Now()})
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data:") && strings.Contains(sc.Text(), "TermAttested") {
			return
		}
	}
	t.Fatalf("stream ended without delivering the event: %v", sc.Err())
}

func TestAcceptsGzip(t *testing.T) {
	cases := map[string]bool{
		"":                        false,
		"gzip":                    true,
		"GZIP":                    true,
		"gzip, deflate, br":       true,
		"br;q=1.0, gzip;q=0.8":    true,
		"*":                       true,
		"*;q=0":                   false,
		"gzip;q=0":                false,
		"gzip; q=0.000":           false,
		"gzip;q=0, *":             false,
		"*;q=0, gzip":             true,
		"gzip;q=nonsense":         false,
		"deflate, br":             false,
		"identity, notgzip, zstd": false,
	}
	for header, want := range cases {
		if got := acceptsGzip([]string{header}); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", header, got, want)
		}
	}
}
