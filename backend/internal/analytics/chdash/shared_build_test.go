package chdash

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

func sbKey(site string) SharedBuildKey {
	return NewSharedBuildKey(site, time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC), "", false)
}

func sbCountingBuild(n *int32, dash *database.TodayDashboard) BuildFunc {
	return func(ctx context.Context, limit int) (BuildResult, error) {
		atomic.AddInt32(n, 1)
		d := *dash
		return BuildResult{Dash: &d}, nil
	}
}

// TestSharedBuildStoreCacheHit proves a second GetOrBuild for the identical key never calls build
// again while the entry is still fresh and big enough — the whole point of F4 ("one build, many
// readers").
func TestSharedBuildStoreCacheHit(t *testing.T) {
	s := NewSharedBuildStore()
	var calls int32
	build := sbCountingBuild(&calls, &database.TodayDashboard{Stats: &database.Stats{Pageviews: 7}})
	key := sbKey("site-a")

	sb1, err := s.GetOrBuild(context.Background(), key, 10, false, false, build)
	if err != nil {
		t.Fatalf("first GetOrBuild: %v", err)
	}
	sb2, err := s.GetOrBuild(context.Background(), key, 10, false, false, build)
	if err != nil {
		t.Fatalf("second GetOrBuild: %v", err)
	}
	if calls != 1 {
		t.Fatalf("build called %d times, want 1 (second call should have been a cache hit)", calls)
	}
	if sb1 != sb2 {
		t.Fatalf("expected the identical *SharedBuild to be returned on a hit")
	}
	if sb2.Dash.Stats.Pageviews != 7 {
		t.Fatalf("cached build lost its data: %+v", sb2.Dash.Stats)
	}
}

// TestSharedBuildStoreLimitEscalation proves a request for MORE rows than a cached build carries
// is treated as a miss and rebuilt at the bigger size — GetOrBuild must never silently hand back a
// result smaller than what THIS caller asked for.
func TestSharedBuildStoreLimitEscalation(t *testing.T) {
	s := NewSharedBuildStore()
	var calls int32
	var lastLimit int
	build := func(ctx context.Context, limit int) (BuildResult, error) {
		atomic.AddInt32(&calls, 1)
		lastLimit = limit
		return BuildResult{Dash: &database.TodayDashboard{}}, nil
	}
	key := sbKey("site-b")

	sb1, err := s.GetOrBuild(context.Background(), key, 10, false, false, build)
	if err != nil {
		t.Fatalf("first GetOrBuild: %v", err)
	}
	if sb1.BuiltLimit != SharedBuildListLimit {
		t.Fatalf("first build's BuiltLimit = %d, want the floor %d", sb1.BuiltLimit, SharedBuildListLimit)
	}

	// A request for MORE than the floor must trigger a second, bigger build.
	sb2, err := s.GetOrBuild(context.Background(), key, SharedBuildListLimit+50, false, false, build)
	if err != nil {
		t.Fatalf("escalated GetOrBuild: %v", err)
	}
	if calls != 2 {
		t.Fatalf("build called %d times, want 2 (the bigger request must not reuse the smaller cached entry)", calls)
	}
	if lastLimit != SharedBuildListLimit+50 {
		t.Fatalf("escalated build ran at limit %d, want %d", lastLimit, SharedBuildListLimit+50)
	}
	if sb2.BuiltLimit != SharedBuildListLimit+50 {
		t.Fatalf("escalated BuiltLimit = %d, want %d", sb2.BuiltLimit, SharedBuildListLimit+50)
	}

	// A THIRD request for something smaller than the now-cached (bigger) entry must be served
	// from cache again, without a third build.
	if _, err := s.GetOrBuild(context.Background(), key, 10, false, false, build); err != nil {
		t.Fatalf("third GetOrBuild: %v", err)
	}
	if calls != 2 {
		t.Fatalf("build called %d times after a smaller request, want 2 (should have reused the bigger cached entry)", calls)
	}
}

// TestSharedBuildStoreDifferentKeysNeverShare proves two different (site, range) pairs never
// collapse onto one cache entry.
func TestSharedBuildStoreDifferentKeysNeverShare(t *testing.T) {
	s := NewSharedBuildStore()
	var calls int32
	build := sbCountingBuild(&calls, &database.TodayDashboard{})

	if _, err := s.GetOrBuild(context.Background(), sbKey("site-a"), 10, false, false, build); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrBuild(context.Background(), sbKey("site-b"), 10, false, false, build); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("build called %d times for two distinct sites, want 2", calls)
	}
}

