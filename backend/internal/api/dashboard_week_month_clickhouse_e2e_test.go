package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PUL-17 — "All time" past a year (week/month interval) on ClickHouse, from per-day state.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// GetDashboardHandler raises the interval of "All time" on a site holding more than a year to week,
// then month (database.IntervalForSpan). The raw ClickHouse engine has no week or month card, so
// until now the whole dashboard took the 21-query per-card Postgres path, counted as
// pulse_analytics_read_ineligible_total{surface="dashboard_per_card"}. Per-day state answers it now:
// every card from the same day-grain shared build any other long range uses, the chart from the
// long-range series that build merges under the same pin (chdash.Client.GetSharedBuildDaystateResult).
//
// These tests need Postgres AND ClickHouse (TEST_DATABASE_URL, TEST_CLICKHOUSE_ADDR, the writer and
// the restricted pulse_dashboard credentials) and run in .woodpecker/cdc-test.yml's
// chdash-equivalence step. Every site is a fresh UUID; nothing shared is truncated.

var wmLoc = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		panic(err)
	}
	return loc
}()

func wmAt(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, wmLoc)
}

func wmDay(y int, m time.Month, d int) time.Time { return wmAt(y, m, d, 0, 0) }

// wmEndOfDay is the last instant of a site-local day, as the day presets and allTimeBounds give it.
func wmEndOfDay(y int, m time.Month, d int) time.Time {
	return wmDay(y, m, d).AddDate(0, 0, 1).Add(-time.Microsecond)
}

func wmF(v float64) *float64 { return &v }
func wmI(v int) *int         { return &v }

// wmEvent is one Postgres `events` row. Empty strings are NULL.
type wmEvent struct {
	session, visitor, name, path, referrer string
	country, city, region, device, screen  string
	browser, os, language, timezone        string
	utmSource, utmMedium, utmCampaign      string
	at                                     time.Time
	engaged                                *float64
	scroll                                 *int
	excluded, convicted                    bool
}

func wmNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func wmSeedEvents(t *testing.T, db *database.Client, siteID string, evs []wmEvent) {
	t.Helper()
	for i, e := range evs {
		name := e.name
		if name == "" {
			name = "pageview"
		}
		device := e.device
		if device == "" {
			device = "desktop"
		}
		var verdict any
		if e.convicted {
			id, now := uuid.New().String(), time.Now()
			if _, err := db.DB().Exec(`INSERT INTO cerberus_verdicts
				(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
				VALUES ($1, 'session', $2, $3, 'active', 'strong', $4, $4, $4, $5)`,
				id, e.session+"-"+siteID[:8], siteID, now, now.Add(24*time.Hour)); err != nil {
				t.Fatalf("seed cerberus_verdicts: %v", err)
			}
			t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM cerberus_verdicts WHERE id = $1`, id) })
			verdict = id
		}
		var engaged any
		if e.engaged != nil {
			engaged = *e.engaged
		}
		var scroll any
		if e.scroll != nil {
			scroll = *e.scroll
		}
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, referrer, country, city, region,
				device_type, screen_resolution, browser, os, language, timezone, utm_source, utm_medium, utm_campaign,
				timestamp, duration, visible_duration, engaged_duration, scroll_depth, excluded, cerberus_verdict_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19,
				$20, $21, $21, $21, $22, $23, $24)`,
			uuid.New().String(), siteID, e.session+"-"+siteID[:8], wmNull(e.visitor), name, e.path, wmNull(e.referrer),
			wmNull(e.country), wmNull(e.city), wmNull(e.region), device, wmNull(e.screen), wmNull(e.browser),
			wmNull(e.os), wmNull(e.language), wmNull(e.timezone), wmNull(e.utmSource), wmNull(e.utmMedium),
			wmNull(e.utmCampaign), e.at, engaged, scroll, e.excluded, verdict); err != nil {
			t.Fatalf("seed event %d (%s %s): %v", i, e.path, e.at, err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })
}

// wmPartitionsFrom creates the monthly `events` partitions from `from`'s month to next month.
func wmPartitionsFrom(t *testing.T, db *database.Client, from time.Time) {
	t.Helper()
	now := time.Now()
	ensurePartitionsBack(t, db, (now.Year()-from.Year())*12+int(now.Month()-from.Month()))
}

// wmSite seeds an organisation and a Europe/Brussels site keeping 24 months (the longest a plan keeps), so
// "All time" over 400 days is not clipped by retention.
func wmSite(t *testing.T, db *database.Client) (orgID string, site *database.Site) {
	t.Helper()
	orgID = dbtesting.SeedOrg(t, db)
	seeded := dbtesting.SeedSite(t, db, orgID)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, seeded.ID); err != nil {
		t.Fatalf("site setup: %v", err)
	}
	dbtesting.SetSiteRetention(t, db, seeded.ID, 24)
	site, err := db.GetSiteByID(context.Background(), seeded.ID)
	if err != nil || site == nil {
		t.Fatalf("GetSiteByID: %v", err)
	}
	return orgID, site
}

