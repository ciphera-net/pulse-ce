package retention

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
)

func deletionRecord(t *testing.T, c *database.Client, siteID string) (pending, completed int, lastError string) {
	t.Helper()
	if err := c.DB().QueryRow(`
		SELECT count(*) FILTER (WHERE completed_at IS NULL), count(*) FILTER (WHERE completed_at IS NOT NULL),
		       COALESCE(max(last_error), '')
		  FROM event_deletions WHERE site_id = $1`, siteID).Scan(&pending, &completed, &lastError); err != nil {
		t.Fatalf("read event_deletions: %v", err)
	}
	return pending, completed, lastError
}

func forgetDeletions(t *testing.T, c *database.Client, siteID string) {
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM event_deletions WHERE site_id = $1`, siteID) })
}

// testWorker sees only the given sites: CI's database holds every other test's records too (each
// seeded site's cleanup deletes it, and the trigger records that), and its ClickHouse holds fixtures
// with no sites row.
func testWorker(c *database.Client, sites ...string) *EventDeletionWorker {
	w := NewEventDeletionWorker(c, nil)
	w.batch = 100000
	w.onlySites = map[string]bool{}
	for _, s := range sites {
		w.onlySites[s] = true
	}
	return w
}

func runFor(t *testing.T, c *database.Client, siteID string) {
	t.Helper()
	if _, err := testWorker(c, siteID).RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

// A deleted site's stored events go once ClickHouse is the system of record, and the record says so;
// before the cut the worker does nothing at all and the record waits.
func TestEventDeletionWorkerFinishesADeletedSitesEventsOnlyOnClickHouse(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	forgetDeletions(t, c, site.ID)
	a := eventstoretest.SeedRow(t, site.ID, "/a", time.Now().UTC().Add(-48*time.Hour))
	b := eventstoretest.SeedRow(t, site.ID, "/b", time.Now().UTC().Add(-time.Minute))
	if err := c.DeleteSite(ctx, site.ID); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}

	// Postgres is still the system of record: nothing happens, the record waits for the cut.
	runFor(t, c, site.ID)
	if p, done, _ := deletionRecord(t, c, site.ID); p != 1 || done != 0 {
		t.Fatalf("before the cut: %d pending, %d completed; want the record left pending", p, done)
	}
	if _, ok := eventstoretest.Path(t, site.ID, a); !ok {
		t.Fatal("before the cut the worker deleted from pulse.events (pulse-cdc carries the cascade then)")
	}

	eventstoretest.Install(t)
	runFor(t, c, site.ID)
	if p, done, lastErr := deletionRecord(t, c, site.ID); p != 0 || done != 1 {
		t.Fatalf("after the cut: %d pending, %d completed (last error %q); want it completed", p, done, lastErr)
	}
	for _, id := range []string{a, b} {
		if _, ok := eventstoretest.Path(t, site.ID, id); ok {
			t.Errorf("row %s of the deleted site is still visible", id)
		}
	}
	// Idempotent: a further pass finds nothing pending for the site.
	runFor(t, c, site.ID)
	if p, done, _ := deletionRecord(t, c, site.ID); p != 0 || done != 1 {
		t.Errorf("a second pass changed the record: %d pending, %d completed", p, done)
	}
}

// A record that names a site which exists again (a restore from backup) must never take its events:
// the worker refuses, says why on the record and keeps it pending.
func TestEventDeletionWorkerNeverDeletesAnExistingSitesEvents(t *testing.T) {
	c := dbtesting.OpenDB(t)
	eventstoretest.Install(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	forgetDeletions(t, c, site.ID)
	id := eventstoretest.SeedRow(t, site.ID, "/kept", time.Now().UTC().Add(-time.Hour))
	if _, err := c.DB().Exec(`INSERT INTO event_deletions (site_id, reason) VALUES ($1, 'site_deleted')`, site.ID); err != nil {
		t.Fatal(err)
	}
	runFor(t, c, site.ID)
	if _, ok := eventstoretest.Path(t, site.ID, id); !ok {
		t.Fatal("the worker deleted the events of a site that exists")
	}
	p, done, lastErr := deletionRecord(t, c, site.ID)
	if p != 1 || done != 0 || !strings.Contains(lastErr, "exists") {
		t.Errorf("record: %d pending, %d completed, last error %q; want it pending with the refusal recorded", p, done, lastErr)
	}
}

// The sweep records exactly the sites that have stored events and no sites row, and the next pass
// deletes them.
func TestOrphanSweepRecordsOnlySitesPostgresDoesNotHave(t *testing.T) {
	c := dbtesting.OpenDB(t)
	eventstoretest.Install(t)
	live := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	orphan := uuid.NewString()
	for _, s := range []string{live.ID, orphan} {
		eventstoretest.CleanupSite(t, s)
		forgetDeletions(t, c, s)
	}
	liveRow := eventstoretest.SeedRow(t, live.ID, "/live", time.Now().UTC().Add(-time.Hour))
	orphanRow := eventstoretest.SeedRow(t, orphan, "/orphan", time.Now().UTC().Add(-time.Hour))

	if _, err := testWorker(c, live.ID, orphan).SweepOrphans(context.Background()); err != nil {
		t.Fatalf("SweepOrphans: %v", err)
	}
	if p, _, _ := deletionRecord(t, c, live.ID); p != 0 {
		t.Errorf("the sweep recorded a deletion for a site that exists")
	}
	if p, _, _ := deletionRecord(t, c, orphan); p != 1 {
		t.Fatalf("the sweep did not record the orphan site (%d pending)", p)
	}
	runFor(t, c, orphan)
	if _, ok := eventstoretest.Path(t, orphan, orphanRow); ok {
		t.Error("the orphan's row survived the pass")
	}
	if _, ok := eventstoretest.Path(t, live.ID, liveRow); !ok {
		t.Error("the live site's row was deleted")
	}
}

// A site reset whose process died after its transaction committed (Phase 4 §4A.13) is advanced by the
// worker's next pass through internal/sitereset, never refused as "the site exists" the way a
// whole-site record for an existing site is.
//
// MUTATION CHECK (11-10-2026): removing the worker's site_reset branch sends the record to the
// whole-site path, which refuses it, and the pre-reset row stays visible.
func TestEventDeletionWorkerAdvancesASiteReset(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	applyDaystateSchema(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	forgetDeletions(t, c, site.ID)
	id := eventstoretest.SeedRow(t, site.ID, "/before-the-reset", time.Now().UTC().Add(-time.Hour))
	if _, _, err := c.ResetSiteDataOnClickHouse(ctx, site.ID, []database.ResetModule{database.ResetModuleAnalytics}, uint64(time.Now().UnixNano())); err != nil {
		t.Fatal(err)
	}
	runFor(t, c, site.ID)
	if _, ok := eventstoretest.Path(t, site.ID, id); ok {
		t.Fatal("the worker did not apply the pending reset")
	}
	rec, err := c.PendingSiteReset(ctx, site.ID)
	if err != nil || rec == nil || rec.EventsDoneAt == nil || rec.Attempts != 0 {
		t.Fatalf("record after the pass = %+v, %v; want phase 1 done, no failed attempt, phase 2 pending its grace", rec, err)
	}
}

func applyDaystateSchema(t *testing.T) {
	t.Helper()
	db := clickhouse.OpenDB(&clickhouse.Options{
		Addr: []string{os.Getenv("TEST_CLICKHOUSE_ADDR")},
		Auth: clickhouse.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")},
	})
	defer db.Close()
	if err := daystate.ApplySchema(context.Background(), db); err != nil {
		t.Fatalf("apply the per-day state schema: %v", err)
	}
}
