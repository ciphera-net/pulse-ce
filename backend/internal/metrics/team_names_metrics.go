package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// End-to-end encrypted team names (an internal note §6.5). Counts
// only: no label names a team or a person, and nothing here can carry a name, a row or a key.
var (
	// TeamNamesKeys, TeamNamesRows and TeamNamesKeptRows are the two tables' sizes, refreshed by
	// jobs.StartTeamNamesGauges: published keys, sealed rows, and the rows kept after their sender left
	// a team (ruling R54), which the retention sweep deletes 12 months after the departure.
	TeamNamesKeys = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_team_names_keys",
		Help: "Team-names identity keys published (one per person at most)",
	})
	TeamNamesRows = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_team_names_rows",
		Help: "Sealed team-name rows stored, kept rows of former members included",
	})
	TeamNamesKeptRows = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_team_names_kept_rows",
		Help: "Sealed team-name rows whose sender has left the team (swept 12 months after the departure)",
	})
	// TeamNamesWritesTotal counts the team-names writes (a key published or replaced, rows written, rows
	// cleared) by outcome: ok; stale_key (a key id that is not the current one); not_member (a recipient,
	// or the caller, who is not a member); invalid (a body that fails a shape check); too_large (over 500
	// entries, or a team over 500 members); reauth_required (a key write without the live re-auth token it
	// needs: none sent, or one ciphera-id refused); error (a failed database or ciphera-id call, the person
	// was not at fault).
	TeamNamesWritesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_team_names_writes_total",
		Help: "Team-names writes by outcome: ok, stale_key, not_member, invalid, too_large, reauth_required, error",
	}, []string{"outcome"})
)

// TeamNamesWriteOutcomes is every outcome label, warmed at zero so increase() sees the first of each.
var TeamNamesWriteOutcomes = []string{"ok", "stale_key", "not_member", "invalid", "too_large", "reauth_required", "error"}

func init() {
	for _, o := range TeamNamesWriteOutcomes {
		TeamNamesWritesTotal.WithLabelValues(o)
	}
}
