package cache

import (
	"context"
	"testing"
	"time"
)

// TestLiveWindowEntryIsReusedWithinItsFreshnessWindowAndNotAcrossIt pins PULSE-223's
// live-window cache contract directly at the cache layer (no handler, no DB): an entry
// written with ttlClass=DashboardRangeLive is served again while it is still within
// LiveWindowCacheTTL of its own write (a poll's cache HIT, reusing the build rather than
// paying for a second one), and is NOT served once that window has fully elapsed (a poll's
// cache MISS, so the caller rebuilds instead of being handed data older than the freshness a
// live view promises).
//
// This is the companion to TestLiveWindowCacheKeyIsMinuteResolved (internal/api): that
// test pins the KEY's resolution against cache.LiveWindowCacheTTL; this one pins the
// TTL itself against the same constant, from the other side of the contract.
//
// MUTATION CHECK: in SetDashboard, change `case DashboardRangeLive: ttl = LiveWindowCacheTTL`
// to `ttl = DashboardCacheTTL` (60s) — the second assertion below goes red: an entry written
// 60s-TTL would still be present after only LiveWindowCacheTTL+1s of elapsed time, so a
// live poll would silently be served data older than the freshness it promises.
func TestLiveWindowEntryIsReusedWithinItsFreshnessWindowAndNotAcrossIt(t *testing.T) {
	c, m := newTestDashboardCache(t)
	ctx := context.Background()

	const (
		siteID   = "site-live"
		start    = "2026-09-22T12:00:00"
		end      = "2026-09-22T12:05:00"
		interval = "minute:live5"
	)

	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{RealtimeVisitors: 7}, DashboardRangeLive)

	// * Just before LiveWindowCacheTTL elapses: still reused — a poll inside the
	// * freshness window must get the SAME build, not pay for a second one.
	m.FastForward(LiveWindowCacheTTL - time.Second)
	got, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, "")
	if !found {
		t.Fatal("a live entry was evicted before its own freshness window (LiveWindowCacheTTL) elapsed")
	}
	if got.RealtimeVisitors != 7 {
		t.Fatalf("got a different payload than was set: %+v", got)
	}

	// * Once LiveWindowCacheTTL has fully elapsed (total elapsed now LiveWindowCacheTTL+1s):
	// * no longer reused. A live view must never be handed data older than the freshness
	// * it promises — the caller rebuilds instead.
	m.FastForward(2 * time.Second)
	if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); found {
		t.Fatal("a live entry was served past its own freshness window (LiveWindowCacheTTL) — stale data with no indication")
	}
}
