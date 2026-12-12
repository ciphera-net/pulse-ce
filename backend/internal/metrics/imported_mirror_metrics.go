package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Imported history on ClickHouse (PUL-17 Phase 2; design
// an internal note §6.2, as built): the mirror's
// reconciler (internal/analytics/chimport) and the read side's outcome per request.

// ImportMirrorGenerations is how many generations are in each state after the last pass.
var ImportMirrorGenerations = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_import_mirror_generations",
	Help: "Imported-history ClickHouse generations by state (copying, ready, retired) after the last reconcile pass",
}, []string{"state"})

// ImportMirrorUnreadySeconds is the age of the oldest visible import key with no ready generation,
// as this replica first saw it (0 when every visible import has one). PulseImportMirrorStale.
var ImportMirrorUnreadySeconds = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_import_mirror_unready_seconds",
	Help: "Seconds the oldest visible import key has had no ready ClickHouse generation (0 when none)",
})

// ImportMirrorReconcileLastSuccess is the instant the last pass that needed no lock, or held it,
// finished without an error. PulseImportMirrorReconcilerStale.
var ImportMirrorReconcileLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_import_mirror_reconcile_last_success_timestamp_seconds",
	Help: "Unix time of this replica's last successful imported-history reconcile check",
})

// ImportMirrorCopyTotal counts copy attempts by result: ok (the generation went ready), failed (an
// error), key_changed (an exposed row changed while copying; retried at the new key), mismatch
// (ClickHouse's counts or sums did not equal the pages copied), deferred (a large copy during the
// 19:00–20:00 UTC peak).
var ImportMirrorCopyTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_import_mirror_copy_total",
	Help: "Imported-history copy attempts by result",
}, []string{"result"})

// ImportMirrorCopyRowsTotal counts the rows copied into generations that went ready.
var ImportMirrorCopyRowsTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_import_mirror_copy_rows_total",
	Help: "Imported rows copied into ClickHouse generations that went ready",
})

// ImportMirrorCopySeconds is a copy's duration, first page to ready marker.
var ImportMirrorCopySeconds = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "pulse_import_mirror_copy_seconds",
	Help:    "Duration of an imported-history copy that went ready",
	Buckets: []float64{0.1, 0.5, 1, 5, 15, 60, 300, 900},
})

// ImportMirrorDriftTotal counts drift checks that found a ready generation no longer equal to what
// was copied, by the side that changed: side="clickhouse" (the generation's own rows in
// pulse_imported no longer carry the row counts and count sums the copy verified — rows deleted or
// altered in ClickHouse by anything but the reconciler), side="postgres" (Postgres's rows no longer
// equal the generation's stamp while the key is unchanged: a write bypassed migration 229's
// triggers). Critical (PulseImportMirrorDrift, which matches every side); the generation is retired
// at once, so reads miss to Postgres until the next pass re-copies.
var ImportMirrorDriftTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_import_mirror_drift_total",
	Help: "Ready imported-history generations found unequal to their copy with an unchanged key, by the side that changed (clickhouse, postgres)",
}, []string{"side"})

// ImportMirrorDriftSides are ImportMirrorDriftTotal's sides.
var ImportMirrorDriftSides = []string{"clickhouse", "postgres"}

// ImportMirrorGCPendingSeconds is how far past its grace the oldest retired generation is (0 when
// none is): deletion lag.
var ImportMirrorGCPendingSeconds = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_import_mirror_gc_pending_seconds",
	Help: "Seconds the oldest retired imported-history generation is past its collection grace (0 when none)",
})

// ImportedReadTotal is the read side's decision per request whose import scope has a visible
// import in range: no_import (nothing in range: the request never touched imported history),
// filtered_no_merge (a pageview filter, so nothing merges — ClickHouse serves it), merged_clickhouse
// (ClickHouse merged a ready generation), mirror_not_ready (no ready generation for the request's
// triple: before the ingest cut Postgres served it, counted ineligible; after it the request fails
// 503 until the copy is ready, never a Postgres read), reads_off (CH_READ_IMPORTED is not on: Postgres),
// mirror_error (the generation lookup failed: the request fails with the classified ClickHouse
// error, never a Postgres read), plan_error (the merge plan's Postgres probe failed: the Postgres
// leaf runs and surfaces its own failure), unsupported (a shape the ClickHouse merge does not answer
// yet: Postgres).
var ImportedReadTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_analytics_imported_read_total",
	Help: "Read decisions for requests whose range overlaps imported history, by surface and outcome",
}, []string{"surface", "outcome"})

// ImportedReadOutcomes are ImportedReadTotal's outcomes.
var ImportedReadOutcomes = []string{"no_import", "filtered_no_merge", "merged_clickhouse", "mirror_not_ready", "reads_off", "mirror_error", "plan_error", "unsupported"}

func init() {
	for _, s := range []string{"copying", "ready", "retired"} {
		ImportMirrorGenerations.WithLabelValues(s)
	}
	for _, r := range []string{"ok", "failed", "key_changed", "mismatch", "deferred"} {
		ImportMirrorCopyTotal.WithLabelValues(r)
	}
	for _, s := range ImportMirrorDriftSides {
		ImportMirrorDriftTotal.WithLabelValues(s)
	}
}

// WarmImportedRead creates every (surface, outcome) cell of ImportedReadTotal, so the first
// mirror_not_ready of a surface is a 0→1 step an alert can see.
func WarmImportedRead(surfaces []string) {
	for _, s := range surfaces {
		for _, o := range ImportedReadOutcomes {
			ImportedReadTotal.WithLabelValues(s, o)
		}
	}
}
