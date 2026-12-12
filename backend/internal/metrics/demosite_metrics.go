package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The demo-site generator (PUL-34 PR 3b, an internal note §5):
// internal/demosite's worker, started behind DEMO_SITE_GENERATOR=on, writes the synthetic demo site into
// every store its pages read. Only the pod that holds the worker's lock runs a tick, so every series here
// is nonzero on one pod at a time and 0 on all the others (a plain collector exports 0 on every process
// that imports this package, pulse-daystate and staging included): read them with max(), never sum() and
// never per pod. The alert that reads the last-success stamp is deploy/demo-site-rules.yml's.

// DemoSiteTickOutcomes are pulse_demosite_ticks_total's outcome values, warmed at 0 so a first error or
// panic is a 0→1 step an increase() rule can see: ok (a completed tick, an idle one included), error (a
// tick that failed and is retried), panic (a tick that panicked and was recovered; the stack is logged),
// lock_busy (another pod holds the lock). A worker that gains an outcome appends it here and to the
// longhand list in warming_test.go.
var DemoSiteTickOutcomes = []string{"ok", "error", "panic", "lock_busy"}

// DemoSiteTicks counts the generator's ticks by outcome.
var DemoSiteTicks = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_demosite_ticks_total",
	Help: "Demo-site generator ticks by outcome (ok, error, panic, lock_busy)",
}, []string{"outcome"})

// DemoSiteLastSuccess is the heartbeat: SetToCurrentTime() at the end of every COMPLETED tick, an idle
// one included (a generator with nothing to write is healthy, and a stamp that advanced only on writes
// would report a quiet night as a stall). A failed tick does not stamp it. 0 on every pod that does not
// run the worker, so the rule reading it guards with `> 0`.
var DemoSiteLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_demosite_last_success_timestamp_seconds",
	Help: "Unix time of the last COMPLETED demo-site generator tick, idle ones included (0 on a pod that does not run it)",
})

// DemoSiteEnabled is 1 on a server booted with DEMO_SITE_GENERATOR=on, set before anything the generator
// needs is opened, and 0 everywhere else. It is the half of the never-succeeded rule that the heartbeat
// cannot give: a pod whose generator is on but failed to start, or fails every tick from its first, keeps
// the heartbeat at 0 like a pod that is off, and only this gauge tells the two apart.
var DemoSiteEnabled = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_demosite_enabled",
	Help: "1 when this server was booted with DEMO_SITE_GENERATOR=on (whether or not the generator then started), else 0",
})

// DemoSiteBackfillDaysRemaining is the number of site-local days the backfill still has to write: the
// cursor's distance from today, 0 once the site is live and on every pod that does not run the worker.
var DemoSiteBackfillDaysRemaining = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_demosite_backfill_days_remaining",
	Help: "Site-local days the demo-site backfill still has to write (0 when live, idle, or on a pod that does not run it)",
})

// DemoSiteTables are pulse_demosite_rows_written_total's table values: the tables the generator writes
// itself (the two ClickHouse event tables through ingestch.Writer.InsertRows, and the Postgres surfaces
// of Search Console with its finer tables and Google's index, Bing, the CDN, uptime, performance and the
// page capture), warmed at 0. Tables the
// generator only marks or recomputes through other machinery (day-state, page_daily, journeys, the
// funnel rollups) are not rows it writes and are not counted. A writer that counts a table appends it
// here, in the same change, and to the longhand list in warming_test.go.
var DemoSiteTables = []string{
	"events", "event_engagement",
	"uptime_checks", "uptime_incidents", "uptime_daily_stats",
	"performance_checks", "site_captures",
	"gsc_daily", "gsc_data", "gsc_countries", "gsc_devices",
	"gsc_totals", "gsc_rows", "gsc_index_checks",
	"bing_daily", "bunny_data",
}

// DemoSiteRowsWritten counts the rows the generator wrote, by table. Never labelled by site (there is
// one) or by day.
var DemoSiteRowsWritten = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_demosite_rows_written_total",
	Help: "Rows the demo-site generator wrote, by table",
}, []string{"table"})

func init() {
	for _, o := range DemoSiteTickOutcomes {
		DemoSiteTicks.WithLabelValues(o).Add(0)
	}
	for _, t := range DemoSiteTables {
		DemoSiteRowsWritten.WithLabelValues(t).Add(0)
	}
}
