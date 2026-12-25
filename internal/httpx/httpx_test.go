package httpx

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

type flusherWriter struct {
	*httptest.ResponseRecorder
	flushed bool
}

func (f *flusherWriter) Flush() { f.flushed = true }

type hijackerWriter struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (h *hijackerWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return nil, nil, nil
}

func TestResponseWriterForwardsFlusherAndHijacker(t *testing.T) {
	cases := []struct {
		name       string
		under      http.ResponseWriter
		wantFlush  bool
		wantHijack bool
	}{
		{"flusher+no-hijacker", &flusherWriter{ResponseRecorder: httptest.NewRecorder()}, true, false},
		{"hijacker+no-flusher", &hijackerWriter{ResponseRecorder: httptest.NewRecorder()}, false, true},
		{"plain", httptest.NewRecorder(), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rw := New(tc.under)
			// Flusher forwarding
			rw.Flush()
			if fw, ok := tc.under.(*flusherWriter); ok && tc.wantFlush && !fw.flushed {
				t.Error("Flush not forwarded")
			}
			// Hijack forwarding / fallback
			if h, ok := tc.under.(*hijackerWriter); ok {
				_, _, _ = rw.Hijack()
				if !h.hijacked {
					t.Error("Hijack not forwarded")
				}
			} else {
				// non-panicking fallback
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Fatalf("Hijack panicked: %v", r)
						}
					}()
					_, _, err := rw.Hijack()
					if err == nil {
						t.Error("expected error when Hijack unsupported")
					}
				}()
			}
			_ = tc.wantHijack
		})
	}
}

func TestResponseWriterFlusherFallbackNoPanic(t *testing.T) {
	rw := New(httptest.NewRecorder())
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Flush panicked: %v", r)
			}
		}()
		rw.Flush()
	}()
}
