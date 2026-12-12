//go:build !community

package jobs

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

type yearlyUpcomingRow struct {
	Org, Year, Slot, Due, Zone string
	Blocked                    []string
}

func yearlyUpcomingRows(rows []YearlyUpcoming) []yearlyUpcomingRow {
	out := []yearlyUpcomingRow{}
	for _, r := range rows {
		out = append(out, yearlyUpcomingRow{r.OrganizationID, r.Year.Format("2006-01-02"), r.Slot.UTC().Format(time.RFC3339),
			r.Due.UTC().Format(time.RFC3339), r.Zone, r.Blocked})
	}
	return out
}

func TestYearlyUpcomingSlots(t *testing.T) {
	ctx := context.Background()
	row := func(org string, status string, claimed time.Time) database.YearlySummaryRow {
		return database.YearlySummaryRow{OrganizationID: org, YearStart: year2026, Status: status, ClaimedAt: claimed}
	}
	twoWorkspaces := func() *fakeYearlyStore {
		return newFakeYearlyStore(
			monthlySite("a-old", orgA, "a.example", "Europe/Brussels", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
			monthlySite("a-la", orgA, "la.example", "America/Los_Angeles", time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)),
			monthlySite("b-1", orgB, "b.example", "Europe/Brussels", time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
		)
	}
	for _, tc := range []struct {
		name  string
		now   time.Time
		setup func(j *YearlySummaryJob, f *featurestest.Fake, s *fakeYearlyStore)
		want  []yearlyUpcomingRow
	}{
		{
			// The Los Angeles site's 2026 ends at 08:00 UTC on 1 January, an hour after the Brussels slot.
			name: "mid-year: the next year, held for a western site",
			now:  time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			want: []yearlyUpcomingRow{
				{orgA, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name:  "no floor: the job never started",
			now:   time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			setup: func(j *YearlySummaryJob, _ *featurestest.Fake, _ *fakeYearlyStore) { j.cfg.NotBefore = time.Time{} },
			want: []yearlyUpcomingRow{
				{orgA, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", []string{"not_configured:YEARLY_SUMMARY_NOT_BEFORE"}},
				{orgB, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", []string{"not_configured:YEARLY_SUMMARY_NOT_BEFORE"}},
			},
		},
		{
			name: "a slot before the floor",
			now:  time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			setup: func(j *YearlySummaryJob, _ *featurestest.Fake, _ *fakeYearlyStore) {
				j.cfg.NotBefore = time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)
			},
			want: []yearlyUpcomingRow{
				{orgA, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", []string{"floor:YEARLY_SUMMARY_NOT_BEFORE"}},
				{orgB, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", []string{"floor:YEARLY_SUMMARY_NOT_BEFORE"}},
			},
		},
		{
			name: "a workspace outside the beta is not listed",
			now:  time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
			setup: func(_ *YearlySummaryJob, f *featurestest.Fake, _ *fakeYearlyStore) {
				f.SetFor(features.YearlySummary, orgB)
			},
			want: []yearlyUpcomingRow{
				{orgB, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "the slot day: this year and the next",
			now:  yearFirstSlot,
			want: []yearlyUpcomingRow{
				{orgA, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgA, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
				{orgB, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "a year already sent (or december_only) is not listed",
			now:  yearFirstSlot,
			setup: func(_ *YearlySummaryJob, _ *featurestest.Fake, s *fakeYearlyStore) {
				s.rows[yearlyKey(orgB, year2026)] = row(orgB, database.YearlySummaryDecemberOnly, yearFirstSlot.Add(-20*time.Minute))
			},
			want: []yearlyUpcomingRow{
				{orgA, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgA, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "a stale claim is tried again, so the year is still listed",
			now:  yearFirstSlot,
			setup: func(_ *YearlySummaryJob, _ *featurestest.Fake, s *fakeYearlyStore) {
				s.rows[yearlyKey(orgB, year2026)] = row(orgB, database.YearlySummaryClaimed, yearFirstSlot.Add(-40*time.Minute))
			},
			want: []yearlyUpcomingRow{
				{orgA, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgA, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2026-01-01", "2027-01-01T07:00:00Z", "2027-01-01T07:00:00Z", "Europe/Brussels", nil},
				{orgB, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
		{
			name: "past the window, only the next year",
			now:  time.Date(2027, 1, 2, 8, 30, 0, 0, time.UTC),
			want: []yearlyUpcomingRow{
				{orgA, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T08:00:00Z", "Europe/Brussels", nil},
				{orgB, "2027-01-01", "2028-01-01T07:00:00Z", "2028-01-01T07:00:00Z", "Europe/Brussels", nil},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := twoWorkspaces()
			j, flags := newYearlyJob(store, &fakeYearlyReader{}, tc.now)
			if tc.setup != nil {
				tc.setup(j, flags, store)
			}
			got, err := j.UpcomingSlots(ctx, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if rows := yearlyUpcomingRows(got); !reflect.DeepEqual(rows, tc.want) {
				t.Errorf("rows\n got %+v\nwant %+v", rows, tc.want)
			}
			if len(store.produced) != 0 || len(store.finished) != 0 {
				t.Errorf("a read claims and sends nothing: produced %d, finished %v", len(store.produced), store.finished)
			}
		})
	}
}
