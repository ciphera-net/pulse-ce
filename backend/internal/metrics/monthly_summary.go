package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The monthly summary's job (internal/jobs/monthly_summary_job.go), the weekly summary's sibling.
var (
	// MonthlySummaryLastRun is stamped at the end of EVERY tick, one its kill switch skipped included: the job is
	// alive. Every day but the 1st a live job has nothing to send, so the heartbeat is the only proof it runs.
	MonthlySummaryLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_monthly_summary_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last monthly-summary tick (a tick skipped by a kill switch included)",
	})
	// MonthlySummaryTicks counts ticks by outcome: ran, lock_held (another replica holds the pass),
	// skipped_disabled (monthly-summary-disabled or customer-email-disabled engaged, or the rules not loaded), error.
	MonthlySummaryTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_monthly_summary_ticks_total",
		Help: "Monthly-summary ticks by outcome: ran, lock_held, skipped_disabled, error",
	}, []string{"outcome"})
	// MonthlySummaryWorkspaces counts what each workspace's month came to: sent (one event to Iris), quiet (no site
	// had a visit, no email), missed (the send window closed first, recorded and never sent late), failed (Iris
	// refused the event for good), error (a read or a write failed; the month is claimed again 30 minutes later).
	MonthlySummaryWorkspaces = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_monthly_summary_workspaces_total",
		Help: "Monthly-summary workspace months by outcome: sent, quiet, missed, failed, error",
	}, []string{"outcome"})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error"} {
		MonthlySummaryTicks.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"sent", "quiet", "missed", "failed", "error"} {
		MonthlySummaryWorkspaces.WithLabelValues(outcome)
	}
}
