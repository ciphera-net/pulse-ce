package database_test

// Round-3 pre-deploy review (02-10-2026, PULSE-182, pulse-backend#914): migrations 211, 213 and
// 216 each had a DDL statement (211's and 213's tests went with their tables, migration 234) that still took its table lock BEFORE checking whether the
// column/index it was about to add already existed — `ADD COLUMN IF NOT EXISTS` and
// `CREATE INDEX IF NOT EXISTS` both resolve the name only AFTER acquiring the lock, so on
// production (where the hand-run pre-deploy scripts already build everything CONCURRENTLY
// before cmd/migrate runs with ingest live) those statements still queued behind, and then
// blocked, every concurrent reader/writer for nothing. These tests pin the fix: with every
// object already present, each file issues no lock-taking statement at all, proven by running
// the real file while another session holds a conflicting lock the whole time.

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// round3MigrationSQLWithShortLockTimeout reads a migration file and forces its own
// `SET lock_timeout = '5s'` down to 1s, so a lock-contention test here fails fast and
// deterministically instead of waiting out the file's production-sized budget. It fails loudly
// if the file's lock_timeout line has drifted, rather than silently testing against the wrong
// value.
func round3MigrationSQLWithShortLockTimeout(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	s := string(b)
	const want = "SET lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("%s: expected exactly one %q, found %d — this test pins the file's own "+
			"lock_timeout line to force it down to 1s for a fast, deterministic test; update "+
			"the replacement if that line changed", name, want, n)
	}
	return strings.Replace(s, want, "SET lock_timeout = '1s';", 1)
}

