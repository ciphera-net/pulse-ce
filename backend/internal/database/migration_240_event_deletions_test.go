package database_test

// Migration 240 records every whole-site deletion of stored events BEFORE anything is deleted from
// ClickHouse (Phase 4 step 6, §4A.11): a trigger on sites writes one pending event_deletions row in the
// deleting transaction, whichever path deleted the site. These tests prove the record follows every
// path, never duplicates, never appears for a soft delete or a rolled-back delete, and that the
// migration gives up on a busy sites table instead of queueing every request behind it.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func pendingDeletions(t *testing.T, c *database.Client, siteID string) (n int, reason string) {
	t.Helper()
	if err := c.DB().QueryRow(`SELECT count(*), COALESCE(max(reason), '') FROM event_deletions WHERE site_id = $1 AND completed_at IS NULL`, siteID).Scan(&n, &reason); err != nil {
		t.Fatalf("read event_deletions: %v", err)
	}
	return n, reason
}

func cleanupDeletions(t *testing.T, c *database.Client, siteIDs ...string) {
	t.Cleanup(func() {
		for _, id := range siteIDs {
			_, _ = c.DB().Exec(`DELETE FROM event_deletions WHERE site_id = $1`, id)
		}
	})
}

func TestSiteDeletionIsRecordedByEveryPath(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	direct := dbtesting.SeedSite(t, c, org)
	soft := dbtesting.SeedSite(t, c, org)
	otherOrg := dbtesting.SeedOrg(t, c)
	byOrg1 := dbtesting.SeedSite(t, c, otherOrg)
	byOrg2 := dbtesting.SeedSite(t, c, otherOrg)
	rolledBack := dbtesting.SeedSite(t, c, org)
	cleanupDeletions(t, c, direct.ID, soft.ID, byOrg1.ID, byOrg2.ID, rolledBack.ID)

	if err := c.DeleteSite(ctx, direct.ID); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	if err := c.SoftDeleteSite(ctx, soft.ID); err != nil {
		t.Fatalf("SoftDeleteSite: %v", err)
	}
	if _, err := c.DeleteSitesByOrganizationID(ctx, otherOrg); err != nil {
		t.Fatalf("DeleteSitesByOrganizationID: %v", err)
	}
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM sites WHERE id = $1`, rolledBack.ID); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()

	for _, s := range []struct{ name, id string }{{"DeleteSite", direct.ID}, {"organisation delete (1)", byOrg1.ID}, {"organisation delete (2)", byOrg2.ID}} {
		if n, reason := pendingDeletions(t, c, s.id); n != 1 || reason != "site_deleted" {
			t.Errorf("%s: %d pending record(s) with reason %q, want 1 'site_deleted'", s.name, n, reason)
		}
	}
	if n, _ := pendingDeletions(t, c, soft.ID); n != 0 {
		t.Errorf("a soft delete recorded %d deletion(s): the site still exists and keeps its events until the purge", n)
	}
	if n, _ := pendingDeletions(t, c, rolledBack.ID); n != 0 {
		t.Errorf("a rolled-back delete left %d record(s): the record must commit with the delete or not at all", n)
	}

	// One pending record per site: the orphan sweep finding the same site adds nothing.
	if ok, err := c.RecordOrphanEventDeletion(ctx, direct.ID); err != nil || ok {
		t.Errorf("RecordOrphanEventDeletion for a site already pending = %v, %v; want false, nil", ok, err)
	}
	if n, _ := pendingDeletions(t, c, direct.ID); n != 1 {
		t.Errorf("%d pending records for one site, want 1", n)
	}
	// The sweep never records a site that exists (soft-deleted included).
	if ok, err := c.RecordOrphanEventDeletion(ctx, soft.ID); err != nil || ok {
		t.Errorf("RecordOrphanEventDeletion for an existing site = %v, %v; want false, nil", ok, err)
	}
	orphan := uuid.NewString()
	cleanupDeletions(t, c, orphan)
	if ok, err := c.RecordOrphanEventDeletion(ctx, orphan); err != nil || !ok {
		t.Errorf("RecordOrphanEventDeletion for a site Postgres does not have = %v, %v; want true, nil", ok, err)
	}
	if n, reason := pendingDeletions(t, c, orphan); n != 1 || reason != "orphan" {
		t.Errorf("orphan: %d pending with reason %q, want 1 'orphan'", n, reason)
	}

	// Completing a record frees the site for a new one (a second deletion after a restore).
	var id int64
	if err := c.DB().QueryRow(`SELECT id FROM event_deletions WHERE site_id = $1 AND completed_at IS NULL`, orphan).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteEventDeletion(ctx, id, 42); err != nil {
		t.Fatalf("CompleteEventDeletion: %v", err)
	}
	var rows int64
	if err := c.DB().QueryRow(`SELECT deleted_rows FROM event_deletions WHERE id = $1 AND completed_at IS NOT NULL`, id).Scan(&rows); err != nil || rows != 42 {
		t.Errorf("completed record: deleted_rows %d, %v; want 42", rows, err)
	}
	if ok, err := c.RecordOrphanEventDeletion(ctx, orphan); err != nil || !ok {
		t.Errorf("RecordOrphanEventDeletion after completion = %v, %v; want a new pending record", ok, err)
	}
}

func migration240SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/240_event_deletions.sql")
	if err != nil {
		t.Fatalf("read migration 240: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 240: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "\nCREATE TRIGGER sites_record_event_deletion") {
		t.Fatalf("migration 240: the lock_timeout must be set before the trigger is created")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

// CREATE TRIGGER takes SHARE ROW EXCLUSIVE on sites, which waits for any open transaction that
// wrote a site. Behind one, the migration must give up after its lock_timeout, leaving nothing
// half-made; uncontended it applies, and the rollback file is its inverse.
func TestMigration240GivesUpOnABusySitesTableAndRollsBack(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	triggerExists := func() bool {
		var n int
		if err := c.DB().QueryRow(`SELECT count(*) FROM pg_trigger WHERE tgname = 'sites_record_event_deletion' AND tgrelid = 'sites'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	// Whatever happens below, leave the migration applied: the other tests rely on it. The rollback
	// drops the table, so every later migration that changes it (241: the site reset records) is
	// applied again after it.
	sqlText := migration240SQL(t)
	later, err := os.ReadFile("../../migrations/241_site_reset_records.sql")
	if err != nil {
		t.Fatalf("read migration 241: %v", err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{sqlText, string(later)} {
			tx, err := c.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Errorf("re-apply after the rollback test: %v", err)
				return
			}
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				t.Errorf("re-apply after the rollback test: %v", err)
				return
			}
			_ = tx.Commit()
		}
	})

	rollback, err := os.ReadFile("../../migrations/rollback/240_rollback_event_deletions.sql")
	if err != nil {
		t.Fatalf("read rollback 240: %v", err)
	}
	conn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, string(rollback)); err != nil {
		t.Fatalf("rollback 240: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `RESET lock_timeout`)
	_ = conn.Close()
	var reg *string
	if err := c.DB().QueryRow(`SELECT to_regclass('event_deletions')::text`).Scan(&reg); err != nil || reg != nil || triggerExists() {
		t.Fatalf("after the rollback: table %v, trigger %v; want neither", reg, triggerExists())
	}

	// A writer holds sites (ROW EXCLUSIVE, what any open transaction that updated a site holds).
	writer, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `UPDATE sites SET name = name WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 240 behind a writer of sites: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if triggerExists() {
		t.Fatal("the timed-out migration left the trigger behind")
	}
	_ = writer.Rollback()

	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration 240: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !triggerExists() {
		t.Fatal("after migration 240 the trigger is missing")
	}
}
