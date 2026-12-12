package api

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// PULSE-339: per-day state answers whole site-local days only. A rolling window (the live
// ?minutes= view, "1h", "24h") starts mid-day; answered from state it became every whole day it
// touched — measured 06-10-2026, the largest site's 5-minute live list cards were answered with two
// whole days on every poll between its local midnight and UTC midnight.
//
// Mutation: drop the daystateWholeDays call from daystateRangeShapeOK and the rolling-window cases
// fail; drop its start check and every rolling case fails; drop its end checks and the preset /
// end_date cases fail.
func TestDaystateServesWholeSiteLocalDaysOnly(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 4, 6, 0, 0, 0, 0, loc) // a past day, so "Today alone" never decides a case
	now := time.Date(2026, 4, 20, 13, 0, 0, 0, loc)
	endOf := func(d time.Time) time.Time { return d.AddDate(0, 0, 1).Add(-time.Microsecond) }

	for _, tc := range []struct {
		name       string
		start, end time.Time
		want       bool
	}{
		{"yesterday preset (midnight .. day + 24h - 1us)", day, endOf(day), true},
		{"seven day preset", day, endOf(day.AddDate(0, 0, 6)), true},
		{"exclusive midnight end", day, day.AddDate(0, 0, 1), true},
		{"start_date to now, now in today", day, now, true},
		// The live window as the request path builds it: two UTC instants, five minutes apart,
		// shortly after the site's local midnight and before UTC midnight.
		{"live 5-minute window after the site's midnight", time.Date(2026, 4, 6, 22, 12, 0, 0, time.UTC), time.Date(2026, 4, 6, 22, 17, 0, 0, time.UTC), false},
		{"1h rolling window across the site's midnight", day.Add(-30 * time.Minute), day.Add(30 * time.Minute), false},
		{"24h rolling window", day.Add(13 * time.Hour), day.AddDate(0, 0, 1).Add(13 * time.Hour), false},
		{"midnight start, mid-day end in the past", day, day.Add(13 * time.Hour), false},
		// As the request path builds them NOW: end = now passes the end check, so only the start
		// check refuses them.
		{"24h rolling window ending now", now.Add(-24 * time.Hour), now, false},
		{"live 5-minute window ending now", now.Add(-5 * time.Minute), now, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := daystateWholeDays(tc.start, tc.end, loc, now); got != tc.want {
				t.Fatalf("daystateWholeDays = %v, want %v", got, tc.want)
			}
			if !tc.want && daystateRangeShapeOK(database.PageFilters{}, true, "day", tc.start, tc.end, loc) {
				t.Fatal("daystateRangeShapeOK accepted a range per-day state cannot answer")
			}
		})
	}
	if !daystateRangeShapeOK(database.PageFilters{}, true, "hour", day, endOf(day), loc) {
		t.Fatal("a closed single day (the yesterday view) must stay eligible")
	}
}

// DaystateDays reads a UTC instant's calendar date in the site's zone: 22:12 UTC on 06-04 is 02:12
// on 07-04 in Asia/Tbilisi, so the day it starts is 07-04, not 06-04.
//
// Mutation: take Y/M/D from start instead of start.In(loc) in DaystateDays and this fails.
func TestDaystateDaysReadsTheInstantInTheSiteZone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 4, 6, 22, 12, 0, 0, time.UTC)
	days := chdash.DaystateDays(start, start.Add(5*time.Minute), loc)
	want := time.Date(2026, 4, 7, 0, 0, 0, 0, loc)
	if len(days) != 1 || !days[0].Equal(want) {
		t.Fatalf("DaystateDays = %v, want [%v]", days, want)
	}
}
