package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Journeys forward aggregator (PULSE-284, pulse-backend#992's atomic-day rewrite,
// internal/journeys.FlowAggregator).

// FlowDayCommitFailures counts a Journeys (site, day) job that did not commit — a
// database.CommitFlowDay transaction that rolled back entirely, for any reason: a refused
// ClickHouse write, a budget exhaustion against journeyWriteStatementTimeout/workerTimeout, a
// cancelled context. Deliberately NOT labelled by site or reason: this is an operator signal
// ("a day is not making forward progress"), not a per-site dashboard, and a *Vec here would risk
// the same "cell never warmed, alert permanently silent" trap internal/metrics/warming_test.go
// exists to catch. A day that keeps incrementing this every cycle (the aggregator's worker stops
// that site's queue at the first failure — see aggregator.go's worker — so a stuck day blocks the
// rest of that site's days rather than letting a later one complete first) is exactly the shape
// the production incident behind PULSE-284 was: see an internal note
// disk-saturation.md.
var FlowDayCommitFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_journeys_flow_day_commit_failures_total",
	Help: "Journeys (site, day) commits that failed to commit and rolled back entirely, cumulative",
})

// JourneysCHWriteFailures counts a Journeys ClickHouse write that failed (PUL-17): a producer's
// day write (the forward aggregator or a rebuild — the day is then NOT recorded complete in
// journey_day_state and is offered again next cycle, so this also increments FlowDayCommitFailures for the
// forward path), a reset's tombstones, or the retention purger's ClickHouse purge / garbage
// collection. Unlabelled for the same reason as FlowDayCommitFailures. A steady rise with
// ClickHouse up means the writer identity's grants or the tables are wrong.
var JourneysCHWriteFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_journeys_clickhouse_write_failures_total",
	Help: "Journeys ClickHouse writes (day writes, reset tombstones, retention purge, garbage collection) that failed, cumulative",
})
