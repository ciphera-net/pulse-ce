package retention

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
)

func seedPostgresEvent(t *testing.T, c *database.Client, siteID string, ts time.Time) string {
	t.Helper()
	for _, m := range []int{-3, -2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create events partition (%d): %v", m, err)
		}
	}
	id := uuid.NewString()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/old', 'desktop', $4, false)`, id, siteID, uuid.NewString(), ts); err != nil {
		t.Fatalf("seed postgres event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	return id
}

func postgresEventExists(t *testing.T, c *database.Client, id string) bool {
	t.Helper()
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM events WHERE id = $1`, id).Scan(&n); err != nil {
		t.Fatalf("read postgres event: %v", err)
	}
	return n == 1
}

func watermark(t *testing.T, c *database.Client, siteID string) (time.Time, bool) {
	t.Helper()
	var at time.Time
	err := c.DB().QueryRow(`SELECT events_purged_before FROM site_retention_state WHERE site_id = $1`, siteID).Scan(&at)
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}

// TestRetentionPurgeDeletesFromExactlyOneSystemOfRecord pins the switch of Phase 4 step 6 (design
// §4A.11): retention deletes from Postgres `events` while it is the system of record (pulse-cdc carries
// the deletes) and from pulse.events once ClickHouse is — never both, never the other one — and records
// the watermark first either way.
func TestRetentionPurgeDeletesFromExactlyOneSystemOfRecord(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	old := time.Now().UTC().AddDate(0, -2, 0)

	t.Run("postgres", func(t *testing.T) {
		_ = eventstoretest.Admin(t) // skips without ClickHouse: the point is that ClickHouse stays untouched
		site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
		eventstoretest.CleanupSite(t, site.ID)
		pgID := seedPostgresEvent(t, c, site.ID, old)
		chID := eventstoretest.SeedRow(t, site.ID, "/old", old)

		NewPurger(c, time.Hour, nil).purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 1}})

		if postgresEventExists(t, c, pgID) {
			t.Error("the Postgres event older than retention survived: Postgres is the system of record")
		}
		if _, ok := eventstoretest.Path(t, site.ID, chID); !ok {
			t.Error("pulse.events lost the row: before the cut retention reaches ClickHouse only through pulse-cdc")
		}
		if _, ok := watermark(t, c, site.ID); !ok {
			t.Error("no watermark recorded")
		}
	})

	t.Run("clickhouse", func(t *testing.T) {
		eventstoretest.Install(t)
		site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
		eventstoretest.CleanupSite(t, site.ID)
		pgID := seedPostgresEvent(t, c, site.ID, old)
		chID := eventstoretest.SeedRow(t, site.ID, "/old", old)
		keptID := eventstoretest.SeedRow(t, site.ID, "/recent", time.Now().UTC().Add(-time.Hour))

		NewPurger(c, time.Hour, nil).purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 1}})

		if _, ok := eventstoretest.Path(t, site.ID, chID); ok {
			t.Error("the pulse.events row older than retention survived: ClickHouse is the system of record")
		}
		if _, ok := eventstoretest.Path(t, site.ID, keptID); !ok {
			t.Error("a row inside the retention window was deleted")
		}
		if !postgresEventExists(t, c, pgID) {
			t.Error("the Postgres event was deleted although ClickHouse is the system of record")
		}
		wm, ok := watermark(t, c, site.ID)
		if !ok || !wm.After(old) {
			t.Errorf("watermark %v (recorded %v), want one after the deleted row's %v", wm, ok, old)
		}
	})
}

// TestRetentionPurgeOnClickHouseRecordsBeforeItDeletes: no record, no delete — a purge the rollup
// writer and the readers do not know about is how preserved aggregates got overwritten with zeros
// (migration 217). The record is refused here by deleting the site row first (the foreign key fails
// the INSERT), and the ClickHouse rows must survive.
func TestRetentionPurgeOnClickHouseRecordsBeforeItDeletes(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	siteID := uuid.NewString() // no sites row: RecordEventsPurgedBefore's foreign key refuses it
	eventstoretest.CleanupSite(t, siteID)
	chID := eventstoretest.SeedRow(t, siteID, "/old", time.Now().UTC().AddDate(0, -2, 0))

	NewPurger(c, time.Hour, nil).purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: siteID, DataRetentionMonths: 1}})

	if _, ok := eventstoretest.Path(t, siteID, chID); !ok {
		t.Error("the row was deleted although its watermark could not be recorded")
	}
}

// TestRetentionPurgeOnClickHouseWaitsForARewriteOfTheSameSite: the delete runs under the site's events
// lock, which every page-rule rewrite window holds across its read and its re-insert.
func TestRetentionPurgeOnClickHouseWaitsForARewriteOfTheSameSite(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	chID := eventstoretest.SeedRow(t, site.ID, "/old", time.Now().UTC().AddDate(0, -2, 0))

	held, release, lockErr := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		lockErr <- c.WithSiteEventsLock(ctx, site.ID, 0, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	done := make(chan struct{})
	go func() {
		NewPurger(c, time.Hour, nil).purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 1}})
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the purge finished while a rewrite held the site's events lock")
	case <-time.After(1500 * time.Millisecond):
	}
	if _, ok := eventstoretest.Path(t, site.ID, chID); !ok {
		t.Fatal("the row was deleted while the lock was held")
	}
	close(release)
	if err := <-lockErr; err != nil {
		t.Fatalf("holding the lock: %v", err)
	}
	<-done
	if _, ok := eventstoretest.Path(t, site.ID, chID); ok {
		t.Error("after the lock was released the row older than retention is still there")
	}
}
