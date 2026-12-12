package database_test

// Migration 228 (cerberus_session_holds): the shape it builds, and the lock-safety proof the
// repository applies to every migration that can run with traffic live (round3_migration_locks_test.go,
// migration_222_cerberus_verdict_scope_index_test.go). With the table already present, its replica
// identity already FULL and the table already in the publication — the shape every re-run of
// cmd/migrate meets after the first — the file must take no lock that a running writer could be
// holding against it.

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestMigration228TakesNoLockWhenAlreadyApplied runs the real file while another session holds
// ACCESS EXCLUSIVE on cerberus_session_holds (which conflicts with every lock, so any statement
// that touches the table times out) and an uncommitted UPDATE on `sites` (ROW EXCLUSIVE, which
// conflicts with the SHARE ROW EXCLUSIVE a foreign-key creation takes on the referenced table).
//
// Mutation checks: drop the relreplident guard (an unconditional ALTER TABLE ... REPLICA IDENTITY
// FULL) or the pg_publication_rel guard (an unconditional ALTER PUBLICATION ... ADD TABLE, which
// both locks the table and errors on a member) and this fails.
func TestMigration228TakesNoLockWhenAlreadyApplied(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	txA, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()
	if _, err := txA.ExecContext(ctx, `LOCK TABLE cerberus_session_holds IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("A lock holds: %v", err)
	}
	if _, err := txA.ExecContext(ctx, `UPDATE sites SET name = name WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("A update sites: %v", err)
	}

	sqlText := round3MigrationSQLWithShortLockTimeout(t, "228_cerberus_session_holds.sql")

	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 228 blocked behind a concurrent writer although it is already applied "+
			"(a re-run must take no lock at all): %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestMigration228BuildsTheReplicatedHoldsTable pins what pulse-cdc depends on: REPLICA IDENTITY
// FULL (a DELETE must carry first_at/last_at for the tombstone and the dirty markers), membership
// of the pulse_events_cdc publication, the key, and the cascade from sites.
func TestMigration228BuildsTheReplicatedHoldsTable(t *testing.T) {
	c := dbtesting.OpenDB(t)

	var ident string
	if err := c.DB().QueryRow(`SELECT relreplident::text FROM pg_class WHERE oid = 'public.cerberus_session_holds'::regclass`).Scan(&ident); err != nil {
		t.Fatalf("read replica identity: %v", err)
	}
	if ident != "f" {
		t.Errorf("replica identity = %q, want f (FULL)", ident)
	}

	var inPub bool
	if err := c.DB().QueryRow(`
		SELECT NOT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = 'pulse_events_cdc')
		    OR EXISTS (SELECT 1 FROM pg_publication_tables
		                WHERE pubname = 'pulse_events_cdc' AND schemaname = 'public' AND tablename = 'cerberus_session_holds')`).Scan(&inPub); err != nil {
		t.Fatalf("read publication: %v", err)
	}
	if !inPub {
		t.Error("cerberus_session_holds is not in pulse_events_cdc although the publication exists")
	}

	var pk string
	if err := c.DB().QueryRow(`
		SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conrelid = 'public.cerberus_session_holds'::regclass AND contype = 'p'`).Scan(&pk); err != nil {
		t.Fatalf("read primary key: %v", err)
	}
	if pk != "PRIMARY KEY (site_id, session_id)" {
		t.Errorf("primary key = %q, want PRIMARY KEY (site_id, session_id)", pk)
	}

	// The cascade: deleting a site removes its holds (design §3, "a site hard-delete cascades").
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	if _, err := c.DB().Exec(`
		INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at)
		VALUES ($1, 'cascade', $2, now(), now())`, site.ID, uuid.NewString()); err != nil {
		t.Fatalf("seed hold: %v", err)
	}
	if _, err := c.DB().Exec(`DELETE FROM sites WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("delete site: %v", err)
	}
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM cerberus_session_holds WHERE site_id = $1`, site.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d hold(s) survived their site's delete", n)
	}
}
