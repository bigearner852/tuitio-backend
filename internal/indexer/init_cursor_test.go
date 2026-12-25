package indexer

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	"github.com/tetedu/tuitio-backend/internal/rpc"
	"github.com/tetedu/tuitio-backend/internal/store"
)

// TestInitCursorBackfillsFromConfiguredLedger is the regression test for
// issue #65: on a fresh database (cursor == 0) a configured START_LEDGER must
// seed the cursor directly, so the indexer backfills from that ledger instead
// of silently starting at the chain tip and skipping history.
func TestInitCursorBackfillsFromConfiguredLedger(t *testing.T) {
	st := newInitCursorTestStore(t, 9887)

	// The RPC must not even be asked for the chain tip when a start ledger is
	// configured: a non-zero startLedger always wins over a network round-trip.
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected RPC call with a configured start ledger")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer rpcSrv.Close()

	ix := New(rpc.New(rpcSrv.URL), st, nil, time.Second, 4700000)
	ix.initCursor(context.Background())

	cursor, err := st.Cursor(context.Background())
	if err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if cursor != 4700000 {
		t.Errorf("cursor = %d, want 4700000 (the configured start ledger)", cursor)
	}
}

// TestInitCursorDefaultsToChainTip covers the unset-START_LEDGER case: with no
// history requested, the indexer asks the RPC for the chain tip and starts one
// ledger behind it, rather than requiring a configured ledger to boot at all.
func TestInitCursorDefaultsToChainTip(t *testing.T) {
	st := newInitCursorTestStore(t, 9888)

	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"sequence":5000000}}`))
	}))
	defer rpcSrv.Close()

	ix := New(rpc.New(rpcSrv.URL), st, nil, time.Second, 0)
	ix.initCursor(context.Background())

	cursor, err := st.Cursor(context.Background())
	if err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if cursor != 4999999 {
		t.Errorf("cursor = %d, want 4999999 (chain tip - 1)", cursor)
	}
}

// TestInitCursorLeavesAdvancedCursorAlone covers the not-first-boot case: once
// the indexer has made progress, a restart must not re-seed the cursor from
// START_LEDGER and rewind an already-synced read model.
func TestInitCursorLeavesAdvancedCursorAlone(t *testing.T) {
	st := newInitCursorTestStore(t, 9889)
	if err := st.SetCursor(context.Background(), 4800000); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}

	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected RPC call once the indexer has already advanced")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer rpcSrv.Close()

	ix := New(rpc.New(rpcSrv.URL), st, nil, time.Second, 4700000)
	ix.initCursor(context.Background())

	cursor, err := st.Cursor(context.Background())
	if err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if cursor != 4800000 {
		t.Errorf("cursor = %d, want unchanged 4800000", cursor)
	}
}

func newInitCursorTestStore(t *testing.T, port uint32) *store.Store {
	t.Helper()
	dir := t.TempDir()
	pg := embeddedpostgres.NewDatabase(
		embeddedpostgres.DefaultConfig().Version(embeddedpostgres.V17).
			RuntimePath(dir).DataPath(dir + "/data").
			Username("tuitio").Password("tuitio").Database("tuitio").
			Port(port).Logger(io.Discard),
	)
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })

	dsn := fmt.Sprintf("postgres://tuitio:tuitio@localhost:%d/tuitio?sslmode=disable", port)
	st, err := store.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}
