package store

import (
	"math"
	"testing"
	"time"
)

// These tests cover the cursor codec directly and need no database.

func TestInstitutionCursorRoundTripBoundaries(t *testing.T) {
	for _, reg := range []int64{0, 1, -1, math.MaxInt64, math.MinInt64} {
		for _, addr := range []string{"", "GABCDEF"} {
			gotReg, gotAddr, err := DecodeInstitutionCursor(encodeInstitutionCursor(Institution{RegisteredAt: reg, Address: addr}))
			if err != nil {
				t.Errorf("(%d, %q): %v", reg, addr, err)
				continue
			}
			if gotReg != reg || gotAddr != addr {
				t.Errorf("(%d, %q) round-tripped to (%d, %q)", reg, addr, gotReg, gotAddr)
			}
		}
	}
}

func TestGrantCursorRoundTripBoundaries(t *testing.T) {
	for _, id := range []int64{0, 1, math.MaxInt64, math.MinInt64} {
		got, err := DecodeGrantCursor(encodeCursorInt(id))
		if err != nil || got != id {
			t.Errorf("%d round-tripped to %d, %v", id, got, err)
		}
	}
}

func TestActivityCursorRoundTripBoundaries(t *testing.T) {
	times := []time.Time{
		{},
		time.Unix(0, 0).UTC(),
		// Postgres timestamps carry microseconds; losing them would skip rows.
		time.Date(2026, 12, 23, 12, 0, 0, 123456000, time.UTC),
		time.Date(2026, 12, 23, 12, 0, 0, 999999999, time.FixedZone("", 5*3600+1800)),
	}
	for _, ledger := range []int64{0, math.MaxInt64} {
		for _, seen := range times {
			gotLedger, gotSeen, err := DecodeActivityCursor(encodeActivityCursor(Activity{Ledger: ledger, SeenAt: seen}))
			if err != nil {
				t.Errorf("(%d, %v): %v", ledger, seen, err)
				continue
			}
			if gotLedger != ledger || !gotSeen.Equal(seen) {
				t.Errorf("(%d, %v) round-tripped to (%d, %v)", ledger, seen, gotLedger, gotSeen)
			}
		}
	}
}

func TestMalformedCursorsRejected(t *testing.T) {
	const ts = "2026-12-23T12:00:00Z"
	decoders := map[string]func(string) error{
		"institution": func(s string) error { _, _, err := DecodeInstitutionCursor(s); return err },
		"grant":       func(s string) error { _, err := DecodeGrantCursor(s); return err },
		"activity":    func(s string) error { _, _, err := DecodeActivityCursor(s); return err },
	}
	activityCursor := encodeCursor("7|" + ts)

	cases := []struct{ decoder, name, cursor string }{
		{"institution", "empty", ""},
		{"institution", "bad base64", "!!!!"},
		{"institution", "padded base64", "MS5HQQ=="},
		{"institution", "missing field", encodeCursor("1")},
		{"institution", "extra field", encodeCursor("1.GABC.GDEF")},
		{"institution", "leading separator", encodeCursor(".1.GABC")},
		{"institution", "wrong separator", encodeCursor("1|GABC")},
		{"institution", "non-numeric key", encodeCursor("x.GABC")},
		{"institution", "int64 overflow", encodeCursor("9223372036854775808.GABC")},

		{"grant", "empty", ""},
		{"grant", "bad base64", "!!!!"},
		{"grant", "truncated base64", encodeCursorInt(1234)[:5]},
		{"grant", "extra field", encodeCursor("1.2")},
		{"grant", "injected separator", encodeCursor("1|2")},
		{"grant", "injected SQL", encodeCursor("1 OR 1=1")},
		{"grant", "int64 overflow", encodeCursor("9223372036854775808")},

		{"activity", "empty", ""},
		{"activity", "bad base64", "!!!!"},
		{"activity", "truncated", activityCursor[:len(activityCursor)/2]},
		{"activity", "missing field", encodeCursor("7")},
		{"activity", "extra field", encodeCursor("7|" + ts + "|x")},
		{"activity", "injected separator", encodeCursor("7||" + ts)},
		{"activity", "non-numeric ledger", encodeCursor("x|" + ts)},
		{"activity", "bad timestamp", encodeCursor("7|yesterday")},
		{"activity", "int64 overflow", encodeCursor("9223372036854775808|" + ts)},
	}
	for _, c := range cases {
		t.Run(c.decoder+"/"+c.name, func(t *testing.T) {
			if err := decoders[c.decoder](c.cursor); err == nil {
				t.Errorf("cursor %q was accepted", c.cursor)
			}
		})
	}
}

// FuzzDecodeCursors feeds arbitrary strings to every decoder. None may panic,
// and whatever one accepts must survive being encoded and decoded again. Each
// input is tried both raw and as a base64 payload, so the fuzzer reaches the
// field parsers without first having to discover base64.
func FuzzDecodeCursors(f *testing.F) {
	for _, seed := range []string{
		"", "0", "1.GABC", "1.", "1.2.3", "|", "7|2026-12-23T12:00:00.123456Z",
		"7|2026-12-23T12:00:00+05:30", "9223372036854775807", "9223372036854775808",
		"!!!!", "MS5HQQ==", encodeCursorInt(77), "\x00\xff",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, cursor := range []string{s, encodeCursor(s)} {
			if reg, addr, err := DecodeInstitutionCursor(cursor); err == nil {
				reg2, addr2, err := DecodeInstitutionCursor(encodeInstitutionCursor(Institution{RegisteredAt: reg, Address: addr}))
				if err != nil || reg2 != reg || addr2 != addr {
					t.Errorf("institution (%d, %q) became (%d, %q), %v", reg, addr, reg2, addr2, err)
				}
			}
			if id, err := DecodeGrantCursor(cursor); err == nil {
				if id2, err := DecodeGrantCursor(encodeCursorInt(id)); err != nil || id2 != id {
					t.Errorf("grant %d became %d, %v", id, id2, err)
				}
			}
			if ledger, seen, err := DecodeActivityCursor(cursor); err == nil {
				ledger2, seen2, err := DecodeActivityCursor(encodeActivityCursor(Activity{Ledger: ledger, SeenAt: seen}))
				if err != nil || ledger2 != ledger || !seen2.Equal(seen) {
					t.Errorf("activity (%d, %v) became (%d, %v), %v", ledger, seen, ledger2, seen2, err)
				}
			}
		}
	})
}
