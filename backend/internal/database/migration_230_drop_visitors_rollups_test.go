package database_test

// Migration 230 drops the retired visits rollups (visit_rollup, visitor_month_presence,
// visitor_presence_days) and the 'visits' kind's rollup_state rows. Each table is the REFERENCING
// side of a foreign key to sites, so each DROP needs an ACCESS EXCLUSIVE lock on sites — the shape
// that held sites for 103 s on 06-10-2026. The file's lock_timeout is what keeps a busy sites table
// from queueing every request behind the migration; this proves it, and that the rollback file is
// the migration's inverse.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

var migration230Tables = []string{"visit_rollup", "visitor_month_presence", "visitor_presence_days"}

// migration230SQL reads the real file with its `SET LOCAL lock_timeout = '5s'` forced down to 1s,
// as migration222SQLWithShortLockTimeout does, so the contention case fails fast.
func migration230SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/230_drop_visitors_rollups.sql")
	if err != nil {
		t.Fatalf("read migration 230: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 230: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "DROP TABLE") {
		t.Fatalf("migration 230: the lock_timeout must be set before the first DROP")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

func TestMigration230GivesUpOnABusySitesTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	exists := func() []string {
		t.Helper()
		var out []string
		for _, table := range migration230Tables {
			var reg *string
			if err := c.DB().QueryRow(`SELECT to_regclass($1)::text`, table).Scan(&reg); err != nil {
				t.Fatalf("to_regclass(%s): %v", table, err)
			}
			if reg != nil {
				out = append(out, table)
			}
		}
		return out
	}
	// CI's database has run every migration, so the tables are already gone: recreate them with the
	// rollback file (on its own connection, whose session-level lock_timeout is reset before the
	// connection returns to the pool), and drop them again whatever happens below — the reset
	// classification test reads the schema and expects them absent.
	t.Cleanup(func() {
		for _, table := range migration230Tables {
			_, _ = c.DB().Exec(`DROP TABLE IF EXISTS ` + table)
		}
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
	})
	rollback, err := os.ReadFile("../../migrations/rollback/230_rollback_drop_visitors_rollups.sql")
	if err != nil {
		t.Fatalf("read rollback 230: %v", err)
	}
	conn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, string(rollback)); err != nil {
		t.Fatalf("rollback 230: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `RESET lock_timeout`)
	_ = conn.Close()
	if got := exists(); len(got) != len(migration230Tables) {
		t.Fatalf("after the rollback: %v exist, want all of %v", got, migration230Tables)
	}
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at, dirty_since) VALUES
		($1, '2026-10-01', 'visits', now(), now()), ($1, '2026-10-01', 'dashboard', now(), NULL)`, site.ID); err != nil {
		t.Fatalf("seed rollup_state: %v", err)
	}

	// A reader holds sites (ACCESS SHARE, what any open transaction that read a site holds): the
	// migration waits its lock_timeout for the ACCESS EXCLUSIVE lock and gives up, dropping nothing.
	reader, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }() // before the cleanup's DROPs, which would wait on it
	if _, err := reader.ExecContext(ctx, `SELECT count(*) FROM sites WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	sqlText := migration230SQL(t)
	start := time.Now()
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 230 behind a reader of sites: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if got := exists(); len(got) != len(migration230Tables) {
		t.Fatalf("after the timed-out migration: %v exist, want all of %v (nothing dropped)", got, migration230Tables)
	}
	_ = reader.Rollback()

	// Uncontended, it drops the three tables and only the retired kind's rollup_state rows.
	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 230: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := exists(); len(got) != 0 {
		t.Errorf("after migration 230: %v still exist", got)
	}
	var kinds []string
	rows, err := c.DB().Query(`SELECT kind FROM rollup_state WHERE site_id = $1 ORDER BY kind`, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	if strings.Join(kinds, ",") != "dashboard" {
		t.Errorf("rollup_state kinds left for the site: %v; want only dashboard", kinds)
	}
}
