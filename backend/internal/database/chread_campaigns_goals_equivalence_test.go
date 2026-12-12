package database_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-282 Track A7/A10 — the campaigns view and goal counts' own equivalence suite.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Plan: an internal note §3 Track A (A7, A10 rows). Both
// cards are already proven equivalent AT THE DASHBOARD'S OWN DEFAULT LIMIT (10) by
// chdash_equivalence_test.go (TestCHDashboardPagesEntryExitCampaignsGoalsEquivalence,
// TestCHDashboardCampaignsPageviewlessUTMEquivalence) — what THIS suite adds, the same way
// chread_lists_equivalence_test.go added it for the 13 A6 dimensions, is what A7/A10's OWN routes
// specifically need because they ask for far more rows than a card preview ever does:
//
//  1. Campaigns ranked by VISITORS (its own historical divergence, GetCampaigns' own doc comment —
//     "keeps its historical divergences... visitors-ranked"), with a tie EXACTLY at a full-list
//     cutoff broken by the full 5-tuple's own byte order (breakdown.query's own COLLATE "C" chain:
//     utm_source, utm_medium, utm_campaign, utm_term, utm_content, in that order — the SAME chain
//     today_single_pass_ch_sql.go's `ORDER BY visitors DESC, utm_source, utm_medium, utm_campaign,
//     utm_term, utm_content` mirrors byte-for-byte).
//  2. The pageview-less UTM session (chdash_equivalence_test.go's own TestCHDashboardCampaignsPageviewlessUTMEquivalence
//     fixture) at the route's own FULL-LIST scale, not just the dashboard's default-10 preview —
//     proving the one-pageview/one-event's-worth-of-attribution edge case still survives once
//     ranked among many other campaigns, not only in isolation.
//  3. Goal counts ranked by COUNT (not visitors — GetGoalCounts' own `ORDER BY count DESC,
//     ps.event_name COLLATE "C"`), with a tie at the cutoff, at both the route's real default (20)
//     and its own GoalsLimit ceiling (100, chGoalsBuiltLimit's own doc comment,
//     internal/api/chread_goals.go) — the ONE card bound by a SEPARATE statement parameter
//     (goals_limit) rather than limit_n, so a full-ceiling build is its own exactness case, not an
//     instance of the limit_n-escalation mechanism A6/A7 share.
//  4. Every native-only goal row's own provenance fields (Instrument, NativeCount, NativeVisitors)
//     agree with the Postgres oracle's own span==nil branch — the ClickHouse engine can only ever
//     answer when there is no import span in range (chGoalsEligible's own baseline guard,
//     internal/api/chread_goals.go), so every row it returns must read back exactly "measured".
//
// Reuses rrSetup/rrSeedEvent/rrEvent (rollup_reader_equivalence_test.go), chClient/chRawConn/
// chLoadSiteFixture (chdash_test_helper_test.go), chBuildExplicit (chdash_hardcases_test.go) and
// RunCHReadEquivalence/CHReadEquivalenceCase (chread_equivalence_harness_test.go, Track F3's own
// reusable harness) — no new test infrastructure of its own.

// seedCampaignRows seeds len(counts) distinct campaigns for siteID, one utm_source per
// counts[i], each with counts[i] distinct visitor pageviews (one pageview per visitor, so
// visitors == pageviews for every row this seeds — GetCampaigns' own slice counts ANY event
// carrying utm_source, and a lone pageview per visit is exactly that). utm_medium/utm_campaign are
// held constant across every row so the tie-break chain's FIRST differing field is always
// utm_source itself — the field this suite's own tie case is built to exercise.
func seedCampaignRows(t *testing.T, c *database.Client, siteID string, day time.Time, prefix string, counts []int) []string {
	t.Helper()
	sources := make([]string, len(counts))
	for i, count := range counts {
		src := fmt.Sprintf("%s-%02d", prefix, i)
		sources[i] = src
		for v := 0; v < count; v++ {
			rrSeedEvent(t, c, siteID, rrEvent{
				sessionID: fmt.Sprintf("%s-s-%d-%d", prefix, i, v), visitorID: fmt.Sprintf("%s-v-%d-%d", prefix, i, v),
				path: "/x", utmSource: src, utmMedium: "email", utmCampaign: "launch",
				ts: day.Add(time.Duration(i*50+v) * time.Minute),
			})
		}
	}
	return sources
}

