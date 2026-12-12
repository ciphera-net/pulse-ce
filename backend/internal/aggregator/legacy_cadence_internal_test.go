package aggregator

// White-box tests (package aggregator, not aggregator_test) for PR-3's cadence decisions —
// legacyAggregatorDuePolicy, filterDueJobs and buildJobs' isToday/isHeal bookkeeping. All of
// these are pure and DB-free (an injected `now`, fabricated state, no SQL), mirroring
// rollup_writer_internal_test.go's TestRollupDuePolicy* tests for the dashboard-rollups writer's
// own throttle.

import (
	"database/sql"
	"fmt"
	"math"
	"testing"
	"time"
)

// TestLegacyAggregatorDuePolicyTodayAlwaysDue pins that today carries NO throttle at all,
// however stale or fresh its last write was — unchanged from the behaviour before this file
// existed. The unchanged-row guard (PULSE-213) is what keeps an unchanged today row cheap, not
// a due-ness gate.
func TestLegacyAggregatorDuePolicyTodayAlwaysDue(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

	never := sql.NullTime{}
	if !legacyAggregatorDuePolicy(now, never, true, false, time.Time{}, 0) {
		t.Errorf("today, never written: due=false, want true")
	}

	justWritten := sql.NullTime{Time: now.Add(-1 * time.Second), Valid: true}
	if !legacyAggregatorDuePolicy(now, justWritten, true, false, time.Time{}, 0) {
		t.Errorf("today, written 1s ago: due=false, want true — today has no throttle")
	}
}

// TestLegacyAggregatorDuePolicyClosedDayNeverWritten pins decision D3's "no row = always due" —
// matching rollup_state's own "NULL computed_at means never written" convention
// (migrations/207_dashboard_rollups.sql).
func TestLegacyAggregatorDuePolicyClosedDayNeverWritten(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	if !legacyAggregatorDuePolicy(now, sql.NullTime{}, false, false, time.Time{}, 0) {
		t.Errorf("closed day, never written: due=false, want true")
	}
}

// TestLegacyAggregatorDuePolicyClosedDayThirtyMinuteInterval pins D3's exact threshold: a closed
// day is not due until legacyClosedDayInterval (30 minutes) has elapsed since its last write, and
// IS due at exactly that boundary and beyond.
//
// MUTATION CHECK: change `>=` to `>` in legacyAggregatorDuePolicy and the "exactly 30m" case
// below fails.
func TestLegacyAggregatorDuePolicyClosedDayThirtyMinuteInterval(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		age  time.Duration
		want bool
	}{
		{"29 minutes", 29 * time.Minute, false},
		{"exactly 30 minutes", legacyClosedDayInterval, true},
		{"31 minutes", 31 * time.Minute, true},
		{"2 hours", 2 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lw := sql.NullTime{Time: now.Add(-tc.age), Valid: true}
			if got := legacyAggregatorDuePolicy(now, lw, false, false, time.Time{}, 0); got != tc.want {
				t.Errorf("closed day at age %v: due=%v, want %v", tc.age, got, tc.want)
			}
		})
	}
}

// TestLegacyAggregatorDuePolicyHealDueWhileCommitMarginUnclear pins D3's "a heal-requested day is
// rewritten on the next cycle" (audit §5 L4) for the case that still matters: the conviction
// (healDecidedAt) is RECENT — at or after the last write — so the last write cannot be trusted to
// already reflect it. A closed day written moments ago is STILL due the instant isHeal is true
// under this shape, for both a fresh and a stale last-write time, and for a never-written row too.
//
// MUTATION CHECK: drop the `isHeal && lastWrite.Time.Before(...)` disjunct entirely (never heal on
// age alone) and this fails for the "written 1 second ago" case, which is exactly the scenario a
// conviction landing on a just-rewritten day produces (the commit-race legacyHealCommitMargin
// exists to cover — see TestLegacyAggregatorDuePolicyHealStillDueWithinCommitMargin below for the
// race itself, pinned precisely).
func TestLegacyAggregatorDuePolicyHealDueWhileCommitMarginUnclear(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	healDecidedAt := now // the conviction is as fresh as "now" — the worst case for the margin

	for _, tc := range []struct {
		name string
		lw   sql.NullTime
	}{
		{"never written", sql.NullTime{}},
		{"written 1 second ago", sql.NullTime{Time: now.Add(-1 * time.Second), Valid: true}},
		{"written 29 minutes ago", sql.NullTime{Time: now.Add(-29 * time.Minute), Valid: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !legacyAggregatorDuePolicy(now, tc.lw, false, true, healDecidedAt, 0) {
				t.Errorf("closed day, heal-flagged, lastWrite=%v, healDecidedAt=now: due=false, want true — the last write predates the conviction, so it cannot already reflect it", tc.lw)
			}
		})
	}
}

