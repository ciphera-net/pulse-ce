package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The jobs that read a site's data and then TELL somebody never judge the demo site (the demo's Phase 3 fences;
// design an internal note §5b, decision E8; PR 3b, WP5). The four lifecycle
// emails are told from the lookups of lifecycle_messages.go since 05-11-2026; their fences are tested here too.
//
// The demo site is synthetic: its generator writes its events and stamps its first_event_at and last_event_at,
// and its team's one member is a real account. A job that judged the generated data would mail that person (pages
// losing their visitors while the generator was paused, an install gone quiet, a workspace gone dormant, a first
// data nobody sent, a plan limit reached by pageviews nobody counted), or raise an ops alert about a site that is
// not real. The queries below are where each job picks the sites or organizations it judges, so the fence is in
// each of them, as a top-level `AND NOT is_demo` (or NOT EXISTS) outside every OR.
//
// Every test seeds an ordinary site and THE demo site in the SAME state and asserts both halves: the ordinary one
// is selected exactly as before, the demo one never is. The first half is the control: a fence that also dropped
// ordinary rows would fail it. Two selectors group by organization, so they also say what the fence does to an
// organization that holds the demo site next to a real one (the demo site is left out of what is judged, not the
// organization). Self-skip without TEST_DATABASE_URL (dbtesting.OpenDB). Named in
// ci/selectors/test/integration/internal/database/demo-fence-notifiers.txt, or CI never runs them.
//
// The one demo site a database admits is deleted when its test ends (dbtesting.SeedDemoSite), so the cases that need
// a demo site of their own are subtests: each seeds, asserts and releases it.
//
// MUTATION CHECKS (run by hand, 20-10-2026, each against the committed fences): removing the fence from any one of
// the seven queries fails that query's test on its demo half ("returned the demo site" or "listed the demo
// workspace"); a fence that excluded every site fails all of them on the ordinary half. ⚠️ The dormant, first-data
// and install-stalled cases were run against the window queries those lookups replaced on 05-11-2026, and the
// site-less case is new: the lookups' versions were written without a database, so their MUTATION CHECK lines
// say what each should do and have not been run by hand.

// notifierFenceSites seeds the pair every case compares: an ordinary site and the demo site, in one organization.
func notifierFenceSites(t *testing.T, c *database.Client) (ordinary, demo *database.Site) {
	t.Helper()
	org := dbtesting.SeedOrg(t, c)
	return dbtesting.SeedSite(t, c, org), dbtesting.SeedDemoSite(t, c, org)
}

