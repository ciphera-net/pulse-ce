package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Team members' email addresses, end-to-end encrypted for the team's owners and admins
// (an internal note §16). Counts only: no label names a team or a person,
// and nothing here can carry an address, a row or a key.
var (
	// TeamEmailsRows and TeamEmailsKeptRows are team_sealed_emails' size, refreshed beside the team-names gauges
	// by jobs.StartTeamNamesGauges: sealed rows, and the rows kept after their sender left a team, which the
	// retention sweep deletes 12 months after the departure. The keys both kinds of row are sealed to are one
	// table, counted by pulse_team_names_keys.
	TeamEmailsRows = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_team_emails_rows",
		Help: "Sealed team-email rows stored, kept rows of former members included",
	})
	TeamEmailsKeptRows = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_team_emails_kept_rows",
		Help: "Sealed team-email rows whose sender has left the team (swept 12 months after the departure)",
	})
	// TeamEmailsWritesTotal counts the team-emails writes (rows written, rows withdrawn) by outcome: ok;
	// stale_key (a key id that is not the current one); not_member (a recipient, or the caller, who is not a
	// member); not_admin (a recipient who is neither an owner nor an admin now); invalid (a body that fails a
	// shape check); too_large (over 500 entries, or a team over 500 members); error (a failed database call,
	// the person was not at fault).
	TeamEmailsWritesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_team_emails_writes_total",
		Help: "Team-emails writes by outcome: ok, stale_key, not_member, not_admin, invalid, too_large, error",
	}, []string{"outcome"})
)

// TeamEmailsWriteOutcomes is every outcome label, warmed at zero so increase() sees the first of each.
var TeamEmailsWriteOutcomes = []string{"ok", "stale_key", "not_member", "not_admin", "invalid", "too_large", "error"}

func init() {
	for _, o := range TeamEmailsWriteOutcomes {
		TeamEmailsWritesTotal.WithLabelValues(o)
	}
}