// TestLegacyAggregatorDuePolicyHealNotDueOncePastCommitMargin pins the NEW half of D3's heal rule
// (PR-3, L4 margin fix, 04-10-2026): once a heal day's last write comfortably postdates the
// conviction that flagged it — past legacyHealCommitMargin, and still well inside the ordinary
// legacyClosedDayInterval so the closed-day rule cannot also explain a `true` here — it is NOT
// due. This is the steady-state fix for the measured 166/193 site-days-per-cycle figure
// (selfheal.go's own comment): without this, EVERY heal day stayed due on every cycle for the
// full 48h selfHealLookback regardless of how long ago it was correctly rewritten.
//
// MUTATION CHECK: revert legacyAggregatorDuePolicy to the pre-margin rule (`if isToday || isHeal
// { return true }`) and this fails — the exact regression this test exists to catch.
func TestLegacyAggregatorDuePolicyHealNotDueOncePastCommitMargin(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	healDecidedAt := now.Add(-10 * time.Minute)
	// Written 1 minute ago: well past healDecidedAt+legacyHealCommitMargin (now-5m), and well
	// inside legacyClosedDayInterval (now-30m), so only the heal rule is under test here.
	lw := sql.NullTime{Time: now.Add(-1 * time.Minute), Valid: true}

	if legacyAggregatorDuePolicy(now, lw, false, true, healDecidedAt, 0) {
		t.Errorf("closed day, heal-flagged, written safely past the commit margin: due=true, want false — a correctly-healed day must stop being due on every cycle for the rest of selfHealLookback")
	}
}

// TestLegacyAggregatorDuePolicyHealStillDueWithinCommitMargin pins legacyHealCommitMargin's exact
// boundary and the commit-race it exists to close: a write whose computed_at lands only SLIGHTLY
// after the conviction's decided_at (within the margin) must still be treated as possibly
// RACING that conviction's commit, not as having safely incorporated it — see
// legacyHealCommitMargin's own doc comment for why decided_at (transaction start) can precede a
// write's computed_at (a later, faster transaction's own commit) even though that write's
// snapshot was taken BEFORE the conviction committed.
//
// MUTATION CHECK: change `lastWrite.Time.Before(healDecidedAt.Add(legacyHealCommitMargin))` to
// `lastWrite.Time.Before(healDecidedAt)` (i.e. drop the margin entirely, comparing bare
// decided_at) and the "2 seconds after decided_at" and "exactly at the margin boundary minus 1ns"
// cases below both flip to NOT due — reproducing the exact race this margin closes.
func TestLegacyAggregatorDuePolicyHealStillDueWithinCommitMargin(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	healDecidedAt := now.Add(-1 * time.Minute)

	for _, tc := range []struct {
		name string
		lw   time.Time
		want bool
	}{
		{"written before decided_at: plainly does not incorporate it", healDecidedAt.Add(-1 * time.Second), true},
		{"written 2s after decided_at: the commit-race shape, within the margin", healDecidedAt.Add(2 * time.Second), true},
		{"written exactly 1ns before the margin boundary", healDecidedAt.Add(legacyHealCommitMargin - 1), true},
		{"written exactly at the margin boundary", healDecidedAt.Add(legacyHealCommitMargin), false},
		{"written past the margin boundary", healDecidedAt.Add(legacyHealCommitMargin + time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lw := sql.NullTime{Time: tc.lw, Valid: true}
			if got := legacyAggregatorDuePolicy(now, lw, false, true, healDecidedAt, 0); got != tc.want {
				t.Errorf("lastWrite=decided_at%+v: due=%v, want %v", tc.lw.Sub(healDecidedAt), got, tc.want)
			}
		})
	}
}

