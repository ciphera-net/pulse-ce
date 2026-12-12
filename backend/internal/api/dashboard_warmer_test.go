package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/distributed"
)

// newWarmerDeps builds a dashboard cache and a distributed lock sharing ONE
// miniredis instance — mirroring production, where the cache, the registry and the
// warmer's lock all live in the same Redis. Returns the miniredis handle too, for
// tests that need to age a TTL with FastForward rather than sleeping for real.
func newWarmerDeps(t *testing.T) (*cache.DashboardCache, *distributed.Lock, *miniredis.Miniredis) {
	t.Helper()
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	lock, err := distributed.NewLock(distributed.LockConfig{Client: rdb, KeyPrefix: "test:dashwarm:lock"})
	if err != nil {
		t.Fatalf("distributed.NewLock: %v", err)
	}
	return cache.NewDashboardCache(rdb), lock, m
}

// markReplicaHealthy points db's "replica" at the SAME test database the rest of the
// test already opened TEST_DATABASE_URL against. It is not a real standby, but
// checkReplica only asks pg_is_in_recovery() (false on an ordinary primary, which
// short-circuits the lag check) and that the connection succeeds — both true here —
// so ReplicaHealthy() becomes true without any test-only hook on *database.Client.
func markReplicaHealthy(t *testing.T, db *database.Client) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db.SetReadReplica(dsn)
	if !db.ReplicaHealthy() {
		t.Fatal("replica did not report healthy after SetReadReplica against the test database")
	}
}

// resolveTodayKeyParts is the test's own copy of what warmOne does to turn a site
// into cache-key components — used to look up what the warmer (or the handler)
// should have written, independently of calling into warmer code.
func resolveTodayKeyParts(t *testing.T, timezone, interval string) (startF, endF, cacheInterval string) {
	t.Helper()
	start, end, err := parseDateRange("", "", timezone, "today")
	if err != nil {
		t.Fatalf("parseDateRange: %v", err)
	}
	startF, endF, cacheInterval = dashboardCacheKeyParts(start, end, interval, "today", false, 0)
	return
}

