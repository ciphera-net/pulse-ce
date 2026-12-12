package aggregator

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── the ClickHouse page_daily orphan sweep's cadence (PUL-17 Phase 2) ─────────────────────────
//
// database.SweepPageDailyCHOrphans removes pulse.page_daily rows of sites that no longer exist in
// Postgres — the ClickHouse half of every site deletion path at once (its doc comment). It runs
// here, at the end of the aggregator's cycle and under the aggregator's distributed lock, because
// the aggregator is what writes those rows: one writer for the table's whole lifecycle.

// pageDailyOrphanSweepInterval is how long a SUCCESSFUL sweep holds before the next one. Hourly:
// a deleted site's page history leaves ClickHouse within about an hour of its Postgres rows, and
// a pass that finds nothing costs one DISTINCT over the table's site_id column plus one primary-key
// lookup in Postgres.
const pageDailyOrphanSweepInterval = time.Hour

// pageDailyOrphanSweepTimeout bounds one pass. A deletion is a synchronous mutation of the parts
// that hold the site; a minute per deleted site would already be extraordinary.
const pageDailyOrphanSweepTimeout = 5 * time.Minute

// pageDailyOrphanSweepGate decides whether this cycle sweeps: when no sweep has succeeded yet, or
// the last success is pageDailyOrphanSweepInterval old.
//
// 🔴 A FAILURE IS NEVER RECORDED — the same contract as convictionSpanCache (selfheal.go): a pass
// that fails (ClickHouse down, Postgres unreadable, one deletion refused) leaves the gate exactly
// as it was, so the very next cycle (~60 s later) sweeps again, rather than leaving a deleted
// site's rows in place for another hour on a transient error.
type pageDailyOrphanSweepGate struct {
	mu          sync.Mutex
	hasRun      bool
	succeededAt time.Time
}

func (g *pageDailyOrphanSweepGate) due(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.hasRun || now.Sub(g.succeededAt) >= pageDailyOrphanSweepInterval
}

func (g *pageDailyOrphanSweepGate) succeeded(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hasRun = true
	g.succeededAt = now
}

// sweepPageDailyCHOrphans runs one orphan sweep when due. With no ClickHouse writer installed it
// does nothing (and the sweep itself would be a no-op). Its error is logged at ERROR and counted by
// the sweep; it never fails the cycle, whose day writes have already happened.
func (a *Aggregator) sweepPageDailyCHOrphans(ctx context.Context, now time.Time) {
	if !database.PageDailyCHWriterInstalled() || !a.pageDailyOrphanGate.due(now) {
		return
	}
	sweepCtx, cancel := context.WithTimeout(ctx, pageDailyOrphanSweepTimeout)
	defer cancel()
	res, err := a.db.SweepPageDailyCHOrphans(sweepCtx)
	if err != nil {
		slog.Error("page_daily clickhouse orphan sweep failed; retried next cycle",
			"sites", res.Sites, "orphans", res.Orphans, "deleted", res.Deleted, "error", err)
		return
	}
	a.pageDailyOrphanGate.succeeded(now)
	if res.Deleted > 0 {
		slog.Info("page_daily clickhouse orphan sweep removed deleted sites' rows",
			"sites", res.Sites, "deleted", res.Deleted)
	}
}
