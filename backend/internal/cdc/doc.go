// Package cdc is what is left of pulse-cdc, the logical-replication consumer that copied Postgres
// `events` (and, from Phase 3, cerberus_session_holds) into ClickHouse until the ingest cut.
//
// pulse-cdc was retired with Phase 4 §4A.15 (an internal note):
// accepted events are written to ClickHouse pulse.events directly (internal/ingestch), every change to
// stored events is a ClickHouse statement (internal/eventstore), and the session holds are carried by
// internal/holdsmirror. Its replication slot and publication are dropped. Two things remain here:
//
//   - schema.sql: the ClickHouse tables pulse-cdc created on every start (pulse.events, pulse.ds_dirty,
//     pulse.conviction_holds), applied by ConnectClickHouse + ApplySchema. Production has them;
//     cmd/clickhouse-schema creates them in a fresh ClickHouse (CI, a rebuild). pulse-cdc's watermark
//     table left the schema in step 8: nothing in production reads it (the readers and the builder
//     wait on the ingest writer's watermark), and the fixtures below stamp their own (precut).
//   - the column registry (columns.go) and Writer: the shape pulse-cdc wrote rows in. The equivalence
//     suites load Postgres-shaped fixtures into pulse.events through them, "the pre-cut way", and
//     compare the ClickHouse reads with the Postgres oracles on the same traffic. Their watermark is
//     the subpackage precut (test support, imported only from _test.go files).
//
// Phase 4's step 8 moves the Postgres oracles to test files; this package goes with them then.
package cdc
