package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Path-cardinality grouping (PULSE-128): the hourly job that learns which parent paths hold
// mostly opaque ids as children (design §3.1) and grows sites.learned_dynamic_parents.

// PathCardinalityLearned counts every NEW parent template the job has ever added to a site's
// learned list, across every site. It is cumulative and never decreases — the job never
// un-learns — so a flat rate after an initial adoption period is expected and healthy, not a
// sign the job stopped running (that is what PathCardinalityLastSuccess is for).
var PathCardinalityLearned = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_path_cardinality_learned_total",
	Help: "Parent path templates newly learned as identifier-collections, cumulative across every site",
})

// PathCardinalityRefused counts a parent that met the ≥10/≥80% bar but was refused anyway, by
// reason. The only reason today is a saved funnel step referencing a literal child under that
// parent (design §5's funnel-matching risk) — grouping it would silently break that funnel step's
// exact-match comparison. Warmed at zero so an absent series still reads as "never happened"
// rather than "not registered".
var PathCardinalityRefused = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_path_cardinality_refused_total",
	Help: "Parents that qualified for learning but were refused, by reason",
}, []string{"reason"})

// PathCardinalityRefusedFunnelLiteralChild is the one reason value PathCardinalityRefused takes
// today, named so the job and its tests cannot drift on the label string.
const PathCardinalityRefusedFunnelLiteralChild = "funnel_literal_child"

// PathCardinalityRunDuration is the wall time of one full pass over every site with
// auto_group_dynamic_paths on.
var PathCardinalityRunDuration = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "pulse_path_cardinality_run_duration_seconds",
	Help:    "Time for one full path-cardinality learning pass across every eligible site",
	Buckets: []float64{1, 5, 10, 30, 60, 120, 300, 600},
})

// PathCardinalityLastSuccess is the heartbeat: SetToCurrentTime() at the end of every completed
// pass, including one that learned nothing — an idle job (nothing newly qualifies) is healthy,
// and a gauge that only advanced on a fresh learn would report a quiet week as a stall.
var PathCardinalityLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_path_cardinality_last_success_timestamp_seconds",
	Help: "Unix time of the last COMPLETED path-cardinality learning pass (advances even when nothing new was learned)",
})

// PathCardinalitySiteErrors counts one increment per SITE that failed to learn in a pass (a
// collectParentBuckets query error, a funnels load failure, or a persist failure — see
// learn.go's learnSite). Deliberately NOT labeled by site_id: that would make the series
// cardinality track the number of sites rather than stay a fixed-size metric, and the site is
// already named on the accompanying "failed to learn site" log line (job.go) — the log is where
// per-site attribution belongs, this counter is only "is this happening at all, and how often".
var PathCardinalitySiteErrors = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_path_cardinality_site_errors_total",
	Help: "Sites whose path-cardinality learning pass failed, cumulative across every run",
})

func init() {
	PathCardinalityRefused.WithLabelValues(PathCardinalityRefusedFunnelLiteralChild).Add(0)
}
