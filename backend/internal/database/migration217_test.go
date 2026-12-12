package database_test

// Migration 217 (site_retention_state): the retention purge's watermark. This test lived in the
// visitor-presence purge tests until those tables were retired (09/10-10-2026).

import (
	"os"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestMigration217StartsEachSiteAtItsCurrentCutoff: the migration's initial watermark is the cutoff
// each site's retention gives now, with the purge's own arithmetic; a site keeping everything gets
// none.
func TestMigration217StartsEachSiteAtItsCurrentCutoff(t *testing.T) {
	c := dbtesting.OpenDB(t)
	kept := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	forever := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM site_retention_state WHERE site_id = ANY($1)`, pq.Array([]string{kept.ID, forever.ID}))
	})
	if _, err := c.DB().Exec(`UPDATE sites SET data_retention_months = 6 WHERE id = $1`, kept.ID); err != nil {
		t.Fatalf("set retention: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE sites SET data_retention_months = 0 WHERE id = $1`, forever.ID); err != nil {
		t.Fatalf("set retention: %v", err)
	}
	sqlText, err := os.ReadFile("../../migrations/217_site_retention_state.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	before := time.Now()
	if _, err := c.DB().Exec(string(sqlText)); err != nil {
		t.Fatalf("run migration 217: %v", err)
	}
	var at time.Time
	if err := c.DB().QueryRow(`SELECT events_purged_before FROM site_retention_state WHERE site_id = $1`, kept.ID).Scan(&at); err != nil {
		t.Fatalf("read watermark: %v", err)
	}
	if lo, hi := database.EventsRetentionCutoff(6, before), database.EventsRetentionCutoff(6, time.Now()); at.Before(lo.Add(-time.Second)) || at.After(hi.Add(time.Second)) {
		t.Errorf("initial watermark %v, want the 6-month cutoff (between %v and %v)", at, lo, hi)
	}
	var n int
	if err := c.DB().QueryRow(`SELECT COUNT(*) FROM site_retention_state WHERE site_id = $1`, forever.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("a site keeping everything got a watermark row")
	}
}
