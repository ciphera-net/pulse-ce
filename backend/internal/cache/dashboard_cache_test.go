package cache

import "testing"

// * Every breakdown in a cached dashboard payload is truncated to `limit`, so two
// * requests differing only in limit are asking for different bodies. Before limit
// * was part of the key they collided: whichever request populated the entry first
// * decided the row count both callers got, for the life of the TTL, with a 200 and
// * no indication of truncation.
func TestBuildDashboardCacheKey_LimitScopesTheEntry(t *testing.T) {
	const (
		siteID   = "00000000-0000-0000-0000-000000000001"
		start    = "2026-01-01"
		end      = "2026-01-31"
		interval = "day"
	)

	t.Run("different limits never share a key", func(t *testing.T) {
		small := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
		large := buildDashboardCacheKey(siteID, start, end, interval, 1000, "")
		if small == large {
			t.Errorf("limit=10 and limit=1000 share cache key %q — the smaller response would be served to the larger request", small)
		}
	})

	t.Run("different limits never share a key when filtered", func(t *testing.T) {
		small := buildDashboardCacheKey(siteID, start, end, interval, 10, "abc123")
		large := buildDashboardCacheKey(siteID, start, end, interval, 1000, "abc123")
		if small == large {
			t.Errorf("filtered limit=10 and limit=1000 share cache key %q", small)
		}
	})

	t.Run("identical inputs are stable", func(t *testing.T) {
		a := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
		b := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
		if a != b {
			t.Errorf("key is not deterministic: %q vs %q", a, b)
		}
	})

	t.Run("filtered and unfiltered stay separate", func(t *testing.T) {
		unfiltered := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
		filtered := buildDashboardCacheKey(siteID, start, end, interval, 10, "abc123")
		if unfiltered == filtered {
			t.Errorf("filtered and unfiltered share cache key %q", unfiltered)
		}
	})

	// * Guards against a limit value bleeding into an adjacent key segment — e.g. a
	// * separator change making (interval "day", limit 1) collide with ("day1", limit 0).
	t.Run("adjacent segments cannot be confused", func(t *testing.T) {
		a := buildDashboardCacheKey(siteID, start, end, "day", 1, "")
		b := buildDashboardCacheKey(siteID, start, end, "day1", 0, "")
		if a == b {
			t.Errorf("segment ambiguity: %q collides across interval/limit boundary", a)
		}
	})

	t.Run("every input participates in the key", func(t *testing.T) {
		base := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
		variants := map[string]string{
			"siteID":   buildDashboardCacheKey("00000000-0000-0000-0000-000000000002", start, end, interval, 10, ""),
			"start":    buildDashboardCacheKey(siteID, "2026-02-01", end, interval, 10, ""),
			"end":      buildDashboardCacheKey(siteID, start, "2026-02-28", interval, 10, ""),
			"interval": buildDashboardCacheKey(siteID, start, end, "hour", 10, ""),
			"limit":    buildDashboardCacheKey(siteID, start, end, interval, 11, ""),
		}
		for field, key := range variants {
			if key == base {
				t.Errorf("changing %s did not change the cache key — that input is not scoping the entry", field)
			}
		}
	})
}