func chCampaignsCase(name string, day time.Time, prefix string, counts []int, limit int) CHReadEquivalenceCase[[]*database.CampaignStat] {
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	return CHReadEquivalenceCase[[]*database.CampaignStat]{
		Name: name,
		Seed: func(t *testing.T, c *database.Client, siteID string) {
			seedCampaignRows(t, c, siteID, day, prefix, counts)
		},
		BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.CampaignStat {
			got, err := c.GetCampaigns(ctx, siteID, start, end, limit, nil)
			if err != nil {
				t.Fatalf("GetCampaigns: %v", err)
			}
			return got
		},
		BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.CampaignStat {
			return chBuildExplicit(t, cc, siteID, start, end, "hour", limit, false).Campaigns
		},
	}
}

// TestCHCampaignsEquivalenceAtFullListLimitWithATie proves GetCampaigns' own full-list equivalence
// at limit 12 against 14 seeded campaigns, TWO of which (indices 11 and 12) are seeded with the
// IDENTICAL visitor count (3) — a tie landing EXACTLY across the rank 12/13 boundary. Counts are
// seeded in DESCENDING order, so index 11's utm_source text ("camp-11") sorts BEFORE index 12's
// ("camp-12") byte-wise — proving the tie-break reads utm_source first, in the same byte order
// both engines use.
func TestCHCampaignsEquivalenceAtFullListLimitWithATie(t *testing.T) {
	day := bruDate(2026, time.October, 5)
	counts := []int{14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 3, 1}

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.CampaignStat]{
		chCampaignsCase("limit10_default", day, "camp", counts, 10),
		chCampaignsCase("limit12_tie_at_cutoff", day, "camp", counts, 12),
		chCampaignsCase("limit100_fullset", day, "camp", counts, 100),
	})
}

// TestCHCampaignsFiveTupleTieBreakOrdersByFullChain proves the tie-break chain reaches past
// utm_source when utm_source itself also ties: three campaigns share the SAME utm_source AND the
// SAME visitor count, differing only in utm_medium — the engines must agree on utm_medium's own
// byte order to pick the same three rows in the same order at a limit that cuts through them.
func TestCHCampaignsFiveTupleTieBreakOrdersByFullChain(t *testing.T) {
	day := bruDate(2026, time.October, 6)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)

	seed := func(t *testing.T, c *database.Client, siteID string) {
		mediums := []string{"email", "social", "cpc"} // deliberately NOT pre-sorted
		for i, medium := range mediums {
			for v := 0; v < 2; v++ { // every row: 2 visitors, same utm_source, same utm_campaign
				rrSeedEvent(t, c, siteID, rrEvent{
					sessionID: fmt.Sprintf("tie5-s-%d-%d", i, v), visitorID: fmt.Sprintf("tie5-v-%d-%d", i, v),
					path: "/x", utmSource: "same-source", utmMedium: medium, utmCampaign: "same-campaign",
					ts: day.Add(time.Duration(i*10+v) * time.Minute),
				})
			}
		}
		// One more distinct, higher-visitor campaign so the tied three are not the ONLY rows (a
		// limit of 2 below then genuinely cuts through the tied group rather than returning
		// everything trivially).
		for v := 0; v < 5; v++ {
			rrSeedEvent(t, c, siteID, rrEvent{
				sessionID: fmt.Sprintf("tie5-lead-s-%d", v), visitorID: fmt.Sprintf("tie5-lead-v-%d", v),
				path: "/x", utmSource: "leader", utmMedium: "email", utmCampaign: "leader-campaign",
				ts: day.Add(time.Duration(500+v) * time.Minute),
			})
		}
	}
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.CampaignStat {
		got, err := c.GetCampaigns(ctx, siteID, start, end, 3, nil)
		if err != nil {
			t.Fatalf("GetCampaigns: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("fixture/oracle mismatch: got %d campaigns, want 3 (1 leader + 2 of the tied 3)", len(got))
		}
		return got
	}
	buildCH := func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.CampaignStat {
		return chBuildExplicit(t, cc, siteID, start, end, "hour", 3, false).Campaigns
	}
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.CampaignStat]{
		{Name: "five_tuple_tie_break", Seed: seed, BuildPG: buildPG, BuildCH: buildCH},
	})
}