// TestSharedBuildStoreBuildErrorNeverCached proves a failed build leaves nothing behind for a
// later caller to (wrongly) hit — the NEXT GetOrBuild for the same key must attempt a fresh build,
// not replay the error or an empty result.
func TestSharedBuildStoreBuildErrorNeverCached(t *testing.T) {
	s := NewSharedBuildStore()
	key := sbKey("site-err")
	wantErr := errors.New("boom")
	failOnce := true
	build := func(ctx context.Context, limit int) (BuildResult, error) {
		if failOnce {
			failOnce = false
			return BuildResult{}, wantErr
		}
		return BuildResult{Dash: &database.TodayDashboard{Stats: &database.Stats{Pageviews: 1}}}, nil
	}

	if _, err := s.GetOrBuild(context.Background(), key, 10, false, false, build); !errors.Is(err, wantErr) {
		t.Fatalf("first GetOrBuild error = %v, want %v", err, wantErr)
	}
	if s.Len() != 0 {
		t.Fatalf("a failed build must not be cached: store has %d entries", s.Len())
	}
	sb, err := s.GetOrBuild(context.Background(), key, 10, false, false, build)
	if err != nil {
		t.Fatalf("retry after a failed build: %v", err)
	}
	if sb.Dash.Stats.Pageviews != 1 {
		t.Fatalf("retry did not run a fresh build: %+v", sb.Dash.Stats)
	}
}

// TestSharedBuildStoreTTLExpiry proves an entry past its TTL is treated as a miss, using the
// closed-range TTL class (sharedBuildClosedTTL) via a store whose entry we manually age past it —
// the simplest deterministic way to exercise expiry without sleeping in a unit test or exposing a
// fake clock on the production type.
func TestSharedBuildStoreTTLExpiry(t *testing.T) {
	s := NewSharedBuildStore()
	key := sbKey("site-ttl")
	var calls int32
	build := sbCountingBuild(&calls, &database.TodayDashboard{})

	if _, err := s.GetOrBuild(context.Background(), key, 10, false, false, build); err != nil {
		t.Fatal(err)
	}
	// Reach into the store (same package, unexported fields are fair game in a _test.go file in
	// package chdash itself) and force the entry's expiry into the past.
	s.mu.Lock()
	s.entries[key].expiresAt = time.Now().Add(-time.Second)
	s.mu.Unlock()

	if _, err := s.GetOrBuild(context.Background(), key, 10, false, false, build); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("build called %d times across an expired entry, want 2", calls)
	}
}

// TestSharedBuildStoreOpenVsClosedTTL proves isOpenRange actually selects a different TTL class
// (plan §4.2 point 5: "closed days up to 5 min old, the open day up to 60s") — an open-range
// entry's own expiry must land sooner than a closed-range one stored at the same instant, by
// asserting the two configured TTL constants are what store() actually used, directly, rather than
// racing a real clock in a unit test.
func TestSharedBuildStoreOpenVsClosedTTL(t *testing.T) {
	if !(sharedBuildOpenTTL < sharedBuildClosedTTL) {
		t.Fatalf("sharedBuildOpenTTL (%v) must be shorter than sharedBuildClosedTTL (%v)", sharedBuildOpenTTL, sharedBuildClosedTTL)
	}
	s := NewSharedBuildStore()
	var calls int32
	build := sbCountingBuild(&calls, &database.TodayDashboard{})

	openKey := sbKey("site-open")
	if _, err := s.GetOrBuild(context.Background(), openKey, 10, true, false, build); err != nil {
		t.Fatal(err)
	}
	closedKey := sbKey("site-closed")
	if _, err := s.GetOrBuild(context.Background(), closedKey, 10, false, false, build); err != nil {
		t.Fatal(err)
	}

	s.mu.Lock()
	openExpiry := s.entries[openKey].expiresAt
	closedExpiry := s.entries[closedKey].expiresAt
	s.mu.Unlock()

	if !openExpiry.Before(closedExpiry) {
		t.Fatalf("open-range entry should expire sooner than a closed-range one: open=%v closed=%v", openExpiry, closedExpiry)
	}
	// And each is within its own configured window (+/- 1s of test execution slack) of "now".
	now := time.Now()
	if d := openExpiry.Sub(now); d < sharedBuildOpenTTL-time.Second || d > sharedBuildOpenTTL+time.Second {
		t.Fatalf("open entry expiresAt is %v from now, want ~%v", d, sharedBuildOpenTTL)
	}
	if d := closedExpiry.Sub(now); d < sharedBuildClosedTTL-time.Second || d > sharedBuildClosedTTL+time.Second {
		t.Fatalf("closed entry expiresAt is %v from now, want ~%v", d, sharedBuildClosedTTL)
	}
}

