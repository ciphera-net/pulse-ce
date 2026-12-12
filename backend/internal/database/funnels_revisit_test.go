package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Revisit funnels (31-08-2026, decision reversing the August OPEN-1
// deferral): a funnel may repeat an earlier step's condition, and a
// strictly-later matching event completes the later step. The engine matches
// per-step BOOLEANS — the old first-match-wins CASE assigned each event to
// exactly one step, so / → /pricing → / could structurally never complete
// step 3.
//
// MUTATION CHECK: restore the CASE (one step per event) and the revisit
// funnel's step 3 reads 0 — this goes red.
func TestFunnelRevisitStepsChainInOrder(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)
	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
		{Order: 2, Name: "Back home", Value: "/", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "revisit", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	dayStart := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	from, to := dayStart, dayStart.Add(24*time.Hour-time.Second)

	// rv-full walks the whole revisit path: / → /pricing → / again.
	insertFunnelPageview(t, c, site.ID, "rv-full", "/", "desktop", dayStart.Add(1*time.Hour))
	insertFunnelPageview(t, c, site.ID, "rv-full", "/pricing", "desktop", dayStart.Add(1*time.Hour+5*time.Minute))
	insertFunnelPageview(t, c, site.ID, "rv-full", "/", "desktop", dayStart.Add(1*time.Hour+10*time.Minute))

	// rv-half sees / and /pricing but never returns — steps 1..2 only. Its
	// SINGLE / event must not double as step 3 (step 3 needs a strictly
	// later event than its own step-2 completion).
	insertFunnelPageview(t, c, site.ID, "rv-half", "/", "desktop", dayStart.Add(2*time.Hour))
	insertFunnelPageview(t, c, site.ID, "rv-half", "/pricing", "desktop", dayStart.Add(2*time.Hour+5*time.Minute))

	// rv-skip goes /pricing → / with no entry pageview ordering: the / event
	// precedes /pricing, so it enters at step 1 but /pricing-then-nothing
	// leaves step 3 incomplete. (Ordering, not mere presence, is the chain.)
	insertFunnelPageview(t, c, site.ID, "rv-skip", "/pricing", "desktop", dayStart.Add(3*time.Hour))
	insertFunnelPageview(t, c, site.ID, "rv-skip", "/", "desktop", dayStart.Add(3*time.Hour+5*time.Minute))

	stats, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel stats: %v", err)
	}
	// Entrants: rv-full, rv-half, rv-skip all have a / event in range.
	if got := stats.Steps[0].Visitors; got != 3 {
		t.Errorf("step 1: got %d, want 3", got)
	}
	// Step 2: rv-full and rv-half have /pricing AFTER their /; rv-skip's
	// /pricing precedes its / entry.
	if got := stats.Steps[1].Visitors; got != 2 {
		t.Errorf("step 2: got %d, want 2", got)
	}
	// Step 3: only rv-full has a second, strictly-later / event.
	if got := stats.Steps[2].Visitors; got != 1 {
		t.Errorf("step 3 (revisit): got %d, want 1 — the later duplicate step must be completable", got)
	}

	// The breakdown must agree with the summary on the revisit step — the
	// two surfaces share the chain CTEs. Every session here is desktop, so the
	// breakdown is one row carrying the whole funnel: all three entrants, and
	// exactly the summary's step-3 visitors (nothing is withheld for being
	// small since 21-10-2026, D8, so this tiny row is published).
	bd, err := c.GetFunnelBreakdown(ctx, funnel.ID, site.ID, 2, "device", from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel breakdown: %v", err)
	}
	if len(bd.Entries) != 1 || bd.Entries[0].Value != "desktop" {
		t.Fatalf("breakdown entries: got %+v, want one desktop row", bd.Entries)
	}
	desktop := bd.Entries[0]
	if desktop.Visitors == nil {
		t.Fatalf("breakdown revisit step: the desktop row carries no visitors: %+v", desktop)
	}
	if *desktop.Visitors != stats.Steps[2].Visitors || desktop.Entrants != stats.Steps[0].Visitors {
		t.Errorf("breakdown revisit step: got %d of %d, want %d of %d (the summary's step 3 of step 1)",
			*desktop.Visitors, desktop.Entrants, stats.Steps[2].Visitors, stats.Steps[0].Visitors)
	}
}

