//go:build !community

package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
)

// YearlyUpcoming is one workspace's yearly summary that has not gone yet: the year it would summarise, its slot
// (1 January at 08:00 in the oldest site's timezone), when it is due (the slot, or the end of the latest-ending site's
// year) and what would stop it now. The operator's upcoming-emails view (LifecycleUpcoming) lists it. It is read the
// way the yearly pass reads it (yearly_summary_job.go), so the two cannot disagree on when.
type YearlyUpcoming struct {
	OrganizationID string
	// Year is the year's first day, a civil date at UTC midnight.
	Year time.Time
	Slot time.Time
	Due  time.Time
	// Zone is the oldest site's timezone, the slot's.
	Zone string
	// Blocked is the floor's word, "floor:YEARLY_SUMMARY_NOT_BEFORE" or "not_configured:YEARLY_SUMMARY_NOT_BEFORE";
	// the kill switches are the view's to add.
	Blocked []string
}

// UpcomingSlots lists every workspace's yearly summary still to go at now: the year its most recent slot summarises
// while that year is neither finished nor past its window, and the next slot's year. A workspace outside the
// yearly-summary beta is left out, as the pass leaves it out (no claim, no email): a row for it would announce an
// email the job never asks for. Read-only: it claims nothing.
func (j *YearlySummaryJob) UpcomingSlots(ctx context.Context, now time.Time) ([]YearlyUpcoming, error) {
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	rows, err := j.db.ListYearlySummaries(ctx, now.AddDate(0, 0, -yearlySummaryLookBackDays))
	if err != nil {
		return nil, fmt.Errorf("list recorded years: %w", err)
	}
	recorded := make(map[string]database.YearlySummaryRow, len(rows))
	for _, r := range rows {
		recorded[yearlyKey(r.OrganizationID, r.YearStart)] = r
	}
	var out []YearlyUpcoming
	for _, ws := range groupYearlySites(sites) {
		if !j.flags.Enabled(features.YearlySummary, features.Subject{OrganizationID: ws.orgID}) {
			continue
		}
		loc := database.SiteLocation(ws.sites[0])
		slot, year := YearlySlot(now, loc)
		for i := 0; i < 2; i++ {
			due := yearlyDue(slot, year, ws.sites)
			r, seen := recorded[yearlyKey(ws.orgID, year)]
			finished := seen && (r.Status != database.YearlySummaryClaimed || now.Sub(r.ClaimedAt) < yearlySummaryStaleClaim)
			if !finished && now.Sub(due) <= yearlySummaryWindow {
				out = append(out, YearlyUpcoming{
					OrganizationID: ws.orgID,
					Year:           year,
					Slot:           slot,
					Due:            due,
					Zone:           loc.String(),
					Blocked:        j.yearlyFloorBlockers(slot),
				})
			}
			slot = time.Date(slot.Year()+1, time.January, 1, yearlySummarySendHour, 0, 0, 0, loc)
			year = year.AddDate(1, 0, 0)
		}
	}
	return out, nil
}

// yearlyFloorBlockers is what the floor says about a slot: unset (the job never started), or a slot before it.
func (j *YearlySummaryJob) yearlyFloorBlockers(slot time.Time) []string {
	switch {
	case j.cfg.NotBefore.IsZero():
		return []string{upcomingNotConfigured("YEARLY_SUMMARY_NOT_BEFORE")}
	case slot.Before(j.cfg.NotBefore):
		return []string{upcomingFloor("YEARLY_SUMMARY_NOT_BEFORE")}
	}
	return nil
}
