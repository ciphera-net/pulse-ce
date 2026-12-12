package database

import (
	"context"
	"testing"
	"time"
)

// Integration tests for the demo-site fences on the platform's real jobs: the uptime checker's due
// query, the incident reconciler (its close and its open), the Lighthouse scheduler's due query, and
// the capture sweep's due query and stale count. The demo site is synthetic: the demo generator
// writes its uptime, performance and capture rows, and its .example domain resolves nowhere, so a
// real job that selected it would record it down, store error rows for it and alert about it
// (an internal note §5b, E8).
//
// Every test seeds an ordinary site and THE demo site in the SAME state and asserts both halves:
// the ordinary one is handled exactly as before, the demo one is not touched. The first half is the
// control — a fence that also swallowed an ordinary site's rows would fail it. Self-skip without
// TEST_DATABASE_URL (same contract as testDB). Named in
// ci/selectors/test/integration/internal/database/demo-fence-jobs-a.txt, or CI never runs them.

// jobsAFenceSites seeds the pair every fence test compares: an ordinary site and the demo site, in
// one org. Cleanups run last-registered first, so every row a test hangs off either site is deleted
// by a cleanup registered AFTER this call, before the site itself (seedDemoSite's contract).
func jobsAFenceSites(t *testing.T, c *Client) (ordinary, demo *Site) {
	t.Helper()
	org := seedOrg(t, c)
	return seedSite(t, c, org), seedDemoSite(t, c, org)
}

// jobsACleanup deletes rows a test hung off a site. It reports a failure instead of swallowing it:
// a row left behind on the demo site would make the site's own deletion fail, and a demo site left
// in the database makes every later test that seeds one refuse to run.
func jobsACleanup(t *testing.T, c *Client, query string, args ...any) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := c.getDB().Exec(query, args...); err != nil {
			t.Errorf("cleanup %q: %v", query, err)
		}
	})
}

// jobsAMonitor seeds an enabled, never-checked monitor on the site (so it is due) and deletes it, with
// its checks and episodes, in a cleanup that runs before the site's.
func jobsAMonitor(t *testing.T, c *Client, siteID string) *UptimeMonitor {
	t.Helper()
	m := seedUptimeMonitor(t, c, siteID)
	jobsACleanup(t, c, `DELETE FROM uptime_monitors WHERE id = $1`, m.ID)
	return m
}

// jobsAEpisode is one uptime_incidents row as the reconciler leaves it.
type jobsAEpisode struct {
	StartedAt    time.Time
	EndedAt      *time.Time
	Status       string
	FailedChecks int
}

