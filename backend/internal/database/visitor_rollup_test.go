package database

import (
	"testing"
	"time"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

// TestVisitRollupArmsAlignedHistoricalRange: start is site-local midnight, end is the
// inclusive end of a day strictly before today — entirely closed, no live arm at all.
func TestVisitRollupArmsAlignedHistoricalRange(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 15, 0, 0, 0, loc)
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, loc)
	end := time.Date(2026, 9, 8, 0, 0, 0, 0, loc).Add(-time.Nanosecond) // end of 2026-09-07

	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)

	if !closedFrom.Equal(start) {
		t.Errorf("closedFrom = %s, want %s", closedFrom, start)
	}
	// closedTo is bounded by the REQUEST's own end (2026-09-08), not by "today" — a
	// historical range must never sum rollup days the caller did not ask for.
	wantClosedTo := time.Date(2026, 9, 8, 0, 0, 0, 0, loc)
	if !closedTo.Equal(wantClosedTo) {
		t.Errorf("closedTo = %s, want %s (the day after the request's own end)", closedTo, wantClosedTo)
	}
	if !live[0].empty() {
		t.Errorf("live[0] = %+v, want empty (no partial first day — start is aligned)", live[0])
	}
	if !live[1].empty() {
		t.Errorf("live[1] = %+v, want empty (range does not reach today)", live[1])
	}
}

// TestVisitRollupArmsAlignedRangeIncludingToday: a "30 days" style range whose end is now —
// closed days cover everything before today, live arm 1 covers today only.
func TestVisitRollupArmsAlignedRangeIncludingToday(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 15, 30, 0, 0, loc)
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, loc)
	end := now

	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)

	if !closedFrom.Equal(start) {
		t.Errorf("closedFrom = %s, want %s", closedFrom, start)
	}
	wantToday := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	if !closedTo.Equal(wantToday) {
		t.Errorf("closedTo = %s, want %s", closedTo, wantToday)
	}
	if !live[0].empty() {
		t.Errorf("live[0] = %+v, want empty", live[0])
	}
	if live[1].empty() {
		t.Fatal("live[1] is empty, want today's partial window")
	}
	if !live[1].from.Equal(wantToday) || !live[1].to.Equal(end) {
		t.Errorf("live[1] = %+v, want [%s, %s]", live[1], wantToday, end)
	}
}

// TestVisitRollupArmsTodayOnly: period=today — start IS today's midnight (aligned), so no
// day is closed at all; the entire range is the single live "today" arm.
func TestVisitRollupArmsTodayOnly(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 9, 0, 0, 0, loc)
	todayStart := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)

	closedFrom, closedTo, live := visitRollupArms(todayStart, now, loc, now)

	if closedFrom.Before(closedTo) {
		t.Errorf("closed window [%s,%s) is non-empty, want empty — today cannot be closed", closedFrom, closedTo)
	}
	if live[0].empty() != true {
		t.Errorf("live[0] = %+v, want empty (start is aligned)", live[0])
	}
	if live[1].empty() {
		t.Fatal("live[1] is empty, want today's window")
	}
	if !live[1].from.Equal(todayStart) || !live[1].to.Equal(now) {
		t.Errorf("live[1] = %+v, want [%s,%s]", live[1], todayStart, now)
	}
}

