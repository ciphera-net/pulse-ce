package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The look before an install reminder (internal/jobs/install_look_job.go, 08-12-2026) and what the reminders carried.
// Counters, so sum(increase()) is right across the replicas that take passes in turn. 🔴 No label ever carries a site,
// its address, or anything a page said: the outcomes are fixed codes.
var (
	// InstallLooksLastRun is stamped at the end of every tick, one another replica took included: the job is alive.
	InstallLooksLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_install_looks_last_run_timestamp_seconds",
		Help: "Unix time of the end of the last install-look tick (a tick another replica took included)",
	})
	// InstallLooksTicks counts ticks by outcome: ran, lock_held (another replica took this period's pass), paused (the
	// kill switch install-reminder-looks-disabled is engaged), error.
	InstallLooksTicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_install_looks_ticks_total",
		Help: "Install-look ticks by outcome: ran, lock_held, paused, error",
	}, []string{"outcome"})
	// InstallLookPages counts the reads of a homepage by outcome: opened, no_such_name, no_answer, not_public, unclear.
	InstallLookPages = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_install_look_pages_total",
		Help: "Homepage reads before an install reminder by outcome: opened, no_such_name, no_answer, not_public, unclear",
	}, []string{"outcome"})
	// InstallLookBrowser counts the test-browser checks by outcome: works, missing, other_domain, blocked_csp,
	// not_opened, http_error, unclear, and busy (the runner was taken: checked again next pass) and failed (the runner
	// answered with an error: that site's check waits an hour).
	InstallLookBrowser = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_install_look_browser_total",
		Help: "Test-browser checks before an install reminder by outcome: works, missing, other_domain, blocked_csp, not_opened, http_error, unclear, busy, failed",
	}, []string{"outcome"})
	// InstallLookStores counts the writes of a look by result: stored, moved (the site's address changed meanwhile;
	// nothing written), error.
	InstallLookStores = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_install_look_stores_total",
		Help: "Writes of a look before an install reminder by result: stored, moved, error",
	}, []string{"result"})
	// InstallReminderFindings counts what each install reminder of a team with the setup-flow beta carried: a state of
	// internal/installlook, or none (no finding: the reminder's general words).
	InstallReminderFindings = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_install_reminder_findings_total",
		Help: "Install reminders of teams with the setup-flow beta by what they said Pulse found: a state, or none",
	}, []string{"state"})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ran", "lock_held", "paused", "error"} {
		InstallLooksTicks.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"opened", "no_such_name", "no_answer", "not_public", "unclear"} {
		InstallLookPages.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"works", "missing", "other_domain", "blocked_csp", "not_opened", "http_error", "unclear", "busy", "failed"} {
		InstallLookBrowser.WithLabelValues(outcome)
	}
	for _, result := range []string{"stored", "moved", "error"} {
		InstallLookStores.WithLabelValues(result)
	}
	for _, state := range []string{"none", "no_such_name", "no_answer", "error_status", "not_let_in", "redirects_elsewhere",
		"platform", "script_other_domain", "script_blocked_csp", "script_works", "script_missing"} {
		InstallReminderFindings.WithLabelValues(state)
	}
}
