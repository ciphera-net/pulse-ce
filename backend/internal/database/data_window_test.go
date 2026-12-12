package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ensureEventPartitionsBack creates every events partition from `monthsBack` months ago
// through next month, with production's own create_monthly_partition — a fresh CI
// database has none, and an insert with no partition fails outright.
func ensureEventPartitionsBack(t *testing.T, c *database.Client, monthsBack int) {
	t.Helper()
	for m := -monthsBack; m <= 1; m++ {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", m, err)
		}
	}
}

// windowSite seeds a site with the zone the window depends on, and returns its row carrying
// retentionMonths: GetSiteDataWindows reads the retention from the row it is handed, so the window's
// arithmetic is tested for any value here, whatever the team's plan would give.
func windowSite(t *testing.T, c *database.Client, tz string, retentionMonths int) *database.Site {
	t.Helper()
	org := dbtesting.SeedOrg(t, c)
	s := dbtesting.SeedSite(t, c, org)
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, s.ID, tz); err != nil {
		t.Fatalf("set site tz: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, s.ID) })
	return &database.Site{ID: s.ID, OrganizationID: s.OrganizationID, Timezone: tz, DataRetentionMonths: retentionMonths}
}

func insertEvent(t *testing.T, c *database.Client, siteID string, at time.Time, eventName string, excluded bool) {
	t.Helper()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
		VALUES ($1, $2, $3, $4, '/', 'desktop', $5, $6)`,
		uuid.New().String(), siteID, uuid.New().String()[:32], eventName, at, excluded); err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

func day(t time.Time, loc *time.Location) string { return t.In(loc).Format("2006-01-02") }

func wantReason(t *testing.T, w database.SiteDataWindows, s database.Surface, reason string) {
	t.Helper()
	if got := w[s]; got == nil || got.FromReason != reason {
		t.Errorf("%s: from_reason = %+v, want %q", s, got, reason)
	}
}

func wantWindow(t *testing.T, w database.SiteDataWindows, s database.Surface, from, through string) {
	t.Helper()
	got := w[s]
	if from == "" {
		if got != nil {
			t.Errorf("%s: want no window, got %+v", s, *got)
		}
		return
	}
	if got == nil {
		t.Errorf("%s: want %s..%s, got no window", s, from, through)
		return
	}
	if got.From != from || got.Through != through {
		t.Errorf("%s: want %s..%s, got %s..%s", s, from, through, got.From, got.Through)
	}
}

// TestSiteDataWindowsReportEachSurfacesOwnSpan pins every surface to the table its
// read path reads, in that surface's own calendar.
//
// MUTATION CHECKS (each red here):
//   - read the events floor with a bare `WHERE site_id = $1` (no read-path predicate):
//     the earlier excluded pageview and custom event move the dashboard's `from`;
//   - set journeys' `through` to today: journeys want yesterday;
//   - drop the VisitorRangeFloor raise: visitors starts at the events floor.
func TestSiteDataWindowsReportEachSurfacesOwnSpan(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, c, 3)
	ctx := context.Background()
	now := time.Now()
	site := windowSite(t, c, "Europe/Brussels", 36)
	loc := database.SiteLocation(site)

	first := now.AddDate(0, 0, -40)
	insertEvent(t, c, site.ID, now.AddDate(0, 0, -50), "pageview", true) // excluded: not counted
	insertEvent(t, c, site.ID, now.AddDate(0, 0, -45), "signup", false)  // not a pageview
	insertEvent(t, c, site.ID, first, "pageview", false)
	insertEvent(t, c, site.ID, now.Add(-time.Hour), "pageview", false)

	// Journeys are a ClickHouse table only: the floor is the installed arm's answer, under the
	// journeys_read surface (its real ClickHouse statement is checked in internal/journeys).
	flowsFrom := day(now.AddDate(0, 0, -20), loc)
	routeJourneysFloor(t, func(_ context.Context, siteID string) (string, bool, error) {
		return flowsFrom, siteID == site.ID, nil
	})
	if _, err := c.DB().Exec(`
		INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens, gsc_daily_backfilled_at)
		VALUES ($1, $2, 'a@example.com', 'sc-domain:example.com', '\x00', now())`, site.ID, *site.OrganizationID); err != nil {
		t.Fatalf("insert gsc_connection: %v", err)
	}
	for _, d := range []string{"2026-03-03", "2026-09-01"} {
		if _, err := c.DB().Exec(`INSERT INTO gsc_daily (site_id, date, clicks, impressions, ctr, position) VALUES ($1, $2::date, 1, 10, 0.1, 3)`, site.ID, d); err != nil {
			t.Fatalf("insert gsc_daily: %v", err)
		}
	}
	for _, d := range []string{"2026-04-01", "2026-09-10"} {
		if _, err := c.DB().Exec(`INSERT INTO bing_daily (site_id, date) VALUES ($1, $2::date)`, site.ID, d); err != nil {
			t.Fatalf("insert bing_daily: %v", err)
		}
	}
	for _, d := range []string{"2026-03-07", "2026-09-20"} {
		if _, err := c.DB().Exec(`INSERT INTO bunny_data (site_id, date) VALUES ($1, $2::date)`, site.ID, d); err != nil {
			t.Fatalf("insert bunny_data: %v", err)
		}
	}
	var monitorID string
	if err := c.DB().QueryRow(`INSERT INTO uptime_monitors (site_id, name, url) VALUES ($1, 'm', 'https://example.com') RETURNING id`, site.ID).Scan(&monitorID); err != nil {
		t.Fatalf("insert uptime monitor: %v", err)
	}
	for _, d := range []string{"2026-03-30", "2026-09-25"} {
		if _, err := c.DB().Exec(`INSERT INTO uptime_daily_stats (monitor_id, date) VALUES ($1, $2::date)`, monitorID, d); err != nil {
			t.Fatalf("insert uptime_daily_stats: %v", err)
		}
	}

	w, err := c.GetSiteDataWindows(ctx, site, now)
	if err != nil {
		t.Fatalf("GetSiteDataWindows: %v", err)
	}

	eventsFrom, today := day(first, loc), day(now, loc)
	wantWindow(t, w, database.SurfaceDashboard, eventsFrom, today)
	wantWindow(t, w, database.SurfacePages, eventsFrom, today)
	wantWindow(t, w, database.SurfaceFunnels, eventsFrom, today)
	visitorsFrom := eventsFrom
	if f := day(database.VisitorRangeFloor(site, now), loc); f > visitorsFrom {
		visitorsFrom = f
	}
	wantWindow(t, w, database.SurfaceVisitors, visitorsFrom, today)
	wantReason(t, w, database.SurfaceDashboard, database.FromFirstData)
	if visitorsFrom != eventsFrom {
		wantReason(t, w, database.SurfaceVisitors, database.FromVisitorIdentity)
	} else {
		wantReason(t, w, database.SurfaceVisitors, database.FromFirstData)
	}
	wantWindow(t, w, database.SurfaceJourneys, flowsFrom, day(now.AddDate(0, 0, -1), loc))
	wantWindow(t, w, database.SurfaceSearch, "2026-03-03", "2026-09-01")
	wantWindow(t, w, database.SurfaceSearchBing, "2026-04-01", "2026-09-10")
	wantWindow(t, w, database.SurfaceCDN, "2026-03-07", "2026-09-20")
	wantWindow(t, w, database.SurfaceUptime, "2026-03-30", "2026-09-25")
}

// TestSiteDataWindowsRetentionClampsTheFloor: on a six-month site the window starts at
// the purge's cutoff even while older rows still exist (the purge runs daily), so the
// switcher never promises a day the next purge takes away.
//
// MUTATION CHECK: drop the RetentionFloorDay raise and `from` becomes the old event's day.
func TestSiteDataWindowsRetentionClampsTheFloor(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, c, 9)
	now := time.Now()
	site := windowSite(t, c, "UTC", 6)
	insertEvent(t, c, site.ID, now.AddDate(0, -8, 0), "pageview", false)

	w, err := c.GetSiteDataWindows(context.Background(), site, now)
	if err != nil {
		t.Fatalf("GetSiteDataWindows: %v", err)
	}
	wantWindow(t, w, database.SurfaceDashboard, database.RetentionFloorDay(site, now), day(now, time.UTC))
	// The switcher says "this site keeps 6 months" only because the server says why.
	wantReason(t, w, database.SurfaceDashboard, database.FromRetention)
	// On a six-month site the retention cutoff is later than the 26-08 identity epoch
	// from late Feb 2027; before that the visitors floor is the epoch — either way the
	// reason must name which one won.
	if v := w[database.SurfaceVisitors]; v == nil || (v.FromReason != database.FromRetention && v.FromReason != database.FromVisitorIdentity) {
		t.Errorf("visitors from_reason = %+v, want retention or visitor_identity", v)
	}
}

// TestSiteDataWindowsSearchFollowsTheBackfillGate: before the gsc_daily backfill
// watermark the Search page reads the legacy gsc_data, and so must its window — a
// partial gsc_daily must never define it (CLAUDE.md, the gsc_daily gate).
//
// MUTATION CHECK: always read gsc_daily and this reports the partial table's span.
func TestSiteDataWindowsSearchFollowsTheBackfillGate(t *testing.T) {
	c := dbtesting.OpenDB(t)
	now := time.Now()
	site := windowSite(t, c, "UTC", 36)
	if _, err := c.DB().Exec(`
		INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens)
		VALUES ($1, $2, 'a@example.com', 'sc-domain:example.com', '\x00')`, site.ID, *site.OrganizationID); err != nil {
		t.Fatalf("insert gsc_connection: %v", err)
	}
	if _, err := c.DB().Exec(`INSERT INTO gsc_daily (site_id, date, clicks, impressions, ctr, position) VALUES ($1, '2026-09-01', 1, 10, 0.1, 3)`, site.ID); err != nil {
		t.Fatalf("insert gsc_daily: %v", err)
	}
	for _, d := range []string{"2026-02-10", "2026-08-30"} {
		if _, err := c.DB().Exec(`INSERT INTO gsc_data (site_id, date, query, page) VALUES ($1, $2::date, 'q', '/')`, site.ID, d); err != nil {
			t.Fatalf("insert gsc_data: %v", err)
		}
	}
	w, err := c.GetSiteDataWindows(context.Background(), site, now)
	if err != nil {
		t.Fatalf("GetSiteDataWindows: %v", err)
	}
	wantWindow(t, w, database.SurfaceSearch, "2026-02-10", "2026-08-30")
}

// TestSiteDataWindowsNoDataIsNil: a brand-new site has NO window anywhere — nil, never
// a window that ends today, so the switcher greys nothing on a site with nothing yet.
func TestSiteDataWindowsNoDataIsNil(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := windowSite(t, c, "UTC", 6)
	w, err := c.GetSiteDataWindows(context.Background(), site, time.Now())
	if err != nil {
		t.Fatalf("GetSiteDataWindows: %v", err)
	}
	for _, s := range database.AllSurfaces {
		wantWindow(t, w, s, "", "")
	}
	if len(w) != len(database.AllSurfaces) {
		t.Errorf("window reports %d surfaces, want every one of %d (nil where empty)", len(w), len(database.AllSurfaces))
	}
}

// journeysReadOnlyResolver turns the journeys_read surface on and leaves every other surface off.
type journeysReadOnlyResolver struct{}

func (journeysReadOnlyResolver) ModeFor(surface string) config.CHReadMode {
	if surface == database.CHJourneysReadSurface {
		return config.CHReadOn
	}
	return config.CHReadOff
}
func (journeysReadOnlyResolver) Available() bool       { return true }
func (journeysReadOnlyResolver) ShadowSample() float64 { return 0 }

// routeJourneysFloor installs arm as the Journeys floor's ClickHouse arm with the surface on, for
// the test.
func routeJourneysFloor(t *testing.T, arm database.JourneyFirstDayCHArm) {
	t.Helper()
	database.SetCHReadModeResolver(journeysReadOnlyResolver{})
	database.SetJourneyFirstDayCHArm(arm)
	t.Cleanup(func() {
		database.SetJourneyFirstDayCHArm(nil)
		database.SetCHReadModeResolver(nil)
	})
}

// TestSiteDataWindowsJourneysFloorIsClickHouseOnly: the Journeys floor has no Postgres
// implementation (session_flows is retired). With journeys_read on, the arm's answer is the window
// and its error fails the windows, as any analytics read error does; with the surface not on — a
// deployment that stores Journeys nowhere, the only state cmd/server allows it in — Journeys get
// no window and every other surface still gets its own.
//
// MUTATION CHECKS: GetSiteDataWindows returning ErrJourneysNotOnPostgres instead of mapping it
// fails the "not on" case (no windows at all); mapping EVERY floor error to no window fails the
// "on, ClickHouse refused" case; a Postgres leaf that answers no window without the classified
// error is caught by TestJourneysNotOnPostgresIsAClassifiedErrorNeverAnAnswer.
func TestSiteDataWindowsJourneysFloorIsClickHouseOnly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, c, 1)
	ctx := context.Background()
	now := time.Now()
	site := windowSite(t, c, "UTC", 0)
	insertEvent(t, c, site.ID, now.Add(-48*time.Hour), "pageview", false)

	// Not on: no Journeys window, the others intact.
	w, err := c.GetSiteDataWindows(ctx, site, now)
	if err != nil {
		t.Fatalf("GetSiteDataWindows with journeys_read not on: %v", err)
	}
	if w[database.SurfaceJourneys] != nil {
		t.Errorf("journeys window with no Journeys store = %+v, want none", *w[database.SurfaceJourneys])
	}
	if w[database.SurfaceDashboard] == nil {
		t.Error("the dashboard lost its window because Journeys have none")
	}

	// On: the arm's day; its error fails the windows.
	floor := day(now.AddDate(0, 0, -5), time.UTC)
	refuse := false
	routeJourneysFloor(t, func(context.Context, string) (string, bool, error) {
		if refuse {
			return "", false, errors.New("clickhouse refused")
		}
		return floor, true, nil
	})
	w, err = c.GetSiteDataWindows(ctx, site, now)
	if err != nil {
		t.Fatalf("GetSiteDataWindows with journeys_read on: %v", err)
	}
	wantWindow(t, w, database.SurfaceJourneys, floor, day(now.AddDate(0, 0, -1), time.UTC))
	refuse = true
	if _, err := c.GetSiteDataWindows(ctx, site, now); err == nil {
		t.Error("a refused ClickHouse floor read was answered as a window")
	}
}

// TestJourneysNotOnPostgresIsAClassifiedErrorNeverAnAnswer: the Postgres leaf every Journeys read
// is routed to when the surface is not on answers the classified error, never an empty value
// (which would read as "no journeys").
func TestJourneysNotOnPostgresIsAClassifiedErrorNeverAnAnswer(t *testing.T) {
	got, err := database.JourneysNotOnPostgres[[]*database.EntryPoint](context.Background())
	if !errors.Is(err, database.ErrJourneysNotOnPostgres) || got != nil {
		t.Fatalf("JourneysNotOnPostgres = (%v, %v), want (nil, ErrJourneysNotOnPostgres)", got, err)
	}
}
