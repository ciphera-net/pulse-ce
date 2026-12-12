package database_test

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// PULSE-236, handover 35 §1.5: the standalone UTM dimension breakdown's raw ClickHouse arm
// (chdash.Client.GetUTMDimensionCH, built on database.UTMDimensionClickHouseSQL) must return
// exactly what the Postgres leaf (GetUTMDimensionStats) returns, over a non-UTC site timezone, a
// range spanning Brussels' 2026 fall-back DST transition, a repeat visitor across both days (the
// SAME visitor tagged on two different days must count as ONE visitor for the whole range — never
// a sum of each day's own distinct count), and an empty range.
//
// The fixture also exercises the population difference from the Campaigns card this statement
// deliberately does NOT share (utm_dimension_ch_sql.go's own doc comment): a utm_medium-tagged
// event with NO utm_source at all must still count here, and a non-pageview (custom) event with
// no enclosing visit must be attributed via the sentinel tuple, not silently dropped or folded
// into the wrong visit.
func utmFixture(t *testing.T, c *database.Client, siteID string) (day1, day2 time.Time) {
	t.Helper()
	day1 = bruDate(2026, time.October, 24)
	day2 = bruDate(2026, time.October, 25) // the fall-back day itself: 25 real hours

	// utm_medium=email, NO utm_source — the Campaigns population (gated on utm_source) would
	// drop this row entirely; the standalone breakdown must not.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "utm-d1-s1", visitorID: "utm-v1", path: "/a", country: "BE",
		ts: day1.Add(9 * time.Hour), utmMedium: "email", engagedDuration: rrF64(5)})
	// The SAME visitor returns on day 2 (the DST day), a DIFFERENT session, still utm_medium=email
	// — the range's utm_medium breakdown must report exactly ONE visitor for "email" across both
	// days, never two (a per-day count summed would double it).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "utm-d2-s1", visitorID: "utm-v1", path: "/b", country: "BE",
		ts: day2.Add(3 * time.Hour), utmMedium: "email", engagedDuration: rrF64(7)})
	// A custom (non-pageview) event tagged utm_medium=email in a session with NO pageview at all
	// — no enclosing visit exists, so this must be attributed via the ASOF sentinel, counted as
	// its own visitor, never folded into "utm-v1"'s visit or dropped.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "utm-orphan-s", visitorID: "utm-v2", eventName: "signup",
		path: "/c", country: "BE", ts: day2.Add(4 * time.Hour), utmMedium: "email"})
	// A different utm_medium value, so the breakdown ranks more than one row.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "utm-social-s", visitorID: "utm-v3", path: "/d", country: "BE",
		ts: day1.Add(11 * time.Hour), utmMedium: "social", engagedDuration: rrF64(3)})
	// utm_source set ALONE (no utm_medium) — must never appear in a utm_medium breakdown.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "utm-source-only-s", visitorID: "utm-v4", path: "/e", country: "BE",
		ts: day1.Add(12 * time.Hour), utmSource: "newsletter"})
	// Untagged traffic — must never appear in any UTM breakdown.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "utm-none-s", visitorID: "utm-v5", path: "/f", country: "BE",
		ts: day1.Add(13 * time.Hour)})
	return day1, day2
}

func utmDimensionCH(t *testing.T, cc chUTMClient, siteID, dimension string, start, end time.Time, limit int) []*database.UTMStat {
	t.Helper()
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: end, Limit: limit, CountryLimit: 250, GoalsLimit: 100,
	}
	rows, err := cc.GetUTMDimensionCH(context.Background(), in, dimension, time.Now(), 2*time.Second, "", nil, nil, limit)
	if err != nil {
		t.Fatalf("GetUTMDimensionCH(%s): %v", dimension, err)
	}
	return rows
}

func assertUTMStatsEqual(t *testing.T, label string, pg, ch []*database.UTMStat) {
	t.Helper()
	if len(pg) != len(ch) {
		t.Fatalf("%s: %d Postgres rows, %d ClickHouse rows (pg=%v ch=%v)", label, len(pg), len(ch), utmStatDump(pg), utmStatDump(ch))
	}
	for i := range pg {
		p, c := pg[i], ch[i]
		if p.Value != c.Value || p.Visitors != c.Visitors || p.Pageviews != c.Pageviews {
			t.Errorf("%s row %d: pg %s vis=%d pv=%d, ch %s vis=%d pv=%d", label, i, p.Value, p.Visitors, p.Pageviews, c.Value, c.Visitors, c.Pageviews)
		}
		for _, f := range []struct {
			name string
			a, b *float64
		}{{"bounce_rate", p.BounceRate, c.BounceRate}, {"avg_duration", p.AvgDuration, c.AvgDuration}} {
			if (f.a == nil) != (f.b == nil) {
				t.Errorf("%s row %d (%s) %s: pg %v, ch %v (NULL must match NULL)", label, i, p.Value, f.name, floatPtrStr(f.a), floatPtrStr(f.b))
				continue
			}
			if f.a != nil && math.Abs(*f.a-*f.b) > 1e-9*math.Max(1, math.Abs(*f.a)) {
				t.Errorf("%s row %d (%s) %s: pg %v, ch %v", label, i, p.Value, f.name, *f.a, *f.b)
			}
		}
	}
}

