package database_test

// The saved-funnel path's two bounds (funnels_request_bounds.go), through the real GetAllFunnelStats, GetFunnelTrends
// and PreviewFunnelStats: days before the site's first counted pageview issue no ClickHouse query, and a site never runs
// more than 4 ClickHouse queries at once, however many requests, funnels and days are in flight (the slots are the
// site's since PUL-93, not one request's). DB-backed (TEST_DATABASE_URL: rollup_state
// and the funnel rows); the ClickHouse arms are fakes that count calls and measure concurrency. Selected in CI by
// ci/selectors/test/integration/internal/database/funnel-request-bounds.txt.

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// boundsResolver routes the saved-funnel surfaces and the data window on, every other surface off.
type boundsResolver struct{}

func (boundsResolver) ModeFor(surface string) config.CHReadMode {
	switch surface {
	case database.CHFunnelsSurface, database.CHFunnelRollupSurface, database.CHDataWindowSurface:
		return config.CHReadOn
	}
	return config.CHReadOff
}
func (boundsResolver) Available() bool       { return true }
func (boundsResolver) ShadowSample() float64 { return 0 }

type dayArm struct {
	mu        sync.Mutex
	starts    []time.Time
	inflight  atomic.Int32
	maxFlight atomic.Int32
}

func (a *dayArm) dayStats(_ context.Context, _ string, steps []database.FunnelStep, dayStart, _ time.Time, _ database.PageFilters) (*database.FunnelDayRollup, error) {
	n := a.inflight.Add(1)
	for {
		m := a.maxFlight.Load()
		if n <= m || a.maxFlight.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(15 * time.Millisecond) // long enough for every goroutine the request allows to be in flight together
	a.inflight.Add(-1)
	a.mu.Lock()
	a.starts = append(a.starts, dayStart)
	a.mu.Unlock()
	return &database.FunnelDayRollup{
		Reached:        make([]int, len(steps)),
		FromPrevTimes:  make([][]float64, len(steps)),
		FromEntryTimes: make([][]float64, len(steps)),
	}, nil
}

type boundsFixture struct {
	db        *database.Client
	siteID    string
	arm       *dayArm
	floorHits atomic.Int32
	from, to  time.Time
	floorDay  time.Time
}

// setupBounds: a site with three saved funnels, no confirmed funnel_daily day, a first counted pageview 10 days ago
// (or a failing lookup), and a 40-day whole-day range ending yesterday.
func setupBounds(t *testing.T, floorErr error) *boundsFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	site := dbtesting.SeedSite(t, db, org)

	dbtesting.UseMemFunnelDaily(t)
	database.SetCHReadModeResolver(boundsResolver{})
	f := &boundsFixture{db: db, siteID: site.ID, arm: &dayArm{}}
	database.SetFunnelCHArms(&database.FunnelCHArms{DayStats: f.arm.dayStats})

	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	f.floorDay = today.AddDate(0, 0, -10)
	first := f.floorDay.Add(15 * time.Hour)
	database.SetFirstPageviewCHArm(func(context.Context, string) (sql.NullTime, error) {
		f.floorHits.Add(1)
		if floorErr != nil {
			return sql.NullTime{}, floorErr
		}
		return sql.NullTime{Time: first, Valid: true}, nil
	})
	t.Cleanup(func() {
		database.SetFunnelCHArms(nil)
		database.SetFirstPageviewCHArm(nil)
	})

	steps := []database.FunnelStep{
		{Order: 1, Name: "Home", Value: "/", Type: "exact"},
		{Order: 2, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	for _, name := range []string{"A", "B", "C"} {
		if _, err := db.CreateFunnel(context.Background(), site.ID, name, "", steps); err != nil {
			t.Fatalf("CreateFunnel %s: %v", name, err)
		}
	}
	f.from = today.AddDate(0, 0, -40)
	f.to = today.Add(-time.Microsecond)
	return f
}

func funnelsCtx() context.Context {
	return analytics.WithSurface(context.Background(), database.CHFunnelsSurface)
}

func TestFunnelRequestBounds_DaysBeforeTheDataAreNotQueried(t *testing.T) {
	f := setupBounds(t, nil)

	stats, err := f.db.GetAllFunnelStats(funnelsCtx(), f.siteID, f.from, f.to, database.PageFilters{})
	if err != nil {
		t.Fatalf("GetAllFunnelStats: %v", err)
	}
	if len(stats) != 3 {
		t.Fatalf("stats for %d funnels, want 3", len(stats))
	}
	for _, s := range f.arm.starts {
		if s.Before(f.floorDay) {
			t.Fatalf("queried %s, before the first counted pageview's day %s", s.Format("2006-01-02"), f.floorDay.Format("2006-01-02"))
		}
	}
	// 10 days (the floor day through yesterday) x 3 funnels; the 30 days before the floor cost nothing.
	if got := len(f.arm.starts); got != 30 {
		t.Fatalf("%d day queries, want 30 (10 days x 3 funnels)", got)
	}
	if got := f.floorHits.Load(); got != 1 {
		t.Fatalf("first-pageview lookups = %d, want 1 per request", got)
	}
	if got := f.arm.maxFlight.Load(); got > 4 {
		t.Fatalf("%d ClickHouse queries at once, want at most 4", got)
	}
}

func TestFunnelRequestBounds_AFailedFloorLookupQueriesEveryDay(t *testing.T) {
	f := setupBounds(t, errors.New("clickhouse unavailable"))

	if _, err := f.db.GetAllFunnelStats(funnelsCtx(), f.siteID, f.from, f.to, database.PageFilters{}); err != nil {
		t.Fatalf("GetAllFunnelStats: %v", err)
	}
	if got := len(f.arm.starts); got != 120 {
		t.Fatalf("%d day queries, want 120 (40 days x 3 funnels, the floor unknown)", got)
	}
	if got := f.arm.maxFlight.Load(); got > 4 {
		t.Fatalf("%d ClickHouse queries at once, want at most 4", got)
	}
}

func TestFunnelRequestBounds_TrendsSkipTheDaysBeforeTheData(t *testing.T) {
	f := setupBounds(t, nil)
	funnels, err := f.db.GetFunnelsBySiteID(context.Background(), f.siteID)
	if err != nil || len(funnels) == 0 {
		t.Fatalf("GetFunnelsBySiteID: %v (%d)", err, len(funnels))
	}

	trends, err := f.db.GetFunnelTrends(funnelsCtx(), funnels[0].ID, f.siteID, f.from, f.to, "day", database.PageFilters{})
	if err != nil {
		t.Fatalf("GetFunnelTrends: %v", err)
	}
	if trends == nil {
		t.Fatal("no trends")
	}
	for _, s := range f.arm.starts {
		if s.Before(f.floorDay) {
			t.Fatalf("trend queried %s, before the floor %s", s.Format("2006-01-02"), f.floorDay.Format("2006-01-02"))
		}
	}
	if got := len(f.arm.starts); got != 10 {
		t.Fatalf("%d trend day queries, want 10", got)
	}
}

// PUL-93: every saved-funnel request of one site and the funnel-builder preview draw from the site's ONE pool, so the
// requests a funnel page sends together (the list's stats for two ranges, a funnel's stats, its trends) and a preview
// still run at most 4 ClickHouse queries at once for the site. With a pool per request (and an unpooled preview) the
// six requests below ran up to 24 at once.
func TestFunnelRequestBounds_ConcurrentRequestsShareTheSitesSlots(t *testing.T) {
	f := setupBounds(t, errors.New("clickhouse unavailable")) // the floor unknown: every day of every request is live
	funnels, err := f.db.GetFunnelsBySiteID(context.Background(), f.siteID)
	if err != nil || len(funnels) == 0 {
		t.Fatalf("GetFunnelsBySiteID: %v (%d)", err, len(funnels))
	}
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	run := func(fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(); err != nil {
				errs <- err
			}
		}()
	}
	for i := 0; i < 3; i++ {
		run(func() error {
			_, err := f.db.GetAllFunnelStats(funnelsCtx(), f.siteID, f.from, f.to, database.PageFilters{})
			return err
		})
	}
	run(func() error {
		_, err := f.db.GetFunnelTrends(funnelsCtx(), funnels[0].ID, f.siteID, f.from, f.to, "day", database.PageFilters{})
		return err
	})
	for i := 0; i < 2; i++ {
		run(func() error {
			_, err := f.db.PreviewFunnelStats(funnelsCtx(), f.siteID, funnels[0].Steps, f.from, f.to)
			return err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := len(f.arm.starts); got < 120 {
		t.Fatalf("%d day queries, want the requests computed live (at least one request's 120)", got)
	}
	if got := f.arm.maxFlight.Load(); got > 4 {
		t.Fatalf("%d ClickHouse queries at once across one site's requests and previews, want at most 4", got)
	}
}