// notifierFenceExec runs one statement and fails the test when it does not run.
func notifierFenceExec(t *testing.T, c *database.Client, query string, args ...any) {
	t.Helper()
	if _, err := c.DB().Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// notifierFenceStamp gives a site the activity the generator (or ingest) would have written.
func notifierFenceStamp(t *testing.T, c *database.Client, siteID string, first, last time.Time) {
	t.Helper()
	notifierFenceExec(t, c, `UPDATE sites SET first_event_at = $2, last_event_at = $3 WHERE id = $1`, siteID, first, last)
}

// TestDemoFenceNotifiersBaselineSites: the list the page-decay watcher judges. It records an episode for every site
// it judges, in shadow mode too, and mails the team when a page's recent pageviews fall far below what it used to
// do: a stretch in which the generator was stopped is exactly that.
// MUTATION CHECK: drop `AND NOT is_demo` from ListBaselineSites and the demo site is listed.
func TestDemoFenceNotifiersBaselineSites(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ordinary, demo := notifierFenceSites(t, c)

	sites, err := c.ListBaselineSites(context.Background())
	if err != nil {
		t.Fatalf("ListBaselineSites: %v", err)
	}
	var gotOrdinary, gotDemo bool
	for _, s := range sites {
		switch s.ID {
		case ordinary.ID:
			gotOrdinary = true
		case demo.ID:
			gotDemo = true
		}
	}
	if !gotOrdinary {
		t.Error("a live ordinary site is not in the baseline list: the fence must not cost an ordinary site its watchers")
	}
	if gotDemo {
		t.Error("the baseline list returned the demo site: the page-decay watcher would judge generated data and mail its team")
	}
}

// TestDemoFenceNotifiersStalledSites: the list behind install-silent (a mail to the team) and install-health (an
// ops alert): sites that sent events and then stopped. A paused generator is a silent site.
// MUTATION CHECK: drop `AND NOT is_demo` from ListStalledSites and the demo site is listed.
func TestDemoFenceNotifiersStalledSites(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ordinary, demo := notifierFenceSites(t, c)
	now := time.Now().UTC()
	for _, s := range []*database.Site{ordinary, demo} {
		notifierFenceStamp(t, c, s.ID, now.AddDate(0, 0, -40), now.AddDate(0, 0, -30))
	}

	stalled, err := c.ListStalledSites(context.Background(), now)
	if err != nil {
		t.Fatalf("ListStalledSites: %v", err)
	}
	var gotOrdinary, gotDemo bool
	for _, s := range stalled {
		switch s.ID {
		case ordinary.ID:
			gotOrdinary = true
		case demo.ID:
			gotDemo = true
		}
	}
	if !gotOrdinary {
		t.Error("an ordinary site silent for 30 days is not listed, past every quiet threshold: the fence must not blind install-silent")
	}
	if gotDemo {
		t.Error("the stalled list returned the demo site: install-silent would tell its team the install went quiet and install-health would alert the operators")
	}
}

// TestDemoFenceNotifiersRecoveredInstallSilences: install-silent's recovery leg ("your script is back"). The demo
// site never gets an episode through ListStalledSites, so a row that reached the table another way must still not
// be reported as recovered to its team.
// MUTATION CHECK: drop `AND NOT s.is_demo` from ListRecoveredInstallSilences and the demo episode is listed.
func TestDemoFenceNotifiersRecoveredInstallSilences(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ordinary, demo := notifierFenceSites(t, c)
	now := time.Now().UTC()
	for _, s := range []*database.Site{ordinary, demo} {
		notifierFenceStamp(t, c, s.ID, now.AddDate(0, 0, -40), now.Add(-time.Hour))
		// an open episode from before the site's last event: the script is back. Cascades with the site.
		notifierFenceExec(t, c, `INSERT INTO site_install_episodes (site_id, started_at) VALUES ($1, $2)`, s.ID, now.AddDate(0, 0, -20))
	}

	recovered, err := c.ListRecoveredInstallSilences(context.Background())
	if err != nil {
		t.Fatalf("ListRecoveredInstallSilences: %v", err)
	}
	var gotOrdinary, gotDemo bool
	for _, r := range recovered {
		switch r.Episode.SiteID {
		case ordinary.ID:
			gotOrdinary = true
		case demo.ID:
			gotDemo = true
		}
	}
	if !gotOrdinary {
		t.Error("an open episode of an ordinary site that has a newer event is not listed as recovered: the fence must not silence the recovery leg")
	}
	if gotDemo {
		t.Error("the recovered list returned the demo site's episode: its team would be mailed that the script is back")
	}
}

// TestDemoFenceNotifiersDormantOrgs: the lifecycle mail for a workspace whose newest event, across its sites, fell
// 60 days ago (GetOrgDormancy, the lookup behind a dormant message). The generator stamps the demo site's
// last_event_at, so a generator stopped for that long would otherwise mail the demo team that nobody has looked at
// its workspace.
//
// Two cases: a workspace that holds only the demo site has no dormancy to report; and a workspace that holds a real
// site next to the demo site is judged on the real one (the demo site's newer stamp must not count as its newest
// event).
// MUTATION CHECK: drop `AND NOT s.is_demo` from GetOrgDormancy and both subtests fail.
func TestDemoFenceNotifiersDormantOrgs(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	quiet := now.AddDate(0, 0, -61)

	t.Run("a workspace that holds only the demo site has no dormancy to report", func(t *testing.T) {
		ordinaryOrg, demoOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
		ordinary, demo := dbtesting.SeedSite(t, c, ordinaryOrg), dbtesting.SeedDemoSite(t, c, demoOrg)
		for _, s := range []*database.Site{ordinary, demo} {
			notifierFenceStamp(t, c, s.ID, quiet.AddDate(0, 0, -30), quiet)
		}

		got, err := c.GetOrgDormancy(ctx, ordinaryOrg)
		if err != nil {
			t.Fatalf("GetOrgDormancy (ordinary workspace): %v", err)
		}
		if got == nil {
			t.Error("an ordinary workspace whose only site went quiet reports no dormancy: the fence must not blind the dormant mail")
		}
		got, err = c.GetOrgDormancy(ctx, demoOrg)
		if err != nil {
			t.Fatalf("GetOrgDormancy (demo workspace): %v", err)
		}
		if got != nil {
			t.Error("the workspace that holds the demo site reported a dormancy: its team would be told nobody had looked at it")
		}
	})

	t.Run("a workspace with a real site and the demo site is judged on the real site", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, c)
		realSite, demo := dbtesting.SeedSite(t, c, org), dbtesting.SeedDemoSite(t, c, org)
		notifierFenceStamp(t, c, realSite.ID, quiet.AddDate(0, 0, -30), quiet)
		notifierFenceStamp(t, c, demo.ID, quiet.AddDate(0, 0, -30), now.Add(-time.Hour))

		got, err := c.GetOrgDormancy(ctx, org)
		if err != nil {
			t.Fatalf("GetOrgDormancy: %v", err)
		}
		if got == nil {
			t.Fatal("a workspace whose real site went quiet reports no dormancy because the demo site next to it is fresh: the demo site must not count in the maximum")
		}
		if got.LastEventAt.Sub(quiet).Abs() > time.Millisecond {
			t.Errorf("the workspace's newest event is %v, want the real site's %v: the demo site's stamp counted", got.LastEventAt, quiet)
		}
	})
}

