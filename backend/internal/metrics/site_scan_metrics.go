package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The cookie and tracker scanner and the analytics detector (pulse.ciphera.net/tools, 18-11-2026;
// an internal note §5). No host label, ever: the scanned sites
// are visitors' choices, and a label per site would be both unbounded and a record of them.
//
//   - done:       a fresh scan finished (the page may still have failed to load: load_error says so)
//   - cached:     answered from the ten-minute cache
//   - busy:       the scan runner's queue stayed full
//   - failed:     the runner or the job broke
//   - timeout:    the job ran out of its budget
//   - not_public: the host is internal, an address, or resolves to a non-public address
//   - limited:    a visitor or the daily budget refused it
//   - captcha:    the captcha was missing, invalid, or its budget for this route was spent
//   - paused:     the kill switch site-scan-disabled is engaged
var SiteScanTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_site_scan_total",
	Help: "Site scan requests by outcome (done|cached|busy|failed|timeout|not_public|limited|captcha|paused)",
}, []string{"outcome"})

// SiteScanDuration is how long fresh scans took, the runner's queue included.
var SiteScanDuration = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "pulse_site_scan_duration_seconds",
	Help:    "Duration of fresh site scans, queue included",
	Buckets: []float64{2, 4, 6, 8, 10, 15, 20, 30, 45, 60, 90},
})

func init() {
	// Warmed at zero, so increase() sees the first of each.
	for _, o := range []string{"done", "cached", "busy", "failed", "timeout", "not_public", "limited", "captcha", "paused"} {
		SiteScanTotal.WithLabelValues(o).Add(0)
	}
}
