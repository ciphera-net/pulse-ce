package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The three reads behind Warden's Sites page (GET /internal/admin/sites; package sitefleet). Each test keeps only its
// own sites from the fleet-wide answer: the database is shared with every other DB-backed test.

// TestListAdminSiteRows reads every live site with the columns its install state is computed from, and agrees with the
// team page's own read of the same sites.
//
// MUST FAIL ON: a soft-deleted site listed; a site with no team dropped (it has no team to join from) or given one;
// the event times or the quiet threshold not read (every site would read never installed, or be judged on the longest
// wait); a punycode domain left undecoded for a person or decoded in the value; the demo flag lost; an install state
// that differs from the one the team page shows for the same site.
func TestListAdminSiteRows(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	first, last := now.Add(-40*24*time.Hour), now.Add(-30*time.Hour)

	team := dbtesting.SeedOrg(t, db)
	// Quiet 30 hours against its own 36: receiving.
	live := dbtesting.SeedSite(t, db, team)
	exec(`UPDATE sites SET first_event_at = $2, last_event_at = $3, quiet_after_hours = 36 WHERE id = $1`, live.ID, first, last)
	// Quiet 30 hours against its own 24: stalled.
	quick := dbtesting.SeedSite(t, db, team)
	exec(`UPDATE sites SET first_event_at = $2, last_event_at = $3, quiet_after_hours = 24 WHERE id = $1`, quick.ID, first, last)
	idn := dbtesting.SeedSite(t, db, team)
	idnDomain := "xn--mller-kva.test-" + idn.ID + ".example"
	exec(`UPDATE sites SET domain = $2 WHERE id = $1`, idn.ID, idnDomain)
	orgless := dbtesting.SeedSite(t, db, team)
	exec(`UPDATE sites SET organization_id = NULL WHERE id = $1`, orgless.ID)
	gone := dbtesting.SeedSite(t, db, team)
	exec(`UPDATE sites SET deleted_at = now(), last_event_at = now() WHERE id = $1`, gone.ID)
	demoTeam := dbtesting.SeedOrg(t, db)
	demo := dbtesting.SeedDemoSite(t, db, demoTeam)

	rows, err := db.ListAdminSiteRows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]database.AdminSiteRow{}
	for _, r := range rows {
		got[r.ID] = r
	}

	r, ok := got[live.ID]
	if !ok {
		t.Fatal("the live site is missing")
	}
	if r.OrganizationID == nil || *r.OrganizationID != team || r.IsDemo || r.FirstEventAt == nil || !r.FirstEventAt.Equal(first) ||
		r.LastEventAt == nil || !r.LastEventAt.Equal(last) || r.QuietAfterHours == nil || *r.QuietAfterHours != 36 ||
		r.DisplayDomain != r.Domain || r.CreatedAt.IsZero() {
		t.Errorf("live site %+v", r)
	}
	if r := got[idn.ID]; r.Domain != idnDomain || r.DisplayDomain != "müller.test-"+idn.ID+".example" {
		t.Errorf("internationalised site: domain %q display %q", r.Domain, r.DisplayDomain)
	}
	if r, ok := got[orgless.ID]; !ok || r.OrganizationID != nil {
		t.Errorf("a site with no team: present %t organization %v; want present with none", ok, r.OrganizationID)
	}
	if _, ok := got[gone.ID]; ok {
		t.Error("a soft-deleted site is listed")
	}
	if r, ok := got[demo.ID]; !ok || !r.IsDemo {
		t.Errorf("the demo site: present %t demo %t", ok, r.IsDemo)
	}
	if r := got[orgless.ID]; r.FirstEventAt != nil || r.LastEventAt != nil || r.QuietAfterHours != nil {
		t.Errorf("a site that never sent an event: %+v; want no times and no threshold", r)
	}

	// The team page reads whole sites (GET /internal/admin/orgs/:id); every site it lists must read the same here.
	teamSites, err := db.ListSitesByOrganizationID(ctx, team)
	if err != nil {
		t.Fatal(err)
	}
	if len(teamSites) == 0 {
		t.Fatal("the team page lists none of the team's sites")
	}
	for _, s := range teamSites {
		r, ok := got[s.ID]
		if !ok {
			t.Errorf("%s is on the team page and missing here", s.ID)
			continue
		}
		if mine, theirs := database.InstallStatusAt(r.FirstEventAt, r.LastEventAt, r.QuietAfterHours, now), s.DeriveInstallStatus(now); mine != theirs {
			t.Errorf("%s: install state %s here, %s on the team page", s.ID, mine, theirs)
		}
	}
	if s := got[quick.ID]; database.InstallStatusAt(s.FirstEventAt, s.LastEventAt, s.QuietAfterHours, now) != database.InstallStatusStalled {
		t.Error("a site quiet past its own 24 hours is not stalled")
	}
	if s := got[live.ID]; database.InstallStatusAt(s.FirstEventAt, s.LastEventAt, s.QuietAfterHours, now) != database.InstallStatusActive {
		t.Error("a site quiet inside its own 36 hours is not receiving")
	}
}

