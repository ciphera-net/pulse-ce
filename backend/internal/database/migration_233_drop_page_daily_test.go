package database_test

// Migration 233 drops the retired Postgres page_daily. The table is the REFERENCING side of a
// foreign key to sites, so the DROP needs an ACCESS EXCLUSIVE lock on sites — the shape that held
// sites for 103 s on 06-10-2026. The file's lock_timeout is what keeps a busy sites table from
// queueing every request behind the migration; this proves it, and that the rollback file
// recreates the definition production had.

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

// migration233SQL reads the real file with its `SET LOCAL lock_timeout = '5s'` forced down to 1s,
// as migration229SQL does, so the contention case fails fast.
func migration233SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/233_drop_page_daily.sql")
	if err != nil {
		t.Fatalf("read migration 233: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 233: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "DROP TABLE") {
		t.Fatalf("migration 233: the lock_timeout must be set before the DROP")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

func TestMigration233GivesUpOnABusySitesTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	exists := func() bool {
		t.Helper()
		var reg *string
		if err := c.DB().QueryRow(`SELECT to_regclass('page_daily')::text`).Scan(&reg); err != nil {
			t.Fatalf("to_regclass(page_daily): %v", err)
		}
		return reg != nil
	}
	// CI's database has run every migration, so the table is already gone: recreate it with the
	// rollback file (on its own connection, whose session-level lock_timeout is reset before the
	// connection returns to the pool), and drop it again whatever happens below — the reset
	// classification test reads the schema and expects it absent.
	t.Cleanup(func() { _, _ = c.DB().Exec(`DROP TABLE IF EXISTS page_daily`) })
	rollback, err := os.ReadFile("../../migrations/rollback/233_rollback_drop_page_daily.sql")
	if err != nil {
		t.Fatalf("read rollback 233: %v", err)
	}
	conn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, string(rollback)); err != nil {
		_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		t.Fatalf("rollback 233: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if !exists() {
		t.Fatal("after the rollback: page_daily does not exist")
	}

	// The rollback recreates production's definition (columns, defaults, constraints, indexes, read
	// on the standby 11-10-2026).
	var cols []string
	rows, err := c.DB().Query(`SELECT column_name || ' ' || data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '')
		FROM information_schema.columns WHERE table_name = 'page_daily' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, s)
	}
	rows.Close()
	wantCols := []string{
		"site_id uuid NO ", "date date NO ", "path text NO ", "pageviews integer NO 0", "visitors integer NO 0",
		"created_at timestamp with time zone NO now()", "updated_at timestamp with time zone NO now()",
	}
	if !reflect.DeepEqual(cols, wantCols) {
		t.Fatalf("rollback columns = %q\nwant %q", cols, wantCols)
	}
	var defs []string
	rows, err = c.DB().Query(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'page_daily'::regclass
		UNION ALL SELECT indexdef FROM pg_indexes WHERE tablename = 'page_daily' AND indexname <> 'page_daily_pkey' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		defs = append(defs, s)
	}
	rows.Close()
	wantDefs := []string{
		"CREATE INDEX idx_page_daily_site_path_date ON public.page_daily USING btree (site_id, path, date DESC)",
		"FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE",
		"PRIMARY KEY (site_id, date, path)",
	}
	if !reflect.DeepEqual(defs, wantDefs) {
		t.Fatalf("rollback constraints/indexes = %q\nwant %q", defs, wantDefs)
	}
	if _, err := c.DB().Exec(`INSERT INTO page_daily (site_id, date, path, pageviews, visitors) VALUES ($1, '2026-10-01', '/', 1, 1)`, site.ID); err != nil {
		t.Fatalf("seed page_daily: %v", err)
	}

	// A reader holds sites (ACCESS SHARE, what any open transaction that read a site holds): the
	// migration waits its lock_timeout for the ACCESS EXCLUSIVE lock and gives up, dropping nothing.
	reader, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }() // before the cleanup's DROP, which would wait on it
	if _, err := reader.ExecContext(ctx, `SELECT count(*) FROM sites WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	sqlText := migration233SQL(t)
	start := time.Now()
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 233 behind a reader of sites: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if !exists() {
		t.Fatal("after the timed-out migration: page_daily is gone, want it untouched (nothing dropped)")
	}
	_ = reader.Rollback()

	// Uncontended, it drops the table.
	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 233: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if exists() {
		t.Error("after migration 233: page_daily still exists")
	}
}
