package aggregator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// cutResolver turns the named read surfaces on (database.CHReadModeResolver, no ClickHouse client).
type cutResolver map[string]bool

func (r cutResolver) ModeFor(s string) config.CHReadMode {
	if r[s] {
		return config.CHReadOn
	}
	return config.CHReadOff
}
func (cutResolver) Available() bool       { return true }
func (cutResolver) ShadowSample() float64 { return 0 }

// TestActiveSiteIDsInWindowFollowsThePageDailySurface (Phase 4 cut gates, §4A.14 "Gates 8–10
// closed"): the page_daily aggregator's site discovery read Postgres `events`, which receives nothing
// after the ingest cut, so after it the aggregator would find no site and stop writing page_daily. It
// is routed under CH_READ_PAGE_DAILY (this producer's own day-read surface): on, the ClickHouse arm's
// sites for the SAME window, filtered to `sites`; off, the Postgres probe as before; after the cut,
// off is refused. The arm here answers from the fixture's own Postgres rows (the same traffic) plus a
// site whose rows are only in ClickHouse and one `sites` no longer has; the arm's own SQL is
// TestEventSiteIDsCHHonoursTheWindow (internal/database).
//
// MUTATION CHECKS: activeSiteIDsInWindow calling the Postgres probe only (the post-cut site is
// missing); DiscoverSites not filtering to `sites` (the deleted site is returned); the window not
// passed through (the arm sees a zero window).
func TestActiveSiteIDsInWindowFollowsThePageDailySurface(t *testing.T) {
	c := dbtesting.OpenDB(t)
	fx := buildDiscoveryFixture(t, c)
	ctx := context.Background()
	postCut := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	gone := uuid.NewString()

	var sawFrom, sawTo time.Time
	database.SetEventSitesCHArm(func(_ context.Context, from, to time.Time) (map[string]bool, error) {
		sawFrom, sawTo = from, to
		out := oldDistinctSiteIDsInWindow(t, c, from, to)
		out[postCut], out[gone] = true, true
		return out, nil
	})
	t.Cleanup(func() { database.SetEventSitesCHArm(nil); database.SetCHReadModeResolver(nil) })

	oracle := oldDistinctSiteIDsInWindow(t, c, fx.start, fx.end)
	database.SetCHReadModeResolver(cutResolver{database.CHPageDailySurface: true})
	got, err := activeSiteIDsInWindow(ctx, c, fx.start, fx.end)
	if err != nil {
		t.Fatalf("on ClickHouse: %v", err)
	}
	if !sawFrom.Equal(fx.start) || !sawTo.Equal(fx.end) {
		t.Fatalf("the ClickHouse arm read [%s, %s); want the window [%s, %s)", sawFrom, sawTo, fx.start, fx.end)
	}
	set := map[string]bool{}
	for _, id := range got {
		set[id] = true
	}
	for _, id := range []string{fx.normal, fx.excludedAndConvicted, fx.softDeleted, fx.outsideWindow, fx.noEvents, fx.twoPartitions} {
		if set[id] != oracle[id] {
			t.Errorf("site %s: ClickHouse discovery %v, Postgres oracle %v on the same traffic", id, set[id], oracle[id])
		}
	}
	if !set[postCut] {
		t.Error("a site whose rows are only in ClickHouse was not discovered: page_daily would never be written for it")
	}
	if set[gone] {
		t.Error("a site no longer in `sites` was discovered")
	}

	database.SetCHReadModeResolver(cutResolver{})
	got, err = activeSiteIDsInWindow(ctx, c, fx.start, fx.end)
	if err != nil {
		t.Fatalf("on Postgres: %v", err)
	}
	assertSameSiteSet(t, "activeSiteIDsInWindow (surface off)", got, oracle, fx)

	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	if _, err := activeSiteIDsInWindow(ctx, c, fx.start, fx.end); !errors.Is(err, database.ErrPostgresEventsRetired) {
		t.Fatalf("after the cut with the surface off: %v; want the Postgres probe refused", err)
	}
}
