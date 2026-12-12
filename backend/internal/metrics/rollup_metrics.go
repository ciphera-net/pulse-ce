package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Dashboard rollups writer (PULSE-182, internal/aggregator's RollupWriter — rollups.go,
// rollup_writer.go). Decoupled from the 1-minute daily_stats cycle onto its own 30-60s loop; see
// migrations/207_dashboard_rollups.sql's rollup_state comment for why.

// RollupWriteDuration is the wall time of ONE dashboard-rollup write for ONE (site, site-local
// day), labelled by WHY it was due. "today"/"closed" are the ordinary due-list sources; "dirty" is
// a conviction- or reprocess-marked rewrite; "backfill" is cmd/recompute-daily-stats' -rollups
// path (and the equivalence tests' RecomputeRange-equivalent). Buckets run past 45s/60s on
// purpose: the writer's own per-pass start-budget is 45s, so a write that takes LONGER than a
// whole pass budget is exactly the shape worth a wide bucket to see, not to round away.
var RollupWriteDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "pulse_rollup_write_duration_seconds",
	Help:    "Wall time of one dashboard-rollup write for one (site, site-local day), by why it was due (today, closed, dirty, backfill)",
	Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 45, 60, 90, 120, 180},
}, []string{"day_kind"})

// RollupWriteFailures counts a dashboard-rollup write that did not commit — a context
// cancellation, a statement_timeout trip (rollupStatementTimeout, rollups.go), or any other
// error. Deliberately NOT labelled by reason: the accompanying log line carries the error, and
// splitting this into a *Vec before any alert needs it to be would risk the same "cell never
// warmed, alert permanently silent" trap internal/metrics/warming_test.go exists to catch.
// UsageCheckOrgFailures counts orgs whose pageview usage the 6-hourly usage checker could not
// measure (PUL-16). Each one keeps its last known hard-ceiling state for the tick; a sustained rise
// means enforcement is running on stale numbers.
var UsageCheckOrgFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_usage_check_org_failures_total",
	Help: "Orgs whose pageview usage the usage checker could not measure, cumulative",
})

var RollupWriteFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_rollup_write_failures_total",
	Help: "Dashboard-rollup writes that failed to commit, cumulative",
})

// RollupDueRows is the size of the due list the writer built at the START of its most recent
// pass, before the per-pass start-budget (rollupPassStartBudget) trimmed how many of them actually
// got started. A gauge, not a counter: it is a snapshot of backlog size, not cumulative work.
var RollupDueRows = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_rollup_due_rows",
	Help: "Size of the due list the rollup writer built for its most recent pass, before the start-budget was applied",
})

// RollupOldestDirtySeconds is the age, in seconds, of the oldest rollup_state.dirty_since row at
// the start of the most recent pass — 0 when nothing is currently dirty. A gauge that climbs
// steadily is the writer falling behind the dirty-marking rate (conviction self-heal,
// reprocess.Trigger); a gauge that resets to near-zero and climbs again in a sawtooth is healthy.
var RollupOldestDirtySeconds = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_rollup_oldest_dirty_seconds",
	Help: "Age in seconds of the oldest dirty rollup_state row at the start of the most recent pass, 0 when none are dirty",
})

// RollupFunnelDefinitionStaleDays is how many stored funnels days the most recent pass found computed before one of
// their site's funnels was created or changed its steps (PUL-97): days that funnel reads live until the writer
// rewrites them for it alone (the definition tier). Since PUL-97 a funnel edit marks nothing dirty, so this, not
// pulse_rollup_oldest_dirty_seconds, is the backlog an edit leaves: back to 0 a while after an edit is healthy,
// staying up is the writer not reaching them.
var RollupFunnelDefinitionStaleDays = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_rollup_funnel_definition_stale_days",
	Help: "Stored funnels days computed before one of their site's funnel definitions, at the start of the most recent pass",
})

// RollupOldestTodaySeconds is A2's own staleness gauge (PULSE-182 fix-round w3): the largest
// (now - computed_at) over every TODAY rollup_state row of a currently active site, at the start
// of the most recent pass, pre-warmed — 0 when every active site's today row is fresh or none
// exist yet (a brand new site with no rollup_state row at all does not count: there is no
// computed_at to measure an age from). It is the today-tier counterpart to
// RollupOldestDirtySeconds: that gauge watches the dirty backlog, but a today row can fall behind
// with ZERO dirty rows at all if the writer itself is saturated (too many active sites for
// rollupMaxConcurrentWriters/rollupPassStartBudget to reach every pass) — this gauge is what
// catches that shape. It should stay roughly bounded by max(60s, 10×duration_ms) for the single
// most overdue active site under normal load; a gauge that climbs without bound means the TODAY
// tier itself is falling behind, not merely the dirty one.
var RollupOldestTodaySeconds = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_rollup_oldest_today_seconds",
	Help: "Age in seconds of the largest (now - computed_at) over today's rollup_state rows for active sites, at the start of the most recent pass, 0 when none are stale or none exist",
})

