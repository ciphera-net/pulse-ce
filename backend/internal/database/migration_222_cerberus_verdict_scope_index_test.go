package database_test

// PULSE-227 part 2 round 2 (pulse-backend#945): migration 222 adds
// idx_events_cerberus_verdict_site_session, a partial btree on events(cerberus_verdict_id,
// site_id, session_id, timestamp) WHERE cerberus_verdict_id IS NOT NULL — the covering index the
// LATERAL anchor probe in GetReconcilableMarkedSessions needs, which migration 124b's
// single-column idx_events_cerberus_verdict cannot serve (it cannot narrow a COHORT verdict down
// to one session). Same guard shape, and the same round3 lock-safety proof, as migrations
// 211/213/216/220 (round3_migration_locks_test.go and migration_220_timestamp_index_test.go):
// with the index already present and valid (the normal production shape, built by the manual
// pre-deploy script), the file must take no lock on events or any partition at all.

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// migration222SQLWithShortLockTimeout mirrors migration220SQLWithShortLockTimeout
// (migration_220_timestamp_index_test.go): reads the real file and forces its own
// `SET LOCAL lock_timeout = '5s'` down to 1s so a lock-contention test here fails fast.
func migration222SQLWithShortLockTimeout(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/222_events_cerberus_verdict_scope_index.sql")
	if err != nil {
		t.Fatalf("read migration 222: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 222: expected exactly one %q, found %d — update the replacement if "+
			"this file's own lock_timeout line changed", want, n)
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

// TestMigration222TakesNoLockWhenIndexAlreadyValid pins migration 222's fix, same proof as
// TestMigration220TakesNoLockWhenIndexAlreadyValid: with idx_events_cerberus_verdict_site_session
// already built and VALID (the normal production shape after the manual per-partition script
// runs), the file takes no lock on events or any partition at all. Another session holds an
// UNCOMMITTED INSERT INTO events on a real partition for the whole test — the RowExclusiveLock
// every ingest write and engagement UPDATE takes — which is enough to lock-timeout the naive
// unconditional `CREATE INDEX IF NOT EXISTS` (a SHARE lock on the parent and every partition).
func TestMigration222TakesNoLockWhenIndexAlreadyValid(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("partition: %v", err)
	}

	txA, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()
	if _, err := txA.ExecContext(ctx, `
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
		VALUES ($1, $2, 'migration-222-lock', 'pageview', '/migration-222-lock', 'desktop', now(), false)`,
		uuid.New().String(), site.ID,
	); err != nil {
		t.Fatalf("A insert: %v", err)
	}

	sqlText := migration222SQLWithShortLockTimeout(t)

	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 222 blocked behind a concurrent events writer although the index is "+
			"already valid (should take no lock at all): %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestMigration222CreatesExpectedIndexOnAFreshDatabase pins the DEFINITION migration 222 actually
// builds — CI's `cmd/migrate` step already covers CREATION against a fresh database (this would
// fail to even start otherwise); this pins the shape so a later edit that narrows the key, drops a
// column, or changes the predicate (any of which would silently widen the anchor probe back into
// a heap scan, or stop it serving a cohort verdict) is caught here rather than only in a
// production query plan.
func TestMigration222CreatesExpectedIndexOnAFreshDatabase(t *testing.T) {
	c := dbtesting.OpenDB(t)

	var indexDef string
	var isValid bool
	if err := c.DB().QueryRow(`
		SELECT pg_get_indexdef(indexrelid), indisvalid
		  FROM pg_index WHERE indexrelid = 'idx_events_cerberus_verdict_site_session'::regclass`,
	).Scan(&indexDef, &isValid); err != nil {
		t.Fatalf("idx_events_cerberus_verdict_site_session missing: %v", err)
	}
	if !isValid {
		t.Errorf("idx_events_cerberus_verdict_site_session exists but indisvalid = false")
	}
	// 🔴 Column ORDER is load-bearing: cerberus_verdict_id must lead (it is the predicate every
	// caller supplies and the one that narrows a cohort verdict's candidate set the most), site_id
	// and session_id follow to isolate ONE session out of a cohort verdict, and timestamp trails as
	// a covering column so the anchor probe never needs a heap fetch.
	if !strings.Contains(indexDef, "(cerberus_verdict_id, site_id, session_id, \"timestamp\")") {
		t.Errorf("idx_events_cerberus_verdict_site_session must be exactly (cerberus_verdict_id, "+
			"site_id, session_id, timestamp) in that order, got: %s", indexDef)
	}
	if !strings.Contains(indexDef, "WHERE (cerberus_verdict_id IS NOT NULL)") {
		t.Errorf("idx_events_cerberus_verdict_site_session must stay partial on cerberus_verdict_id "+
			"IS NOT NULL (it is NULL on essentially every row) — got: %s", indexDef)
	}
}