// TestLegacyAggregatorDuePolicyHealPastMarginButClosedDayStaleIsStillDue pins rule 4 exactly as
// stated in the PR: "a heal day that is ALSO past the 30-minute closed-day rule is due by that
// rule anyway." A heal day whose last write safely cleared legacyHealCommitMargin (so the heal
// rule alone says NOT due) must still be due once legacyClosedDayInterval has separately elapsed
// — the two rules are OR'd, not "heal overrides closed".
//
// MUTATION CHECK: reorder the function to `return isHeal && lastWrite.Time.Before(...)` as the
// SOLE closed-day test (dropping the ordinary legacyClosedDayInterval check for heal-flagged
// jobs) and this fails.
func TestLegacyAggregatorDuePolicyHealPastMarginButClosedDayStaleIsStillDue(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	healDecidedAt := now.Add(-2 * time.Hour) // long past any margin
	lw := sql.NullTime{Time: now.Add(-31 * time.Minute), Valid: true}

	if !legacyAggregatorDuePolicy(now, lw, false, true, healDecidedAt, 0) {
		t.Errorf("closed day, heal-flagged, written 31m ago (heal rule alone says not due): due=false, want true — the ordinary 30-minute closed-day rule still applies")
	}
}

// TestLegacyAggregatorDuePolicyMatrix is the pure unit table across every (isToday, isHeal) ×
// (never-written, written-before-threshold, written-after-threshold) combination — the exhaustive
// complement to the targeted tests above, in one place so the whole decision surface is visible
// at a glance.
func TestLegacyAggregatorDuePolicyMatrix(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name          string
		isToday       bool
		isHeal        bool
		lastWrite     sql.NullTime
		healDecidedAt time.Time
		want          bool
	}{
		{"today, never written", true, false, sql.NullTime{}, time.Time{}, true},
		{"today, written 1s ago", true, false, sql.NullTime{Time: now.Add(-time.Second), Valid: true}, time.Time{}, true},

		{"closed, not heal, never written", false, false, sql.NullTime{}, time.Time{}, true},
		{"closed, not heal, written 29m ago", false, false, sql.NullTime{Time: now.Add(-29 * time.Minute), Valid: true}, time.Time{}, false},
		{"closed, not heal, written 31m ago", false, false, sql.NullTime{Time: now.Add(-31 * time.Minute), Valid: true}, time.Time{}, true},

		{"closed, heal, never written", false, true, sql.NullTime{}, now.Add(-time.Hour), true},
		{
			"closed, heal, written past margin, recent (not also closed-stale)",
			false, true,
			sql.NullTime{Time: now.Add(-time.Minute), Valid: true}, now.Add(-10 * time.Minute),
			false,
		},
		{
			"closed, heal, written within margin of decided_at (commit race), recent",
			false, true,
			sql.NullTime{Time: now.Add(-30 * time.Second), Valid: true}, now.Add(-time.Minute),
			true,
		},
		{
			"closed, heal, written past margin BUT also past the ordinary closed-day interval",
			false, true,
			sql.NullTime{Time: now.Add(-31 * time.Minute), Valid: true}, now.Add(-time.Hour),
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := legacyAggregatorDuePolicy(now, tc.lastWrite, tc.isToday, tc.isHeal, tc.healDecidedAt, 0); got != tc.want {
				t.Errorf("due=%v, want %v", got, tc.want)
			}
		})
	}
}

