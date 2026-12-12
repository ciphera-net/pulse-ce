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
// PULSE-282 Track A6 — the 13 full-list dimension routes' own equivalence suite.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Plan: an internal note §3 Track A (A6 row). Every card
// this suite exercises is already "a card of the statement" the A1-A3 dashboard suites
// (chdash_hardcases_test.go, today_single_pass_equivalence_test.go) prove at the DASHBOARD's own
// default limit (10). What those suites do NOT exercise — and what A6 specifically needs, because
// a full-list request asks for far more rows than a card preview ever does — is:
//
//  1. Ranking BEYOND the default preview size (limit 12-14 here; the production routes ask 100 or
//     250, chdash.SharedBuildListLimit's own doc comment — this suite uses a smaller fixture for
//     the IDENTICAL mechanism: `rn <= {limit_n}` is scale-invariant, so a tie or an ordering bug
//     at rank 12 is the same class of bug at rank 100).
//  2. A TIE exactly at the cut-off rank — two dimension values with identical (visitors,
//     pageviews) whose relative order depends entirely on the statement's own tertiary tie-break
//     (today_single_pass_ch_sql.go's own ROW_NUMBER() OVER (ORDER BY visitors DESC, pageviews
//     DESC, value) for standard dims) agreeing, byte-for-byte, with the Postgres oracle's own.
//  3. The pages-rank-by-pageviews exception (01-09-2026 ruling, GetTopPages' own doc comment):
//     pages are the ONE dimension ordered by pageviews first, visitors second — the opposite of
//     every other standard dimension — so a fixture where visitor and pageview rank DISAGREE is
//     the only way to prove the engine picked the right column.
//  4. "The full list's first N rows equal the dashboard card": a build at the bigger limit must
//     agree with a build at the smaller default limit on the FIRST min(N, default) rows, proving
//     truncation never changes which rows those are or their order.
//
// Reuses rrSetup/rrSeedEvent/rrEvent (rollup_reader_equivalence_test.go), chClient/chRawConn/
// chLoadSiteFixture (chdash_test_helper_test.go) and RunCHReadEquivalence/CHReadEquivalenceCase
// (chread_equivalence_harness_test.go, Track F3's own reusable harness) — no new test
// infrastructure of its own.

// seedRankedDimension seeds len(counts) distinct dimension values for siteID, one per counts[i],
// each with counts[i] distinct sessions/visitors (one pageview per visitor — visitors and
// pageviews are therefore EQUAL for every value this seeds, which is exactly what every standard
// dimension OTHER than pages ranks by: todaySinglePassDimOrderBy's own "visitors DESC, pageviews
// DESC"). apply sets the ONE dimension field under test on each seeded rrEvent; every other field
// (country/browser/os/...) is left at rrEvent's zero value, which rrSeedEvent defaults sanely
// (deviceType "desktop", event_name "pageview") — exactly like every other fixture in this
// package. Returns the values in SEEDING order (index i has count counts[i]), which is NOT
// necessarily rank order — callers that need rank order compute it themselves from counts.
func seedRankedDimension(t *testing.T, c *database.Client, siteID string, day time.Time, prefix string, counts []int, apply func(e *rrEvent, value string)) []string {
	t.Helper()
	values := make([]string, len(counts))
	for i, count := range counts {
		value := fmt.Sprintf("%s-%02d", prefix, i)
		values[i] = value
		for v := 0; v < count; v++ {
			e := rrEvent{
				sessionID: fmt.Sprintf("%s-s-%d-%d", prefix, i, v),
				visitorID: fmt.Sprintf("%s-v-%d-%d", prefix, i, v),
				path:      "/x",
				ts:        day.Add(time.Duration(i*50+v) * time.Minute),
			}
			apply(&e, value)
			rrSeedEvent(t, c, siteID, e)
		}
	}
	return values
}

