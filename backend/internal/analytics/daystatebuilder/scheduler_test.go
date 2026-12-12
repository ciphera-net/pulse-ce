package daystatebuilder

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func dayStr(d time.Time) string { return d.Format("2006-01-02") }

func TestCandidateDaysForTier(t *testing.T) {
	loc := mustLoc(t, "UTC")
	now := time.Date(2026, 10, 4, 15, 0, 0, 0, loc) // today = 2026-10-04
	params := SchedulingParams{RecentClosedDays: 5, BackfillDays: 90}

	cases := []struct {
		tier PriorityTier
		want []string
	}{
		{TierOpenDay, []string{"2026-10-04"}},
		{TierYesterday, []string{"2026-10-03"}},
		{TierRecentClosed, []string{"2026-10-02", "2026-10-01", "2026-09-30", "2026-09-29", "2026-09-28"}},
	}
	for _, c := range cases {
		got := candidateDaysForTier(c.tier, now, loc, params)
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %d days, want %d (%v)", c.tier, len(got), len(c.want), got)
		}
		for i, d := range got {
			if dayStr(d) != c.want[i] {
				t.Errorf("%s[%d] = %s, want %s", c.tier, i, dayStr(d), c.want[i])
			}
		}
	}

	// Backfill: offsets 2+RecentClosedDays=7 .. BackfillDays=90, i.e. 84 days, starting
	// 2026-09-27 (7 days ago) down to 2026-07-06 (90 days ago).
	backfill := candidateDaysForTier(TierBackfill, now, loc, params)
	if len(backfill) != 90-7+1 {
		t.Fatalf("backfill length = %d, want %d", len(backfill), 90-7+1)
	}
	if dayStr(backfill[0]) != "2026-09-27" {
		t.Errorf("backfill[0] = %s, want 2026-09-27 (newest first)", dayStr(backfill[0]))
	}
	if dayStr(backfill[len(backfill)-1]) != "2026-07-06" {
		t.Errorf("backfill[last] = %s, want 2026-07-06", dayStr(backfill[len(backfill)-1]))
	}

	// Tiers must never overlap: the full set of every tier's days, concatenated, has no
	// duplicate. A mutation that shifted RecentClosed's start from 2 to 1 (colliding with
	// Yesterday) is exactly the bug this guards against.
	all := map[string]PriorityTier{}
	for _, tier := range Tiers {
		for _, d := range candidateDaysForTier(tier, now, loc, params) {
			key := dayStr(d)
			if prev, ok := all[key]; ok {
				t.Fatalf("day %s claimed by both %s and %s", key, prev, tier)
			}
			all[key] = tier
		}
	}
}