// TestFilterDueJobsSkipsOnlyThrottledClosedDays is filterDueJobs' own table-driven pass over a
// fabricated job list and lastWrite map — no buildJobs, no siteTimezones, no SQL. It pins today,
// the ordinary closed-day throttle, a heal day the throttle still holds (PR-3, L4 margin fix) and
// a heal day it does not, all at once.
func TestFilterDueJobsSkipsOnlyThrottledClosedDays(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	jobs := []aggregationJob{
		{siteID: "s1", dayString: "2026-10-04", isToday: true, isHeal: false},  // today, written 1s ago -> due
		{siteID: "s2", dayString: "2026-10-03", isToday: false, isHeal: false}, // closed, written 5m ago -> NOT due
		{siteID: "s3", dayString: "2026-10-02", isToday: false, isHeal: false}, // closed, written 31m ago -> due
		// closed, heal, written 5m ago, decided_at is NOW (fresher than the write) -> due:
		// the write at -5m plainly predates a conviction decided at 0.
		{siteID: "s4", dayString: "2026-09-01", isToday: false, isHeal: true, healDecidedAt: now},
		{siteID: "s5", dayString: "2026-08-01", isToday: false, isHeal: false}, // closed, never written -> due
		// closed, heal, written 1m ago, decided_at is 10m ago — the write safely postdates the
		// conviction past legacyHealCommitMargin, and 1m is well inside legacyClosedDayInterval
		// too -> NOT due. This is the case the pre-margin code could never produce.
		{siteID: "s6", dayString: "2026-07-01", isToday: false, isHeal: true, healDecidedAt: now.Add(-10 * time.Minute)},
	}
	lastWrite := map[string]time.Time{
		"s1|2026-10-04": now.Add(-1 * time.Second),
		"s2|2026-10-03": now.Add(-5 * time.Minute),
		"s3|2026-10-02": now.Add(-31 * time.Minute),
		"s4|2026-09-01": now.Add(-5 * time.Minute),
		"s6|2026-07-01": now.Add(-1 * time.Minute),
		// s5 intentionally absent: never written.
	}

	due, skipped := filterDueJobs(now, jobs, lastWrite)

	if skipped != 2 {
		t.Fatalf("skipped = %d, want 2 (s2's closed day inside the throttle window, and s6's correctly-healed day)", skipped)
	}
	gotSites := make(map[string]bool, len(due))
	for _, j := range due {
		gotSites[j.siteID] = true
	}
	for _, want := range []string{"s1", "s3", "s4", "s5"} {
		if !gotSites[want] {
			t.Errorf("site %s missing from the due list: %v", want, gotSites)
		}
	}
	if gotSites["s2"] {
		t.Errorf("s2 (closed, 5m old, not heal) appeared in the due list — it should have been throttled")
	}
	if gotSites["s6"] {
		t.Errorf("s6 (closed, heal, written safely past legacyHealCommitMargin) appeared in the due list — a correctly-healed day must stay throttled")
	}
	if len(due) != 4 {
		t.Errorf("due list has %d jobs, want 4: %v", len(due), due)
	}
}

// TestFilterDueJobsNilLastWriteTreatsEveryJobAsNeverWritten pins aggregate()'s degrade-safe
// fallback when loading legacy_aggregator_state fails: a nil map must not panic (a plain Go map
// read on a nil map returns the zero value, never written — same as "ok" being false on a
// populated map with no entry for this key) and must treat every closed day as due, matching the
// pre-existing (pre-PR-3) behaviour rather than silently dropping work.
func TestFilterDueJobsNilLastWriteTreatsEveryJobAsNeverWritten(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	jobs := []aggregationJob{
		{siteID: "s1", dayString: "2026-10-03", isToday: false, isHeal: false},
	}
	due, skipped := filterDueJobs(now, jobs, nil)
	if skipped != 0 || len(due) != 1 {
		t.Fatalf("nil lastWrite: due=%d skipped=%d, want due=1 skipped=0 — a failed state load must degrade to running every job, not skipping them", len(due), skipped)
	}
}