// TestSharedBuildStoreSingleflightDedupesConcurrentBuilds proves N concurrent GetOrBuild calls for
// the identical key, racing while no entry exists yet, result in exactly ONE build() call — never
// N separate ClickHouse attempts for a request storm against one hot (site, range).
func TestSharedBuildStoreSingleflightDedupesConcurrentBuilds(t *testing.T) {
	s := NewSharedBuildStore()
	var calls int32
	release := make(chan struct{})
	build := func(ctx context.Context, limit int) (BuildResult, error) {
		atomic.AddInt32(&calls, 1)
		<-release // hold every joining goroutine here until the test lets them all proceed together
		return BuildResult{Dash: &database.TodayDashboard{Stats: &database.Stats{Pageviews: 42}}}, nil
	}
	key := sbKey("site-concurrent")

	const n = 20
	var wg sync.WaitGroup
	results := make([]*SharedBuild, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = s.GetOrBuild(context.Background(), key, 10, false, false, build)
		}(i)
	}
	// Give every goroutine a chance to reach the singleflight call before releasing the build.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls != 1 {
		t.Fatalf("build called %d times for %d concurrent callers of the identical key, want 1", calls, n)
	}
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if results[i] == nil || results[i].Dash.Stats.Pageviews != 42 {
			t.Fatalf("caller %d got a wrong/nil result: %+v", i, results[i])
		}
	}
}

// TestSharedBuildStoreSingleflightFollowerErrorIsCountedSeparately is the PULSE-282 F4 review
// major finding 3 regression pin: when N concurrent callers race for an identical key with no
// entry yet, and the one real build attempt FAILS, every follower that merely waited on
// singleflight (never called BuildFunc, never touched acquireDashboardCHLiveSlot) must be counted
// as "joined_error" — distinct from "miss_build_error", which fires exactly once per failed build
// attempt regardless of how many followers were waiting on it. Before this fix, GetOrBuild
// returned on the error path before ever checking singleflight's own `shared` flag, so a follower
// sharing a failed leader build left NO trace in this metric at all — making it impossible to tell
// "this site's leader failed once" from "this site's leader failed once and dragged N-1 unrelated
// requests down with it for a reason that was never their own".
func TestSharedBuildStoreSingleflightFollowerErrorIsCountedSeparately(t *testing.T) {
	s := NewSharedBuildStore()
	key := sbKey("site-joined-error")
	wantErr := errors.New("boom")

	var calls int32
	release := make(chan struct{})
	build := func(ctx context.Context, limit int) (BuildResult, error) {
		atomic.AddInt32(&calls, 1)
		<-release // hold every joining goroutine here until the test lets them all proceed together
		return BuildResult{}, wantErr
	}

	before := testutil.ToFloat64(metrics.DashboardSharedBuildTotal.WithLabelValues("miss_build_error"))
	beforeJoinedErr := testutil.ToFloat64(metrics.DashboardSharedBuildTotal.WithLabelValues("joined_error"))

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.GetOrBuild(context.Background(), key, 10, false, false, build)
		}(i)
	}
	time.Sleep(50 * time.Millisecond) // let every goroutine reach singleflight before releasing
	close(release)
	wg.Wait()

	if calls != 1 {
		t.Fatalf("build called %d times for %d concurrent callers of the identical key, want 1 (singleflight must still dedupe a failing build)", calls, n)
	}
	for i, err := range errs {
		if !errors.Is(err, wantErr) {
			t.Fatalf("caller %d error = %v, want %v (every caller must see the SAME error)", i, err, wantErr)
		}
	}

	gotMissErr := testutil.ToFloat64(metrics.DashboardSharedBuildTotal.WithLabelValues("miss_build_error")) - before
	if gotMissErr != 1 {
		t.Fatalf("miss_build_error incremented by %v, want exactly 1 (once per failed build attempt, not once per caller)", gotMissErr)
	}
	gotJoinedErr := testutil.ToFloat64(metrics.DashboardSharedBuildTotal.WithLabelValues("joined_error")) - beforeJoinedErr
	if gotJoinedErr != float64(n-1) {
		t.Fatalf("joined_error incremented by %v, want exactly %d (every caller except the one that actually ran build())", gotJoinedErr, n-1)
	}
}

