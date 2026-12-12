//go:build !community

package jobs

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// monthlyUpcomingRow is one UpcomingSlots row as a table compares it: instants in UTC, the month as its first day.
type monthlyUpcomingRow struct {
	Org, Month, Slot, Due, Zone string
	Blocked                     []string
}

func monthlyUpcomingRows(rows []MonthlyUpcoming) []monthlyUpcomingRow {
	out := []monthlyUpcomingRow{}
	for _, r := range rows {
		out = append(out, monthlyUpcomingRow{r.OrganizationID, r.Month.Format("2006-01-02"), r.Slot.UTC().Format(time.RFC3339),
			r.Due.UTC().Format(time.RFC3339), r.Zone, r.Blocked})
	}
	return out
}

// twoMonthlyWorkspaces: orgA's oldest site is in Brussels and a newer one in Los Angeles, whose month ends an hour after
// the Brussels slot; orgB has one Brussels site.
func twoMonthlyWorkspaces() *fakeMonthlyStore {
	return newFakeMonthlyStore(
		monthlySite("a-old", orgA, "a.example", "Europe/Brussels", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		monthlySite("a-la", orgA, "la.example", "America/Los_Angeles", time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)),
		monthlySite("b-1", orgB, "b.example", "Europe/Brussels", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
	)
}

func TestMonthlyUpcomingSlots(t *testing.T) {
	ctx := context.Background()
	monthRow := func(org string, month time.Time, status string, claimed time.Time) database.MonthlySummaryRow {
		return database.MonthlySummaryRow{OrganizationID: org, MonthStart: month, Status: status, ClaimedAt: claimed}
	}
	for _, tc := range []struct {
		name  string
		now   time.Time
		setup func(j *MonthlySummaryJob, f *featurestest.Fake, s *fakeMonthlyStore)
		want  []monthlyUpcomingRow
	}{
		{
			// October's slot (1 November) is past its window; November's is next. The Los Angeles site's November ends
			// at 08:00 UTC on 1 December, an hour after the Brussels slot, so orgA's email waits for it.
			name: "mid-month: the next month, held for a western site",
			now:  time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			want: []monthlyUpcomingRow{
				{orgA, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "no floor: the job never started",
			now:  time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			setup: func(j *MonthlySummaryJob, _ *featurestest.Fake, _ *fakeMonthlyStore) {
				j.cfg.NotBefore = time.Time{}
			},
			want: []monthlyUpcomingRow{
				{orgA, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T08:00:00Z", "Europe/Brussels", []string{"not_configured:MONTHLY_SUMMARY_NOT_BEFORE"}},
				{orgB, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T07:00:00Z", "Europe/Brussels", []string{"not_configured:MONTHLY_SUMMARY_NOT_BEFORE"}},
			},
		},
		{
			name: "a slot before the floor",
			now:  time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			setup: func(j *MonthlySummaryJob, _ *featurestest.Fake, _ *fakeMonthlyStore) {
				j.cfg.NotBefore = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			},
			want: []monthlyUpcomingRow{
				{orgA, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T08:00:00Z", "Europe/Brussels", []string{"floor:MONTHLY_SUMMARY_NOT_BEFORE"}},
				{orgB, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T07:00:00Z", "Europe/Brussels", []string{"floor:MONTHLY_SUMMARY_NOT_BEFORE"}},
			},
		},
		{
			// 1 December 07:30 UTC: November is due (orgA's an hour later) and December's slot, on 1 January, follows.
			name: "the 1st, after the slot: this month and the next, across the year",
			now:  decemberFirstSlot,
			want: []monthlyUpcomingRow{
				{orgA, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T08:00:00Z", "Europe/Brussels", nil},
				{orgA, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T07:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "a month already sent is not listed",
			now:  decemberFirstSlot,
			setup: func(_ *MonthlySummaryJob, _ *featurestest.Fake, s *fakeMonthlyStore) {
				s.rows[monthlyKey(orgB, novemberMonth)] = monthRow(orgB, novemberMonth, database.MonthlySummarySent, decemberFirstSlot.Add(-20*time.Minute))
			},
			want: []monthlyUpcomingRow{
				{orgA, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T08:00:00Z", "Europe/Brussels", nil},
				{orgA, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "a month the other replica claimed 10 minutes ago is being sent, so it is not listed",
			now:  decemberFirstSlot,
			setup: func(_ *MonthlySummaryJob, _ *featurestest.Fake, s *fakeMonthlyStore) {
				s.rows[monthlyKey(orgB, novemberMonth)] = monthRow(orgB, novemberMonth, database.MonthlySummaryClaimed, decemberFirstSlot.Add(-10*time.Minute))
			},
			want: []monthlyUpcomingRow{
				{orgA, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T08:00:00Z", "Europe/Brussels", nil},
				{orgA, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "a stale claim is tried again, so the month is still listed",
			now:  decemberFirstSlot,
			setup: func(_ *MonthlySummaryJob, _ *featurestest.Fake, s *fakeMonthlyStore) {
				s.rows[monthlyKey(orgB, novemberMonth)] = monthRow(orgB, novemberMonth, database.MonthlySummaryClaimed, decemberFirstSlot.Add(-40*time.Minute))
			},
			want: []monthlyUpcomingRow{
				{orgA, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T08:00:00Z", "Europe/Brussels", nil},
				{orgA, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-11-01", "2026-12-01T07:00:00Z", "2026-12-01T07:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			// More than 24 hours after November's due instant: never sent late, so only December's is to come.
			name: "past the window, only the next month",
			now:  time.Date(2026, 12, 2, 8, 30, 0, 0, time.UTC),
			want: []monthlyUpcomingRow{
				{orgA, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-12-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := twoMonthlyWorkspaces()
			j, flags := newMonthlyJob(store, &fakeMonthlyReader{}, tc.now)
			if tc.setup != nil {
				tc.setup(j, flags, store)
			}
			got, err := j.UpcomingSlots(ctx, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if rows := monthlyUpcomingRows(got); !reflect.DeepEqual(rows, tc.want) {
				t.Errorf("rows\n got %+v\nwant %+v", rows, tc.want)
			}
			if len(store.produced) != 0 || len(store.finished) != 0 {
				t.Errorf("a read claims and sends nothing: produced %d, finished %v", len(store.produced), store.finished)
			}
		})
	}
}
