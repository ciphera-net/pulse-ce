package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestMigration232TakesNoLockWhenAlreadyApplied runs the real file while another session holds
// ACCESS EXCLUSIVE on ingest_spool (which conflicts with every lock, so any statement that touches
// the table times out). A re-run must take no lock at all.
//
// Mutation: drop the obj_description guard (an unconditional COMMENT ON TABLE) and this fails.
func TestMigration232TakesNoLockWhenAlreadyApplied(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	txA, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()
	if _, err := txA.ExecContext(ctx, `LOCK TABLE ingest_spool IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("A lock ingest_spool: %v", err)
	}
	sqlText := round3MigrationSQLWithShortLockTimeout(t, "232_ingest_spool.sql")
	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 232 blocked behind a concurrent holder although it is already applied: %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestMigration232SpoolIsOutsideTheCDCPublication: ingest_spool must never be replicated —
// pulse-cdc's decoder knows events and the holds table only.
func TestMigration232SpoolIsOutsideTheCDCPublication(t *testing.T) {
	c := dbtesting.OpenDB(t)
	var inPub bool
	if err := c.DB().QueryRow(`
		SELECT EXISTS (SELECT 1 FROM pg_publication_tables
		                WHERE pubname = 'pulse_events_cdc' AND tablename = 'ingest_spool')`).Scan(&inPub); err != nil {
		t.Fatalf("read publication: %v", err)
	}
	if inPub {
		t.Fatal("ingest_spool is in pulse_events_cdc")
	}
}
