package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// migration237Tables are the tables migration 237 creates.
var migration237Tables = []string{"ingest_accepted_daily", "ingest_accepted_writers", "ingest_drift_days"}

// TestMigration237TakesNoLockWhenAlreadyApplied runs the real file while another session holds ACCESS
// EXCLUSIVE on each of its tables (which conflicts with every lock): a re-run must take none.
//
// Mutation: drop any of the obj_description guards (an unconditional COMMENT ON TABLE) and this fails.
func TestMigration237TakesNoLockWhenAlreadyApplied(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	txA, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()
	for _, table := range migration237Tables {
		if _, err := txA.ExecContext(ctx, `LOCK TABLE `+table+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("A lock %s: %v", table, err)
		}
	}
	sqlText := round3MigrationSQLWithShortLockTimeout(t, "237_ingest_accepted_daily.sql")
	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 237 blocked behind a concurrent holder although it is already applied: %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestMigration237HasNoForeignKeyAndStaysOutOfTheCDCPublication: creating a foreign key to sites
// would lock sites while the migration runs, and pulse-cdc must never see these tables.
func TestMigration237HasNoForeignKeyAndStaysOutOfTheCDCPublication(t *testing.T) {
	c := dbtesting.OpenDB(t)
	for _, table := range migration237Tables {
		var fks int
		if err := c.DB().QueryRow(`
			SELECT count(*) FROM pg_constraint
			 WHERE conrelid = ('public.' || $1)::regclass AND contype = 'f'`, table).Scan(&fks); err != nil {
			t.Fatalf("read %s constraints: %v", table, err)
		}
		if fks != 0 {
			t.Fatalf("%s has %d foreign key(s); creating one locks the referenced table", table, fks)
		}
		var inPub bool
		if err := c.DB().QueryRow(`
			SELECT EXISTS (SELECT 1 FROM pg_publication_tables
			                WHERE pubname = 'pulse_events_cdc' AND tablename = $1)`, table).Scan(&inPub); err != nil {
			t.Fatalf("read publication: %v", err)
		}
		if inPub {
			t.Fatalf("%s is in pulse_events_cdc", table)
		}
	}
}
