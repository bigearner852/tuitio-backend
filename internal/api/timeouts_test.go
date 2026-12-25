package api

import (
	"bufio"
	"bytes"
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

type delayedGrantStore struct {
	apiStore
	started   chan struct{}
	completed chan struct{}
}

func (s *delayedGrantStore) Grant(ctx context.Context, _ int64) (store.Grant, error) {
	close(s.started)
	<-ctx.Done()
	close(s.completed)
	return store.Grant{}, ctx.Err()
}

func TestSlowStoreReturnsGatewayTimeoutAndStopsWork(t *testing.T) {
	delayed := &delayedGrantStore{
		started:   make(chan struct{}),
		completed: make(chan struct{}),
	}
	server := httptest.NewServer(newServer(delayed).WithRequestTimeout(30 * time.Millisecond).Routes())
	defer server.Close()

	resp, err := http.Get(server.URL + "/api/grants/0")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 504; body = %s", resp.StatusCode, body)
	}
	select {
	case <-delayed.started:
	default:
		t.Fatal("store was not called")
	}
	select {
	case <-delayed.completed:
	case <-time.After(time.Second):
		t.Fatal("timed out store operation did not stop")
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if msg, _ := body["error"].(string); msg != "request timed out" {
		t.Errorf("error = %q, want request timed out", msg)
	}
}

func TestRequestBodyLimitReturns413(t *testing.T) {
	server := httptest.NewServer(New(nil).Routes())
	defer server.Close()

	for _, contentLength := range []int64{int64(maxRequestBodyBytes + 1), -1} {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/", bytes.NewReader(bytes.Repeat([]byte("x"), maxRequestBodyBytes+1)))
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = contentLength
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request with content length %d: %v", contentLength, err)
		}
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Errorf("content length %d: status = %d, want 413; body = %s", contentLength, resp.StatusCode, body)
			continue
		}
		resp.Body.Close()
	}
}

func TestRequestBodyLimitPreservesAcceptedBody(t *testing.T) {
	handler := maxRequestBodyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read forwarded body: %v", err)
			return
		}
		_, _ = w.Write(body)
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("forward me")))
	if rec.Code != http.StatusOK || rec.Body.String() != "forward me" {
		t.Fatalf("response = %d %q, want 200 %q", rec.Code, rec.Body.String(), "forward me")
	}
}

func TestActivityStreamExemptFromWriteAndRequestTimeouts(t *testing.T) {
	broker := activity.NewBroker(4)
	apiServer := New(nil).WithoutAuth().SetActivityBroker(broker).WithRequestTimeout(20 * time.Millisecond)
	server := httptest.NewUnstartedServer(apiServer.RoutesWithCORS(nil))
	server.Config.WriteTimeout = 80 * time.Millisecond
	server.Start()
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/activity/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	if !scanner.Scan() || scanner.Text() != ": connected" {
		t.Fatalf("initial stream line = %q, err = %v", scanner.Text(), scanner.Err())
	}
	time.Sleep(120 * time.Millisecond)
	broker.Publish(activity.Event{
		Ledger: 8, TxHash: "tx-timeout", Contract: "escrow",
		Event: "GrantCreated", Payload: json.RawMessage(`{"grant_id":8}`), SeenAt: time.Now(),
	})
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "data:") {
			if !strings.Contains(scanner.Text(), `"ledger":8`) {
				t.Fatalf("stream event = %q, want ledger 8", scanner.Text())
			}
			return
		}
	}
	t.Fatalf("stream ended before event: %v", scanner.Err())
}
