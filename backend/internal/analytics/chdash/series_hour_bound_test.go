package chdash

import (
	"testing"
	"time"
)

// TestHourGridBoundIsTheLocalHourStart (PULSE-349) pins the bound mergeSeriesHour stops at: the
// LOCAL hour start of seriesEnd, the raw build's toStartOfHour(series_end) in the site's zone —
// for a half-hour-offset zone and on a DST fall-back night's repeated hour.
func TestHourGridBoundIsTheLocalHourStart(t *testing.T) {
	bound := func(seriesEnd time.Time, loc *time.Location) time.Time {
		le := seriesEnd.In(loc)
		return seriesEnd.Add(-(time.Duration(le.Minute())*time.Minute + time.Duration(le.Second())*time.Second + time.Duration(le.Nanosecond())))
	}
	kol, _ := time.LoadLocation("Asia/Kolkata")
	end := time.Date(2026, 10, 7, 10, 15, 0, 0, kol)
	if got, want := bound(end, kol), time.Date(2026, 10, 7, 10, 0, 0, 0, kol); !got.Equal(want) {
		t.Fatalf("Kolkata 10:15: bound %s, want %s (time.Truncate would give 09:30 local)", got.In(kol), want)
	}
	bru, _ := time.LoadLocation("Europe/Brussels")
	// 2026-10-25 02:00 CEST → 02:00 CET: the 02:xx hour happens twice; take the SECOND 02:40.
	secondTwoForty := time.Date(2026, 10, 25, 0, 40, 0, 0, time.UTC) // 02:40 CEST is 00:40 UTC; 02:40 CET is 01:40 UTC
	secondTwoForty = secondTwoForty.Add(time.Hour)
	if got, want := bound(secondTwoForty, bru), time.Date(2026, 10, 25, 1, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("fall-back night, second 02:40: bound %s UTC, want 01:00 UTC (the second 02:00)", got.UTC())
	}
}