// TestMigration216TakesNoLockWhenIndexAlreadyValid pins migration 216's fix: with
// idx_events_site_path_time already built and VALID (the normal production shape, after the
// manual per-partition script runs), the file takes no lock on events or any partition at all.
// Another session holds an UNCOMMITTED INSERT INTO events on a real partition for the whole
// test — the RowExclusiveLock every ingest write and engagement UPDATE takes — which is enough
// to lock-timeout the OLD code's unconditional `CREATE INDEX IF NOT EXISTS` (a SHARE lock on
// the parent and every partition).
func TestMigration216TakesNoLockWhenIndexAlreadyValid(t *testing.T) {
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
		VALUES ($1, $2, 'round3-lock-216', 'pageview', '/round3-lock-216', 'desktop', now(), false)`,
		uuid.New().String(), site.ID,
	); err != nil {
		t.Fatalf("A insert: %v", err)
	}

	sqlText := round3MigrationSQLWithShortLockTimeout(t, "216_events_site_path_time_index.sql")

	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 216 blocked behind a concurrent events writer although the index is "+
			"already valid (should take no lock at all): %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestRound3MigrationsCreateExpectedSchemaObjectsOnAFreshDatabase asserts the shape of what
// migration 216 actually builds (211's dashboard_hourly columns and 213's dimension_daily columns
// and index went with those tables, migration 234). CI's `cmd/migrate` step already covers CREATION against
// a fresh database (this would fail to even start otherwise); this pins the DEFINITIONS so a
// round-3 edit that silently narrows a predicate or drops a key column is caught here rather than
// only in production query plans.
func TestRound3MigrationsCreateExpectedSchemaObjectsOnAFreshDatabase(t *testing.T) {
	c := dbtesting.OpenDB(t)

	var eventsDef string
	var eventsValid bool
	if err := c.DB().QueryRow(`
		SELECT pg_get_indexdef(indexrelid), indisvalid
		  FROM pg_index WHERE indexrelid = 'idx_events_site_path_time'::regclass`,
	).Scan(&eventsDef, &eventsValid); err != nil {
		t.Fatalf("idx_events_site_path_time missing: %v", err)
	}
	if !eventsValid {
		t.Errorf("idx_events_site_path_time exists but indisvalid = false")
	}
	for _, want := range []string{"site_id", "path", "timestamp", "'pageview'::text", "excluded = false", "cerberus_verdict_id IS NULL"} {
		if !strings.Contains(eventsDef, want) {
			t.Errorf("idx_events_site_path_time definition missing %q: %s", want, eventsDef)
		}
	}
}

// reIdxSiteEventsExec pulls the key columns and WHERE predicate out of migration 216's own
// `EXECUTE 'CREATE INDEX IF NOT EXISTS idx_events_site_path_time ' 'ON events (...) ' 'WHERE
// ...';` — the dynamic form the guard only reaches on a small/fresh database.
var reIdxSiteEventsExec = regexp.MustCompile(
	`(?s)EXECUTE 'CREATE INDEX IF NOT EXISTS idx_events_site_path_time '\s*'ON events \(([^)]+)\) '\s*'WHERE (.*?)';`)

// reIdxSiteEventsManual pulls the same two pieces out of the manual pre-deploy script's parent
// index statement (step 2, `CREATE INDEX IF NOT EXISTS idx_events_site_path_time ON ONLY events
// (...) WHERE ...;`) — a plain statement, not a dynamic one, so it needs no unescaping.
var reIdxSiteEventsManual = regexp.MustCompile(
	`(?s)CREATE INDEX IF NOT EXISTS idx_events_site_path_time\s*\n\s*ON ONLY events \(([^)]+)\)\s*\n\s*WHERE ([^;]+);`)

// normalizeIndexClause strips identifier quoting and collapses whitespace, so
// `(site_id, path, "timestamp")` (the manual script, which quotes the reserved word) and
// `(site_id, path, timestamp)` (the migration, unquoted — `timestamp` needs no quoting here)
// compare equal, the same for any incidental newline/indentation difference between the two
// files.
func normalizeIndexClause(s string) string {
	s = strings.ReplaceAll(s, `"`, "")
	return strings.Join(strings.Fields(s), " ")
}

// TestMigration216IndexDefinitionMatchesManualPredeployScript is the round-3 review's drift
// guard: migration 216 only ever runs its own CREATE INDEX on a small/fresh database (CI, dev,
// staging) — production always goes through the manual pre-deploy script instead — so nothing
// DB-backed would ever catch the two drifting apart. This reads both files directly (no DB) and
// asserts the key columns and WHERE predicate of idx_events_site_path_time are identical,
// whitespace aside.
func TestMigration216IndexDefinitionMatchesManualPredeployScript(t *testing.T) {
	migrationSQL, err := os.ReadFile("../../migrations/216_events_site_path_time_index.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	manualSQL, err := os.ReadFile("../../migrations/manual/216_events_site_path_time_index.psql")
	if err != nil {
		t.Fatalf("read manual script: %v", err)
	}

	mm := reIdxSiteEventsExec.FindStringSubmatch(string(migrationSQL))
	if mm == nil {
		t.Fatalf("could not find idx_events_site_path_time's CREATE INDEX EXECUTE in the migration file — did its wording change? update reIdxSiteEventsExec")
	}
	pm := reIdxSiteEventsManual.FindStringSubmatch(string(manualSQL))
	if pm == nil {
		t.Fatalf("could not find idx_events_site_path_time's parent CREATE INDEX (step 2, ON ONLY) in the manual script — did its wording change? update reIdxSiteEventsManual")
	}

	migrationCols, migrationPred := mm[1], strings.ReplaceAll(mm[2], "''", "'")
	manualCols, manualPred := pm[1], pm[2]

	if got, want := normalizeIndexClause(migrationCols), normalizeIndexClause(manualCols); got != want {
		t.Errorf("idx_events_site_path_time key columns differ:\n  migration: %s\n  manual:    %s", got, want)
	}
	if got, want := normalizeIndexClause(migrationPred), normalizeIndexClause(manualPred); got != want {
		t.Errorf("idx_events_site_path_time WHERE predicate differs:\n  migration: %s\n  manual:    %s", got, want)
	}
}
