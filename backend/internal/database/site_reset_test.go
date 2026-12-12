package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// derivedTableSeeds inserts one row into each table in database.AnalyticsResetTables(), with only
// the columns that table requires. A table added to that list without a seed here fails
// TestResetSiteDataAnalyticsDeletesEveryDerivedTable before it can pass vacuously.
var derivedTableSeeds = map[string]string{
	"rollup_state":            `INSERT INTO rollup_state (site_id, date, kind, computed_at) VALUES ($1, CURRENT_DATE - 6, 'funnels', now())`,
	"legacy_aggregator_state": `INSERT INTO legacy_aggregator_state (site_id, date) VALUES ($1, CURRENT_DATE - 5)`,
	"ingest_accepted_daily":   `INSERT INTO ingest_accepted_daily (site_id, day, accepted) VALUES ($1, CURRENT_DATE - 5, 7)`,
	"barry_turns":             `INSERT INTO barry_turns (conversation_id, site_id, user_id, question, outcome) VALUES (gen_random_uuid(), $1, gen_random_uuid(), 'reset', 'answered')`,
	"analyst_watch_verdicts":  `INSERT INTO analyst_watch_verdicts (site_id, week, judged, reason, visitors, direction) VALUES ($1, '2001-01-01', false, 'no_history', 0, 'steady')`,
	"analyst_watch_episodes":  `INSERT INTO analyst_watch_episodes (site_id, direction, opened_week) VALUES ($1, 'fall', '2001-01-01')`,
	// * A finding hangs off the episode seeded just before it (the reset list orders episodes first).
	"analyst_watch_findings": `INSERT INTO analyst_watch_findings (site_id, episode_id, week, direction, visitors, usual, change, question)
		SELECT site_id, id, opened_week, direction, 10, 5, -1, 'Why did visitors fall?' FROM analyst_watch_episodes WHERE site_id = $1`,
	"site_moments": `INSERT INTO site_moments (site_id, first_day, checked_through, days_with_visits, record_visitors, visitors_total, updated_at)
		VALUES ($1, CURRENT_DATE - 9, CURRENT_DATE - 3, 7, 60, 300, now())`,
}

