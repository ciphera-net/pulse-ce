// Package daystatebench is the Phase 0 measurement harness for the ClickHouse per-day state
// design (PULSE-260, an internal note §4.9/§4.9a).
//
// It is NOT the production day-state builder or read path — those are separate lanes of the same
// build (internal/analytics/daystate, cmd/pulse-daystate). This package exists only to answer the
// design's own Phase 0 gate: "if the 30-day merge exceeds 1 s at 4 threads, choose a lever (§8.2)
// before Phase 3." It builds a synthetic fixture shaped like the design's §4.1 table layout
// (ds_meta/ds_total/ds_bucket/ds_dim/ds_path/ds_campaign/ds_goal) directly in state-table form —
// it does not run the real day-state builder over 30 days of raw rows, because the gate is about
// MERGE-READ cost over already-built state, not build cost (which §1.2/§4.9a already measured
// separately on the real single-day derivation).
//
// Everything here is lane-isolated: it creates and reads its OWN database (default "ds_proto",
// see Config.StateDatabase) and, only for the raw single-day build-time cross-check, a
// *temporary* "pulse" database it creates and drops itself (database.TodaySinglePassClickHouseSQL
// hardcodes "pulse.events" — see RawDayConfig's doc comment).
package daystatebench

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
)

// chIdentifierRe guards every database/table name this package ever splices into DDL text
// (ClickHouse's native protocol has no bind parameter for an identifier) — same discipline as
// internal/cdc/clickhouse.go's chIdentifierRe, copied rather than imported because that one is
// package-private and this package has no business reaching into internal/cdc for it.
var chIdentifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validIdent(name string) error {
	if !chIdentifierRe.MatchString(name) {
		return fmt.Errorf("daystatebench: %q is not a plain identifier", name)
	}
	return nil
}