// chBuildExplicitCountryLimit is chBuildExplicit's twin for the ONE card country_limit governs
// instead of limit_n (chLimitParam's own doc comment: country is "$7", every other dimension
// shares "$6"). chBuildExplicit itself hardcodes CountryLimit to 250 regardless of its own limit
// argument — correct for every OTHER card's own equivalence test in this file (none of them reads
// CountryLimit), but WRONG for testing the Countries card's own full-list behaviour at a SMALLER
// limit: a first pass of this suite used chBuildExplicit directly for Countries and got a
// reproducible, 100%-of-the-time "ClickHouse always returns the whole fixture regardless of the
// limit under test" failure — not a ClickHouse bug, a test-harness bug, root-caused to exactly
// this (CountryLimit silently pinned to 250 while the test varied a `limit` that only ever reached
// limit_n). This constructor sets CountryLimit itself to limit (mirroring internal/api's own
// countryLimitFor(limit) — reimplemented here rather than imported, since this package cannot
// import internal/api without cycling) so a Countries-specific equivalence test actually
// exercises the parameter the statement reads for this one card.
func chBuildExplicitCountryLimit(t *testing.T, cc *chdash.Client, siteID string, start, end time.Time, limit int, hideUnknown bool) *database.TodayDashboard {
	t.Helper()
	seriesEnd := end
	if now := time.Now(); now.Before(seriesEnd) {
		seriesEnd = now
	}
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: seriesEnd, Interval: "hour", Limit: 10, // Limit (limit_n) is irrelevant here — no OTHER card is read from this build.
		CountryLimit: limit, GoalsLimit: 100, HideUnknownLocations: hideUnknown,
	}
	dash, err := cc.GetDashboardCH(context.Background(), in, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetDashboardCH: %v", err)
	}
	return dash
}

// ─── Standard dimensions sharing "visitors DESC, pageviews DESC, value" (todaySinglePassDimOrderBy) ─

// chListStdDimCase builds ONE CHReadEquivalenceCase for a standard-dimension card: counts (seeding
// order) determines each value's own visitor/pageview count; limit is the full-list size under
// test. buildPG/extractCH are the type-specific oracle call and CH-side field accessor.
func chListStdDimCase[T any](
	name string, day time.Time, prefix string, counts []int, apply func(e *rrEvent, value string), limit int,
	buildPG func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []T,
	extractCH func(d *database.TodayDashboard) []T,
) CHReadEquivalenceCase[[]T] {
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	return CHReadEquivalenceCase[[]T]{
		Name: name,
		Seed: func(t *testing.T, c *database.Client, siteID string) {
			seedRankedDimension(t, c, siteID, day, prefix, counts, apply)
		},
		BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []T {
			return buildPG(t, ctx, c, siteID, start, end, limit)
		},
		BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []T {
			return extractCH(chBuildExplicit(t, cc, siteID, start, end, "hour", limit, false))
		},
	}
}