// TestCandidateDaysForTierUsesSiteLocalDate pins pulse-backend#1029 (PULSE-310): the caller's
// clock is UTC in every pod, and between a site's local midnight and UTC midnight the two
// calendars disagree. Every other test in this file builds now IN loc, which hides the bug.
// Each instant below sits inside that gap for its zone (Europe/Brussels is UTC+2 in October).
func TestCandidateDaysForTierUsesSiteLocalDate(t *testing.T) {
	params := SchedulingParams{RecentClosedDays: 2, BackfillDays: 4}
	cases := []struct {
		zone          string
		now           time.Time // a UTC instant, like time.Now() in a pod
		openDay       string
		yesterday     string
		recentClosed  []string
		retentionDays int // 0 = no cutoff
		backfill      []string
	}{
		// 22:08 UTC = 00:08 Brussels on the 6th, the first failing CI run.
		{"Europe/Brussels", time.Date(2026, 10, 5, 22, 8, 0, 0, time.UTC), "2026-10-06", "2026-10-05", []string{"2026-10-04", "2026-10-03"}, 0, []string{"2026-10-02"}},
		// 20:15 UTC = 00:15 Tbilisi (UTC+4) on the 6th.
		{"Asia/Tbilisi", time.Date(2026, 10, 5, 20, 15, 0, 0, time.UTC), "2026-10-06", "2026-10-05", []string{"2026-10-04", "2026-10-03"}, 0, []string{"2026-10-02"}},
		// 01:30 UTC on the 6th = 21:30 New York (UTC-4) on the 5th: the gap runs the other way.
		{"America/New_York", time.Date(2026, 10, 6, 1, 30, 0, 0, time.UTC), "2026-10-05", "2026-10-04", []string{"2026-10-03", "2026-10-02"}, 0, []string{"2026-10-01"}},
		// The retention cutoff is an instant too: now minus 3 days is 00:08 Brussels on the 3rd,
		// so the 3rd is the first day kept and the backfill tier (the 2nd) is cut entirely.
		{"Europe/Brussels", time.Date(2026, 10, 5, 22, 8, 0, 0, time.UTC), "2026-10-06", "2026-10-05", []string{"2026-10-04", "2026-10-03"}, 3, nil},
	}
	for _, c := range cases {
		loc := mustLoc(t, c.zone)
		p := params
		if c.retentionDays > 0 {
			p.RetentionCutoff = c.now.AddDate(0, 0, -c.retentionDays)
		}
		check := func(tier PriorityTier, want []string) {
			t.Helper()
			got := candidateDaysForTier(tier, c.now, loc, p)
			var gotS []string
			for _, d := range got {
				if d.Location() != loc || d.Hour() != 0 || d.Minute() != 0 {
					t.Errorf("%s at %s: %s candidate %v is not a midnight in %s", c.zone, c.now.Format(time.RFC3339), tier, d, c.zone)
				}
				gotS = append(gotS, dayStr(d))
			}
			if len(gotS) != len(want) {
				t.Fatalf("%s at %s (retention %d d): %s = %v, want %v", c.zone, c.now.Format(time.RFC3339), c.retentionDays, tier, gotS, want)
			}
			for i := range want {
				if gotS[i] != want[i] {
					t.Fatalf("%s at %s (retention %d d): %s = %v, want %v", c.zone, c.now.Format(time.RFC3339), c.retentionDays, tier, gotS, want)
				}
			}
		}
		check(TierOpenDay, []string{c.openDay})
		check(TierYesterday, []string{c.yesterday})
		check(TierRecentClosed, c.recentClosed)
		check(TierBackfill, c.backfill)
	}
}

// TestBuildPlan_SiteLocalDaysUnderUTCClock drives BuildPlan the way cmd/pulse-daystate does,
// with a UTC clock, for a Brussels site 8 minutes after its local midnight: the open-day tier
// must ask about the NEW local day and the yesterday tier about the day that just closed —
// exactly the days chdash's read path asks for at the same instant.
func TestBuildPlan_SiteLocalDaysUnderUTCClock(t *testing.T) {
	now := time.Date(2026, 10, 5, 22, 8, 0, 0, time.UTC) // 00:08 on the 6th in Brussels
	sites := []SiteSchedulingInput{{SiteID: "site-a", TZ: "Europe/Brussels", RecentlyViewed: true}}

	asked := map[string][]string{} // first day asked about per call, keyed by call order
	order := 0
	statusFn := func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
		order++
		var ds []string
		for _, d := range days {
			ds = append(ds, dayStr(d))
		}
		asked[fmt.Sprint(order)] = ds
		// Fresh everywhere, so the walk visits every tier and records what each asked for.
		out := make([]DayStatus, len(days))
		for i, d := range days {
			out[i] = DayStatus{Day: d, Settling: true, Meta: MetaSnapshot{Exists: true, TZ: "Europe/Brussels", DefHash: daystate.DefHash(), BuiltAt: now}}
		}
		return out, nil
	}
	plan, err := BuildPlan(context.Background(), Deps{
		Sites: sites, Now: func() time.Time { return now }, OpenDayEnabled: true,
		Params:      SchedulingParams{RecentClosedDays: 2, BackfillDays: 4},
		StatusFn:    statusFn,
		EstimateFn:  func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) { return 100, nil },
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) { return 1, now, nil },
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan != nil {
		t.Fatalf("expected no stale work, got a plan for tier %s", plan.Tier)
	}
	want := map[string][]string{
		"1": {"2026-10-06"},               // TierOpenDay
		"2": {"2026-10-05"},               // TierYesterday
		"3": {"2026-10-04", "2026-10-03"}, // TierRecentClosed
		"4": {"2026-10-02"},               // TierBackfill
	}
	if fmt.Sprint(asked) != fmt.Sprint(want) {
		t.Fatalf("days asked per tier = %v, want %v", asked, want)
	}
}