// TestSharedBuildStoreShadowAndLiveNeverShareAnInFlightBuild is the PULSE-291 review finding 1
// regression pin (pulse-backend#1005): a shadow-originated flight and a live-originated flight for
// the IDENTICAL SharedBuildKey (every Track A surface hardcodes the same `live` key field an
// ordinary /dashboard request uses) must never merge via singleflight — regardless of which one
// registers first. Before sharedBuildSFKey folded `shadow` in, whichever caller won the race to
// register with s.sf.Do became the sole caller of its own BuildFunc, and every OTHER caller for the
// identical sfKey (singleflight.Group.Do's own contract) received that leader's exact (value,
// error) back — so a shadow attempt that happened to register first could hand its own
// gate-declined error to an ordinary live follower that never itself touched the live gate at all.
//
// Reproduced here with the shadow attempt deliberately BLOCKED inside its own BuildFunc (so it is
// unambiguously registered as the leader of ITS OWN flight before the live call is even made) and
// returning an error distinct from anything a live build would ever itself produce. A live
// GetOrBuild for the identical key, made while the shadow attempt is still in flight, must run ITS
// OWN BuildFunc and get ITS OWN result — never block on, and never inherit, the shadow attempt's.
//
// The live call runs in its own goroutine against a bounded wait rather than a direct, unbounded
// call: pre-fix, a live caller for this key becomes a genuine singleflight FOLLOWER of the shadow
// attempt's flight and blocks until it completes — calling GetOrBuild directly on the test
// goroutine would then deadlock the test instead of failing it (the shadow attempt is deliberately
// held open by releaseShadow, which this test only closes after observing the live call's own
// outcome). The bounded wait turns that hang into a clean, fast failure.
func TestSharedBuildStoreShadowAndLiveNeverShareAnInFlightBuild(t *testing.T) {
	s := NewSharedBuildStore()
	key := sbKey("site-shadow-vs-live")
	wantShadowErr := errors.New("shadow attempt declined the live gate")

	var shadowCalls, liveCalls int32
	shadowEntered := make(chan struct{})
	releaseShadow := make(chan struct{})

	shadowBuild := func(ctx context.Context, limit int) (BuildResult, error) {
		atomic.AddInt32(&shadowCalls, 1)
		close(shadowEntered)
		<-releaseShadow
		return BuildResult{}, wantShadowErr
	}
	liveBuild := func(ctx context.Context, limit int) (BuildResult, error) {
		atomic.AddInt32(&liveCalls, 1)
		return BuildResult{Dash: &database.TodayDashboard{Stats: &database.Stats{Pageviews: 11}}}, nil
	}

	var shadowWg sync.WaitGroup
	var shadowErr error
	shadowWg.Add(1)
	go func() {
		defer shadowWg.Done()
		_, shadowErr = s.GetOrBuild(context.Background(), key, 10, false, true, shadowBuild)
	}()
	defer func() {
		// Always unblock the shadow goroutine and wait for it, regardless of how the test below
		// exits, so a failure never leaks a goroutine or leaves releaseShadow's channel unclosed.
		select {
		case <-releaseShadow:
		default:
			close(releaseShadow)
		}
		shadowWg.Wait()
	}()

	<-shadowEntered // the shadow attempt is now registered as the leader of its OWN (shadow-keyed) flight

	type liveResult struct {
		sb  *SharedBuild
		err error
	}
	liveDone := make(chan liveResult, 1)
	go func() {
		sb, err := s.GetOrBuild(context.Background(), key, 10, false, false, liveBuild)
		liveDone <- liveResult{sb, err}
	}()

	var live liveResult
	select {
	case live = <-liveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("live GetOrBuild for the identical key did not return within 2s while a shadow attempt was in flight for it — it has become a singleflight FOLLOWER of the shadow attempt instead of running its own build (pre-fix behaviour: sharedBuildSFKey did not fold in `shadow`)")
	}

	if live.err != nil {
		t.Fatalf("live GetOrBuild for the identical key returned %v while a shadow attempt was in flight for it — it must run its OWN build, never join the shadow attempt's flight", live.err)
	}
	if live.sb == nil || live.sb.Dash == nil || live.sb.Dash.Stats == nil || live.sb.Dash.Stats.Pageviews != 11 {
		t.Fatalf("live GetOrBuild returned %+v, want its own build's result (Pageviews=11)", live.sb)
	}
	if got := atomic.LoadInt32(&liveCalls); got != 1 {
		t.Fatalf("live BuildFunc called %d times, want exactly 1 — it must not have been skipped because a shadow attempt already owned this key's (pre-fix) singleflight slot", got)
	}

	close(releaseShadow)
	shadowWg.Wait()

	if got := atomic.LoadInt32(&shadowCalls); got != 1 {
		t.Fatalf("shadow BuildFunc called %d times, want exactly 1", got)
	}
	if !errors.Is(shadowErr, wantShadowErr) {
		t.Fatalf("shadow GetOrBuild error = %v, want its own build's error (%v) — unaffected by the live caller", shadowErr, wantShadowErr)
	}
}