// TestDashboardWarmerRegistryTouchFollowsHandlerRules drives the REAL
// GetDashboardHandler for the six request shapes the registry-touch condition in
// GetDashboardHandler names, and pins that exactly TWO of them reach the registry:
// unfiltered non-live period=today (PULSE-201), and an unfiltered LIVE window
// (PULSE-225 — a viewer sitting on realtime is a Today-switch candidate too).
//
// MUTATION CHECK 1 (PULSE-201, unchanged): widen the handler's guard from
// `len(filters) == 0 && !isLive && resolvedPeriod == "today"` to drop the
// resolvedPeriod check — the "7d" and "yesterday" sub-cases would also touch the
// registry and the "not touched" assertions below fail.
//
// MUTATION CHECK 2 (PULSE-225): restore the old `!isLive`-only gate (delete the
// `case isLive:` arm) — siteLive drops out of `present` and the live sub-test below
// fails.
func TestDashboardWarmerRegistryTouchFollowsHandlerRules(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, _, _ := newWarmerDeps(t)

	orgID := dbtesting.SeedOrg(t, db)
	siteUnfiltered := dbtesting.SeedSite(t, db, orgID)
	siteFiltered := dbtesting.SeedSite(t, db, orgID)
	siteLive := dbtesting.SeedSite(t, db, orgID)
	siteLiveFiltered := dbtesting.SeedSite(t, db, orgID)
	site7d := dbtesting.SeedSite(t, db, orgID)
	siteYesterday := dbtesting.SeedSite(t, db, orgID)
	siteExplicitToday := dbtesting.SeedSite(t, db, orgID)
	siteExplicitYesterday := dbtesting.SeedSite(t, db, orgID)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))

	get := func(siteID, query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/dashboard?"+query, nil))
		return w
	}

	cases := []struct{ name, siteID, query string }{
		{"unfiltered period=today", siteUnfiltered.ID, "period=today&interval=hour&limit=10"},
		{"filtered period=today", siteFiltered.ID, "period=today&interval=hour&limit=10&filters=v2:country|is|US"},
		{"unfiltered live window", siteLive.ID, "minutes=5&interval=minute&limit=10"},
		{"filtered live window", siteLiveFiltered.ID, "minutes=5&interval=minute&limit=10&filters=v2:country|is|US"},
		{"period=7d", site7d.ID, "period=7d&interval=hour&limit=10"},
		{"period=yesterday", siteYesterday.ID, "period=yesterday&interval=hour&limit=10"},
		// * The seeded sites are in UTC (the DB default, migration 114), so their "today" is
		// * the UTC date. An explicit range for it is Today (canonicalDashboardPeriod, 19-10-2026);
		// * one for yesterday is not.
		{"explicit start=end=today", siteExplicitToday.ID, "start_date=" + time.Now().UTC().Format("2006-01-02") +
			"&end_date=" + time.Now().UTC().Format("2006-01-02") + "&interval=hour&limit=10"},
		{"explicit start=end=yesterday", siteExplicitYesterday.ID, "start_date=" + time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02") +
			"&end_date=" + time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02") + "&interval=hour&limit=10"},
	}
	for _, tc := range cases {
		if w := get(tc.siteID, tc.query); w.Code != http.StatusOK {
			t.Fatalf("%s: got %d: %s", tc.name, w.Code, w.Body.String())
		}
	}

	keys, err := dashboardCache.ListTodayDashboards(context.Background(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}

	present := map[string]cache.TodayDashboardKey{}
	for _, k := range keys {
		present[k.SiteID] = k
	}

	if explicit, ok := present[siteExplicitToday.ID]; !ok {
		t.Error("an explicit range equal to the site's today did not touch the registry: it would never be warm")
	} else if explicit.Interval != "hour" || explicit.Limit != 10 {
		t.Errorf("explicit-today registry entry = %+v, want interval=hour limit=10", explicit)
	}

	touched, ok := present[siteUnfiltered.ID]
	if !ok {
		t.Error("unfiltered period=today did not touch the registry")
	} else if touched.Interval != "hour" || touched.Limit != 10 {
		t.Errorf("registry entry = %+v, want interval=hour limit=10", touched)
	}

	// * siteLive's site has the DB default timezone (UTC, migration 114), so the
	// * expected interval is whatever todayDashboardInterval computes for UTC right
	// * now — recomputed here rather than hard-coded so this test is not itself
	// * time-of-day-dependent (it would otherwise flip at exactly 03:00 UTC).
	wantLiveInterval := todayDashboardInterval("UTC", time.Now())
	liveTouched, ok := present[siteLive.ID]
	if !ok {
		t.Error("an unfiltered live window did not touch the registry — a viewer on realtime never gets a warm Today")
	} else if liveTouched.Interval != wantLiveInterval || liveTouched.Limit != 10 {
		t.Errorf("live registry entry = %+v, want interval=%s limit=10", liveTouched, wantLiveInterval)
	}

	for _, notTouched := range []struct {
		name, id string
	}{
		{"filtered today", siteFiltered.ID},
		{"filtered live", siteLiveFiltered.ID},
		{"7d", site7d.ID},
		{"yesterday", siteYesterday.ID},
		{"explicit yesterday", siteExplicitYesterday.ID},
	} {
		if _, ok := present[notTouched.id]; ok {
			t.Errorf("%s request touched the registry, want only unfiltered today/live to", notTouched.name)
		}
	}

	if len(keys) != 3 {
		t.Errorf("registry has %d keys, want exactly 3 (today + live + explicit today): %+v", len(keys), keys)
	}
}

// TestDashboardWarmerKeyEquivalenceForNonUTCTimezone drives the REAL warmOne (not a
// copy of its resolution logic) against a site NOT in UTC, and pins that it lands on
// the SAME Redis entry GetDashboardHandler wrote for
// `?period=today&interval=hour&limit=10` — the contract the whole warmer depends on
// to ever find what it is supposed to refresh. The test's own resolveTodayKeyParts is
// used only to know WHERE to look after warmOne runs, never to drive warmOne itself.
//
// The timezone is picked RELATIVE TO THE CURRENT UTC HOUR, not hard-coded, so the
// test is not time-of-day-dependent: "today" formats to the same date string in UTC
// and in most other zones for most of the day (dashboardCacheKeyParts keys "today" on
// a bare YYYY-MM-DD), so a fixed zone like Asia/Tbilisi would only actually exercise
// a different key during the few hours it straddles a day boundary UTC does not. An
// extreme zone chosen to be on the far side of a day boundary from UTC right now
// guarantees a real divergence on every run.
//
// MUTATION CHECK: in dashboard_warmer.go's warmOne, resolve the window with a
// hard-coded "UTC" instead of site.Timezone — warmOne would build and cache under a
// DIFFERENT key than the handler used, so the entry this test reads back at the
// handler's key would still carry the handler's original CachedAt (unchanged)
// instead of a newer one, and the "warmer did not rebuild" check fails. Confirmed by
// hand: this test run's current UTC hour was NOT crossed, so Asia/Tbilisi alone did
// NOT catch this mutation — the whole reason for the dynamic zone below.
func TestDashboardWarmerKeyEquivalenceForNonUTCTimezone(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, lock, m := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	// See the function comment: an extreme, no-DST zone guaranteed to be on the far
	// side of a day boundary from UTC at the instant this test runs, whatever that
	// instant is. Pacific/Kiritimati is UTC+14; Etc/GMT+12 is UTC-12 (Etc/GMT zone
	// names invert their sign — this really is twelve hours WEST of UTC).
	tz := "Pacific/Kiritimati"
	if time.Now().UTC().Hour() < 12 {
		tz = "Etc/GMT+12"
	}

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = $1 WHERE id = $2`, tz, site.ID); err != nil {
		t.Fatalf("set timezone: %v", err)
	}

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("handler request failed: %d %s", w.Code, w.Body.String())
	}

	// Read back by the key the TEST computes independently — this is the thing being
	// proven, not an assumption: if warmOne resolves the window differently, this is
	// the key an eventual user REQUEST would also look up (GetDashboardHandler uses
	// this exact resolution), so it is the right address to check against.
	startF, endF, cacheInterval := resolveTodayKeyParts(t, tz, "hour")
	handlerCached, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !found {
		t.Fatalf("the handler did not cache an entry at the expected key (start=%s end=%s interval=%s)", startF, endF, cacheInterval)
	}

	m.FastForward(36 * time.Second) // age past the warmer's 35s refresh threshold (60s - 36s = 24s left)

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	warmer.warmOne(context.Background(), cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10})

	rebuilt, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !found {
		t.Fatal("no entry at the handler's key after warmOne ran — the warmer wrote somewhere else or nowhere")
	}
	if rebuilt.CachedAt.Equal(handlerCached.CachedAt) {
		t.Fatal("warmOne did not rebuild the entry at the handler's key — it resolved to a DIFFERENT key than the handler used for this non-UTC site")
	}

	got := dashboardSFKey(site.ID, startF, endF, cacheInterval, 10)
	want := fmt.Sprintf("dashboard:%s:%s:%s:%s:l:%d", site.ID, startF, endF, cacheInterval, 10)
	if got != want {
		t.Errorf("dashboardSFKey = %q, want %q", got, want)
	}
}

// TestDashboardWarmerReplicaGateBlocksEveryBuild pins that a pass does NOTHING —
// builds nothing, even though the registry names a key with no cache entry at all —
// when ReplicaHealthy() is false. The warmer must never fall back to the primary.
//
// MUTATION CHECK: remove the `if !w.db.ReplicaHealthy() { ... return }` guard at the
// top of runPass — the pass would build on the primary and the GetDashboard lookup
// below would find an entry; this fails.
func TestDashboardWarmerReplicaGateBlocksEveryBuild(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	// Deliberately NOT calling markReplicaHealthy: db.ReplicaHealthy() is false here.

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	ctx := context.Background()
	dashboardCache.TouchTodayDashboard(ctx, site.ID, "hour", 10)

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	warmer.runPass(ctx)

	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	if _, found := dashboardCache.GetDashboard(ctx, site.ID, startF, endF, cacheInterval, 10, ""); found {
		t.Fatal("runPass built a dashboard entry despite ReplicaHealthy()==false")
	}
}

// TestDashboardWarmerRefreshWhenStale pins the three-way freshness rule: a missing
// entry is built, a fresh one (TTL well above 35s) is left alone, and one aged past
// the 35s threshold is rebuilt and re-set with a full 60s TTL.
//
// MUTATION CHECK: change warmOne's freshness comparison from `ttl >= dashboardWarmerFreshTTL`
// to `ttl >= 0` (i.e. "exists at all is fresh enough") — the third sub-test's aged
// entry would be left alone instead of rebuilt, and its CachedAt-unchanged check
// would wrongly pass while the TTL assertion fails.
func TestDashboardWarmerRefreshWhenStale(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, m := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	ctx := context.Background()
	key := cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10}
	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")

	var firstCachedAt time.Time
	t.Run("missing entry is built", func(t *testing.T) {
		warmer.warmOne(ctx, key)
		cached, found := dashboardCache.GetDashboard(ctx, site.ID, startF, endF, cacheInterval, 10, "")
		if !found {
			t.Fatal("warmOne on a missing entry did not create one")
		}
		ttl, exists := dashboardCache.DashboardTTL(ctx, site.ID, startF, endF, cacheInterval, 10, "")
		if !exists || ttl < 55*time.Second {
			t.Errorf("rebuilt entry TTL = %v (exists=%v), want close to 60s", ttl, exists)
		}
		firstCachedAt = cached.CachedAt
	})

	t.Run("fresh entry is left alone", func(t *testing.T) {
		warmer.warmOne(ctx, key) // TTL is still ~60s, far above the 35s threshold
		cached, found := dashboardCache.GetDashboard(ctx, site.ID, startF, endF, cacheInterval, 10, "")
		if !found {
			t.Fatal("entry disappeared")
		}
		if !cached.CachedAt.Equal(firstCachedAt) {
			t.Errorf("a fresh entry was rebuilt: CachedAt went from %v to %v", firstCachedAt, cached.CachedAt)
		}
	})

	t.Run("stale entry (TTL < 35s) is rebuilt", func(t *testing.T) {
		// * 34 s left: stale under the 35 s threshold, and FRESH under the old 25 s one, so this
		// * pins the threshold itself (a slower background build needs the head start).
		m.FastForward(26 * time.Second)
		ttlBefore, exists := dashboardCache.DashboardTTL(ctx, site.ID, startF, endF, cacheInterval, 10, "")
		if !exists || ttlBefore >= 35*time.Second || ttlBefore <= 25*time.Second {
			t.Fatalf("setup: TTL = %v (exists=%v), want between 25s and 35s before warming", ttlBefore, exists)
		}

		warmer.warmOne(ctx, key)

		cached, found := dashboardCache.GetDashboard(ctx, site.ID, startF, endF, cacheInterval, 10, "")
		if !found {
			t.Fatal("entry disappeared after rebuild")
		}
		if cached.CachedAt.Equal(firstCachedAt) {
			t.Error("a stale entry was NOT rebuilt: CachedAt unchanged")
		}
		ttlAfter, exists := dashboardCache.DashboardTTL(ctx, site.ID, startF, endF, cacheInterval, 10, "")
		if !exists || ttlAfter < 55*time.Second {
			t.Errorf("rebuilt entry TTL = %v (exists=%v), want close to 60s", ttlAfter, exists)
		}
	})
}

// TestDashboardWarmerLockContentionSkipsTheSecondCaller pins the cross-pod lock: with
// the build lock already held (simulating another pod's warmOne in flight), a second
// instance's warmOne for the SAME key must build nothing.
//
// MUTATION CHECK: in warmOne, treat an empty owner string the same as a real one
// (drop the `if owner == "" { ...; return }` branch) — the second instance would
// build anyway and the GetDashboard lookup below would find an entry.
func TestDashboardWarmerLockContentionSkipsTheSecondCaller(t *testing.T) {
	db := dbtesting.OpenDB(t)
	// The lock's state lives in Redis (SET NX), not in the Go *distributed.Lock
	// value, so reusing ONE Lock instance for both "another pod already holds this"
	// (the setup Acquire below) and "this pod's own warmOne" correctly represents
	// two different processes contending on the same key through shared Redis.
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	lockName := dashboardSFKey(site.ID, startF, endF, cacheInterval, 10)

	ctx := context.Background()
	owner, err := lock.Acquire(ctx, lockName, time.Minute)
	if err != nil || owner == "" {
		t.Fatalf("setup acquire: owner=%q err=%v", owner, err)
	}
	t.Cleanup(func() { _ = lock.Release(context.Background(), lockName, owner) })

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	warmer.warmOne(ctx, cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10})

	if _, found := dashboardCache.GetDashboard(ctx, site.ID, startF, endF, cacheInterval, 10, ""); found {
		t.Fatal("warmOne built a dashboard entry while the key's lock was already held")
	}
}

// TestDashboardWarmerBuildEqualsHandlerBuild is the DB-backed equivalence test: the
// warmer's rebuilt cache entry (after the handler's own entry is artificially aged
// past the 35s threshold) must be byte-for-byte the same payload the real
// GetDashboardHandler produced, apart from RealtimeVisitors (explicitly excluded by
// the spec), CachedAt/SnapshotAt (timestamps, necessarily different between two
// builds), and BuildDuration (PULSE-235: each build's own measured elapsed time —
// two independent builds of the same, near-instant seeded site still rarely land on
// the identical nanosecond, and nothing about this test's claim is about timing).
//
// This is the DB-backed handler test harness the extraction's "pure move" claim rests
// on: internal/api already has one (dbtesting.OpenDB + SeedSite, used throughout this
// file and dashboard_public_scoped_test.go), so this test drives the REAL handler
// through gin and the REAL warmer through buildDashboard, rather than asserting
// equality against anything hand-constructed.
//
// MUTATION CHECK: in dashboard_warmer.go's warmOne, build with a hard-coded
// interval:"day" instead of interval:key.Interval — DailyStats has a different
// bucket count for "day" vs "hour" even with zero events (GetTimeSeriesStats
// zero-fills one row per bucket), so the two payloads' DailyStats length would
// differ and this fails.
func TestDashboardWarmerBuildEqualsHandlerBuild(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, lock, m := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("handler request failed: %d %s", w.Code, w.Body.String())
	}

	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	handlerCached, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !found {
		t.Fatal("the handler did not cache an entry for its own request")
	}

	// Age the handler's entry past the warmer's 35s refresh threshold so warmOne
	// actually rebuilds it rather than skipping as fresh.
	m.FastForward(36 * time.Second)

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	warmer.warmOne(context.Background(), cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10})

	warmerCached, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !found {
		t.Fatal("the warmer did not rebuild the aged entry")
	}
	if warmerCached.CachedAt.Equal(handlerCached.CachedAt) {
		t.Fatal("setup: the warmer did not actually rebuild (CachedAt unchanged) — the comparison below would be vacuous")
	}

	// Ignore RealtimeVisitors (spec) and CachedAt/SnapshotAt (necessarily different timestamps —
	// SnapshotAt per the compare-and-set review follow-up, PULSE-223 major finding 1) and
	// BuildDuration (PULSE-235: each build's own elapsed time, no claim here is about timing).
	handlerCached.RealtimeVisitors, warmerCached.RealtimeVisitors = 0, 0
	handlerCached.CachedAt, warmerCached.CachedAt = time.Time{}, time.Time{}
	handlerCached.SnapshotAt, warmerCached.SnapshotAt = time.Time{}, time.Time{}
	handlerCached.BuildDuration, warmerCached.BuildDuration = 0, 0

	if !reflect.DeepEqual(handlerCached, warmerCached) {
		t.Errorf("warmer-built payload differs from handler-built payload:\nhandler = %+v\nwarmer  = %+v", handlerCached, warmerCached)
	}
}

// TestDashboardWarmerNeverTakesTheRequestPathsQuerySlots (PULSE-201 review): a warmer build
// must complete while EVERY per-site and global request slot is taken, because it runs on
// warmerQuerySem alone. Holding a request slot for up to the relaxed 25 s would make the person
// the warmer serves wait behind it for any other view of the same site.
//
// MUTATION CHECK: drop `background: true` from warmOne's buildDashboard input and the build
// blocks on the full request slots until its context ends, writing no entry.
func TestDashboardWarmerNeverTakesTheRequestPathsQuerySlots(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	siteSem := getSiteQuerySem(site.ID)
	for i := 0; i < cap(siteSem); i++ {
		siteSem <- struct{}{}
	}
	for i := 0; i < cap(globalQuerySem); i++ {
		globalQuerySem <- struct{}{}
	}
	t.Cleanup(func() {
		for i := 0; i < cap(siteSem); i++ {
			<-siteSem
		}
		for i := 0; i < cap(globalQuerySem); i++ {
			<-globalQuerySem
		}
	})

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	warmer.warmOne(ctx, cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10})

	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	if _, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, ""); !found {
		t.Fatal("the warmer built nothing while every request query slot was taken: it is queuing on the request path's semaphores")
	}
}

// TestDashboardWarmerFailureDoesNotFailAJoiningUserRequest is the regression test for
// PULSE-223's second finding (02-10-2026, 19:10-19:12 UTC): warmOne's build runs through
// dashboardSFGroup.Do(lockName, ...) — the SAME in-process singleflight.Group and key
// GetDashboardHandler uses for an ordinary unfiltered request (dashboardSFKey's comment
// says so on purpose: "a user request landing mid-build joins the same flight ... rather
// than running the fan-out a second time"). That coalescing is a genuine win when the
// warmer's build is healthy and fast — but when it fails, singleflight does not run the
// joining caller's OWN closure at all: every joiner just receives the SAME (nil, err) the
// first caller got. A real request that landed on an in-flight warmer build inherited
// the warmer's WithReplicaOnly refusal (no primary fallback, ever) and its much longer
// per-key budget (40s) — measured live as three ~40s waits ending in a 500 that was never
// the request's own failure.
//
// This forces the warmer's flight to fail by holding an ACCESS EXCLUSIVE lock on `events`
// past the warmer's short per-key budget, so warmOne's build is really cancelled (a real
// `pq`/ctx error, not a mock standing in for one) rather than merely slow. The handler's
// own request is issued while that flight is still in progress (50ms in, comfortably
// before the warmer's 300ms budget expires) and must still answer 200 — which requires it
// to have run ITS OWN build and waited out the SAME lock on its own (unbounded, in this
// test) budget, not shared the warmer's fate. elapsed is asserted against lockHold for the
// same reason read_replica_relaxed_deadline_test.go does: a fast 200 would prove nothing
// about which build the response actually came from.
//
// MUTATION CHECK (run against the code as it stood before this fix): FAILS — the request
// returns 500 at ~300ms (the warmer's own budget), not 200 at >=650ms. Restoring warmOne's
// `dashboardSFGroup.Do(lockName, ...)` wrapper reproduces that failure.
func TestDashboardWarmerFailureDoesNotFailAJoiningUserRequest(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	const warmerBudget = 300 * time.Millisecond
	const lockHold = 650 * time.Millisecond // > warmerBudget: the warmer's flight must fail WHILE events is still locked

	lockConn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open lock connection: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close() })
	tx, err := lockConn.Begin()
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	if _, err := tx.Exec("LOCK TABLE events IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("lock events: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(lockHold)
		_ = tx.Rollback()
		close(released)
	}()
	t.Cleanup(func() { <-released })

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	warmerParentCtx, warmerCancel := context.WithTimeout(context.Background(), warmerBudget)
	defer warmerCancel()
	warmerDone := make(chan struct{})
	go func() {
		defer close(warmerDone)
		warmer.warmOne(warmerParentCtx, cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10})
	}()

	// Let warmOne clear its site lookup / TTL check / lock-acquire steps (fast Redis and
	// Postgres round trips that never touch `events`) and reach its build — comfortably
	// inside warmerBudget, so the request below unambiguously arrives mid-flight.
	time.Sleep(50 * time.Millisecond)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))

	type result struct {
		w       *httptest.ResponseRecorder
		elapsed time.Duration
	}
	reqDone := make(chan result, 1)
	go func() {
		start := time.Now()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil))
		reqDone <- result{w: w, elapsed: time.Since(start)}
	}()

	select {
	case <-warmerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("warmOne did not return within 2s of its own budget expiring — setup is wrong, not the fix")
	}

	var res result
	select {
	case res = <-reqDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never returned")
	}

	if res.w.Code != http.StatusOK {
		t.Fatalf("a request landing on the warmer's failed flight returned %d %q after %v, want 200 from its own independent build",
			res.w.Code, res.w.Body.String(), res.elapsed)
	}
	if res.elapsed < lockHold-50*time.Millisecond {
		t.Fatalf("request returned after %v, before the %v lock was ever released — it did not actually run its own "+
			"build against `events`, so this pass proves nothing", res.elapsed, lockHold)
	}
}
