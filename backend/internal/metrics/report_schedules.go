package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The scheduled growth reports' job (internal/jobs/report_schedule_job.go, PULSE-134).
var (
	// ReportSchedulesLastRun is stamped at the end of EVERY tick, a tick its kill switch skipped
	// included: it says the job is alive. Before it existed, a job that had stopped and a month with
	// nothing due looked the same (an internal note).
	ReportSchedulesLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_report_schedules_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last report-schedule tick (a tick skipped by a kill switch included)",
	})
	// ReportSchedulesTicks counts ticks by outcome: ran (this pod ran the pass), lock_held (another
	// replica holds the pass), skipped_disabled (the report-schedules-disabled or customer-email-disabled
	// kill switch is engaged, or the rules have not loaded), error (the pass or the lock failed).
	ReportSchedulesTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_report_schedules_ticks_total",
		Help: "Report-schedule ticks by outcome: ran, lock_held, skipped_disabled, error",
	}, []string{"outcome"})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error"} {
		ReportSchedulesTicks.WithLabelValues(outcome)
	}
}
