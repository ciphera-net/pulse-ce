package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// IrisMembershipPushTotal counts the §9 fast-path push's OWN outcome
// (pushOrgMembershipToIris), by outcome — "ok" or "error" — so a create,
// rename, remove, leave or transfer that ran the push can be verified from
// this one series regardless of which route fired it. Distinct from
// pulse_iris_membership_ghost_refused_total and
// pulse_iris_membership_check_errors_total (iris/sync.go), which count what
// SyncOrg did to the MEMBER LIST, not whether the push itself succeeded.
//
// 🔴 PULSE-94 Phase 7: this file used to also hold TeamLegacyWriteRefused, the
// series watching the legacy /internal/organizations/* WRITE surface for a
// forgotten caller during the TEAM_WRITES cutover — deleted along with that
// surface (Pulse has been the sole writer of team membership since Phase 5,
// and every one of those routes is gone).
var IrisMembershipPushTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_iris_membership_push_total",
	Help: "Outcomes of the Iris membership fast-path push (ok|error)",
}, []string{"outcome"})

func init() {
	// Warmed at zero for the same reason every CounterVec in this package is:
	// a cell born on its first increment is invisible to increase().
	for _, outcome := range []string{"ok", "error"} {
		IrisMembershipPushTotal.WithLabelValues(outcome).Add(0)
	}
}
