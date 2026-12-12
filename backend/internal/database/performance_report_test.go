package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The performance-report emails' selection (performance_report.go): each site's newest scheduled run, when it is
// complete, with whether it is the site's first and the run it compares with. Self-skip without TEST_DATABASE_URL
// (dbtesting.OpenDB). Named in ci/selectors/test/integration/internal/database/performance-reports.txt, or CI never runs
// them. Every query here takes `since` from the test, never NOW(): the instants are fixed.

// prBase is the newest run's instant in these tests, and prSince the window's start the job would pass.
var (
	prBase  = time.Date(2026, 12, 9, 5, 40, 0, 0, time.UTC)
	prSince = prBase.Add(-48 * time.Hour)
)

func prExec(t *testing.T, c *database.Client, query string, args ...any) {
	t.Helper()
	if _, err := c.DB().Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func fp(v float64) *float64 { return &v }
func ip(v int) *int         { return &v }

// prCheck is one stored check. A nil score or timing is NULL; status "error" stores the cause and nothing measured, as
// RunAndStore's error rows do.
type prCheck struct {
	strategy, triggeredBy, status string
	perf, a11y, bp, seo           *float64
	fcp, lcp, tbt, si             *int
	cls                           *float64
	audits                        string // JSON; "" for NULL
}

func prInsert(t *testing.T, c *database.Client, siteID string, at time.Time, k prCheck) string {
	t.Helper()
	id := uuid.NewString()
	var cause *string
	if k.status == "error" {
		s := "every run failed"
		cause = &s
	}
	var audits any
	if k.audits != "" {
		audits = k.audits
	}
	prExec(t, c, `INSERT INTO performance_checks (id, site_id, strategy, source, status, error, performance_score,
			accessibility_score, best_practices_score, seo_score, fcp_ms, lcp_ms, tbt_ms, cls, si_ms, audits, triggered_by, checked_at)
		VALUES ($1, $2, $3, 'lighthouse', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15::jsonb, $16, $17)`,
		id, siteID, k.strategy, k.status, cause, k.perf, k.a11y, k.bp, k.seo, k.fcp, k.lcp, k.tbt, k.cls, k.si, audits,
		k.triggeredBy, at)
	return id
}

func prOK(strategy, triggeredBy string, perf float64) prCheck {
	return prCheck{strategy: strategy, triggeredBy: triggeredBy, status: "ok", perf: fp(perf), a11y: fp(88), bp: fp(96),
		seo: fp(92), fcp: ip(1600), lcp: ip(3100), tbt: ip(240), cls: fp(0.04), si: ip(3000), audits: `[]`}
}

// prRun stores a complete run: a mobile and a desktop ok row under one instant.
func prRun(t *testing.T, c *database.Client, siteID string, at time.Time, triggeredBy string, phone, computer float64) (mobileID string) {
	t.Helper()
	mobileID = prInsert(t, c, siteID, at, prOK("mobile", triggeredBy, phone))
	prInsert(t, c, siteID, at, prOK("desktop", triggeredBy, computer))
	return mobileID
}

// prSite seeds a site of org in Brussels with performance checks set up at frequency (enabled unless "off").
func prSite(t *testing.T, c *database.Client, org, frequency string) string {
	t.Helper()
	s := dbtesting.SeedSite(t, c, org)
	prExec(t, c, `UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, s.ID)
	enabled := frequency != "off"
	if !enabled {
		frequency = "weekly"
	}
	prExec(t, c, `INSERT INTO performance_config (site_id, enabled, frequency) VALUES ($1, $2, $3)`, s.ID, enabled, frequency)
	return s.ID
}

func prRuns(t *testing.T, c *database.Client, since time.Time) map[string]database.PerformanceReportRun {
	t.Helper()
	list, err := c.ListPerformanceReportRuns(context.Background(), since)
	if err != nil {
		t.Fatalf("ListPerformanceReportRuns: %v", err)
	}
	out := map[string]database.PerformanceReportRun{}
	for _, r := range list {
		if _, dup := out[r.SiteID]; dup {
			t.Errorf("site %s is listed twice", r.SiteID)
		}
		out[r.SiteID] = r
	}
	return out
}

// TestPerformanceReportRunsSelection: only a site's newest scheduled run, only when it is complete (both devices ok and
// scored, one instant), at or after since, of a live site in a team with weekly or monthly checks switched on. A
// partial run, a failed device, an unscored device, a manual run, a daily or switched-off site, a deleted site, a site
// with no team and a run before since are never selected; neither is an older complete run behind a partial newest one.
//
// MUTATION CHECKS: drop `d.performance_score IS NOT NULL` and the unscored site is selected; drop the four completeness
// conditions and the failed-desktop site is selected too (an error row stores no score, a database constraint, so the
// status test alone is implied by the score test); drop `pc.triggered_by = 'scheduled'` from the newest run and the
// site whose manual run came after its scheduled one drops out; drop the frequency rule and the daily site is selected;
// `>` for `>=` and the run on the boundary drops out.
func TestPerformanceReportRunsSelection(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)

	weekly := prSite(t, c, org, "weekly")
	weeklyMobile := prRun(t, c, weekly, prBase, "scheduled", 72, 91)
	monthly := prSite(t, c, org, "monthly")
	prRun(t, c, monthly, prBase.Add(-time.Hour), "scheduled", 60, 80)
	boundary := prSite(t, c, org, "weekly")
	prRun(t, c, boundary, prSince, "scheduled", 50, 70)
	beforeWindow := prSite(t, c, org, "weekly")
	prRun(t, c, beforeWindow, prSince.Add(-time.Second), "scheduled", 50, 70)

	failedDesktop := prSite(t, c, org, "weekly")
	prInsert(t, c, failedDesktop, prBase, prOK("mobile", "scheduled", 70))
	prInsert(t, c, failedDesktop, prBase, prCheck{strategy: "desktop", triggeredBy: "scheduled", status: "error"})
	mobileOnly := prSite(t, c, org, "weekly") // the sweep's budget cut the desktop check short
	prInsert(t, c, mobileOnly, prBase, prOK("mobile", "scheduled", 70))
	unscored := prSite(t, c, org, "weekly") // an ok row whose performance category had no score
	prInsert(t, c, unscored, prBase, prOK("mobile", "scheduled", 70))
	noScore := prOK("desktop", "scheduled", 0)
	noScore.perf = nil
	prInsert(t, c, unscored, prBase, noScore)
	manual := prSite(t, c, org, "weekly")
	prRun(t, c, manual, prBase, "manual", 70, 90)
	manualNewest := prSite(t, c, org, "weekly") // a manual run after the scheduled one: the scheduled one is reported
	prRun(t, c, manualNewest, prBase.Add(-2*time.Hour), "scheduled", 70, 90)
	prRun(t, c, manualNewest, prBase, "manual", 75, 95)
	partialNewest := prSite(t, c, org, "weekly") // the newest scheduled run is partial: the older complete one is not
	prRun(t, c, partialNewest, prBase.Add(-24*time.Hour), "scheduled", 70, 90)
	prInsert(t, c, partialNewest, prBase, prOK("mobile", "scheduled", 71))
	prInsert(t, c, partialNewest, prBase, prCheck{strategy: "desktop", triggeredBy: "scheduled", status: "error"})
	daily := prSite(t, c, org, "daily")
	prRun(t, c, daily, prBase, "scheduled", 70, 90)
	switchedOff := prSite(t, c, org, "off")
	prRun(t, c, switchedOff, prBase, "scheduled", 70, 90)
	deleted := prSite(t, c, org, "weekly")
	prRun(t, c, deleted, prBase, "scheduled", 70, 90)
	prExec(t, c, `UPDATE sites SET deleted_at = $2 WHERE id = $1`, deleted, prBase)
	teamless := uuid.NewString()
	prExec(t, c, `INSERT INTO sites (id, user_id, domain, name, slug) VALUES ($1, $2, $3, 'No team', $4)`,
		teamless, uuid.NewString(), "test-"+teamless+".example.com", "test-"+teamless)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM sites WHERE id = $1`, teamless) })
	prExec(t, c, `INSERT INTO performance_config (site_id, enabled, frequency) VALUES ($1, true, 'weekly')`, teamless)
	prRun(t, c, teamless, prBase, "scheduled", 70, 90)

	runs := prRuns(t, c, prSince)
	for _, tc := range []struct {
		name     string
		site     string
		selected bool
	}{
		{"a complete weekly run", weekly, true},
		{"a complete monthly run", monthly, true},
		{"a run checked exactly at since", boundary, true},
		{"a run a second before since", beforeWindow, false},
		{"a failed desktop check", failedDesktop, false},
		{"a mobile check with no desktop one", mobileOnly, false},
		{"a desktop check with no performance score", unscored, false},
		{"a manual run", manual, false},
		{"a scheduled run with a manual one after it", manualNewest, true},
		{"a partial newest run behind which a complete one sits", partialNewest, false},
		{"a daily site", daily, false},
		{"performance checks switched off", switchedOff, false},
		{"a deleted site", deleted, false},
		{"a site with no team", teamless, false},
	} {
		if _, ok := runs[tc.site]; ok != tc.selected {
			t.Errorf("%s: selected %v, want %v", tc.name, ok, tc.selected)
		}
	}
	if r := runs[manualNewest]; !r.CheckedAt.Equal(prBase.Add(-2 * time.Hour)) {
		t.Errorf("the scheduled run is reported, not the manual one after it: checked at %s", r.CheckedAt)
	}

	// * What the selected run carries, as stored.
	r, ok := runs[weekly]
	if !ok {
		t.Fatal("the complete weekly run is not selected")
	}
	if r.OrganizationID != org || r.Frequency != "weekly" || r.Timezone != "Europe/Brussels" || r.Domain == "" ||
		!r.CheckedAt.Equal(prBase) || r.Mobile.ID != weeklyMobile || r.Desktop.ID == "" || r.Desktop.ID == weeklyMobile {
		t.Errorf("the run's site and checks: %+v", r)
	}
	if got := *r.Mobile.PerformanceScore; got != 72 {
		t.Errorf("phone performance %v, want 72", got)
	}
	if got := *r.Desktop.PerformanceScore; got != 91 {
		t.Errorf("computer performance %v, want 91", got)
	}
	m := r.Mobile
	if *m.AccessibilityScore != 88 || *m.BestPracticesScore != 96 || *m.SEOScore != 92 || *m.FCPMs != 1600 ||
		*m.LCPMs != 3100 || *m.TBTMs != 240 || *m.SIMs != 3000 {
		t.Errorf("the phone's scores and timings: %+v", m)
	}
	if *m.CLS != 0.04 {
		t.Errorf("the phone's CLS reads %v, want exactly 0.04 (a REAL read as float64 from its shortest text)", *m.CLS)
	}
	if string(r.MobileAudits) != `[]` {
		t.Errorf("the phone's audits %q, want the stored []", r.MobileAudits)
	}
	if !r.First || r.Previous != nil {
		t.Errorf("the site's only run: first %v, previous %+v; want first, no previous", r.First, r.Previous)
	}
}