// TestBuildJobsTaggingTodayAndHeal pins buildJobs' own bookkeeping directly (it is pure and
// DB-free — spans are passed in, not queried), independent of filterDueJobs: the rolling
// window's back==0 entry is tagged isToday, every other rolling entry is isToday=false, and a
// heal span's day gets isHeal=true WHETHER OR NOT the rolling window already added that exact
// (site, day) — the second half is the one easy to get backwards (a naive dedup that treats "already
// seen" as "nothing to do" would silently drop the heal flag on a day the rolling window also
// covers).
//
// MUTATION CHECK: remove the `if isHeal { jobs[idx].isHeal = true }` branch in buildJobs' add
// closure and the "heal span matches an existing rolling-window day" case below fails.
func TestBuildJobsTaggingTodayAndHeal(t *testing.T) {
	utcNow := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	siteIDs := []string{"siteA"}
	tz := map[string]string{"siteA": "UTC"}

	findJob := func(jobs []aggregationJob, day string) (aggregationJob, bool) {
		for _, j := range jobs {
			if j.dayString == day {
				return j, true
			}
		}
		return aggregationJob{}, false
	}

	t.Run("rolling window tags today and marks closed days isToday=false", func(t *testing.T) {
		jobs, healDays := buildJobs(utcNow, siteIDs, nil, tz)
		if healDays != 0 {
			t.Fatalf("healDays = %d, want 0 (no spans given)", healDays)
		}
		today, ok := findJob(jobs, "2026-10-04")
		if !ok || !today.isToday || today.isHeal {
			t.Errorf("today job = %+v, ok=%v, want isToday=true isHeal=false", today, ok)
		}
		yesterday, ok := findJob(jobs, "2026-10-03")
		if !ok || yesterday.isToday || yesterday.isHeal {
			t.Errorf("yesterday job = %+v, ok=%v, want isToday=false isHeal=false", yesterday, ok)
		}
	})

	t.Run("heal span matches an existing rolling-window day: isHeal is OR'd on, not dropped", func(t *testing.T) {
		// "2026-10-03" (yesterday) is already in the rolling window. A heal span landing on
		// the exact same day must still flip isHeal — this is the day D3 explicitly promises
		// is never delayed by the throttle, and it is exactly the day a naive dedup would
		// silently leave isHeal=false on.
		decidedAt := time.Date(2026, 10, 4, 9, 0, 0, 0, time.UTC)
		spans := []convictionSpan{{
			siteID:    "siteA",
			first:     time.Date(2026, 10, 3, 10, 0, 0, 0, time.UTC),
			last:      time.Date(2026, 10, 3, 10, 0, 0, 0, time.UTC),
			decidedAt: decidedAt,
		}}
		jobs, healDays := buildJobs(utcNow, siteIDs, spans, tz)
		if healDays != 0 {
			t.Errorf("healDays = %d, want 0 — this span's day was already in the rolling window, so it contributes no NEW job, only a flag on the existing one", healDays)
		}
		yesterday, ok := findJob(jobs, "2026-10-03")
		if !ok {
			t.Fatalf("yesterday job missing entirely: %v", jobs)
		}
		if !yesterday.isHeal {
			t.Errorf("yesterday job isHeal=false after a heal span named the exact same day — the flag was dropped by the dedup instead of being OR'd onto the existing job")
		}
		if !yesterday.healDecidedAt.Equal(decidedAt) {
			t.Errorf("yesterday job healDecidedAt = %v, want %v — the span's decided_at must reach the job even when the day was already in the rolling window", yesterday.healDecidedAt, decidedAt)
		}
	})

	t.Run("heal span reaches a day outside the rolling window: new job, isToday=false, isHeal=true", func(t *testing.T) {
		decidedAt := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
		spans := []convictionSpan{{
			siteID:    "siteA",
			first:     time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
			last:      time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
			decidedAt: decidedAt,
		}}
		jobs, healDays := buildJobs(utcNow, siteIDs, spans, tz)
		if healDays != 1 {
			t.Fatalf("healDays = %d, want 1", healDays)
		}
		old, ok := findJob(jobs, "2026-09-01")
		if !ok {
			t.Fatalf("heal-only day missing from job list: %v", jobs)
		}
		if old.isToday {
			t.Errorf("heal-only day isToday=true, want false")
		}
		if !old.isHeal {
			t.Errorf("heal-only day isHeal=false, want true")
		}
		if !old.healDecidedAt.Equal(decidedAt) {
			t.Errorf("heal-only day healDecidedAt = %v, want %v", old.healDecidedAt, decidedAt)
		}
	})

	t.Run("two spans cover the same day: healDecidedAt is the MAX of the two, not the first or last seen", func(t *testing.T) {
		// Two different sessions' convictions both implicate 2026-09-01 — the ordinary quorum
		// case (two rules, or a quarantine followed by a restore, both touching one day).
		// legacyAggregatorDuePolicy must compare the write against the NEWER of the two, so
		// whichever span buildJobs sees SECOND must not silently lose to the one seen first.
		earlier := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
		later := time.Date(2026, 9, 1, 20, 0, 0, 0, time.UTC)
		day := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

		t.Run("later span seen second", func(t *testing.T) {
			spans := []convictionSpan{
				{siteID: "siteA", first: day, last: day, decidedAt: earlier},
				{siteID: "siteA", first: day, last: day, decidedAt: later},
			}
			jobs, _ := buildJobs(utcNow, siteIDs, spans, tz)
			job, ok := findJob(jobs, "2026-09-01")
			if !ok {
				t.Fatalf("heal-only day missing from job list: %v", jobs)
			}
			if !job.healDecidedAt.Equal(later) {
				t.Errorf("healDecidedAt = %v, want the later of the two spans (%v)", job.healDecidedAt, later)
			}
		})

		t.Run("later span seen first", func(t *testing.T) {
			spans := []convictionSpan{
				{siteID: "siteA", first: day, last: day, decidedAt: later},
				{siteID: "siteA", first: day, last: day, decidedAt: earlier},
			}
			jobs, _ := buildJobs(utcNow, siteIDs, spans, tz)
			job, ok := findJob(jobs, "2026-09-01")
			if !ok {
				t.Fatalf("heal-only day missing from job list: %v", jobs)
			}
			if !job.healDecidedAt.Equal(later) {
				t.Errorf("healDecidedAt = %v, want the later of the two spans (%v) — a later-decided conviction must not lose to one buildJobs saw earlier", job.healDecidedAt, later)
			}
		})
	})
}

