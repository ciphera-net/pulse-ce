package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The monthly summary's site list is the weekly summary's (ListWeeklySummarySites), so its demo fence is pinned by
// TestDemoFenceNotifiersWeeklySummarySites and its caller by TestDemoFenceNotifiersEveryJobListsThroughAFencedQuery.

// TestMonthlySummaryClaims pins migration 266's record: a month is claimed once, taken over only when its claim went
// stale while still claimed, finished once, and must start on the 1st. Self-skips without TEST_DATABASE_URL; named in
// ci/selectors/test/integration/internal/database/monthly-summary.txt.
func TestMonthlySummaryClaims(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM monthly_summaries WHERE organization_id = $1`, org) })
	month := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC)
	claim := func(at time.Time) bool {
		t.Helper()
		ok, err := c.ClaimMonthlySummary(ctx, org, month, at, at.Add(-30*time.Minute))
		if err != nil {
			t.Fatalf("ClaimMonthlySummary: %v", err)
		}
		return ok
	}
	if !claim(now) {
		t.Fatal("the first claim must take the month")
	}
	if claim(now.Add(10 * time.Minute)) {
		t.Error("a claim 10 minutes old belongs to the pass that holds it")
	}
	if !claim(now.Add(40 * time.Minute)) {
		t.Error("a claim 40 minutes old, never finished, is taken over")
	}
	if err := c.FinishMonthlySummary(ctx, org, month, database.MonthlySummarySent, 2, now.Add(41*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if claim(now.Add(3 * time.Hour)) {
		t.Error("a finished month is never claimed again")
	}
	if err := c.FinishMonthlySummary(ctx, org, month, database.MonthlySummaryQuiet, 0, now.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := c.ListMonthlySummaries(ctx, month)
	if err != nil {
		t.Fatal(err)
	}
	var found *database.MonthlySummaryRow
	for i := range rows {
		if rows[i].OrganizationID == org {
			found = &rows[i]
		}
	}
	if found == nil || found.Status != database.MonthlySummarySent || !found.MonthStart.Equal(month) {
		t.Errorf("the row reads back sent for the month's first day, never rewritten: %+v", found)
	}
	var sites int
	if err := c.DB().QueryRow(`SELECT sites FROM monthly_summaries WHERE organization_id = $1`, org).Scan(&sites); err != nil || sites != 2 {
		t.Errorf("sites recorded: %d %v", sites, err)
	}
	for _, notFirst := range []time.Time{month.AddDate(0, 0, 1), month.AddDate(0, 0, 14), month.AddDate(0, 1, -1)} {
		if _, err := c.ClaimMonthlySummary(ctx, org, notFirst, now, now); err == nil {
			t.Errorf("%s does not start a month: the table must refuse it", notFirst.Format("2006-01-02"))
		}
	}
}

// TestMonthlySummaryListsFromAFirstDay: the list is bounded below by a calendar day (the pass's look-back), inclusive,
// and a December row reads back as its own civil date, the year boundary's month.
func TestMonthlySummaryListsFromAFirstDay(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM monthly_summaries WHERE organization_id = $1`, org) })
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	dec := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2027, 1, 1, 7, 30, 0, 0, time.UTC)
	for _, m := range []time.Time{nov, dec} {
		if ok, err := c.ClaimMonthlySummary(ctx, org, m, now, now.Add(-30*time.Minute)); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", m.Format("2006-01"), ok, err)
		}
	}
	months := func(from time.Time) []string {
		t.Helper()
		rows, err := c.ListMonthlySummaries(ctx, from)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			if r.OrganizationID == org {
				out = append(out, r.MonthStart.Format("2006-01-02"))
			}
		}
		return out
	}
	if got := months(nov); len(got) != 2 {
		t.Errorf("from the first day itself, inclusive: %v", got)
	}
	if got := months(nov.AddDate(0, 0, 1)); len(got) != 1 || got[0] != "2026-12-01" {
		t.Errorf("from the day after November's first: %v", got)
	}
	if got := months(dec.AddDate(0, 0, 1)); len(got) != 0 {
		t.Errorf("from after December's first: %v", got)
	}
}
