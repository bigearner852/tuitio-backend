package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tetedu/tuitio-backend/internal/activity"
	"github.com/tetedu/tuitio-backend/internal/store"
)

func TestAssembledHandlerSmoke(t *testing.T) {
	srv := newTestServer(t)
	t.Cleanup(srv.store.Close)
	if err := srv.store.RecordProgress(context.Background(), 105, 105); err != nil {
		t.Fatalf("record indexer progress: %v", err)
	}

	const allowedOrigin = "https://app.example.test"
	handler := NewHandler(
		srv.SetActivityBroker(activity.NewBroker(8)),
		[]string{allowedOrigin},
		60,
	)
	ts := httptest.NewServer(handler)
	defer ts.Close()
	client := ts.Client()

	rootResp, err := client.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	if rootResp.StatusCode >= http.StatusInternalServerError {
		t.Fatalf("GET / status = %d", rootResp.StatusCode)
	}
	if id := rootResp.Header.Get("X-Request-Id"); id == "" {
		t.Fatal("GET / did not return X-Request-Id")
	}
	var descriptor struct {
		Endpoints []string `json:"endpoints"`
	}
	if err := json.NewDecoder(rootResp.Body).Decode(&descriptor); err != nil {
		t.Fatalf("decode service descriptor: %v", err)
	}
	rootResp.Body.Close()
	if len(descriptor.Endpoints) == 0 {
		t.Fatal("service descriptor contains no endpoints")
	}

	replacements := strings.NewReplacer(
		"{address}", "GSCHOOL",
		"{id}", "0",
		"{index}", "0",
	)
	for _, endpoint := range descriptor.Endpoints {
		method, target, ok := strings.Cut(endpoint, " ")
		if !ok {
			t.Errorf("invalid service descriptor endpoint %q", endpoint)
			continue
		}
		target = replacements.Replace(target)
		req, err := http.NewRequest(method, ts.URL+target, nil)
		if err != nil {
			t.Errorf("%s %s: %v", method, target, err)
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("%s %s: %v", method, target, err)
			continue
		}
		if resp.StatusCode >= http.StatusInternalServerError &&
			!(method == http.MethodPost && strings.Contains(target, "/admin/grants/import") &&
				resp.StatusCode == http.StatusServiceUnavailable) {
			t.Errorf("%s %s returned %d", method, target, resp.StatusCode)
		}
		// Server-Sent Events endpoints (any version prefix) are open-ended, so
		// reading the body to completion would block forever; probing the
		// status is enough here.
		if !strings.Contains(target, "/stream") {
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Errorf("read %s %s response: %v", method, target, err)
			}
		}
		resp.Body.Close()
	}

	termResp, err := client.Get(ts.URL + "/api/grants/0/terms/0")
	if err != nil {
		t.Fatalf("GET term detail: %v", err)
	}
	var detail store.TermDetail
	if err := json.NewDecoder(termResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode term detail: %v", err)
	}
	termResp.Body.Close()
	if termResp.StatusCode != http.StatusOK {
		t.Fatalf("term detail status = %d, want 200", termResp.StatusCode)
	}
	if detail.Amount != 500000000 || detail.Status != "released" ||
		detail.AttestedAt != 3000 || detail.DisputeWindow != 600 || detail.ReleaseEligible {
		t.Errorf("term detail = %+v, want amount/status/timestamps and ineligible released term", detail)
	}

	for _, path := range []string{"/healthz", "/api/indexer"} {
		resp, err := client.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("GET %s Cache-Control = %q, want no-store", path, got)
		}
		resp.Body.Close()
	}

	first, err := client.Get(ts.URL + "/api/grants")
	if err != nil {
		t.Fatalf("first GET /api/grants: %v", err)
	}
	etag := first.Header.Get("ETag")
	if first.StatusCode != http.StatusOK || etag == "" {
		t.Fatalf("first grants response status/ETag = %d/%q, want 200 and validator", first.StatusCode, etag)
	}
	first.Body.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/grants", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-None-Match", etag)
	cached, err := client.Do(req)
	if err != nil {
		t.Fatalf("conditional GET /api/grants: %v", err)
	}
	if cached.StatusCode != http.StatusNotModified {
		t.Errorf("conditional grants status = %d, want 304", cached.StatusCode)
	}
	cached.Body.Close()

	configuredReq, err := http.NewRequest(http.MethodGet, ts.URL+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	configuredReq.Header.Set("Origin", allowedOrigin)
	configured, err := client.Do(configuredReq)
	if err != nil {
		t.Fatalf("configured-origin request: %v", err)
	}
	if got := configured.Header.Get("Access-Control-Allow-Origin"); got != allowedOrigin {
		t.Errorf("configured origin header = %q, want %q", got, allowedOrigin)
	}
	configured.Body.Close()

	unconfiguredReq, err := http.NewRequest(http.MethodGet, ts.URL+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	unconfiguredReq.Header.Set("Origin", "https://other.example.test")
	unconfigured, err := client.Do(unconfiguredReq)
	if err != nil {
		t.Fatalf("unconfigured-origin request: %v", err)
	}
	if got := unconfigured.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("unconfigured origin received CORS header %q", got)
	}
	unconfigured.Body.Close()

	const requestID = "smoke-request-31"
	requestIDReq, err := http.NewRequest(http.MethodGet, ts.URL+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	requestIDReq.Header.Set("X-Request-Id", requestID)
	requestIDResp, err := client.Do(requestIDReq)
	if err != nil {
		t.Fatalf("request-id request: %v", err)
	}
	if got := requestIDResp.Header.Get("X-Request-Id"); got != requestID {
		t.Errorf("X-Request-Id = %q, want preserved %q", got, requestID)
	}
	requestIDResp.Body.Close()

	for _, target := range []string{
		"/api/grants/0/terms/not-an-index",
		"/api/grants/0/terms/-1",
	} {
		resp, err := client.Get(ts.URL + target)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400", target, resp.StatusCode)
		}
		resp.Body.Close()
	}

	outOfRange, err := client.Get(ts.URL + "/api/grants/0/terms/3")
	if err != nil {
		t.Fatalf("GET out-of-range term: %v", err)
	}
	if outOfRange.StatusCode != http.StatusNotFound {
		t.Errorf("out-of-range term status = %d, want 404", outOfRange.StatusCode)
	}
	outOfRange.Body.Close()
}

func TestStreamingHandlerThroughAssembledChain(t *testing.T) {
	srv := newTestServer(t)
	t.Cleanup(srv.store.Close)
	if err := srv.store.RecordProgress(context.Background(), 105, 105); err != nil {
		t.Fatalf("record indexer progress: %v", err)
	}
	handler := NewHandler(srv.SetActivityBroker(activity.NewBroker(8)), nil, 60)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/activity/stream")
	if err != nil {
		t.Fatalf("get stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !strings.Contains(line, "connected") {
		t.Fatalf("first line = %q, want connected", line)
	}
	_ = time.Second
}
