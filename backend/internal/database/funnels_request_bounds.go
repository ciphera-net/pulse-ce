package database

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Two bounds on one saved-funnel request (GetFunnelStats, GetAllFunnelStats, GetFunnelTrends), measured on production
// 17-11-2026 (an internal note): a 12-month view of one site ran
// ~1,360 live funnel day-queries in 20 s, and dashboard reads on the same ClickHouse user were refused (code 202).
//
//  1. Query slots. GetAllFunnelStats ran 4 funnels at once and each funnel 4 days at once: 16 concurrent queries, the
//     whole max_concurrent_queries_for_user of the dashboard's ClickHouse user, held by one request. Every ClickHouse
//     call on the saved-funnel path takes a slot from ONE pool per request, so the request holds funnelRequestQuerySlots
//     at most, however many funnels and days it covers.
//  2. The data floor. A closed day funnel_daily has not confirmed is computed live, one query per day. Days before the
//     site's first counted pageview have nothing to count, and were still queried one by one (the 116 days of that
//     view all came before the site's first event). They now read as zero with no query.
//
// PUL-93 (23-11-2026, an internal note): the slots belong to the SITE,
// not to one request. A funnel page sends several requests at once (the list's stats for two ranges, a funnel's stats,
// its trends), and a new funnel has no stored days, so each request computed its whole range live: with 4 slots per
// request, a few views of two new funnels on one site held the dashboard user's whole cap and 94 reads were refused, 9
// other sites' among them. Now every saved-funnel request of a site, and the funnel-builder preview, draws from that
// site's one pool in this process: one site runs funnelSiteQuerySlots funnel queries at once per pod, however many
// views, requests, funnels and days are in flight, and the pool's other slots stay free for every other site.
// ⚠️ A slot is only ever held around ONE read (funnelDayStatsRouted, funnelStatsOptimizedRouted, the two
// funnel_daily reads, exitPagesForStepRouted, funnelTrendRowsRouted, funnelBreakdownRouted), never while waiting for
// another, so requests sharing a pool cannot deadlock. Keep it that way: a call that holds a slot and then asks for a
// second one can wait forever once the site's other requests hold the rest. (The trends' raw path and the breakdown
// took no slot until 30-11-2026, so a filtered funnel page ran them outside the site's bound.)

// funnelSiteQuerySlots is how many ClickHouse queries the saved-funnel path runs at once for one site in this process:
// the old per-funnel day fan-out (funnelDayFanoutLimit), shared by every request of the site.
const funnelSiteQuerySlots = funnelDayFanoutLimit

// maxFunnelSlotSites bounds how many site pools are kept. Past it, the pools no request is using are dropped (an idle
// pool holds nothing, so a later request simply makes a fresh one).
const maxFunnelSlotSites = 1000

var (
	funnelSlotsMu     sync.Mutex
	funnelSlotsBySite = map[string]chan struct{}{}
)

// funnelSiteSlots returns this process's query-slot pool for siteID, making it on first use.
func funnelSiteSlots(siteID string) chan struct{} {
	funnelSlotsMu.Lock()
	defer funnelSlotsMu.Unlock()
	if slots, ok := funnelSlotsBySite[siteID]; ok {
		return slots
	}
	if len(funnelSlotsBySite) >= maxFunnelSlotSites {
		for id, slots := range funnelSlotsBySite {
			if len(slots) == 0 {
				delete(funnelSlotsBySite, id)
			}
		}
	}
	slots := make(chan struct{}, funnelSiteQuerySlots)
	funnelSlotsBySite[siteID] = slots
	return slots
}

type funnelSlotsKey struct{}

// withFunnelQuerySlots gives ctx siteID's query-slot pool, unless it already carries one (a nested call shares its
// caller's pool).
func withFunnelQuerySlots(ctx context.Context, siteID string) context.Context {
	if _, ok := ctx.Value(funnelSlotsKey{}).(chan struct{}); ok {
		return ctx
	}
	return context.WithValue(ctx, funnelSlotsKey{}, funnelSiteSlots(siteID))
}

// acquireFunnelQuerySlot waits for a slot of ctx's pool and returns its release. Without a pool (a caller outside the
// saved-funnel path and the preview) it returns at once, unbounded as before.
func acquireFunnelQuerySlot(ctx context.Context) (release func(), err error) {
	slots, ok := ctx.Value(funnelSlotsKey{}).(chan struct{})
	if !ok {
		return func() {}, nil
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// funnelDataFloor is the first site-local day holding a counted pageview, looked up at most once per request and only
// when a closed day needs a live query.
type funnelDataFloor struct {
	once   sync.Once
	first  time.Time // the first counted pageview
	known  bool      // first is set: the lookup succeeded and found one
	lookup func(ctx context.Context) (time.Time, bool, error)
}

type funnelFloorKey struct{}

func (c *Client) newFunnelDataFloor(siteID string) *funnelDataFloor {
	return &funnelDataFloor{lookup: func(ctx context.Context) (time.Time, bool, error) {
		first, err := c.firstCountedPageview(ctx, siteID)
		if err != nil || !first.Valid {
			return time.Time{}, false, err
		}
		return first.Time, true, nil
	}}
}

// withFunnelDataFloor gives ctx one shared floor for siteID, unless it already carries one.
func (c *Client) withFunnelDataFloor(ctx context.Context, siteID string) context.Context {
	if _, ok := ctx.Value(funnelFloorKey{}).(*funnelDataFloor); ok {
		return ctx
	}
	return context.WithValue(ctx, funnelFloorKey{}, c.newFunnelDataFloor(siteID))
}

// funnelFloorFrom is ctx's floor, or a fresh one for this call.
func (c *Client) funnelFloorFrom(ctx context.Context, siteID string) *funnelDataFloor {
	if f, ok := ctx.Value(funnelFloorKey{}).(*funnelDataFloor); ok {
		return f
	}
	return c.newFunnelDataFloor(siteID)
}

// beforeData reports whether the site-local day starting at dayStart ends before the site's first counted pageview's
// day, so it holds nothing a funnel can count. False whenever the floor is unknown: a site with no counted pageview, or a
// lookup that failed (logged), keeps the live query, as before.
//
// ⚠️ The floor is the first counted PAGEVIEW, the same floor the funnels data window reports (GetSiteDataWindows). A
// funnel step on a custom event sent on a day before the site's first pageview would read as zero; the tracker sends a
// pageview first, so no such day exists in practice.
func (f *funnelDataFloor) beforeData(ctx context.Context, dayStart time.Time, siteID string) bool {
	f.once.Do(func() {
		first, ok, err := f.lookup(ctx)
		if err != nil {
			slog.Warn("funnel data floor lookup failed; days before the data are queried live", "error", err, "siteID", siteID)
			return
		}
		f.first, f.known = first, ok
	})
	if !f.known {
		return false
	}
	l := f.first.In(dayStart.Location())
	firstDay := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, dayStart.Location())
	return dayStart.Before(firstDay)
}