// TestListAdminSiteMonitors reads every monitor of every live site with its open episode.
//
// MUST FAIL ON: a deleted site's monitor listed; an open episode not joined (every outage undated) or a closed one
// joined (a monitor that recovered dated by its old outage, or listed twice); a paused monitor's flag or last status
// lost; a site's monitors out of their canonical (name) order.
func TestListAdminSiteMonitors(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	team := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, team)
	gone := dbtesting.SeedSite(t, db, team)

	monitor := func(siteID, name string, enabled bool, status string, checked *time.Time) string {
		id := uuid.New().String()
		exec(`INSERT INTO uptime_monitors (id, site_id, name, url, enabled, last_status, last_checked_at)
			VALUES ($1, $2, $3, 'https://example.invalid', $4, $5, $6)`, id, siteID, name, enabled, status, checked)
		return id
	}
	checked := now.Add(-2 * time.Minute)
	down := monitor(site.ID, "b-web", true, "down", &checked)
	paused := monitor(site.ID, "a-api", false, "up", nil)
	monitor(gone.ID, "c-gone", true, "down", &checked)
	// b-web: an old outage, closed, and the current one, open since 40 minutes ago.
	openSince := now.Add(-40 * time.Minute)
	exec(`INSERT INTO uptime_incidents (monitor_id, started_at, ended_at, status) VALUES ($1, $2, $3, 'down')`,
		down, now.Add(-30*time.Hour), now.Add(-29*time.Hour))
	exec(`INSERT INTO uptime_incidents (monitor_id, started_at, status) VALUES ($1, $2, 'down')`, down, openSince)
	// a-api: only a closed episode.
	exec(`INSERT INTO uptime_incidents (monitor_id, started_at, ended_at, status) VALUES ($1, $2, $3, 'inconclusive')`,
		paused, now.Add(-5*time.Hour), now.Add(-4*time.Hour))
	exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, gone.ID)

	all, err := db.ListAdminSiteMonitors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mine []database.AdminSiteMonitor
	for _, m := range all {
		switch m.SiteID {
		case site.ID:
			mine = append(mine, m)
		case gone.ID:
			t.Errorf("a deleted site's monitor is listed: %+v", m)
		}
	}
	if len(mine) != 2 || mine[0].ID != paused || mine[1].ID != down {
		t.Fatalf("monitors %+v; want a-api then b-web, once each", mine)
	}
	a, b := mine[0], mine[1]
	if a.Enabled || a.LastStatus != "up" || a.LastCheckedAt != nil || a.OpenStatus != nil || a.OpenSince != nil {
		t.Errorf("paused monitor %+v; want switched off, last up, never checked, and no open episode (its only one is closed)", a)
	}
	if !b.Enabled || b.LastStatus != "down" || b.LastCheckedAt == nil || !b.LastCheckedAt.Equal(checked) ||
		b.OpenStatus == nil || *b.OpenStatus != "down" || b.OpenSince == nil || !b.OpenSince.Equal(openSince) {
		t.Errorf("down monitor %+v; want down since the open episode's start, checked two minutes ago", b)
	}
}

// TestListAdminSitePerformance reads the newest successful check per strategy of every live site.
//
// MUST FAIL ON: an error row read as the newest check (it has no score); an older ok check read over a newer one; one
// strategy's check given to the other; a null score read as 0; a deleted site's checks listed; a site never checked
// given a row.
func TestListAdminSitePerformance(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	team := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, team)
	never := dbtesting.SeedSite(t, db, team)
	gone := dbtesting.SeedSite(t, db, team)

	insert := func(siteID, strategy, status string, score *float32, at time.Time) {
		t.Helper()
		runs, ver := 3, "13.6.0"
		c := &database.PerformanceCheck{SiteID: siteID, Strategy: strategy, Source: database.PerformanceSourceLighthouse,
			Status: status, Runs: &runs, TriggeredBy: "scheduled", CheckedAt: at}
		if status == database.PerformanceStatusOK {
			c.LighthouseVersion, c.PerformanceScore = &ver, score
		} else {
			msg, zero := "chrome timeout", 0
			c.Error, c.Runs = &msg, &zero
		}
		if err := db.InsertPerformanceCheck(ctx, c); err != nil {
			t.Fatalf("insert %s %s check: %v", strategy, status, err)
		}
	}
	f := func(v float32) *float32 { return &v }
	insert(site.ID, "mobile", database.PerformanceStatusOK, f(72), now.Add(-48*time.Hour))
	insert(site.ID, "mobile", database.PerformanceStatusOK, f(81), now.Add(-24*time.Hour))
	insert(site.ID, "mobile", database.PerformanceStatusError, nil, now.Add(-time.Hour))
	insert(site.ID, "desktop", database.PerformanceStatusOK, nil, now.Add(-3*time.Hour))
	insert(gone.ID, "mobile", database.PerformanceStatusOK, f(55), now.Add(-time.Hour))
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}

	rows, err := db.ListAdminSitePerformance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]database.AdminSitePerformance{}
	for _, p := range rows {
		switch p.SiteID {
		case site.ID:
			if _, dup := got[p.Strategy]; dup {
				t.Errorf("two %s rows for one site", p.Strategy)
			}
			got[p.Strategy] = p
		case never.ID:
			t.Errorf("a site never checked has a row: %+v", p)
		case gone.ID:
			t.Errorf("a deleted site's check is listed: %+v", p)
		}
	}
	m, ok := got["mobile"]
	if !ok || m.Score == nil || *m.Score != 81 || !m.CheckedAt.Equal(now.Add(-24*time.Hour)) {
		t.Errorf("mobile %+v; want the newer ok check (81, a day ago), never the newer error row", m)
	}
	d, ok := got["desktop"]
	if !ok || d.Score != nil || !d.CheckedAt.Equal(now.Add(-3*time.Hour)) {
		t.Errorf("desktop %+v; want its ok check with no score, never 0", d)
	}
}