// TestCandidateDaysForTierRetentionCutoff is a mutation guard for the cutoff filter: a
// site with a finite retention must never get backfill candidates older than its cutoff
// — removing the filter makes this fail by returning days before RetentionCutoff.
func TestCandidateDaysForTierRetentionCutoff(t *testing.T) {
	loc := mustLoc(t, "UTC")
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, loc)
	cutoff := now.AddDate(0, 0, -10) // keep only the last 10 days
	params := SchedulingParams{RecentClosedDays: 5, BackfillDays: 90, RetentionCutoff: cutoff}

	got := candidateDaysForTier(TierBackfill, now, loc, params)
	for _, d := range got {
		if d.Before(time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, loc)) {
			t.Fatalf("candidate %s is before the retention cutoff %s", dayStr(d), dayStr(cutoff))
		}
	}
	// cutoff = now - 10 days, truncated to that day's own midnight — the FIRST day still
	// kept (retention.go's PurgeSiteRetention uses the same "day < cutoff deleted, day >=
	// cutoff kept" convention). Backfill's window is offsets 7..90, so offsets 7,8,9,10
	// survive (4 days) and 11+ do not.
	if len(got) != 4 {
		t.Fatalf("got %d backfill candidates after a 10-day cutoff, want 4 (offsets 7,8,9,10): %v", len(got), got)
	}
}

// TestBuildPlan_NoStaleWorkReturnsNil is the baseline: every day reported as a current,
// matching meta row must produce no plan at all.
func TestBuildPlan_NoStaleWorkReturnsNil(t *testing.T) {
	loc := mustLoc(t, "UTC")
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, loc)
	sites := []SiteSchedulingInput{{SiteID: "site-a", TZ: "UTC", RecentlyViewed: false}}

	statusFn := func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
		out := make([]DayStatus, len(days))
		for i, d := range days {
			out[i] = DayStatus{Day: d, Settling: true, Meta: MetaSnapshot{Exists: true, TZ: "UTC", DefHash: daystate.DefHash(), BuiltAt: now}}
		}
		return out, nil
	}

	plan, err := BuildPlan(context.Background(), Deps{
		Sites: sites, Now: func() time.Time { return now }, OpenDayEnabled: true,
		Params:      SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		StatusFn:    statusFn,
		EstimateFn:  func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) { return 100, nil },
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) { return 1, now, nil },
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan != nil {
		t.Fatalf("expected no stale work (every day reported Exists+matching tz/defhash+BuiltAt=now), got plan for tier %s", plan.Tier)
	}
}

// TestBuildPlan_PicksHighestPriorityTierFirst: when BOTH TierYesterday and
// TierRecentClosed have stale days for the same site, TierYesterday (earlier in Tiers)
// must win — a mutation that reordered Tiers, or that let a later tier's loop iteration
// overwrite an earlier tier's find, would make this fail.
func TestBuildPlan_PicksHighestPriorityTierFirst(t *testing.T) {
	loc := mustLoc(t, "UTC")
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, loc)
	sites := []SiteSchedulingInput{{SiteID: "site-a", TZ: "UTC", RecentlyViewed: false}}

	// Every day comes back with no meta row at all — stale, for every tier.
	statusFn := func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
		out := make([]DayStatus, len(days))
		for i, d := range days {
			out[i] = DayStatus{Day: d, Settling: true}
		}
		return out, nil
	}

	plan, err := BuildPlan(context.Background(), Deps{
		Sites: sites, Now: func() time.Time { return now }, OpenDayEnabled: true,
		Params:      SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		StatusFn:    statusFn,
		EstimateFn:  func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) { return 100, nil },
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) { return 1, now, nil },
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan == nil {
		t.Fatal("expected a plan (every day is stale)")
	}
	// RecentlyViewed is false, so TierOpenDay is skipped regardless of staleness —
	// TierYesterday is the first tier actually evaluated, and it has stale work.
	if plan.Tier != TierYesterday {
		t.Fatalf("tier = %s, want yesterday (every tier has stale work; yesterday is earliest evaluated)", plan.Tier)
	}
}

