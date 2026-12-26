package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tetedu/tuitio-backend/internal/store"
)

func TestStatsTimeseriesHandler(t *testing.T) {
	st := newTestStoreOnPort(t, 9884)
	ctx := context.Background()
	for i, ev := range []string{"term_released", "term_released", "term_disputed", "term_refunded"} {
		if err := st.RecordActivity(ctx, int64(10+i), "evt"+string(rune('a'+i)), "tx"+string(rune('a'+i)), "escrow", ev, map[string]int{"i": i}, "", time.Time{}); err != nil {
			t.Fatalf("record activity: %v", err)
		}
	}
	mux := New(st).Routes()

	req := httptest.NewRequest(http.MethodGet, "/api/stats/timeseries?days=2", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Days   int                     `json:"days"`
		Series []store.TimeseriesPoint `json:"series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Days != 2 {
		t.Errorf("days = %d, want 2", body.Days)
	}
	if len(body.Series) != 2 {
		t.Fatalf("series len = %d, want 2 (%+v)", len(body.Series), body.Series)
	}
	today := time.Now().UTC().Format("2006-01-02")
	last := body.Series[1]
	if last.Date != today {
		t.Errorf("last date = %q, want %q", last.Date, today)
	}
	if last.Released != 2 || last.Disputed != 1 || last.Refunded != 1 {
		t.Errorf("today counts = %+v, want released=2 disputed=1 refunded=1", last)
	}
	if first := body.Series[0]; first.Released != 0 || first.Disputed != 0 || first.Refunded != 0 {
		t.Errorf("yesterday counts = %+v, want all zero", first)
	}
}

func TestStatsTimeseriesRejectsBadDays(t *testing.T) {
	srv := &Server{store: nil}
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stats/timeseries?days=soon", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}
