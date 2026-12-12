package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Phase 2 producer-path series (spec §14). All init-time registered like every
// pulse series — a counter that first appears when it first fires is
// indistinguishable from one that was never deployed.
var (
	// IrisProduceTotal: the producer path moves. `terminal` > 0 is a PRODUCER
	// BUG (Iris refused the request permanently) and pages via
	// PulseIrisProduceTerminal; `transient` feeds the outbox.
	IrisProduceTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_iris_produce_total",
		Help: "Iris produce outcomes (ok|duplicate|transient|terminal)",
	}, []string{"outcome"})

	// IrisOutboxDepth / IrisOutboxOldestAge: §4.3's no-loss claim, observable.
	// The age gauge is the "Iris was down and nothing was lost" receipt —
	// PulseIrisOutboxStuck alerts on it.
	IrisOutboxDepth = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_iris_outbox_depth",
		Help: "Retryable rows waiting in iris_outbox (dead-letters excluded)",
	})
	IrisOutboxOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_iris_outbox_oldest_age_seconds",
		Help: "Age of the oldest retryable iris_outbox row (0 when empty)",
	})

	// IrisMembershipGhostRefused: §9's ghost gate — a member the identity
	// provider cannot resolve was REFUSED, never forwarded. ANY increase is
	// the next ghost, detected instead of inherited.
	IrisMembershipGhostRefused = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_iris_membership_ghost_refused_total",
		Help: "Org members refused from the Iris mirror because the identity provider does not know them",
	})

	// IrisMembershipCheckErrors: the gate's own health. An existence check
	// that ERRORS (id-backend unreachable, 5xx) does NOT refuse the member —
	// refusing on infrastructure failure would let an id-backend outage empty
	// every org's fan-out set — but it must not be silent either.
	IrisMembershipCheckErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_iris_membership_check_errors_total",
		Help: "Ghost-gate existence checks that failed (member forwarded unchecked; not a refusal)",
	})

	// IrisMembershipReconcileLastSuccess: §14's mirror-freshness series,
	// placed PULSE-side by the S12 integration decision. Iris's members PUT
	// refuses to stamp it (internal/api/members.go in the iris repo): the
	// endpoint cannot tell a fast-path push from a reconcile pass, and a
	// stamp on every push would let a dead sweep hide behind ordinary
	// traffic. Only the sweep itself knows a COMPLETED pass — so only the
	// sweep advances this, and only when EVERY org's PUT succeeded
	// (ghost refusals are completed work, not failures).
	//
	// ⚠️ After a restart the value is 0 until the boot sweep completes
	// (seconds later). IrisMembershipReconcileStale carries `for:` so that
	// window cannot fire it; do not "fix" the 0 by stamping at init — a boot
	// stamp would hide a sweep that never starts, which is the exact failure
	// the series exists to expose.
	IrisMembershipReconcileLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_iris_membership_reconcile_last_success_timestamp_seconds",
		Help: "Unix time of the last membership reconcile sweep that completed with zero org failures",
	})
)

// Warm every produce-outcome cell at init. A CounterVec cell absent until its
// first increment is indistinguishable from a rule that was never deployed,
// and increase() over a first-sample-is-1 series misses the rise entirely —
// the 04-08-2026 alerting lesson, applied to the S12 rule swap to increase().
func init() {
	for _, outcome := range []string{"ok", "duplicate", "transient", "terminal", "drained"} {
		IrisProduceTotal.WithLabelValues(outcome)
	}
}
