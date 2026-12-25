package api

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// gzipMinSize is the smallest body worth compressing. Below roughly 1 KiB the
// response already fits in one network packet, so gzip would spend CPU without
// saving a round trip.
const gzipMinSize = 1024

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// gzipMiddleware compresses GET responses under /api/ for clients that accept
// gzip. It sits outside cacheMiddleware, so the ETag is always computed from
// the uncompressed body and a 304 never reaches the compressor.
//
// The SSE stream is passed straight through: it is open-ended and must reach
// the client frame by frame. Everything outside /api/ is untouched as well,
// including /metrics, whose handler negotiates its own encoding.
type gzipMiddleware struct {
	next http.Handler
}

func newGzipMiddleware(next http.Handler) *gzipMiddleware {
	return &gzipMiddleware{next: next}
}

func (m *gzipMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet ||
		!strings.HasPrefix(r.URL.Path, "/api/") ||
		r.URL.Path == "/api/activity/stream" {
		m.next.ServeHTTP(w, r)
		return
	}

	// Sent on uncompressed responses too: a shared cache has to know that the
	// representation depends on this header whichever variant it stored. Add,
	// not Set, so the CORS middleware's "Vary: Origin" survives.
	w.Header().Add("Vary", "Accept-Encoding")
	if !acceptsGzip(r.Header.Values("Accept-Encoding")) {
		m.next.ServeHTTP(w, r)
		return
	}

	rec := &bodyRecorder{ResponseWriter: w}
	m.next.ServeHTTP(rec, r)
	status := rec.status
	if status == 0 {
		status = http.StatusOK
	}

	h := w.Header()
	if status == http.StatusNotModified {
		// Echo the validator in the form the client holds. A cache that stored
		// the gzip variant under a weak ETag may not refresh it from a 304
		// carrying a strong one (RFC 9111, section 4.3.4).
		if weak := weakETag(h.Get("ETag")); weak != "" && strings.Contains(r.Header.Get("If-None-Match"), weak) {
			h.Set("ETag", weak)
		}
		w.WriteHeader(status)
		return
	}

	if len(rec.body) < gzipMinSize || h.Get("Content-Encoding") != "" {
		w.WriteHeader(status)
		_, _ = w.Write(rec.body)
		return
	}

	var buf bytes.Buffer
	gz := gzipWriters.Get().(*gzip.Writer)
	defer gzipWriters.Put(gz)
	gz.Reset(&buf)
	// Writes to a bytes.Buffer cannot fail.
	_, _ = gz.Write(rec.body)
	_ = gz.Close()

	h.Set("Content-Encoding", "gzip")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	// A strong ETag promises byte-for-byte equality, which no longer holds
	// between the gzip and identity variants, so mark it weak.
	// If-None-Match compares weakly, so revalidation still matches.
	if weak := weakETag(h.Get("ETag")); weak != "" {
		h.Set("ETag", weak)
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// weakETag returns the weak form of etag, or "" when there is none.
func weakETag(etag string) string {
	if etag == "" || strings.HasPrefix(etag, "W/") {
		return etag
	}
	return "W/" + etag
}

// acceptsGzip reports whether the Accept-Encoding header values allow a gzip
// response. An explicit gzip entry wins over "*", and a zero quality value
// means "not acceptable" (RFC 9110, section 12.5.3).
func acceptsGzip(values []string) bool {
	wildcard := false
	for _, part := range strings.Split(strings.Join(values, ","), ",") {
		coding, params, _ := strings.Cut(part, ";")
		switch strings.ToLower(strings.TrimSpace(coding)) {
		case "gzip":
			return nonZeroQuality(params)
		case "*":
			wildcard = nonZeroQuality(params)
		}
	}
	return wildcard
}

// nonZeroQuality reports whether the parameters following a content coding
// leave it acceptable. A missing weight means 1; a malformed one is treated as
// a refusal, since an uncompressed response is always safe.
func nonZeroQuality(params string) bool {
	name, value, ok := strings.Cut(params, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(name), "q") {
		return true
	}
	q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return err == nil && q > 0
}