// ResetSiteData's analytics module must delete the site's events AND every table derived from
// them (PULSE-321, pulse-backend#1044). Until 06-10-2026 it deleted only `events` and the frozen
// `daily_stats`, so every rollup added since survived a reset: `visit_rollup` kept one row per
// visit, and because `rollup_state` survived too, the confirmed-day gate kept serving the
// pre-reset days from `dashboard_daily`. From 10-08-2026 to 26-09-2026 the events DELETE also sat
// inside a SQL comment, so every analytics reset answered 500 having deleted nothing; this test
// calls the real function, so that cannot recur unseen either.
//
// MUTATION CHECKS (run by hand, 06-10-2026): a loop that deletes nothing fails this test and
// TestResetSiteDataAnalyticsStopsServingConfirmedDays. Dropping a table from
// analyticsDerivedTables does NOT fail this test, which iterates that same list; it fails
// TestEverySiteKeyedTableIsClassifiedForReset instead (checked for visit_rollup and rollup_state,
// when visit_rollup was still on the list).
func TestResetSiteDataAnalyticsDeletesEveryDerivedTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureEventPartitionsBack(t, c, 1)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	other := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ids := []string{site.ID, other.ID}
	tables := database.AnalyticsResetTables()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = ANY($1)`, ids)
		for _, table := range tables {
			_, _ = c.DB().Exec(`DELETE FROM `+table+` WHERE site_id = ANY($1)`, ids)
		}
		_, _ = c.DB().Exec(`DELETE FROM funnels WHERE site_id = ANY($1)`, ids)
	})

	for _, s := range ids {
		insertEvent(t, c, s, time.Now().Add(-time.Hour), "pageview", false)
		if _, err := c.DB().Exec(`INSERT INTO funnels (site_id, name, steps) VALUES ($1, 'reset', '[]'::jsonb)`, s); err != nil {
			t.Fatalf("seed funnel: %v", err)
		}
		for _, table := range tables {
			seed, ok := derivedTableSeeds[table]
			if !ok {
				t.Fatalf("no seed for %s: add one to derivedTableSeeds", table)
			}
			if _, err := c.DB().Exec(seed, s); err != nil {
				t.Fatalf("seed %s: %v", table, err)
			}
		}
	}

	count := func(table, siteID string) int {
		t.Helper()
		var n int
		if err := c.DB().QueryRow(`SELECT count(*) FROM `+table+` WHERE site_id = $1`, siteID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, table := range tables {
		if count(table, site.ID) != 1 {
			t.Fatalf("%s: the seed did not land one row, so the reset assertion below would prove nothing", table)
		}
	}

	if _, err := c.ResetSiteData(ctx, site.ID, []database.ResetModule{database.ResetModuleAnalytics}); err != nil {
		t.Fatalf("reset analytics: %v", err)
	}

	for _, table := range append([]string{"events"}, tables...) {
		if n := count(table, site.ID); n != 0 {
			t.Errorf("%s left after reset = %d, want 0", table, n)
		}
		if n := count(table, other.ID); n != 1 {
			t.Errorf("%s for ANOTHER site = %d after the reset, want 1 (untouched)", table, n)
		}
	}
	// The module is analytics, not funnels: the definition stays.
	if n := count("funnels", site.ID); n != 1 {
		t.Errorf("funnels left after an analytics reset = %d, want 1 (a funnels reset deletes definitions)", n)
	}
}

// The user-visible half of PULSE-321: a closed day must not be served after an analytics reset.
// Before the fix the day's dashboard_daily row and its rollup_state confirmation both survived, so
// the series kept answering the pre-reset pageviews for it. Since the dashboard rollups' read arm
// was retired (PUL-17 Phase 2) the series computes the day from raw events, which the reset
// deletes — still pinned here, as the user-visible contract.
func TestResetSiteDataAnalyticsStopsServingConfirmedDays(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureEventPartitionsBack(t, c, 1)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	day := time.Now().UTC().AddDate(0, 0, -10)
	dbtesting.SeedDayVisits(t, c, site.ID, time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, time.UTC), dbtesting.DayVisits{Visits: 5})

	pageviewsOn := func() int {
		t.Helper()
		start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
		rows, err := c.GetTimeSeriesStats(ctx, site.ID, start, start.AddDate(0, 0, 1), "day", nil, "UTC")
		if err != nil {
			t.Fatalf("series: %v", err)
		}
		total := 0
		for _, r := range rows {
			total += r.Pageviews
		}
		return total
	}
	if got := pageviewsOn(); got != 5 {
		t.Fatalf("before the reset the day serves %d pageviews, want 5: the fixture is not reaching the series", got)
	}

	if _, err := c.ResetSiteData(ctx, site.ID, []database.ResetModule{database.ResetModuleAnalytics}); err != nil {
		t.Fatalf("reset analytics: %v", err)
	}
	if got := pageviewsOn(); got != 0 {
		t.Errorf("after the reset the day serves %d pageviews, want 0 (its events are gone)", got)
	}
}

// ResetSiteData's journeys module must delete journey_day_state (PULSE-284 round 2,
// pulse-backend#992; the rows themselves are on ClickHouse only and are tombstoned there first). journey_day_state is the forward
// aggregator's ONLY resume signal (database.GetLastCompletedFlowDate) — leaving its rows behind a
// reset makes the reset permanent for Journeys: buildJobsForSite believes the site is already
// caught up through the pre-reset watermark and never rebuilds a single day of the deleted
// history, the opposite of what "reset" means.
//
// MUTATION CHECK: removing the `DELETE FROM journey_day_state` statement from
// database.ResetSiteData's ResetModuleJourneys branch makes this test FAIL — the completion row
// (and GetLastCompletedFlowDate's non-zero answer) survive the reset. Verified by hand.
func TestResetSiteDataJourneysDeletesJourneyDayState(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	other := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ids := []string{site.ID, other.ID}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM journey_day_state WHERE site_id = ANY($1)`, ids)
	})

	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for _, s := range ids {
		if err := c.CommitFlowDay(ctx, s, day, 1, storedNowhere); err != nil {
			t.Fatalf("seed CommitFlowDay for %s: %v", s, err)
		}
	}

	if _, err := c.ResetSiteData(ctx, site.ID, []database.ResetModule{database.ResetModuleJourneys}); err != nil {
		t.Fatalf("reset journeys: %v", err)
	}

	count := func(table, siteID string) int {
		t.Helper()
		var n int
		if err := c.DB().QueryRow(`SELECT count(*) FROM `+table+` WHERE site_id = $1`, siteID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count("journey_day_state", site.ID); n != 0 {
		t.Errorf("journey_day_state left after journeys reset = %d, want 0 — the forward aggregator's resume watermark must be cleared too", n)
	}

	last, err := c.GetLastCompletedFlowDate(ctx, site.ID)
	if err != nil {
		t.Fatalf("GetLastCompletedFlowDate after reset: %v", err)
	}
	if !last.IsZero() {
		t.Errorf("GetLastCompletedFlowDate after a journeys reset = %v, want zero — a reset site must look exactly like a brand-new one to the forward aggregator", last)
	}

	// Another site's Journeys data and watermark are untouched.
	if count("journey_day_state", other.ID) != 1 {
		t.Error("reset of one site's journeys deleted another site's journey_day_state")
	}
	otherLast, err := c.GetLastCompletedFlowDate(ctx, other.ID)
	if err != nil {
		t.Fatalf("GetLastCompletedFlowDate for other site: %v", err)
	}
	if !otherLast.Equal(day) {
		t.Errorf("other site's GetLastCompletedFlowDate = %v, want unchanged at %v", otherLast, day)
	}
}

// searchTables is every table a Search Console reset erases, and bingTables the Bing reset's.
var (
	searchTables = []string{"gsc_data", "gsc_daily", "gsc_countries", "gsc_devices"}
	bingTables   = []string{"bing_daily"}
)

// searchSeedDay is a recent UTC day, so it always lands in a partition the migrations created.
func searchSeedDay() time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)
}

