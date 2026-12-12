package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// ReplicaReadFallbackReasons is every value the `reason` label can take. Exported so
// internal/database's classifier and the warm-up below cannot drift apart.
var ReplicaReadFallbackReasons = []string{
	"recovery_conflict", // pq.Error 40001, "canceling statement due to conflict with recovery"
	"connection",        // driver.ErrBadConn, a broken-connection error, or a net.Error
	"other",             // anything else the replica returned (a statement timeout, etc.)
}

// ReplicaReadFallbacks counts a dashboard read that was routed to the read replica
// (PULSE-196) and failed there, and was retried on the primary instead of being
// returned to the caller as an error (PULSE-223: the 02-10-2026 incident where a
// standby-recovery conflict turned into 26 HTTP 500s instead of 26 primary reads).
//
// A replica-only read (WithReplicaOnly, the dashboard warmer) never falls back and so
// never increments this — see internal/database/replica.go.
var ReplicaReadFallbacks = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_replica_read_fallbacks_total",
	Help: "Dashboard reads routed to the replica that failed there and were retried on the primary, by error class",
}, []string{"reason"})

// ReplicaFallbackRefused counts a replica-read fallback that was REFUSED because the pod-wide
// fallback budget (internal/database's replicaFallbackBudget) was already exhausted — review
// follow-up to PULSE-223, major finding 2: an unbounded fallback during a replica outage can
// starve the primary's own small pool (DB_MAX_OPEN_CONNS=12 in production), which ingest also
// depends on. A refusal means the caller got the replica's own error back immediately instead of
// queueing for a primary connection — fail fast, not a slower 500.
var ReplicaFallbackRefused = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_replica_fallback_refused_total",
	Help: "Replica-read fallbacks refused because the pod-wide fallback budget was exhausted, by error class",
}, []string{"reason"})

func init() {
	// * Every cell warmed at zero, for the same reason every CounterVec in this package is
	// * (see identity_metrics.go): a reason that first appears the day the replica actually
	// * fails has an elevated first sample and increase() reports nothing.
	for _, r := range ReplicaReadFallbackReasons {
		ReplicaReadFallbacks.WithLabelValues(r).Add(0)
		ReplicaFallbackRefused.WithLabelValues(r).Add(0)
	}
}