// TestSharedBuildStoreEvictionBoundsSize proves the store never grows past sharedBuildMaxEntries —
// F4's own "state its memory cost... and bound it" requirement, made executable.
func TestSharedBuildStoreEvictionBoundsSize(t *testing.T) {
	s := NewSharedBuildStore()
	build := func(ctx context.Context, limit int) (BuildResult, error) {
		return BuildResult{Dash: &database.TodayDashboard{}}, nil
	}
	for i := 0; i < sharedBuildMaxEntries*2; i++ {
		key := sbKey(fmt.Sprintf("site-%d", i))
		if _, err := s.GetOrBuild(context.Background(), key, 10, false, false, build); err != nil {
			t.Fatalf("GetOrBuild %d: %v", i, err)
		}
		if s.Len() > sharedBuildMaxEntries {
			t.Fatalf("store grew to %d entries after %d inserts, want <= %d", s.Len(), i+1, sharedBuildMaxEntries)
		}
	}
}

// TestSharedBuildAccessorsTruncateAndCopy proves every per-card accessor truncates to the
// requested limit, never returns MORE than asked, never panics on a limit at/above the row count,
// and never hands back a slice backed by the same array as Dash's own (a caller mutating its own
// returned slice must never corrupt the shared cache entry another reader is concurrently reading).
func TestSharedBuildAccessorsTruncateAndCopy(t *testing.T) {
	dash := &database.TodayDashboard{
		TopPages: []*database.TopPage{{Path: "/a"}, {Path: "/b"}, {Path: "/c"}},
	}
	sb := &SharedBuild{Dash: dash, BuiltLimit: 3}

	got := sb.TopPages(2)
	if len(got) != 2 || got[0].Path != "/a" || got[1].Path != "/b" {
		t.Fatalf("TopPages(2) = %+v, want first 2 rows", got)
	}
	if full := sb.TopPages(10); len(full) != 3 {
		t.Fatalf("TopPages(10) = %d rows, want all 3 (never more than available)", len(full))
	}
	if empty := sb.TopPages(0); len(empty) != 0 {
		t.Fatalf("TopPages(0) = %d rows, want 0", len(empty))
	}
	// Mutating the returned slice must not touch Dash's own backing array.
	got[0] = &database.TopPage{Path: "/mutated"}
	if dash.TopPages[0].Path != "/a" {
		t.Fatalf("accessor leaked Dash's own backing array: %+v", dash.TopPages[0])
	}
}