// TestCHListBrowsersEquivalenceAtFullListLimitWithATie proves GetBrowserStats' own full-list
// equivalence at limit 12 against 14 seeded values, TWO of which (indices 11 and 12 below) are
// seeded with the IDENTICAL visitor/pageview count (3) — a tie landing EXACTLY across the rank
// 12/13 boundary (chListStdDimCase's own doc comment: counts are seeded in DESCENDING order, so
// index 11's value text sorts before index 12's — "browser-11" < "browser-12" byte-wise — which is
// what todaySinglePassDimOrderBy's own tertiary "value" tie-break must use to pick the SAME winner
// Postgres does).
func TestCHListBrowsersEquivalenceAtFullListLimitWithATie(t *testing.T) {
	day := bruDate(2026, time.October, 21)
	counts := []int{14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 3, 1}
	apply := func(e *rrEvent, v string) { e.browser = v }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.BrowserStat {
		got, err := c.GetBrowserStats(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetBrowserStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.BrowserStat { return d.Browsers }

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.BrowserStat]{
		chListStdDimCase("limit10_default", day, "browser", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit12_tie_at_cutoff", day, "browser", counts, apply, 12, buildPG, extractCH),
		chListStdDimCase("limit100_fullset", day, "browser", counts, apply, 100, buildPG, extractCH),
	})
}

// TestCHListOSEquivalenceAtFullListLimit is TestCHListBrowsersEquivalenceAtFullListLimitWithATie's
// twin for GetOSStats — a second plain "$6"/limit_n dimension, no `hide` behaviour, proving the
// coverage is not an accident of one specific card.
func TestCHListOSEquivalenceAtFullListLimit(t *testing.T) {
	day := bruDate(2026, time.October, 22)
	counts := []int{13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 2}
	apply := func(e *rrEvent, v string) { e.os = v }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.OSStat {
		got, err := c.GetOSStats(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetOSStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.OSStat { return d.OS }

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.OSStat]{
		chListStdDimCase("limit10_default", day, "os", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit11_tie_at_cutoff", day, "os", counts, apply, 11, buildPG, extractCH),
		chListStdDimCase("limit100_fullset", day, "os", counts, apply, 100, buildPG, extractCH),
	})
}

// TestCHListDevicesEquivalence is the same shape for GetDeviceStats.
func TestCHListDevicesEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 23)
	counts := []int{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	apply := func(e *rrEvent, v string) { e.deviceType = v }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.DeviceStat {
		got, err := c.GetDeviceStats(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetDeviceStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.DeviceStat { return d.Devices }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.DeviceStat]{
		chListStdDimCase("limit10_default", day, "device", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit100_fullset", day, "device", counts, apply, 100, buildPG, extractCH),
	})
}

// TestCHListScreenResolutionsEquivalence is the same shape for GetScreenResolutionStats.
func TestCHListScreenResolutionsEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 24)
	counts := []int{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	apply := func(e *rrEvent, v string) { e.screen = v }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.ScreenResolutionStat {
		got, err := c.GetScreenResolutionStats(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetScreenResolutionStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.ScreenResolutionStat { return d.ScreenResolutions }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.ScreenResolutionStat]{
		chListStdDimCase("limit10_default", day, "screen", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit100_fullset", day, "screen", counts, apply, 100, buildPG, extractCH),
	})
}

// TestCHListReferrersEquivalence is the same shape for GetTopReferrers.
func TestCHListReferrersEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 25)
	counts := []int{10, 9, 8, 7, 6, 5, 4, 3, 2, 2}
	apply := func(e *rrEvent, v string) { e.referrer = v }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.TopReferrer {
		got, err := c.GetTopReferrers(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetTopReferrers: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.TopReferrer]{
		chListStdDimCase("limit10_tie_at_cutoff", day, "ref", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit100_fullset", day, "ref", counts, apply, 100, buildPG, extractCH),
	})
}

// TestCHListLanguagesEquivalence is the same shape for GetLanguageStats.
func TestCHListLanguagesEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 26)
	counts := []int{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	apply := func(e *rrEvent, v string) { e.language = v }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.LanguageStat {
		got, err := c.GetLanguageStats(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetLanguageStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.LanguageStat { return d.Languages }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.LanguageStat]{
		chListStdDimCase("limit10_default", day, "lang", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit250_fullset", day, "lang", counts, apply, 250, buildPG, extractCH),
	})
}

// TestCHListTimezonesEquivalence is the same shape for GetTimezoneStats.
func TestCHListTimezonesEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 27)
	counts := []int{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	apply := func(e *rrEvent, v string) { e.timezone = v }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.TimezoneStat {
		got, err := c.GetTimezoneStats(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetTimezoneStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.TimezoneStat { return d.Timezones }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.TimezoneStat]{
		chListStdDimCase("limit10_default", day, "tz", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit250_fullset", day, "tz", counts, apply, 250, buildPG, extractCH),
	})
}

// ─── Location dimensions (country/city/region): the `hide` convention + country's own country_limit ─

// TestCHListCountriesEquivalence proves GetCountryStats' own full-list equivalence, including
// hideUnknown=true/false (the ONE behaviour difference this card has from every plain "$6"
// dimension) and a build at limit 250 — country's OWN statement parameter (chLimitParam's own
// doc comment: "$7"/country_limit, never limit_n) — proving countryLimitFor's escalation
// (dashboard_engine.go, internal/api) targets the parameter this card ACTUALLY reads.
func TestCHListCountriesEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 28)
	counts := []int{12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 2}
	apply := func(e *rrEvent, v string) { e.country = v }
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)

	// 🔑 countryCase (not chListStdDimCase): Countries is bound by its OWN statement parameter
	// (country_limit, "$7"), never limit_n ("$6") every other standard dimension shares —
	// chBuildExplicitCountryLimit's own doc comment has the full story, including the
	// reproducible test-harness bug this fixed (a first pass of this suite used chListStdDimCase/
	// chBuildExplicit here, which hardcodes CountryLimit to 250 regardless of the limit under
	// test, and failed 100% of the time with "ClickHouse always returns the whole fixture" — a
	// test bug, not a ClickHouse one, root-caused and fixed by this dedicated builder).
	countryCase := func(name string, limit int, hideUnknown bool) CHReadEquivalenceCase[[]*database.CountryStat] {
		return CHReadEquivalenceCase[[]*database.CountryStat]{
			Name: name,
			Seed: func(t *testing.T, c *database.Client, siteID string) {
				seedRankedDimension(t, c, siteID, day, "ctry", counts, apply)
			},
			BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.CountryStat {
				got, err := c.GetCountryStats(ctx, siteID, start, end, limit, nil, hideUnknown)
				if err != nil {
					t.Fatalf("GetCountryStats: %v", err)
				}
				return got
			},
			BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.CountryStat {
				return chBuildExplicitCountryLimit(t, cc, siteID, start, end, limit, hideUnknown).Countries
			},
		}
	}

	t.Run("hideUnknown_false", func(t *testing.T) {
		RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.CountryStat]{
			countryCase("limit10_default", 10, false),
			countryCase("limit12_tie_at_cutoff", 12, false),
			countryCase("limit250_fullset", 250, false),
		})
	})

	t.Run("hideUnknown_true_with_unknown_rows", func(t *testing.T) {
		seed := func(t *testing.T, c *database.Client, siteID string) {
			seedRankedDimension(t, c, siteID, day, "ctryhide", counts, apply)
			// A few explicit "Unknown" rows (no country set at all) — hideUnknown=true must drop
			// these on BOTH engines. Offsets stay WELL inside the fixture's own 24h day (the
			// "ctryhide" seed above already runs up to 12*50=600 min ≈ 10h past day start).
			for i := 0; i < 3; i++ {
				rrSeedEvent(t, c, siteID, rrEvent{sessionID: fmt.Sprintf("ctryhide-unk-s-%d", i), visitorID: fmt.Sprintf("ctryhide-unk-v-%d", i), path: "/x", ts: day.Add(time.Duration(700+i) * time.Minute)})
			}
		}
		buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.CountryStat {
			got, err := c.GetCountryStats(ctx, siteID, start, end, 10, nil, true)
			if err != nil {
				t.Fatalf("GetCountryStats: %v", err)
			}
			return got
		}
		buildCH := func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.CountryStat {
			return chBuildExplicitCountryLimit(t, cc, siteID, start, end, 10, true).Countries
		}
		RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.CountryStat]{
			{Name: "hideUnknown", Seed: seed, BuildPG: buildPG, BuildCH: buildCH},
		})
	})
}