// seedSearchConsole connects Search Console for a site, writes one row into each table a
// Search Console reset erases, stamps the daily watermark and marks the connection synced (so
// it is NOT due by cadence, and only a re-sync request can make it due).
//
// The daily total (47 clicks) differs from the query rows' sum (19) on purpose, as Google's
// does: the overview then shows which table it read.
func seedSearchConsole(t *testing.T, c *database.Client, siteID, orgID string) {
	t.Helper()
	ctx := context.Background()
	if err := c.CreateGSCConnection(ctx, &database.GSCConnection{
		SiteID: siteID, OrgID: orgID, GoogleEmail: "reset@example.com",
		GSCProperty: "sc-domain:example.com", EncryptedTokens: []byte("test"), Status: "active",
	}); err != nil {
		t.Fatalf("seed gsc connection: %v", err)
	}
	t.Cleanup(func() {
		for _, table := range append(append([]string{}, searchTables...), "gsc_connections") {
			_, _ = c.DB().Exec(`DELETE FROM `+table+` WHERE site_id = $1`, siteID)
		}
	})
	day := searchSeedDay()
	if err := c.UpsertGSCData(ctx, siteID, day, "reset query", "https://example.com/", 400, 19, 0.0475, 4.2); err != nil {
		t.Fatalf("seed gsc_data: %v", err)
	}
	if err := c.UpsertGSCDaily(ctx, siteID, day, 47, 900, 0.0522, 5.1); err != nil {
		t.Fatalf("seed gsc_daily: %v", err)
	}
	if err := c.UpsertGSCCountry(ctx, siteID, day, "bel", 30, 500, 0.06, 3.9); err != nil {
		t.Fatalf("seed gsc_countries: %v", err)
	}
	if err := c.UpsertGSCDevice(ctx, siteID, day, "DESKTOP", 40, 700, 0.057, 4.4); err != nil {
		t.Fatalf("seed gsc_devices: %v", err)
	}
	if stamped, err := c.SetGSCDailyBackfilled(ctx, siteID, nil); err != nil || !stamped {
		t.Fatalf("seed the daily watermark: stamped=%v err=%v", stamped, err)
	}
	if err := c.UpdateGSCConnectionSynced(ctx, siteID, nil); err != nil {
		t.Fatalf("mark gsc connection synced: %v", err)
	}
}

