package cache

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ttlHistogramSampleCount reports how many OBSERVATIONS the given class's histogram has
// recorded so far — the `_count` Prometheus itself exposes, read via the metric's own
// proto representation. testutil.CollectAndCount is the wrong tool here: called on a
// single (non-Vec) Histogram it counts METRIC FAMILIES, which is always 1 whether or not
// Observe was ever called, so it cannot see an Observe happen at all.
func ttlHistogramSampleCount(t *testing.T, class string) uint64 {
	t.Helper()
	h, ok := metrics.DashboardCacheTTLSeconds.WithLabelValues(class).(prometheus.Metric)
	if !ok {
		t.Fatalf("DashboardCacheTTLSeconds.WithLabelValues(%q) is not a prometheus.Metric", class)
	}
	var m dto.Metric
	if err := h.Write(&m); err != nil {
		t.Fatalf("write %q metric: %v", class, err)
	}
	return m.GetHistogram().GetSampleCount()
}

// TestResolveDashboardTTLLiveAndClosedIgnoreBuildDuration pins that PULSE-235 changed
// ONLY the open-range case: live keeps LiveWindowCacheTTL and closed keeps
// closedRangeCacheTTL, both regardless of how long the build that produced the entry
// took — a live window's freshness promise and a closed range's reconciliation-cadence
// bound have nothing to do with build cost.
//
// MUTATION CHECK: make the `case DashboardRangeLive`/`case DashboardRangeClosed` arms
// fall through to the open-range formula — this fails the moment buildDuration is
// anything other than exactly what would coincidentally reproduce the fixed value.
func TestResolveDashboardTTLLiveAndClosedIgnoreBuildDuration(t *testing.T) {
	for _, buildDuration := range []time.Duration{0, 100 * time.Millisecond, 40 * time.Second, 10 * time.Minute} {
		if got := ResolveDashboardTTL(DashboardRangeLive, buildDuration, DashboardCacheTTL); got != LiveWindowCacheTTL {
			t.Errorf("ResolveDashboardTTL(Live, %v, _) = %v, want %v", buildDuration, got, LiveWindowCacheTTL)
		}
		if got := ResolveDashboardTTL(DashboardRangeClosed, buildDuration, DashboardCacheTTL); got != closedRangeCacheTTL {
			t.Errorf("ResolveDashboardTTL(Closed, %v, _) = %v, want %v", buildDuration, got, closedRangeCacheTTL)
		}
	}
}

// TestResolveDashboardTTLOpenRangeIsCostProportional is the core PULSE-235 table: an
// open range's TTL is clamp(4×buildDuration, classMinimum, closedRangeCacheTTL).
//
// MUTATION CHECK: change the multiplier from 4 to 3 or 5 — the "15s build" and "38s
// build" rows (chosen so 4x lands clear of both clamp boundaries) go red.
func TestResolveDashboardTTLOpenRangeIsCostProportional(t *testing.T) {
	const classMinimum = DashboardCacheTTL // 60s, the unfiltered class

	cases := []struct {
		name          string
		buildDuration time.Duration
		want          time.Duration
	}{
		{"zero (unmeasured) clamps to classMinimum", 0, classMinimum},
		{"a fast site (0.1s) clamps to classMinimum, unchanged from pre-PULSE-235", 100 * time.Millisecond, classMinimum},
		{"just under the clamp boundary (14s×4=56s) still clamps to classMinimum", 14 * time.Second, classMinimum},
		{"clear of both clamps (15s×4=60s, at the boundary) still reports classMinimum", 15 * time.Second, classMinimum},
		{"clear of both clamps (20s×4=80s)", 20 * time.Second, 80 * time.Second},
		{"the busiest site at the 02-10 peak (38s×4=152s)", 38 * time.Second, 152 * time.Second},
		{"the per-key deadline itself (40s×4=160s)", 40 * time.Second, 160 * time.Second},
		{"just under the 300s ceiling (74s×4=296s)", 74 * time.Second, 296 * time.Second},
		{"past the ceiling (75s×4=300s, exactly the ceiling)", 75 * time.Second, 300 * time.Second},
		{"well past the ceiling (100s×4=400s) caps at 300s", 100 * time.Second, 300 * time.Second},
		{"a pathological build (1000s) still caps at 300s", 1000 * time.Second, 300 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveDashboardTTL(DashboardRangeOpen, tc.buildDuration, classMinimum); got != tc.want {
				t.Errorf("ResolveDashboardTTL(Open, %v, %v) = %v, want %v", tc.buildDuration, classMinimum, got, tc.want)
			}
		})
	}
}

