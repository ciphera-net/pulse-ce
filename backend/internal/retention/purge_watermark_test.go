package retention

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestRetentionPurgeRecordsAWatermarkThatNeverMovesBack: the per-site purge records how far back it
// deletes before deleting (migration 217), and raising the site's retention afterwards leaves the
// recorded boundary where it was, because those events are gone.
func TestRetentionPurgeRecordsAWatermarkThatNeverMovesBack(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM site_retention_state WHERE site_id = $1`, site.ID) })
	p := NewPurger(db, time.Hour, nil)

	read := func() time.Time {
		var at time.Time
		if err := db.DB().QueryRow(`SELECT events_purged_before FROM site_retention_state WHERE site_id = $1`, site.ID).Scan(&at); err != nil {
			t.Fatalf("read watermark: %v", err)
		}
		return at
	}
	before := time.Now()
	p.purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 6}})
	first := read()
	if lo, hi := database.EventsRetentionCutoff(6, before), database.EventsRetentionCutoff(6, time.Now()); first.Before(lo.Add(-time.Second)) || first.After(hi.Add(time.Second)) {
		t.Fatalf("watermark %v, want the 6-month cutoff of this run (between %v and %v)", first, lo, hi)
	}

	p.purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 36}})
	if got := read(); !got.Equal(first) {
		t.Fatalf("watermark moved to %v after retention was raised to 36 months; it must stay at %v", got, first)
	}
	p.purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 1}})
	if got := read(); !got.After(first) {
		t.Fatalf("watermark %v did not advance when retention was lowered to 1 month (was %v)", got, first)
	}
}
