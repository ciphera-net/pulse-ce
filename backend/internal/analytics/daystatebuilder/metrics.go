package daystatebuilder

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// BuildSeconds is one BuildChunk call's wall-clock time, labelled by tier
	// (daystate.Tier.String()) — design §4.9's own metric name.
	BuildSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "pulse_daystate_build_seconds",
		Help:    "Time to build one chunk (one BuildChunk call), by physical tier (settled|settling)",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120},
	}, []string{"tier"})

	// StaleDays is how many (site, day)s the most recent census (census.go) found not fresh across
	// the whole fleet: stale, or stale and waiting out a debounce. A point-in-time gauge, set once
	// per DAYSTATE_CENSUS_INTERVAL. Until 15-10-2026 it was set from each sweep's plan, which is one
	// site, so it counted one site's days in one tier.
	StaleDays = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_daystate_stale_days",
		Help: "Stale (site, day)s across every site and tier, from the most recent census",
	})

	// OldestStaleSeconds is, per StaleReason, the longest any (site, day) of that reason has stayed
	// stale, across the fleet, from the most recent census: since its previous build (or, never
	// built, since it could first be built in full), and never longer than since this process first
	// saw it stale (staleTracker). 0 when no day has the reason. Labelled so an alert can hold a day
	// that should be rebuilt within minutes (marker, built_open, debounced) to a tighter bound than a
	// whole-history rebuild (def_hash after a deploy, no_meta, timezone), which takes 20-40 minutes by
	// design. Before 15-10-2026 it was unlabelled and followed whichever site the sweep had picked,
	// which is why a day stuck for 12 h on 14-10 never fired PulseDaystateOldestStaleTooOld.
	OldestStaleSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_daystate_oldest_stale_seconds",
		Help: "Longest any (site, day) has stayed stale, by reason, across the fleet (most recent census), 0 if none",
	}, []string{"reason"})

	// Failures counts sweeps and censuses that failed, by stage (sites: reading Postgres's site
	// list; plan: BuildPlan's ClickHouse reads; build: a BuildChunk; census: the staleness census)
	// and by code: the ClickHouse exception code ("241" is the memory limit, "159" a timeout), or
	// "none" for an error ClickHouse did not raise. Before 15-10-2026 a failed sweep was only a log
	// line: the 14-10 chunk failed ~150 times an hour for 11 hours with no metric moving.
	Failures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_failures_total",
		Help: "Failed sweeps and censuses, by stage (sites|plan|build|census) and ClickHouse exception code (none if not raised by ClickHouse)",
	}, []string{"stage", "code"})

	// IneligibleTotal counts every (site, day) a sweep classified, by StaleReason —
	// "fresh" included, so a sweep that found nothing still advances a counter and a
	// completely silent process is visibly distinguishable from one doing no work.
	IneligibleTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_ineligible_total",
		Help: "(site, day)s classified during scheduling, by reason (fresh counts too)",
	}, []string{"reason"})

	// OpenDayAgeSeconds is the open day's own ds_meta.built_at age, per sweep that acted
	// on TierOpenDay — the Phase 4 ceiling design §4.6 sets (<=60s) is this metric's own
	// alerting threshold, not a separate guard in code. A HISTOGRAM deliberately, never a
	// Gauge: this is a per-event observation (the age AT THE MOMENT one particular sweep
	// rebuilt the day), not a continuously-refreshed "age right now" value — nothing in this
	// process recomputes it between sweeps, so a Gauge would read as a frozen, increasingly
	// misleading last-observed value the moment sweeps slow down or stop, which is exactly
	// the failure this metric exists to catch. Prometheus exposes a Histogram as
	// `_bucket{le=...}`/`_sum`/`_count` series — there is no bare `pulse_daystate_
	// open_day_age_seconds` series to query directly; PulseDaystateOpenDayStaleWhileEnabled
	// (rules/pulse-daystate.yml) reads `_sum`/`_count` accordingly.
	OpenDayAgeSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_daystate_open_day_age_seconds",
		Help:    "Age of the open day's state at the moment a sweep (re)built it, when DAYSTATE_OPEN_DAY=on",
		Buckets: []float64{1, 5, 15, 30, 45, 60, 90, 120, 300},
	})

	// OpenDayEnabled mirrors Config.OpenDayEnabled (DAYSTATE_OPEN_DAY) as a real series — set
	// ONCE at startup (cmd/pulse-daystate/main.go) and never again, a static reflection of a
	// flag fixed for the process's whole lifetime, unlike every other metric in this file. It
	// exists because PulseDaystateOpenDayStaleWhileEnabled needs to gate on the flag without
	// reading OpenDayAgeSeconds's own value as a 0/1 proxy — review finding: a prior version
	// of that rule read a `pulse_daystate_open_day_enabled` series that nothing here ever
	// emitted, so the alert's gate half was permanently absent and the rule never fired.
	OpenDayEnabled = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_daystate_open_day_enabled",
		Help: "1 if DAYSTATE_OPEN_DAY=on for this process, 0 otherwise — set once at startup",
	})

	// RetentionDeletedRows counts rows removed by the retention/GC pass (retention.go),
	// by kind — "state" (a ds_* table, any tier), "gc"
	// (superseded-generation cleanup, not an age-based purge), "orphan" (the state of a site
	// Postgres no longer has, orphans.go). "mirror" (pulse.events) is gone with the purge's events
	// DELETE (§4A.11 of the Phase 4 design: one deletion path for events).
	RetentionDeletedRows = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_retention_deleted_rows_total",
		Help: "Rows deleted by the retention/GC pass, by kind",
	}, []string{"kind"})

	// GCDroppedPartitions counts settling-tier build-hour partitions the collector dropped
	// (gc.go), by table.
	GCDroppedPartitions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_gc_dropped_partitions_total",
		Help: "Settling-tier partitions dropped by the superseded-generation collector, by table",
	}, []string{"table"})

	// RehomedDays counts (site, day)s the collector rebuilt because their live settling
	// generation pinned a build-hour partition older than DAYSTATE_REHOME_AGE (gc.go).
	RehomedDays = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_daystate_rehomed_days_total",
		Help: "Days rebuilt so their live generation stops pinning an old settling partition",
	})

	// SettlingPartitions is the number of active settling-tier partitions after each collector
	// pass, summed over the settling tables — flat over a day when the collector keeps up.
	SettlingPartitions = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_daystate_settling_partitions",
		Help: "Active settling-tier build-hour partitions after the last collector pass, all tables",
	})

	// OrphanSitesDeleted counts deleted sites whose per-day state the orphan pass removed from
	// every table that held it (orphans.go). Zero on a healthy estate between deletions; it moves
	// once per hard-deleted site, within one GC interval of the deletion.
	OrphanSitesDeleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_daystate_orphan_sites_deleted_total",
		Help: "Deleted sites whose per-day ClickHouse state the orphan pass removed",
	})

	// OrphanGCFailures counts orphan-pass failures by stage: "clickhouse" (listing a table's sites
	// or a deletion), "postgres" (reading sites), "guard" (the pass refused: Postgres knew none of
	// two or more sites the state tables hold). A failed pass is retried by the next one; any
	// increase means deleted sites' state is still on disk.
	OrphanGCFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_orphan_gc_failures_total",
		Help: "Orphan-site pass failures, by stage (clickhouse|postgres|guard)",
	}, []string{"stage"})

	// GCLastSuccessTimestamp is when the collector last completed a pass without error.
	GCLastSuccessTimestamp = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_daystate_gc_last_success_timestamp_seconds",
		Help: "Unix time of the last superseded-generation collector pass that completed without error",
	})
)

func init() {
	for _, r := range ReasonKinds {
		IneligibleTotal.WithLabelValues(string(r)).Add(0)
		if r != StaleReasonFresh {
			OldestStaleSeconds.WithLabelValues(string(r)).Set(0)
		}
	}
	// "none" and "241" (the memory limit) exist from the start, so the first such failure is an
	// increase() and not a series born at 1. Other codes appear when they first happen.
	for _, st := range failureStages {
		for _, code := range []string{"none", "241"} {
			Failures.WithLabelValues(st, code).Add(0)
		}
	}
	for _, k := range []string{"state", "gc", "orphan"} {
		RetentionDeletedRows.WithLabelValues(k).Add(0)
	}
	for _, s := range []string{"clickhouse", "postgres", "guard"} {
		OrphanGCFailures.WithLabelValues(s).Add(0)
	}
}