// TestPerformanceReportRunsFirstAndPrevious: a run is the site's first only when no ok check of either device, scheduled
// or manual, came before it; the previous run is the newest COMPLETE SCHEDULED run before it (a manual run, a partial
// run and a failed one are not), wherever it falls (the window bounds the reported run, not the one it compares with).
//
// MUTATION CHECKS: count only scheduled checks in `first` and the site whose first ok check was manual reads first;
// drop `triggered_by = 'scheduled'` from both halves of the previous run and the manual run in between becomes the
// previous one; make the previous run's desktop half a LEFT JOIN and the partial earlier run becomes a previous run.
func TestPerformanceReportRunsFirstAndPrevious(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)

	second := prSite(t, c, org, "weekly") // two complete weekly runs, the first long before the window
	firstRunAt := prBase.Add(-7 * 24 * time.Hour)
	firstMobile := prRun(t, c, second, firstRunAt, "scheduled", 70, 91)
	prRun(t, c, second, prBase.Add(-6*time.Hour), "manual", 99, 99) // a manual run in between
	prRun(t, c, second, prBase, "scheduled", 74, 91)

	manualFirst := prSite(t, c, org, "weekly") // somebody ran a check by hand before the first scheduled one
	prRun(t, c, manualFirst, prBase.Add(-3*time.Hour), "manual", 60, 80)
	prRun(t, c, manualFirst, prBase, "scheduled", 62, 80)

	partialBefore := prSite(t, c, org, "weekly") // its earlier scheduled run was partial: an ok check, no complete run
	prInsert(t, c, partialBefore, firstRunAt, prOK("mobile", "scheduled", 50))
	prInsert(t, c, partialBefore, firstRunAt, prCheck{strategy: "desktop", triggeredBy: "scheduled", status: "error"})
	prRun(t, c, partialBefore, prBase, "scheduled", 55, 75)

	failedBefore := prSite(t, c, org, "weekly") // its earlier run failed on both devices: nothing ok before
	prInsert(t, c, failedBefore, firstRunAt, prCheck{strategy: "mobile", triggeredBy: "scheduled", status: "error"})
	prInsert(t, c, failedBefore, firstRunAt, prCheck{strategy: "desktop", triggeredBy: "scheduled", status: "error"})
	prRun(t, c, failedBefore, prBase, "scheduled", 55, 75)

	runs := prRuns(t, c, prSince)
	r := runs[second]
	if r.First || r.Previous == nil {
		t.Fatalf("the second weekly run: first %v, previous %+v; want a previous run", r.First, r.Previous)
	}
	if !r.Previous.CheckedAt.Equal(firstRunAt) || r.Previous.Mobile.ID != firstMobile ||
		*r.Previous.Mobile.PerformanceScore != 70 || *r.Previous.Desktop.PerformanceScore != 91 ||
		*r.Previous.Mobile.AccessibilityScore != 88 || *r.Previous.Desktop.SEOScore != 92 {
		t.Errorf("the previous run is the first weekly run, not the manual one: %+v", r.Previous)
	}
	if *r.Mobile.PerformanceScore != 74 {
		t.Errorf("the reported run is the newest: phone %v", *r.Mobile.PerformanceScore)
	}
	for _, tc := range []struct {
		name  string
		site  string
		first bool
	}{
		{"a manual ok check before the first scheduled run", manualFirst, false},
		{"a partial earlier run (its mobile check is ok)", partialBefore, false},
		{"an earlier run that failed on both devices", failedBefore, true},
	} {
		got, ok := runs[tc.site]
		if !ok {
			t.Errorf("%s: not selected", tc.name)
			continue
		}
		if got.First != tc.first || got.Previous != nil {
			t.Errorf("%s: first %v, previous %+v; want first %v and no previous run", tc.name, got.First, got.Previous, tc.first)
		}
	}
}

// TestPerformanceReportRunsLeaveTheDemoSiteAlone: the demo site's checks are its generator's; its team is never told.
//
// MUTATION CHECK: drop `NOT s.is_demo` and the demo site is selected.
func TestPerformanceReportRunsLeaveTheDemoSiteAlone(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	ordinary := prSite(t, c, org, "weekly")
	prRun(t, c, ordinary, prBase, "scheduled", 70, 90)
	demo := dbtesting.SeedDemoSite(t, c, org)
	prExec(t, c, `INSERT INTO performance_config (site_id, enabled, frequency) VALUES ($1, true, 'weekly')`, demo.ID)
	prRun(t, c, demo.ID, prBase, "scheduled", 70, 90)
	// * The demo site's rows go before the site (SeedDemoSite's cleanup refuses to leave them dangling).
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM performance_checks WHERE site_id = $1`, demo.ID)
		_, _ = c.DB().Exec(`DELETE FROM performance_config WHERE site_id = $1`, demo.ID)
	})

	runs := prRuns(t, c, prSince)
	if _, ok := runs[ordinary]; !ok {
		t.Error("the ordinary site in the same state is not selected (the control)")
	}
	if _, ok := runs[demo.ID]; ok {
		t.Error("the demo site's run is selected")
	}
}