// TestCHCampaignsPageviewlessUTMAtFullListLimit ports chdash_equivalence_test.go's own
// TestCHDashboardCampaignsPageviewlessUTMEquivalence fixture (a UTM-tagged session whose ONLY
// qualifying event is a custom event, never a pageview — c_out's LEFT ASOF JOIN finds no enclosing
// visit for it, exercised at length by that test's own doc comment) to the ROUTE's own full-list
// scale: a dozen ordinary ranked campaigns PLUS the pageview-less row, at limit 100 — proving the
// edge case still carries its correctly-unmeasured (nil) bounce/duration once it is one row among
// many, read through GetCampaigns' own leaf, not only read back off an in-isolation dashboard
// build.
func TestCHCampaignsPageviewlessUTMAtFullListLimit(t *testing.T) {
	day := bruDate(2026, time.October, 7)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	const limit = 100

	seed := func(t *testing.T, c *database.Client, siteID string) {
		seedCampaignRows(t, c, siteID, day, "plcamp", []int{10, 9, 8, 7, 6, 5, 4, 3, 2, 1})
		// The pageview-less UTM session: a custom event only, no pageview anywhere in its session.
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "pl-cpv-2", visitorID: "pl-cpv-v2", eventName: "click",
			utmSource: "ads", utmMedium: "cpc", ts: day.Add(600 * time.Minute)})
	}
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.CampaignStat {
		got, err := c.GetCampaigns(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetCampaigns: %v", err)
		}
		return got
	}
	buildCH := func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.CampaignStat {
		return chBuildExplicit(t, cc, siteID, start, end, "hour", limit, false).Campaigns
	}

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.CampaignStat]{
		{Name: "pageviewless_utm_full_list", Seed: seed, BuildPG: buildPG, BuildCH: buildCH},
	})

	// Belt-and-suspenders direct check (the generic ShadowDiff comparison above would still pass
	// if BOTH sides simply dropped the pageview-less row, hiding a real bug just as easily —
	// TestCHDashboardCampaignsPageviewlessUTMEquivalence's own doc comment states the identical
	// reasoning for its dashboard-level sibling).
	t.Run("pageviewless_row_present_and_unmeasured", func(t *testing.T) {
		c, siteID := rrSetup(t)
		ctx := context.Background()
		seed(t, c, siteID)
		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)
		cc := chClient(t)

		dash := chBuildExplicit(t, cc, siteID, start, end, "hour", limit, false)
		found := false
		for _, camp := range dash.Campaigns {
			if camp.Source == "ads" && camp.Medium == "cpc" {
				found = true
				if camp.Visitors != 1 || camp.Pageviews != 1 {
					t.Errorf("pageview-less utm campaign row: got visitors=%d pageviews=%d, want 1/1", camp.Visitors, camp.Pageviews)
				}
				if camp.BounceRate != nil || camp.AvgDuration != nil {
					t.Errorf("pageview-less utm campaign row must carry unmeasured (nil) rates, got bounce=%v avg=%v", camp.BounceRate, camp.AvgDuration)
				}
			}
		}
		if !found {
			t.Fatal("the pageview-less utm campaign row (source=ads, medium=cpc) is missing at the route's own full-list limit")
		}
		// And the Postgres oracle agrees it belongs in a 100-row GetCampaigns call too.
		want, err := c.GetCampaigns(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetCampaigns: %v", err)
		}
		pgFound := false
		for _, camp := range want {
			if camp.Source == "ads" && camp.Medium == "cpc" {
				pgFound = true
			}
		}
		if !pgFound {
			t.Fatal("fixture bug: the Postgres oracle itself dropped the pageview-less utm campaign row")
		}
	})
}

// ─── A10: goal counts ──────────────────────────────────────────────────────────────────────────

// seedGoalRows seeds len(counts) distinct custom event names for siteID, one per counts[i], each
// fired by counts[i] distinct sessions (one event per session — GetGoalCounts' own vkey dedup
// counts distinct PEOPLE, so count == visitors for every row this seeds, like the A6 standard
// dimensions' own seedRankedDimension).
func seedGoalRows(t *testing.T, c *database.Client, siteID string, day time.Time, prefix string, counts []int) []string {
	t.Helper()
	names := make([]string, len(counts))
	for i, count := range counts {
		name := fmt.Sprintf("%s_%02d", prefix, i)
		names[i] = name
		for v := 0; v < count; v++ {
			rrSeedEvent(t, c, siteID, rrEvent{
				sessionID: fmt.Sprintf("%s-s-%d-%d", prefix, i, v), visitorID: fmt.Sprintf("%s-v-%d-%d", prefix, i, v),
				eventName: name, path: "/x",
				ts: day.Add(time.Duration(i*50+v) * time.Minute),
			})
		}
	}
	return names
}

