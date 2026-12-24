package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	soakWorkers            = 4
	soakRequestInterval    = 100 * time.Millisecond
	soakSampleInterval     = time.Minute
	soakMaxHeapGrowth      = 64 << 20
	soakMaxRSSGrowth       = 128 << 20
	soakMaxGoroutineGrowth = 50
)

func TestMemorySoak(t *testing.T) {
	if os.Getenv("TUITIO_SOAK") != "1" {
		t.Skip("set TUITIO_SOAK=1 to run the long-running memory soak")
	}

	warmup := soakDuration(t, "TUITIO_SOAK_WARMUP", time.Minute)
	duration := soakDuration(t, "TUITIO_SOAK_DURATION", 30*time.Minute)
	srv := newTestServer(t)
	defer srv.store.Close()

	httpServer := httptest.NewServer(srv.RoutesWithCORS(nil))
	defer httpServer.Close()
	client := &http.Client{Timeout: 10 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())

	workerErrors := make(chan error, soakWorkers)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	for i := 0; i < soakWorkers; i++ {
		workers.Add(1)
		go func(path string) {
			defer workers.Done()
			for {
				if err := soakRequest(ctx, client, httpServer.URL+path); err != nil {
					if ctx.Err() == nil {
						workerErrors <- err
					}
					return
				}
				timer := time.NewTimer(soakRequestInterval)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}([]string{"/api/grants?status=active", "/api/institutions"}[i%2])
	}

	if err := waitForSoak(ctx, workerErrors, warmup); err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	baselineRSS, err := processRSS()
	if err != nil {
		t.Fatalf("read baseline RSS: %v", err)
	}
	baselineGoroutines := runtime.NumGoroutine()
	t.Logf("soak baseline after %s warmup: heap=%d MiB rss=%d MiB goroutines=%d",
		warmup, baseline.HeapAlloc>>20, baselineRSS>>20, baselineGoroutines)

	deadline := time.Now().Add(duration)
	for time.Until(deadline) > 0 {
		wait := min(soakSampleInterval, time.Until(deadline))
		if err := waitForSoak(ctx, workerErrors, wait); err != nil {
			t.Fatal(err)
		}

		runtime.GC()
		var current runtime.MemStats
		runtime.ReadMemStats(&current)
		rss, err := processRSS()
		if err != nil {
			t.Fatalf("read RSS: %v", err)
		}
		goroutines := runtime.NumGoroutine()
		heapGrowth := growth(current.HeapAlloc, baseline.HeapAlloc)
		rssGrowth := growth(rss, baselineRSS)
		goroutineGrowth := goroutines - baselineGoroutines
		t.Logf("soak sample: heap=%d MiB (+%d MiB) rss=%d MiB (+%d MiB) goroutines=%d (+%d)",
			current.HeapAlloc>>20, heapGrowth>>20, rss>>20, rssGrowth>>20, goroutines, goroutineGrowth)
		if heapGrowth > soakMaxHeapGrowth {
			t.Fatalf("retained heap grew by %d MiB (limit %d MiB)", heapGrowth>>20, soakMaxHeapGrowth>>20)
		}
		if rssGrowth > soakMaxRSSGrowth {
			t.Fatalf("RSS grew by %d MiB (limit %d MiB)", rssGrowth>>20, soakMaxRSSGrowth>>20)
		}
		if goroutineGrowth > soakMaxGoroutineGrowth {
			t.Fatalf("goroutine count grew by %d (limit %d)", goroutineGrowth, soakMaxGoroutineGrowth)
		}
	}

	cancel()
	workers.Wait()
	if err := waitForSoak(ctx, workerErrors, 0); err != nil {
		t.Fatal(err)
	}
}

func soakRequest(ctx context.Context, client *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("create soak request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("send soak request: %w", err)
	}
	_, copyErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	if copyErr != nil {
		return fmt.Errorf("read soak response: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close soak response: %w", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("soak request returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func waitForSoak(ctx context.Context, workerErrors <-chan error, duration time.Duration) error {
	if duration == 0 {
		select {
		case err := <-workerErrors:
			return err
		default:
			return nil
		}
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case err := <-workerErrors:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func soakDuration(t *testing.T, name string, fallback time.Duration) time.Duration {
	t.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration <= 0 {
		t.Fatalf("%s must be a positive duration: %q", name, raw)
	}
	return duration
}

func processRSS() (uint64, error) {
	statm, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(statm))
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected /proc/self/statm contents %q", statm)
	}
	residentPages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse resident pages: %w", err)
	}
	return residentPages * uint64(os.Getpagesize()), nil
}

func growth(current, baseline uint64) uint64 {
	if current <= baseline {
		return 0
	}
	return current - baseline
}