// wmClickHouse copies the site's Postgres rows into pulse.events, stamps the CDC watermark an hour
// ahead (as statsE2ESetup does, so nothing waits on it), and returns the writer connection and a
// pulse_dashboard client confirmed Available.
func wmClickHouse(t *testing.T, db *database.Client, siteID string) (*sql.DB, *chdash.Client) {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	chAddr, writerUser, writerPass, dashUser, dashPass := e2eCHEnv(t)
	ctx := context.Background()

	schemaConn, err := cdc.ConnectClickHouse(ctx, &cdc.Config{
		ClickHouseAddr: chAddr, ClickHouseUser: writerUser, ClickHousePassword: writerPass, ClickHouseDatabase: "pulse",
	})
	if err != nil {
		t.Fatalf("connect clickhouse (writer, schema): %v", err)
	}
	if err := schemaConn.ApplySchema(ctx); err != nil {
		t.Fatalf("apply clickhouse schema: %v", err)
	}
	_ = schemaConn.Close()

	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	if err := daystate.ApplySchema(ctx, ch); err != nil {
		t.Fatalf("daystate.ApplySchema: %v", err)
	}
	if n := e2eCopyEventsIntoClickHouse(t, ctx, db, ch, siteID); n == 0 {
		t.Fatal("copied zero events into ClickHouse")
	}
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}

	cc, err := chdash.NewClient(ctx, chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("chdash.Client never became Available()")
	}
	return ch, cc
}

// wmBuildState builds per-day state for every site-local day in [from, through] in one chunk, at
// the current watermark — what cmd/pulse-daystate's builder leaves behind.
func wmBuildState(t *testing.T, ch *sql.DB, siteID string, from, through time.Time) {
	t.Helper()
	ctx := context.Background()
	var days []time.Time
	for d := from; !d.After(through); d = d.AddDate(0, 0, 1) {
		days = append(days, time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, wmLoc))
	}
	lsn, commitTime, err := precut.Watermark(ctx, ch)
	if err != nil || commitTime.IsZero() {
		t.Fatalf("precut.Watermark: lsn=%d commit=%s err=%v", lsn, commitTime, err)
	}
	if _, err := daystate.NewBuilder(ch).BuildChunk(ctx, daystate.BuildChunkInput{
		SiteID: siteID, TZ: wmLoc.String(), Loc: wmLoc, Days: days,
		Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk (%d days): %v", len(days), err)
	}
}

// wmEngines installs one of the three configurations the tests compare: the per-card Postgres
// oracle (DASHBOARD_ENGINE=postgres, day-state off), ClickHouse with the shared-build store (the
// production shape: DASHBOARD_ENGINE=clickhouse, DASHBOARD_CH_DAYSTATE=on, DAYSTATE_OPEN_DAY=on,
// DASHBOARD_CH_MAX_RANGE=745h), or the same without the store (the dashboard route's own direct
// day-state merge, buildDashboardViaDaystate).
func wmEngines(t *testing.T, cc *chdash.Client, mode string) {
	t.Helper()
	switch mode {
	case "postgres":
		SetDashboardEngineConfig(DashboardEngineConfig{Mode: "postgres"})
		SetDaystateEngineConfig(DaystateEngineConfig{})
	case "shared", "direct":
		cfg := DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 30 * time.Second, WatermarkBudget: 2 * time.Second}
		if mode == "shared" {
			cfg.SharedBuilds = chdash.NewSharedBuildStore()
		}
		SetDashboardEngineConfig(cfg)
		SetDaystateEngineConfig(DaystateEngineConfig{Mode: "on", OpenDayMode: "on", Client: cc})
	default:
		t.Fatalf("unknown engine mode %q", mode)
	}
	SetDashboardCHGateConfig(745*time.Hour, 0, 0)
}

func wmResetEngines(t *testing.T) {
	t.Helper()
	statsE2EResetRouter(t)
	t.Cleanup(func() {
		SetDaystateEngineConfig(DaystateEngineConfig{})
		cergResetLiveGate()
	})
}