func floatPtrStr(p *float64) string {
	if p == nil {
		return "NULL"
	}
	return strconv.FormatFloat(*p, 'g', -1, 64)
}

func utmStatDump(rows []*database.UTMStat) string {
	out := ""
	for _, r := range rows {
		out += r.Value + " "
	}
	return out
}

// chUTMClient is the one method this suite's ClickHouse comparisons need, so the test helpers
// above take an interface rather than *chdash.Client directly — no behavioural difference, just
// keeps this file's own imports minimal (it never needs the chdash package name itself beyond
// chClient's own return type, already imported by chdash_test_helper_test.go in this package).
type chUTMClient interface {
	GetUTMDimensionCH(ctx context.Context, in database.TodaySinglePassInput, dimension string, snapshotAt time.Time, watermarkBudget time.Duration, filterWhere string, filterArgs []any, events []database.EventCondition, limit int) ([]*database.UTMStat, error)
}

func TestCHUTMDimensionEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	day1, day2 := utmFixture(t, c, siteID)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	start := day1
	end := day2.AddDate(0, 0, 1).Add(-time.Microsecond) // [24th, 26th) inclusive of the DST day

	for _, dim := range []string{"utm_medium", "utm_source", "utm_campaign"} {
		pg, err := c.GetUTMDimensionStats(ctx, siteID, start, end, 10, nil, dim)
		if err != nil {
			t.Fatalf("%s: GetUTMDimensionStats: %v", dim, err)
		}
		ch := utmDimensionCH(t, cc, siteID, dim, start, end, 10)
		assertUTMStatsEqual(t, dim, pg, ch)
	}

	// Fixture sanity: the edges the comparison relies on are really present, or the equality
	// above proves less than it claims.
	pg, _ := c.GetUTMDimensionStats(ctx, siteID, start, end, 10, nil, "utm_medium")
	byValue := map[string]*database.UTMStat{}
	for _, s := range pg {
		byValue[s.Value] = s
	}
	// Pageviews here counts EVERY qualifying event, not only pageview-typed ones (stats_utm.go's
	// own doc comment: "every event carrying the tag counts, not only pageviews") — 2 real
	// pageviews (day1 /a, day2 /b) plus 1 custom "signup" event, all three utm_medium=email.
	if s := byValue["email"]; s == nil || s.Visitors != 2 || s.Pageviews != 3 {
		t.Fatalf("fixture: utm_medium=email must be 2 visitors (one returning across the DST day, one orphan custom event) and 3 qualifying events, got %+v", s)
	}
	if s := byValue["social"]; s == nil || s.Visitors != 1 {
		t.Fatalf("fixture: utm_medium=social must be 1 visitor, got %+v", s)
	}
	if len(byValue) != 2 {
		t.Fatalf("fixture: utm_medium breakdown must have exactly 2 rows (email, social) — utm_source-only and untagged traffic must never appear, got %v", utmStatDump(pg))
	}

	// Empty range: a day with no events at all, well clear of the fixture.
	emptyStart := bruDate(2026, time.December, 1)
	emptyEnd := bruDate(2026, time.December, 2).Add(-time.Microsecond)
	pgEmpty, err := c.GetUTMDimensionStats(ctx, siteID, emptyStart, emptyEnd, 10, nil, "utm_medium")
	if err != nil {
		t.Fatalf("empty range: GetUTMDimensionStats: %v", err)
	}
	if pgEmpty != nil {
		t.Fatalf("empty range: Postgres leaf must return nil, got %v", pgEmpty)
	}
	chEmpty := utmDimensionCH(t, cc, siteID, "utm_medium", emptyStart, emptyEnd, 10)
	if chEmpty != nil {
		t.Fatalf("empty range: ClickHouse arm must return nil (matching the Postgres leaf's nil-vs-[] contract), got %v", chEmpty)
	}
}
