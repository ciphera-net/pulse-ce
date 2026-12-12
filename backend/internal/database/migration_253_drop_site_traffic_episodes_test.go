package database_test

// Migration 253 drops site_traffic_episodes, the removed traffic watcher's episode ledger. The table
// is the REFERENCING side of a foreign key to sites, so its DROP needs an ACCESS EXCLUSIVE lock on
// sites, the shape that held sites for 103 s on 06-10-2026 (migration 230's note). The file's
// lock_timeout is what keeps a busy sites table from queueing every request behind the migration;
// this proves it, and that the rollback file is the migration's inverse.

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

// migration253SQL reads the real file with its `SET LOCAL lock_timeout = '5s'` forced down to 1s,
// as migration230SQL does, so the contention case fails fast.
func migration253SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/253_drop_site_traffic_episodes.sql")
	if err != nil {
		t.Fatalf("read migration 253: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 253: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "DROP TABLE") {
		t.Fatalf("migration 253: the lock_timeout must be set before the DROP")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

func TestMigration253GivesUpOnABusySitesTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))

	exists := func() bool {
		t.Helper()
		var reg *string
		if err := c.DB().QueryRow(`SELECT to_regclass('site_traffic_episodes')::text`).Scan(&reg); err != nil {
			t.Fatalf("to_regclass(site_traffic_episodes): %v", err)
		}
		return reg != nil
	}
	// CI's database has run every migration, so the table is already gone: recreate it with the
	// rollback file (on its own connection, whose session-level lock_timeout is reset before the
	// connection returns to the pool), and drop it again whatever happens below — the reset
	// classification test reads the schema and expects it absent.
	t.Cleanup(func() { _, _ = c.DB().Exec(`DROP TABLE IF EXISTS site_traffic_episodes`) })
	rollback, err := os.ReadFile("../../migrations/rollback/253_rollback_drop_site_traffic_episodes.sql")
	if err != nil {
		t.Fatalf("read rollback 253: %v", err)
	}
	conn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, string(rollback)); err != nil {
		t.Fatalf("rollback 253: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `RESET lock_timeout`)
	_ = conn.Close()
	if !exists() {
		t.Fatal("after the rollback: site_traffic_episodes does not exist")
	}
	// The recreated table takes an episode the way the watcher wrote one, and its partial unique
	// index still refuses a second open episode for the same site and direction.
	if _, err := c.DB().Exec(`INSERT INTO site_traffic_episodes (site_id, direction, first_day, observed, expected)
		VALUES ($1, 'fell', '2026-11-01', 10, 40)`, site.ID); err != nil {
		t.Fatalf("insert an episode into the recreated table: %v", err)
	}
	_, err = c.DB().Exec(`INSERT INTO site_traffic_episodes (site_id, direction, first_day, observed, expected)
		VALUES ($1, 'fell', '2026-11-02', 11, 40)`, site.ID)
	var dup *pq.Error
	if !errors.As(err, &dup) || dup.Code != "23505" {
		t.Fatalf("a second open 'fell' episode for one site: err %v; want unique_violation (23505)", err)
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
	sqlText := migration253SQL(t)
	start := time.Now()
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 253 behind a reader of sites: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if !exists() {
		t.Fatal("after the timed-out migration: site_traffic_episodes is gone; want nothing dropped")
	}
	_ = reader.Rollback()

	// Uncontended, it drops the table.
	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 253: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if exists() {
		t.Error("after migration 253: site_traffic_episodes still exists")
	}
}
