package database_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The monitoring-on-by-default rule (monitoring_default.go): the job's selection and the dashboard's read are built
// from one "no row yet" predicate, and both switch-on writes re-check it, so a row (enabled or disabled) is never
// overridden. Self-skip without TEST_DATABASE_URL (dbtesting.OpenDB). Named in
// ci/selectors/test/integration/internal/database/monitoring-on-by-default.txt, or CI never runs them.

// mdExec runs one fixture statement and fails the test when it does not run.
func mdExec(t *testing.T, c *database.Client, query string, args ...any) {
	t.Helper()
	if _, err := c.DB().Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// mdSiteWithFirstEvent seeds a site of org that has sent its first event an hour ago.
func mdSiteWithFirstEvent(t *testing.T, c *database.Client, org string) *database.Site {
	t.Helper()
	s := dbtesting.SeedSite(t, c, org)
	mdExec(t, c, `UPDATE sites SET first_event_at = NOW() - interval '1 hour', last_event_at = NOW() WHERE id = $1`, s.ID)
	return s
}

func mdDisabledMonitor(t *testing.T, c *database.Client, siteID string) {
	t.Helper()
	mdExec(t, c, `INSERT INTO uptime_monitors (site_id, name, url, enabled) VALUES ($1, 'switched off', 'https://off.example', false)`, siteID)
}

func mdCandidates(t *testing.T, c *database.Client) map[string]database.MonitoringDefaultSite {
	t.Helper()
	list, err := c.ListMonitoringDefaultCandidates(context.Background())
	if err != nil {
		t.Fatalf("ListMonitoringDefaultCandidates: %v", err)
	}
	out := map[string]database.MonitoringDefaultSite{}
	for _, s := range list {
		out[s.ID] = s
	}
	return out
}

func mdRead(t *testing.T, c *database.Client, siteID string) *database.MonitoringDefaultSite {
	t.Helper()
	s, err := c.GetSiteMonitoringDefault(context.Background(), siteID)
	if err != nil {
		t.Fatalf("GetSiteMonitoringDefault(%s): %v", siteID, err)
	}
	return s
}

// TestMonitoringDefaultOneRuleForTheJobAndTheScreen: the job's candidates and the dashboard's read agree, site by site,
// on what nobody has set up. A disabled monitor or a disabled performance row is somebody's decision; a site that has
// not sent its first event is no candidate yet but the screen says both turn on by themselves (live only); a deleted
// site and a site with no team are never candidates.
//
// MUTATION CHECK: make uptimeUnsetSQL count enabled monitors only (WHERE ... AND enabled) and the disabled-monitor site
// reads unset in both; drop `first_event_at IS NOT NULL` and the waiting site is a candidate; drop `deleted_at IS NULL`
// and the deleted site is read and listed.
func TestMonitoringDefaultOneRuleForTheJobAndTheScreen(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)

	fresh := mdSiteWithFirstEvent(t, c, org)
	monitorOff := mdSiteWithFirstEvent(t, c, org)
	mdDisabledMonitor(t, c, monitorOff.ID)
	performanceOff := mdSiteWithFirstEvent(t, c, org)
	mdExec(t, c, `INSERT INTO performance_config (site_id, enabled, frequency) VALUES ($1, false, 'daily')`, performanceOff.ID)
	decided := mdSiteWithFirstEvent(t, c, org)
	mdExec(t, c, `INSERT INTO uptime_monitors (site_id, name, url) VALUES ($1, 'on', 'https://on.example')`, decided.ID)
	mdExec(t, c, `INSERT INTO performance_config (site_id, enabled, frequency) VALUES ($1, true, 'monthly')`, decided.ID)
	waiting := dbtesting.SeedSite(t, c, org) // no first event yet
	deleted := mdSiteWithFirstEvent(t, c, org)
	mdExec(t, c, `UPDATE sites SET deleted_at = NOW() WHERE id = $1`, deleted.ID)
	teamless := uuid.NewString()
	mdExec(t, c, `INSERT INTO sites (id, user_id, domain, name, slug, first_event_at) VALUES ($1, $2, $3, 'No team', $4, NOW())`,
		teamless, uuid.NewString(), "test-"+teamless+".example.com", "test-"+teamless)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM sites WHERE id = $1`, teamless) })

	candidates := mdCandidates(t, c)
	for _, tc := range []struct {
		name                    string
		id                      string
		candidate               bool
		uptimeUnset, perfUnset  bool
		read                    bool // GetSiteMonitoringDefault returns it
		firstEvent              bool
		liveUptime, livePerform bool // TurnsOnByItself(live)
	}{
		{"no rows", fresh.ID, true, true, true, true, true, false, false},
		{"a disabled monitor", monitorOff.ID, true, false, true, true, true, false, false},
		{"a disabled performance row", performanceOff.ID, true, true, false, true, true, false, false},
		{"both set up", decided.ID, false, false, false, true, true, false, false},
		{"no first event yet", waiting.ID, false, true, true, true, false, true, true},
		{"deleted", deleted.ID, false, false, false, false, false, false, false},
	} {
		got, listed := candidates[tc.id]
		if listed != tc.candidate {
			t.Errorf("%s: candidate %v, want %v", tc.name, listed, tc.candidate)
		}
		if listed && (got.UptimeUnset != tc.uptimeUnset || got.PerformanceUnset != tc.perfUnset || got.OrganizationID != org ||
			got.FirstEventAt == nil || got.Domain == "") {
			t.Errorf("%s: candidate %+v, want uptime unset %v, performance unset %v, org %s", tc.name, got, tc.uptimeUnset, tc.perfUnset, org)
		}
		read := mdRead(t, c, tc.id)
		if (read != nil) != tc.read {
			t.Fatalf("%s: read %+v, want read %v", tc.name, read, tc.read)
		}
		if read == nil {
			continue
		}
		if read.UptimeUnset != tc.uptimeUnset || read.PerformanceUnset != tc.perfUnset || (read.FirstEventAt != nil) != tc.firstEvent {
			t.Errorf("%s: the screen reads %+v; the job's rule says uptime unset %v, performance unset %v, first event %v",
				tc.name, read, tc.uptimeUnset, tc.perfUnset, tc.firstEvent)
		}
		if listed && (got.UptimeUnset != read.UptimeUnset || got.PerformanceUnset != read.PerformanceUnset) {
			t.Errorf("%s: the job and the screen disagree: %+v and %+v", tc.name, got, read)
		}
		u, p := read.TurnsOnByItself(true)
		if u != tc.liveUptime || p != tc.livePerform {
			t.Errorf("%s: turns on by itself (live) %v/%v, want %v/%v", tc.name, u, p, tc.liveUptime, tc.livePerform)
		}
		if u, p := read.TurnsOnByItself(false); u || p {
			t.Errorf("%s: in shadow nothing turns on by itself, got %v/%v", tc.name, u, p)
		}
	}
	if _, listed := candidates[teamless]; listed {
		t.Error("a site with no team is a candidate; the beta is evaluated per team")
	}
	if s := mdRead(t, c, uuid.NewString()); s != nil {
		t.Errorf("an unknown site reads %+v, want nil", s)
	}
}

// TestMonitoringDefaultLeavesTheDemoSiteAlone: the demo site's monitor and performance checks are its generator's. It is
// never a candidate, the screen's read leaves it out, and neither write of the job touches it.
// MUTATION CHECK: drop `AND NOT s.is_demo` from monitoringDefaultSelect and the demo site is listed and read.
func TestMonitoringDefaultLeavesTheDemoSiteAlone(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	ordinary := mdSiteWithFirstEvent(t, c, org)
	demo := dbtesting.SeedDemoSite(t, c, org)
	mdExec(t, c, `UPDATE sites SET first_event_at = NOW() - interval '1 hour' WHERE id = $1`, demo.ID)

	candidates := mdCandidates(t, c)
	if _, ok := candidates[ordinary.ID]; !ok {
		t.Error("the ordinary site in the same state is not a candidate (the control)")
	}
	if _, ok := candidates[demo.ID]; ok {
		t.Error("the demo site is a candidate")
	}
	if s := mdRead(t, c, demo.ID); s != nil {
		t.Errorf("the demo site is read: %+v", s)
	}
	ctx := context.Background()
	if got, err := c.SwitchOnSiteUptime(ctx, demo.ID, database.UptimeByDefault); err != nil || got != database.UptimeSwitchNoSite {
		t.Errorf("uptime on the demo site: %q, %v; want no_site", got, err)
	}
	if on, err := c.SwitchOnSitePerformanceByDefault(ctx, demo.ID, time.Now().Add(time.Hour)); err != nil || on {
		t.Errorf("performance on the demo site: %v, %v; want false", on, err)
	}
	var monitors, configs int
	if err := c.DB().QueryRow(`SELECT (SELECT count(*) FROM uptime_monitors WHERE site_id = $1), (SELECT count(*) FROM performance_config WHERE site_id = $1)`,
		demo.ID).Scan(&monitors, &configs); err != nil {
		t.Fatal(err)
	}
	if monitors != 0 || configs != 0 {
		t.Errorf("the job wrote %d monitors and %d performance rows for the demo site", monitors, configs)
	}
}

type mdMonitor struct {
	name, url                   string
	interval, expected, timeout int
	enabled                     bool
}

func mdMonitors(t *testing.T, c *database.Client, siteID string) []mdMonitor {
	t.Helper()
	rows, err := c.DB().Query(`SELECT name, url, check_interval_seconds, expected_status_code, timeout_seconds, enabled
		FROM uptime_monitors WHERE site_id = $1 ORDER BY created_at, id`, siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []mdMonitor
	for rows.Next() {
		var m mdMonitor
		if err := rows.Scan(&m.name, &m.url, &m.interval, &m.expected, &m.timeout, &m.enabled); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func mdUptimeEnabled(t *testing.T, c *database.Client, siteID string) bool {
	t.Helper()
	var on bool
	if err := c.DB().QueryRow(`SELECT uptime_enabled FROM sites WHERE id = $1`, siteID).Scan(&on); err != nil {
		t.Fatal(err)
	}
	return on
}

func mdDomain(t *testing.T, c *database.Client, siteID string) string {
	t.Helper()
	var d string
	if err := c.DB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, siteID).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestSwitchOnSiteUptimeByDefaultNeverOverrides: the job creates the toggle's default monitor (the homepage over https,
// 300 s, 200, 30 s, enabled) and sets uptime_enabled, once; a site with a monitor of any kind is left exactly as it is,
// uptime_enabled included; a deleted or unknown site is left alone.
//
// MUTATION CHECK: drop the uptimeUnsetSQL re-check (or treat a disabled monitor as unset) and the switched-off monitor
// is joined by a second one; change a default in insertDefaultUptimeMonitorTx and the defaults assertion goes red.
func TestSwitchOnSiteUptimeByDefaultNeverOverrides(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)

	fresh := mdSiteWithFirstEvent(t, c, org)
	got, err := c.SwitchOnSiteUptime(ctx, fresh.ID, database.UptimeByDefault)
	if err != nil || got != database.UptimeSwitchCreated {
		t.Fatalf("a site with no monitor: %q, %v; want created", got, err)
	}
	domain := mdDomain(t, c, fresh.ID)
	want := []mdMonitor{{name: domain, url: "https://" + domain, interval: 300, expected: 200, timeout: 30, enabled: true}}
	if m := mdMonitors(t, c, fresh.ID); len(m) != 1 || m[0] != want[0] {
		t.Errorf("monitors %+v, want the toggle's default %+v", m, want)
	}
	if !mdUptimeEnabled(t, c, fresh.ID) {
		t.Error("uptime_enabled is false after the job switched uptime on")
	}
	if got, err := c.SwitchOnSiteUptime(ctx, fresh.ID, database.UptimeByDefault); err != nil || got != database.UptimeSwitchKept {
		t.Errorf("a second switch: %q, %v; want kept", got, err)
	}
	if m := mdMonitors(t, c, fresh.ID); len(m) != 1 {
		t.Errorf("a second switch left %d monitors", len(m))
	}

	off := mdSiteWithFirstEvent(t, c, org)
	mdDisabledMonitor(t, c, off.ID)
	if got, err := c.SwitchOnSiteUptime(ctx, off.ID, database.UptimeByDefault); err != nil || got != database.UptimeSwitchKept {
		t.Errorf("a site with a disabled monitor: %q, %v; want kept", got, err)
	}
	if m := mdMonitors(t, c, off.ID); len(m) != 1 || m[0].enabled || m[0].name != "switched off" {
		t.Errorf("the switched-off monitor was touched: %+v", m)
	}
	if mdUptimeEnabled(t, c, off.ID) {
		t.Error("uptime_enabled was set on a site whose monitor somebody switched off")
	}

	deleted := mdSiteWithFirstEvent(t, c, org)
	mdExec(t, c, `UPDATE sites SET deleted_at = NOW() WHERE id = $1`, deleted.ID)
	for _, id := range []string{deleted.ID, uuid.NewString()} {
		if got, err := c.SwitchOnSiteUptime(ctx, id, database.UptimeByDefault); err != nil || got != database.UptimeSwitchNoSite {
			t.Errorf("%s: %q, %v; want no_site", id, got, err)
		}
	}
	if m := mdMonitors(t, c, deleted.ID); len(m) != 0 {
		t.Errorf("a deleted site got %d monitors", len(m))
	}
}

// TestSwitchOnSiteUptimeByPersonIsTheToggle: the toggle's rule through the shared switch: no monitor gets the default
// one, a disabled monitor is enabled again (never a second one), an enabled one is kept; uptime_enabled is set each time.
//
// MUTATION CHECK: create a monitor whatever the site has and the re-enable case finds two; skip the UPDATE and it stays
// disabled.
func TestSwitchOnSiteUptimeByPersonIsTheToggle(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	s := dbtesting.SeedSite(t, c, org) // a person may switch uptime on before the first event

	if got, err := c.SwitchOnSiteUptime(ctx, s.ID, database.UptimeByPerson); err != nil || got != database.UptimeSwitchCreated {
		t.Fatalf("no monitor: %q, %v; want created", got, err)
	}
	domain := mdDomain(t, c, s.ID)
	if m := mdMonitors(t, c, s.ID); len(m) != 1 ||
		m[0] != (mdMonitor{name: domain, url: "https://" + domain, interval: 300, expected: 200, timeout: 30, enabled: true}) {
		t.Errorf("monitors %+v, want the default one", m)
	}
	mdExec(t, c, `UPDATE uptime_monitors SET enabled = false WHERE site_id = $1`, s.ID)
	mdExec(t, c, `UPDATE sites SET uptime_enabled = false WHERE id = $1`, s.ID)
	if got, err := c.SwitchOnSiteUptime(ctx, s.ID, database.UptimeByPerson); err != nil || got != database.UptimeSwitchReenabled {
		t.Errorf("a disabled monitor: %q, %v; want reenabled", got, err)
	}
	if m := mdMonitors(t, c, s.ID); len(m) != 1 || !m[0].enabled {
		t.Errorf("after enabling again: %+v, want the one monitor, enabled", m)
	}
	if !mdUptimeEnabled(t, c, s.ID) {
		t.Error("uptime_enabled is false after a person switched uptime on")
	}
	if got, err := c.SwitchOnSiteUptime(ctx, s.ID, database.UptimeByPerson); err != nil || got != database.UptimeSwitchKept {
		t.Errorf("an enabled monitor: %q, %v; want kept", got, err)
	}
	if _, err := c.SwitchOnSiteUptime(ctx, uuid.NewString(), database.UptimeByPerson); err == nil {
		t.Error("a person switching uptime on for a site that does not exist must fail")
	}
}

// TestSwitchOnSiteUptimeConcurrentSwitchesCreateOneMonitor: the job and the toggle switching the same site at the same
// moment create one monitor between them: the site's row lock serialises them and the second finds the first's monitor.
//
// MUTATION CHECK: drop FOR NO KEY UPDATE from the lock statement and the racing switches create several monitors.
func TestSwitchOnSiteUptimeConcurrentSwitchesCreateOneMonitor(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	for round := 0; round < 5; round++ {
		s := mdSiteWithFirstEvent(t, c, org)
		var wg sync.WaitGroup
		start := make(chan struct{})
		results := make(chan database.UptimeSwitchOn, 8)
		for i := 0; i < 8; i++ {
			by := database.UptimeByDefault
			if i%2 == 1 {
				by = database.UptimeByPerson
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got, err := c.SwitchOnSiteUptime(context.Background(), s.ID, by)
				if err != nil {
					t.Errorf("switch: %v", err)
				}
				results <- got
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		created := 0
		for r := range results {
			if r == database.UptimeSwitchCreated {
				created++
			}
		}
		if m := mdMonitors(t, c, s.ID); len(m) != 1 || created != 1 {
			t.Fatalf("round %d: %d monitors, %d switches reported created; want exactly one", round, len(m), created)
		}
	}
}

// TestSwitchOnSitePerformanceByDefaultNeverOverrides: a site with no performance row gets one, enabled, weekly, first
// check at the given time; a row of any kind is left exactly as it is; a deleted site gets nothing.
//
// MUTATION CHECK: turn the write into an upsert (ON CONFLICT DO UPDATE) and the switched-off daily row is rewritten;
// write 'daily' and the frequency assertion goes red.
func TestSwitchOnSitePerformanceByDefaultNeverOverrides(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	at := time.Now().Add(3 * time.Hour).UTC().Truncate(time.Second)

	type row struct {
		enabled   bool
		frequency string
		next      *time.Time
	}
	read := func(siteID string) *row {
		t.Helper()
		var r row
		err := c.DB().QueryRow(`SELECT enabled, frequency, next_check_at FROM performance_config WHERE site_id = $1`, siteID).
			Scan(&r.enabled, &r.frequency, &r.next)
		if err != nil {
			return nil
		}
		return &r
	}

	fresh := mdSiteWithFirstEvent(t, c, org)
	if on, err := c.SwitchOnSitePerformanceByDefault(ctx, fresh.ID, at); err != nil || !on {
		t.Fatalf("a site with no row: %v, %v; want switched on", on, err)
	}
	if r := read(fresh.ID); r == nil || !r.enabled || r.frequency != "weekly" || r.next == nil || !r.next.Equal(at) {
		t.Errorf("row %+v, want enabled, weekly, first check at %s", r, at)
	}
	if on, err := c.SwitchOnSitePerformanceByDefault(ctx, fresh.ID, at.Add(time.Hour)); err != nil || on {
		t.Errorf("a second switch: %v, %v; want false", on, err)
	}
	if r := read(fresh.ID); r == nil || !r.next.Equal(at) {
		t.Errorf("a second switch moved the first check: %+v", r)
	}

	off := mdSiteWithFirstEvent(t, c, org)
	mdExec(t, c, `INSERT INTO performance_config (site_id, enabled, frequency) VALUES ($1, false, 'daily')`, off.ID)
	if on, err := c.SwitchOnSitePerformanceByDefault(ctx, off.ID, at); err != nil || on {
		t.Errorf("a switched-off row: %v, %v; want false", on, err)
	}
	if r := read(off.ID); r == nil || r.enabled || r.frequency != "daily" || r.next != nil {
		t.Errorf("the switched-off row was touched: %+v", r)
	}

	deleted := mdSiteWithFirstEvent(t, c, org)
	mdExec(t, c, `UPDATE sites SET deleted_at = NOW() WHERE id = $1`, deleted.ID)
	if on, err := c.SwitchOnSitePerformanceByDefault(ctx, deleted.ID, at); err != nil || on {
		t.Errorf("a deleted site: %v, %v; want false", on, err)
	}
	if r := read(deleted.ID); r != nil {
		t.Errorf("a deleted site got a row: %+v", r)
	}
	if _, err := c.SwitchOnSitePerformanceByDefault(ctx, fresh.ID, time.Time{}); err == nil {
		t.Error("a missing first check time must be refused")
	}
}