// wmJSONDiff compares two responses as the client receives them (their JSON), every field, in
// order, with floats equal to a 1e-9 relative tolerance (summation order differs between engines,
// p224vFloatsClose's own reasoning). It returns at most 25 differences.
func wmJSONDiff(got, want *DashboardResponse) []string {
	var g, w any
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	_ = json.Unmarshal(gb, &g)
	_ = json.Unmarshal(wb, &w)
	var diffs []string
	var walk func(path string, a, b any)
	walk = func(path string, a, b any) {
		if len(diffs) >= 25 {
			return
		}
		switch av := a.(type) {
		case map[string]any:
			bv, ok := b.(map[string]any)
			if !ok {
				diffs = append(diffs, fmt.Sprintf("%s: got %v, want %v", path, a, b))
				return
			}
			keys := map[string]bool{}
			for k := range av {
				keys[k] = true
			}
			for k := range bv {
				keys[k] = true
			}
			sorted := make([]string, 0, len(keys))
			for k := range keys {
				sorted = append(sorted, k)
			}
			sort.Strings(sorted)
			for _, k := range sorted {
				walk(path+"."+k, av[k], bv[k])
			}
		case []any:
			bv, ok := b.([]any)
			if !ok || len(av) != len(bv) {
				diffs = append(diffs, fmt.Sprintf("%s: got %d rows %v, want %v", path, len(av), a, b))
				return
			}
			for i := range av {
				walk(fmt.Sprintf("%s[%d]", path, i), av[i], bv[i])
			}
		case float64:
			bv, ok := b.(float64)
			if !ok || math.Abs(av-bv) > 1e-9*math.Max(1, math.Abs(bv)) {
				diffs = append(diffs, fmt.Sprintf("%s: got %v, want %v", path, a, b))
			}
		default:
			if a != b {
				diffs = append(diffs, fmt.Sprintf("%s: got %v, want %v", path, a, b))
			}
		}
	}
	walk("", g, w)
	return diffs
}

