package cache

import (
	"context"
	"testing"
	"time"
)

// TestClosedRangeEntryOutlivesTheOpenTTLs pins PULSE-232's closed-range TTL directly at the
// cache layer: an entry written with ttlClass=DashboardRangeClosed is still served after both
// the ordinary unfiltered TTL (DashboardCacheTTL, 60s) and the filtered TTL (filteredCacheTTL,
// 30s) have fully elapsed, and is gone once its own closedRangeCacheTTL (5 min) has. This
// applies identically whether or not the write carries a filter hash — a closed range's TTL
// does not depend on filtering.
//
// MUTATION CHECK: in SetDashboard, delete the `case DashboardRangeClosed` arm (falling through
// to the default DashboardCacheTTL/filteredCacheTTL split) — the first assertion below (still
// present after DashboardCacheTTL has elapsed) goes red for the unfiltered case, and the
// filtered case's "still present after filteredCacheTTL" assertion goes red too.
func TestClosedRangeEntryOutlivesTheOpenTTLs(t *testing.T) {
	const (
		siteID   = "site-closed"
		start    = "2026-10-01"
		end      = "2026-10-01"
		interval = "day:yesterday"
	)

	t.Run("unfiltered closed entry survives past DashboardCacheTTL", func(t *testing.T) {
		c, m := newTestDashboardCache(t)
		ctx := context.Background()

		c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{RealtimeVisitors: 3}, DashboardRangeClosed)

		// * Well past the ordinary 60s open TTL, still well inside the 5-minute closed TTL.
		m.FastForward(DashboardCacheTTL + 30*time.Second)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); !found {
			t.Fatal("a closed-range entry expired at the ordinary unfiltered TTL (60s) instead of closedRangeCacheTTL (5m)")
		}

		// * Past closedRangeCacheTTL entirely: gone.
		m.FastForward(closedRangeCacheTTL)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); found {
			t.Fatal("a closed-range entry was served past its own closedRangeCacheTTL")
		}
	})

	t.Run("filtered closed entry gets the SAME TTL as unfiltered, not filteredCacheTTL", func(t *testing.T) {
		c, m := newTestDashboardCache(t)
		ctx := context.Background()
		const filterHash = "abc123"

		c.SetDashboard(ctx, siteID, start, end, interval, 10, filterHash, &DashboardCachedData{RealtimeVisitors: 3}, DashboardRangeClosed)

		// * Well past the ordinary 30s filtered TTL.
		m.FastForward(filteredCacheTTL + 30*time.Second)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, filterHash); !found {
			t.Fatal("a filtered closed-range entry expired at the ordinary filtered TTL (30s) instead of closedRangeCacheTTL (5m)")
		}

		m.FastForward(closedRangeCacheTTL)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, filterHash); found {
			t.Fatal("a filtered closed-range entry was served past its own closedRangeCacheTTL")
		}
	})
}

// TestOpenRangeTTLsAreUnchangedByPULSE232 pins the negative space: DashboardRangeOpen (the
// default) still gets exactly the pre-PULSE-232 30s/60s split, and DashboardRangeLive still
// gets exactly LiveWindowCacheTTL — closedRangeCacheTTL must never leak into either.
func TestOpenRangeTTLsAreUnchangedByPULSE232(t *testing.T) {
	const (
		siteID   = "site-open"
		start    = "2026-10-03"
		end      = "2026-10-03"
		interval = "day:today"
	)

	t.Run("unfiltered open entry still expires at DashboardCacheTTL (60s)", func(t *testing.T) {
		c, m := newTestDashboardCache(t)
		ctx := context.Background()

		c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{}, DashboardRangeOpen)

		m.FastForward(DashboardCacheTTL - time.Second)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); !found {
			t.Fatal("an open entry was evicted before DashboardCacheTTL elapsed")
		}
		m.FastForward(2 * time.Second)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); found {
			t.Fatal("an open entry outlived DashboardCacheTTL — closedRangeCacheTTL must have leaked in")
		}
	})

	t.Run("filtered open entry still expires at filteredCacheTTL (30s)", func(t *testing.T) {
		c, m := newTestDashboardCache(t)
		ctx := context.Background()
		const filterHash = "xyz789"

		c.SetDashboard(ctx, siteID, start, end, interval, 10, filterHash, &DashboardCachedData{}, DashboardRangeOpen)

		m.FastForward(filteredCacheTTL - time.Second)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, filterHash); !found {
			t.Fatal("a filtered open entry was evicted before filteredCacheTTL elapsed")
		}
		m.FastForward(2 * time.Second)
		if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, filterHash); found {
			t.Fatal("a filtered open entry outlived filteredCacheTTL — closedRangeCacheTTL must have leaked in")
		}
	})
}

// TestClosedRangeCacheTTLIsAtMostFiveMinutes pins the hard cap PULSE-232 set: whatever the
// reasoning in closedRangeCacheTTL's own comment, the value itself may never regress past 5
// minutes — the bound this was written against (the Cerberus reconciliation sweep's 5-minute
// cadence, internal/cerberus/evaluator.go's sweepInt).
func TestClosedRangeCacheTTLIsAtMostFiveMinutes(t *testing.T) {
	if closedRangeCacheTTL > 5*time.Minute {
		t.Fatalf("closedRangeCacheTTL = %s, must be at most 5 minutes", closedRangeCacheTTL)
	}
}
