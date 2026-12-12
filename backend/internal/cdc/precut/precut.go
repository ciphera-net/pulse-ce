// Package precut is the watermark of test fixtures loaded "the pre-cut way": rows written straight
// into ClickHouse pulse.events in pulse-cdc's shape (internal/cdc's fixture Writer, or a test's own
// INSERT), with their freshness stamped in pulse.cdc_state, the table pulse-cdc kept the commit it had
// applied in. Those fixtures carry WAL-LSN versions and markers, so the suites that load them read
// this watermark (chdash.Config.PreCutWatermark, daystatebuilder.Loop.PreCutWatermark, or Watermark
// directly) instead of the ingest writer's.
//
// 🔴 TEST SUPPORT ONLY: imported exclusively from _test.go files, like internal/database/dbtesting.
// Production waits on the ingest writer's watermark (pulse.ingest_state) and on nothing else: since
// pulse-cdc's retirement (Phase 4 §4A.15) nothing writes pulse.cdc_state, and the production table is
// dropped (an internal note, step 8). The table is created here, by
// the fixtures that stamp it, never by the production schema. TestNothingInProductionReachesThePreCutWatermark
// fails on a non-test file outside this package that imports it or names the table.
package precut

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
)

// Slot is the row key pulse-cdc wrote its watermark under (its replication slot's name).
const Slot = "pulse_events_ch"

// schemaSQL is the table pulse-cdc's schema created (internal/cdc/schema.sql until step 8): one row
// per slot, the newest write winning FINAL on updated_at.
const schemaSQL = `CREATE TABLE IF NOT EXISTS pulse.cdc_state
(
    slot        String,
    lsn         UInt64,
    commit_time DateTime64(6, 'UTC'),
    updated_at  DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(updated_at)
ORDER BY slot`

// ApplySchema creates pulse.cdc_state if it does not exist. Idempotent; needs CREATE TABLE on it (the
// fixtures' admin connection).
func ApplySchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("precut: create pulse.cdc_state: %w", err)
	}
	return nil
}

// StampAhead records that the fixtures are applied through lsn and caught up for the next hour: commit
// time an hour past the server's clock, so a read issued while the test runs never waits on it. This is
// the stamp almost every pre-cut fixture writes (a suite builds and reads within seconds of loading).
func StampAhead(ctx context.Context, db *sql.DB, lsn uint64) error {
	if err := ApplySchema(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO pulse.cdc_state (slot, lsn, commit_time, updated_at)
		VALUES ({slot:String}, {lsn:UInt64}, now64(6) + INTERVAL 1 HOUR, now64(6))`,
		chdriver.Named("slot", Slot), chdriver.Named("lsn", lsn)); err != nil {
		return fmt.Errorf("precut: stamp the watermark: %w", err)
	}
	return nil
}

// StampAt records that the fixtures are applied through lsn, committed at commitTime: a watermark a
// test places behind (or at) an instant on purpose.
func StampAt(ctx context.Context, db *sql.DB, lsn uint64, commitTime time.Time) error {
	if err := ApplySchema(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO pulse.cdc_state (slot, lsn, commit_time, updated_at)
		VALUES ({slot:String}, {lsn:UInt64}, {at:DateTime64(6)}, now64(6))`,
		chdriver.Named("slot", Slot), chdriver.Named("lsn", lsn), chdriver.Named("at", commitTime.UTC())); err != nil {
		return fmt.Errorf("precut: stamp the watermark: %w", err)
	}
	return nil
}

// Watermark reads the newest stamp: the (lsn, commit time) pair a day built against it records, in
// the WAL-LSN domain. No stamp is an error wrapping sql.ErrNoRows (a caller that reads "nothing yet" as
// stale checks for it).
func Watermark(ctx context.Context, db *sql.DB) (lsn uint64, commitTime time.Time, err error) {
	row := db.QueryRowContext(ctx, `SELECT lsn, commit_time FROM pulse.cdc_state FINAL WHERE slot = {slot:String}`,
		chdriver.Named("slot", Slot))
	if err := row.Scan(&lsn, &commitTime); err != nil {
		return 0, time.Time{}, fmt.Errorf("precut: read the watermark: %w", err)
	}
	return lsn, commitTime, nil
}