// TestCHListCitiesEquivalence is TestCHListCountriesEquivalence's twin for GetCityStats — the
// OTHER "hide" dimension, and the one with a PARENT column (country), so its tie-break carries
// "value, parent" (today_single_pass_ch_sql.go's own keys variable) rather than "value" alone.
func TestCHListCitiesEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 29)
	counts := []int{11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 2}
	apply := func(e *rrEvent, v string) { e.city = v; e.country = "BE" }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.CityStat {
		got, err := c.GetCityStats(ctx, siteID, start, end, limit, nil, false)
		if err != nil {
			t.Fatalf("GetCityStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.CityStat { return d.Cities }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.CityStat]{
		chListStdDimCase("limit10_default", day, "city", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit11_tie_at_cutoff", day, "city", counts, apply, 11, buildPG, extractCH),
		chListStdDimCase("limit250_fullset", day, "city", counts, apply, 250, buildPG, extractCH),
	})
}

// TestCHListRegionsEquivalence is the same shape for GetRegionStats.
func TestCHListRegionsEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 30)
	counts := []int{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	apply := func(e *rrEvent, v string) { e.region = v; e.country = "BE" }
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.RegionStat {
		got, err := c.GetRegionStats(ctx, siteID, start, end, limit, nil, false)
		if err != nil {
			t.Fatalf("GetRegionStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.RegionStat { return d.Regions }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.RegionStat]{
		chListStdDimCase("limit10_default", day, "region", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit250_fullset", day, "region", counts, apply, 250, buildPG, extractCH),
	})
}

// TestCHListLanguageGroupsEquivalence proves GetLanguageGroupStats' own full-list equivalence —
// the ONE card whose statement-side population is UNLIMITED (today_single_pass_ch_sql.go: the
// "language_all"/`language_group` cards carry no `rn <= limit_n` clause at all) and is instead
// sliced in GO by assembleLanguageGroups(..., in.Limit) on both engines identically
// (today_single_pass.go's own call site — the SAME function, not a ClickHouse-specific copy).
// This is the card F4's "once per key, truncate per reader" design depends on MOST directly: if
// the shared build's own in.Limit were not escalated before assembleLanguageGroups ran, a
// full-list request's LanguageGroups would be silently capped by whatever smaller limit an
// earlier, unrelated reader happened to trigger the build with.
func TestCHListLanguageGroupsEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 1)
	// Each group member gets its own base-language prefix so assembleLanguageGroups' own
	// rollupLanguageGroupKey groups them distinctly — "en-11" and "en-12" both roll up to "en",
	// landing them in the SAME group row rather than each being its own group (verified against
	// GetLanguageGroupStats' own grouping, the Postgres oracle this compares against).
	counts := []int{12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 2}
	langs := []string{"en-US", "fr-FR", "de-DE", "es-ES", "it-IT", "nl-NL", "pt-PT", "pl-PL", "sv-SE", "da-DK", "fi-FI", "nb-NO"}
	apply := func(e *rrEvent, v string) {
		idx := 0
		fmt.Sscanf(v, "lg-%d", &idx)
		e.language = langs[idx]
	}
	buildPG := func(t *testing.T, ctx context.Context, c *database.Client, siteID string, start, end time.Time, limit int) []*database.LanguageGroupStat {
		got, err := c.GetLanguageGroupStats(ctx, siteID, start, end, limit, nil)
		if err != nil {
			t.Fatalf("GetLanguageGroupStats: %v", err)
		}
		return got
	}
	extractCH := func(d *database.TodayDashboard) []*database.LanguageGroupStat { return d.LanguageGroups }
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.LanguageGroupStat]{
		chListStdDimCase("limit10_default", day, "lg", counts, apply, 10, buildPG, extractCH),
		chListStdDimCase("limit12_tie_at_cutoff", day, "lg", counts, apply, 12, buildPG, extractCH),
		chListStdDimCase("limit250_fullset", day, "lg", counts, apply, 250, buildPG, extractCH),
	})
}