// StateSchemaDDL returns the design §4.1 table layout, scoped to db (which must already exist —
// EnsureStateDatabase creates it). Every statement is CREATE ... IF NOT EXISTS, so it is safe to
// re-run, matching internal/cdc/schema.sql's own convention.
//
// Deliberate simplifications from the full production design, each noted because a later lane
// building the REAL schema must not copy them blind:
//   - No two-tier (open-day/settled) partitioning (§4.1 "Two tiers") — this fixture only ever
//     measures CLOSED, settled days, so there is one partition scheme per table (PARTITION BY
//     toYYYYMM(day), which is what the settled-day tier would use).
//   - ds_path carries one additive column (`n`: pageviews for kind='page', visits for
//     kind='entry'/'exit' — design §2.2 stores the same shape under different names per kind, and
//     splitting it into two nullable columns would only cost more bytes for no benchit this
//     benchmark cares about) plus `visitors` for every row, not only "candidates" — real
//     candidate-pruning is a read-time decision (§2.2 "needed only for candidates"), irrelevant to
//     measuring raw merge throughput, and computing it here would need a second pass this
//     benchmark has no use for.
//   - def_hash/tz/built_lsn/built_commit_time on ds_meta are fixed per fixture build, not derived
//     from a real CDC watermark — there is no pulse-cdc running against this database.
func StateSchemaDDL(db string) ([]string, error) {
	if err := validIdent(db); err != nil {
		return nil, err
	}
	q := func(format string) string { return fmt.Sprintf(format, db) }
	return []string{
		q(`CREATE TABLE IF NOT EXISTS %s.ds_meta
		(
			site_id            UUID,
			day                Date,
			generation         UInt64,
			built_lsn          UInt64,
			built_commit_time  DateTime64(6, 'UTC'),
			tz                 String,
			def_hash           String,
			crossing_prev      UInt32,
			crossing_next      UInt32,
			row_count          UInt64,
			built_at           DateTime64(6, 'UTC')
		)
		ENGINE = ReplacingMergeTree(generation)
		PARTITION BY toYYYYMM(day)
		ORDER BY (site_id, day)`),

		q(`CREATE TABLE IF NOT EXISTS %s.ds_total
		(
			site_id        UUID,
			day            Date,
			generation     UInt64,
			pageviews      UInt64,
			visits         UInt64,
			bounce_visits  UInt64,
			duration_sum   Float64,
			duration_n     UInt64,
			scroll_sum     Float64,
			scroll_n       UInt64,
			visitors       AggregateFunction(uniqExact, String)
		)
		ENGINE = ReplacingMergeTree(generation)
		PARTITION BY toYYYYMM(day)
		ORDER BY (site_id, day)`),

		// Hour buckets lie inside one day (§2.2: "a bucket lies inside one day"), so no
		// uniqExactState column is needed here — the design stores the final value per bucket
		// and reads without merging.
		q(`CREATE TABLE IF NOT EXISTS %s.ds_bucket
		(
			site_id        UUID,
			day            Date,
			generation     UInt64,
			bucket_start   DateTime64(6, 'UTC'),
			pageviews      UInt64,
			visits         UInt64,
			bounce_visits  UInt64,
			duration_sum   Float64,
			duration_n     UInt64
		)
		ENGINE = ReplacingMergeTree(generation)
		PARTITION BY toYYYYMM(day)
		ORDER BY (site_id, day, bucket_start)`),

		q(`CREATE TABLE IF NOT EXISTS %s.ds_dim
		(
			site_id        UUID,
			day            Date,
			generation     UInt64,
			dim            LowCardinality(String),
			value          String,
			parent         String,
			pageviews      UInt64,
			visits         UInt64,
			bounce_visits  UInt64,
			duration_sum   Float64,
			duration_n     UInt64,
			visitors       AggregateFunction(uniqExact, String)
		)
		ENGINE = ReplacingMergeTree(generation)
		PARTITION BY toYYYYMM(day)
		ORDER BY (site_id, day, dim, value, parent)`),

		q(`CREATE TABLE IF NOT EXISTS %s.ds_path
		(
			site_id        UUID,
			day            Date,
			generation     UInt64,
			kind           Enum8('page' = 1, 'entry' = 2, 'exit' = 3),
			path           String,
			n              UInt64,
			visitors       AggregateFunction(uniqExact, String)
		)
		ENGINE = ReplacingMergeTree(generation)
		PARTITION BY toYYYYMM(day)
		ORDER BY (site_id, day, kind, path)`),

		q(`CREATE TABLE IF NOT EXISTS %s.ds_campaign
		(
			site_id        UUID,
			day            Date,
			generation     UInt64,
			utm_source     String,
			utm_medium     String,
			utm_campaign   String,
			utm_term       String,
			utm_content    String,
			pageviews      UInt64,
			visits         UInt64,
			bounce_visits  UInt64,
			duration_sum   Float64,
			duration_n     UInt64,
			visitors       AggregateFunction(uniqExact, String)
		)
		ENGINE = ReplacingMergeTree(generation)
		PARTITION BY toYYYYMM(day)
		ORDER BY (site_id, day, utm_source, utm_medium, utm_campaign, utm_term, utm_content)`),

		q(`CREATE TABLE IF NOT EXISTS %s.ds_goal
		(
			site_id        UUID,
			day            Date,
			generation     UInt64,
			event_name     String,
			cnt            UInt64,
			visitors       AggregateFunction(uniqExact, String)
		)
		ENGINE = ReplacingMergeTree(generation)
		PARTITION BY toYYYYMM(day)
		ORDER BY (site_id, day, event_name)`),

		q(`CREATE TABLE IF NOT EXISTS %s.ds_dirty
		(
			site_id  UUID,
			bucket   DateTime('UTC'),
			lsn      UInt64
		)
		ENGINE = ReplacingMergeTree(lsn)
		ORDER BY (site_id, bucket)`),
	}, nil
}

// EnsureStateDatabase creates db (CREATE DATABASE IF NOT EXISTS) and every table StateSchemaDDL
// describes, over conn, in order.
func EnsureStateDatabase(ctx context.Context, conn *sql.Conn, db string) error {
	if err := validIdent(db); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+db); err != nil {
		return fmt.Errorf("daystatebench: create database %s: %w", db, err)
	}
	stmts, err := StateSchemaDDL(db)
	if err != nil {
		return err
	}
	for i, stmt := range stmts {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("daystatebench: state schema statement %d: %w", i, err)
		}
	}
	return nil
}

// DropStateDatabase removes db entirely — used only when a caller explicitly asks to leave no
// trace (the bench test's own cleanup is opt-in; ds_proto is this lane's own namespace, so the
// default is to leave it for inspection, per the build's lane-isolation contract).
func DropStateDatabase(ctx context.Context, conn *sql.Conn, db string) error {
	if err := validIdent(db); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+db)
	return err
}
