package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-225: a site with ANY dashboard viewer — live or Today — gets its Today key
// registered for warming, so a switch from live to Today is a cache hit instead of the
// cold 21-query build that took 13-40 s at the 02-10 peak (the warmer's
// !isLive-gated touch meant a viewer who stayed on realtime all day never had one).
//
// These tests are scoped to the NEW behaviour. TestDashboardWarmerRegistryTouchFollowsHandlerRules
// (dashboard_warmer_test.go) still owns the full matrix of which request shapes touch
// the registry at all.

// safeAfternoonTimezone returns an Etc/GMT zone name (fixed offset, no DST — never
// flaky around a DST transition) whose local wall-clock reads `targetHour:MM:SS` at
// the instant `now`, where MM:SS are now's own UTC minute and second. Etc/GMT zones
// exist for every integer offset from UTC-12 ("Etc/GMT+12") to UTC+14 ("Etc/GMT-14")
// — note the INVERTED sign IANA uses for this family — a span of 27 distinct hourly
// offsets, which always covers all 24 hour-of-day residues, so a solution always
// exists for any `now` and any `targetHour`.
//
// Used to make a test's expected todayDashboardInterval answer independent of
// whatever instant the test happens to run at, without needing to fake time.Now()
// inside production code: pick targetHour=14 (a settled local afternoon) and the
// "hour" answer is guaranteed, with margin on both sides, every run.
func safeAfternoonTimezone(now time.Time, targetHour int) string {
	h0 := now.UTC().Hour()
	for offset := -12; offset <= 14; offset++ {
		if ((h0+offset)%24+24)%24 == targetHour {
			if offset == 0 {
				return "UTC"
			}
			if offset > 0 {
				return fmt.Sprintf("Etc/GMT-%d", offset)
			}
			return fmt.Sprintf("Etc/GMT+%d", -offset)
		}
	}
	// Unreachable: 27 consecutive offsets always cover all 24 hour residues.
	return "UTC"
}

// ─── todayDashboardInterval: the pure decision, pinned at controlled instants ──────

// TestTodayDashboardIntervalMatchesFrontendYoungDayBoundary pins the exact boundary
// pulse-frontend's isYoungSingleDay uses (app/sites/[id]/page.tsx, origin/main
// b825f86b): under 3 hours since the site's own local midnight asks for minute
// buckets, at or past 3 hours asks for hour buckets. A live viewer's touch has no
// request of its own to read this off, so this is the server-side copy of that same
// decision (see the function's doc comment for why it must be re-derived, not cached).
//
// MUTATION CHECK: change the comparison from `< 3*60` to `<= 3*60` (or drop the `*60`,
// comparing hours to minutes) and the "exactly at 03:00:00" and "02:59:59" sub-cases
// swap answers.
func TestTodayDashboardIntervalMatchesFrontendYoungDayBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   string
		want string
	}{
		{"local midnight", "2026-10-02T00:00:00Z", "minute"},
		{"one second before the 3h boundary", "2026-10-02T02:59:59Z", "minute"},
		{"exactly at the 3h boundary", "2026-10-02T03:00:00Z", "hour"},
		{"one second after the 3h boundary", "2026-10-02T03:00:01Z", "hour"},
		{"mid-afternoon", "2026-10-02T14:32:00Z", "hour"},
		{"just before local midnight", "2026-10-02T23:59:59Z", "hour"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := mustTime(t, tc.at)
			if got := todayDashboardInterval("UTC", now); got != tc.want {
				t.Errorf("todayDashboardInterval(UTC, %s) = %q, want %q", tc.at, got, tc.want)
			}
		})
	}
}

// TestTodayDashboardIntervalUsesTheSitesOwnTimezone pins that the decision is made in
// the SITE's local time, not the server's or UTC's — a site on the far side of the
// world from UTC must see its OWN clock, not the server's.
//
// MUTATION CHECK: hard-code `time.UTC` instead of loading `timezone` — at this fixed
// instant UTC reads "hour" (03:30, past the boundary) while Etc/GMT+2 (UTC-2) reads
// 01:30, under it, so a hard-coded UTC would answer "hour" for both and this fails.
func TestTodayDashboardIntervalUsesTheSitesOwnTimezone(t *testing.T) {
	now := mustTime(t, "2026-10-02T03:30:00Z")
	if got := todayDashboardInterval("UTC", now); got != "hour" {
		t.Fatalf("setup: UTC at 03:30 should be %q, got %q", "hour", got)
	}
	// Etc/GMT+2 is UTC-2 (IANA's Etc/GMT sign is inverted): 03:30 UTC reads 01:30
	// local there — under the 3h mark.
	if got := todayDashboardInterval("Etc/GMT+2", now); got != "minute" {
		t.Errorf("todayDashboardInterval(Etc/GMT+2, 03:30 UTC) = %q, want %q (01:30 local, under 3h since midnight)", got, "minute")
	}
}