// TestVisitRollupArmsFloorClampedMidDayHistorical: the VisitorRangeFloor clamp lands
// mid-day (the identity epoch, 11:17:46 UTC) and the range ends before today — the clamp's
// own day must be live (arm 0), the rest of the range closed, and arm 1 empty.
func TestVisitRollupArmsFloorClampedMidDayHistorical(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, loc)
	start := time.Date(2026, 8, 26, 11, 17, 46, 0, loc) // VisitorIdentityEpoch
	end := time.Date(2026, 9, 1, 0, 0, 0, 0, loc).Add(-time.Nanosecond)

	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)

	wantClosedFrom := time.Date(2026, 8, 27, 0, 0, 0, 0, loc)
	if !closedFrom.Equal(wantClosedFrom) {
		t.Errorf("closedFrom = %s, want %s (the day AFTER the clamped partial day)", closedFrom, wantClosedFrom)
	}
	// closedTo is bounded by the request's own end (2026-09-01), not "today" (2026-10-01).
	wantClosedTo := time.Date(2026, 9, 1, 0, 0, 0, 0, loc)
	if !closedTo.Equal(wantClosedTo) {
		t.Errorf("closedTo = %s, want %s", closedTo, wantClosedTo)
	}
	if live[0].empty() {
		t.Fatal("live[0] is empty, want the clamped partial day")
	}
	wantArm0End := time.Date(2026, 8, 27, 0, 0, 0, 0, loc).Add(-time.Nanosecond)
	if !live[0].from.Equal(start) || !live[0].to.Equal(wantArm0End) {
		t.Errorf("live[0] = %+v, want [%s, %s]", live[0], start, wantArm0End)
	}
	if !live[1].empty() {
		t.Errorf("live[1] = %+v, want empty (range does not reach today)", live[1])
	}
}

// TestVisitRollupArmsFloorClampedAndReachesToday: the hardest case — a period=all request
// on an old site: start is the floor-clamped mid-day instant, end is now. Both live arms
// are non-empty, and the closed window covers everything strictly between them.
func TestVisitRollupArmsFloorClampedAndReachesToday(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 8, 0, 0, 0, loc)
	start := time.Date(2026, 8, 26, 11, 17, 46, 0, loc)
	end := now

	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)

	wantClosedFrom := time.Date(2026, 8, 27, 0, 0, 0, 0, loc)
	wantClosedTo := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	if !closedFrom.Equal(wantClosedFrom) || !closedTo.Equal(wantClosedTo) {
		t.Errorf("closed window = [%s,%s), want [%s,%s)", closedFrom, closedTo, wantClosedFrom, wantClosedTo)
	}
	if live[0].empty() || live[1].empty() {
		t.Fatalf("both live arms must be non-empty: live=%+v", live)
	}
	if !live[0].from.Equal(start) {
		t.Errorf("live[0].from = %s, want %s", live[0].from, start)
	}
	if !live[1].to.Equal(end) {
		t.Errorf("live[1].to = %s, want %s", live[1].to, end)
	}
	// The two arms must never overlap or double-cover a timestamp.
	if !live[0].to.Before(live[1].from) {
		t.Errorf("live arms overlap: live[0].to=%s is not before live[1].from=%s", live[0].to, live[1].from)
	}
}

// TestVisitRollupArmsRollingWindowWithinToday pins the `minutes=` rolling-window case
// (internal/api/visitors.go resolveVisitorScope): a non-aligned start AND end, both inside
// today. The whole thing must be ONE effective live window with nothing closed, even
// though the general algorithm computes it via two code paths (arm 0's "partial first
// day" and arm 1's "today onward" can legitimately coincide).
func TestVisitRollupArmsRollingWindowWithinToday(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 10, 0, 0, 0, loc)
	start := now.Add(-37 * time.Minute)
	end := now

	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)
	if closedFrom.Before(closedTo) {
		t.Errorf("closed window is non-empty (%s,%s) for a window entirely inside today", closedFrom, closedTo)
	}
	// Every instant in [start, end] must be covered by at least one live arm.
	covered := func(ts time.Time) bool {
		return (!live[0].empty() && !ts.Before(live[0].from) && !ts.After(live[0].to)) ||
			(!live[1].empty() && !ts.Before(live[1].from) && !ts.After(live[1].to))
	}
	for _, probe := range []time.Time{start, start.Add(10 * time.Minute), end} {
		if !covered(probe) {
			t.Errorf("instant %s is not covered by either live arm (live=%+v)", probe, live)
		}
	}
}

