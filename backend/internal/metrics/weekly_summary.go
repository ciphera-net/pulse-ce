package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The weekly summary's job (internal/jobs/weekly_summary_job.go, 05-11-2026).
var (
	// WeeklySummaryLastRun is stamped at the end of EVERY tick, one its kill switch skipped included: the job is
	// alive. Six days of the week a live job has nothing to send, so the heartbeat is the only proof it runs.
	WeeklySummaryLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_weekly_summary_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last weekly-summary tick (a tick skipped by a kill switch included)",
	})
	// WeeklySummaryTicks counts ticks by outcome: ran, lock_held (another replica holds the pass),
	// skipped_disabled (weekly-summary-disabled or customer-email-disabled engaged, or the rules not loaded), error.
	WeeklySummaryTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_weekly_summary_ticks_total",
		Help: "Weekly-summary ticks by outcome: ran, lock_held, skipped_disabled, error",
	}, []string{"outcome"})
	// WeeklySummaryWorkspaces counts what each workspace's week came to: sent (one event to Iris), quiet (no site
	// had a visit, no email), missed (the send window closed first, recorded and never sent late), failed (Iris
	// refused the event for good), error (a read or a write failed; the week is claimed again 30 minutes later).
	WeeklySummaryWorkspaces = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_weekly_summary_workspaces_total",
		Help: "Weekly-summary workspace weeks by outcome: sent, quiet, missed, failed, error",
	}, []string{"outcome"})
	// WeeklySummaryAnalyst counts the changes Analyst noticed that summaries carried (stated, one per change) and the
	// times the summary went out without them because the watcher's side failed: prepare_error (judging or explaining
	// the workspace's week first), read_error (reading the week's findings). Neither stops a summary.
	WeeklySummaryAnalyst = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_weekly_summary_analyst_total",
		Help: "Changes Analyst noticed that weekly summaries stated, and the summaries sent without them: stated, prepare_error, read_error",
	}, []string{"outcome"})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error"} {
		WeeklySummaryTicks.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"sent", "quiet", "missed", "failed", "error"} {
		WeeklySummaryWorkspaces.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"stated", "prepare_error", "read_error"} {
		WeeklySummaryAnalyst.WithLabelValues(outcome)
	}
}
