package retention

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
)

// TestRetentionOnClickHouseDeletesTheHoldsOfPurgedSessions (Phase 4 step 7, §4A.14): after the cut the
// hold is the conviction, and retention deletes rows in ClickHouse only, so a hold whose whole range is
// before the cutoff would outlive every row it hides. The purge deletes it; a hold that spans the cutoff
// (later rows remain) is kept, and so is a recent one.
//
// Mutation: drop the DeleteSessionHoldsBefore call from purgeSiteEvents — the old hold survives.
func TestRetentionOnClickHouseDeletesTheHoldsOfPurgedSessions(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, site.ID) })
	old := time.Now().UTC().AddDate(0, -3, 0)
	recent := time.Now().UTC().Add(-time.Hour)
	eventstoretest.SeedRow(t, site.ID, "/old", old)
	for _, h := range []struct {
		session     string
		first, last time.Time
	}{
		{"held-old", old, old.Add(time.Minute)},
		{"held-spanning", old, recent},
		{"held-recent", recent, recent.Add(time.Minute)},
	} {
		if _, err := c.DB().Exec(`INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at) VALUES ($1, $2, gen_random_uuid(), $3, $4)`,
			site.ID, h.session, h.first, h.last); err != nil {
			t.Fatal(err)
		}
	}
	NewPurger(c, time.Hour, nil).purgeSitesParallel(ctx, []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 1}})
	left := map[string]bool{}
	rows, err := c.DB().Query(`SELECT session_id FROM cerberus_session_holds WHERE site_id = $1`, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		left[s] = true
	}
	rows.Close()
	if left["held-old"] || !left["held-spanning"] || !left["held-recent"] || len(left) != 2 {
		t.Fatalf("holds after retention on ClickHouse: %v; want the spanning and the recent one", left)
	}
}
