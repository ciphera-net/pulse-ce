# daystatebench

Phase 0 measurement harness for the ClickHouse per-day state design (PULSE-260,
`an internal note` §4.9/§4.9a). Answers the design's
own gate: *"if the 30-day merge exceeds 1 s at 4 threads, choose a lever (§8.2) before Phase 3."*

This is **not** the production day-state builder or read path (those are `internal/analytics/daystate`
and `cmd/pulse-daystate`, separate lanes of the same build). It builds a synthetic fixture directly in
the design's §4.1 state-table shape (`ds_meta`/`ds_total`/`ds_bucket`/`ds_dim`/`ds_path`/`ds_campaign`/
`ds_goal`) and measures `uniqExactMerge` read cost over it — the gate is about merge-read cost over
already-built state, not build cost.

## What it measures

1. **Merge-read cost** for every card group (headline, 12 dimensions combined, pages/entry/exit paths
   both naive-full-merge and the design's two-phase candidate form, campaigns, goals), over 7-day and
   30-day windows, at `max_threads` 2 and 4. Read from `system.query_log`'s own accounting
   (`query_duration_ms`, `memory_usage`, `read_rows`), not just Go-side wall-clock.
2. **Planning-time proxy**: the same queries against a site/range matching nothing, isolating
   parse+plan+schedule overhead from execution (the same empty-table technique the design's own §5.5
   describes).
3. **Storage per day**, from `system.parts` after `OPTIMIZE TABLE ... FINAL` (a fresh one-part-per-day
   fixture otherwise inflates low-cardinality tables with fixed per-part overhead that is not a real
   per-day cost).
4. **Per-day build time from raw rows** (~440k rows/day), by running the REAL production derivation
   (`database.TodaySinglePassClickHouseSetupSQL` + `TodaySinglePassClickHouseSQL` — the exact code path
   `chdash.Client.GetDashboardCH` runs) against a raw-row fixture in a transient `pulse` database
   (created and dropped by this package; see `rawbuild.go`'s doc comment for why the name is
   hard-coded).
5. **Overlap cross-check**: this fixture's own sum/union visitor-key ratio over 2 and 3 day windows,
   compared against §4.9a's measured production figures (1.06x / 1.09x) as a sanity check on the
   synthetic pool/repeat model (`fixture.go`'s `FixtureParams.PoolSize`/`RepeatPercent` doc comment).

## Running it

Skipped by default (`PULSE_DAYSTATE_BENCH` unset) — this is a 10+ minute measurement run against a real
ClickHouse instance, never part of the normal test suite or CI.

```bash
PULSE_DAYSTATE_BENCH=1 \
DAYSTATE_BENCH_CH_ADDR=127.0.0.1:19966 \
DAYSTATE_BENCH_DAYS=30 \
go test ./internal/analytics/daystatebench/ -run TestPhase0Gate -v -timeout 30m
```

Env vars (all optional):

| Var | Default | Meaning |
|---|---|---|
| `PULSE_DAYSTATE_BENCH` | unset (skip) | `1` to run |
| `DAYSTATE_BENCH_CH_ADDR` | `127.0.0.1:19966` | ClickHouse native-protocol address |
| `DAYSTATE_BENCH_CH_USER` / `_PASSWORD` | `default` / empty | ClickHouse auth |
| `DAYSTATE_BENCH_STATE_DB` | `ds_proto` | database the ds_* fixture tables live in |
| `DAYSTATE_BENCH_DAYS` | `30` | fixture length |
| `DAYSTATE_BENCH_LIMIT_N` | `250` | top-N per ranked card group |
| `DAYSTATE_BENCH_SKIP_RAW_BUILD` | unset | `1` to skip the raw single-day cross-check (§4 above) |
| `DAYSTATE_BENCH_CLEANUP_STATE` | unset | `1` to `DROP DATABASE` the state fixture when done |

The raw-row cross-check always cleans up its own transient `pulse` database when it finishes (or
fails) — see `rawbuild.go`. The state fixture (`DAYSTATE_BENCH_STATE_DB`) is left in place by default
for inspection.

## Files

- `schema.go` — the `ds_*` table DDL (§4.1), simplified where noted (single-tier, no real CDC
  watermark — see its own doc comment for every deliberate departure from the full production design).
- `fixture.go` / `fixture_insert.go` — the state-table fixture generator: per-day visit/pageview
  populations generated server-side (`numbers(N)` + hash-bucketed dimensions), never shipped row-by-row
  from Go.
- `rawbuild.go` / `raw_runner.go` — the raw single-day fixture and the real-derivation runner.
- `queries.go` — the card-group merge statements (and the naive vs. two-phase path/entry/exit pair).
- `runner.go` — executes one (query, thread count) and reads `system.query_log` back.
- `report.go` — storage/day-report helpers.
- `bench_test.go` — `TestPhase0Gate`, the gated entry point.
