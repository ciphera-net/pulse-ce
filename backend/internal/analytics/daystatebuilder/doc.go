// Package daystatebuilder is the scheduler and daemon loop for cmd/pulse-daystate
// (PULSE-260 ↔ pulse-backend#966). It decides WHICH (site, site-local day) is stale and
// in what order, debounces and rate-limits rebuilds, keeps a per-site open-day state
// fresh for recently-viewed sites, runs retention, and exposes the metrics and
// health/readiness surface the Deployment needs — then calls
// internal/analytics/daystate.Builder.BuildChunk to actually do the work.
//
// Design: an internal note §4.1
// ("Scheduling"), §4.5 (retention), §4.9 (Phase 2: state foundation; Phase 4: open-day
// state).
//
// What this package does NOT own (see internal/analytics/daystate's own doc comment and
// internal/cdc's dirty.go): the state tables, the per-day build/merge SQL, or writing
// ds_dirty markers. It consumes all three as already-built contracts:
//   - daystate.Builder / daystate.IngestWatermark / daystate.BuildChunk for doing one build.
//   - daystate.Tier / daystate.IsSettling / daystate.SettlingHorizon for tiering.
//   - ds_meta / ds_meta_settling and ds_dirty (both tiers' tables already created by
//     daystate.ApplySchema) for staleness.
//
// Package layout:
//   - staleness.go: the pure "is this (site, day) stale, and why" decision (§4.1's three
//     staleness conditions) plus the settling-day 5-minute debounce.
//   - candidates.go: ClickHouse queries that turn a list of site ids into stale-day
//     candidates, per priority tier.
//   - viewed.go: the Postgres-backed "recently viewed" signal the open-day tier reads,
//     and the write side the dashboard read path should call on every served request
//     (see its own doc comment — nothing calls it yet in this build; see notes_for_next).
//   - lock.go: the cluster-wide "one active builder" advisory lock.
//   - scheduler.go: ties staleness + candidates + priority + debounce + the lock into
//     "the next (site, day)s to build right now, or none".
//   - retention.go: §4.5 — per-site mirror+state purge, and superseded-generation GC.
//   - metrics.go: pulse_daystate_* (promauto, warmed at zero like internal/cdc/metrics.go).
//   - loop.go: Run — the daemon's own tick loop, heartbeat, and graceful shutdown.
package daystatebuilder