// wmEquivalenceFixture is a non-UTC site with three and a half years of sparse history and the
// hard cases a week/month chart and its cards can disagree on: three DST changes inside the week
// range (two fall-backs with events in BOTH 02:xx hours, one spring-forward), partial first and last
// weeks AND months (both ranges start and end on a Wednesday mid-month), a month and its weeks with
// no event at all (August 2025), a visitor returning across weeks and months (visitors are not
// additive), a session with two visits (a 45-minute gap), events on either side of each range,
// an excluded and a convicted pageview, a goal, a campaign, a scroll and engaged-time spread, and
// twelve one-pageview paths tied at the dashboard's 10-row limit.
func wmEquivalenceFixture() []wmEvent {
	be := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "BE", "Brussels", "Brussels-Capital", "nl-BE", "Europe/Brussels"
		e.browser, e.os, e.screen = "Firefox", "Linux", "1920x1080"
		return e
	}
	fr := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "FR", "Paris", "Ile-de-France", "fr-FR", "Europe/Paris"
		e.browser, e.os, e.screen, e.device = "Safari", "iOS", "390x844", "mobile"
		return e
	}
	us := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "US", "New York", "New York", "en-US", "America/New_York"
		e.browser, e.os, e.screen = "Chrome", "Windows", "1366x768"
		return e
	}
	evs := []wmEvent{
		// Outside both ranges: never counted.
		be(wmEvent{session: "out-before-b", visitor: "v-out1", path: "/before-b", at: wmAt(2022, 11, 15, 12, 0), engaged: wmF(5)}),
		be(wmEvent{session: "out-after", visitor: "v-out2", path: "/after", at: wmAt(2025, 11, 20, 10, 0), engaged: wmF(5)}),
		// Range B's partial first week (Mon 14 - Sun 20 Nov 2022, range from Wed 16) and month.
		fr(wmEvent{session: "b-first", visitor: "v-b1", path: "/", referrer: "https://www.google.com/", at: wmAt(2022, 11, 16, 9, 0), engaged: wmF(30), scroll: wmI(50)}),
		fr(wmEvent{session: "b-first", visitor: "v-b1", path: "/pricing", referrer: "https://www.google.com/", at: wmAt(2022, 11, 16, 9, 5), engaged: wmF(12), scroll: wmI(100)}),
		us(wmEvent{session: "b-first-2", visitor: "v-ret", path: "/blog/one", referrer: "https://news.ycombinator.com/", at: wmAt(2022, 11, 18, 21, 0), engaged: wmF(80)}),
		// 2023: spring-forward (26 Mar, 02:00 -> 03:00) and fall-back (29 Oct, 02:xx twice).
		be(wmEvent{session: "b-sf-1", visitor: "v-ret", path: "/", at: wmAt(2023, 3, 26, 1, 30), engaged: wmF(10)}),
		be(wmEvent{session: "b-sf-2", visitor: "v-b2", path: "/docs", at: wmAt(2023, 3, 26, 3, 30), engaged: wmF(40), scroll: wmI(75)}),
		fr(wmEvent{session: "b-fb-1", visitor: "v-b3", path: "/", at: time.Date(2023, 10, 29, 0, 30, 0, 0, time.UTC), engaged: wmF(15)}),     // 02:30 CEST
		fr(wmEvent{session: "b-fb-2", visitor: "v-b4", path: "/docs", at: time.Date(2023, 10, 29, 1, 30, 0, 0, time.UTC), engaged: wmF(25)}), // 02:30 CET
		us(wmEvent{session: "b-mid", visitor: "v-ret", path: "/blog/two", at: wmAt(2023, 6, 14, 15, 0), engaged: wmF(60)}),
		// The leap day.
		be(wmEvent{session: "b-leap", visitor: "v-b5", path: "/pricing", at: wmAt(2024, 2, 29, 11, 0), engaged: wmF(20)}),
		// Inside B, the day before range A starts.
		be(wmEvent{session: "b-before-a", visitor: "v-b6", path: "/before-a", at: wmAt(2024, 10, 15, 12, 0), engaged: wmF(9)}),
		// Range A's partial first week (Mon 14 - Sun 20 Oct 2024, range from Wed 16) and month.
		be(wmEvent{session: "a-first", visitor: "v-a1", path: "/", referrer: "https://duckduckgo.com/", at: wmAt(2024, 10, 16, 8, 0), engaged: wmF(14), scroll: wmI(25)}),
		be(wmEvent{session: "a-first-ret", visitor: "v-ret", path: "/", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2024, 10, 18, 19, 0), engaged: wmF(33), scroll: wmI(75)}),
		be(wmEvent{session: "a-first-ret", visitor: "v-ret", path: "/pricing", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2024, 10, 18, 19, 4), engaged: wmF(21), scroll: wmI(50)}),
		// Fall-back 27 Oct 2024: both 02:30s, and the last hour of the 25-hour day.
		fr(wmEvent{session: "a-fb-1", visitor: "v-a2", path: "/docs", at: time.Date(2024, 10, 27, 0, 30, 0, 0, time.UTC), engaged: wmF(18)}), // 02:30 CEST
		fr(wmEvent{session: "a-fb-2", visitor: "v-a3", path: "/", at: time.Date(2024, 10, 27, 1, 30, 0, 0, time.UTC), engaged: wmF(7)}),      // 02:30 CET
		us(wmEvent{session: "a-fb-3", visitor: "v-a4", path: "/blog/one", at: wmAt(2024, 10, 27, 23, 30), engaged: wmF(90), scroll: wmI(100)}),
		// The returning visitor, across weeks and months, with a goal.
		be(wmEvent{session: "a-ret-nov1", visitor: "v-ret", path: "/docs", at: wmAt(2024, 11, 5, 10, 0), engaged: wmF(44)}),
		be(wmEvent{session: "a-ret-nov1", visitor: "v-ret", name: "signup", path: "/docs", at: wmAt(2024, 11, 5, 10, 2)}),
		be(wmEvent{session: "a-ret-nov2", visitor: "v-ret", path: "/pricing", at: wmAt(2024, 11, 20, 16, 0), engaged: wmF(12)}),
		// A session with two visits (a 45-minute gap).
		us(wmEvent{session: "a-two-visits", visitor: "v-a5", path: "/", referrer: "https://www.google.com/", at: wmAt(2024, 12, 3, 9, 0), engaged: wmF(20)}),
		us(wmEvent{session: "a-two-visits", visitor: "v-a5", path: "/docs", at: wmAt(2024, 12, 3, 9, 45), engaged: wmF(35), scroll: wmI(25)}),
		// Either side of a month boundary (session ids rotate at the site's midnight).
		be(wmEvent{session: "a-jan31", visitor: "v-a6", path: "/blog/two", at: wmAt(2025, 1, 31, 23, 50), engaged: wmF(11)}),
		be(wmEvent{session: "a-feb1", visitor: "v-a6", path: "/blog/two", at: wmAt(2025, 2, 1, 0, 10), engaged: wmF(13)}),
		// Spring-forward 30 Mar 2025.
		fr(wmEvent{session: "a-sf-1", visitor: "v-ret", path: "/", at: wmAt(2025, 3, 30, 1, 30), engaged: wmF(16)}),
		fr(wmEvent{session: "a-sf-2", visitor: "v-a7", path: "/pricing", at: wmAt(2025, 3, 30, 3, 30), engaged: wmF(26), scroll: wmI(50)}),
		// Excluded and convicted: never counted by either engine.
		be(wmEvent{session: "a-excluded", visitor: "v-x1", path: "/excluded-only", at: wmAt(2025, 5, 5, 12, 0), engaged: wmF(3), excluded: true}),
		be(wmEvent{session: "a-convicted", visitor: "v-x2", path: "/convicted-only", at: wmAt(2025, 5, 6, 12, 0), engaged: wmF(3), convicted: true}),
		us(wmEvent{session: "a-jun", visitor: "v-ret", path: "/docs", at: wmAt(2025, 6, 2, 14, 0), engaged: wmF(50)}),
		us(wmEvent{session: "a-jun", visitor: "v-ret", name: "signup", path: "/docs", at: wmAt(2025, 6, 2, 14, 1)}),
		// August 2025: nothing at all — a zero month and zero weeks.
		// Fall-back 26 Oct 2025.
		be(wmEvent{session: "a-fb25-1", visitor: "v-a8", path: "/docs", at: time.Date(2025, 10, 26, 0, 15, 0, 0, time.UTC), engaged: wmF(19)}), // 02:15 CEST
		be(wmEvent{session: "a-fb25-2", visitor: "v-a9", path: "/", at: time.Date(2025, 10, 26, 1, 45, 0, 0, time.UTC), engaged: wmF(29)}),     // 02:45 CET
		// Range A's and B's partial last week (Mon 17 - Sun 23 Nov 2025, range to Wed 19) and month.
		fr(wmEvent{session: "a-last-1", visitor: "v-ret", path: "/pricing", at: wmAt(2025, 11, 17, 8, 0), engaged: wmF(17), scroll: wmI(100)}),
		be(wmEvent{session: "a-last-2", visitor: "v-a10", path: "/", referrer: "https://www.bing.com/", at: wmAt(2025, 11, 19, 23, 30), engaged: wmF(8)}),
	}
	// Twelve one-pageview paths, one visitor each: tied at the dashboard's 10-row cut.
	for i := 1; i <= 12; i++ {
		evs = append(evs, us(wmEvent{session: fmt.Sprintf("a-tie-%02d", i), visitor: fmt.Sprintf("v-tie-%02d", i),
			path: fmt.Sprintf("/tie/%02d", i), at: wmAt(2025, 9, 1+i, 10, 0), engaged: wmF(float64(i))}))
	}
	return evs
}

