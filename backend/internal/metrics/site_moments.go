package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The best-day and visitor-milestone emails' job (internal/jobs/site_moments_job.go).
var (
	// SiteMomentsLastRun is stamped at the end of EVERY tick, one its kill switch skipped included: the job is alive.
	SiteMomentsLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_site_moments_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last site-moments tick (a tick skipped by a kill switch included)",
	})
	// SiteMomentsTicks counts ticks by outcome: ran, lock_held, skipped_disabled, error.
	SiteMomentsTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_site_moments_ticks_total",
		Help: "Site-moments ticks by outcome: ran, lock_held, skipped_disabled, error",
	}, []string{"outcome"})
	// SiteMomentsSites counts the sites a pass read: read (its new closed days judged and the ledger saved), error (a
	// read, a produce or the save failed; the same days are read again next pass).
	SiteMomentsSites = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_site_moments_sites_total",
		Help: "Site-moments sites by outcome: read, error",
	}, []string{"outcome"})
	// SiteMomentsEmails counts the moments by kind (best_day, milestone) and outcome: sent (one event to Iris), failed
	// (Iris refused it for good), held_weekly (a record day within a week of the last best-day email, recorded only).
	SiteMomentsEmails = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_site_moments_emails_total",
		Help: "Site-moments emails by moment (best_day, milestone) and outcome: sent, failed, held_weekly",
	}, []string{"moment", "outcome"})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error"} {
		SiteMomentsTicks.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"read", "error"} {
		SiteMomentsSites.WithLabelValues(outcome)
	}
	for _, moment := range []string{"best_day", "milestone"} {
		for _, outcome := range []string{"sent", "failed"} {
			SiteMomentsEmails.WithLabelValues(moment, outcome)
		}
	}
	SiteMomentsEmails.WithLabelValues("best_day", "held_weekly")
}
