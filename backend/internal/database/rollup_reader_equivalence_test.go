package database_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════
// Shared raw-event fixtures (the rr* helpers) for this package's Postgres/ClickHouse suites.
// ══════════════════════════════════════════════════════════════════════════
//
// They were written for the PULSE-182 lane R dashboard READER equivalence tests (a rollup-served
// answer against the raw path). Those tests went with the dashboard rollups they proved (PUL-17
// Phase 2); the fixtures stayed, because most of this package's ClickHouse suites build on them.

// rrDefaultTZ is the suite's site timezone whenever it is safe (rrZoneFor).
const rrDefaultTZ = "Europe/Brussels"

// rrTZ / rrLoc are the CURRENT test's site timezone, set by rrSetup (rrZoneFor) and restored to
// rrDefaultTZ when the test ends. A test reads them, never the literal zone name, so the fixtures,
// the stored site timezone and every reader the test calls agree on one zone.
var (
	rrTZ  = rrDefaultTZ
	rrLoc = rrMustLoadLocation(rrDefaultTZ)
)

// 🔴 THE NIGHT WINDOW (fixed 12-10-2026). The suite's "today" fixtures sit at fixed offsets from
// site-local midnight (rrDayStart(0).Add(…), up to 12 h) or at rrTodayTS, which anchors at
// midnight + 6h30m when the test starts earlier than that. Every one of them is meant to be in the
// PAST: the hourly/daily series grid is bounded by the real clock (stats.go's seriesEndDate,
// today_single_pass_sql.go's LEAST($5, NOW()), the ClickHouse engine's SeriesEnd), and the paths an
// equivalence test compares treat a row dated after that bound differently. In Europe/Brussels
// that held only from mid-morning: a run between 22:00 and ~04:30 UTC (just after Brussels
// midnight) seeded rows into the future and failed with "nilness differs" in the current hour
// bucket (TestPulse224IndependentMultipleVisitorsAndLimitTies, pipelines 2817 and 2818), which
// blocked every deploy at night. rrZoneFor picks, per test, a zone in which the real local time is
// past every fixture and well before the next local midnight: Europe/Brussels whenever it is
// already there, otherwise a DST-free zone where it is. A test that is ABOUT Brussels (its DST
// transitions, its fixed calendar dates) pins it with rrSetupIn(t, rrDefaultTZ).
//
// 🔴 THE DST WINDOW (fixed 29-10-2026). The suite's fixtures reach back up to rrFixtureSpanDays, and
// a DST transition inside that span gives one of those days 23 or 25 hours, which the paths an
// equivalence test compares grid differently (the ClickHouse hour grid keeps both fall-back hours).
// TestCHDashboardSessionCrossingSiteLocalMidnight failed pipeline 6/2992 at 13:20 UTC on 29-10-2026,
// four days after Brussels' fall-back: its range covered 25-10, and the hour series had 49 buckets on
// one path and 48 on the other. It passed the same morning, while rrZoneFor still picked a DST-free
// zone. So a zone is safe only when it also keeps one UTC offset over the whole fixture span
// (rrOffsetStable); while Brussels does not, its daytime runs take a DST-free zone too.

// rrSafeFrom / rrSafeUntil bound the site-local time of day at which a test may start: after the
// latest "today" fixture any test places (12 h, plus margin), and an hour before local midnight so
// no test straddles it.
// rrFixtureSpanDays is how far back, in site-local days, the deepest fixture of this package's
// suites sits (rrDayStart's largest daysAgo, found by
// `grep -rhoE 'rrDayStart\([0-9]+\)' internal/database internal/api | sort -u`: 17 on 29-10-2026),
// plus one. Bump it before adding a deeper caller.
const rrFixtureSpanDays = 18

