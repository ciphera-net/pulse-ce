package database

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/config"
)

// peakAcquires runs n goroutines that each take a slot from one of ctxs (in turn), hold it 5 ms and release it, and
// returns the most that were held at once.
func peakAcquires(t *testing.T, n int, ctxs ...context.Context) int32 {
	t.Helper()
	var inflight, peak atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		ctx := ctxs[i%len(ctxs)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := acquireFunnelQuerySlot(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			m := inflight.Add(1)
			for p := peak.Load(); m > p && !peak.CompareAndSwap(p, m); p = peak.Load() {
			}
			time.Sleep(5 * time.Millisecond)
			inflight.Add(-1)
			release()
		}()
	}
	wg.Wait()
	return peak.Load()
}

func TestFunnelQuerySlots_BoundTheRequest(t *testing.T) {
	ctx := withFunnelQuerySlots(context.Background(), "site-bound-the-request")
	// A nested call shares its caller's pool instead of opening a second one.
	if inner := withFunnelQuerySlots(ctx, "site-bound-the-request"); inner.Value(funnelSlotsKey{}) != ctx.Value(funnelSlotsKey{}) {
		t.Fatal("a nested call opened a second pool")
	}
	if p := peakAcquires(t, 32, ctx); p != funnelSiteQuerySlots {
		t.Fatalf("peak %d queries at once, want %d", p, funnelSiteQuerySlots)
	}
}

// PUL-93: two requests of one site (two contexts made separately, as two HTTP requests make them) share the site's
// slots; with a pool per request they ran 8 at once.
func TestFunnelQuerySlots_RequestsOfOneSiteShareItsSlots(t *testing.T) {
	a := withFunnelQuerySlots(context.Background(), "site-shared")
	b := withFunnelQuerySlots(context.Background(), "site-shared")
	if p := peakAcquires(t, 32, a, b); p != funnelSiteQuerySlots {
		t.Fatalf("peak %d queries at once across two requests of one site, want %d", p, funnelSiteQuerySlots)
	}
}

