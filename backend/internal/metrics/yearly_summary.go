package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The yearly summary's job (internal/jobs/yearly_summary_job.go), the monthly summary's sibling.
var (
	// YearlySummaryLastRun is stamped at the end of EVERY tick, one its kill switch skipped included: the job is
	// alive. Every day but 1 January a live job has nothing to send, so the heartbeat is the only proof it runs.
	YearlySummaryLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_yearly_summary_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last yearly-summary tick (a tick skipped by a kill switch included)",
	})
	// YearlySummaryTicks counts ticks by outcome: ran, lock_held (another replica holds the pass),
	// skipped_disabled (yearly-summary-disabled or customer-email-disabled engaged, or the rules not loaded), error.
	YearlySummaryTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_yearly_summary_ticks_total",
		Help: "Yearly-summary ticks by outcome: ran, lock_held, skipped_disabled, error",
	}, []string{"outcome"})
	// YearlySummaryWorkspaces counts what each workspace's year came to: sent (one event to Iris), quiet (no site
	// had a visit, no email), december_only (every visit fell in December: no email, it would repeat the monthly),
	// missed (the send window closed first, recorded and never sent late), failed (Iris refused the event for good),
	// error (a read or a write failed; the year is claimed again 30 minutes later).
	YearlySummaryWorkspaces = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_yearly_summary_workspaces_total",
		Help: "Yearly-summary workspace years by outcome: sent, quiet, december_only, missed, failed, error",
	}, []string{"outcome"})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error"} {
		YearlySummaryTicks.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"sent", "quiet", "december_only", "missed", "failed", "error"} {
		YearlySummaryWorkspaces.WithLabelValues(outcome)
	}
}
