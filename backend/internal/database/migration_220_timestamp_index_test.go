package database_test

// PULSE-228 (pulse-backend#939): migration 220 adds idx_events_timestamp_variable_range, a plain
// btree on events("timestamp") with no site scoping and no predicate — the leading-column index
// get_actual_variable_range needs to correct a live-window estimate once a partition's statistics
// are stale. Same guard shape, and the same round3 lock-safety proof, as migrations 211/213/216
// (round3_migration_locks_test.go): with the index already present and valid (the normal
// production shape, built by the manual pre-deploy script), the file must take no lock on events
// or any partition at all.

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// migration220SQLWithShortLockTimeout mirrors round3MigrationSQLWithShortLockTimeout
// (round3_migration_locks_test.go): reads the real file and forces its own
// `SET LOCAL lock_timeout = '5s'` down to 1s so a lock-contention test here fails fast.
func migration220SQLWithShortLockTimeout(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/220_events_timestamp_variable_range_index.sql")
	if err != nil {
		t.Fatalf("read migration 220: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 220: expected exactly one %q, found %d — update the replacement if "+
			"this file's own lock_timeout line changed", want, n)
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

// TestMigration220TakesNoLockWhenIndexAlreadyValid pins migration 220's fix, same proof as
// TestMigration216TakesNoLockWhenIndexAlreadyValid: with idx_events_timestamp_variable_range
// already built and VALID (the normal production shape after the manual per-partition script
// runs), the file takes no lock on events or any partition at all. Another session holds an
// UNCOMMITTED INSERT INTO events on a real partition for the whole test — the RowExclusiveLock
// every ingest write and engagement UPDATE takes — which is enough to lock-timeout the naive
// unconditional `CREATE INDEX IF NOT EXISTS` (a SHARE lock on the parent and every partition).
func TestMigration220TakesNoLockWhenIndexAlreadyValid(t *testing.T) {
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
		VALUES ($1, $2, 'migration-220-lock', 'pageview', '/migration-220-lock', 'desktop', now(), false)`,
		uuid.New().String(), site.ID,
	); err != nil {
		t.Fatalf("A insert: %v", err)
	}

	sqlText := migration220SQLWithShortLockTimeout(t)

	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 220 blocked behind a concurrent events writer although the index is "+
			"already valid (should take no lock at all): %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestMigration220CreatesExpectedIndexOnAFreshDatabase pins the DEFINITION migration 220
// actually builds — CI's `cmd/migrate` step already covers CREATION against a fresh database
// (this would fail to even start otherwise); this pins the shape so a later edit that narrows
// the key or adds a predicate (which would silence get_actual_variable_range for some callers)
// is caught here rather than only in a production query plan.
func TestMigration220CreatesExpectedIndexOnAFreshDatabase(t *testing.T) {
	c := dbtesting.OpenDB(t)

	var indexDef string
	var isValid bool
	if err := c.DB().QueryRow(`
		SELECT pg_get_indexdef(indexrelid), indisvalid
		  FROM pg_index WHERE indexrelid = 'idx_events_timestamp_variable_range'::regclass`,
	).Scan(&indexDef, &isValid); err != nil {
		t.Fatalf("idx_events_timestamp_variable_range missing: %v", err)
	}
	if !isValid {
		t.Errorf("idx_events_timestamp_variable_range exists but indisvalid = false")
	}
	if !strings.Contains(indexDef, `("timestamp")`) {
		t.Errorf("idx_events_timestamp_variable_range definition missing a bare (timestamp) key: %s", indexDef)
	}
	// 🔴 Deliberately NOT site-scoped and NOT predicated. A WHERE clause here (even one that
	// matches every entry/exit-pages caller, like 216's) would make get_actual_variable_range
	// skip this index for any query whose quals don't imply that predicate — the whole point is
	// to correct ANY `timestamp` comparison, not only the pageview-filtered ones.
	if strings.Contains(indexDef, "WHERE") {
		t.Errorf("idx_events_timestamp_variable_range must carry no predicate (it exists for "+
			"get_actual_variable_range, not for scanning), got: %s", indexDef)
	}
	if strings.Contains(indexDef, "site_id") {
		t.Errorf("idx_events_timestamp_variable_range must not lead with (or include) site_id — "+
			"that is what the existing site_id-leading indexes are for; got: %s", indexDef)
	}
}
