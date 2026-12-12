package aggregator_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Shared event fixtures for this package's DB-backed tests. The dashboard_daily equivalence tests
// that lived here went with the dashboard rollup kind and its table (PUL-17 Phase 2, migration
// 242); the Europe/Brussels DST-weekend fixture (setupHourlyRollupFixture) and the event seeder stay
// for the tests that still use them.

var brussels = mustLoadLocation("Europe/Brussels")

func mustLoadLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// rollupEvent is the full set of raw columns the rollup writer reads.
type rollupEvent struct {
	sessionID, visitorID                                   string
	eventName, path, referrer                              string
	country, region, city                                  string
	browser, os, deviceType, screenResolution              string
	language, timezone                                     string
	utmSource, utmMedium, utmCampaign, utmTerm, utmContent string
	ts                                                     time.Time
	engagedDuration, scrollDepth, visibleDuration          *float64
}

func f64(v float64) *float64 { return &v }

func seedRollupEvent(t *testing.T, c *database.Client, siteID string, e rollupEvent) string {
	t.Helper()
	id := uuid.New().String()
	if e.eventName == "" {
		e.eventName = "pageview"
	}
	if e.deviceType == "" {
		e.deviceType = "desktop"
	}
	_, err := c.DB().Exec(`
		INSERT INTO events (
			id, site_id, session_id, visitor_id, event_name, path, referrer,
			country, region, city, browser, os, device_type, screen_resolution,
			language, timezone, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			timestamp, excluded, engaged_duration, scroll_depth, visible_duration
		) VALUES (
			$1, $2, $3, NULLIF($4, ''), $5, $6, NULLIF($7, ''),
			NULLIF($8,''), NULLIF($9,''), NULLIF($10,''), NULLIF($11,''), NULLIF($12,''), $13, NULLIF($14,''),
			NULLIF($15,''), NULLIF($16,''), NULLIF($17,''), NULLIF($18,''), NULLIF($19,''), NULLIF($20,''), NULLIF($21,''),
			$22, false, $23, $24, $25
		)`,
		id, siteID, e.sessionID, e.visitorID, e.eventName, e.path, e.referrer,
		e.country, e.region, e.city, e.browser, e.os, e.deviceType, e.screenResolution,
		e.language, e.timezone, e.utmSource, e.utmMedium, e.utmCampaign, e.utmTerm, e.utmContent,
		e.ts, e.engagedDuration, scrollDepthArg(e.scrollDepth), e.visibleDuration,
	)
	if err != nil {
		t.Fatalf("seed rollup event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	return id
}

// scrollDepth is SMALLINT — nil stays nil, a float is rounded, matching how the tracker sends it.
func scrollDepthArg(f *float64) any {
	if f == nil {
		return nil
	}
	return int16(*f)
}

// dayRange returns [start, end) for the site-local calendar day `date` in loc — the SAME
// construction aggregator.go's buildJobs/dayBounds uses — plus the live-query comparison bound,
// which is INCLUSIVE at the end and one MICROSECOND short of the next day (Postgres timestamptz
// resolution is microseconds; a nanosecond epsilon rounds UP into the next day — the exact trap
// TestTimeSeriesDayBoundary exists to catch, re-applied here rather than re-discovered).
func dayRange(date string, loc *time.Location) (start, end, liveEnd time.Time) {
	y, m, d := 0, 0, 0
	if _, err := fmt.Sscanf(date, "%4d-%2d-%2d", &y, &m, &d); err != nil {
		panic(err)
	}
	start = time.Date(y, time.Month(m), d, 0, 0, 0, 0, loc)
	end = start.AddDate(0, 0, 1)
	liveEnd = end.Add(-time.Microsecond)
	return
}

// ensureMonthlyPartitionForDate creates the `events` partition covering the CALENDAR MONTH the
// given date (YYYY-MM-DD) falls in — regardless of what the server's real CURRENT_DATE happens
// to be when the test runs.
//
// 🔴 B1 (PULSE-182 fix-round w3, BLOCKER): this fixture's own `create_monthly_partition(0)` used
// to be called with the LITERAL 0, i.e. "the partition for CURRENT_DATE's month" — which only
// covers this fixture's HARDCODED 2026-10-24/25 events while the real wall clock the test runs
// under is ALSO in October 2026. `create_monthly_partition`'s own `months_ahead` parameter is
// relative to CURRENT_DATE (migrations/063_improve_partition_management.sql), not absolute, so
// there is no way to ask it for "October 2026" directly — this computes, IN SQL against the
// server's own CURRENT_DATE, the `months_ahead` offset that lands on the TARGET date's month,
// whatever month that server considers "now". A deterministic CI failure from 2026-11-01 (the
// first real month this fixture's events fall outside of) is exactly what this removes — the
// fixture is now correct on any date, forever, not just until the calendar catches up with it.
func ensureMonthlyPartitionForDate(t *testing.T, c *database.Client, date string) {
	t.Helper()
	var monthsAhead int
	err := c.DB().QueryRow(
		`SELECT (EXTRACT(YEAR FROM $1::date) - EXTRACT(YEAR FROM CURRENT_DATE)) * 12
		       + (EXTRACT(MONTH FROM $1::date) - EXTRACT(MONTH FROM CURRENT_DATE))`,
		date,
	).Scan(&monthsAhead)
	if err != nil {
		t.Fatalf("compute months_ahead for %s: %v", date, err)
	}
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
		t.Fatalf("create_monthly_partition(%d) for %s: %v", monthsAhead, date, err)
	}
}

// setupHourlyRollupFixture: hour-spanning visits across the 2025 fall-back day (written for the
// retired dashboard_hourly test, PUL-17 Phase 2; the day-series gap test still builds on it).
// ══════════════════════════════════════════════════════════════════════════

// setupHourlyRollupFixture seeds its OWN org/site/events on a PAST, fixed date pair — 2025-10-25
// (ordinary) and 2025-10-26 (Europe/Brussels' real DST fall-back Sunday that year) — rather than
// reusing setupRollupFixture's 2026-10-24/25.
//
// 🔑 WHY A SEPARATE, PAST-DATED FIXTURE. The LIVE hour-branch query this test proves equivalence
// against (GetTimeSeriesStats, interval="hour", stats.go ~1343) caps the events window it reads
// to time.Now() whenever the requested end date is still in the future: `seriesEndDate :=
// endDate; if seriesEndDate.After(time.Now()) { seriesEndDate = time.Now() }` — and that capped
// value is what both the hour_series generator AND the events WHERE clause use. setupRollupFixture's
// dates (2026-10-24/25) are deliberately AFTER this round's 01-10-2026, so comparing against them
// here would make the LIVE side silently read fewer events than the WRITER did — a false failure
// about the comparison's own timing, not about dashboard_hourly's correctness. A fixed PAST date
// sidesteps it permanently; TestTimeSeriesBucketsCarrySiteOffset (internal/database) already
// states the identical reasoning for picking a past month over a future one.
func setupHourlyRollupFixture(t *testing.T) (c *database.Client, siteID string) {
	t.Helper()
	c = dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureMonthlyPartitionForDate(t, c, "2025-10-25")
	ensureMonthlyPartitionForDate(t, c, "2025-10-26")
	// The longest retention a plan keeps, 24 months: the fixture's days are the Brussels DST weekend of
	// 2025, past the free tier's 6 months, and the writer leaves days before a site's retention cutoff
	// frozen (ErrRollupDayFrozen). They stay inside it until 25-10-2027.
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set site timezone: %v", err)
	}
	dbtesting.SetSiteRetention(t, c, site.ID, 24)
	siteID = site.ID

	dA, _, _ := dayRange("2025-10-25", brussels)
	dB, _, _ := dayRange("2025-10-26", brussels)

	// Day A (ordinary) — a visit SPANNING an hour boundary (local 09:50 -> 10:05, one visit, two
	// hour-slices), a separate simple visit at hour 14, and one at the day's last hour (23).
	// scroll_depth/visible_duration (migration 211): hr-span-1 carries both on EACH of its two
	// pageviews (so both hour=9 and hour=10's own avg_scroll_depth/avg_visible_duration are a
	// single-visit mean, not a cross-visit one — each hour-slice's AVG is over the one pageview
	// that landed in it); hr-simple-1 carries scroll_depth only (so hour=14's avg_visible_duration
	// stays the honest NULL/unmeasured — proving the two columns are independent, not a package
	// deal); hr-late-1 carries neither, so hour=23 must come back avg_scroll_depth=NULL,
	// avg_visible_duration=NULL (a visit contributing to pageviews/visits/duration but with no
	// scroll/visible signal at all).
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-span-1", visitorID: "hr-v1", path: "/a",
		ts: dA.Add(9*time.Hour + 50*time.Minute), engagedDuration: f64(20),
		scrollDepth: f64(40), visibleDuration: f64(18),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-span-1", visitorID: "hr-v1", path: "/b",
		ts: dA.Add(10*time.Hour + 5*time.Minute), engagedDuration: f64(30),
		scrollDepth: f64(90), visibleDuration: f64(28),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-simple-1", visitorID: "hr-v2", path: "/c",
		ts: dA.Add(14 * time.Hour), scrollDepth: f64(65),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-late-1", visitorID: "hr-v3", path: "/d",
		ts: dA.Add(23*time.Hour + 30*time.Minute),
	})

	// Day B (the DST fall-back day) — an early hour, a simple two-pageview visit mid-day, the
	// day's last hour, and TWO visitors landing in the REPEATED local 02:00-02:59 civil hour, one
	// from each side of the transition. Constructed as explicit UTC instants exactly one real
	// hour apart (local "02:30" is ambiguous — the UTC instant is not): EU clocks went back at
	// 03:00 CEST (UTC+2) -> 02:00 CET (UTC+1) on 2025-10-26, so local 02:30 CEST (the FIRST
	// occurrence) is 2025-10-26T00:30:00Z, and local 02:30 CET (the SECOND) is
	// 2025-10-26T01:30:00Z. Both must fall in the SAME hour=2 bucket under whatever the LIVE query
	// itself decides — this test asserts equivalence against that live query, never a
	// hand-derived expectation, so it does not need to independently re-resolve the DST edge.
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-b1", visitorID: "hr-bv1", path: "/e",
		ts: dB.Add(15 * time.Minute),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-b2", visitorID: "hr-bv2", path: "/f",
		ts: dB.Add(10 * time.Hour),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-b2", visitorID: "hr-bv2", path: "/g",
		ts: dB.Add(10*time.Hour + 20*time.Minute),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-b3", visitorID: "hr-bv3", path: "/h",
		ts: dB.Add(23*time.Hour + 45*time.Minute),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-b5a", visitorID: "hr-bv5a", path: "/i",
		ts:          time.Date(2025, 10, 26, 0, 30, 0, 0, time.UTC), // first local 02:30 (CEST)
		scrollDepth: f64(20), visibleDuration: f64(10),
	})
	seedRollupEvent(t, c, siteID, rollupEvent{
		sessionID: "hr-b5b", visitorID: "hr-bv5b", path: "/j",
		ts:          time.Date(2025, 10, 26, 1, 30, 0, 0, time.UTC), // second local 02:30 (CET)
		scrollDepth: f64(60), visibleDuration: f64(30),
	})

	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, siteID)
	})
	return c, siteID
}
