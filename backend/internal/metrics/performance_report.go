package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The performance-report emails (internal/jobs/performance_report_job.go). Counters, not gauges, for what a pass found:
// the replicas take passes in turn, and sum(increase()) of a counter is right across them. A run stays in the job's
// window for 48 hours and is read and handed over again on every pass (Iris's dedup key keeps it to one email), so
// increase() over one interval is the runs or emails of one pass. No label ever carries a site, its domain or a team.
var (
	// PerformanceReportLastRun is stamped at the end of every tick, one a kill switch skipped or another replica took
	// included: the job is alive.
	PerformanceReportLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_performance_report_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last performance-report tick (a skipped tick or one another replica took included)",
	})
	// PerformanceReportTicks counts ticks by outcome: ran, lock_held (another replica took this period's pass),
	// skipped_disabled (a kill switch is engaged, or the rules have not loaded), error.
	PerformanceReportTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_performance_report_ticks_total",
		Help: "Performance-report ticks by outcome: ran, lock_held, skipped_disabled, error",
	}, []string{"outcome"})
	// PerformanceReportRuns counts the complete scheduled runs each pass found in its window, whatever their team's
	// beta.
	PerformanceReportRuns = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_performance_report_runs_total",
		Help: "Complete scheduled performance runs found by performance-report passes, counted once per pass",
	})
	// PerformanceReportSkippedBetaOff counts the runs a pass left alone because their team does not have the
	// monitoring-on-by-default beta.
	PerformanceReportSkippedBetaOff = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_performance_report_skipped_beta_off_total",
		Help: "Performance runs skipped because their team does not have the monitoring-on-by-default beta, counted once per pass",
	})
	// PerformanceReportEmails counts the reports by type (first_report, report) and outcome: shadow (built and checked,
	// not sent), produced (handed to Iris through the chokepoint under its dedup key; a repeat of an earlier pass is
	// dropped there), failed (not built, refused by the payload check, or not handed over; tried again next pass).
	PerformanceReportEmails = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_performance_report_emails_total",
		Help: "Performance reports by type (first_report, report) and outcome (shadow, produced, failed), counted once per pass",
	}, []string{"type", "outcome"})
	// PerformanceReportUnreadItems counts the items of a phone's check a report could not read and left out
	// (performance.ReportFixes): a display value that looked like an estimate and did not read as one (a Lighthouse that
	// reworded its estimates would otherwise drop those fixes from every report without a word), or a title it cannot
	// show. Counted once per pass, like the reports.
	PerformanceReportUnreadItems = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_performance_report_unread_items_total",
		Help: "Items of a phone's check a performance report could not read (an estimate or a title) and left out, counted once per pass",
	})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error"} {
		PerformanceReportTicks.WithLabelValues(outcome)
	}
	for _, typ := range []string{"first_report", "report"} {
		for _, outcome := range []string{"shadow", "produced", "failed"} {
			PerformanceReportEmails.WithLabelValues(typ, outcome)
		}
	}
}
