package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The yearly summary's site list is the weekly summary's (ListWeeklySummarySites), so its demo fence is pinned by
// TestDemoFenceNotifiersWeeklySummarySites and its caller by TestDemoFenceNotifiersEveryJobListsThroughAFencedQuery.

// TestYearlySummaryClaims pins migration 280's record: a year is claimed once, taken over only when its claim went
// stale while still claimed, finished once, and must start on 1 January. Self-skips without TEST_DATABASE_URL; named in
// ci/selectors/test/integration/internal/database/yearly-summary.txt.
func TestYearlySummaryClaims(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM yearly_summaries WHERE organization_id = $1`, org) })
	year := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2027, 1, 1, 7, 30, 0, 0, time.UTC)
	claim := func(at time.Time) bool {
		t.Helper()
		ok, err := c.ClaimYearlySummary(ctx, org, year, at, at.Add(-30*time.Minute))
		if err != nil {
			t.Fatalf("ClaimYearlySummary: %v", err)
		}
		return ok
	}
	if !claim(now) {
		t.Fatal("the first claim must take the year")
	}
	if claim(now.Add(10 * time.Minute)) {
		t.Error("a claim 10 minutes old belongs to the pass that holds it")
	}
	if !claim(now.Add(40 * time.Minute)) {
		t.Error("a claim 40 minutes old, never finished, is taken over")
	}
	if err := c.FinishYearlySummary(ctx, org, year, database.YearlySummarySent, 2, now.Add(41*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if claim(now.Add(3 * time.Hour)) {
		t.Error("a finished year is never claimed again")
	}
	if err := c.FinishYearlySummary(ctx, org, year, database.YearlySummaryQuiet, 0, now.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := c.ListYearlySummaries(ctx, year)
	if err != nil {
		t.Fatal(err)
	}
	var found *database.YearlySummaryRow
	for i := range rows {
		if rows[i].OrganizationID == org {
			found = &rows[i]
		}
	}
	if found == nil || found.Status != database.YearlySummarySent || !found.YearStart.Equal(year) {
		t.Errorf("the row reads back sent for the year's first day, never rewritten: %+v", found)
	}
	var sites int
	if err := c.DB().QueryRow(`SELECT sites FROM yearly_summaries WHERE organization_id = $1`, org).Scan(&sites); err != nil || sites != 2 {
		t.Errorf("sites recorded: %d %v", sites, err)
	}
	for _, notFirst := range []time.Time{year.AddDate(0, 0, 1), year.AddDate(0, 1, 0), year.AddDate(1, 0, -1), year.AddDate(0, 6, 0)} {
		if _, err := c.ClaimYearlySummary(ctx, org, notFirst, now, now); err == nil {
			t.Errorf("%s does not start a year: the table must refuse it", notFirst.Format("2006-01-02"))
		}
	}
}

// TestYearlySummaryDecemberOnlyIsAStatus: a year whose visits all fall in December is finished as december_only, a
// status the table accepts (its CHECK lists it) and that reads back as itself.
func TestYearlySummaryDecemberOnlyIsAStatus(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM yearly_summaries WHERE organization_id = $1`, org) })
	year := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2027, 1, 1, 7, 30, 0, 0, time.UTC)
	if ok, err := c.ClaimYearlySummary(ctx, org, year, now, now.Add(-30*time.Minute)); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := c.FinishYearlySummary(ctx, org, year, database.YearlySummaryDecemberOnly, 0, now.Add(time.Minute)); err != nil {
		t.Fatalf("december_only was refused: %v", err)
	}
	rows, err := c.ListYearlySummaries(ctx, year)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.OrganizationID == org {
			if r.Status != database.YearlySummaryDecemberOnly {
				t.Errorf("status = %q, want december_only", r.Status)
			}
			return
		}
	}
	t.Error("the row was not listed")
}

// TestYearlySummaryListsFromAFirstDay: the list is bounded below by a calendar day (the pass's look-back), inclusive,
// and a row reads back as its own civil date.
func TestYearlySummaryListsFromAFirstDay(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM yearly_summaries WHERE organization_id = $1`, org) })
	y26 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	y27 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2028, 1, 1, 7, 30, 0, 0, time.UTC)
	for _, y := range []time.Time{y26, y27} {
		if ok, err := c.ClaimYearlySummary(ctx, org, y, now, now.Add(-30*time.Minute)); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", y.Format("2006"), ok, err)
		}
	}
	years := func(from time.Time) []string {
		t.Helper()
		rows, err := c.ListYearlySummaries(ctx, from)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			if r.OrganizationID == org {
				out = append(out, r.YearStart.Format("2006-01-02"))
			}
		}
		return out
	}
	if got := years(y26); len(got) != 2 {
		t.Errorf("from the first day itself, inclusive: %v", got)
	}
	if got := years(y26.AddDate(0, 0, 1)); len(got) != 1 || got[0] != "2027-01-01" {
		t.Errorf("from the day after 2026's first: %v", got)
	}
	if got := years(y27.AddDate(0, 0, 1)); len(got) != 0 {
		t.Errorf("from after 2027's first: %v", got)
	}
}