// TestDemoFenceNotifiersFirstDataOrgs: the lifecycle mail "your first data arrived" (GetOrgFirstData, the lookup
// behind a first-data message). The generator stamps the demo site's first_event_at, so it must neither be reported as
// a workspace's first data nor count as its first site.
//
// Two cases: a workspace that holds only the demo site has no first data to report; and a workspace whose demo site has
// the earlier first_event_at, with a real site that reported later, is answered with the real site.
// MUTATION CHECK: drop `AND NOT s.is_demo` from GetOrgFirstData and both subtests fail.
func TestDemoFenceNotifiersFirstDataOrgs(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	first := now.AddDate(0, 0, -5)

	t.Run("a workspace that holds only the demo site has no first data to report", func(t *testing.T) {
		ordinaryOrg, demoOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
		ordinary, demo := dbtesting.SeedSite(t, c, ordinaryOrg), dbtesting.SeedDemoSite(t, c, demoOrg)
		for _, s := range []*database.Site{ordinary, demo} {
			notifierFenceStamp(t, c, s.ID, first, now)
		}

		got, err := c.GetOrgFirstData(ctx, ordinaryOrg)
		if err != nil {
			t.Fatalf("GetOrgFirstData (ordinary workspace): %v", err)
		}
		if got == nil || got.SiteID != ordinary.ID {
			t.Errorf("an ordinary workspace whose first data arrived reports %+v, want its site %s: the fence must not blind the first-data mail", got, ordinary.ID)
		}
		got, err = c.GetOrgFirstData(ctx, demoOrg)
		if err != nil {
			t.Fatalf("GetOrgFirstData (demo workspace): %v", err)
		}
		if got != nil {
			t.Errorf("the workspace that holds the demo site reported first data (%+v): its team would be told data had arrived on a site that never received any", got)
		}
	})

	t.Run("the demo site is not its workspace's first site", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, c)
		realSite, demo := dbtesting.SeedSite(t, c, org), dbtesting.SeedDemoSite(t, c, org)
		notifierFenceStamp(t, c, demo.ID, now.AddDate(0, 0, -200), now)
		notifierFenceStamp(t, c, realSite.ID, first, now)

		got, err := c.GetOrgFirstData(ctx, org)
		if err != nil {
			t.Fatalf("GetOrgFirstData: %v", err)
		}
		if got == nil {
			t.Fatal("a workspace whose real site reported for the first time reports no first data because the demo site next to it reported earlier")
		}
		if got.SiteID != realSite.ID {
			t.Errorf("the first-data site is %s, want the real site %s: the demo site counted as the workspace's first site", got.SiteID, realSite.ID)
		}
	})
}