func TestBuildPlan_OpenDayOnlyForRecentlyViewed(t *testing.T) {
	loc := mustLoc(t, "UTC")
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, loc)

	sites := []SiteSchedulingInput{
		{SiteID: "site-a", TZ: "UTC", RecentlyViewed: false},
		{SiteID: "site-b", TZ: "UTC", RecentlyViewed: true},
	}

	calls := map[string]int{}
	statusFn := func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
		calls[siteID]++
		// Every day has NO meta row — always stale, for every site, every tier.
		out := make([]DayStatus, len(days))
		for i, d := range days {
			out[i] = DayStatus{Day: d, Settling: true}
		}
		return out, nil
	}

	plan, err := BuildPlan(context.Background(), Deps{
		Sites: sites, Now: func() time.Time { return now }, OpenDayEnabled: true,
		Params:      SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		StatusFn:    statusFn,
		EstimateFn:  func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) { return 100, nil },
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) { return 1, now, nil },
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan == nil {
		t.Fatal("expected a plan (every day is stale for every site)")
	}
	if plan.Tier != TierOpenDay {
		t.Fatalf("tier = %s, want open_day (site-b is recently viewed)", plan.Tier)
	}
	if plan.SiteID != "site-b" {
		t.Fatalf("site = %s, want site-b (the only recently-viewed one)", plan.SiteID)
	}
	// site-a must NEVER be asked about TierOpenDay candidates at all — openDayEnabled
	// gating happens before any day-candidate math or DB call, not just before acting on
	// the result.
	if calls["site-a"] != 0 {
		t.Fatalf("site-a (not recently viewed) was queried %d times for TierOpenDay; want 0", calls["site-a"])
	}
}

// TestBuildPlan_SplitsChunksByPhysicalTier is the mixed-tier guard: a site whose stale
// days span both Settled and Settling (plausible for TierRecentClosed near the settling
// horizon boundary) must come back as two separate BuildChunkInput entries, never one —
// daystate.Builder.BuildChunk takes a single Tier for the whole call, so merging them
// would silently build settled days through the settling INSERT statements (wrong
// partitioning) or vice versa.
func TestBuildPlan_SplitsChunksByPhysicalTier(t *testing.T) {
	loc := mustLoc(t, "UTC")
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, loc)
	sites := []SiteSchedulingInput{{SiteID: "site-a", TZ: "UTC"}}

	statusFn := func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
		out := make([]DayStatus, len(days))
		for i, d := range days {
			if len(days) == 1 {
				// Yesterday (TierYesterday's only candidate): report fresh so the walk
				// proceeds to TierRecentClosed, which is what this test actually exercises.
				out[i] = DayStatus{Day: d, Settling: true, Meta: MetaSnapshot{Exists: true, TZ: "UTC", DefHash: daystate.DefHash(), BuiltAt: now}}
				continue
			}
			// TierRecentClosed's 5 days: alternate physical tier. No Meta.Exists -> stale
			// (no_meta) for every one of them.
			out[i] = DayStatus{Day: d, Settling: i%2 == 0}
		}
		return out, nil
	}

	plan, err := BuildPlan(context.Background(), Deps{
		Sites: sites, Now: func() time.Time { return now }, OpenDayEnabled: false,
		Params:      SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		StatusFn:    statusFn,
		EstimateFn:  func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) { return 100, nil },
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) { return 1, now, nil },
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan == nil {
		t.Fatal("expected a plan")
	}
	if plan.Tier != TierRecentClosed {
		t.Fatalf("tier = %s, want recent_closed (yesterday was reported fresh)", plan.Tier)
	}

	seenSettled, seenSettling := false, false
	totalDays := 0
	for _, c := range plan.Chunks {
		switch c.Tier {
		case daystate.Settled:
			seenSettled = true
		case daystate.Settling:
			seenSettling = true
		}
		totalDays += len(c.Days)
	}
	if !seenSettled || !seenSettling {
		t.Fatalf("expected chunks in BOTH physical tiers (alternating Settling input), got chunks=%+v", plan.Chunks)
	}
	if totalDays != 5 {
		t.Fatalf("total planned days = %d, want 5 (every candidate was stale)", totalDays)
	}
}

func TestSortSiteIDsStable(t *testing.T) {
	sites := []SiteSchedulingInput{{SiteID: "b"}, {SiteID: "a"}, {SiteID: "c"}}
	SortSiteIDsStable(sites)
	want := []string{"a", "b", "c"}
	for i, s := range sites {
		if s.SiteID != want[i] {
			t.Errorf("sites[%d] = %s, want %s", i, s.SiteID, want[i])
		}
	}
}