// TestResolveDashboardTTLOpenRangeRespectsFilteredClassMinimum pins that the FLOOR is
// the caller's classMinimum, not a hard-coded 60s — a filtered entry's floor is
// filteredCacheTTL (30s), unchanged from pre-PULSE-235 for a fast build.
//
// MUTATION CHECK: hard-code DashboardCacheTTL as the floor inside ResolveDashboardTTL
// instead of using the classMinimum parameter — the filtered 0-build-duration case
// below would wrongly report 60s instead of 30s.
func TestResolveDashboardTTLOpenRangeRespectsFilteredClassMinimum(t *testing.T) {
	if got := ResolveDashboardTTL(DashboardRangeOpen, 0, filteredCacheTTL); got != filteredCacheTTL {
		t.Errorf("ResolveDashboardTTL(Open, 0, filteredCacheTTL) = %v, want %v", got, filteredCacheTTL)
	}
	// 10s × 4 = 40s, clear of the 30s floor and the 300s ceiling.
	if got := ResolveDashboardTTL(DashboardRangeOpen, 10*time.Second, filteredCacheTTL); got != 40*time.Second {
		t.Errorf("ResolveDashboardTTL(Open, 10s, filteredCacheTTL) = %v, want 40s", got)
	}
}

// TestResolveDashboardTTLNeverExceedsClosedRangeCacheTTL is the ceiling invariant,
// swept across a wide range of build durations rather than pinned at one value — an
// open range must never outlive closedRangeCacheTTL regardless of how the clamp is
// implemented.
//
// MUTATION CHECK: delete the `if ttl > closedRangeCacheTTL` clamp — every build
// duration at or above 75s (4×75=300) fails once past that point.
func TestResolveDashboardTTLNeverExceedsClosedRangeCacheTTL(t *testing.T) {
	for _, seconds := range []int{0, 1, 14, 15, 16, 38, 40, 74, 75, 76, 100, 500, 3600} {
		d := time.Duration(seconds) * time.Second
		if got := ResolveDashboardTTL(DashboardRangeOpen, d, DashboardCacheTTL); got > closedRangeCacheTTL {
			t.Errorf("ResolveDashboardTTL(Open, %v, _) = %v, exceeds the %v ceiling", d, got, closedRangeCacheTTL)
		}
	}
}

// TestResolveDashboardTTLNeverBelowClassMinimum is the floor invariant's mirror.
//
// MUTATION CHECK: delete the `if ttl < classMinimum` clamp — any build duration under
// 15s (4×15=60=classMinimum) would report LESS than classMinimum instead of exactly it.
func TestResolveDashboardTTLNeverBelowClassMinimum(t *testing.T) {
	for _, ms := range []int{0, 1, 100, 1000, 5000, 14999} {
		d := time.Duration(ms) * time.Millisecond
		if got := ResolveDashboardTTL(DashboardRangeOpen, d, DashboardCacheTTL); got < DashboardCacheTTL {
			t.Errorf("ResolveDashboardTTL(Open, %v, _) = %v, below the %v class minimum", d, got, DashboardCacheTTL)
		}
	}
}

// TestSetDashboardStoresCostProportionalTTL is the end-to-end pin at the cache layer
// (miniredis, no DB): an open-range entry written with a 38s BuildDuration survives
// past the ordinary 60s unfiltered TTL and is still there well into the cost-scaled
// window ResolveDashboardTTL computes for it (152s), and is gone once that has fully
// elapsed.
//
// MUTATION CHECK: have SetDashboard ignore data.BuildDuration (revert to the flat
// DashboardCacheTTL/filteredCacheTTL switch) — the first assertion (still present
// after 90s, well past the old 60s TTL) fails.
func TestSetDashboardStoresCostProportionalTTL(t *testing.T) {
	c, m := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-busy", "2026-10-03", "2026-10-03", "minute:today"

	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		BuildDuration: 38 * time.Second,
	}, DashboardRangeOpen)

	// Well past the ordinary 60s unfiltered TTL, comfortably inside the cost-scaled 152s one.
	m.FastForward(90 * time.Second)
	if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); !found {
		t.Fatal("a 38s-build open entry expired at the ordinary 60s TTL instead of its cost-proportional 152s")
	}

	// Past the cost-scaled TTL entirely: gone.
	m.FastForward(70 * time.Second) // 90 + 70 = 160s > 152s
	if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); found {
		t.Fatal("a 38s-build open entry was served past its cost-proportional 152s TTL")
	}
}

