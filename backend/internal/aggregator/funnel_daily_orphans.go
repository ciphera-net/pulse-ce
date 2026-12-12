package aggregator

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── the ClickHouse funnel_daily orphan sweep's cadence (PUL-17 Phase 2) ───────────────────────
//
// database.SweepFunnelDailyCHOrphans removes pulse.funnel_daily rows of funnels that no longer
// exist in Postgres — the ClickHouse half of a funnel deletion and of every site deletion path
// (funnels go with their site through a foreign key). It runs at the end of the legacy aggregator's
// cycle, under the aggregator's distributed lock, beside the page_daily sweep and on the same
// cadence and failure contract (pagedaily_orphans.go): hourly after a success, the very next cycle
// after a failure. The funnels rollup writer itself runs in the RollupWriter loop, which has no
// end-of-pass hook of this shape; the sweep needs none of that writer's state, only the two stores.

// sweepFunnelDailyCHOrphans runs one orphan sweep when due. With no ClickHouse writer installed it
// does nothing. Its error is logged at ERROR and counted by the sweep; it never fails the cycle.
func (a *Aggregator) sweepFunnelDailyCHOrphans(ctx context.Context, now time.Time) {
	if !database.FunnelDailyCHWriterInstalled() || !a.funnelDailyOrphanGate.due(now) {
		return
	}
	sweepCtx, cancel := context.WithTimeout(ctx, pageDailyOrphanSweepTimeout)
	defer cancel()
	res, err := a.db.SweepFunnelDailyCHOrphans(sweepCtx)
	if err != nil {
		slog.Error("funnel_daily clickhouse orphan sweep failed; retried next cycle",
			"funnels", res.Funnels, "orphans", res.Orphans, "deleted", res.Deleted, "error", err)
		return
	}
	a.funnelDailyOrphanGate.succeeded(now)
	if res.Deleted > 0 {
		slog.Info("funnel_daily clickhouse orphan sweep removed deleted funnels' rows",
			"funnels", res.Funnels, "deleted", res.Deleted)
	}
}