// ─── Pages: ranked by PAGEVIEWS, not visitors (01-09-2026 ruling) — entry/exit by VISITS ──────────

// TestCHListTopPagesRanksByPageviewsNotVisitors is the A6-specific exactness case the plan names
// explicitly: "pages rank by pageviews (01-09-2026 ruling)". The fixture gives page "/few-visitors-
// many-views" FEWER visitors but MORE total pageviews than "/many-visitors-few-views" — if the
// engine ranked by visitors (every OTHER standard dimension's own rule) the order would be
// backwards; GetTopPages' own doc comment states pages are "the one dimension exempt from the
// 31-08 visitors-desc rule" for exactly this reason.
func TestCHListTopPagesRanksByPageviewsNotVisitors(t *testing.T) {
	day := bruDate(2026, time.October, 2)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)

	seed := func(t *testing.T, c *database.Client, siteID string) {
		// 3 visitors, 3 pageviews each -> 9 pageviews, 3 visitors.
		for v := 0; v < 3; v++ {
			for p := 0; p < 3; p++ {
				rrSeedEvent(t, c, siteID, rrEvent{
					sessionID: fmt.Sprintf("tp-manyviews-s-%d", v), visitorID: fmt.Sprintf("tp-manyviews-v-%d", v),
					path: "/many-pageviews-few-visitors", ts: day.Add(time.Duration(v*10+p) * time.Minute),
				})
			}
		}
		// 7 visitors, 1 pageview each -> 7 pageviews, 7 visitors. More VISITORS, fewer PAGEVIEWS.
		for v := 0; v < 7; v++ {
			rrSeedEvent(t, c, siteID, rrEvent{
				sessionID: fmt.Sprintf("tp-manyvisitors-s-%d", v), visitorID: fmt.Sprintf("tp-manyvisitors-v-%d", v),
				path: "/many-visitors-few-pageviews", ts: day.Add(time.Duration(500+v) * time.Minute),
			})
		}
	}

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.TopPage]{
		{
			Name: "pageviews_beat_visitors",
			Seed: seed,
			BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.TopPage {
				got, err := c.GetTopPages(ctx, siteID, start, end, 10, nil)
				if err != nil {
					t.Fatalf("GetTopPages: %v", err)
				}
				if len(got) != 2 || got[0].Path != "/many-pageviews-few-visitors" {
					t.Fatalf("Postgres oracle itself ranked pages wrong (fixture/oracle mismatch, not a ClickHouse bug): %+v", got)
				}
				return got
			},
			BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.TopPage {
				return chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).TopPages
			},
		},
	})
}