// rrOffsetStable reports whether loc keeps one UTC offset from local midnight rrFixtureSpanDays
// before now through the next local midnight: no DST transition inside any day a test may seed.
// Sampled hourly, which no transition can slip between.
func rrOffsetStable(now time.Time, loc *time.Location) bool {
	l := now.In(loc)
	today := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	_, off := today.Zone()
	for t, end := today.AddDate(0, 0, -rrFixtureSpanDays), today.AddDate(0, 0, 1); !t.After(end); t = t.Add(time.Hour) {
		if _, o := t.Zone(); o != off {
			return false
		}
	}
	return true
}

const (
	rrSafeFrom  = 14 * time.Hour
	rrSafeUntil = 23 * time.Hour
)

// rrNightZones are DST-free zones spaced at most three hours apart, so at any instant at least one
// of them is inside [rrSafeFrom, rrSafeUntil). Valid in Go, Postgres and ClickHouse alike.
var rrNightZones = []string{
	"Africa/Abidjan",     // +00:00
	"Europe/Istanbul",    // +03:00
	"Asia/Kolkata",       // +05:30
	"Asia/Shanghai",      // +08:00
	"Australia/Brisbane", // +10:00
	"Pacific/Tongatapu",  // +13:00
	"America/Sao_Paulo",  // -03:00
	"America/Bogota",     // -05:00
	"America/Phoenix",    // -07:00
	"Pacific/Honolulu",   // -10:00
}

// rrTZOverrideEnv forces rrZoneFor's choice (any IANA zone), to run the suite as it runs at another
// time of day: RR_TEST_TIMEZONE=Europe/Brussels reproduces the night-window failure at night.
const rrTZOverrideEnv = "RR_TEST_TIMEZONE"

func rrSinceLocalMidnight(now time.Time, loc *time.Location) time.Duration {
	l := now.In(loc)
	return l.Sub(time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc))
}

// rrZoneFor is the site timezone a test starting at now uses (see the night-window note above).
func rrZoneFor(now time.Time) string {
	if v := os.Getenv(rrTZOverrideEnv); v != "" {
		return v
	}
	safe := func(tz string) (time.Duration, bool) {
		loc := rrMustLoadLocation(tz)
		d := rrSinceLocalMidnight(now, loc)
		return d, d >= rrSafeFrom && d < rrSafeUntil && rrOffsetStable(now, loc)
	}
	if _, ok := safe(rrDefaultTZ); ok {
		return rrDefaultTZ
	}
	mid := (rrSafeFrom + rrSafeUntil) / 2
	best, bestDist := "", time.Duration(1<<62)
	for _, tz := range rrNightZones {
		d, ok := safe(tz)
		if !ok {
			continue
		}
		dist := d - mid
		if dist < 0 {
			dist = -dist
		}
		if dist < bestDist {
			best, bestDist = tz, dist
		}
	}
	if best == "" {
		panic(fmt.Sprintf("rrZoneFor: no zone in rrNightZones is inside [%s, %s) at %s; the list has a gap", rrSafeFrom, rrSafeUntil, now.UTC()))
	}
	return best
}

func rrMustLoadLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// rrEvent is the full set of raw columns the rollup writer and the live queries both read.
type rrEvent struct {
	sessionID, visitorID              string
	eventName, path, referrer         string
	country, region, city             string
	browser, os, deviceType, screen   string
	language, timezone                string
	utmSource, utmMedium, utmCampaign string
	utmTerm, utmContent               string
	ts                                time.Time
	engagedDuration, scrollDepth      *float64
	visibleDuration                   *float64
	// duration is the RAW legacy wall-clock column (pre-v1.2.0 tracker beacon) — distinct from
	// engagedDuration/visibleDuration above. Left nil, it inserts NULL exactly like every
	// pre-existing caller of this struct already relies on; set, it exercises LegacyPageTimeExpr/
	// chLegacyPageTimeExpr (PULSE-236 ClickHouse≠Postgres LEAST()-vs-least()-NULL-semantics fix).
	duration *float64
}

