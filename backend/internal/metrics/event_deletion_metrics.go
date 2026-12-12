package metrics

import (
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Event deletion queue gauges (internal/retention/event_deletions.go, migrations 240/241). Before them
// the only signal of a failing or stuck deletion was pulse_retention_purge_failures_total{step=
// "event_deletion"}, whose cell was never warmed, so the first failure of a fresh pod could not be seen
// by an increase() rule. These describe the queue itself, so a job that fails every minute, or that
// cannot start at all, stays visible for as long as it is open.

// EventDeletionReasons are event_deletions.reason's values (migrations 240/241). Add a reason here in
// the same change as the migration that allows it, so its cells are warmed at 0.
var EventDeletionReasons = []string{"site_deleted", "orphan", "site_reset"}

// The pulse_event_deletions_* gauges describe event_deletions as each pod's deletion worker last read it
// (every 30 s). Both server pods run the worker and read the same table, so alert on max(), never sum().
// All are 0 in steady state.
var EventDeletionsOpen = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_event_deletions_open",
	Help: "Unfinished rows in event_deletions (completed_at IS NULL), by reason (0 in steady state)",
}, []string{"reason"})

var EventDeletionsFailing = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_event_deletions_failing",
	Help: "Unfinished event_deletions rows whose last attempt failed (last_error set), by reason (0 in steady state)",
}, []string{"reason"})

var EventDeletionsOldestOpenSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_event_deletions_oldest_open_seconds",
	Help: "Age in seconds, on the database clock, of the oldest unfinished event_deletions row, by reason (0 when none)",
}, []string{"reason"})

var EventDeletionsMaxAttempts = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_event_deletions_max_attempts",
	Help: "Highest attempts count among unfinished event_deletions rows, by reason (0 when none)",
}, []string{"reason"})

// EventDeletionsStatsLastSuccess is a plain Gauge, so every process that imports this package exports it
// at 0 (pulse-daystate and staging included); the rule that reads it guards with `> 0`.
var EventDeletionsStatsLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_event_deletions_stats_last_success_timestamp_seconds",
	Help: "Unix time this pod's deletion worker last read event_deletions successfully (0 on a pod that does not run it)",
})

// exportedReasons is every reason this process has set a gauge for, so SetEventDeletions can zero
// the ones that drained. Guarded by exportedReasonsMu.
var (
	exportedReasonsMu sync.Mutex
	exportedReasons   = map[string]struct{}{}
)

// EventDeletionGroup is one reason's row of the stats query.
type EventDeletionGroup struct {
	Reason            string
	Open              int
	Failing           int
	MaxAttempts       int
	OldestOpenSeconds float64
}

// WarmEventDeletions creates every reason's cells at 0. It is called only on a pod that runs the worker,
// so the series exist exactly there; it does not stamp the last-success gauge, which must stay 0 until a
// read has really succeeded.
func WarmEventDeletions() { SetEventDeletions(nil, time.Time{}) }

// SetEventDeletions sets every known reason from groups, or to 0 when the reason is absent: a drained
// backlog must read 0, never its last value. A reason outside EventDeletionReasons still exports. It then
// stamps the last-success gauge with now (skipped when now is the zero time, which is how warming calls it).
func SetEventDeletions(groups []EventDeletionGroup, now time.Time) {
	by := make(map[string]EventDeletionGroup, len(groups))
	for _, g := range groups {
		by[g.Reason] = g
	}
	exportedReasonsMu.Lock()
	defer exportedReasonsMu.Unlock()
	reasons := slices.Clone(EventDeletionReasons)
	for r := range by {
		if !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}
	// * A reason this process exported before but that is absent now is zeroed too: one outside
	// * EventDeletionReasons (a migration that added it without updating the list) would otherwise
	// * keep its last value after it drained, and PulseEventDeletionStuck would never clear.
	for r := range exportedReasons {
		if !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}
	for _, r := range reasons {
		exportedReasons[r] = struct{}{}
		g := by[r]
		EventDeletionsOpen.WithLabelValues(r).Set(float64(g.Open))
		EventDeletionsFailing.WithLabelValues(r).Set(float64(g.Failing))
		EventDeletionsOldestOpenSeconds.WithLabelValues(r).Set(g.OldestOpenSeconds)
		EventDeletionsMaxAttempts.WithLabelValues(r).Set(float64(g.MaxAttempts))
	}
	if !now.IsZero() {
		EventDeletionsStatsLastSuccess.Set(float64(now.Unix()))
	}
}
