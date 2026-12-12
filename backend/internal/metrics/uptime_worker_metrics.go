package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The uptime workers' tokens (the Uptime module's phase 4; ruling R40, 09-12-2026: each place's token is replaced
// every month). The swap job holds no pulse-backend credential: it reads these series from Prometheus, which scrapes
// every replica. A token appears here only as its fingerprint (the first 12 hex characters of its SHA-256), never itself.

// UptimeWorkerTokenHeld is 1 for each token this replica accepts, by place, slot ("current": the place's first token in
// the tokens file; "next": its second, while a swap runs) and fingerprint. The swap job waits until every replica holds
// a new token before the container gets it.
var UptimeWorkerTokenHeld = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_uptime_worker_token_held",
	Help: "Uptime worker tokens this replica accepts, by place, slot and fingerprint",
}, []string{"place", "slot", "fingerprint"})

// UptimeWorkerRequestsTotal counts the workers' calls this replica let through, by place and the slot of the token the
// call carried. The swap job retires a place's old token only once the place calls with the next one and not the old.
var UptimeWorkerRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_uptime_worker_requests_total",
	Help: "Uptime worker calls let through, by place and token slot",
}, []string{"place", "slot"})

// UptimeWorkerRefusedTotal counts calls to the workers' routes with no token this replica holds (a worker still on a
// retired token, or a stranger).
var UptimeWorkerRefusedTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_uptime_worker_refused_total",
	Help: "Uptime worker calls refused for want of a held token",
})

// UptimeWorkerTokenReloadErrorsTotal counts reads of the tokens file that failed or were refused; the replica keeps the
// last good set when one does.
var UptimeWorkerTokenReloadErrorsTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_uptime_worker_token_reload_errors_total",
	Help: "Uptime worker tokens file reads that failed or were refused",
})

// Init-time series, like every pulse counter: one that first appears when it first fires is indistinguishable from one
// that was never deployed. The four places are plans.UptimeWorkerPlaceIDs (this package imports nothing of the app's).
func init() {
	for _, place := range []string{"fra", "lon", "iad", "sin"} {
		for _, slot := range []string{"current", "next"} {
			UptimeWorkerRequestsTotal.WithLabelValues(place, slot)
		}
	}
}