// TestSharedBuildAccessorsPreserveNilness is PULSE-282 Track A7/A10's own fix, pinned: every
// per-card accessor backed by truncate() must return nil — never a non-nil empty slice — when the
// underlying Dash field is nil, because every leaf this router falls back to (GetTopPages,
// GetCampaigns, GetGoalCounts, …) declares its own result as `var out []*T` and leaves it nil on
// zero rows. A non-nil `[]T{}` here would be a real, wire-visible ClickHouse-vs-Postgres
// divergence (`[]` vs `null`) that database.ShadowDiff's `.nilness` check is built to catch — this
// test catches it one layer earlier, with no database at all.
func TestSharedBuildAccessorsPreserveNilness(t *testing.T) {
	sb := &SharedBuild{Dash: &database.TodayDashboard{}} // every slice field at its zero value: nil

	if got := sb.TopPages(10); got != nil {
		t.Errorf("TopPages(10) on a nil Dash.TopPages = %#v, want nil", got)
	}
	if got := sb.TopPages(0); got != nil {
		t.Errorf("TopPages(0) on a nil Dash.TopPages = %#v, want nil", got)
	}
	if got := sb.Campaigns(10); got != nil {
		t.Errorf("Campaigns(10) on a nil Dash.Campaigns = %#v, want nil", got)
	}
	if got := sb.GoalCounts(); got != nil {
		t.Errorf("GoalCounts() on a nil Dash.GoalCounts = %#v, want nil", got)
	}

	// The non-empty case is UNCHANGED by the fix: a real, non-nil slice truncated to fewer than
	// its own length still returns a non-nil (possibly empty) slice, exactly as
	// TestSharedBuildAccessorsTruncateAndCopy's own TopPages(0) case already pins.
	nonEmpty := &SharedBuild{Dash: &database.TodayDashboard{TopPages: []*database.TopPage{{Path: "/a"}}}}
	if got := nonEmpty.TopPages(0); got == nil {
		t.Error("TopPages(0) on a NON-nil Dash.TopPages truncated to 0 must stay non-nil (only a nil INPUT propagates nil)")
	}
}

// TestSharedBuildSeriesForInterval proves the hour/day grain selection and the "unrecognised
// interval returns nil" rule.
func TestSharedBuildSeriesForInterval(t *testing.T) {
	dash := &database.TodayDashboard{
		SeriesHour: []*database.DailyStat{{Pageviews: 1}},
		SeriesDay:  []*database.DailyStat{{Pageviews: 2}, {Pageviews: 3}},
	}
	sb := &SharedBuild{Dash: dash}

	if got := sb.SeriesForInterval("hour"); len(got) != 1 || got[0].Pageviews != 1 {
		t.Fatalf("SeriesForInterval(hour) = %+v", got)
	}
	if got := sb.SeriesForInterval("day"); len(got) != 2 {
		t.Fatalf("SeriesForInterval(day) = %+v", got)
	}
	if got := sb.SeriesForInterval(""); got != nil {
		t.Fatalf("SeriesForInterval(\"\") = %+v, want nil", got)
	}
	if got := sb.SeriesForInterval("minute"); got != nil {
		t.Fatalf("SeriesForInterval(minute) = %+v, want nil (not a grain this build carries)", got)
	}
	// PUL-17: the long-range grains are nil (not built) on a build without them, and read back by
	// name on one that carries them — never another grain in their place.
	for _, iv := range []string{"week", "month"} {
		if got := sb.SeriesForInterval(iv); got != nil {
			t.Fatalf("SeriesForInterval(%s) = %+v, want nil (not a grain this build carries)", iv, got)
		}
	}
	long := &SharedBuild{Dash: &database.TodayDashboard{
		SeriesWeek:  []*database.DailyStat{{Pageviews: 4}},
		SeriesMonth: []*database.DailyStat{{Pageviews: 5}, {Pageviews: 6}},
	}}
	if got := long.SeriesForInterval("week"); len(got) != 1 || got[0].Pageviews != 4 {
		t.Fatalf("SeriesForInterval(week) = %+v", got)
	}
	if got := long.SeriesForInterval("month"); len(got) != 2 || got[1].Pageviews != 6 {
		t.Fatalf("SeriesForInterval(month) = %+v", got)
	}
}

