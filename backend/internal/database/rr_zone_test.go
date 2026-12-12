package database_test

import (
	"testing"
	"time"
)

// TestRRZoneForAlwaysFindsASafeZone: at every quarter hour of a winter and a summer day, rrZoneFor
// returns a zone whose local time is inside [rrSafeFrom, rrSafeUntil), and Europe/Brussels whenever
// Brussels itself is. Pure: no database, runs in the unit step.
func TestRRZoneForAlwaysFindsASafeZone(t *testing.T) {
	t.Setenv(rrTZOverrideEnv, "")
	bru := rrMustLoadLocation(rrDefaultTZ)
	for _, day := range []time.Time{time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC)} {
		for step := time.Duration(0); step < 24*time.Hour; step += 15 * time.Minute {
			now := day.Add(step)
			tz := rrZoneFor(now)
			d := rrSinceLocalMidnight(now, rrMustLoadLocation(tz))
			if d < rrSafeFrom || d >= rrSafeUntil {
				t.Errorf("%s: rrZoneFor = %s, local %s, outside [%s, %s)", now.Format(time.RFC3339), tz, d, rrSafeFrom, rrSafeUntil)
			}
			bd := rrSinceLocalMidnight(now, bru)
			if bruSafe := bd >= rrSafeFrom && bd < rrSafeUntil && rrOffsetStable(now, bru); bruSafe != (tz == rrDefaultTZ) {
				t.Errorf("%s: Brussels local %s (safe=%v) but rrZoneFor = %s", now.Format(time.RFC3339), bd, bruSafe, tz)
			}
		}
	}
	// The night that failed: 22:26 UTC on 11-10-2026, 00:26 in Brussels.
	if tz := rrZoneFor(time.Date(2026, 10, 11, 22, 26, 0, 0, time.UTC)); tz == rrDefaultTZ {
		t.Fatalf("rrZoneFor kept %s at 00:26 local, the window that seeded future-dated fixtures", tz)
	}
	t.Setenv(rrTZOverrideEnv, "Asia/Tokyo")
	if tz := rrZoneFor(time.Now()); tz != "Asia/Tokyo" {
		t.Fatalf("%s did not force the zone: got %s", rrTZOverrideEnv, tz)
	}
}

// TestRRZoneForAvoidsADSTTransitionInTheFixtureSpan: no zone is picked while one of the days a test
// may seed (rrFixtureSpanDays back through tomorrow) has 23 or 25 hours there. Pipeline 6/2992 ran
// TestCHDashboardSessionCrossingSiteLocalMidnight in Brussels at 13:20 UTC on 29-10-2026, four days
// after its fall-back, and the two paths' hour grids disagreed (49 buckets against 48). Hourly
// across both 2026 Brussels transitions and the spans after them, every pick is inside the safe
// window and keeps one offset, and Brussels is picked again once its span is clear.
//
// MUTATION CHECK: drop rrOffsetStable from rrZoneFor's safe() → the 29-10 13:20 case and the sweep fail.
func TestRRZoneForAvoidsADSTTransitionInTheFixtureSpan(t *testing.T) {
	t.Setenv(rrTZOverrideEnv, "")
	bru := rrMustLoadLocation(rrDefaultTZ)
	failed := time.Date(2026, 10, 29, 13, 20, 0, 0, time.UTC)
	if tz := rrZoneFor(failed); tz == rrDefaultTZ {
		t.Fatalf("rrZoneFor kept %s at %s, four days after its fall-back", tz, failed.Format(time.RFC3339))
	}
	// Control: the stability check alone does not exclude Brussels (mid-January, 16:00 local).
	if tz := rrZoneFor(time.Date(2026, 1, 15, 15, 0, 0, 0, time.UTC)); tz != rrDefaultTZ {
		t.Fatalf("rrZoneFor = %s on a day with no transition near, want %s", tz, rrDefaultTZ)
	}
	sawBrussels := false
	for _, w := range []struct{ from, to time.Time }{
		{time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 4, 25, 0, 0, 0, 0, time.UTC)},
		{time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)},
	} {
		for now := w.from; now.Before(w.to); now = now.Add(time.Hour) {
			tz := rrZoneFor(now)
			loc := rrMustLoadLocation(tz)
			if d := rrSinceLocalMidnight(now, loc); d < rrSafeFrom || d >= rrSafeUntil {
				t.Errorf("%s: rrZoneFor = %s, local %s, outside [%s, %s)", now.Format(time.RFC3339), tz, d, rrSafeFrom, rrSafeUntil)
			}
			if !rrOffsetStable(now, loc) {
				t.Errorf("%s: rrZoneFor = %s, which changes offset inside the fixture span", now.Format(time.RFC3339), tz)
			}
			if tz == rrDefaultTZ {
				sawBrussels = true
			}
		}
	}
	if !sawBrussels {
		t.Error("rrZoneFor never picked Brussels across either window, not even once its span was clear")
	}
	if rrOffsetStable(failed, bru) {
		t.Error("control: rrOffsetStable reports Brussels stable four days after its fall-back")
	}
}