func rrF64(v float64) *float64 { return &v }

func rrSeedEvent(t *testing.T, c *database.Client, siteID string, e rrEvent) string {
	t.Helper()
	// events is partitioned by month and rrSetup creates only the current month's partition and the
	// two before it, so a fixture on a fixed date (a DST day, a minute window in September) outlives
	// that window as the calendar moves on: on 01-12-2026 the minute-series tests' September rows found
	// no partition and every push to main failed. The seeder makes sure its own row's month exists,
	// so no fixed-date fixture has to remember to.
	if !e.ts.IsZero() {
		ensureVisitorEquivPartition(t, c, e.ts)
	}
	id := uuid.New().String()
	if e.eventName == "" {
		e.eventName = "pageview"
	}
	if e.deviceType == "" {
		e.deviceType = "desktop"
	}
	var scroll any
	if e.scrollDepth != nil {
		scroll = int16(*e.scrollDepth)
	}
	_, err := c.DB().Exec(`
		INSERT INTO events (
			id, site_id, session_id, visitor_id, event_name, path, referrer,
			country, region, city, browser, os, device_type, screen_resolution,
			language, timezone, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			timestamp, excluded, engaged_duration, scroll_depth, visible_duration, duration
		) VALUES (
			$1, $2, $3, NULLIF($4, ''), $5, $6, NULLIF($7, ''),
			NULLIF($8,''), NULLIF($9,''), NULLIF($10,''), NULLIF($11,''), NULLIF($12,''), $13, NULLIF($14,''),
			NULLIF($15,''), NULLIF($16,''), NULLIF($17,''), NULLIF($18,''), NULLIF($19,''), NULLIF($20,''), NULLIF($21,''),
			$22, false, $23, $24, $25, $26
		)`,
		id, siteID, e.sessionID, e.visitorID, e.eventName, e.path, e.referrer,
		e.country, e.region, e.city, e.browser, e.os, e.deviceType, e.screen,
		e.language, e.timezone, e.utmSource, e.utmMedium, e.utmCampaign, e.utmTerm, e.utmContent,
		e.ts, e.engagedDuration, scroll, e.visibleDuration, e.duration,
	)
	if err != nil {
		t.Fatalf("rrSeedEvent: %v", err)
	}
	return id
}

// rrNow is the single instant every "today"-relative fixture in this suite (rrDayStart,
// rrTodayTS) AND the production dispatch code they are compared against (resolveRollupDispatch,
// rawTodayWindowSource.TodayWindow, via database.SetClockForTest) resolve site-local "today"
// from — set fresh by rrSetup for the CURRENT test only, never read before rrSetup has run and
// never carried over to the next test.
//
// PULSE-340: before this, test fixtures and the production dispatch each independently called
// time.Now(), seconds or minutes apart (seeding events, writing rollups, running queries all cost
// real time). A test that happened to straddle a real site-local midnight between those calls saw
// its own fixtures disagree with what the dispatch decided "today" was — e.g. a "today" fixture
// event seeded at 21:58 UTC read back as "yesterday" once the dispatch's own time.Now() ran a few
// seconds later, past Brussels midnight (22:00 UTC in summer). A prior fix (rrTodayShiftOnce, a
// process-wide sync.Once) only pushed rrTodayTS's fixture placement away from midnight; it did
// nothing for resolveRollupDispatch's own separate, still-live time.Now(), and being decided ONCE
// for the whole test binary — not per test — it could also leak an early test's decision into a
// later one that started on a different calendar day. Freezing BOTH sides to the one instant
// rrSetup captures removes the race entirely: however long a test runs, its own notion of "today"
// and the dispatch's agree, because they are the same value, read once.
var rrNow time.Time