// jobsAEpisodes reads the monitor's episodes straight from the table, oldest first.
func jobsAEpisodes(t *testing.T, c *Client, monitorID string) []jobsAEpisode {
	t.Helper()
	rows, err := c.getDB().Query(`
		SELECT started_at, ended_at, status, failed_checks
		FROM uptime_incidents WHERE monitor_id = $1 ORDER BY started_at`, monitorID)
	if err != nil {
		t.Fatalf("read episodes: %v", err)
	}
	defer rows.Close()
	var out []jobsAEpisode
	for rows.Next() {
		var e jobsAEpisode
		if err := rows.Scan(&e.StartedAt, &e.EndedAt, &e.Status, &e.FailedChecks); err != nil {
			t.Fatalf("scan episode: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read episodes: %v", err)
	}
	return out
}

// TestDemoFenceJobsAUptimeDueMonitor: the uptime checker's due query, through both arms of its due
// rule: a monitor never checked, and one checked long ago (the arm a generator-written monitor, which
// carries a last_checked_at, reaches). Each time the ordinary site's monitor is due and the demo
// site's identical monitor is not; a fence scoped into one arm only fails the other case.
// MUTATION CHECK: drop the NOT EXISTS from GetEnabledMonitorsDueForCheck and the demo monitor is
// returned.
func TestDemoFenceJobsAUptimeDueMonitor(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	ordinary, demo := jobsAFenceSites(t, c)
	mOrdinary := jobsAMonitor(t, c, ordinary.ID)
	mDemo := jobsAMonitor(t, c, demo.ID)
	dayAgo := time.Now().Add(-24 * time.Hour)

	for _, tc := range []struct {
		name        string
		lastChecked *time.Time
	}{
		{"never checked", nil},
		{"checked a day ago", &dayAgo},
	} {
		for _, id := range []string{mOrdinary.ID, mDemo.ID} {
			if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET last_checked_at = $2 WHERE id = $1`, id, tc.lastChecked); err != nil {
				t.Fatalf("%s: set last_checked_at: %v", tc.name, err)
			}
		}
		due, err := c.GetEnabledMonitorsDueForCheck(ctx)
		if err != nil {
			t.Fatalf("%s: due monitors: %v", tc.name, err)
		}
		var gotOrdinary, gotDemo bool
		for _, m := range due {
			switch m.ID {
			case mOrdinary.ID:
				gotOrdinary = true
			case mDemo.ID:
				gotDemo = true
			}
		}
		if !gotOrdinary {
			t.Errorf("%s: an enabled monitor of an ordinary site is not due: the fence must not cost an ordinary site's monitor its checks", tc.name)
		}
		if gotDemo {
			t.Errorf("%s: the demo site's monitor is due: a real check of its .example domain would record it down within minutes", tc.name)
		}
	}
}

// TestDemoFenceJobsAReconcileLeavesDemoIncidentOpen: the reconciler's CLOSE, through both arms of its
// close rule: a monitor back up, and a monitor disabled mid-outage. Each time an ordinary site's open
// episode is closed at the first confirmed-up check, and the demo site's identical episode is left
// exactly as the generator wrote it, still open, its failed_checks (set to a value no recount would
// produce) untouched. Fresh monitors per case: the first pass closes the ordinary episode.
// MUTATION CHECK: drop the NOT EXISTS from the close statement of ReconcileUptimeIncidents and the
// demo episode ends.
func TestDemoFenceJobsAReconcileLeavesDemoIncidentOpen(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	ordinary, demo := jobsAFenceSites(t, c)

	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	recovery := base.Add(10 * time.Minute)
	const written = 7 // what the episode says before the repair; a recount over these checks gives 2

	for _, tc := range []struct {
		name, monitorNow string // the monitor's state now: what makes the repair close the episode
	}{
		{"back up", `last_status = 'up'`},
		{"disabled mid-outage", `enabled = false, last_status = 'down'`},
	} {
		seed := func(siteID string) *UptimeMonitor {
			t.Helper()
			m := jobsAMonitor(t, c, siteID)
			insertCheckAt(t, c, m.ID, base, "down", "down", nil)
			insertCheckAt(t, c, m.ID, base.Add(5*time.Minute), "down", "down", nil)
			insertCheckAt(t, c, m.ID, recovery, "up", "up", intPtr(25))
			if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, base, "down", nil, nil); err != nil {
				t.Fatalf("%s: open episode: %v", tc.name, err)
			}
			if _, err := c.getDB().Exec(`UPDATE uptime_incidents SET failed_checks = $2 WHERE monitor_id = $1`, m.ID, written); err != nil {
				t.Fatalf("%s: set failed_checks: %v", tc.name, err)
			}
			// * Nothing closed the episode: the case the repair exists for.
			if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET `+tc.monitorNow+`, last_checked_at = $2 WHERE id = $1`, m.ID, recovery); err != nil {
				t.Fatalf("%s: set the monitor's state: %v", tc.name, err)
			}
			return m
		}
		mOrdinary := seed(ordinary.ID)
		mDemo := seed(demo.ID)

		if err := c.ReconcileUptimeIncidents(ctx); err != nil {
			t.Fatalf("%s: reconcile: %v", tc.name, err)
		}

		eps := jobsAEpisodes(t, c, mOrdinary.ID)
		if len(eps) != 1 {
			t.Fatalf("%s: ordinary monitor has %d episodes, want 1", tc.name, len(eps))
		}
		if eps[0].EndedAt == nil || !eps[0].EndedAt.Equal(recovery) {
			t.Errorf("%s: ordinary episode ended_at = %v, want the first confirmed-up check %v: the fence must not stop the repair for an ordinary site", tc.name, eps[0].EndedAt, recovery)
		}
		if eps[0].FailedChecks != 2 {
			t.Errorf("%s: ordinary episode failed_checks = %d, want the recount, 2", tc.name, eps[0].FailedChecks)
		}

		demoEps := jobsAEpisodes(t, c, mDemo.ID)
		if len(demoEps) != 1 {
			t.Fatalf("%s: demo monitor has %d episodes, want 1", tc.name, len(demoEps))
		}
		if demoEps[0].EndedAt != nil {
			t.Errorf("%s: demo episode ended_at = %v, want still open: the generator owns the demo site's episodes and the repair closed one", tc.name, demoEps[0].EndedAt)
		}
		if demoEps[0].FailedChecks != written {
			t.Errorf("%s: demo episode failed_checks = %d, want %d untouched: the repair rewrote a demo row", tc.name, demoEps[0].FailedChecks, written)
		}
	}
}

