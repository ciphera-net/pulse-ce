package database_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// overviewSeedPageview inserts one raw event for the site list's Postgres leaf to count.
// visitorID "" stores NULL (a pre-migration-163 row, keyed by its session); excluded marks a row
// the page rules dropped.
func overviewSeedPageview(t *testing.T, c *database.Client, siteID, sessionID, visitorID, eventName string, ts time.Time, excluded bool) string {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, excluded)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, '/overview', 'desktop', $6, $7)`,
		id, siteID, sessionID, visitorID, eventName, ts, excluded); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	return id
}

// * TestSitesOverviewDailyBatch pins the batched per-day visitors read: raw pageviews counted per
// * SITE-LOCAL day in each site's own timezone, both window bounds inclusive to the instant (local
// * midnight on either side), one visitor per COALESCE(MIN(visitor_id), session_id), and excluded
// * rows, custom events, convicted rows and every row of a held session left out. Only the requested
// * sites appear; a day with no pageview is absent, not a zero row.
// *
// * Mutation checks: drop HeldSessionsExcludedPG from dailyVisitorsBatchSQL and the held session's
// * unmarked tail is counted (siteA's last day reads 2); key the day in UTC instead of the site's
// * zone and siteA's 00:00 pageview lands on the UTC day before while siteB's evening pageviews
// * move to the next day; open the window after local midnight (`>` for `>=`) and the 00:00
// * visitor is lost; close it at the next midnight (`<=` for `<`) and that instant's pageview adds
// * a day; count sessions instead of visitors and v1's two sessions read as two.
func TestSitesOverviewDailyBatch(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	siteA := dbtesting.SeedSite(t, c, org)
	siteB := dbtesting.SeedSite(t, c, org)
	unrequested := dbtesting.SeedSite(t, c, org)
	for _, months := range []int{0, -1, -2} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, months); err != nil {
			t.Fatalf("create partition (months=%d): %v", months, err)
		}
	}
	bru, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	nyc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for id, tz := range map[string]string{siteA.ID: "Europe/Brussels", siteB.ID: "America/New_York", unrequested.ID: "UTC"} {
		if _, err := c.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, id, tz); err != nil {
			t.Fatalf("set site timezone: %v", err)
		}
	}
	t.Cleanup(func() {
		for _, id := range []string{siteA.ID, siteB.ID, unrequested.ID} {
			_, _ = c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, id)
			_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, id)
			_, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE scope_site_id = $1`, id)
		}
	})

	// A seven-day window that ended two weeks ago: past days, inside the partitions created above.
	now := time.Now().In(bru)
	first := time.Date(now.Year(), now.Month(), now.Day()-20, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 0, 6)
	day := func(d time.Time) string { return d.Format("2006-01-02") }
	at := func(d time.Time, loc *time.Location, h, m int) time.Time {
		return time.Date(d.Year(), d.Month(), d.Day(), h, m, 0, 0, loc)
	}
	mid := first.AddDate(0, 0, 3)

	// siteA, first day: a visitor whose only pageview is at 00:00 (the window opens at local
	// midnight, so it counts, and the 23:59 the evening before does not), v1 twice (two sessions,
	// one person), a NULL-visitor session keyed by its session, an excluded pageview and a custom
	// event — 3 visitors.
	overviewSeedPageview(t, c, siteA.ID, "a-before", "v0", "pageview", at(first, bru, 0, 0).Add(-time.Minute), false)
	overviewSeedPageview(t, c, siteA.ID, "a-edge", "ve", "pageview", at(first, bru, 0, 0), false)
	overviewSeedPageview(t, c, siteA.ID, "a-s1", "v1", "pageview", at(first, bru, 0, 10), false)
	overviewSeedPageview(t, c, siteA.ID, "a-s1", "v1", "pageview", at(first, bru, 0, 20), false)
	overviewSeedPageview(t, c, siteA.ID, "a-s2", "v1", "pageview", at(first, bru, 9, 0), false)
	overviewSeedPageview(t, c, siteA.ID, "a-s3", "", "pageview", at(first, bru, 10, 0), false)
	overviewSeedPageview(t, c, siteA.ID, "a-excl", "v4", "pageview", at(first, bru, 11, 0), true)
	overviewSeedPageview(t, c, siteA.ID, "a-goal", "v5", "signup", at(first, bru, 12, 0), false)

	// siteA, last day: one ordinary visitor at 23:59 (inside the inclusive bound), one at the next
	// local midnight (outside), and a held session — a marked row and an unmarked tail five minutes
	// later, the production shape. The tail is the row only the held-session fragment removes.
	overviewSeedPageview(t, c, siteA.ID, "a-last", "z1", "pageview", at(last, bru, 23, 59), false)
	overviewSeedPageview(t, c, siteA.ID, "a-after", "z2", "pageview", at(last, bru, 0, 0).AddDate(0, 0, 1), false)
	marked := overviewSeedPageview(t, c, siteA.ID, "a-held", "vh", "pageview", at(last, bru, 8, 0), false)
	overviewSeedPageview(t, c, siteA.ID, "a-held", "vh", "pageview", at(last, bru, 8, 5), false)
	mustMarkConvicted(t, c, siteA.ID, "a-held", marked)
	var heldBy string
	if err := c.DB().QueryRow(`SELECT cerberus_verdict_id::text FROM events WHERE id = $1`, marked).Scan(&heldBy); err != nil {
		t.Fatalf("read the mark: %v", err)
	}
	holdPreviousSession(t, c, siteA.ID, "a-held", heldBy, at(last, bru, 8, 0), at(last, bru, 8, 5))

	// siteB keys by New York's day: 22:00 local on mid is 02:00 UTC the next day.
	overviewSeedPageview(t, c, siteB.ID, "b-s1", "b1", "pageview", at(mid, nyc, 22, 0), false)
	overviewSeedPageview(t, c, siteB.ID, "b-s2", "b2", "pageview", at(mid, nyc, 22, 30), false)
	overviewSeedPageview(t, c, unrequested.ID, "u-s1", "u1", "pageview", at(mid, time.UTC, 12, 0), false)

	read := func() map[string]map[string]int {
		t.Helper()
		got, err := c.GetDailyVisitorsBatch(context.Background(), []string{siteA.ID, siteB.ID}, day(first), day(last))
		if err != nil {
			t.Fatalf("GetDailyVisitorsBatch: %v", err)
		}
		if _, ok := got[unrequested.ID]; ok {
			t.Fatalf("unrequested site leaked into the batch: %#v", got[unrequested.ID])
		}
		return got
	}

	got := read()
	if want := map[string]int{day(first): 3, day(last): 1}; !reflect.DeepEqual(got[siteA.ID], want) {
		t.Errorf("siteA = %#v, want %#v (the held session hidden whole)", got[siteA.ID], want)
	}
	if want := map[string]int{day(mid): 2}; !reflect.DeepEqual(got[siteB.ID], want) {
		t.Errorf("siteB = %#v, want %#v (keyed by New York's day)", got[siteB.ID], want)
	}

	// CERBERUS_HOLDS_VISIBILITY=off, the rollback lever: the held session's unmarked tail counts
	// again, as it did before the switch; its marked row never does.
	database.SetHoldsVisibility(false)
	t.Cleanup(func() { database.SetHoldsVisibility(true) })
	got = read()
	if want := map[string]int{day(first): 3, day(last): 2}; !reflect.DeepEqual(got[siteA.ID], want) {
		t.Errorf("CERBERUS_HOLDS_VISIBILITY=off: siteA = %#v, want %#v", got[siteA.ID], want)
	}
}

