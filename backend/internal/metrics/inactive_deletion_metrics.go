package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The inactive-workspace rule (internal/inactivedeletion; Terms 14.3).
var (
	// * Advances on every COMPLETED pass, including one that found nothing to do: an idle rule is healthy.
	InactiveDeletionLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_inactive_deletion_last_success_timestamp_seconds",
		Help: "Unix time of the last completed pass of the inactive-workspace rule",
	})

	// * state is active | warn | orphan | exempt_paying | exempt_demo, as of the last pass. Every state is set on every
	// * pass, zero included, so an emptied state does not keep reporting its old count.
	InactiveWorkspaces = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_inactive_workspaces",
		Help: "Workspaces by where the inactive-workspace rule placed them on its last pass",
	}, []string{"state"})
)

// What the rule did, and what is still owed after a deletion.
var (
	// * action is one of InactiveDeletionActionNames: an episode opened or closed, a warning sent, a workspace deleted,
	// * a confirmation produced, ciphera-id's answer to an erase, an erase made although the confirmation had not
	// * settled, and failed (any step that will be retried on the next pass).
	InactiveDeletionActions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_inactive_deletion_actions_total",
		Help: "Steps of the inactive-workspace rule by action",
	}, []string{"action"})

	// * step is confirmation (a deleted workspace's member not yet sent their confirmation), erase (a member whose
	// * Ciphera ID account is still to be erased) or unsettled (an erase waiting more than 48 hours for its
	// * confirmation to leave Iris). Set on every pass that acts, zero included.
	InactiveDeletionPending = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_inactive_deletion_pending",
		Help: "Members of deleted workspaces the inactive-workspace rule still owes a step, by step",
	}, []string{"step"})
)

// InactiveDeletionActionNames is every action label, warmed at start so each is a measured zero from the first scrape.
var InactiveDeletionActionNames = []string{
	"episode_opened", "episode_closed", "warning_1", "warning_2", "deleted", "orphan_deleted", "confirmation",
	"id_erased", "id_kept_active", "id_kept_owner", "id_not_found", "erased_unsettled", "failed",
}

// InactiveDeletionPendingSteps is every pending step label.
var InactiveDeletionPendingSteps = []string{"confirmation", "erase", "unsettled"}

func init() {
	for _, a := range InactiveDeletionActionNames {
		InactiveDeletionActions.WithLabelValues(a).Add(0)
	}
	for _, s := range InactiveDeletionPendingSteps {
		InactiveDeletionPending.WithLabelValues(s).Set(0)
	}
}