// PUL-93: a site whose slots are all held does not hold up another site.
func TestFunnelQuerySlots_OtherSitesAreNotBlocked(t *testing.T) {
	busy := withFunnelQuerySlots(context.Background(), "site-busy")
	var releases []func()
	for i := 0; i < funnelSiteQuerySlots; i++ {
		release, err := acquireFunnelQuerySlot(busy)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	defer func() {
		for _, r := range releases {
			r()
		}
	}()
	ctx, cancel := context.WithTimeout(withFunnelQuerySlots(context.Background(), "site-free"), 50*time.Millisecond)
	defer cancel()
	release, err := acquireFunnelQuerySlot(ctx)
	if err != nil {
		t.Fatalf("another site waited on a busy site's slots: %v", err)
	}
	release()
}

// Past maxFunnelSlotSites, pools nobody holds are dropped and a held one is kept (so a site never gets a second pool
// while its first is in use).
func TestFunnelQuerySlots_IdlePoolsAreDroppedHeldOnesKept(t *testing.T) {
	held := withFunnelQuerySlots(context.Background(), "site-held-through-eviction")
	release, err := acquireFunnelQuerySlot(held)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for i := 0; i <= maxFunnelSlotSites; i++ {
		funnelSiteSlots("site-idle-" + strconv.Itoa(i))
	}
	funnelSlotsMu.Lock()
	n := len(funnelSlotsBySite)
	funnelSlotsMu.Unlock()
	if n > maxFunnelSlotSites {
		t.Fatalf("%d site pools kept, want at most %d", n, maxFunnelSlotSites)
	}
	if funnelSiteSlots("site-held-through-eviction") != held.Value(funnelSlotsKey{}).(chan struct{}) {
		t.Fatal("a pool in use was dropped: its site got a second pool")
	}
}

func TestFunnelQuerySlots_NoPoolIsUnbounded(t *testing.T) {
	for i := 0; i < 100; i++ {
		if _, err := acquireFunnelQuerySlot(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFunnelQuerySlots_ACancelledWaitReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(withFunnelQuerySlots(context.Background(), "site-cancelled-wait"))
	for i := 0; i < funnelSiteQuerySlots; i++ {
		release, err := acquireFunnelQuerySlot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	cancel()
	if _, err := acquireFunnelQuerySlot(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestFunnelDataFloor(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	day := func(s string) time.Time { d, _ := time.ParseInLocation("2006-01-02", s, loc); return d }
	// 2026-08-06 00:30 in Brussels is 22:30 UTC the day before: the floor is the SITE-local day.
	first := time.Date(2026, 8, 5, 22, 30, 0, 0, time.UTC)
	calls := 0
	f := &funnelDataFloor{lookup: func(context.Context) (time.Time, bool, error) { calls++; return first, true, nil }}
	ctx := context.Background()
	if !f.beforeData(ctx, day("2026-08-05"), "s") {
		t.Fatal("the day before the first pageview is not before the data")
	}
	if f.beforeData(ctx, day("2026-08-06"), "s") {
		t.Fatal("the first pageview's own day reads as before the data")
	}
	if calls != 1 {
		t.Fatalf("lookups = %d, want 1", calls)
	}

	for name, lookup := range map[string]func(context.Context) (time.Time, bool, error){
		"no pageview":   func(context.Context) (time.Time, bool, error) { return time.Time{}, false, nil },
		"failed lookup": func(context.Context) (time.Time, bool, error) { return time.Time{}, false, errors.New("down") },
	} {
		u := &funnelDataFloor{lookup: lookup}
		if u.beforeData(ctx, day("2020-01-01"), "s") {
			t.Fatalf("%s: a day reads as before the data with no known floor", name)
		}
	}
}

// installFunnelsOnClickHouse routes the live funnel scans to the arms the test installs, as production does
// (CH_READ_FUNNELS on), so a routed read reaches its arm with no database.
func installFunnelsOnClickHouse(t *testing.T, arms *FunnelCHArms) {
	t.Helper()
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{CHFunnelsSurface: config.CHReadOn}})
	SetFunnelCHArms(arms)
	t.Cleanup(func() { SetFunnelCHArms(nil) })
}

// slotsHeld is how many of ctx's pool's slots are taken.
func slotsHeld(ctx context.Context) int {
	slots, _ := ctx.Value(funnelSlotsKey{}).(chan struct{})
	return len(slots)
}

// holdEverySlot takes every slot of siteID's pool and returns their release.
func holdEverySlot(t *testing.T, siteID string) func() {
	t.Helper()
	ctx := withFunnelQuerySlots(context.Background(), siteID)
	var releases []func()
	for i := 0; i < funnelSiteQuerySlots; i++ {
		release, err := acquireFunnelQuerySlot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	return func() {
		for _, r := range releases {
			r()
		}
	}
}

// The trends' raw path (a filtered or sub-day trend) and the breakdown take a slot of the site's pool like every other
// saved-funnel read: with the site's slots all held neither reaches ClickHouse before its context ends, and once a slot
// is free each runs holding one. Neither took a slot before, so a filtered funnel page ran them outside the site's bound.
//
// MUTATION CHECK: drop acquireFunnelQuerySlot from funnelTrendRowsRouted (or from funnelBreakdownRouted) and that read
// reaches its arm while every slot is held.
func TestFunnelQuerySlots_TrendRowsAndBreakdownTakeASlot(t *testing.T) {
	const site = "site-trends-and-breakdown-slots"
	var reached, heldInArm atomic.Int32
	installFunnelsOnClickHouse(t, &FunnelCHArms{
		Trends: func(ctx context.Context, _ string, _ []FunnelStep, _, _ time.Time, _ string, _ PageFilters) ([]FunnelTrendDay, error) {
			reached.Add(1)
			heldInArm.Store(int32(slotsHeld(ctx)))
			return nil, nil
		},
		Breakdown: func(ctx context.Context, _ string, _ []FunnelStep, _ int, _ string, _, _ time.Time, _ PageFilters) ([]FunnelBreakdownEntry, error) {
			reached.Add(1)
			heldInArm.Store(int32(slotsHeld(ctx)))
			return nil, nil
		},
	})
	c := &Client{}
	steps := []FunnelStep{{Value: "/", Type: "exact"}, {Value: "/pricing", Type: "exact"}}
	from := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 1).Add(-time.Microsecond)
	pf := PageFilters{Dimensions: []DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}}
	noPostgres := func(context.Context) ([]FunnelBreakdownEntry, error) {
		t.Error("the breakdown's Postgres leaf ran")
		return nil, nil
	}
	reads := []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"trend rows", func(ctx context.Context) error {
			_, err := c.funnelTrendRowsRouted(ctx, site, steps, from, to, pf)
			return err
		}},
		{"breakdown", func(ctx context.Context) error {
			_, err := funnelBreakdownRouted(ctx, site, steps, 2, "country", from, to, pf, noPostgres)
			return err
		}},
	}
	ctx := analytics.WithSurface(withFunnelQuerySlots(context.Background(), site), CHFunnelsSurface)

	release := holdEverySlot(t, site)
	for _, r := range reads {
		waitCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		err := r.run(waitCtx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s with every slot of the site held: err = %v, want it to wait for a slot until its context ends", r.name, err)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("%d read(s) reached ClickHouse while every slot of the site was held", n)
	}
	release()

	for _, r := range reads {
		heldInArm.Store(-1)
		if err := r.run(ctx); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		if got := heldInArm.Load(); got != 1 {
			t.Errorf("%s ran its ClickHouse query holding %d slot(s), want 1", r.name, got)
		}
	}
	if n := slotsHeld(ctx); n != 0 {
		t.Errorf("%d slot(s) still held after both reads returned", n)
	}
}

// The funnel-builder preview draws from the site's slots and runs on its caller's context, the request's: with
// every slot held it waits, and when its caller goes away (a closed connection cancels the request's context) the query
// it is running sees the cancellation and the preview returns.
//
// MUTATION CHECKS: drop withFunnelQuerySlots from PreviewFunnelStats and it reaches ClickHouse with every slot held; run
// its queries on a context of their own (context.Background()) and the cancellation never reaches the query.
func TestFunnelPreview_TakesTheSitesSlotsAndStopsWithItsRequest(t *testing.T) {
	const site = "site-preview-slots-and-cancel"
	started := make(chan struct{}, 1)
	var sawCancel atomic.Bool
	installFunnelsOnClickHouse(t, &FunnelCHArms{
		DayStats: func(ctx context.Context, _ string, _ []FunnelStep, _, _ time.Time, _ PageFilters) (*FunnelDayRollup, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			sawCancel.Store(true)
			return nil, ctx.Err()
		},
	})
	c := &Client{}
	steps := []FunnelStep{{Value: "/", Type: "exact"}, {Value: "/pricing", Type: "exact"}}
	from := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 1).Add(-time.Microsecond)

	release := holdEverySlot(t, site)
	waitCtx, cancel := context.WithTimeout(analytics.WithSurface(context.Background(), CHFunnelsSurface), 30*time.Millisecond)
	_, err := c.PreviewFunnelStats(waitCtx, site, steps, from, to)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a preview with every slot of the site held: err = %v, want it to wait for a slot until its context ends", err)
	}
	select {
	case <-started:
		t.Fatal("the preview reached ClickHouse while every slot of the site was held")
	default:
	}
	release()

	reqCtx, closeConn := context.WithCancel(analytics.WithSurface(context.Background(), CHFunnelsSurface))
	done := make(chan error, 1)
	go func() {
		_, err := c.PreviewFunnelStats(reqCtx, site, steps, from, to)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the preview never reached its ClickHouse query")
	}
	closeConn()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a preview whose request went away: err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the preview kept running after its request went away")
	}
	if !sawCancel.Load() {
		t.Error("the running query never saw its request go away")
	}
}
