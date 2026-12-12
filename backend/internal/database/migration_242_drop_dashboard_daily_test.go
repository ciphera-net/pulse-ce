package database_test

// Migration 242 drops dashboard_daily, the last of the three retired dashboard rollups, and the
// retired 'dashboard' kind's rollup_state rows. The table is the REFERENCING side of a foreign key
// to sites, so the DROP needs an ACCESS EXCLUSIVE lock on sites — the shape that held sites for
// 103 s on 06-10-2026. The file's lock_timeout is what keeps a busy sites table from queueing every
// request behind the migration; this proves it, that the rollback file recreates the definition
// production had, and that the funnels kind's rollup_state rows are left alone.

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// migration242SQL reads the real file with its `SET LOCAL lock_timeout = '5s'` forced down to 1s,
// as migration234SQL does, so the contention case fails fast.
func migration242SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/242_drop_dashboard_daily.sql")
	if err != nil {
		t.Fatalf("read migration 242: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 242: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "DROP TABLE") {
		t.Fatalf("migration 242: the lock_timeout must be set before the DROP")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

// TestMigration242GivesUpOnABusySitesTable: behind a reader of sites the migration gives up after
// its lock_timeout with nothing dropped or deleted; uncontended it drops the table and deletes the
// 'dashboard' rollup_state rows, and only those.
//
// MUTATION CHECKS: the lock_timeout line removed → the contended run waits on the reader instead of
// failing with 55P03 (the test's own transaction deadline fails it); the DELETE's kind widened or
// dropped → the funnels row goes too, or the dashboard row stays.
func TestMigration242GivesUpOnABusySitesTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	exists := func() bool {
		t.Helper()
		var reg *string
		if err := c.DB().QueryRow(`SELECT to_regclass('dashboard_daily')::text`).Scan(&reg); err != nil {
			t.Fatalf("to_regclass(dashboard_daily): %v", err)
		}
		return reg != nil
	}
	kinds := func() []string {
		t.Helper()
		var out []string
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
			out = append(out, k)
		}
		return out
	}
	// CI's database has run every migration, so the table is already gone: recreate it with the
	// rollback file (in a transaction of its own: its SET LOCAL needs one), and drop it again
	// whatever happens below — the reset classification test reads the schema and expects it absent.
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DROP TABLE IF EXISTS dashboard_daily`)
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
	})
	rollback, err := os.ReadFile("../../migrations/rollback/242_rollback_drop_dashboard_daily.sql")
	if err != nil {
		t.Fatalf("read rollback 242: %v", err)
	}
	rtx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtx.ExecContext(ctx, string(rollback)); err != nil {
		_ = rtx.Rollback()
		t.Fatalf("rollback 242: %v", err)
	}
	if err := rtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !exists() {
		t.Fatal("after the rollback: dashboard_daily does not exist")
	}

	// The rollback recreates production's definition (read on the standby 11-10-2026), listed in
	// BYTE order (see migration 234's test for why the COLLATE "C").
	var got []string
	rows, err := c.DB().Query(`
		SELECT def FROM (
			SELECT column_name || ' ' || data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '')
			  FROM information_schema.columns WHERE table_name = 'dashboard_daily'
			UNION ALL SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'dashboard_daily'::regclass
			UNION ALL SELECT indexdef FROM pg_indexes WHERE tablename = 'dashboard_daily' AND indexname NOT LIKE '%_pkey'
		) d(def)
		ORDER BY def COLLATE "C"`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	rows.Close()
	want := []string{
		"FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE",
		"PRIMARY KEY (site_id, date)",
		"bounce_visits bigint NO 0", "computed_at timestamp with time zone NO now()", "date date NO ",
		"duration_measured_visits bigint NO 0", "duration_sum double precision NO 0", "pageviews bigint NO 0",
		"scroll_100 bigint NO 0", "scroll_25 bigint NO 0", "scroll_50 bigint NO 0", "scroll_75 bigint NO 0",
		"scroll_count bigint NO 0", "scroll_sum double precision NO 0", "scroll_total bigint NO 0",
		"site_id uuid NO ", "visible_count bigint NO 0", "visible_sum double precision NO 0",
		"visitors_day bigint NO 0", "visitors_hll USER-DEFINED YES ", "visits bigint NO 0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rollback dashboard_daily definition:\n got  %q\n want %q", got, want)
	}
	if _, err := c.DB().Exec(`INSERT INTO dashboard_daily (site_id, date, visitors_day) VALUES ($1, '2026-10-01', 9)`, site.ID); err != nil {
		t.Fatalf("seed dashboard_daily: %v", err)
	}
	for _, kind := range []string{"dashboard", "funnels"} {
		if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at) VALUES ($1, '2026-10-01', $2, now())`, site.ID, kind); err != nil {
			t.Fatalf("seed rollup_state %s: %v", kind, err)
		}
	}

	// A reader holds sites (ACCESS SHARE, what any open transaction that read a site holds): the
	// migration waits its lock_timeout for the ACCESS EXCLUSIVE lock and gives up, changing nothing.
	reader, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }() // before the cleanup's DROP, which would wait on it
	if _, err := reader.ExecContext(ctx, `SELECT count(*) FROM sites WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	sqlText := migration242SQL(t)
	start := time.Now()
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tx, err := c.DB().BeginTx(tctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(tctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 242 behind a reader of sites: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if !exists() {
		t.Fatal("after the timed-out migration: dashboard_daily is gone, want nothing dropped")
	}
	if got := kinds(); !reflect.DeepEqual(got, []string{"dashboard", "funnels"}) {
		t.Fatalf("after the timed-out migration: rollup_state kinds %v, want both kept", got)
	}
	_ = reader.Rollback()

	// Uncontended, it drops the table and deletes the 'dashboard' rows, and only those.
	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 242: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if exists() {
		t.Error("after migration 242: dashboard_daily still exists")
	}
	if got := kinds(); !reflect.DeepEqual(got, []string{"funnels"}) {
		t.Errorf("after migration 242: rollup_state kinds %v, want only funnels", got)
	}
}
