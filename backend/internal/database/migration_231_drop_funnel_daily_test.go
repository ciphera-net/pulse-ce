package database_test

// Migration 231 drops the retired Postgres funnel_daily. The table is the REFERENCING side of TWO
// foreign keys — site_id → sites and funnel_id → funnels — so its DROP needs an ACCESS EXCLUSIVE lock
// on both: the shape that held sites for 103 s on 06-10-2026. The file's lock_timeout is what keeps a
// busy sites or funnels table from queueing every request behind the migration; this proves it for
// each, that the funnels kind's rollup_state rows survive (they confirm the days pulse.funnel_daily
// serves), and that the rollback file recreates the definition production held.

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// migration231SQL reads the real file with its `SET LOCAL lock_timeout = '5s'` forced down to 1s, as
// migration230SQL does, so the contention cases fail fast.
func migration231SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/231_drop_funnel_daily.sql")
	if err != nil {
		t.Fatalf("read migration 231: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 231: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "DROP TABLE") {
		t.Fatalf("migration 231: the lock_timeout must be set before the DROP")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

// TestMigration231GivesUpOnABusySitesOrFunnelsTable: behind a reader of sites, and separately
// behind a reader of funnels, the migration waits its lock_timeout and gives up (55P03) with
// nothing dropped; uncontended it drops funnel_daily and leaves rollup_state alone.
//
// MUTATION CHECKS: delete the file's SET LOCAL lock_timeout → migration231SQL refuses the file
// (and TestNewMigrationsBoundTheirLocks flags it); add a `DELETE FROM rollup_state WHERE kind =
// 'funnels'` → the kept-rows assertion fails; drop the funnel_id foreign key from the rollback → the
// definition check fails and the funnels reader no longer blocks the DROP.
func TestMigration231GivesUpOnABusySitesOrFunnelsTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	funnel, err := c.CreateFunnel(ctx, site.ID, "migration-231", "", []database.FunnelStep{{Value: "/", Type: "exact"}})
	if err != nil {
		t.Fatal(err)
	}

	exists := func() bool {
		t.Helper()
		var reg *string
		if err := c.DB().QueryRow(`SELECT to_regclass('funnel_daily')::text`).Scan(&reg); err != nil {
			t.Fatalf("to_regclass(funnel_daily): %v", err)
		}
		return reg != nil
	}
	// CI's database has run every migration, so the table is already gone: recreate it with the
	// rollback file (on its own connection, whose session-level lock_timeout is reset before the
	// connection returns to the pool), and drop it again whatever happens below — the reset
	// classification test reads the schema and expects it absent.
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DROP TABLE IF EXISTS funnel_daily`)
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM funnels WHERE site_id = $1`, site.ID)
	})
	rollback, err := os.ReadFile("../../migrations/rollback/231_rollback_drop_funnel_daily.sql")
	if err != nil {
		t.Fatalf("read rollback 231: %v", err)
	}
	conn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, string(rollback)); err != nil {
		t.Fatalf("rollback 231: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `RESET lock_timeout`)
	_ = conn.Close()
	if !exists() {
		t.Fatal("after the rollback funnel_daily does not exist")
	}
	assertFunnelDailyDefinitionIsProductions(t, c)
	if _, err := c.DB().Exec(`INSERT INTO funnel_daily (site_id, funnel_id, date, step_no, reached) VALUES ($1, $2, '2026-10-01', 1, 3)`, site.ID, funnel.ID); err != nil {
		t.Fatalf("seed funnel_daily: %v", err)
	}
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at) VALUES
		($1, '2026-10-01', 'funnels', now()), ($1, '2026-10-01', 'dashboard', now())`, site.ID); err != nil {
		t.Fatalf("seed rollup_state: %v", err)
	}

	sqlText := migration231SQL(t)
	// A reader holds the table (ACCESS SHARE, what any open transaction that read it holds): the
	// migration waits its lock_timeout for the ACCESS EXCLUSIVE lock and gives up, dropping nothing.
	for _, held := range []struct{ table, query string }{
		{"sites", `SELECT count(*) FROM sites WHERE id = $1`},
		{"funnels", `SELECT count(*) FROM funnels WHERE site_id = $1`},
	} {
		reader, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ExecContext(ctx, held.query, site.ID); err != nil {
			_ = reader.Rollback()
			t.Fatal(err)
		}
		start := time.Now()
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			_ = reader.Rollback()
			t.Fatal(err)
		}
		_, err = tx.ExecContext(ctx, sqlText)
		_ = tx.Rollback()
		took := time.Since(start)
		_ = reader.Rollback()
		var pqErr *pq.Error
		if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
			t.Fatalf("migration 231 behind a reader of %s: err %v; want lock_not_available (55P03) after its lock_timeout", held.table, err)
		}
		if took > 4*time.Second {
			t.Errorf("behind a reader of %s: gave up after %v; want about its 1 s lock_timeout", held.table, took)
		}
		if !exists() {
			t.Fatalf("after the migration timed out behind a reader of %s funnel_daily is gone; want nothing dropped", held.table)
		}
	}

	// Uncontended, it drops funnel_daily and touches no rollup_state row.
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 231: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if exists() {
		t.Error("after migration 231 funnel_daily still exists")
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
	if strings.Join(kinds, ",") != "dashboard,funnels" {
		t.Errorf("rollup_state kinds left for the site: %v; want dashboard and funnels (the funnels rows confirm pulse.funnel_daily's days)", kinds)
	}
}

// assertFunnelDailyDefinitionIsProductions pins the recreated table to what production held when
// migration 231 was written (read on the standby, 11-10-2026): its columns, types, nullability and
// defaults, and its three constraints.
func assertFunnelDailyDefinitionIsProductions(t *testing.T, c *database.Client) {
	t.Helper()
	rows, err := c.DB().Query(`
		SELECT a.attname || ' ' || format_type(a.atttypid, a.atttypmod) || CASE WHEN a.attnotnull THEN ' not null' ELSE '' END
		       || COALESCE(' default ' || pg_get_expr(d.adbin, d.adrelid), '')
		  FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		 WHERE a.attrelid = 'funnel_daily'::regclass AND a.attnum > 0 AND NOT a.attisdropped
		 ORDER BY a.attnum`)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, s)
	}
	rows.Close()
	wantCols := []string{
		"site_id uuid not null",
		"funnel_id uuid not null",
		"date date not null",
		"step_no smallint not null",
		"reached bigint not null default 0",
		"from_prev_times double precision[] not null default '{}'::double precision[]",
		"from_entry_times double precision[] not null default '{}'::double precision[]",
		"computed_at timestamp with time zone not null default now()",
	}
	if strings.Join(cols, "\n") != strings.Join(wantCols, "\n") {
		t.Errorf("rollback 231 columns:\n%s\nwant production's:\n%s", strings.Join(cols, "\n"), strings.Join(wantCols, "\n"))
	}
	rows, err = c.DB().Query(`SELECT conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'funnel_daily'::regclass`)
	if err != nil {
		t.Fatal(err)
	}
	var cons []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		cons = append(cons, s)
	}
	rows.Close()
	sort.Strings(cons)
	wantCons := []string{
		"funnel_daily_funnel_id_fkey FOREIGN KEY (funnel_id) REFERENCES funnels(id) ON DELETE CASCADE",
		"funnel_daily_pkey PRIMARY KEY (site_id, funnel_id, date, step_no)",
		"funnel_daily_site_id_fkey FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE",
	}
	if strings.Join(cons, "\n") != strings.Join(wantCons, "\n") {
		t.Errorf("rollback 231 constraints:\n%s\nwant production's:\n%s", strings.Join(cons, "\n"), strings.Join(wantCons, "\n"))
	}
}
