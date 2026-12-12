//go:build !community

package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The weekly summary's schedule, read for the operator's upcoming-lifecycle-emails view (lifecycle_upcoming.go): when
// each workspace's next summary may go, by the job's own functions (WeeklySlot, weeklyDue) and the rules runOnce
// applies, so the view and the job cannot disagree about a slot. Read-only: nothing is claimed, read or sent.

// WeeklyUpcoming is one workspace's next weekly summary: the week it summarises and when it may go. Blocked names the
// floors that would stop it (the configuration, not the kill switches: the view asks those itself).
type WeeklyUpcoming struct {
	OrganizationID string
	// Week is the Monday of the week it summarises, a civil date at UTC midnight.
	Week time.Time
	// Slot is Monday 08:00 in the oldest site's timezone, Zone its name. Due is when it may go: the slot, or the end
	// of the latest-ending site's week when that is later (weeklyDue).
	Slot time.Time
	Due  time.Time
	Zone string
	// Blocked is "not_configured:WEEKLY_SUMMARY_NOT_BEFORE" while the job's floor is unset or unparseable (its loop
	// never started), "floor:WEEKLY_SUMMARY_NOT_BEFORE" for a slot before it (no slot before it is ever sent).
	Blocked []string
}

// UpcomingSlots returns, for every workspace the job reports on, the slots still to go at now: the one that has just
// passed, while it is unrecorded and inside weeklySummaryWindow (it goes on the next tick), and the one after it. A
// week the job has recorded, in any status, is not upcoming (runOnce skips it), and neither is one whose window closed
// (it is recorded missed or left alone, never sent late). It reads the same sites and recorded weeks runOnce reads.
func (j *WeeklySummaryJob) UpcomingSlots(ctx context.Context, now time.Time) ([]WeeklyUpcoming, error) {
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	rows, err := j.db.ListWeeklySummaries(ctx, now.AddDate(0, 0, -21))
	if err != nil {
		return nil, fmt.Errorf("list recorded weeks: %w", err)
	}
	recorded := make(map[string]database.WeeklySummaryRow, len(rows))
	for _, r := range rows {
		recorded[weeklyKey(r.OrganizationID, r.WeekStart)] = r
	}

	var out []WeeklyUpcoming
	for _, ws := range groupWeeklySites(sites) {
		loc := database.SiteLocation(ws.sites[0])
		slot, week := WeeklySlot(now, loc)
		// The slot that has just passed, then the next one. The next slot is the same wall-clock hour seven days on, so
		// a daylight-saving change in between moves its instant and not its hour.
		for i := 0; i < 2; i++ {
			due := weeklyDue(slot, week, ws.sites)
			r, seen := recorded[weeklyKey(ws.orgID, week)]
			// runOnce's own test for a week it will not touch: recorded and finished, or claimed and not yet stale.
			finished := seen && (r.Status != database.WeeklySummaryClaimed || now.Sub(r.ClaimedAt) < weeklySummaryStaleClaim)
			if !finished && now.Sub(due) <= weeklySummaryWindow {
				out = append(out, WeeklyUpcoming{
					OrganizationID: ws.orgID,
					Week:           week,
					Slot:           slot,
					Due:            due,
					Zone:           loc.String(),
					Blocked:        j.weeklyFloorBlockers(slot),
				})
			}
			slot = time.Date(slot.Year(), slot.Month(), slot.Day()+7, weeklySummarySendHour, 0, 0, 0, loc)
			week = week.AddDate(0, 0, 7)
		}
	}
	return out, nil
}

// weeklyFloorBlockers is what the job's NOT_BEFORE floor does to a slot: nothing before it is ever sent, and with no
// floor at all (main.go does not start the loop) nothing is sent.
func (j *WeeklySummaryJob) weeklyFloorBlockers(slot time.Time) []string {
	switch {
	case j.cfg.NotBefore.IsZero():
		return []string{"not_configured:WEEKLY_SUMMARY_NOT_BEFORE"}
	case slot.Before(j.cfg.NotBefore):
		return []string{"floor:WEEKLY_SUMMARY_NOT_BEFORE"}
	}
	return nil
}
