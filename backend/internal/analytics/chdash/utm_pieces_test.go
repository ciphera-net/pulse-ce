package chdash

import (
	"errors"
	"testing"
	"time"
)

// utmPieces plans the UTM breakdown's read in pieces (GetUTMDimensionCH over DASHBOARD_CH_MAX_ROWS in one read): whole
// site-local days packed under the cap, covering the range whole and without overlap.
//
// MUTATIONS: drop the per-day refusal (the "a day over the cap" case plans a piece over the cap); start every piece at
// its first day (the first piece no longer starts at the range's start); end a piece at its own last day (a day with
// no rows between two pieces falls outside both).
func TestUTMPieces(t *testing.T) {
	bru, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	day := func(d int) time.Time { return time.Date(2026, time.October, d, 0, 0, 0, 0, bru) }
	// 24 to 27 October 2026 in Brussels: the 25th has 25 hours (the clocks go back).
	start := day(24).Add(9 * time.Hour)
	end := day(28).Add(-time.Microsecond)

	covers := func(t *testing.T, pieces []utmPiece) {
		t.Helper()
		if len(pieces) == 0 || !pieces[0].start.Equal(start) || !pieces[len(pieces)-1].end.Equal(end) {
			t.Fatalf("pieces %v do not run from %s to %s", pieces, start, end)
		}
		for i := 1; i < len(pieces); i++ {
			if !pieces[i-1].end.Add(time.Microsecond).Equal(pieces[i].start) {
				t.Fatalf("piece %d ends %s, piece %d starts %s: a gap or an overlap", i-1, pieces[i-1].end, i, pieces[i].start)
			}
			if s := pieces[i].start.In(bru); s.Hour() != 0 || s.Minute() != 0 || s.Second() != 0 || s.Nanosecond() != 0 {
				t.Fatalf("piece %d starts at %s, not a Brussels midnight", i, s)
			}
		}
	}

	t.Run("under the cap: one piece, the whole range", func(t *testing.T) {
		pieces, err := utmPieces(map[string]int64{"2026-10-24": 3, "2026-10-26": 3}, bru, start, end, 10)
		if err != nil || len(pieces) != 1 {
			t.Fatalf("err = %v, pieces = %v; want one", err, pieces)
		}
		covers(t, pieces)
	})
	t.Run("over it: pieces of whole days, an empty day inside a piece", func(t *testing.T) {
		pieces, err := utmPieces(map[string]int64{"2026-10-24": 6, "2026-10-25": 5, "2026-10-27": 4}, bru, start, end, 10)
		if err != nil || len(pieces) != 2 {
			t.Fatalf("err = %v, pieces = %v; want two", err, pieces)
		}
		covers(t, pieces)
		// 24th alone (6, and 6+5 is over 10), then the 25th to the 27th (5 + 0 + 4).
		if !pieces[1].start.Equal(day(25)) {
			t.Fatalf("the second piece starts %s, want the 25th's midnight", pieces[1].start)
		}
	})
	t.Run("a day over the cap on its own: the guard's refusal", func(t *testing.T) {
		_, err := utmPieces(map[string]int64{"2026-10-24": 2, "2026-10-25": 11}, bru, start, end, 10)
		if !errors.Is(err, ErrTooManyRows) {
			t.Fatalf("err = %v, want ErrTooManyRows", err)
		}
	})
}