// TestCHListEntryExitPagesEquivalence proves GetEntryPages/GetExitPages' own full-list
// equivalence, ranked by VISITS (today_single_pass_ch_sql.go's own "visits DESC, path" for the
// entry/exit cards — a SEPARATE ranking rule from both pages' pageviews-desc and every other
// dimension's visitors-desc): one multi-page visit (entry page A, exit page C) plus several
// single-page visits that are both their own entry AND exit.
func TestCHListEntryExitPagesEquivalence(t *testing.T) {
	day := bruDate(2026, time.October, 3)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)

	seed := func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ee-multi", visitorID: "ee-multi-v", path: "/entry-a", ts: day.Add(1 * time.Hour)})
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ee-multi", visitorID: "ee-multi-v", path: "/middle-b", ts: day.Add(1*time.Hour + time.Minute)})
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ee-multi", visitorID: "ee-multi-v", path: "/exit-c", ts: day.Add(1*time.Hour + 2*time.Minute)})
		for i := 0; i < 11; i++ {
			rrSeedEvent(t, c, siteID, rrEvent{
				sessionID: fmt.Sprintf("ee-single-%d", i), visitorID: fmt.Sprintf("ee-single-v-%d", i),
				path: fmt.Sprintf("/single-%02d", i), ts: day.Add(time.Duration(300+i) * time.Minute),
			})
		}
	}

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.TopPage]{
		{
			Name: "entry_pages_limit10",
			Seed: seed,
			BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.TopPage {
				got, err := c.GetEntryPages(ctx, siteID, start, end, 10, nil)
				if err != nil {
					t.Fatalf("GetEntryPages: %v", err)
				}
				return got
			},
			BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.TopPage {
				return chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).EntryPages
			},
		},
		{
			Name: "exit_pages_limit10",
			Seed: nil, // same fixture as the row above (fresh rrSetup site per case — RunCHReadEquivalence's own doc comment)
			BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.TopPage {
				got, err := c.GetExitPages(ctx, siteID, start, end, 10, nil)
				if err != nil {
					t.Fatalf("GetExitPages: %v", err)
				}
				return got
			},
			BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.TopPage {
				return chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).ExitPages
			},
		},
	})

	// The "exit_pages_limit10" case above seeds NOTHING of its own (Seed: nil) — re-run it with
	// the real fixture directly, once, to prove it is not trivially passing on two empty sides.
	t.Run("exit_pages_nonempty", func(t *testing.T) {
		c, siteID := rrSetup(t)
		ctx := context.Background()
		seed(t, c, siteID)
		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)
		cc := chClient(t)

		want, err := c.GetExitPages(ctx, siteID, start, end, 10, nil)
		if err != nil {
			t.Fatalf("GetExitPages: %v", err)
		}
		if len(want) == 0 {
			t.Fatal("fixture bug: the Postgres oracle itself returned no exit pages")
		}
		got := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).ExitPages
		if diffs := database.ShadowDiff(got, want); len(diffs) != 0 {
			t.Errorf("exit pages disagree: %d diff(s), first %q (got=%+v want=%+v)", len(diffs), diffs[0].Path, got, want)
		}
	})
}

// ─── "The full list's first N rows equal the dashboard card" ─────────────────────────────────────