// seedBing connects Bing for a site, writes one bing_daily row and marks the connection synced.
func seedBing(t *testing.T, c *database.Client, siteID, orgID string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := c.ConnectBingConnection(ctx, &database.BingConnection{
		SiteID: siteID, OrgID: orgID, SiteURL: "https://example.com/", EncryptedAPIKey: []byte("test"),
	}); err != nil {
		t.Fatalf("seed bing connection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM bing_daily WHERE site_id = $1`, siteID)
		_, _ = c.DB().Exec(`DELETE FROM bing_connections WHERE site_id = $1`, siteID)
	})
	if err := c.UpsertBingDaily(ctx, siteID, searchSeedDay(), 12, 340); err != nil {
		t.Fatalf("seed bing_daily: %v", err)
	}
	if err := c.UpdateBingConnectionSynced(ctx, siteID); err != nil {
		t.Fatalf("mark bing connection synced: %v", err)
	}
}

// searchConnState is what a reset may change on the two connections.
type searchConnState struct {
	gscWatermark, gscFullSyncRequested, bingLastSynced *time.Time
}

func readSearchConnState(t *testing.T, c *database.Client, siteID string) searchConnState {
	t.Helper()
	var s searchConnState
	if err := c.DB().QueryRow(`
		SELECT (SELECT gsc_daily_backfilled_at FROM gsc_connections WHERE site_id = $1),
		       (SELECT full_sync_requested_at  FROM gsc_connections WHERE site_id = $1),
		       (SELECT last_synced_at          FROM bing_connections WHERE site_id = $1)`, siteID,
	).Scan(&s.gscWatermark, &s.gscFullSyncRequested, &s.bingLastSynced); err != nil {
		t.Fatal(err)
	}
	return s
}