func chGoalsCase(name string, day time.Time, prefix string, counts []int, limit int) CHReadEquivalenceCase[[]*database.GoalCountStat] {
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	return CHReadEquivalenceCase[[]*database.GoalCountStat]{
		Name: name,
		Seed: func(t *testing.T, c *database.Client, siteID string) {
			seedGoalRows(t, c, siteID, day, prefix, counts)
		},
		BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.GoalCountStat {
			got, err := c.GetGoalCounts(ctx, siteID, start, end, limit, nil)
			if err != nil {
				t.Fatalf("GetGoalCounts: %v", err)
			}
			return got
		},
		BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.GoalCountStat {
			// GoalsLimit is its OWN statement parameter (chGoalsBuiltLimit, internal/api/
			// chread_goals.go) — chBuildExplicit always builds it at 100, so truncating the
			// returned slice ourselves here reproduces chGoalsArm's own
			// chListTruncate(..., limit) contract (never return more than this case's own limit)
			// without needing internal/api in this package (which would cycle).
			rows := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).GoalCounts
			if limit >= len(rows) {
				return rows
			}
			return rows[:limit]
		},
	}
}

// TestCHGoalsEquivalenceAtDefaultAndCeilingLimit proves GetGoalCounts' own equivalence at the
// route's real default (20, GetGoalStatsHandler's own ParseLimit default) AND at chGoalsBuiltLimit
// (100) — the GoalsLimit ceiling every ClickHouse build is made at (internal/api/chread_goals.go's
// own header comment) — against 24 seeded goals, with a tie exactly at the limit-20 cutoff (counts
// include two equal values straddling rank 20/21) broken by event_name's own byte order.
func TestCHGoalsEquivalenceAtDefaultAndCeilingLimit(t *testing.T) {
	day := bruDate(2026, time.October, 8)
	counts := make([]int, 24)
	for i := range counts {
		counts[i] = 24 - i
	}
	// Force a tie exactly at the rank-20 cutoff: indices 19 and 20 (0-based) share a count.
	counts[19] = counts[20]

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.GoalCountStat]{
		chGoalsCase("limit20_default_tie_at_cutoff", day, "goal", counts, 20),
		chGoalsCase("limit100_ceiling_fullset", day, "goal", counts, 100),
	})
}

// TestCHGoalsTieBreakSurvivesReversedPhysicalRowOrder is a second, more adversarial tie-break case
// than TestCHGoalsEquivalenceAtDefaultAndCeilingLimit's own, and the one MEASURED to actually
// distinguish a present tie-break from an absent one (see this function's own finding below).
// `pulse.events`' MergeTree key is `ORDER BY (site_id, timestamp, id)` (internal/cdc/schema.sql),
// so a naive first guess — seed the alphabetically LATER name with an EARLIER timestamp — tests
// whether physical scan order leaks through. It does not: MEASURED directly against this
// ClickHouse build (25.8.33.6), `row_number() OVER (ORDER BY count DESC)` with NO secondary key
// orders a tied GROUP BY's output by the aggregation's own internal HASH order, independent of
// both insertion order and timestamp order (confirmed with a bare `GROUP BY name ORDER BY count
// DESC` outside this statement entirely: "goal_a, goal_c, goal_g, goal_e, goal_d, goal_f, goal_b,
// goal_h" — neither alphabetical nor insertion order). So the two event names below ("goal_b",
// "goal_c") are not arbitrary: they are the SPECIFIC pair measured, on this exact ClickHouse
// build, to hash in the OPPOSITE order from their byte/alphabetical one (goal_c before goal_b with
// no tie-break; goal_b before goal_c is the correct, byte-ordered answer) — proven below by
// mutating the production ORDER BY and confirming this case alone (unlike the sequential-name
// suite above, whose names happen not to expose the same hash collision) fails.
func TestCHGoalsTieBreakSurvivesReversedPhysicalRowOrder(t *testing.T) {
	day := bruDate(2026, time.October, 11)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)

	seed := func(t *testing.T, c *database.Client, siteID string) {
		for v := 0; v < 2; v++ {
			rrSeedEvent(t, c, siteID, rrEvent{sessionID: fmt.Sprintf("tiegoal-c-s-%d", v), visitorID: fmt.Sprintf("tiegoal-c-v-%d", v),
				eventName: "goal_c", path: "/x", ts: day.Add(time.Duration(v) * time.Minute)})
		}
		for v := 0; v < 2; v++ {
			rrSeedEvent(t, c, siteID, rrEvent{sessionID: fmt.Sprintf("tiegoal-b-s-%d", v), visitorID: fmt.Sprintf("tiegoal-b-v-%d", v),
				eventName: "goal_b", path: "/x", ts: day.Add(time.Duration(100+v) * time.Minute)})
		}
		// A higher-count leader so a limit of 2 cuts strictly through the tied pair.
		for v := 0; v < 5; v++ {
			rrSeedEvent(t, c, siteID, rrEvent{sessionID: fmt.Sprintf("tiegoal-lead-s-%d", v), visitorID: fmt.Sprintf("tiegoal-lead-v-%d", v),
				eventName: "leader", path: "/x", ts: day.Add(time.Duration(200+v) * time.Minute)})
		}
	}
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.GoalCountStat {
		got, err := c.GetGoalCounts(ctx, siteID, start, end, 2, nil)
		if err != nil {
			t.Fatalf("GetGoalCounts: %v", err)
		}
		if len(got) != 2 || got[0].EventName != "leader" || got[1].EventName != "goal_b" {
			t.Fatalf("fixture/oracle mismatch: got %+v, want [leader, goal_b] (byte-order tie-break)", got)
		}
		return got
	}
	buildCH := func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.GoalCountStat {
		rows := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).GoalCounts
		if len(rows) < 2 {
			return rows
		}
		return rows[:2]
	}
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.GoalCountStat]{
		{Name: "reversed_physical_order_tie_break", Seed: seed, BuildPG: buildPG, BuildCH: buildCH},
	})
}

