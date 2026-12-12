package database_test

// Migration 304 adds organizations.setup_completed_at, the record that a team passed the setup's plan step (ruling
// R146), and stamps every team that exists when it runs, so no team created before the deploy ever meets the step.
// The first test reads the two files (no database: it runs in the unit step too); the second replays the deploy on a
// test database: every team is stamped, a stamp that is there stays, and a team created after it starts NULL.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

const (
	migration304File = "../../migrations/304_organizations_setup_completed_at.sql"
	rollback304File  = "../../migrations/rollback/304_rollback_organizations_setup_completed_at.sql"
)

// sqlStatements is a migration file's statements in order, comments removed, each on one line with single spaces.
func sqlStatements(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := sqlLineComment.ReplaceAllString(sqlBlockComment.ReplaceAllString(string(b), ""), "")
	var out []string
	for _, s := range strings.Split(text, ";") {
		if s = strings.Join(strings.Fields(s), " "); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// TestMigration304FilesAreTheColumnItsBackfillAndItsInverse: the migration bounds its lock first, adds a nullable column
// with no default (a team created after it starts NULL) and stamps every team that has no stamp, never one that has;
// the rollback drops that column and nothing else.
//
// MUST FAIL ON: the backfill missing, or one that overwrites a stamp (no IS NULL guard); a DEFAULT on the column; the
// lock bound after the ALTER; a rollback that drops anything else.
func TestMigration304FilesAreTheColumnItsBackfillAndItsInverse(t *testing.T) {
	for _, f := range []struct {
		path string
		want []string
	}{
		{migration304File, []string{
			"SET LOCAL lock_timeout = '5s'",
			"ALTER TABLE organizations ADD COLUMN IF NOT EXISTS setup_completed_at TIMESTAMPTZ",
			"UPDATE organizations SET setup_completed_at = now() WHERE setup_completed_at IS NULL",
		}},
		{rollback304File, []string{
			"SET LOCAL lock_timeout = '5s'",
			"ALTER TABLE organizations DROP COLUMN IF EXISTS setup_completed_at",
		}},
	} {
		if got, want := strings.Join(sqlStatements(t, f.path), ";\n"), strings.Join(f.want, ";\n"); got != want {
			t.Errorf("%s holds:\n%s\nwant:\n%s", f.path, got, want)
		}
	}
}

// rowQuerier is a pool or a transaction, for reading a team's stamp from either.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// TestMigration304StampsEveryTeamAndLeavesNewTeamsNull replays the deploy in transactions that are rolled back, so the
// shared database keeps what it had. From the schema before 304 (the rollback file run first), the migration stamps
// every team with its own now(), the column is a nullable timestamptz with no default, and a team inserted after it
// the way insertOrganizationWithOwnerTx inserts one starts NULL. Run again over the column, it stamps a team without a
// stamp and keeps the stamp a team has.
//
// MUST FAIL ON: the backfill missing (a team from before the deploy would meet the plan step); a DEFAULT on the column
// (a new team would never meet it); a backfill that overwrites a stamp; a rollback that leaves the column.
func TestMigration304StampsEveryTeamAndLeavesNewTeamsNull(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	migration, err := os.ReadFile(migration304File)
	if err != nil {
		t.Fatal(err)
	}
	rollback, err := os.ReadFile(rollback304File)
	if err != nil {
		t.Fatal(err)
	}

	stamp := func(t *testing.T, q rowQuerier, id string) sql.NullTime {
		t.Helper()
		var at sql.NullTime
		if err := q.QueryRowContext(ctx, `SELECT setup_completed_at FROM organizations WHERE id = $1`, id).Scan(&at); err != nil {
			t.Fatalf("read the stamp of %s: %v", id, err)
		}
		return at
	}
	// begin opens a transaction that is rolled back when t (a subtest) ends, so the next one does not wait on its lock.
	begin := func(t *testing.T) *sql.Tx {
		t.Helper()
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}

	passed := time.Date(2026, 11, 2, 8, 30, 0, 0, time.UTC)
	without, with := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	if _, err := c.DB().ExecContext(ctx, `UPDATE organizations SET setup_completed_at = $2 WHERE id = $1`, with, passed); err != nil {
		t.Fatalf("stamp a team: %v", err)
	}
	// SeedOrg inserts without the column, as a team is created after the deploy.
	if got := stamp(t, c.DB(), without); got.Valid {
		t.Fatalf("a team created after migration 304 reads setup_completed_at = %v, want NULL: the column has a default", got.Time)
	}

	t.Run("from the schema before 304", func(t *testing.T) {
		tx := begin(t)
		if _, err := tx.ExecContext(ctx, string(rollback)); err != nil {
			t.Fatalf("rollback 304: %v", err)
		}
		const column = `SELECT is_nullable, data_type, column_default FROM information_schema.columns
			 WHERE table_schema = current_schema() AND table_name = 'organizations' AND column_name = 'setup_completed_at'`
		var nullable, dataType string
		var def sql.NullString
		if err := tx.QueryRowContext(ctx, column).Scan(&nullable, &dataType, &def); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("after the rollback the column is still there (err = %v)", err)
		}
		if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
			t.Fatalf("migration 304: %v", err)
		}
		if err := tx.QueryRowContext(ctx, column).Scan(&nullable, &dataType, &def); err != nil {
			t.Fatalf("read the column: %v", err)
		}
		if nullable != "YES" || dataType != "timestamp with time zone" || def.Valid {
			t.Errorf("setup_completed_at is (nullable %s, %s, default %q), want a nullable timestamp with time zone and no default",
				nullable, dataType, def.String)
		}
		var now time.Time
		var teams, unstamped int
		if err := tx.QueryRowContext(ctx, `
			SELECT now(), count(*), count(*) FILTER (WHERE setup_completed_at IS DISTINCT FROM now()) FROM organizations`,
		).Scan(&now, &teams, &unstamped); err != nil {
			t.Fatalf("count the stamps: %v", err)
		}
		if teams < 2 || unstamped != 0 {
			t.Errorf("after the migration %d of %d teams are not stamped with the migration's now() %v, want none", unstamped, teams, now)
		}
		after := uuid.New().String()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'After 304', $2, NOW(), NOW())`,
			after, after); err != nil {
			t.Fatalf("create a team after the migration: %v", err)
		}
		if got := stamp(t, tx, after); got.Valid {
			t.Errorf("a team created after the migration reads setup_completed_at = %v, want NULL", got.Time)
		}
	})

	t.Run("run again", func(t *testing.T) {
		tx := begin(t)
		if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
			t.Fatalf("migration 304 again: %v", err)
		}
		var now time.Time
		if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		if got := stamp(t, tx, with); !got.Valid || !got.Time.Equal(passed) {
			t.Errorf("a second run moved a team's stamp: %v (valid %v), want %v", got.Time, got.Valid, passed)
		}
		if got := stamp(t, tx, without); !got.Valid || !got.Time.Equal(now) {
			t.Errorf("a second run left a team without a stamp: %v (valid %v), want %v", got.Time, got.Valid, now)
		}
	})

	// Both transactions are rolled back: the shared database's teams read what they did before.
	if got := stamp(t, c.DB(), with); !got.Valid || !got.Time.Equal(passed) {
		t.Errorf("after the test the stamped team reads %v (valid %v), want %v", got.Time, got.Valid, passed)
	}
	if got := stamp(t, c.DB(), without); got.Valid {
		t.Errorf("after the test the team without a stamp reads %v, want NULL", got.Time)
	}
}