// sanity check that legacyClosedDayInterval really is 30 minutes — the table-driven test above
// hard-codes "exactly 30 minutes" via the constant itself, so this pins the VALUE independently
// (a future accidental change to the constant would otherwise still pass the table-driven test
// trivially, since it reads the same constant it is checking).
func TestLegacyClosedDayIntervalIsThirtyMinutes(t *testing.T) {
	if legacyClosedDayInterval != 30*time.Minute {
		t.Fatalf("legacyClosedDayInterval = %v, want 30m — D3 approved exactly the rollups' own freshness bound", legacyClosedDayInterval)
	}
	if math.Abs(legacyClosedDayInterval.Minutes()-rollupClosedDayInterval.Minutes()) > 0 {
		t.Fatalf("legacyClosedDayInterval (%v) and rollupClosedDayInterval (%v) have drifted apart — D3 ties them to the SAME value even though they are separate constants", legacyClosedDayInterval, rollupClosedDayInterval)
	}
}

// TestLegacyHealJitterIsDeterministicAndBounded pins legacyHealJitter's own contract in isolation,
// independent of legacyAggregatorDuePolicy or filterDueJobs: the SAME (site, date) key always
// produces the SAME jitter (so a site-day's due time does not itself move from cycle to cycle),
// every jitter falls in [0, legacyHealJitterSpread), and a handful of different keys do not all
// collapse onto the same value (which would defeat the whole point of hashing the key at all).
//
// MUTATION CHECK: make legacyHealJitter always `return 0` and the "not all identical" assertion
// below fails.
func TestLegacyHealJitterIsDeterministicAndBounded(t *testing.T) {
	keys := make([][2]string, 0, 32)
	for i := 0; i < 32; i++ {
		keys = append(keys, [2]string{fmt.Sprintf("site-%d", i), "2026-10-04"})
	}

	seen := make(map[time.Duration]int, len(keys))
	for _, k := range keys {
		siteID, date := k[0], k[1]
		first := legacyHealJitter(siteID, date)
		second := legacyHealJitter(siteID, date)
		if first != second {
			t.Fatalf("legacyHealJitter(%q, %q) is not deterministic: %v then %v", siteID, date, first, second)
		}
		if first < 0 || first >= legacyHealJitterSpread {
			t.Fatalf("legacyHealJitter(%q, %q) = %v, want in [0, %v)", siteID, date, first, legacyHealJitterSpread)
		}
		seen[first]++
	}
	if len(seen) < 2 {
		t.Fatalf("32 distinct (site, date) keys produced only %d distinct jitter value(s): %v — the hash is not actually spreading keys apart", len(seen), seen)
	}
}

// TestLegacyAggregatorDuePolicyHealJitterExtendsOnlyTheHealThreshold pins the exact formula PR-3's
// review introduced: healJitter widens rule 2's threshold ONLY when isHeal is true. A non-heal
// closed day at the same age with the same (nonzero) jitter value passed in must be COMPLETELY
// unaffected by it — jitter is meaningless, and ignored, off the heal path, exactly like
// healDecidedAt already is.
//
// MUTATION CHECK: move the `if isHeal { closedDayThreshold += healJitter }` guard so the jitter
// applies unconditionally, and the "non-heal, same age, same jitter: due" case below flips to NOT
// due (35m < 30m+10m) — a regression that would silently widen D3's 30-minute bound for every
// closed day, not just heal-flagged ones.
func TestLegacyAggregatorDuePolicyHealJitterExtendsOnlyTheHealThreshold(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	jitter := 10 * time.Minute
	healDecidedAt := now.Add(-2 * time.Hour) // long past any margin: isolate rule 2 from rule 3

	for _, tc := range []struct {
		name   string
		age    time.Duration
		isHeal bool
		want   bool
	}{
		{"heal, written 35m ago: inside 30m+10m jitter window -> not due", 35 * time.Minute, true, false},
		{"heal, written exactly at 30m+10m -> due", legacyClosedDayInterval + jitter, true, true},
		{"heal, written 41m ago: past 30m+10m -> due", 41 * time.Minute, true, true},
		{"non-heal, written 35m ago, jitter passed in is still ignored -> due at the bare 30m line", 35 * time.Minute, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lw := sql.NullTime{Time: now.Add(-tc.age), Valid: true}
			if got := legacyAggregatorDuePolicy(now, lw, false, tc.isHeal, healDecidedAt, jitter); got != tc.want {
				t.Errorf("age=%v isHeal=%v jitter=%v: due=%v, want %v", tc.age, tc.isHeal, jitter, got, tc.want)
			}
		})
	}
}

