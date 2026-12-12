package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The daily summary's site list is the weekly summary's (ListWeeklySummarySites), so its demo fence is pinned by
// TestDemoFenceNotifiersWeeklySummarySites and its caller by TestDemoFenceNotifiersEveryJobListsThroughAFencedQuery.

// TestDailySummaryClaims pins migration 282's record: a day is claimed once, taken over only when its claim went stale
// while still claimed, finished once with its sites and recipients, and never rewritten. Self-skips without
// TEST_DATABASE_URL; named in ci/selectors/test/integration/internal/database/daily-summary.txt.
func TestDailySummaryClaims(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM daily_summaries WHERE organization_id = $1`, org) })
	day := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 26, 7, 30, 0, 0, time.UTC)
	claim := func(at time.Time) bool {
		t.Helper()
		ok, err := c.ClaimDailySummary(ctx, org, day, at, at.Add(-30*time.Minute))
		if err != nil {
			t.Fatalf("ClaimDailySummary: %v", err)
		}
		return ok
	}
	if !claim(now) {
		t.Fatal("the first claim must take the day")
	}
	if claim(now.Add(10 * time.Minute)) {
		t.Error("a claim 10 minutes old belongs to the pass that holds it")
	}
	if !claim(now.Add(40 * time.Minute)) {
		t.Error("a claim 40 minutes old, never finished, is taken over")
	}
	if err := c.FinishDailySummary(ctx, org, day, database.DailySummarySent, 2, 3, now.Add(41*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if claim(now.Add(3 * time.Hour)) {
		t.Error("a finished day is never claimed again")
	}
	if err := c.FinishDailySummary(ctx, org, day, database.DailySummaryQuiet, 0, 0, now.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := c.ListDailySummaries(ctx, day)
	if err != nil {
		t.Fatal(err)
	}
	var found *database.DailySummaryRow
	for i := range rows {
		if rows[i].OrganizationID == org {
			found = &rows[i]
		}
	}
	if found == nil || found.Status != database.DailySummarySent || !found.Day.Equal(day) {
		t.Errorf("the row reads back sent for its day, never rewritten: %+v", found)
	}
	var sites, recipients int
	if err := c.DB().QueryRow(`SELECT sites, recipients FROM daily_summaries WHERE organization_id = $1`, org).Scan(&sites, &recipients); err != nil ||
		sites != 2 || recipients != 3 {
		t.Errorf("recorded %d sites and %d recipients: %v", sites, recipients, err)
	}
	// Each status the job finishes with is one the table accepts; any other is refused.
	for i, status := range []string{database.DailySummaryQuiet, database.DailySummaryMissed, database.DailySummaryFailed} {
		d := day.AddDate(0, 0, -1-i)
		if ok, err := c.ClaimDailySummary(ctx, org, d, now, now.Add(-30*time.Minute)); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", d.Format("2006-01-02"), ok, err)
		}
		if err := c.FinishDailySummary(ctx, org, d, status, 0, 0, now); err != nil {
			t.Errorf("%s was refused: %v", status, err)
		}
	}
	d := day.AddDate(0, 0, -9)
	if ok, err := c.ClaimDailySummary(ctx, org, d, now, now.Add(-30*time.Minute)); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := c.FinishDailySummary(ctx, org, d, "december_only", 0, 0, now); err == nil {
		t.Error("a status the daily summary never records must be refused by the table")
	}
}

// TestDailySummaryListsFromADay: the list is bounded below by a calendar day (the pass's look-back), inclusive, and a
// row reads back as its own civil date.
func TestDailySummaryListsFromADay(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM daily_summaries WHERE organization_id = $1`, org) })
	d24 := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	d25 := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 26, 7, 30, 0, 0, time.UTC)
	for _, d := range []time.Time{d24, d25} {
		if ok, err := c.ClaimDailySummary(ctx, org, d, now, now.Add(-30*time.Minute)); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", d.Format("2006-01-02"), ok, err)
		}
	}
	days := func(from time.Time) []string {
		t.Helper()
		rows, err := c.ListDailySummaries(ctx, from)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			if r.OrganizationID == org {
				out = append(out, r.Day.Format("2006-01-02"))
			}
		}
		return out
	}
	if got := days(d24); len(got) != 2 {
		t.Errorf("from the first day itself, inclusive: %v", got)
	}
	if got := days(d25); len(got) != 1 || got[0] != "2026-11-25" {
		t.Errorf("from the second day: %v", got)
	}
	if got := days(d25.AddDate(0, 0, 1)); len(got) != 0 {
		t.Errorf("from after the second day: %v", got)
	}
}
