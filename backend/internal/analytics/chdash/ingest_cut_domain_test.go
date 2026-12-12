package chdash

import (
	"testing"
	"time"
)

// TestADayBuiltInTheOtherLsnDomainIsNeverClean (Phase 4 step 7, design §4A.14): reading a WAL-LSN
// watermark (a pre-cut test fixture's, Config.PreCutWatermark), a day built at a nanosecond ingest
// watermark would read "clean" forever (every WAL-LSN marker is below it) while WAL-LSN rows land on it;
// it must be stale, servable only within its freshness bound. Reading the ingest watermark (production),
// a day built at a WAL LSN is judged by its markers as usual, and so is a day built in the domain being
// read.
func TestADayBuiltInTheOtherLsnDomainIsNeverClean(t *testing.T) {
	const lsn, ns = uint64(1_492_900_000_000), uint64(1_760_000_000_000_000_000)
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	builtAt := now.Add(-time.Hour) // far past every freshness bound
	day := func(built, dirty uint64) DayMeta {
		return DayMeta{Day: now.Truncate(24 * time.Hour).Add(-24 * time.Hour), Found: true, TZ: "UTC", DefHash: "h",
			BuiltLSN: built, BuiltCommitTime: builtAt, DirtyLSN: dirty}
	}
	cases := []struct {
		name     string
		meta     DayMeta
		lsnRead  bool // the reader's watermark is in the WAL-LSN domain (a pre-cut fixture's)
		eligible bool
	}{
		{"WAL-LSN reader, day built at a WAL LSN, no newer marker", day(lsn, lsn-1), true, true},
		{"WAL-LSN reader, day built at an ingest watermark", day(ns, lsn), true, false},
		{"WAL-LSN reader, day built at an ingest watermark, no marker at all", day(ns, 0), true, false},
		{"ingest reader, day built at an ingest watermark, no newer marker", day(ns, ns-1), false, true},
		{"ingest reader, day built at a WAL LSN, no marker since", day(lsn, lsn-1), false, true},
		{"ingest reader, day built at a WAL LSN, a nanosecond marker since", day(lsn, ns), false, false},
	}
	for _, tc := range cases {
		v := evaluateDay(judgeDayDomain(tc.meta, tc.lsnRead), "UTC", "h", false, now, now)
		if v.Eligible != tc.eligible {
			t.Errorf("%s: eligible = %v (%s); want %v", tc.name, v.Eligible, v.Reason, tc.eligible)
		}
	}
}