// The single-scan trends rewrite (31-08-2026) must agree with the headline
// stats: summed per-day entrants and completions over the range equal the
// headline's step-1 and last-step counts. This held trivially before (trends
// RAN the headline query per bucket); now it is the equivalence that keeps
// one scan honest. Sessions cannot straddle site-local days (the identity
// model), so per-day grouping partitions the entrants exactly.
//
// MUTATION CHECK: group the trends query by the UTC day instead of the
// site-tz day and the late-evening entrant slides into the wrong bucket —
// the per-bucket assertions go red.
func TestFunnelTrendsSingleScanMatchesHeadline(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)
	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "trends-scan", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	day1 := time.Now().UTC().AddDate(0, 0, -5).Truncate(24 * time.Hour)
	day3 := day1.AddDate(0, 0, 2)
	from, to := day1, day3.Add(24*time.Hour-time.Second)

	// Day 1: two entrants, one converts. One entrant lands at 23:30 — the
	// bucket-boundary case a UTC-vs-site-day regression would misfile.
	insertFunnelPageview(t, c, site.ID, "tr-a", "/", "desktop", day1.Add(10*time.Hour))
	insertFunnelPageview(t, c, site.ID, "tr-a", "/pricing", "desktop", day1.Add(10*time.Hour+5*time.Minute))
	insertFunnelPageview(t, c, site.ID, "tr-b", "/", "desktop", day1.Add(23*time.Hour+30*time.Minute))
	// Day 2: nothing. Day 3: one entrant, converts.
	insertFunnelPageview(t, c, site.ID, "tr-c", "/", "desktop", day3.Add(9*time.Hour))
	insertFunnelPageview(t, c, site.ID, "tr-c", "/pricing", "desktop", day3.Add(9*time.Hour+10*time.Minute))

	trends, err := c.GetFunnelTrends(ctx, funnel.ID, site.ID, from, to, "day", database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel trends: %v", err)
	}
	if len(trends.Dates) != 3 {
		t.Fatalf("got %d buckets, want 3 (%v)", len(trends.Dates), trends.Dates)
	}
	wantEntered := []int{2, 0, 1}
	for i, want := range wantEntered {
		if trends.Entered[i] != want {
			t.Errorf("bucket %s: entered %d, want %d", trends.Dates[i], trends.Entered[i], want)
		}
	}
	if trends.Overall[0] == nil || *trends.Overall[0] != 50.0 {
		t.Errorf("day 1 overall: got %v, want 50", trends.Overall[0])
	}
	if trends.Overall[1] != nil {
		t.Errorf("empty day overall: got %v, want nil", *trends.Overall[1])
	}
	if trends.Overall[2] == nil || *trends.Overall[2] != 100.0 {
		t.Errorf("day 3 overall: got %v, want 100", trends.Overall[2])
	}

	// Equivalence with the headline over the same range.
	stats, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel stats: %v", err)
	}
	sumEntered := 0
	for _, n := range trends.Entered {
		sumEntered += n
	}
	if sumEntered != stats.Steps[0].Visitors {
		t.Errorf("trend entrants sum %d != headline entrants %d", sumEntered, stats.Steps[0].Visitors)
	}

	// Week interval over the same range folds every day into one bucket and
	// must preserve the totals ([from, from+7d) boundaries, not ISO weeks).
	weekly, err := c.GetFunnelTrends(ctx, funnel.ID, site.ID, from, to, "week", database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel trends (week): %v", err)
	}
	if len(weekly.Entered) != 1 || weekly.Entered[0] != 3 {
		t.Errorf("weekly bucket: got %v, want one bucket with 3 entrants", weekly.Entered)
	}
}