// TestTodayDashboardIntervalFallsBackToUTCOnABadTimezone mirrors ResolvePeriod's own
// fallback (period.go) so a site with an unresolvable timezone string degrades the
// same way the rest of the date-range machinery already does, rather than panicking.
func TestTodayDashboardIntervalFallsBackToUTCOnABadTimezone(t *testing.T) {
	now := mustTime(t, "2026-10-02T14:00:00Z")
	if got := todayDashboardInterval("Not/A/Real/Zone", now); got != "hour" {
		t.Errorf("todayDashboardInterval with a bad zone = %q, want the UTC answer %q", got, "hour")
	}
}

// ─── End-to-end: a live viewer's touch warms the key a real Today switch reads ─────

// TestLiveRequestTouchesTodayWithTheComputedInterval drives the REAL handler with an
// unfiltered live window and pins that the registry entry it leaves is keyed on
// todayDashboardInterval, NOT on the live request's OWN interval ("minute", forced by
// dashboardCacheKeyParts' isLive branch for the live request's rolling window).
//
// The site's timezone is forced to a settled local afternoon (safeAfternoonTimezone)
// so the expected Today answer is deterministically "hour" regardless of when this
// test runs in UTC — a mutant that registered the live request's own interval=minute
// would otherwise pass by coincidence whenever the test happened to run before 03:00
// site-local.
//
// MUTATION CHECK: register the live case with the request's own (already-parsed)
// `interval` variable instead of calling todayDashboardInterval — this test fails
// because the mutant registers "minute" while the forced-afternoon answer is "hour".
func TestLiveRequestTouchesTodayWithTheComputedInterval(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, _, _ := newWarmerDeps(t)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	tz := safeAfternoonTimezone(time.Now(), 14)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = $1 WHERE id = $2`, tz, site.ID); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	want := todayDashboardInterval(tz, time.Now())
	if want != "hour" {
		t.Fatalf("setup: forced afternoon timezone %s should read interval=hour, got %q", tz, want)
	}

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?minutes=5&interval=minute&limit=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("live request failed: %d %s", w.Code, w.Body.String())
	}

	keys, err := dashboardCache.ListTodayDashboards(context.Background(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("registry has %d keys, want exactly 1: %+v", len(keys), keys)
	}

	if keys[0].SiteID != site.ID || keys[0].Interval != want || keys[0].Limit != 10 {
		t.Errorf("registry entry = %+v, want {SiteID:%s Interval:%s Limit:10}", keys[0], site.ID, want)
	}
}

// TestLiveViewerWarmedKeyIsHitByARealTodaySwitch is the full loop: a live viewer's
// touch leads the warmer to build the exact entry a subsequent real "switch to Today"
// request reads — proven by that second request serving from cache (CachedAt
// unchanged) rather than rebuilding, and by the cache_type="dashboard_today" hit
// counter moving instead of the miss counter.
//
// MUTATION CHECK: in GetDashboardHandler, derive the live case's registered interval
// from the request's own `interval` variable instead of
// todayDashboardInterval(site.Timezone, time.Now()) — the forced-afternoon timezone
// makes the real Today answer "hour" while the live request's own interval is always
// "minute", so the mutant warms a DIFFERENT key than the Today switch reads: the
// switch rebuilds (CachedAt changes) and the miss counter moves instead of the hit
// counter.
func TestLiveViewerWarmedKeyIsHitByARealTodaySwitch(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	tz := safeAfternoonTimezone(time.Now(), 14)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = $1 WHERE id = $2`, tz, site.ID); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	wantInterval := todayDashboardInterval(tz, time.Now())
	if wantInterval != "hour" {
		t.Fatalf("setup: forced afternoon timezone %s should read interval=hour, got %q", tz, wantInterval)
	}

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))

	// 1. A viewer opens realtime mode. Nobody has requested Today for this site yet.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?minutes=5&interval=minute&limit=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("live request failed: %d %s", w.Code, w.Body.String())
	}

	keys, err := dashboardCache.ListTodayDashboards(context.Background(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}
	if len(keys) != 1 || keys[0].Interval != wantInterval {
		t.Fatalf("registry = %+v, want exactly one key with interval=%s", keys, wantInterval)
	}

	// 2. The warmer's tick runs (as it does every 10s in production) and builds the
	// entry the registry now names — off the request path entirely.
	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	warmer.warmOne(context.Background(), keys[0])

	startF, endF, cacheInterval := resolveTodayKeyParts(t, tz, wantInterval)
	warmed, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !found {
		t.Fatal("the warmer did not build the entry the live touch registered")
	}

	hitsBefore := testutil.ToFloat64(metrics.CacheHits.WithLabelValues("dashboard_today"))
	missesBefore := testutil.ToFloat64(metrics.CacheMisses.WithLabelValues("dashboard_today"))

	// 3. The SAME viewer clicks back to Today. pulse-frontend sends exactly this shape
	// at this moment: period=today, the interval todayDashboardInterval also just
	// computed, and the hardcoded limit=10 (lib/swr/dashboard.ts's fetchers.dashboard).
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval="+wantInterval+"&limit=10", nil))
	if w2.Code != http.StatusOK {
		t.Fatalf("today switch request failed: %d %s", w2.Code, w2.Body.String())
	}

	afterSwitch, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !found {
		t.Fatal("no cache entry after the today switch")
	}
	if !afterSwitch.CachedAt.Equal(warmed.CachedAt) {
		t.Errorf("the today switch REBUILT the dashboard (CachedAt %v -> %v) instead of hitting the warmed entry — the live touch registered a key the switch does not read",
			warmed.CachedAt, afterSwitch.CachedAt)
	}

	hitsAfter := testutil.ToFloat64(metrics.CacheHits.WithLabelValues("dashboard_today"))
	missesAfter := testutil.ToFloat64(metrics.CacheMisses.WithLabelValues("dashboard_today"))
	if hitsAfter-hitsBefore != 1 {
		t.Errorf("dashboard_today cache hits moved by %v, want 1", hitsAfter-hitsBefore)
	}
	if missesAfter != missesBefore {
		t.Errorf("dashboard_today cache misses moved by %v, want 0", missesAfter-missesBefore)
	}
}