func init() {
	// Pre-warmed so a future alert against any one of these day_kind values is never silently
	// unwritable — see internal/metrics/warming_test.go's own rationale for *Vec cells.
	for _, dayKind := range []string{"today", "closed", "dirty", "backfill"} {
		RollupWriteDuration.WithLabelValues(dayKind)
	}
}

// RollupDaysFrozen counts rollup writes refused because the day starts before the site's frozen
// boundary (database.RollupsFrozenBefore: its raw events are purged or about to be), by kind and by
// day kind (today/closed/dirty/backfill). Not a failure: the day's stored rollups are all that is
// left of it. A rise on the live writer's kinds means dirty marks are landing on purged days; a rise
// on backfill is a backfill reaching past retention.
var RollupDaysFrozen = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_rollup_days_frozen_total",
	Help: "Rollup writes refused because the day is before the site's retention-frozen boundary",
}, []string{"kind", "day_kind"})

// page_daily on ClickHouse (PUL-17 Phase 2, database/page_daily_ch.go): the legacy aggregator
// writes pulse.page_daily beside the Postgres table, and the two page_daily readers move to it.

// PageDailyCHWriteFailures counts ClickHouse page_daily writes that failed — a day's dual write
// (the day then stays due and is retried next cycle, aggregateSite), an analytics reset's deletion
// (the reset answers 500 and is retried by the person who asked for it), or an orphan sweep pass
// that did not finish (retried next aggregator cycle; database.SweepPageDailyCHOrphans). Not
// labelled: the log line carries the error, and an unwarmed *Vec cell is the silent-alert trap
// warming_test.go exists for.
var PageDailyCHWriteFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_page_daily_ch_write_failures_total",
	Help: "ClickHouse page_daily writes (day dual-writes, reset deletions, orphan sweep passes) that failed, cumulative",
})

// PageDailyCHOrphansDeleted counts sites whose ClickHouse page_daily rows the orphan sweep removed
// because the site no longer exists in Postgres (database.SweepPageDailyCHOrphans). Each one is a
// site deletion's ClickHouse half; a steady rise with no site deletions behind it means rows are
// being written for sites that are already gone.
var PageDailyCHOrphansDeleted = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_page_daily_ch_orphans_deleted_total",
	Help: "Sites whose ClickHouse page_daily rows were removed because the site no longer exists in Postgres, cumulative",
})

// PageDailyCHRowsWritten counts rows the ClickHouse page_daily writer inserted: "row" for a new or
// changed path, "tombstone" for a path that left a day (or a site reset). Only changed paths are
// written, so in steady state this tracks traffic on today's new paths, not the day's size.
var PageDailyCHRowsWritten = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_page_daily_ch_rows_written_total",
	Help: "Rows the ClickHouse page_daily writer inserted, by kind (row, tombstone)",
}, []string{"kind"})

// FunnelDailyCHWriteFailures counts ClickHouse funnel_daily writes that failed — a day's write
// inside the funnels rollup transaction (the transaction then rolls back and the day stays due or
// dirty, database.WriteFunnelDailyDayCH), an analytics reset's deletion (answered 500), or an
// orphan sweep pass that did not finish (retried next aggregator cycle). Not labelled, like its
// page_daily twin.
var FunnelDailyCHWriteFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_funnel_daily_ch_write_failures_total",
	Help: "ClickHouse funnel_daily writes (day writes, reset deletions, orphan sweep passes) that failed, cumulative",
})

// FunnelDailyCHOrphansDeleted counts funnels whose ClickHouse funnel_daily rows the orphan sweep
// removed because the funnel (or its site) no longer exists in Postgres.
var FunnelDailyCHOrphansDeleted = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_funnel_daily_ch_orphans_deleted_total",
	Help: "Funnels whose ClickHouse funnel_daily rows were removed because the funnel no longer exists in Postgres, cumulative",
})

// FunnelDailyCHRowsWritten counts rows the ClickHouse funnel_daily writer inserted: "row" for a new
// or changed (funnel, step) of a day, "tombstone" for a step a funnel no longer has. Only changed
// steps are written.
var FunnelDailyCHRowsWritten = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_funnel_daily_ch_rows_written_total",
	Help: "Rows the ClickHouse funnel_daily writer inserted, by kind (row, tombstone)",
}, []string{"kind"})

func init() {
	for _, kind := range []string{"row", "tombstone"} {
		PageDailyCHRowsWritten.WithLabelValues(kind)
		FunnelDailyCHRowsWritten.WithLabelValues(kind)
	}
}