// TestCHGoalsNativeOnlyProvenanceMatchesPostgres proves every field GetGoalStatsHandler's wire
// shape carries beyond Count/Visitors/DisplayName — Instrument, NativeCount, NativeVisitors —
// agrees with the Postgres oracle's own native-only (span == nil) branch, which is the ONLY branch
// the ClickHouse engine can ever be compared against (chGoalsEligible refuses eligibility outright
// whenever an import span is in range, internal/api/chread_goals.go's own header comment) — every
// row the engine returns must read back exactly "measured", never "imported"/"mixed".
func TestCHGoalsNativeOnlyProvenanceMatchesPostgres(t *testing.T) {
	day := bruDate(2026, time.October, 9)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)

	c, siteID := rrSetup(t)
	ctx := context.Background()
	seedGoalRows(t, c, siteID, day, "prov", []int{5, 3, 1})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)
	cc := chClient(t)

	want, err := c.GetGoalCounts(ctx, siteID, start, end, 20, nil)
	if err != nil {
		t.Fatalf("GetGoalCounts: %v", err)
	}
	if len(want) == 0 {
		t.Fatal("fixture bug: the Postgres oracle itself returned no goal rows")
	}
	for _, g := range want {
		if g.Instrument != database.InstrumentMeasured {
			t.Fatalf("fixture bug: Postgres oracle row %q has Instrument=%q, want %q (span must be nil for this test to prove anything)", g.EventName, g.Instrument, database.InstrumentMeasured)
		}
	}

	got := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).GoalCounts
	if len(got) != len(want) {
		t.Fatalf("got %d goal rows, want %d", len(got), len(want))
	}
	for i, g := range got {
		if g.Instrument != database.InstrumentMeasured {
			t.Errorf("row %d (%q): Instrument = %q, want %q", i, g.EventName, g.Instrument, database.InstrumentMeasured)
		}
		if g.NativeCount != g.Count {
			t.Errorf("row %d (%q): NativeCount = %d, want %d (== Count, native-only)", i, g.EventName, g.NativeCount, g.Count)
		}
		if g.NativeVisitors != g.Visitors {
			t.Errorf("row %d (%q): NativeVisitors = %d, want %d (== Visitors, native-only)", i, g.EventName, g.NativeVisitors, g.Visitors)
		}
	}
	if diffs := database.ShadowDiff(got, want); len(diffs) != 0 {
		t.Errorf("goal rows disagree with the Postgres oracle: %d diff(s), first %q (got=%+v want=%+v)", len(diffs), diffs[0].Path, got, want)
	}
}
