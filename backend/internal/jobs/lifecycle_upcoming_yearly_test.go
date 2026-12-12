//go:build !community

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

type upcomingFakeYearly struct {
	rows   []YearlyUpcoming
	err    error
	gotNow time.Time
}

func (y *upcomingFakeYearly) UpcomingSlots(_ context.Context, now time.Time) ([]YearlyUpcoming, error) {
	y.gotNow = now
	return y.rows, y.err
}

// TestUpcomingYearlySummary: the yearly summary's slots are rows of their own source, stopped by their own kill switch
// and the umbrella (never by the monthly's), carry their workspace's timezone, and a view with no yearly source lists
// none.
func TestUpcomingYearlySummary(t *testing.T) {
	now := mustTime("2026-12-28T12:00:00Z")
	yearly := &upcomingFakeYearly{rows: []YearlyUpcoming{
		{OrganizationID: upOrg1, Year: mustTime("2026-01-01T00:00:00Z"), Slot: mustTime("2027-01-01T07:00:00Z"),
			Due: mustTime("2027-01-01T08:00:00Z"), Zone: "Europe/Brussels"},
		{OrganizationID: upOrg2, Year: mustTime("2026-01-01T00:00:00Z"), Slot: mustTime("2027-01-01T07:00:00Z"),
			Due: mustTime("2027-01-01T07:00:00Z"), Zone: "Europe/Brussels", Blocked: []string{"floor:YEARLY_SUMMARY_NOT_BEFORE"}},
	}}
	build := func(flags *featurestest.Fake, y yearlyUpcomingSource) *LifecycleUpcoming {
		store := &upcomingFakeStore{sites: []*database.Site{
			weeklySite("s-old", upOrg1, "old.example", "Europe/Brussels", mustTime("2026-01-01T00:00:00Z")),
		}}
		u := NewLifecycleUpcoming(store, &upcomingFakeWeekly{}, &upcomingFakeMonthly{}, flags, fullUpcomingRules(), func() time.Time { return now })
		if y != nil {
			u.SetYearly(y)
		}
		return u
	}
	res, err := build(clearFlags(), yearly).Upcoming(context.Background(), 7, "")
	if err != nil {
		t.Fatal(err)
	}
	if !yearly.gotNow.Equal(now) {
		t.Errorf("the yearly schedule is read at the view's clock: %s", yearly.gotNow)
	}
	got := map[string]UpcomingEmail{}
	for _, r := range res.Rows {
		if r.Source != UpcomingSourceYearlySummary {
			t.Errorf("only yearly rows from this fixture: %+v", r)
		}
		got[r.OrganizationID] = r
	}
	one := got[upOrg1]
	if len(got) != 2 || one.EmailType != "summary_yearly" || one.Precision != UpcomingPrecisionWithin17m || one.DueAt.Format(time.RFC3339) != "2027-01-01T08:00:00Z" ||
		one.Basis != "yearly slot 1 January 08:00 Europe/Brussels, year 2026, held until the last site's year ends" {
		t.Errorf("rows %+v", res.Rows)
	}
	if one.Timezone == nil || *one.Timezone != "Europe/Brussels" {
		t.Errorf("the workspace's timezone is its oldest site's: %v", one.Timezone)
	}
	if b := got[upOrg2].BlockedBy; len(b) != 1 || b[0] != "floor:YEARLY_SUMMARY_NOT_BEFORE" {
		t.Errorf("the floor's word reaches the row: %v", b)
	}

	engaged := func(flag string) *featurestest.Fake { f := clearFlags(); f.Set(flag, true); return f }
	for flag, want := range map[string]string{
		features.YearlySummaryDisabled: "kill_switch:yearly-summary-disabled",
		features.CustomerEmailDisabled: "kill_switch:customer-email-disabled",
	} {
		res, err := build(engaged(flag), yearly).Upcoming(context.Background(), 7, upOrg1)
		if err != nil || len(res.Rows) != 1 || len(res.Rows[0].BlockedBy) == 0 || res.Rows[0].BlockedBy[0] != want {
			t.Errorf("%s: %v %+v", flag, err, res)
		}
	}
	res, err = build(engaged(features.MonthlySummaryDisabled), yearly).Upcoming(context.Background(), 7, upOrg1)
	if err != nil || len(res.Rows) != 1 || len(res.Rows[0].BlockedBy) != 0 {
		t.Errorf("the monthly summary's switch does not stop the yearly: %v %+v", err, res)
	}

	if res, err = build(clearFlags(), nil).Upcoming(context.Background(), 7, ""); err != nil || len(res.Rows) != 0 {
		t.Errorf("a view without a yearly source lists none: %v %+v", err, res)
	}
	if _, err = build(clearFlags(), &upcomingFakeYearly{err: errors.New("boom")}).Upcoming(context.Background(), 7, ""); err == nil {
		t.Errorf("a failed yearly read fails the whole answer")
	}
}