// TestLiveTouchesDoNotRewarmWithinTheFreshnessWindow pins the cost bound end to end: a
// viewer polling the live view repeatedly (its own 15s SWR refresh in production)
// keeps re-touching the SAME registry key, but the warmer still only rebuilds it once
// per TTL cycle — the touch is idempotent registration, never a rebuild trigger on its
// own. This is the general warmer freshness rule (TestDashboardWarmerRefreshWhenStale
// already pins it against a hand-built key); this test pins that LIVE-sourced touches
// compose with it rather than bypassing it.
//
// MUTATION CHECK: have the live case call TouchTodayDashboard AND immediately force a
// rebuild (skip the TTL check) instead of just registering — the "ok" build count
// would be 3 (one per GET+runPass round) instead of 1.
//
// 🔴 PULSE-235 round 2: runPass now only DISPATCHES a due build and returns immediately
// (finding 3 — see dashboard_warmer.go's own comment); the "ok" counter advances once the
// dispatched goroutine's build actually finishes, which is no longer synchronous with
// runPass's own return. waitForWarmerOkDelta polls for it instead of reading the counter
// the instant runPass returns.
func TestLiveTouchesDoNotRewarmWithinTheFreshnessWindow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, lock, m := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))

	liveGet := func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?minutes=5&interval=minute&limit=10", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("live request failed: %d %s", w.Code, w.Body.String())
		}
	}

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	ok := func() float64 { return testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("ok")) }

	// Round 1: viewer opens live, warmer's next tick dispatches a build of the (missing) entry.
	liveGet()
	before := ok()
	warmer.runPass(context.Background())
	if built := waitForWarmerOkDelta(t, ok, before, 1, 2*time.Second); built != 1 {
		t.Fatalf("first pass built %v entries, want 1", built)
	}

	// Round 2 and 3: the viewer's periodic refresh keeps re-touching the registry
	// (exactly what a 15s SWR poll does in production) and the warmer ticks again —
	// the entry is still well inside its 60s TTL (>35s fresh threshold), so neither
	// re-touch nor re-tick may rebuild it.
	beforeRepeat := ok()
	for i := 0; i < 2; i++ {
		liveGet()
		warmer.runPass(context.Background())
	}
	if built := ok() - beforeRepeat; built != 0 {
		t.Fatalf("repeated live touches within the TTL caused %v rebuilds, want 0 (not continuous)", built)
	}

	// Age past the 35s freshness threshold: the NEXT tick rebuilds exactly once,
	// however many touches landed while it was aging.
	m.FastForward(36 * time.Second)
	liveGet()
	liveGet()
	beforeStale := ok()
	warmer.runPass(context.Background())
	if built := waitForWarmerOkDelta(t, ok, beforeStale, 1, 2*time.Second); built != 1 {
		t.Fatalf("the stale pass built %v entries, want exactly 1", built)
	}
}

// waitForWarmerOkDelta polls ok() until it has advanced by at least want since before, or
// timeout elapses, then returns whatever delta it last observed. Needed because runPass
// (PULSE-235 round 2, finding 3) only DISPATCHES a due build and returns immediately — the
// "ok" counter this test watches advances once the dispatched goroutine's build actually
// finishes, which happens shortly AFTER runPass itself returns, not synchronously with it.
func waitForWarmerOkDelta(t *testing.T, ok func() float64, before, want float64, timeout time.Duration) float64 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if delta := ok() - before; delta >= want {
			return delta
		}
		if time.Now().After(deadline) {
			return ok() - before
		}
		time.Sleep(5 * time.Millisecond)
	}
}