// TestFilterDueJobsHealJitterDesynchronizesASimultaneousWriteCohort is the integration-level pin
// for the burst finding on the margin fix: a large cohort of heal-flagged jobs that all cleared
// legacyHealCommitMargin and were all last written at the SAME instant — exactly the shape one
// cycle's own writes produce (markLegacyAggregatorWritten stamps NOW() per write, all within one
// short cycle) — must NOT all come due again in the same later cycle. filterDueJobs must split
// them according to each job's OWN legacyHealJitter, not treat the cohort as one atomic unit.
//
// 37 minutes past the shared write time: past the bare legacyClosedDayInterval (30m) for every
// job, but inside legacyClosedDayInterval+legacyHealJitterSpread (45m) for whichever jobs drew a
// jitter above 7 minutes — so the batch is neither fully due nor fully held, unless every job in
// it happened to draw the same jitter, which TestLegacyHealJitterIsDeterministicAndBounded already
// establishes 32 distinct keys do not.
//
// MUTATION CHECK: revert filterDueJobs/legacyAggregatorDuePolicy so heal jobs use the bare
// legacyClosedDayInterval (drop healJitter entirely) and `skipped` below becomes 0 — the whole
// 80-job cohort comes due in the same cycle, reproducing the synchronized burst this test exists
// to catch.
func TestFilterDueJobsHealJitterDesynchronizesASimultaneousWriteCohort(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	writtenAt := now.Add(-37 * time.Minute)
	healDecidedAt := now.Add(-3 * time.Hour) // long past legacyHealCommitMargin: isolate rule 2

	const n = 80
	jobs := make([]aggregationJob, 0, n)
	lastWrite := make(map[string]time.Time, n)
	for i := 0; i < n; i++ {
		siteID := fmt.Sprintf("heal-site-%d", i)
		day := "2026-09-01"
		jobs = append(jobs, aggregationJob{
			siteID:        siteID,
			dayString:     day,
			isToday:       false,
			isHeal:        true,
			healDecidedAt: healDecidedAt,
		})
		lastWrite[siteID+"|"+day] = writtenAt
	}

	due, skipped := filterDueJobs(now, jobs, lastWrite)

	if skipped == 0 {
		t.Fatalf("skipped = 0: the ENTIRE %d-job cohort came due in one cycle despite sharing one write instant — the jitter is not desynchronizing it", n)
	}
	if len(due) == 0 {
		t.Fatalf("due = 0: the entire cohort was held — 37m already clears the bare 30m interval, so at least the lowest-jitter jobs must be due")
	}
	if len(due)+skipped != n {
		t.Fatalf("due(%d) + skipped(%d) = %d, want %d", len(due), skipped, len(due)+skipped, n)
	}

	// Cross-check every job's outcome against the same formula filterDueJobs is supposed to be
	// applying, recomputed independently here rather than assumed from the aggregate counts above.
	dueSet := make(map[string]bool, len(due))
	for _, j := range due {
		dueSet[j.siteID] = true
	}
	for _, j := range jobs {
		wantDue := 37*time.Minute >= legacyClosedDayInterval+legacyHealJitter(j.siteID, j.dayString)
		if dueSet[j.siteID] != wantDue {
			t.Errorf("site %s: due=%v, want %v (jitter=%v)", j.siteID, dueSet[j.siteID], wantDue, legacyHealJitter(j.siteID, j.dayString))
		}
	}
}
