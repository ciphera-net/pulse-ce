package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The daily summary's job (internal/jobs/daily_summary_job.go), the weekly summary's sibling for one day.
var (
	// DailySummaryLastRun is stamped at the end of EVERY tick, one its kill switch skipped included: the job is alive.
	// The category starts off, so a live job may have nobody to send to, and the heartbeat is the proof it runs.
	DailySummaryLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_daily_summary_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last daily-summary tick (a tick skipped by a kill switch included)",
	})
	// DailySummaryTicks counts ticks by outcome: ran, lock_held (another replica holds the pass), skipped_disabled
	// (daily-summary-disabled or customer-email-disabled engaged, or the rules not loaded), error (Iris could not say
	// who switched it on, or a workspace's day failed).
	DailySummaryTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daily_summary_ticks_total",
		Help: "Daily-summary ticks by outcome: ran, lock_held, skipped_disabled, error",
	}, []string{"outcome"})
	// DailySummaryWorkspaces counts what each workspace's day came to: sent (one event to Iris, addressed to the
	// members who switched it on), quiet (no site had a visit, no email), missed (the send window closed first,
	// recorded and never sent late), failed (Iris refused the event for good), error (a read or a write failed; the day
	// is claimed again 30 minutes later).
	DailySummaryWorkspaces = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daily_summary_workspaces_total",
		Help: "Daily-summary workspace days by outcome: sent, quiet, missed, failed, error",
	}, []string{"outcome"})
	// DailySummaryOptedIn is how many workspaces had somebody with the daily summary switched on, as Iris answered at
	// the last pass that could ask it (beta or not, due or not).
	DailySummaryOptedIn = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_daily_summary_opted_in_workspaces",
		Help: "Workspaces with at least one member who switched the daily summary on, at the last pass",
	})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error"} {
		DailySummaryTicks.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"sent", "quiet", "missed", "failed", "error"} {
		DailySummaryWorkspaces.WithLabelValues(outcome)
	}
}
