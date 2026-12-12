package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// OPS-27 (an internal note): the Unleash client in
// internal/features. Every flag falls back to OFF, so an Unleash that is unreachable never
// breaks a request; what it breaks is a beta, silently. These three say whether that is
// happening.

// FeatureFlagsConfigured is 1 when UNLEASH_URL is set. 0 only in local development: production
// and staging refuse to boot without it (config.Load).
var FeatureFlagsConfigured = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_feature_flags_configured",
	Help: "1 when this process evaluates feature flags against Unleash, 0 when every flag is off by configuration",
})

// FeatureFlagsReady flips to 1 once the first set of rules has loaded. Until then every flag is
// off, so a pod that stays at 0 is serving every beta closed.
var FeatureFlagsReady = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_feature_flags_ready",
	Help: "1 once the Unleash client has loaded its first rules, 0 before",
})

// FeatureFlagsErrorsTotal counts the SDK's errors and warnings. A failed poll is one error every
// 15 s while Unleash is unreachable, so a sustained rate means the rules have gone stale.
var FeatureFlagsErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_feature_flags_errors_total",
	Help: "Unleash client errors and warnings (kind=error|warning)",
}, []string{"kind"})

// FeatureBetaTeams is how many teams switched beta features on, as this replica last read them
// (features.OptIns). A beta's opt-in strategy reaches exactly these teams.
var FeatureBetaTeams = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_feature_beta_teams",
	Help: "Teams that switched beta features on, as this replica last read them",
})

// FeatureBetaRefreshErrorsTotal counts failed reads of those teams. The replica keeps its last set
// meanwhile, so a rising count means that set is getting old, not that betas closed.
var FeatureBetaRefreshErrorsTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_feature_beta_refresh_errors_total",
	Help: "Failed reads of the teams that switched beta features on (the last set is kept)",
})

func init() {
	// Warmed at zero for the same reason as pulse_team_resolution_total: a cell born on its
	// first increment is invisible to increase().
	for _, kind := range []string{"error", "warning"} {
		FeatureFlagsErrorsTotal.WithLabelValues(kind).Add(0)
	}
}
