package store

import (
	"context"
	"fmt"
	"strconv"
)

// Timeseries bounds: the default covers a month of daily points; the cap keeps
// one request from scanning an unbounded slice of the activity table.
const (
	DefaultTimeseriesDays = 30
	MaxTimeseriesDays     = 365
)

// ParseTimeseriesDays validates the ?days= query parameter for
// GET /api/stats/timeseries. An unset value falls back to
// DefaultTimeseriesDays; a non-integer is rejected; out-of-range values are
// clamped into [1, MaxTimeseriesDays] rather than erroring.
func ParseTimeseriesDays(raw string) (int, error) {
	if raw == "" {
		return DefaultTimeseriesDays, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid days %q: must be an integer", raw)
	}
	if n < 1 {
		n = 1
	}
	if n > MaxTimeseriesDays {
		n = MaxTimeseriesDays
	}
	return n, nil
}

// TimeseriesPoint is one day of protocol activity: the number of released,
// disputed and refunded term events recorded on that UTC date.
type TimeseriesPoint struct {
	Date     string `json:"date"`
	Released int    `json:"released"`
	Disputed int    `json:"disputed"`
	Refunded int    `json:"refunded"`
}

// StatsTimeseries aggregates daily term-event counts from the read model's
// activity feed. Events are bucketed by the UTC date of seen_at, and the
// returned series is contiguous (oldest first) with zeros for days that had no
// matching event, so a chart can plot it without filling gaps.
func (s *Store) StatsTimeseries(ctx context.Context, days int) ([]TimeseriesPoint, error) {
	if days < 1 {
		days = DefaultTimeseriesDays
	}
	if days > MaxTimeseriesDays {
		days = MaxTimeseriesDays
	}
	rows, err := s.pool.Query(ctx, `
		WITH days AS (
			SELECT generate_series(
				(now() AT TIME ZONE 'UTC')::date - ($1::int - 1),
				(now() AT TIME ZONE 'UTC')::date,
				interval '1 day'
			)::date AS day
		)
		SELECT to_char(d.day, 'YYYY-MM-DD'),
		       COUNT(*) FILTER (WHERE a.event = 'term_released'),
		       COUNT(*) FILTER (WHERE a.event = 'term_disputed'),
		       COUNT(*) FILTER (WHERE a.event = 'term_refunded')
		FROM days d
		LEFT JOIN activity a
		  ON (a.seen_at AT TIME ZONE 'UTC')::date = d.day
		 AND a.event IN ('term_released', 'term_disputed', 'term_refunded')
		GROUP BY d.day
		ORDER BY d.day ASC`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TimeseriesPoint, 0, days)
	for rows.Next() {
		var p TimeseriesPoint
		if err := rows.Scan(&p.Date, &p.Released, &p.Disputed, &p.Refunded); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