func countSiteRows(t *testing.T, c *database.Client, table, siteID string) int {
	t.Helper()
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM `+table+` WHERE site_id = $1`, siteID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func gscDueSiteIDs(t *testing.T, c *database.Client) map[string]bool {
	t.Helper()
	conns, err := c.ListGSCConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	due := map[string]bool{}
	for _, conn := range conns {
		due[conn.SiteID] = true
	}
	return due
}

func bingDueSiteIDs(t *testing.T, c *database.Client) map[string]bool {
	t.Helper()
	conns, err := c.ListBingConnectionsDueSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	due := map[string]bool{}
	for _, conn := range conns {
		due[conn.SiteID] = true
	}
	return due
}

// ResetSiteData's search_console module erases every stored copy of the site's Google data —
// query rows, daily totals, countries, devices — clears the daily watermark and requests a full
// re-sync (PULSE-324, pulse-backend#1045). Until 06-10-2026 it deleted gsc_data alone: the daily
// totals kept serving pre-reset numbers behind the stamped watermark, countries and devices kept
// their whole history, and nothing asked for the erased history back.
//
// MUTATION CHECKS (run by hand, 06-10-2026): dropping any one of the four deletes fails this test
// on that table (gsc_data's also on the overview, which then serves its 19 clicks); dropping the
// watermark clear fails it on the watermark; dropping the re-sync request fails it on the request
// and on the due list. TestEverySiteKeyedTableIsClassifiedForReset does NOT catch a dropped
// delete: it records each table's fate, it does not run the reset.
func TestResetSiteDataSearchConsoleErasesEveryGoogleCopyAndRequestsAFullResync(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	siteOrg, otherOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, siteOrg)
	other := dbtesting.SeedSite(t, c, otherOrg)
	for _, s := range []struct{ site, org string }{{site.ID, siteOrg}, {other.ID, otherOrg}} {
		seedSearchConsole(t, c, s.site, s.org)
		seedBing(t, c, s.site, s.org)
	}
	for _, table := range append(append([]string{}, searchTables...), bingTables...) {
		if n := countSiteRows(t, c, table, site.ID); n != 1 {
			t.Fatalf("%s: the seed landed %d rows, want 1, so the reset assertions below would prove nothing", table, n)
		}
	}

	day := searchSeedDay()
	overviewClicks := func() int {
		t.Helper()
		o, err := c.GetGSCOverview(ctx, site.ID, day.AddDate(0, 0, -1), day.AddDate(0, 0, 1), day.AddDate(0, 0, -10), day.AddDate(0, 0, -5))
		if err != nil {
			t.Fatalf("gsc overview: %v", err)
		}
		return o.TotalClicks
	}
	if got := overviewClicks(); got != 47 {
		t.Fatalf("before the reset the overview serves %d clicks, want gsc_daily's 47: the fixture is not exercising the watermark-gated path", got)
	}
	if due := gscDueSiteIDs(t, c); due[site.ID] || due[other.ID] {
		t.Fatalf("before the reset a freshly synced connection is already due (site %v, other %v): the due assertion below would prove nothing", due[site.ID], due[other.ID])
	}
	before, otherBefore := readSearchConnState(t, c, site.ID), readSearchConnState(t, c, other.ID)

	if _, err := c.ResetSiteData(ctx, site.ID, []database.ResetModule{database.ResetModuleSearchConsole}); err != nil {
		t.Fatalf("reset search_console: %v", err)
	}

	for _, table := range searchTables {
		if n := countSiteRows(t, c, table, site.ID); n != 0 {
			t.Errorf("%s left after a search_console reset = %d, want 0", table, n)
		}
		if n := countSiteRows(t, c, table, other.ID); n != 1 {
			t.Errorf("%s for ANOTHER site = %d after the reset, want 1 (untouched)", table, n)
		}
	}
	after := readSearchConnState(t, c, site.ID)
	if after.gscWatermark != nil {
		t.Errorf("gsc_daily_backfilled_at after the reset = %v, want NULL: a stamped watermark over an emptied gsc_daily serves zeros as Google's totals", *after.gscWatermark)
	}
	if after.gscFullSyncRequested == nil {
		t.Error("full_sync_requested_at after the reset is NULL, want set: an ordinary pass re-fetches only 7 days, so the erased history would never come back")
	}
	if !gscDueSiteIDs(t, c)[site.ID] {
		t.Error("the reset site's Search Console connection is not due after the reset")
	}
	if got := overviewClicks(); got != 0 {
		t.Errorf("after the reset the overview serves %d clicks, want 0", got)
	}

	// Another site's connection, and this site's Bing data, are untouched.
	if otherAfter := readSearchConnState(t, c, other.ID); !sameInstant(otherAfter.gscWatermark, otherBefore.gscWatermark) ||
		!sameInstant(otherAfter.gscFullSyncRequested, otherBefore.gscFullSyncRequested) {
		t.Errorf("another site's gsc connection changed: watermark %v -> %v, full sync %v -> %v",
			otherBefore.gscWatermark, otherAfter.gscWatermark, otherBefore.gscFullSyncRequested, otherAfter.gscFullSyncRequested)
	}
	if gscDueSiteIDs(t, c)[other.ID] {
		t.Error("another site's Search Console connection became due")
	}
	if n := countSiteRows(t, c, "bing_daily", site.ID); n != 1 {
		t.Errorf("bing_daily after a search_console reset = %d, want 1: Bing has its own module", n)
	}
	if !sameInstant(after.bingLastSynced, before.bingLastSynced) {
		t.Errorf("bing last_synced_at changed on a search_console reset: %v -> %v", before.bingLastSynced, after.bingLastSynced)
	}
}

// ResetSiteData's bing module erases the site's bing_daily rows and clears the connection's
// last_synced_at, which makes it due on the next tick; every Bing pass re-fetches everything Bing
// holds, so that is the whole re-sync (PULSE-324). Before it existed no reset reached Bing.
//
// MUTATION CHECKS (run by hand, 06-10-2026): dropping the delete fails this test on bing_daily;
// dropping the last_synced_at clear fails it on last_synced_at and on the due list.
func TestResetSiteDataBingErasesBingDailyAndMakesTheConnectionDue(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	siteOrg, otherOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, siteOrg)
	other := dbtesting.SeedSite(t, c, otherOrg)
	for _, s := range []struct{ site, org string }{{site.ID, siteOrg}, {other.ID, otherOrg}} {
		seedSearchConsole(t, c, s.site, s.org)
		seedBing(t, c, s.site, s.org)
	}
	if due := bingDueSiteIDs(t, c); due[site.ID] || due[other.ID] {
		t.Fatalf("before the reset a freshly synced Bing connection is already due (site %v, other %v): the due assertion below would prove nothing", due[site.ID], due[other.ID])
	}
	before := readSearchConnState(t, c, site.ID)

	if _, err := c.ResetSiteData(ctx, site.ID, []database.ResetModule{database.ResetModuleBing}); err != nil {
		t.Fatalf("reset bing: %v", err)
	}

	if n := countSiteRows(t, c, "bing_daily", site.ID); n != 0 {
		t.Errorf("bing_daily left after a bing reset = %d, want 0", n)
	}
	if n := countSiteRows(t, c, "bing_daily", other.ID); n != 1 {
		t.Errorf("bing_daily for ANOTHER site = %d after the reset, want 1 (untouched)", n)
	}
	after := readSearchConnState(t, c, site.ID)
	if after.bingLastSynced != nil {
		t.Errorf("bing last_synced_at after the reset = %v, want NULL so the next tick re-fetches", *after.bingLastSynced)
	}
	due := bingDueSiteIDs(t, c)
	if !due[site.ID] {
		t.Error("the reset site's Bing connection is not due after the reset")
	}
	if due[other.ID] {
		t.Error("another site's Bing connection became due")
	}
	if readSearchConnState(t, c, other.ID).bingLastSynced == nil {
		t.Error("another site's bing last_synced_at was cleared")
	}

	// Google's copies are a different module.
	for _, table := range searchTables {
		if n := countSiteRows(t, c, table, site.ID); n != 1 {
			t.Errorf("%s after a bing reset = %d, want 1 (untouched)", table, n)
		}
	}
	if !sameInstant(after.gscWatermark, before.gscWatermark) || !sameInstant(after.gscFullSyncRequested, before.gscFullSyncRequested) {
		t.Errorf("the gsc connection changed on a bing reset: watermark %v -> %v, full sync %v -> %v",
			before.gscWatermark, after.gscWatermark, before.gscFullSyncRequested, after.gscFullSyncRequested)
	}
}

// SetGSCDailyBackfilled stamps the daily watermark only while the full-sync request the run read
// with the connection is still the one on the row (PULSE-324). A sync run is a series of
// autocommitted upserts; a Search Console reset that commits while a first backfill is writing
// gsc_daily deletes the rows written so far, and a stamp after it would make the read gate serve
// what was left as Google's complete totals.
//
// MUTATION CHECK (run by hand, 06-10-2026): dropping the guard from the UPDATE (stamping on
// site_id alone) fails every "waits" case below. Replacing it with
// `full_sync_requested_at IS NULL OR full_sync_requested_at <= <served>` still fails the
// earlier-timestamp case: a reset's NOW() is its transaction's start, so it can carry a timestamp
// earlier than the request the run read while committing after it.
func TestGSCDailyBackfilledStampsOnlyForTheFullSyncTheRunServed(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	at := func(d time.Duration) *time.Time {
		v := time.Now().UTC().Add(d).Truncate(time.Microsecond)
		return &v
	}

	cases := []struct {
		name string
		// onRow is full_sync_requested_at when the run reads the connection, midRun what it is
		// when the run stamps (applied after the read).
		onRow     *time.Time
		midRun    func(t *testing.T, siteID string)
		wantStamp bool
	}{
		{name: "nothing requested, nothing landed: stamps", wantStamp: true},
		{name: "the run serves the request on the row: stamps", onRow: at(-time.Hour), wantStamp: true},
		{
			name: "a search_console reset lands mid-run on a first backfill: waits",
			midRun: func(t *testing.T, siteID string) {
				if _, err := c.ResetSiteData(ctx, siteID, []database.ResetModule{database.ResetModuleSearchConsole}); err != nil {
					t.Fatalf("reset: %v", err)
				}
			},
		},
		{
			name:   "a newer request replaces the one the run serves: waits",
			onRow:  at(-time.Hour),
			midRun: setFullSyncRequested(c, at(-time.Minute)),
		},
		{
			name:   "a request timestamped before the one the run serves, committed after it: waits",
			onRow:  at(-time.Hour),
			midRun: setFullSyncRequested(c, at(-2*time.Hour)),
		},
		{
			name:   "a concurrent pass cleared the request the run serves: waits",
			onRow:  at(-time.Hour),
			midRun: setFullSyncRequested(c, nil),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orgID := dbtesting.SeedOrg(t, c)
			site := dbtesting.SeedSite(t, c, orgID)
			if err := c.CreateGSCConnection(ctx, &database.GSCConnection{
				SiteID: site.ID, OrgID: orgID, GoogleEmail: "reset@example.com",
				GSCProperty: "sc-domain:example.com", EncryptedTokens: []byte("test"), Status: "active",
			}); err != nil {
				t.Fatalf("seed gsc connection: %v", err)
			}
			t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM gsc_connections WHERE site_id = $1`, site.ID) })
			setFullSyncRequested(c, tc.onRow)(t, site.ID)

			// The run reads the connection, exactly as the syncer does.
			conn, err := c.GetGSCConnection(ctx, site.ID)
			if err != nil || conn == nil {
				t.Fatalf("read connection: %v (nil: %v)", err, conn == nil)
			}
			if tc.midRun != nil {
				tc.midRun(t, site.ID)
			}

			stamped, err := c.SetGSCDailyBackfilled(ctx, site.ID, conn.FullSyncRequestedAt)
			if err != nil {
				t.Fatalf("SetGSCDailyBackfilled: %v", err)
			}
			watermark := readSearchConnState(t, c, site.ID).gscWatermark
			if stamped != tc.wantStamp || (watermark != nil) != tc.wantStamp {
				t.Fatalf("stamped = %v, watermark set = %v; want both %v", stamped, watermark != nil, tc.wantStamp)
			}
			if tc.wantStamp {
				return
			}

			// The request that made it wait is still on the row, so the connection stays due and
			// the next run, which reads it, stamps.
			next, err := c.GetGSCConnection(ctx, site.ID)
			if err != nil || next == nil {
				t.Fatalf("re-read connection: %v", err)
			}
			if stamped, err := c.SetGSCDailyBackfilled(ctx, site.ID, next.FullSyncRequestedAt); err != nil || !stamped {
				t.Fatalf("the next run's stamp: stamped=%v err=%v, want stamped", stamped, err)
			}
		})
	}
}

// setFullSyncRequested returns a step that sets the site's gsc_connections.full_sync_requested_at.
func setFullSyncRequested(c *database.Client, v *time.Time) func(t *testing.T, siteID string) {
	return func(t *testing.T, siteID string) {
		t.Helper()
		if _, err := c.DB().Exec(`UPDATE gsc_connections SET full_sync_requested_at = $2 WHERE site_id = $1`, siteID, v); err != nil {
			t.Fatalf("set full_sync_requested_at: %v", err)
		}
	}
}
