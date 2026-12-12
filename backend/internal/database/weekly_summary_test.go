package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestDemoFenceNotifiersWeeklySummarySites: the weekly summary reads every listed site's week and mails the
// workspace's members, so the demo site is never listed (its data is generated and its team's one member is a real
// account), and neither is a deleted site; a real site beside the demo site is listed, as is an ordinary one (the
// control: a fence that also dropped ordinary rows would fail it). Sites come workspace by workspace, oldest first.
// Self-skips without TEST_DATABASE_URL; named in ci/selectors/test/integration/internal/database/demo-fence-notifiers.txt.
//
// MUTATION CHECK: drop `AND NOT is_demo` from ListWeeklySummarySites and the demo site is listed.
func TestDemoFenceNotifiersWeeklySummarySites(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ordinaryOrg, demoOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	older := dbtesting.SeedSite(t, c, ordinaryOrg)
	newer := dbtesting.SeedSite(t, c, ordinaryOrg)
	deleted := dbtesting.SeedSite(t, c, ordinaryOrg)
	beside := dbtesting.SeedSite(t, c, demoOrg)
	demo := dbtesting.SeedDemoSite(t, c, demoOrg)
	if _, err := c.DB().Exec(`UPDATE sites SET created_at = now() - interval '2 days' WHERE id = $1`, older.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, deleted.ID); err != nil {
		t.Fatal(err)
	}

	sites, err := c.ListWeeklySummarySites(ctx)
	if err != nil {
		t.Fatalf("ListWeeklySummarySites: %v", err)
	}
	pos := map[string]int{}
	for i, s := range sites {
		pos[s.ID] = i
		if s.OrganizationID == nil {
			t.Errorf("site %s has no workspace", s.ID)
		}
	}
	for name, id := range map[string]string{"the ordinary older site": older.ID, "the ordinary newer site": newer.ID, "the real site beside the demo": beside.ID} {
		if _, ok := pos[id]; !ok {
			t.Errorf("%s must be listed", name)
		}
	}
	if _, ok := pos[demo.ID]; ok {
		t.Errorf("the demo site is listed: its team's one real member would be mailed its generated week")
	}
	if _, ok := pos[deleted.ID]; ok {
		t.Errorf("a deleted site is listed")
	}
	if pos[older.ID]+1 != pos[newer.ID] {
		t.Errorf("a workspace's sites come together, oldest first: older at %d, newer at %d", pos[older.ID], pos[newer.ID])
	}
}

// TestWeeklySummaryClaims pins migration 249's record: a week is claimed once, taken over only when its claim went
// stale while still claimed, finished once, and must be a Monday.
func TestWeeklySummaryClaims(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM weekly_summaries WHERE organization_id = $1`, org) })
	week := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC)
	claim := func(at time.Time) bool {
		t.Helper()
		ok, err := c.ClaimWeeklySummary(ctx, org, week, at, at.Add(-30*time.Minute))
		if err != nil {
			t.Fatalf("ClaimWeeklySummary: %v", err)
		}
		return ok
	}
	if !claim(now) {
		t.Fatal("the first claim must take the week")
	}
	if claim(now.Add(10 * time.Minute)) {
		t.Error("a claim 10 minutes old belongs to the pass that holds it")
	}
	if !claim(now.Add(40 * time.Minute)) {
		t.Error("a claim 40 minutes old, never finished, is taken over")
	}
	if err := c.FinishWeeklySummary(ctx, org, week, database.WeeklySummarySent, 2, now.Add(41*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if claim(now.Add(3 * time.Hour)) {
		t.Error("a finished week is never claimed again")
	}
	if err := c.FinishWeeklySummary(ctx, org, week, database.WeeklySummaryQuiet, 0, now.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := c.ListWeeklySummaries(ctx, week)
	if err != nil {
		t.Fatal(err)
	}
	var found *database.WeeklySummaryRow
	for i := range rows {
		if rows[i].OrganizationID == org {
			found = &rows[i]
		}
	}
	if found == nil || found.Status != database.WeeklySummarySent || !found.WeekStart.Equal(week) {
		t.Errorf("the row reads back sent for the Monday, never rewritten: %+v", found)
	}
	var sites int
	if err := c.DB().QueryRow(`SELECT sites FROM weekly_summaries WHERE organization_id = $1`, org).Scan(&sites); err != nil || sites != 2 {
		t.Errorf("sites recorded: %d %v", sites, err)
	}
	if _, err := c.ClaimWeeklySummary(ctx, org, week.AddDate(0, 0, 1), now, now); err == nil {
		t.Error("a week that does not start on a Monday must be refused by the table")
	}
}