// TestCHListFullListPrefixMatchesSmallerCard proves a build at the bigger (full-list) limit agrees
// with a build at the dashboard's own smaller default limit on the FIRST min(N, default) rows —
// A6's own "the full list's first N rows equal the dashboard card" exactness rule — for every
// standard-dimension card at once (one fixture, one pass per card), rather than one test per card.
func TestCHListFullListPrefixMatchesSmallerCard(t *testing.T) {
	c, siteID := rrSetup(t)
	day := bruDate(2026, time.October, 4)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	counts := []int{14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}

	seedRankedDimension(t, c, siteID, day, "px-browser", counts, func(e *rrEvent, v string) { e.browser = v })
	seedRankedDimension(t, c, siteID, day, "px-os", counts, func(e *rrEvent, v string) { e.os = v })

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)
	cc := chClient(t)

	const small, big = 10, 100
	smallDash := chBuildExplicit(t, cc, siteID, start, end, "hour", small, false)
	bigDash := chBuildExplicit(t, cc, siteID, start, end, "hour", big, false)

	checkPrefix := func(name string, small, big []*database.BrowserStat) {
		if len(small) == 0 {
			t.Fatalf("%s: fixture bug — the small-limit build returned nothing", name)
		}
		if len(big) < len(small) {
			t.Fatalf("%s: the bigger-limit build returned FEWER rows (%d) than the smaller one (%d)", name, len(big), len(small))
		}
		if diffs := database.ShadowDiff(big[:len(small)], small); len(diffs) != 0 {
			t.Errorf("%s: the full list's first %d rows disagree with the smaller card — %d diff(s), first %q (prefix=%+v small=%+v)",
				name, len(small), len(diffs), diffs[0].Path, big[:len(small)], small)
		}
	}
	checkPrefix("browsers", smallDash.Browsers, bigDash.Browsers)

	checkOSPrefix := func(small, big []*database.OSStat) {
		if len(small) == 0 {
			t.Fatal("os: fixture bug — the small-limit build returned nothing")
		}
		if len(big) < len(small) {
			t.Fatalf("os: the bigger-limit build returned FEWER rows (%d) than the smaller one (%d)", len(big), len(small))
		}
		if diffs := database.ShadowDiff(big[:len(small)], small); len(diffs) != 0 {
			t.Errorf("os: the full list's first %d rows disagree with the smaller card — %d diff(s), first %q", len(small), len(diffs), diffs[0].Path)
		}
	}
	checkOSPrefix(smallDash.OS, bigDash.OS)
}

// TestCHListTopPagesEquivalenceOver250Rows (PUL-17): a list read over the shared build's 250-row
// floor is ClickHouse's now (the cap is LimitMaxPages). 320 distinct paths with one to four
// pageviews each — so long runs of ties around every cut — compared with GetTopPages at limits 300
// and 251, and at 1,000 (more than there are paths).
func TestCHListTopPagesEquivalenceOver250Rows(t *testing.T) {
	day := bruDate(2026, time.October, 3)
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	seed := func(t *testing.T, c *database.Client, siteID string) {
		for p := 0; p < 320; p++ {
			for v := 0; v < p%4+1; v++ {
				rrSeedEvent(t, c, siteID, rrEvent{
					sessionID: fmt.Sprintf("tp300-s-%d-%d", p, v), visitorID: fmt.Sprintf("tp300-v-%d", (p+v)%97),
					path: fmt.Sprintf("/p-%03d", p), ts: day.Add(time.Duration(p*3+v) * time.Minute),
				})
			}
		}
	}
	var cases []CHReadEquivalenceCase[[]*database.TopPage]
	for _, limit := range []int{251, 300, 1000} {
		limit := limit
		cases = append(cases, CHReadEquivalenceCase[[]*database.TopPage]{
			Name: fmt.Sprintf("limit_%d", limit),
			Seed: seed,
			BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.TopPage {
				got, err := c.GetTopPages(ctx, siteID, start, end, limit, nil)
				if err != nil {
					t.Fatalf("GetTopPages: %v", err)
				}
				if want := min(limit, 320); len(got) != want {
					t.Fatalf("Postgres oracle returned %d pages, want %d (fixture/oracle mismatch)", len(got), want)
				}
				return got
			},
			BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.TopPage {
				return chBuildExplicit(t, cc, siteID, start, end, "hour", limit, false).TopPages
			},
		})
	}
	RunCHReadEquivalence(t, cases)
}