// rrSetup seeds an org + site in rrZoneFor's zone (Europe/Brussels whenever it is safe; rrTZ/rrLoc
// name it for the rest of the test), freezes this package's "today" (see rrNow) to
// the instant it starts at, ensures the current and previous month's events partitions exist
// (every historical fixture day used below falls in one of the two), and registers cleanup of
// every rollup/raw table this suite touches.
func rrSetup(t *testing.T) (c *database.Client, siteID string) {
	t.Helper()
	return rrSetupIn(t, "")
}

// rrSetupIn is rrSetup in the named zone ("" = rrZoneFor's choice). A test about a specific zone's
// behaviour (Brussels' DST transitions, its fixed calendar dates) pins it here.
func rrSetupIn(t *testing.T, tz string) (c *database.Client, siteID string) {
	t.Helper()
	rrNow = time.Now()
	if tz == "" {
		tz = rrZoneFor(rrNow)
	}
	rrTZ, rrLoc = tz, rrMustLoadLocation(tz)
	t.Cleanup(func() { rrTZ, rrLoc = rrDefaultTZ, rrMustLoadLocation(rrDefaultTZ) })
	if tz != rrDefaultTZ {
		t.Logf("rrSetup: site timezone %s (local %s); %s is outside [%s, %s) now", tz,
			rrNow.In(rrLoc).Format("15:04"), rrDefaultTZ, rrSafeFrom, rrSafeUntil)
	}
	database.SetClockForTest(t, rrNow)
	c = dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	siteID = site.ID
	for _, months := range []int{0, -1, -2} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, months); err != nil {
			t.Fatalf("create partition (months=%d): %v", months, err)
		}
	}
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, siteID, rrTZ); err != nil {
		t.Fatalf("set site timezone: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID)
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, siteID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, siteID)
	})
	return c, siteID
}

// rrDayStart is site-local midnight for `daysAgo` days before rrNow (the CURRENT test's frozen
// "today" — see rrNow's own doc comment), in rrLoc.
func rrDayStart(daysAgo int) time.Time {
	local := rrNow.In(rrLoc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, rrLoc)
	return today.AddDate(0, 0, -daysAgo)
}

// rrMaxAgoUsed is the largest `ago` any rrTodayTS caller in this package (internal/database,
// internal/api) passes, found by:
//
//	grep -rhoE 'rrTodayTS\([^)]*\)' internal/database internal/api | sort -u
//
// Bump this (and re-run that grep across BOTH packages) before adding a caller with a larger ago
// — rrTodayTS panics rather than silently place a fixture on the wrong day for an `ago` this
// constant does not cover. Today (07-10-2026) the max is 6h (TestCHDashboardStandardDimensionsEquivalence's
// 6*time.Hour seeds).
const rrMaxAgoUsed = 6 * time.Hour

// rrTodayShiftMargin pads rrMaxAgoUsed so ago==rrMaxAgoUsed lands comfortably inside today, not
// exactly on site-local midnight.
const rrTodayShiftMargin = 30 * time.Minute

