//go:build !community

package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// MonthlyUpcoming is one workspace's monthly summary that has not gone yet: the month it would summarise, its slot
// (the 1st at 08:00 in the oldest site's timezone), when it is due (the slot, or the end of the latest-ending site's
// month) and what would stop it now. The operator's upcoming-emails view (LifecycleUpcoming) lists it. It is read
// the way the monthly pass reads it (monthly_summary_job.go), so the two cannot disagree on when.
type MonthlyUpcoming struct {
	OrganizationID string
	// Month is the month's first day, a civil date at UTC midnight.
	Month time.Time
	Slot  time.Time
	Due   time.Time
	// Zone is the oldest site's timezone, the slot's.
	Zone string
	// Blocked is the floor's word, "floor:MONTHLY_SUMMARY_NOT_BEFORE" or "not_configured:MONTHLY_SUMMARY_NOT_BEFORE";
	// the kill switches are the view's to add.
	Blocked []string
}

// UpcomingSlots lists every workspace's monthly summary still to go at now: the month its most recent slot summarises
// while that month is neither finished nor past its window, and the next slot's month. Read-only: it claims
// nothing.
func (j *MonthlySummaryJob) UpcomingSlots(ctx context.Context, now time.Time) ([]MonthlyUpcoming, error) {
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	rows, err := j.db.ListMonthlySummaries(ctx, now.AddDate(0, 0, -monthlySummaryLookBackDays))
	if err != nil {
		return nil, fmt.Errorf("list recorded months: %w", err)
	}
	recorded := make(map[string]database.MonthlySummaryRow, len(rows))
	for _, r := range rows {
		recorded[monthlyKey(r.OrganizationID, r.MonthStart)] = r
	}
	var out []MonthlyUpcoming
	for _, ws := range groupMonthlySites(sites) {
		loc := database.SiteLocation(ws.sites[0])
		slot, month := MonthlySlot(now, loc)
		for i := 0; i < 2; i++ {
			due := monthlyDue(slot, month, ws.sites)
			r, seen := recorded[monthlyKey(ws.orgID, month)]
			finished := seen && (r.Status != database.MonthlySummaryClaimed || now.Sub(r.ClaimedAt) < monthlySummaryStaleClaim)
			if !finished && now.Sub(due) <= monthlySummaryWindow {
				out = append(out, MonthlyUpcoming{
					OrganizationID: ws.orgID,
					Month:          month,
					Slot:           slot,
					Due:            due,
					Zone:           loc.String(),
					Blocked:        j.monthlyFloorBlockers(slot),
				})
			}
			slot = time.Date(slot.Year(), slot.Month()+1, 1, monthlySummarySendHour, 0, 0, 0, loc)
			month = month.AddDate(0, 1, 0)
		}
	}
	return out, nil
}

// monthlyFloorBlockers is what the floor says about a slot: unset (the job never started), or a slot before it.
func (j *MonthlySummaryJob) monthlyFloorBlockers(slot time.Time) []string {
	switch {
	case j.cfg.NotBefore.IsZero():
		return []string{upcomingNotConfigured("MONTHLY_SUMMARY_NOT_BEFORE")}
	case slot.Before(j.cfg.NotBefore):
		return []string{upcomingFloor("MONTHLY_SUMMARY_NOT_BEFORE")}
	}
	return nil
}