// TestDashboardWeekMonthFromDaystateMatchesPerCardPostgres: the full dashboard response of "All
// time" past a year — every card AND the week or month chart — built from per-day state equals the
// per-card Postgres build field for field, over a week range (399 days, 16-10-2024 to 19-11-2025) and
// a month range (1,099 days, 16-11-2022 to 19-11-2025), both through the shared build (production)
// and the dashboard route's own direct merge, and neither ever takes the per-card path.
//
// MUTATION CHECKS (doc §Tests): daystateRangeShape refusing week/month again (both ClickHouse runs
// take the per-card path: dashboard_per_card moves); GetSharedBuildDaystateResult not merging the
// long-range series (the shared run serves no chart and falls to per-card); merging week where the
// range resolves to month (the month shared run falls to per-card); mergeDaystateDashboard's
// week/month branch dropped (the direct run serves day buckets); SeriesForInterval's week and month
// cases swapped (the shared runs serve no chart).
func TestDashboardWeekMonthFromDaystateMatchesPerCardPostgres(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	wmPartitionsFrom(t, db, wmDay(2022, 11, 1))
	_, site := wmSite(t, db)
	wmSeedEvents(t, db, site.ID, wmEquivalenceFixture())
	ch, cc := wmClickHouse(t, db, site.ID)
	wmBuildState(t, ch, site.ID, wmDay(2022, 11, 10), wmDay(2025, 11, 25))
	dashboardCache, _, _ := newWarmerDeps(t)

	cases := []struct {
		interval   string
		start, end time.Time
		buckets    int
		firstLabel time.Time
	}{
		{"week", wmDay(2024, 10, 16), wmEndOfDay(2025, 11, 19), 58, wmDay(2024, 10, 14)},
		{"month", wmDay(2022, 11, 16), wmEndOfDay(2025, 11, 19), 37, wmDay(2022, 11, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.interval, func(t *testing.T) {
			if got := database.LongRangeInterval(tc.start, tc.end); got != tc.interval {
				t.Fatalf("fixture: the range resolves to %q, want %q", got, tc.interval)
			}
			in := dashboardBuildInput{site: site, siteID: site.ID, startDate: tc.start, endDate: tc.end,
				interval: tc.interval, limit: 10, period: PeriodAll}

			wmEngines(t, cc, "postgres")
			want, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
			if err != nil {
				t.Fatalf("per-card Postgres build: %v", err)
			}

			// Fixture sanity on the oracle, so a pass compares something.
			if len(want.DailyStats) != tc.buckets || !want.DailyStats[0].Date.Equal(tc.firstLabel) {
				t.Fatalf("fixture: %d %s buckets (%s), want %d starting %s (partial first bucket)",
					len(want.DailyStats), tc.interval, dailyStatsDates(want.DailyStats), tc.buckets, tc.firstLabel)
			}
			sumPV, sumV, zero := 0, 0, 0
			for _, b := range want.DailyStats {
				sumPV, sumV = sumPV+b.Pageviews, sumV+b.Visitors
				if b.Pageviews == 0 {
					zero++
				}
			}
			if sumPV != want.Stats.Pageviews || sumV <= want.Stats.Visitors || zero == 0 {
				t.Fatalf("fixture: buckets %d pv / %d visitors (%d empty), headline %d pv / %d visitors: want equal pageviews, "+
					"more bucket visitors than people (a visitor returns across buckets) and an empty bucket",
					sumPV, sumV, zero, want.Stats.Pageviews, want.Stats.Visitors)
			}
			if len(want.TopPages) != 10 {
				t.Fatalf("fixture: %d top pages, want the 10-row cut through the tie", len(want.TopPages))
			}
			for _, p := range want.TopPages {
				if p.Path == "/excluded-only" || p.Path == "/convicted-only" || p.Path == "/after" || p.Path == "/before-b" ||
					(tc.interval == "week" && p.Path == "/before-a") {
					t.Fatalf("fixture: %s is counted by the oracle", p.Path)
				}
			}

			for _, mode := range []string{"shared", "direct"} {
				wmEngines(t, cc, mode)
				perCardBefore := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
				servedBefore := testutil.ToFloat64(metrics.DaystateReadTotal.WithLabelValues("served_state"))
				got, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
				if err != nil {
					t.Fatalf("%s: ClickHouse build: %v", mode, err)
				}
				if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCardBefore; d != 0 {
					t.Fatalf("%s: the per-card Postgres path ran (dashboard_per_card +%v)", mode, d)
				}
				if d := testutil.ToFloat64(metrics.DaystateReadTotal.WithLabelValues("served_state")) - servedBefore; d != 1 {
					t.Fatalf("%s: pulse_daystate_read_total{served_state} +%v, want +1", mode, d)
				}
				if diffs := wmJSONDiff(got, want); len(diffs) > 0 {
					t.Fatalf("%s: the ClickHouse response differs from the per-card Postgres build in %d place(s):\n  %s",
						mode, len(diffs), strings.Join(diffs, "\n  "))
				}
			}
		})
	}
}

// wmAllTimeSite seeds a site whose history starts 400 days ago (so "All time" resolves to weeks),
// with events in Postgres and ClickHouse plus a ClickHouse-only marker pageview today: a response
// that carries the marker was built by ClickHouse, one that does not was built by Postgres.
func wmAllTimeSite(t *testing.T, db *database.Client) (orgID string, site *database.Site, ch *sql.DB, cc *chdash.Client, first time.Time) {
	t.Helper()
	now := time.Now().In(wmLoc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, wmLoc)
	first = today.AddDate(0, 0, -400)
	wmPartitionsFrom(t, db, first)
	orgID, site = wmSite(t, db)
	wmSeedEvents(t, db, site.ID, []wmEvent{
		{session: "all-first", visitor: "v-all-1", path: "/first", country: "BE", at: first.Add(10 * time.Hour), engaged: wmF(12)},
		{session: "all-mid", visitor: "v-all-2", path: "/mid", country: "FR", at: today.AddDate(0, 0, -200).Add(15 * time.Hour), engaged: wmF(20)},
		{session: "all-recent", visitor: "v-all-1", path: "/recent", country: "BE", at: today.AddDate(0, 0, -3).Add(9 * time.Hour), engaged: wmF(30)},
	})
	ch, cc = wmClickHouse(t, db, site.ID)
	minuteE2EInsertCHOnlyEvent(t, context.Background(), ch, site.ID, "pul17-all-time-"+site.ID, wmMarker, time.Now().Add(-time.Minute))
	return orgID, site, ch, cc, first
}

const wmMarker = "/pul17-all-time-chonly"

func dailyStatsDates(rows []*database.DailyStat) string {
	if len(rows) == 0 {
		return "none"
	}
	return rows[0].Date.Format(time.RFC3339) + " .. " + rows[len(rows)-1].Date.Format(time.RFC3339)
}

// wmInstallRouter turns on the realtime and data-window surfaces so the whole request reads
// ClickHouse (statsE2EResetRouter undoes the router; the data-window arm is removed here).
func wmInstallRouter(t *testing.T, cc *chdash.Client) {
	t.Helper()
	database.SetFirstPageviewCHArm(cc.FirstPageviewCHArm(30*time.Second, 2*time.Second))
	t.Cleanup(func() { database.SetFirstPageviewCHArm(nil) })
	rc := chread.NewClient(chread.Config{
		Client: cc,
		Surfaces: map[string]config.CHReadMode{
			database.CHRealtimeSurface:   config.CHReadOn,
			database.CHDataWindowSurface: config.CHReadOn,
		},
	})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)
}