// TestDemoFenceJobsAReconcileOpensNoDemoIncident: the reconciler's OPEN. A monitor confirmed down
// with confirmed-bad checks and no open episode gets one, started at the first bad check of its
// current run — for an ordinary site. The demo site's identical monitor gets none.
// MUTATION CHECK: drop the NOT EXISTS from the open statement of ReconcileUptimeIncidents and the
// demo monitor gains an episode.
func TestDemoFenceJobsAReconcileOpensNoDemoIncident(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	ordinary, demo := jobsAFenceSites(t, c)

	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	badStart := base.Add(20 * time.Minute)
	seed := func(siteID string) *UptimeMonitor {
		t.Helper()
		m := jobsAMonitor(t, c, siteID)
		insertCheckAt(t, c, m.ID, base, "up", "up", intPtr(20))
		insertCheckAt(t, c, m.ID, badStart, "down", "down", nil)
		insertCheckAt(t, c, m.ID, badStart.Add(5*time.Minute), "down", "down", nil)
		// * Confirmed down, no episode: a lost upsert, the case the repair exists for.
		if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET last_status = 'down', last_checked_at = $2 WHERE id = $1`, m.ID, badStart.Add(5*time.Minute)); err != nil {
			t.Fatalf("set monitor down: %v", err)
		}
		return m
	}
	mOrdinary := seed(ordinary.ID)
	mDemo := seed(demo.ID)

	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	eps := jobsAEpisodes(t, c, mOrdinary.ID)
	if len(eps) != 1 || eps[0].EndedAt != nil {
		t.Fatalf("ordinary monitor's lost episode was not reopened as ongoing: %+v: the fence must not stop the repair for an ordinary site", eps)
	}
	if !eps[0].StartedAt.Equal(badStart) {
		t.Errorf("ordinary episode started_at = %v, want the first bad check of the trailing run %v", eps[0].StartedAt, badStart)
	}
	if eps[0].Status != "down" {
		t.Errorf("ordinary episode status = %q, want down", eps[0].Status)
	}

	if demoEps := jobsAEpisodes(t, c, mDemo.ID); len(demoEps) != 0 {
		t.Errorf("demo monitor has %d episode(s) after the repair, want none: the repair opened an outage the generator never wrote: %+v", len(demoEps), demoEps)
	}
}

// TestDemoFenceJobsAPerformanceDueConfig: the Lighthouse scheduler's due query. An enabled
// performance config whose first check is due is returned; the demo site's identical config is not.
// MUTATION CHECK: drop the NOT EXISTS from GetEnabledPerformanceSitesDueForCheck and the demo
// config is returned.
func TestDemoFenceJobsAPerformanceDueConfig(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	ordinary, demo := jobsAFenceSites(t, c)
	for _, id := range []string{ordinary.ID, demo.ID} {
		jobsACleanup(t, c, `DELETE FROM performance_config WHERE site_id = $1`, id)
		// * Enabling schedules the first check immediately (next_check_at = NOW()): due.
		cfg, err := c.UpsertPerformanceConfig(ctx, id, true, "daily")
		if err != nil {
			t.Fatalf("enable performance config: %v", err)
		}
		if !cfg.Enabled || cfg.NextCheckAt == nil {
			t.Fatalf("seeded config is not due-shaped: enabled=%v next_check_at=%v", cfg.Enabled, cfg.NextCheckAt)
		}
	}

	due, err := c.GetEnabledPerformanceSitesDueForCheck(ctx)
	if err != nil {
		t.Fatalf("due configs: %v", err)
	}
	var gotOrdinary, gotDemo bool
	for _, cfg := range due {
		switch cfg.SiteID {
		case ordinary.ID:
			gotOrdinary = true
		case demo.ID:
			gotDemo = true
		}
	}
	if !gotOrdinary {
		t.Error("an enabled performance config of an ordinary site is not due: the fence must not cost an ordinary site its checks")
	}
	if gotDemo {
		t.Error("the demo site's performance config is due: a real Lighthouse run against its .example domain would store an error row")
	}
}

// TestDemoFenceJobsACaptureDueSite: the capture sweep's due query, through both arms of its
// active-site rule: a site created this week, and an older site with a recent event (the arm the
// demo site lives in, since its generator writes events every day). Each time an active site with no
// capture is due and the demo site, active and capture-less in the same way, is not.
// MUTATION CHECK: drop `AND NOT s.is_demo` from GetDueCaptureSites and the demo site is returned.
func TestDemoFenceJobsACaptureDueSite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	// * Neither site has a site_captures row.
	ordinary, demo := jobsAFenceSites(t, c)

	for _, tc := range []struct {
		name, activity string // how both sites are made active, as SET clauses on sites
	}{
		{"created this week", `created_at = now(), last_event_at = NULL`},
		{"an old site with an event today", `created_at = now() - interval '30 days', last_event_at = now()`},
	} {
		if _, err := c.getDB().Exec(`UPDATE sites SET `+tc.activity+` WHERE id IN ($1, $2)`, ordinary.ID, demo.ID); err != nil {
			t.Fatalf("%s: make the sites active: %v", tc.name, err)
		}
		now := time.Now()
		// * 100000, not a small limit: the query orders by created_at and the database holds other
		// * tests' sites, so a short list could cut off the very rows this test reads.
		due, err := c.GetDueCaptureSites(ctx, now.Add(-23*time.Hour), now.Add(-6*time.Hour), 100000)
		if err != nil {
			t.Fatalf("%s: due sites: %v", tc.name, err)
		}
		var gotOrdinary, gotDemo bool
		for _, d := range due {
			switch d.SiteID {
			case ordinary.ID:
				gotOrdinary = true
			case demo.ID:
				gotDemo = true
			}
		}
		if !gotOrdinary {
			t.Errorf("%s: an active site with no capture is not due: the fence must not cost an ordinary site its capture", tc.name)
		}
		if gotDemo {
			t.Errorf("%s: the demo site is due for a capture: the sweep would render its .example domain and record a failure on it", tc.name)
		}
	}
}

// TestDemoFenceJobsACaptureStaleCount: the capture freshness count that PulseStaleSiteCaptures pages
// on, in each way the count distinguishes (plain stale, the site's own certificate, the site's own
// HTTP refusal, a failure of ours). Per case both captures start fresh; then the demo site ALONE ages
// into the state and no count may move; then the ordinary site does and exactly the one matching
// count moves by +1. The demo-alone half is what tells "the ordinary site counted, the demo site not"
// from its inverse: with both sites in one state the combined delta is +1 either way. All deltas
// against the count taken with both captures fresh: the database holds other tests' sites.
// MUTATION CHECK: drop `AND NOT s.is_demo` from CountStaleActiveCaptures and the demo site alone
// moves a count; invert it to `AND s.is_demo` and the same half fails.
func TestDemoFenceJobsACaptureStaleCount(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	ordinary, demo := jobsAFenceSites(t, c)
	for _, id := range []string{ordinary.ID, demo.ID} {
		jobsACleanup(t, c, `DELETE FROM site_captures WHERE site_id = $1`, id)
	}
	cutoff := time.Now().Add(-48 * time.Hour)
	count := func() StaleCaptureCounts {
		t.Helper()
		n, err := c.CountStaleActiveCaptures(ctx, cutoff)
		if err != nil {
			t.Fatalf("count stale captures: %v", err)
		}
		return n
	}
	// * fresh puts a site's capture back to a successful attempt just now: in no count.
	fresh := func(id string) {
		t.Helper()
		if err := c.UpsertSiteCaptureOK(ctx, id, "desktop", "data:image/webp;base64,X", 1350, 6638, CaptureSourceSweep); err != nil {
			t.Fatalf("seed capture: %v", err)
		}
	}
	// * age moves one site into the given state: an optional failed attempt, then the attempt aged out
	// * of the window so the site is stale at all.
	age := func(name, id, errText string) {
		t.Helper()
		if errText != "" {
			if err := c.RecordSiteCaptureFailure(ctx, id, "desktop", errText, CaptureSourceSweep); err != nil {
				t.Fatalf("%s: record failure: %v", name, err)
			}
		}
		if _, err := c.getDB().Exec(`UPDATE site_captures SET last_attempt_at = now() - interval '72 hours' WHERE site_id = $1`, id); err != nil {
			t.Fatalf("%s: age: %v", name, err)
		}
	}

	for _, tc := range []struct {
		name                    string
		errText                 string // "" = the capture simply ages, no failed attempt on it
		stale, sitecrt, refused int
	}{
		{"aged, no failure", "", 1, 0, 0},
		{"the site's own certificate", "capture: runner returned 502: capture: navigation failed: net::ERR_CERT_COMMON_NAME_INVALID", 0, 1, 0},
		{"the site's own HTTP refusal", "capture rejected: the page answered HTTP 403", 0, 0, 1},
		{"a failure of ours", "capture: runner timed out", 1, 0, 0},
	} {
		fresh(ordinary.ID)
		fresh(demo.ID)
		base := count() // both captures are fresh: neither site is in any count

		age(tc.name, demo.ID, tc.errText)
		if got := count(); got != base {
			t.Errorf("%s: the demo site alone moved the counts to %+v from %+v: it must be in none of them", tc.name, got, base)
		}

		age(tc.name, ordinary.ID, tc.errText)
		got := count()
		dStale, dCert, dRefused := got.Stale-base.Stale, got.SiteCertFault-base.SiteCertFault, got.SiteRefused-base.SiteRefused
		if dStale != tc.stale || dCert != tc.sitecrt || dRefused != tc.refused {
			t.Errorf("%s: stale +%d cert +%d refused +%d, want +%d / +%d / +%d (the ordinary site once, the demo site not at all)",
				tc.name, dStale, dCert, dRefused, tc.stale, tc.sitecrt, tc.refused)
		}
	}
}