// rrTodayTS is a fixture timestamp `ago` before rrNow (the CURRENT test's frozen "today" — see
// rrNow's own doc comment) that always falls on site-local "today", for every `ago` up to
// rrMaxAgoUsed.
//
// If rrNow itself was captured in the first rrMaxAgoUsed+rrTodayShiftMargin after Brussels
// midnight, rrNow-ago can land on YESTERDAY for a large enough ago (first seen, and guarded for
// ago<=30m only, at 22:01 UTC on 01-10-2026; reproduced again at 22:02 UTC / 00:02 Brussels on
// 05-10-2026 for every caller passing ago over 30m). This anchors forward from
// rrMaxAgoUsed+rrTodayShiftMargin past midnight and subtracts `ago` from THAT fixed point instead
// of from rrNow directly whenever rrNow is that close to midnight: for any ago in
// [0, rrMaxAgoUsed], anchor-ago falls in [today+rrTodayShiftMargin,
// today+rrMaxAgoUsed+rrTodayShiftMargin] — always inside today, never before it. It is a pure
// translation of "rrNow minus ago", so two fixtures seeded at ago1 and ago2 in the same test keep
// the exact same gap, (anchor-ago1)-(anchor-ago2) = ago2-ago1, regardless of whether the shift
// applies — which is what the visit-splitting/page-time logic these fixtures drive (20–120s
// session gaps, multi-hour gaps) depends on, not their absolute position in the day.
//
// Unlike the sync.Once this replaced, the decision is remade fresh every test (rrNow is set by
// rrSetup, never shared across tests), so an early test that happens to start right at the
// boundary can never leak its decision into a later test that starts on a different calendar day.
//
// The shifted anchor can be LATER than rrNow (e.g. today+6h30m when the suite actually starts at
// 00:02) — not a new risk: the original 30-minute guard already did this for ago<=30m, and
// nothing downstream treats a fixture's position relative to rrNow as meaningful for the data a
// rollup-eligible call's raw "today" arm reads: rollup_window.go's rawTodayWindowSource scans the
// whole day from site-local midnight (or the request's own start) through the request's own end,
// bounded by the SAME frozen clock (timeNow, via database.SetClockForTest), never an independent
// time.Now(). The one place real time.Now() still bounds a query is the hourly/daily SERIES GRID
// (stats.go's seriesEndDate clamp, today_single_pass_sql.go's `LEAST($5, NOW())`, and the
// ClickHouse engine's Go-resolved SeriesEnd, today_single_pass_ch_sql.go) — deliberately left
// unseamed: tspInput/chBuild (this package's own test helpers) and GetTimeSeriesStats (the oracle
// p224vCompareEverything and the rollup equivalence tests call directly) each independently call
// the real time.Now() to compute it, moments apart, inside the same test, so both sides resolve
// the SAME real instant regardless of where a fixture's timestamp sits — never a source of
// disagreement between the two engines/paths an equivalence test compares. Feeding rrNow to only
// the engine under test there was considered and rejected: it would make the engine disagree with
// the oracle's real, unmovable clamp, manufacturing exactly the divergence this function exists
// to prevent. So this function (and the timeNow seam it rides on) changes ONLY the dispatch
// decision of which table a day is read from, never the series grid's own real-time bound.
func rrTodayTS(ago time.Duration) time.Time {
	if ago > rrMaxAgoUsed {
		panic(fmt.Sprintf("rrTodayTS: ago=%s exceeds rrMaxAgoUsed=%s — bump rrMaxAgoUsed in rollup_reader_equivalence_test.go after re-grepping every rrTodayTS caller", ago, rrMaxAgoUsed))
	}
	today := rrDayStart(0)
	anchor := rrNow
	if safeFloor := today.Add(rrMaxAgoUsed + rrTodayShiftMargin); anchor.Before(safeFloor) {
		anchor = safeFloor
	}
	return anchor.Add(-ago)
}

// rrLiveEnd is the inclusive upper bound the product's own range construction uses: the day
// AFTER `date`, minus one microsecond (internal/api/period.go's own convention).
func rrLiveEnd(dayStart time.Time) time.Time {
	return dayStart.AddDate(0, 0, 1).Add(-time.Microsecond)
}

func dumpStats(s *database.Stats) string {
	if s == nil {
		return "<nil>"
	}
	return fmtf("pv=%d visitors=%d bounce=%s avgdur=%s scroll=%s visible=%s bv=%d dmv=%d visits=%d mvisits=%d",
		s.Pageviews, s.Visitors, fv(s.BounceRate), fv(s.AvgDuration), fv(s.AvgScrollDepth), fv(s.AvgVisibleDuration),
		s.BounceVisits, s.DurationMeasuredVisits, s.Visits, s.MeasuredVisits)
}

func fv(p *float64) string {
	if p == nil {
		return "nil"
	}
	return fmtf("%v", *p)
}

func fmtf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}