func wmGetDashboard(t *testing.T, db *database.Client, orgID, siteID, query string) (int, DashboardResponse, string) {
	t.Helper()
	dashboardCache, _, _ := newWarmerDeps(t) // a fresh Redis per request: no cached answer
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/dashboard?"+query, nil))
	var resp DashboardResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return w.Code, resp, w.Body.String()
}

// TestDashboardAllTimePastAYearIsServedByClickHouse: GET /dashboard?period=all on a site holding
// 400 days is answered in weeks from per-day state — the ClickHouse-only marker is in the top pages
// and in the last week's bucket — and never reaches the per-card Postgres path. A shape per-day state
// cannot answer keeps that path, counted: a day with no state, and a filter.
//
// MUTATION CHECKS: daystateRangeShape refusing week/month (the marker is absent and dashboard_per_card
// moves); GetSharedBuildDaystateResult not merging the long-range series (same); the
// errSharedBuildOverRange branch of buildDashboardOnce returning the error instead of falling to the
// per-card path (the unbuilt-day request fails with 500 instead of 200).
func TestDashboardAllTimePastAYearIsServedByClickHouse(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID, site, ch, cc, first := wmAllTimeSite(t, db)
	wmEngines(t, cc, "shared")
	wmInstallRouter(t, cc)

	now := time.Now().In(wmLoc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, wmLoc)

	// 1. Every day but the first has state: per-day state cannot answer the range, so the per-card
	// path serves it (no marker), counted on both counters, and the request still succeeds.
	wmBuildState(t, ch, site.ID, first.AddDate(0, 0, 1), today)
	perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	overRange := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("daystate_ineligible"))
	code, resp, body := wmGetDashboard(t, db, orgID, site.ID, "period=all&interval=day&limit=10")
	if code != http.StatusOK {
		t.Fatalf("period=all with an unbuilt day: %d %s", code, body)
	}
	if resp.Interval != "week" || containsPath(resp.TopPages, wmMarker) {
		t.Fatalf("period=all with an unbuilt day: interval %q, marker served %v — want weeks from the per-card path", resp.Interval, containsPath(resp.TopPages, wmMarker))
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 1 {
		t.Errorf("unbuilt day: dashboard_per_card +%v, want +1", d)
	}
	if d := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("daystate_ineligible")) - overRange; d != 1 {
		t.Errorf("unbuilt day: pulse_dashboard_engine_fallback_total{daystate_ineligible} +%v, want +1", d)
	}

	// 2. Every day has state: ClickHouse answers, and only ClickHouse.
	wmBuildState(t, ch, site.ID, first, first)
	perCard = testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	shape := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape"))
	code, resp, body = wmGetDashboard(t, db, orgID, site.ID, "period=all&interval=day&limit=10")
	if code != http.StatusOK {
		t.Fatalf("period=all: %d %s", code, body)
	}
	if resp.Interval != "week" {
		t.Fatalf("interval = %q, want the server-picked week", resp.Interval)
	}
	if resp.DateRange.Start != first.Format("2006-01-02") {
		t.Errorf("date_range.start = %s, want the first day of data %s", resp.DateRange.Start, first.Format("2006-01-02"))
	}
	if !containsPath(resp.TopPages, wmMarker) {
		t.Fatalf("the ClickHouse-only marker is not in top_pages — period=all was not served by ClickHouse: %s", body)
	}
	sum := 0
	for _, b := range resp.DailyStats {
		sum += b.Pageviews
		if b.Date.In(wmLoc).Weekday() != time.Monday {
			t.Fatalf("bucket %s is not a Monday", b.Date)
		}
	}
	if n := len(resp.DailyStats); n < 57 || n > 59 {
		t.Errorf("%d weekly buckets, want ~58 over 401 days", n)
	}
	last := resp.DailyStats[len(resp.DailyStats)-1]
	if sum != 4 || resp.Stats.Pageviews != 4 || last.Pageviews < 1 {
		t.Errorf("pageviews: buckets %d, headline %d, last week %d — want 4, 4 and the marker in the last week", sum, resp.Stats.Pageviews, last.Pageviews)
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 0 {
		t.Errorf("pulse_analytics_read_ineligible_total{surface=dashboard_per_card} +%v: the per-card Postgres path ran", d)
	}
	if d := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape")) - shape; d != 0 {
		t.Errorf("ineligible_shape +%v", d)
	}

	// 3. A filter on a range past DASHBOARD_CH_MAX_RANGE has no ClickHouse answer yet (ruling Q5):
	// the counted per-card path, unchanged.
	perCard = testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	code, resp, body = wmGetDashboard(t, db, orgID, site.ID, "period=all&interval=day&limit=10&filters=v2:country|is|BE")
	if code != http.StatusOK {
		t.Fatalf("filtered period=all: %d %s", code, body)
	}
	if resp.Stats == nil || resp.Stats.Pageviews != 2 {
		t.Errorf("filtered period=all: %+v, want the two BE pageviews from Postgres", resp.Stats)
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 1 {
		t.Errorf("filtered: dashboard_per_card +%v, want +1", d)
	}
}

