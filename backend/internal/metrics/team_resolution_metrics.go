package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// PULSE-89 (an internal note §7 Phase 2,
// §12's 27-09-2026 build spec): ResolveTeam and RequireTeam's outcome on
// every team-scoped request.
//
// 🔴 PULSE-94 Phase 7: "claim" and "healed_from_claim" no longer fire —
// header mode is the only mode, and the heal that covered a lost or slow
// ciphera-id push is deleted along with everything else that could still
// write team membership from outside Pulse. "team_deleted" is gone too: a
// member row can no longer outlive its team (migration 200's foreign key),
// so that case is now a plain "not_a_member".

// TeamResolutionTotal counts every ResolveTeam/RequireTeam outcome: ok,
// team_required, not_a_member, account_deleted, error. No alert rule ships
// in this phase — a 403 here is visible to the caller, never silent — so
// this counter is watched by eye, not paged on.
var TeamResolutionTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_team_resolution_total",
	Help: "ResolveTeam/RequireTeam outcomes (ok|team_required|not_a_member|account_deleted|error)",
}, []string{"outcome"})

func init() {
	// Every cell warmed at zero: a CounterVec cell born on its first
	// increment is invisible to increase() (its first sample is already 1),
	// so an unregistered cell and one that has simply never fired must not
	// look identical.
	//
	// 🔴 NOT added to warming_test.go's "want" map — that map is transcribed
	// from ALERT RULES, and this metric has none yet (see the comment above).
	// Adding it there would assert this init() equals itself, which is not a
	// test of anything.
	for _, outcome := range []string{
		"ok", "team_required", "not_a_member", "account_deleted", "error",
	} {
		TeamResolutionTotal.WithLabelValues(outcome).Add(0)
	}
}