// * TestSitesOverviewUptimeBatch pins the canonical-monitor selection: only
// * enabled monitors contribute, the name-ASC first monitor wins (matching
// * ListUptimeMonitorsBySiteID's monitors[0] convention), and a site with no
// * enabled monitor is absent from the map — absence is a state, never "up".
func TestSitesOverviewUptimeBatch(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	noMonitor := dbtesting.SeedSite(t, c, org)
	disabledOnly := dbtesting.SeedSite(t, c, org)
	downSite := dbtesting.SeedSite(t, c, org)
	multiMonitor := dbtesting.SeedSite(t, c, org)

	insertMonitor := func(siteID, name, status string, enabled bool) {
		t.Helper()
		_, err := c.DB().Exec(
			`INSERT INTO uptime_monitors (site_id, name, url, last_status, enabled) VALUES ($1, $2, $3, $4, $5)`,
			siteID, name, "https://"+name+".example.com", status, enabled,
		)
		if err != nil {
			t.Fatalf("insert uptime_monitor: %v", err)
		}
		t.Cleanup(func() {
			_, _ = c.DB().Exec(`DELETE FROM uptime_monitors WHERE site_id = $1`, siteID)
		})
	}
	insertMonitor(disabledOnly.ID, "a", "down", false)
	insertMonitor(downSite.ID, "a", "down", true)
	insertMonitor(multiMonitor.ID, "b-secondary", "down", true)
	insertMonitor(multiMonitor.ID, "a-primary", "up", true)

	got, err := c.GetUptimeStatusBatch(context.Background(),
		[]string{noMonitor.ID, disabledOnly.ID, downSite.ID, multiMonitor.ID})
	if err != nil {
		t.Fatalf("GetUptimeStatusBatch: %v", err)
	}

	if status, ok := got[noMonitor.ID]; ok {
		t.Fatalf("site with no monitor must be absent, got %q", status)
	}
	if status, ok := got[disabledOnly.ID]; ok {
		t.Fatalf("disabled monitor must not contribute, got %q", status)
	}
	if got[downSite.ID] != "down" {
		t.Fatalf("down site: got %q, want %q", got[downSite.ID], "down")
	}
	if got[multiMonitor.ID] != "up" {
		t.Fatalf("canonical monitor must be the name-ASC first: got %q, want %q", got[multiMonitor.ID], "up")
	}
}