// TestSharedBuildStoreKeepsTheBuildsOwnSnapshotAndSource (PULSE-338): a build that reports the
// instant it is known complete (a per-day-state merge's pinned snapshot) is stored with THAT
// instant, not the instant it returned, and its FromDaystate travels with the entry to every
// later reader. A build that reports nothing, or an instant after it returned, is stamped with the
// instant it returned.
//
// Mutation: store time.Now() unconditionally in GetOrBuild (the pre-PULSE-338 stamp) and the first
// case fails; drop FromDaystate from the stored SharedBuild and the hit check fails.
func TestSharedBuildStoreKeepsTheBuildsOwnSnapshotAndSource(t *testing.T) {
	// 10 s old: inside every TTL, so the hit below is served (an entry expires ttl after its own
	// snapshot since PULSE-349 — TestSharedBuildExpiryCountsFromTheBuildsSnapshot).
	pinned := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	for _, tc := range []struct {
		name     string
		reported time.Time
		fromDS   bool
		wantPin  bool
	}{
		{"pinned snapshot in the past", pinned, true, true},
		{"no snapshot reported", time.Time{}, false, false},
		{"snapshot in the future is clamped", time.Now().Add(time.Hour), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSharedBuildStore()
			key := sbKey("site-snapshot-" + tc.name)
			before := time.Now()
			build := func(ctx context.Context, limit int) (BuildResult, error) {
				return BuildResult{Dash: &database.TodayDashboard{}, SnapshotAt: tc.reported, FromDaystate: tc.fromDS}, nil
			}
			sb, err := s.GetOrBuild(context.Background(), key, 10, false, false, build)
			if err != nil {
				t.Fatalf("GetOrBuild: %v", err)
			}
			after := time.Now()
			if tc.wantPin {
				if !sb.SnapshotAt.Equal(tc.reported) {
					t.Fatalf("SnapshotAt = %s, want the build's own %s", sb.SnapshotAt, tc.reported)
				}
			} else if sb.SnapshotAt.Before(before) || sb.SnapshotAt.After(after) {
				t.Fatalf("SnapshotAt = %s, want the instant the build returned, in [%s, %s]", sb.SnapshotAt, before, after)
			}
			if sb.FromDaystate != tc.fromDS {
				t.Fatalf("FromDaystate = %v, want %v", sb.FromDaystate, tc.fromDS)
			}
			hit, err := s.GetOrBuild(context.Background(), key, 10, false, false, func(context.Context, int) (BuildResult, error) {
				t.Fatal("a fresh entry must be a hit, not a second build")
				return BuildResult{}, nil
			})
			if err != nil {
				t.Fatalf("second GetOrBuild: %v", err)
			}
			if hit.FromDaystate != tc.fromDS || !hit.SnapshotAt.Equal(sb.SnapshotAt) {
				t.Fatalf("hit = (FromDaystate %v, SnapshotAt %s), want the stored (%v, %s)", hit.FromDaystate, hit.SnapshotAt, tc.fromDS, sb.SnapshotAt)
			}
		})
	}
}

// TestSharedBuildExpiryCountsFromTheBuildsSnapshot (PULSE-349): an entry is served for ttl after
// its build's own SnapshotAt, never later than ttl after storage. A raw build (snapshot = now) is
// unchanged; an open-day state build whose pinned snapshot is already 40 s old is served only 20 s
// more under the 60 s open-range TTL, so the cache never extends the open day's freshness envelope.
//
// Mutation: store with time.Now().Add(ttl) unconditionally (the previous rule) and the 40-s-old
// case keeps a 60 s lifetime.
func TestSharedBuildExpiryCountsFromTheBuildsSnapshot(t *testing.T) {
	now := time.Date(2026, 10, 7, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		snapshot time.Time
		want     time.Time
	}{
		{"raw build, snapshot = now", now, now.Add(sharedBuildOpenTTL)},
		{"state pin 40 s old", now.Add(-40 * time.Second), now.Add(20 * time.Second)},
		{"zero snapshot", time.Time{}, now.Add(sharedBuildOpenTTL)},
		{"future snapshot", now.Add(time.Minute), now.Add(sharedBuildOpenTTL)},
	} {
		if got := sharedBuildExpiry(tc.snapshot, now, sharedBuildOpenTTL); !got.Equal(tc.want) {
			t.Errorf("%s: expiry = %s, want %s", tc.name, got, tc.want)
		}
	}

	s := NewSharedBuildStore()
	key := sbKey("site-stale-pin")
	old := time.Now().Add(-sharedBuildOpenTTL - time.Second) // a pin already past the whole envelope
	if _, err := s.GetOrBuild(context.Background(), key, 10, true, false, func(context.Context, int) (BuildResult, error) {
		return BuildResult{Dash: &database.TodayDashboard{}, SnapshotAt: old, FromDaystate: true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.lookup(key, 10); ok {
		t.Fatal("an entry whose snapshot is already older than the open-range TTL must not be served from the cache")
	}
}
