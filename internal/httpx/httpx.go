// Package httpx provides a shared http.ResponseWriter wrapper used across the
// Tuitio backend. It records the response status code while preserving the
// optional interfaces the underlying writer may implement (Flusher, Hijacker
// and ReaderFrom), so middleware can observe responses without breaking
// streaming, hijacked or sendfile-style handlers.
package httpx

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
)

// ResponseWriter wraps an http.ResponseWriter, recording the status code it
// commits while delegating Flush, Hijack and ReadFrom to the underlying writer
// when it supports them.
type ResponseWriter struct {
	http.ResponseWriter
	status int
}

// Status returns the response status code, defaulting to 200 OK once bytes
// have been written without an explicit WriteHeader.
func (w *ResponseWriter) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

// StatusCode is an alias for Status.
func (w *ResponseWriter) StatusCode() int { return w.Status() }

// WriteHeader records the status code and forwards it.
func (w *ResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Write records an implicit 200 OK status when needed and forwards the bytes.
func (w *ResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush forwards to the underlying writer when it implements http.Flusher.
func (w *ResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack forwards to the underlying writer when it implements http.Hijacker.
func (w *ResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("httpx: underlying ResponseWriter does not support Hijack")
}

// ReadFrom forwards to the underlying writer when it implements io.ReaderFrom.
func (w *ResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		if w.status == 0 {
			w.status = http.StatusOK
		}
		return n, err
	}
	// Fall back to io.Copy through Write so the status is still recorded.
	n, err := io.Copy(w, r)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return n, err
}

// Unwrap returns the underlying writer.
func (w *ResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// New wraps w in the shared ResponseWriter.
func New(w http.ResponseWriter) *ResponseWriter {
	return &ResponseWriter{ResponseWriter: w, status: http.StatusOK}
}

// Wrap is an alias for New.
func Wrap(w http.ResponseWriter) *ResponseWriter { return New(w) }

// NewResponseWriter wraps w.
func NewResponseWriter(w http.ResponseWriter) *ResponseWriter { return New(w) }

// WrapResponseWriter wraps w. The optional protoMajor argument is accepted for
// compatibility with chi-style constructors and ignored.
func WrapResponseWriter(w http.ResponseWriter, protoMajor ...int) *ResponseWriter {
	return New(w)
}

// NewStatusWriter wraps w.
func NewStatusWriter(w http.ResponseWriter) *ResponseWriter { return New(w) }

// StatusWriter is an alias for the shared wrapper.
type StatusWriter = ResponseWriter

// Writer is an alias for the shared wrapper.
type Writer = ResponseWriter

// Wrapper is an alias for the shared wrapper.
type Wrapper = ResponseWriter

var (
	_ http.ResponseWriter = (*ResponseWriter)(nil)
	_ http.Flusher        = (*ResponseWriter)(nil)
	_ http.Hijacker       = (*ResponseWriter)(nil)
	_ io.ReaderFrom       = (*ResponseWriter)(nil)
)
