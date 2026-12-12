package api

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// GoalConversions counts a goal's conversions on one site between start (inclusive) and end (exclusive), for the
// first-conversion sweep (jobs.GoalFirstConversionJob, copy round 9 N5): it satisfies jobs.GoalConversionReader. The
// dashboard's own goals read under the growth reports' surface (CH_READ_REPORTS), as the workspace traffic pass's, so a
// "first conversion" is one the goals card counts: visible events only (not excluded, not convicted), and what Pulse
// measured (NativeCount), never an imported part.
func (s *SummaryReader) GoalConversions(ctx context.Context, site *database.Site, eventName string, start, end time.Time) (int64, error) {
	return goalConversions(ctx, s.db, site, eventName, start, end)
}

// goalConversions is GoalConversions over any store (a test's is never routed). One read under the site's export
// query slot: a background sweep never competes with a person's export for the same site.
func goalConversions(ctx context.Context, db ReportPayloadStore, site *database.Site, eventName string, start, end time.Time) (int64, error) {
	if !end.After(start) {
		return 0, fmt.Errorf("goal conversions: empty window %s to %s", start, end)
	}
	ctx, cancel := context.WithTimeout(ctx, reportBuildBudget)
	defer cancel()
	last := end.Add(-time.Microsecond) // the reads' end is inclusive
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return 0, fmt.Errorf("load imported history: %w", err)
	}
	ctx = WithCHConsumer(database.WithImportScope(ctx, scope), CHReportsSurface)
	release, err := acquireExportQuerySlot(ctx, site.ID)
	if err != nil {
		return 0, err
	}
	defer release()
	goals, err := routedGoals(ctx, db, site, start, last, nil, reportGoalRankRows, func(c context.Context) ([]*database.GoalCountStat, error) {
		return db.GetGoalCounts(c, site.ID, start, last, reportGoalRankRows, nil)
	})
	if err != nil {
		return 0, fmt.Errorf("goal conversions: %w", err)
	}
	for _, g := range goals {
		if g != nil && g.EventName == eventName {
			return int64(g.NativeCount), nil
		}
	}
	return 0, nil
}