// TestVisitRollupArmsRollingWindowCrossingMidnight: `minutes=1440` requested at 00:30 spans
// the END of yesterday (a full day, read live as arm 0) and the first 30 minutes of today
// (arm 1) — nothing is closed, because no FULL day exists between a non-aligned start and
// "today".
func TestVisitRollupArmsRollingWindowCrossingMidnight(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 0, 30, 0, 0, loc)
	start := now.Add(-24 * time.Hour) // yesterday 00:30
	end := now

	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)
	if closedFrom.Before(closedTo) {
		t.Errorf("closed window is non-empty (%s,%s), want empty — no full closed day exists here", closedFrom, closedTo)
	}
	if live[0].empty() || live[1].empty() {
		t.Fatalf("both arms should be non-empty: live=%+v", live)
	}
	wantArm0End := time.Date(2026, 10, 1, 0, 0, 0, 0, loc).Add(-time.Nanosecond)
	if !live[0].from.Equal(start) || !live[0].to.Equal(wantArm0End) {
		t.Errorf("live[0] = %+v, want [%s,%s]", live[0], start, wantArm0End)
	}
	wantArm1Start := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	if !live[1].from.Equal(wantArm1Start) || !live[1].to.Equal(end) {
		t.Errorf("live[1] = %+v, want [%s,%s]", live[1], wantArm1Start, end)
	}
}

// TestVisitRollupArmsDSTFallBack pins the split against a real non-UTC, DST-crossing zone
// (Europe/Brussels, last Sunday of October 2026 — a 25-hour site-local day), matching the
// writer's own DST fixture day so both sides of PULSE-182 are tested against the same
// calendar edge.
func TestVisitRollupArmsDSTFallBack(t *testing.T) {
	loc := mustLoc(t, "Europe/Brussels")
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, loc) // the day AFTER the fall-back day
	start := time.Date(2026, 10, 25, 0, 0, 0, 0, loc)
	end := time.Date(2026, 10, 26, 0, 0, 0, 0, loc).Add(-time.Nanosecond)

	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)
	if !closedFrom.Equal(start) {
		t.Errorf("closedFrom = %s, want %s", closedFrom, start)
	}
	wantClosedTo := time.Date(2026, 10, 26, 0, 0, 0, 0, loc)
	if !closedTo.Equal(wantClosedTo) {
		t.Errorf("closedTo = %s, want %s", closedTo, wantClosedTo)
	}
	if !live[0].empty() || !live[1].empty() {
		t.Errorf("both arms should be empty for a wholly-closed, aligned historical day: live=%+v", live)
	}
	// The DST day itself must be exactly 25 hours wide in UTC.
	if got := closedTo.Sub(start); got != 25*time.Hour {
		t.Errorf("the fall-back day's UTC span = %s, want 25h", got)
	}
}

// TestVisitRollupArmsClosedWindowNeverExceedsTheRequestedEnd is a regression pin: a
// historical range covering only the FIRST of many rolled-up days must bound closedTo at
// that one day, never at "today" — the bug this guards against summed every rolled-up day
// through yesterday regardless of what the caller asked for, which a single-day-fixture
// unit test alone did not catch (it asserted the buggy value).
func TestVisitRollupArmsClosedWindowNeverExceedsTheRequestedEnd(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, loc)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, loc)
	end := time.Date(2026, 8, 2, 0, 0, 0, 0, loc).Add(-time.Nanosecond) // exactly ONE day

	closedFrom, closedTo, _ := visitRollupArms(start, end, loc, now)
	wantClosedTo := time.Date(2026, 8, 2, 0, 0, 0, 0, loc)
	if !closedFrom.Equal(start) {
		t.Errorf("closedFrom = %s, want %s", closedFrom, start)
	}
	if !closedTo.Equal(wantClosedTo) {
		t.Errorf("closedTo = %s, want %s — a ONE-DAY request must not reach toward today", closedTo, wantClosedTo)
	}
}

func TestDisabledVisitRangeIsNeverSatisfiable(t *testing.T) {
	r := disabledVisitRange(time.Now())
	if !r.empty() {
		t.Error("disabledVisitRange().empty() = false, want true")
	}
}
