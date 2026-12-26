package store

import (
	"context"
	"testing"
	"time"
)

func TestParseTimeseriesDays(t *testing.T) {
	cases := []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{"", DefaultTimeseriesDays, false},
		{"1", 1, false},
		{"30", 30, false},
		{"365", 365, false},
		{"0", 1, false},
		{"-4", 1, false},
		{"9999", MaxTimeseriesDays, false},
		{"abc", 0, true},
	}
	for _, c := range cases {
		got, err := ParseTimeseriesDays(c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseTimeseriesDays(%q): expected error", c.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseTimeseriesDays(%q): unexpected error %v", c.raw, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseTimeseriesDays(%q) = %d, want %d", c.raw, got, c.want)
		}
	}
}

func TestStatsTimeseries(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	today := now
	yesterday := now.AddDate(0, 0, -1)
	twoDaysAgo := now.AddDate(0, 0, -2)

	seed := func(key, event string, seen time.Time) {
		t.Helper()
		_, err := st.pool.Exec(ctx, `
			INSERT INTO activity (event_key, ledger, tx_hash, contract, event, payload, seen_at)
			VALUES ($1, 1, 'tx', 'escrow', $2, '{}'::jsonb, $3)`, key, event, seen)
		if err != nil {
			t.Fatalf("seed activity %s: %v", key, err)
		}
	}
	seed("a1", "term_released", today)
	seed("a2", "term_released", today)
	seed("a3", "term_disputed", today)
	seed("a4", "grant_created", today) // unrelated event must not be counted
	seed("b1", "term_refunded", yesterday)
	seed("b2", "term_released", yesterday)
	seed("c1", "term_refunded", twoDaysAgo)
	seed("c2", "term_refunded", twoDaysAgo)
	seed("c3", "term_refunded", twoDaysAgo)

	series, err := st.StatsTimeseries(ctx, 3)
	if err != nil {
		t.Fatalf("StatsTimeseries: %v", err)
	}
	if len(series) != 3 {
		t.Fatalf("series len = %d, want 3 (%+v)", len(series), series)
	}
	want := []TimeseriesPoint{
		{Date: twoDaysAgo.Format("2006-01-02"), Released: 0, Disputed: 0, Refunded: 3},
		{Date: yesterday.Format("2006-01-02"), Released: 1, Disputed: 0, Refunded: 1},
		{Date: today.Format("2006-01-02"), Released: 2, Disputed: 1, Refunded: 0},
	}
	for i, w := range want {
		if series[i] != w {
			t.Errorf("series[%d] = %+v, want %+v", i, series[i], w)
		}
	}

	// A one-day window returns just today's point.
	one, err := st.StatsTimeseries(ctx, 1)
	if err != nil {
		t.Fatalf("StatsTimeseries(1): %v", err)
	}
	if len(one) != 1 || one[0].Date != today.Format("2006-01-02") || one[0].Released != 2 || one[0].Disputed != 1 {
		t.Errorf("one-day series = %+v", one)
	}
}
