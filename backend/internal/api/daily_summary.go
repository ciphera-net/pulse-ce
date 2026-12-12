package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// DailySiteNumbers reads one site's day (midnight to midnight in the site's own timezone) and the same weekday a week
// before, for the daily summary (jobs.DailySummaryJob): it satisfies jobs.DailySummaryReader. The weekly summary's
// reads on one day (periodSiteNumbers), under the growth reports' surface (CH_READ_REPORTS): visitors as one range
// read, and both days routed together or not at all.
func (s *SummaryReader) DailySiteNumbers(ctx context.Context, site *database.Site, day time.Time) (jobs.WeeklySiteNumbers, error) {
	return dailySiteNumbers(ctx, s.db, site, day)
}

// dailySiteNumbers is DailySiteNumbers over any store (a test's is never routed): the day, and the same weekday a week
// before it.
func dailySiteNumbers(ctx context.Context, db ReportPayloadStore, site *database.Site, day time.Time) (jobs.WeeklySiteNumbers, error) {
	before := day.AddDate(0, 0, -7)
	return periodSiteNumbers(ctx, db, site, day, day, before, before, "daily summary")
}
