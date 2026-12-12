package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// DataImportStepOutcomes is every value pulse_data_import_steps_total's `outcome` label takes.
// Exported so internal/dataimport and the warm-up below cannot drift apart.
var DataImportStepOutcomes = []string{
	"applied",   // a page of rows and its cursor advance committed together
	"split",     // a sampled chunk was replaced by smaller steps
	"waited",    // the source's quota paused the import
	"retried",   // a transient failure; the import backs off and tries again
	"failed",    // the import stopped: a terminal error, or ten transient failures in a row
	"stale",     // the import changed underneath the worker (cancelled, erased, cursor moved)
	"deferred",  // the worker cannot run it (no adapter, unreadable plan): an operator problem
	"abandoned", // an upload no batch reached for a day was failed (upload_abandoned); it can resume
}

// DataImportSteps counts what happened to every step the import worker took
// (design 26-09-2026 §3.9). It is for dashboards: PulseDataImportStuck reads the per-import
// DataImportStalled instead, because an estate-wide `applied` rate lets one import that keeps
// progressing hide a sibling that is stuck.
var DataImportSteps = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_data_import_steps_total",
	Help: "Analytics-import steps taken by the worker, by outcome",
}, []string{"outcome"})

// DataImportActive is how many imports are pending, running or waiting. It is read from the
// table on EVERY replica each tick, not from the lock holder's memory: a gauge only the lock
// holder sets goes stale on the replica that last held it, and max() across pods would report
// that stale value forever.
var DataImportActive = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_data_import_active",
	Help: "Analytics imports that are pending, running or waiting",
})

// DataImportQuotaWaits counts pauses on a source's quota or rate limit. Unlabelled: the reason
// comes from the source, and a label fed by it would be unbounded.
var DataImportQuotaWaits = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_data_import_quota_waits_total",
	Help: "Analytics-import pauses on a source's quota or rate limit",
})

// DataImportExpiryOverdue is connects still awaiting a property 15 minutes after they expired.
// Non-zero means the sweep that revokes abandoned credentials is not running: a live
// credential nobody will ever use is sitting in the table.
var DataImportExpiryOverdue = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_data_import_expiry_overdue",
	Help: "Analytics-import connects past their expiry by more than 15 minutes (the sweep is not running)",
})

// DataImportStalled is imports pending, running or waiting that have not progressed for six
// hours, counted PER IMPORT from data_imports.progressed_at. PulseDataImportStuck (no_progress)
// fires on it, so a single stuck import is seen however many others keep moving.
var DataImportStalled = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_data_import_stalled",
	Help: "Analytics imports pending, running or waiting that have not progressed for 6 hours",
})

// DataImportRevocationsOverdue is queued revocations due for more than 15 minutes that nobody has
// attempted. Non-zero means nothing is draining data_import_revocations: each row is a source
// credential Pulse has forgotten and not yet revoked.
var DataImportRevocationsOverdue = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_data_import_revocations_overdue",
	Help: "Queued analytics-import credential revocations overdue by more than 15 minutes (the queue is not draining)",
})

// DataImportAbandonOverdue is uploads still pending or running 15 minutes past the 24 hours of
// idleness after which the worker fails them as upload_abandoned. Non-zero means the always-on
// sweep is not running: every abandoned upload keeps its site's one import slot, silently.
var DataImportAbandonOverdue = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_data_import_abandon_overdue",
	Help: "Analytics-import uploads idle past their 24 h abandonment by more than 15 minutes (the sweep is not running)",
})

// DataImportRevocationOutcomes is every value pulse_data_import_revocations_total's `outcome`
// label takes.
var DataImportRevocationOutcomes = []string{
	"revoked",     // the source revoked it, or already considered it dead
	"retried",     // the source refused, transiently; it is due again after a backoff
	"abandoned",   // given up: it does not decrypt, the source refused for good, or ten refusals
	"kept_shared", // not revoked: another import still holds the same grant (GA4 reference counting)
}

// DataImportRevocations counts every settled attempt at the revocation queue. `abandoned` is a
// credential that may still be valid at its source: PulseDataImportRevokeAbandoned fires on it.
var DataImportRevocations = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_data_import_revocations_total",
	Help: "Analytics-import credential revocations settled by the worker, by outcome",
}, []string{"outcome"})

// DataImportPlaceNameDimensions is every value pulse_data_import_place_name_miss_total's
// `dimension` label takes.
var DataImportPlaceNameDimensions = []string{"region", "city"}

// DataImportPlaceNameMiss counts imported region and city rows whose source supplied a real code
// or id that Pulse's place-name index does not hold (PULSE-113, M6-d): each is stored as Unknown,
// which is invisible to the customer. A source's own "no value" (empty, "(not set)", Plausible's
// city "0") is never a miss. Counted once per row of a batch that was written: a batch refused at
// the write, or lost to a concurrent copy of itself, counts nothing (upload.Outcome.
// RecordPlaceNameMisses). Non-zero means the geo database Pulse ships has drifted from the one an
// import was made with; a dashboard number, deliberately with no alert (M6-h).
var DataImportPlaceNameMiss = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_data_import_place_name_miss_total",
	Help: "Imported region and city rows whose code or id the place-name index does not hold (stored as Unknown)",
}, []string{"dimension"})

// DataImportNotificationTypes is every value pulse_data_import_notifications_total's `type` label
// takes: the two M13 notification types (design §3.10c).
var DataImportNotificationTypes = []string{"site_import_completed", "site_import_stopped"}

// DataImportNotificationOutcomes is every value its `outcome` label takes. Exported so
// internal/dataimport and the warm-up below cannot drift apart.
var DataImportNotificationOutcomes = []string{
	"skipped_disabled", // a kill switch (data-import-notify-disabled or customer-email-disabled) is engaged, or not yet known: nothing read, nothing sent
	"produced",         // handed to Iris (or spooled to the outbox for it)
	"no_audience",      // nobody to address: the starter is gone and no member holds integrations.manage
	"site_deleted",     // the site is soft-deleted, so the link is dead and the deleter already knows
	"error",            // the context could not be read or the produce was refused; the import is unaffected
}

// DataImportNotifications counts every notification candidate M13's inline producer decided about
// (design §3.10c M13-c): a transition M13-d's table says fires. Transitions the table says send
// nothing (an upload's completion, expiry, quota waits, a customer's cancel) are not candidates
// and are not counted. `skipped_disabled` climbing while `produced` stays flat is a kill switch at work.
var DataImportNotifications = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_data_import_notifications_total",
	Help: "Analytics-import notification candidates, by type and what was decided about each",
}, []string{"type", "outcome"})

func init() {
	// * Every cell warmed at zero, or a rule on the first real increment sees a series born at
	// * 1 and increase() reports nothing.
	for _, o := range DataImportStepOutcomes {
		DataImportSteps.WithLabelValues(o).Add(0)
	}
	for _, o := range DataImportRevocationOutcomes {
		DataImportRevocations.WithLabelValues(o).Add(0)
	}
	for _, d := range DataImportPlaceNameDimensions {
		DataImportPlaceNameMiss.WithLabelValues(d).Add(0)
	}
	for _, ty := range DataImportNotificationTypes {
		for _, o := range DataImportNotificationOutcomes {
			DataImportNotifications.WithLabelValues(ty, o).Add(0)
		}
	}
}
