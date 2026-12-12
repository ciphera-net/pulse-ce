package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * GetTimeSeriesStats must return exactly the days it was asked for.
// *
// * Its day_series is bounded by ($3 AT TIME ZONE tz)::date — the calendar day
// * CONTAINING the end instant — so the caller's contract is that endDate is an
// * inclusive instant inside the last requested day. A caller passing the start
// * of the following day, or an instant that ROUNDS to it, gets an extra day of
// * real data back.
// *
// * That is not hypothetical. parseDateRangeExport built the boundary as
// * to.Add(24h - time.Nanosecond), and a Postgres timestamp holds microseconds
// * and rounds: 23:59:59.999999999 was stored as the next day at 00:00:00. On
// * production, 07-08-2026, export/daily for 2026-08-01..2026-08-02 returned
// * three rows while /stats over the identical range returned the correct
// * two-day total.
// *
// * Two properties of this fixture are load-bearing:
// *
// *   1. The range ends in the PAST. The query clamps its series with
// *      LEAST(..., NOW()::date), which absorbs an overshoot on any range ending
// *      today — which is every range the dashboard normally asks for, and why
// *      this survived unnoticed. A range ending today cannot fail this test.
// *
// *   2. No events are seeded. The row count comes from day_series LEFT JOINed
// *      to the data, so the number of rows is a property of the bound alone.
// *      Seeding traffic would test the join instead of the boundary.
// *
// * A live database is required: the rounding happens in Postgres, so no mocked
// * store can reproduce it.
func TestTimeSeriesDayBoundaryDoesNotOvershoot(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	today := time.Now().UTC().Truncate(24 * time.Hour)

	for _, tc := range []struct {
		name      string
		startDays int // days before today, inclusive
		endDays   int // days before today, inclusive; must be >= 1
		wantDays  int
	}{
		{"three days ending four days ago", 6, 4, 3},
		{"single day", 3, 3, 1},
		{"a week ending yesterday", 7, 1, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from := today.AddDate(0, 0, -tc.startDays)
			lastDay := today.AddDate(0, 0, -tc.endDays)

			// * The boundary exactly as parseDateRangeExport builds it. Change the
			// * unit here to a nanosecond and this test goes red, which is the
			// * point of stating it inline rather than importing the handler.
			end := lastDay.Add(24*time.Hour - time.Microsecond)

			stats, err := c.GetTimeSeriesStats(context.Background(), site.ID, from, end, "day", nil, "UTC")
			if err != nil {
				t.Fatalf("time series stats: %v", err)
			}

			if len(stats) != tc.wantDays {
				got := make([]string, 0, len(stats))
				for _, s := range stats {
					got = append(got, s.Date.Format("2006-01-02"))
				}
				t.Fatalf("got %d days %v for %s..%s, want %d — an extra trailing day means the end bound rounded into the next date",
					len(stats), got, from.Format("2006-01-02"), lastDay.Format("2006-01-02"), tc.wantDays)
			}

			first := stats[0].Date.UTC().Format("2006-01-02")
			last := stats[len(stats)-1].Date.UTC().Format("2006-01-02")
			if first != from.Format("2006-01-02") {
				t.Errorf("first day = %s, want %s", first, from.Format("2006-01-02"))
			}
			if last != lastDay.Format("2006-01-02") {
				t.Errorf("last day = %s, want %s — the series must not extend past the requested end", last, lastDay.Format("2006-01-02"))
			}
		})
	}
}