// TestSetDashboardRecordsTheTTLHistogram pins that every SetDashboard call observes
// pulse_dashboard_cache_ttl_seconds under the class it was given, with the VALUE
// ResolveDashboardTTL actually decided — so production can tell a long-TTL busy-site
// write from a floor-TTL small-site one.
//
// MUTATION CHECK: delete the metrics.DashboardCacheTTLSeconds.Observe call in
// SetDashboard — every count assertion below goes to 0.
func TestSetDashboardRecordsTheTTLHistogram(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()

	openBefore := ttlHistogramSampleCount(t, "open")
	liveBefore := ttlHistogramSampleCount(t, "live")
	closedBefore := ttlHistogramSampleCount(t, "closed")

	c.SetDashboard(ctx, "site-a", "2026-10-03", "2026-10-03", "hour", 10, "", &DashboardCachedData{}, DashboardRangeOpen)
	c.SetDashboard(ctx, "site-a", "2026-10-03T00:00", "2026-10-03T00:05", "minute:live5", 10, "", &DashboardCachedData{}, DashboardRangeLive)
	c.SetDashboard(ctx, "site-a", "2026-09-01", "2026-09-01", "hour", 10, "", &DashboardCachedData{}, DashboardRangeClosed)

	if got := ttlHistogramSampleCount(t, "open"); got != openBefore+1 {
		t.Errorf(`pulse_dashboard_cache_ttl_seconds{class="open"} sample count = %d, want %d`, got, openBefore+1)
	}
	if got := ttlHistogramSampleCount(t, "live"); got != liveBefore+1 {
		t.Errorf(`pulse_dashboard_cache_ttl_seconds{class="live"} sample count = %d, want %d`, got, liveBefore+1)
	}
	if got := ttlHistogramSampleCount(t, "closed"); got != closedBefore+1 {
		t.Errorf(`pulse_dashboard_cache_ttl_seconds{class="closed"} sample count = %d, want %d`, got, closedBefore+1)
	}
}

// TestDashboardBuildDurationRoundTrips pins DashboardBuildDuration's happy path: a
// value SetDashboard just wrote is read back exactly, and a missing key reports
// (0, false) rather than a zero duration that looks like a real (if tiny) measurement.
//
// MUTATION CHECK: have DashboardBuildDuration decode the WRONG json tag (e.g.
// "build_duration_ms" instead of "build_duration_ns") — the round trip below would
// silently report (0, false) for an entry that DOES carry a real BuildDuration.
func TestDashboardBuildDurationRoundTrips(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-a", "2026-10-03", "2026-10-03", "hour"

	t.Run("missing key", func(t *testing.T) {
		d, ok := c.DashboardBuildDuration(ctx, "no-such-site", start, end, interval, 10, "")
		if ok || d != 0 {
			t.Errorf("DashboardBuildDuration on a missing key = (%v, %v), want (0, false)", d, ok)
		}
	})

	t.Run("round trip", func(t *testing.T) {
		c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
			BuildDuration: 17500 * time.Millisecond,
		}, DashboardRangeOpen)

		d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, "")
		if !ok || d != 17500*time.Millisecond {
			t.Errorf("DashboardBuildDuration = (%v, %v), want (17.5s, true)", d, ok)
		}
	})
}

// TestDashboardBuildDurationIsBackwardCompatibleWithAPreDeployEntry pins the
// compatibility contract DashboardCachedData.BuildDuration's own comment documents: an
// entry written by code that never set BuildDuration (simulated here by writing the
// JSON payload directly, with no "build_duration_ns" key at all — exactly what a
// pre-PULSE-235 pod's SetDashboard would have produced) decodes to "not measured"
// (0, false), never an error and never a value that looks like a real zero-second
// measurement.
//
// MUTATION CHECK: add `dec.DisallowUnknownFields()`-equivalent strictness to
// DashboardBuildDuration's decode (there is none today — this test is what keeps it
// that way) — this would not actually break THIS test (the old entry has FEWER fields,
// not extra ones), but it pins the entry's own json.Unmarshal path as the one every
// future change to this method must keep working against an old payload shape.
func TestDashboardBuildDurationIsBackwardCompatibleWithAPreDeployEntry(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-legacy", "2026-10-03", "2026-10-03", "hour"

	key := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
	preDeployJSON := `{"stats":null,"cached_at":"2026-10-03T00:00:00Z","snapshot_at":"2026-10-03T00:00:00Z"}`
	if err := c.client.Set(ctx, key, preDeployJSON, time.Minute).Err(); err != nil {
		t.Fatalf("seed pre-deploy entry: %v", err)
	}

	d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, "")
	if ok || d != 0 {
		t.Errorf("DashboardBuildDuration on a pre-PULSE-235 entry = (%v, %v), want (0, false)", d, ok)
	}

	// The entry itself must still be readable as an ordinary GetDashboard hit — adding
	// the field must never make an old entry unreadable.
	if _, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, ""); !found {
		t.Fatal("GetDashboard could not read back a pre-PULSE-235 entry missing build_duration_ns")
	}
}