// TestDashboardWarmerAllTimeBuildIsServedByClickHouse: the dashboard's BACKGROUND build (the
// warmer's: buildDashboard with background set, on the warmer's replica-only, relaxed-deadline
// context) of "All time" past a year is answered by per-day state too, and never counts
// dashboard_warmer_per_card. The warmer registers only Today keys today, so this is the background
// path's own guarantee, not a shape the warmer reaches yet.
//
// MUTATION CHECK: daystateRangeShape refusing week/month (the build runs per-card: no marker, and
// dashboard_warmer_per_card moves).
func TestDashboardWarmerAllTimeBuildIsServedByClickHouse(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	_, site, ch, cc, first := wmAllTimeSite(t, db)
	wmEngines(t, cc, "shared")
	wmInstallRouter(t, cc)
	markReplicaHealthy(t, db)

	now := time.Now().In(wmLoc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, wmLoc)
	wmBuildState(t, ch, site.ID, first, today)
	end := today.AddDate(0, 0, 1).Add(-time.Microsecond)
	interval := database.IntervalForSpan("day", first, end)
	if interval != "week" {
		t.Fatalf("fixture: interval %q, want week", interval)
	}

	dashboardCache, _, _ := newWarmerDeps(t)
	warmerBefore := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardWarmerPerCardRead))
	buildCtx := database.WithRelaxedDeadline(database.WithReplicaOnly(context.Background()), dashboardWarmerRelaxedDeadline)
	resp, _, err := buildDashboard(buildCtx, db, dashboardCache, dashboardBuildInput{
		site: site, siteID: site.ID, startDate: first, endDate: end,
		interval: interval, limit: 10, period: PeriodAll, background: true,
	})
	if err != nil {
		t.Fatalf("background build: %v", err)
	}
	if !containsPath(resp.TopPages, wmMarker) {
		t.Fatal("the ClickHouse-only marker is not in the background build's top pages: it ran on Postgres")
	}
	if len(resp.DailyStats) == 0 || resp.DailyStats[0].Date.In(wmLoc).Weekday() != time.Monday {
		t.Fatalf("the background build's chart is not weekly (%d buckets)", len(resp.DailyStats))
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardWarmerPerCardRead)) - warmerBefore; d != 0 {
		t.Errorf("pulse_analytics_read_ineligible_total{surface=dashboard_warmer_per_card} +%v: the background build ran per-card", d)
	}
}
