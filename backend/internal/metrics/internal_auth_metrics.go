package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// InternalAuthTotal counts /internal requests by route group, the credential that
// authenticated them (warden|id, or none) and the outcome
// (ok|forbidden|unauthorized). SEC-14: a "forbidden" is a caller's key used on
// the other caller's routes, which is never legitimate.
var InternalAuthTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_internal_auth_total",
	Help: "/internal requests by route group, presenting caller and outcome",
}, []string{"group", "caller", "outcome"})

// Init-time series, like every pulse counter: one that first appears when it
// first fires is indistinguishable from one that was never deployed.
func init() {
	for _, group := range []string{"admin", "users"} {
		for _, caller := range []string{"warden", "id"} {
			InternalAuthTotal.WithLabelValues(group, caller, "ok")
		}
	}
	InternalAuthTotal.WithLabelValues("none", "none", "unauthorized")
}
