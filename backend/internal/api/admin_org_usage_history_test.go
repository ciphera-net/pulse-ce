//go:build !community

package api

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

func historyMonths(h []usageHistoryMonth) []string {
	out := make([]string, len(h))
	for i, m := range h {
		out[i] = m.Month
	}
	return out
}

func month(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }

// TestUsageHistoryRangeIsTwelveUTCCalendarMonths: the range ends with the current UTC month, whatever the zone of
// "now", and starts eleven months before it.
func TestUsageHistoryRangeIsTwelveUTCCalendarMonths(t *testing.T) {
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Skipf("zone data: %v", err)
	}
	for _, tc := range []struct {
		name       string
		now        time.Time
		start, end time.Time
	}{
		{"late in a month", time.Date(2026, 11, 27, 23, 40, 0, 0, time.UTC), month(2025, 12), month(2026, 12)},
		// 00:30 on 1 December in Brussels is still November in UTC: the history follows the billing window, not the
		// reader's clock.
		{"just past midnight east of UTC", time.Date(2026, 12, 1, 0, 30, 0, 0, brussels), month(2025, 12), month(2026, 12)},
		{"across a year", time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC), month(2026, 2), month(2027, 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end := usageHistoryRange(tc.now)
			if !start.Equal(tc.start) || !end.Equal(tc.end) {
				t.Errorf("usageHistoryRange(%s) = [%s, %s), want [%s, %s)", tc.now, start, end, tc.start, tc.end)
			}
		})
	}
}

// TestUsageHistoryFill pins what the history shows: every month counted or zero, oldest first, the current one
// partial, nothing before the team existed unless it holds events.
//
// MUTATION CHECK: drop the leading-month skip and "a team created in August" starts in December; key the months by
// converting to UTC and "a month decoded east of UTC" moves its events to the month before.
func TestUsageHistoryFill(t *testing.T) {
	now := time.Date(2026, 11, 27, 23, 40, 0, 0, time.UTC)
	created := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)

	t.Run("a team created in August", func(t *testing.T) {
		h := usageHistoryFill(now, &created, []database.OrgMonthEvents{
			{Month: month(2026, 9), Events: 5},
			{Month: month(2026, 11), Events: 7},
		})
		want := []string{"2026-08", "2026-09", "2026-10", "2026-11"}
		if got := historyMonths(h); len(got) != len(want) || got[0] != want[0] || got[len(got)-1] != want[len(want)-1] {
			t.Fatalf("months = %v, want %v", got, want)
		}
		events := []int64{0, 5, 0, 7}
		for i, m := range h {
			if m.Events != events[i] {
				t.Errorf("%s: %d events, want %d", m.Month, m.Events, events[i])
			}
			if m.Partial != (m.Month == "2026-11") {
				t.Errorf("%s: partial = %v, want it only on the current month", m.Month, m.Partial)
			}
		}
		if h[0].Start != "2026-08-01T00:00:00Z" || h[0].End != "2026-09-01T00:00:00Z" {
			t.Errorf("August's bounds = [%s, %s)", h[0].Start, h[0].End)
		}
	})

	t.Run("events older than the team's creation are kept", func(t *testing.T) {
		later := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
		h := usageHistoryFill(now, &later, []database.OrgMonthEvents{{Month: month(2026, 9), Events: 3}})
		if got := historyMonths(h); len(got) != 3 || got[0] != "2026-09" || h[0].Events != 3 {
			t.Fatalf("months = %v (%+v), want September first with its 3 events", got, h)
		}
	})

	t.Run("no creation date keeps the whole range", func(t *testing.T) {
		if got := usageHistoryFill(now, nil, nil); len(got) != usageHistoryMonths || got[0].Month != "2025-12" {
			t.Fatalf("months = %v, want twelve from 2025-12", historyMonths(got))
		}
	})

	t.Run("a team older than the range shows all twelve", func(t *testing.T) {
		old := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
		if got := usageHistoryFill(now, &old, nil); len(got) != usageHistoryMonths {
			t.Fatalf("months = %v, want twelve", historyMonths(got))
		}
	})

	t.Run("a team created this month shows this month only", func(t *testing.T) {
		fresh := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
		got := usageHistoryFill(now, &fresh, nil)
		if len(got) != 1 || got[0].Month != "2026-11" || !got[0].Partial || got[0].Events != 0 {
			t.Fatalf("history = %+v, want November alone, partial, 0", got)
		}
	})

	t.Run("a month decoded east of UTC keeps its events", func(t *testing.T) {
		east := time.FixedZone("UTC+1", 3600)
		h := usageHistoryFill(now, nil, []database.OrgMonthEvents{{Month: time.Date(2026, 11, 1, 0, 0, 0, 0, east), Events: 4}})
		last := h[len(h)-1]
		if last.Month != "2026-11" || last.Events != 4 || h[len(h)-2].Events != 0 {
			t.Fatalf("November = %+v, October = %+v; want November's 4 events in November", last, h[len(h)-2])
		}
	})
}
