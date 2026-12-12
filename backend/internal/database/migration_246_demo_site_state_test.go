package database_test

// Migration 246 creates demo_site_state, the demo-site generator's state and backfill cursor (PUL-34
// PR 3b). Like migration 237's tables it must take no lock when it is already applied and must have no
// foreign key to sites (creating one locks sites); its rollback must be its exact inverse; and its CHECKs
// must make the impossible states unrepresentable, which the worker relies on rather than re-checks.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestMigration246TakesNoLockWhenAlreadyApplied runs the real file while another session holds ACCESS
// EXCLUSIVE on its table (which conflicts with every lock): a re-run must take none.
//
// Mutation: drop the obj_description guard (an unconditional COMMENT ON TABLE) and this fails.
func TestMigration246TakesNoLockWhenAlreadyApplied(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	txA, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()
	if _, err := txA.ExecContext(ctx, `LOCK TABLE demo_site_state IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("A lock demo_site_state: %v", err)
	}
	sqlText := round3MigrationSQLWithShortLockTimeout(t, "246_demo_site_state.sql")
	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 246 blocked behind a concurrent holder although it is already applied: %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestMigration246HasNoForeignKeyAndStaysOutOfTheCDCPublication: creating a foreign key to sites would
// lock sites while the migration runs, and pulse-cdc must never see this table.
//
// Mutation: add `REFERENCES sites (id)` to site_id and this fails.
func TestMigration246HasNoForeignKeyAndStaysOutOfTheCDCPublication(t *testing.T) {
	c := dbtesting.OpenDB(t)
	var fks int
	if err := c.DB().QueryRow(`
		SELECT count(*) FROM pg_constraint
		 WHERE conrelid = 'public.demo_site_state'::regclass AND contype = 'f'`).Scan(&fks); err != nil {
		t.Fatalf("read demo_site_state constraints: %v", err)
	}
	if fks != 0 {
		t.Fatalf("demo_site_state has %d foreign key(s); creating one locks the referenced table", fks)
	}
	var inPub bool
	if err := c.DB().QueryRow(`
		SELECT EXISTS (SELECT 1 FROM pg_publication_tables
		                WHERE pubname = 'pulse_events_cdc' AND tablename = 'demo_site_state')`).Scan(&inPub); err != nil {
		t.Fatalf("read publication: %v", err)
	}
	if inPub {
		t.Fatal("demo_site_state is in pulse_events_cdc")
	}
}

// migration246Shape is what the table is, as the catalog says: its columns (name, type, nullability, default)
// and its constraints with their definitions.
func migration246Shape(t *testing.T, q interface {
	QueryRow(query string, args ...any) *sql.Row
}) (columns, constraints string) {
	t.Helper()
	if err := q.QueryRow(`
		SELECT COALESCE(string_agg(a.attname || ' ' || format_type(a.atttypid, a.atttypmod) || ' notnull=' || a.attnotnull::text
		                           || ' default=' || COALESCE(pg_get_expr(d.adbin, d.adrelid), ''), E'\n' ORDER BY a.attnum), '')
		  FROM pg_attribute a
		  LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		 WHERE a.attrelid = 'public.demo_site_state'::regclass AND a.attnum > 0 AND NOT a.attisdropped`).Scan(&columns); err != nil {
		t.Fatalf("read the columns of demo_site_state: %v", err)
	}
	if err := q.QueryRow(`
		SELECT COALESCE(string_agg(conname || ' ' || pg_get_constraintdef(oid), E'\n' ORDER BY conname), '')
		  FROM pg_constraint WHERE conrelid = 'public.demo_site_state'::regclass`).Scan(&constraints); err != nil {
		t.Fatalf("read the constraints of demo_site_state: %v", err)
	}
	return columns, constraints
}

// TestMigration246RollbackIsItsInverse runs the rollback file and then the migration again, inside ONE
// transaction that is rolled back at the end (DDL is transactional here), so the shared test database
// is never left without the table: the rollback removes it, the migration builds back the same
// columns and constraints, and the transaction's own rollback leaves what was there.
//
// Mutations: an empty rollback file, one that drops another name, or a migration that no longer
// recreates a column or constraint the first run had — each fails here.
func TestMigration246RollbackIsItsInverse(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	rollback, err := os.ReadFile("../../migrations/rollback/246_rollback_demo_site_state.sql")
	if err != nil {
		t.Fatalf("read rollback 246: %v", err)
	}
	migration, err := os.ReadFile("../../migrations/246_demo_site_state.sql")
	if err != nil {
		t.Fatalf("read migration 246: %v", err)
	}
	wantColumns, wantConstraints := migration246Shape(t, c.DB())
	if wantColumns == "" || wantConstraints == "" {
		t.Fatalf("demo_site_state has no columns (%q) or no constraints (%q): the migration is not applied here", wantColumns, wantConstraints)
	}

	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, string(rollback)); err != nil {
		t.Fatalf("rollback 246: %v", err)
	}
	var reg *string
	if err := tx.QueryRow(`SELECT to_regclass('demo_site_state')::text`).Scan(&reg); err != nil || reg != nil {
		t.Fatalf("after the rollback to_regclass('demo_site_state') = %s, %v; want NULL: the table is still there", regclassText(reg), err)
	}
	if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
		t.Fatalf("migration 246 after its rollback: %v", err)
	}
	gotColumns, gotConstraints := migration246Shape(t, tx)
	if gotColumns != wantColumns {
		t.Errorf("the migration after its rollback builds different columns:\n%s\nwant:\n%s", gotColumns, wantColumns)
	}
	if gotConstraints != wantConstraints {
		t.Errorf("the migration after its rollback builds different constraints:\n%s\nwant:\n%s", gotConstraints, wantConstraints)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("roll back the test's own transaction: %v", err)
	}
	var after *string
	if err := c.DB().QueryRow(`SELECT to_regclass('demo_site_state')::text`).Scan(&after); err != nil || after == nil {
		t.Fatalf("after the test's transaction to_regclass('demo_site_state') = %s, %v: the shared database lost its table", regclassText(after), err)
	}
}

// regclassText is what to_regclass answered, for a failure message: the dereferenced name, or NULL. A *string
// formatted with %v prints a pointer's address, which says nothing about which table the rollback left behind.
func regclassText(p *string) string {
	if p == nil {
		return "NULL"
	}
	return *p
}

// TestMigration246StateConstraints: a backfilling row has a cursor and no live position, a live row the
// reverse, the cursor never sits before the history it counts from, and the state and model version are
// from their small sets; a site has one row; created_at and updated_at default, the rest start NULL.
// Each case runs in a transaction of its own that is rolled back, so nothing is left behind.
//
// Mutations: dropping any one of the five CHECKs or the primary key fails the case that names it.
func TestMigration246StateConstraints(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	const insert = `INSERT INTO demo_site_state (site_id, state, history_start_day, backfill_next_day, live_written_until, model_version)
		VALUES ($1, $2, '2025-09-23', $3, $4, $5)`

	type row struct {
		state string
		next  any // a date or nil
		live  any // a timestamp or nil
		model int
	}
	attempt := func(t *testing.T, site string, r row) error {
		t.Helper()
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, insert, site, r.state, r.next, r.live, r.model)
		return err
	}
	for _, tc := range []struct {
		name       string
		row        row
		constraint string // empty: the row is valid
	}{
		{"a backfilling row with its cursor", row{"backfill", "2026-01-01", nil, 1}, ""},
		{"a live row with its position", row{"live", nil, "2026-10-20T04:00:00Z", 1}, ""},
		{"a cursor at the first day", row{"backfill", "2025-09-23", nil, 1}, ""},
		{"backfill without a cursor", row{"backfill", nil, nil, 1}, "demo_site_state_cursor_matches_state"},
		{"live with a cursor", row{"live", "2026-01-01", "2026-10-20T04:00:00Z", 1}, "demo_site_state_cursor_matches_state"},
		{"live without a position", row{"live", nil, nil, 1}, "demo_site_state_live_position_matches_state"},
		{"backfill with a live position", row{"backfill", "2026-01-01", "2026-10-20T04:00:00Z", 1}, "demo_site_state_live_position_matches_state"},
		{"a cursor before the history it counts from", row{"backfill", "2025-09-22", nil, 1}, "demo_site_state_cursor_not_before_history"},
		{"a state outside the two", row{"paused", nil, nil, 1}, "demo_site_state_state_check"},
		{"model version zero", row{"backfill", "2026-01-01", nil, 0}, "demo_site_state_model_version_check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := attempt(t, uuid.NewString(), tc.row)
			if tc.constraint == "" {
				if err != nil {
					t.Fatalf("a valid row was refused: %v", err)
				}
				return
			}
			var pqErr *pq.Error
			if !errors.As(err, &pqErr) || pqErr.Code != "23514" || pqErr.Constraint != tc.constraint {
				t.Fatalf("err = %v; want check_violation (23514) of %s", err, tc.constraint)
			}
		})
	}

	t.Run("one row per site, with its defaults", func(t *testing.T) {
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		site := uuid.NewString()
		if _, err := tx.ExecContext(ctx, insert, site, "backfill", "2026-01-01", nil, 1); err != nil {
			t.Fatalf("insert: %v", err)
		}
		var createdSet, updatedSet bool
		var tick, daily sql.NullString
		if err := tx.QueryRow(`SELECT created_at IS NOT NULL, updated_at IS NOT NULL, last_tick_at::text, daily_rows_day::text
			FROM demo_site_state WHERE site_id = $1`, site).Scan(&createdSet, &updatedSet, &tick, &daily); err != nil {
			t.Fatalf("read back: %v", err)
		}
		if !createdSet || !updatedSet || tick.Valid || daily.Valid {
			t.Errorf("defaults: created_at set %v, updated_at set %v, last_tick_at %v, daily_rows_day %v; want both timestamps set and the other two NULL",
				createdSet, updatedSet, tick, daily)
		}
		_, err = tx.ExecContext(ctx, insert, site, "backfill", "2026-02-01", nil, 1)
		var pqErr *pq.Error
		if !errors.As(err, &pqErr) || pqErr.Code != "23505" {
			t.Errorf("a second row for one site: err = %v; want unique_violation (23505)", err)
		}
	})
}