// TestDemoFenceNotifiersInstallsNeverStarted: the lifecycle mail "Pulse has not heard from your new site"
// (GetInstallNeverStarted, the lookup behind an install-stalled and a day-7 message), for a live site that never
// sent an event. The demo site is created back-dated and stamped by the generator, but a row created any other way
// must not tell its team that a site that is not meant to send anything has not started.
// MUTATION CHECK: drop `AND NOT s.is_demo` from GetInstallNeverStarted and the demo site is returned.
func TestDemoFenceNotifiersInstallsNeverStarted(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ordinary, demo := notifierFenceSites(t, c)
	org := *ordinary.OrganizationID
	now := time.Now().UTC()
	for _, s := range []*database.Site{ordinary, demo} {
		notifierFenceExec(t, c, `UPDATE sites SET created_at = $2, first_event_at = NULL, last_event_at = NULL WHERE id = $1`, s.ID, now.AddDate(0, 0, -5))
	}

	got, err := c.GetInstallNeverStarted(ctx, org, ordinary.ID)
	if err != nil {
		t.Fatalf("GetInstallNeverStarted (ordinary site): %v", err)
	}
	if got == nil {
		t.Error("an ordinary site that never sent an event is not returned: the fence must not blind the install-stalled mail")
	}
	got, err = c.GetInstallNeverStarted(ctx, org, demo.ID)
	if err != nil {
		t.Fatalf("GetInstallNeverStarted (demo site): %v", err)
	}
	if got != nil {
		t.Error("the never-started lookup returned the demo site: its team would be told Pulse has not heard from it")
	}
}

// TestDemoFenceNotifiersSiteLessOwners: the lifecycle mail "add your first site" (ListSiteLessOrgOwners, the lookup
// behind a nudge). The fence here is the opposite shape of the others, and the test pins it: there is no `NOT
// is_demo`, so the demo site counts as a site and the workspace that holds it is never site-less. A lookup that left
// the demo site out of "has a live site" would list the demo team's one real member as an owner to nudge.
// MUTATION CHECK: add `AND NOT s.is_demo` to the NOT EXISTS of ListSiteLessOrgOwners and the demo workspace's owner
// is listed.
func TestDemoFenceNotifiersSiteLessOwners(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ordinaryOrg, demoOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	ordinaryOwner := dbtesting.SeedOrgMember(t, c, ordinaryOrg, "owner")
	dbtesting.SeedOrgMember(t, c, demoOrg, "owner")
	dbtesting.SeedDemoSite(t, c, demoOrg)

	owners, err := c.ListSiteLessOrgOwners(ctx, ordinaryOrg)
	if err != nil {
		t.Fatalf("ListSiteLessOrgOwners (ordinary workspace): %v", err)
	}
	if len(owners) != 1 || owners[0].OwnerUserID != ordinaryOwner {
		t.Errorf("an ordinary workspace with no site lists %+v, want its owner %s alone: the fence must not blind the nudge", owners, ordinaryOwner)
	}
	owners, err = c.ListSiteLessOrgOwners(ctx, demoOrg)
	if err != nil {
		t.Fatalf("ListSiteLessOrgOwners (demo workspace): %v", err)
	}
	if len(owners) != 0 {
		t.Errorf("the workspace that holds the demo site lists %+v as site-less: its team's one real member would be told to add a first site", owners)
	}
}
