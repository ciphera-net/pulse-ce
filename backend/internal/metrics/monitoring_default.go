package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The monitoring-on-by-default job (internal/jobs/monitoring_default_job.go). Counters, not gauges, for what a pass
// found: two replicas take passes in turn, and a gauge would keep each replica's last value, where sum(increase()) of a
// counter is right across both. No label ever carries a site or its domain.
var (
	// MonitoringDefaultLastRun is stamped at the end of every tick, one another replica took included: the job is alive.
	MonitoringDefaultLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_monitoring_default_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last monitoring-default tick (a tick another replica took included)",
	})
	// MonitoringDefaultTicks counts ticks by outcome: ran, lock_held (another replica took this period's pass), error.
	MonitoringDefaultTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_monitoring_default_ticks_total",
		Help: "Monitoring-default ticks by outcome: ran, lock_held, error",
	}, []string{"outcome"})
	// MonitoringDefaultCandidates counts the candidate sites each pass found (a first event, and uptime or performance
	// with no row), whatever their team's beta: increase() over one interval is the candidates per pass.
	MonitoringDefaultCandidates = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_monitoring_default_candidates_total",
		Help: "Candidate sites found by monitoring-default passes (a first event and a feature nobody set up), counted once per pass",
	})
	// MonitoringDefaultSkippedFlagOff counts the candidates a pass left alone because their team does not have the
	// monitoring-on-by-default beta.
	MonitoringDefaultSkippedFlagOff = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_monitoring_default_skipped_flag_off_total",
		Help: "Candidate sites skipped because their team does not have the monitoring-on-by-default beta, counted once per pass",
	})
	// MonitoringDefaultHomepageChecks counts the homepage checks by result: ok (up) or failed (down, inconclusive, or
	// no answer; nothing is switched on and the site is checked again next pass).
	MonitoringDefaultHomepageChecks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_monitoring_default_homepage_checks_total",
		Help: "Monitoring-default homepage checks by result: ok, failed",
	}, []string{"result"})
	// MonitoringDefaultSwitchedOn counts the features switched on, by feature (uptime, performance) and mode: live
	// (written) or shadow (would have been; nothing written, so a shadow site counts again every pass).
	MonitoringDefaultSwitchedOn = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_monitoring_default_switched_on_total",
		Help: "Features switched on by monitoring-default, by feature (uptime, performance) and mode (live, shadow)",
	}, []string{"feature", "mode"})
	// MonitoringDefaultPerformanceDeferred counts the sites whose performance checks a pass left for a later pass because
	// its performance slots were taken, by mode (live, shadow). Such a site stays a candidate.
	MonitoringDefaultPerformanceDeferred = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_monitoring_default_performance_deferred_total",
		Help: "Sites whose performance checks a monitoring-default pass left for a later pass (its slots were taken), by mode (live, shadow)",
	}, []string{"mode"})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "error"} {
		MonitoringDefaultTicks.WithLabelValues(outcome)
	}
	for _, result := range []string{"ok", "failed"} {
		MonitoringDefaultHomepageChecks.WithLabelValues(result)
	}
	for _, mode := range []string{"live", "shadow"} {
		for _, feature := range []string{"uptime", "performance"} {
			MonitoringDefaultSwitchedOn.WithLabelValues(feature, mode)
		}
		MonitoringDefaultPerformanceDeferred.WithLabelValues(mode)
	}
}
