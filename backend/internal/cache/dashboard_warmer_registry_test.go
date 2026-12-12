package cache

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

func newTestDashboardCache(t *testing.T) (*DashboardCache, *miniredis.Miniredis) {
	t.Helper()
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewDashboardCache(rdb), m
}

func sortedKeys(ks []TodayDashboardKey) []TodayDashboardKey {
	out := make([]TodayDashboardKey, len(ks))
	copy(out, ks)
	sort.Slice(out, func(i, j int) bool {
		if out[i].SiteID != out[j].SiteID {
			return out[i].SiteID < out[j].SiteID
		}
		return out[i].Interval < out[j].Interval
	})
	return out
}

// TestTouchTodayDashboardAndList pins the registry's basic round trip: a touched
// (site, interval, limit) is listed back with its fields intact, and two distinct
// touches both survive.
//
// MUTATION CHECK: swap the Member format in todayDashboardMember from "%s:%s:%d" to
// "%s:%d:%s" (interval and limit transposed) — ListTodayDashboards would fail to
// strconv.Atoi the interval string and silently DROP the entry; this test's length
// assertion catches the drop and the field assertions catch a transposition that
// happened to still parse (e.g. a numeric interval).
func TestTouchTodayDashboardAndList(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()

	c.TouchTodayDashboard(ctx, "site-a", "hour", 10)
	c.TouchTodayDashboard(ctx, "site-b", "day", 25)

	got, err := c.ListTodayDashboards(ctx, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d keys, want 2: %+v", len(got), got)
	}

	got = sortedKeys(got)
	want := []TodayDashboardKey{
		{SiteID: "site-a", Interval: "hour", Limit: 10},
		{SiteID: "site-b", Interval: "day", Limit: 25},
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("key %d = %+v, want %+v", i, got[i], w)
		}
	}
}

// TestTouchTodayDashboardIsIdempotentPerKey pins that touching the SAME
// (site, interval, limit) twice updates one member's score rather than minting a
// second one — the registry is a set of distinct dashboards, not a log of touches.
//
// MUTATION CHECK: use ZAdd with a fresh, uniquified member (e.g. appending a
// timestamp or nonce) instead of the deterministic todayDashboardMember string — the
// registry would grow one entry per request instead of one per dashboard, and this
// test's length assertion catches it immediately.
func TestTouchTodayDashboardIsIdempotentPerKey(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()

	c.TouchTodayDashboard(ctx, "site-a", "hour", 10)
	c.TouchTodayDashboard(ctx, "site-a", "hour", 10)
	c.TouchTodayDashboard(ctx, "site-a", "hour", 10)

	got, err := c.ListTodayDashboards(ctx, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d keys after three identical touches, want 1: %+v", len(got), got)
	}
}

// TestListTodayDashboardsOrdersMostRecentFirst pins the ordering the warmer's cap
// depends on (PULSE-225 review). The registry can hold more keys than one warmer
// pass is willing to build (internal/api's dashboardWarmerMaxKeys, 50 at the time
// of writing): runPass handles that by slicing `keys[:cap]` with NO re-sort of
// its own, so ListTodayDashboards' own order IS the keep/drop decision once the
// cap is hit. Before this test the list came back ascending by touch time
// (oldest first via ZRangeByScore) — harmless under the cap, and silently
// backwards once over it: truncating the front of an ascending list keeps the
// LEAST recently viewed dashboards and drops the ones someone is looking at
// right now. PULSE-225 made going over the cap the common case by registering
// live viewers too, roughly doubling the registrant population.
//
// MUTATION CHECK: revert ListTodayDashboards to ZRangeByScore (ascending) — the
// full-ordering loop below fails immediately (site-00 would lead, not site-59),
// and the "top 50 kept" loop would keep indices 0..49 (the 50 OLDEST) instead of
// 10..59 (the 50 newest).
func TestListTodayDashboardsOrdersMostRecentFirst(t *testing.T) {
	c, m := newTestDashboardCache(t)
	ctx := context.Background()

	const total = 60
	const keepCap = 50 // mirrors internal/api's dashboardWarmerMaxKeys

	base := time.Now().Add(-time.Hour)
	// Touch `total` distinct sites at `total` distinct, strictly increasing
	// instants so every member has a unique score and "most recently touched" is
	// unambiguous. Seeded in SHUFFLED insertion order (highest index first) so a
	// passing test cannot be an accident of Redis preserving insertion order.
	for i := total - 1; i >= 0; i-- {
		siteID := fmt.Sprintf("site-%02d", i)
		score := float64(base.Add(time.Duration(i) * time.Second).Unix())
		if _, err := m.ZAdd(todayDashboardRegistryKey, score, todayDashboardMember(siteID, "hour", 10)); err != nil {
			t.Fatalf("seed %s: %v", siteID, err)
		}
	}

	got, err := c.ListTodayDashboards(ctx, time.Time{})
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}
	if len(got) != total {
		t.Fatalf("got %d keys, want %d", len(got), total)
	}

	// Full ordering: the most recently touched site (site-59, the highest
	// index/score) must lead, descending from there.
	for i, k := range got {
		want := fmt.Sprintf("site-%02d", total-1-i)
		if k.SiteID != want {
			t.Fatalf("key %d = %s, want %s — ListTodayDashboards must order most-recently-touched first", i, k.SiteID, want)
		}
	}

	// The specific thing runPass depends on: truncating to the cap keeps the
	// `keepCap` NEWEST touches (the highest indices), not the oldest.
	kept := make(map[string]bool, keepCap)
	for _, k := range got[:keepCap] {
		kept[k.SiteID] = true
	}
	for i := 0; i < total; i++ {
		siteID := fmt.Sprintf("site-%02d", i)
		wantKept := i >= total-keepCap // the keepCap newest are the highest indices
		if kept[siteID] != wantKept {
			t.Errorf("%s kept=%v, want %v (the %d most recently touched must survive a cap truncation)", siteID, kept[siteID], wantKept, keepCap)
		}
	}
}

// TestListTodayDashboardsPrunesOlderEntries pins the self-trimming half of
// ListTodayDashboards: a member touched before seenSince is removed by the SAME call
// that would otherwise have returned it, not merely filtered out of this one
// response — a second List with an earlier seenSince must still not find it.
//
// MUTATION CHECK: change ListTodayDashboards to ZRangeByScore without the preceding
// ZRemRangeByScore call (filter in Go instead of pruning in Redis) — the first
// assertion (stale entry absent from a 10-minute-window list) would still pass, but
// the second assertion (a List with an UNBOUNDED window, after the first List, still
// finds nothing) would fail because the stale member was never actually deleted.
func TestListTodayDashboardsPrunesOlderEntries(t *testing.T) {
	c, m := newTestDashboardCache(t)
	ctx := context.Background()

	// A real touch happens "now".
	c.TouchTodayDashboard(ctx, "site-fresh", "hour", 10)

	// Simulate a touch from 20 minutes ago by writing the sorted-set member directly
	// with an old score — TouchTodayDashboard itself only ever writes "now".
	staleScore := float64(time.Now().Add(-20 * time.Minute).Unix())
	if _, err := m.ZAdd(todayDashboardRegistryKey, staleScore, todayDashboardMember("site-stale", "day", 10)); err != nil {
		t.Fatalf("seed stale member: %v", err)
	}

	got, err := c.ListTodayDashboards(ctx, time.Now().Add(-10*time.Minute))
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}
	if len(got) != 1 || got[0].SiteID != "site-fresh" {
		t.Fatalf("got %+v, want only site-fresh (site-stale is older than the 10-minute window)", got)
	}

	// The stale member must be GONE from Redis now, not merely excluded from the
	// response above — a List with no lower bound at all must still not find it.
	everything, err := c.ListTodayDashboards(ctx, time.Time{})
	if err != nil {
		t.Fatalf("ListTodayDashboards (unbounded): %v", err)
	}
	for _, k := range everything {
		if k.SiteID == "site-stale" {
			t.Fatalf("site-stale survived pruning: %+v", everything)
		}
	}
}

// TestListTodayDashboardsBoundaryIsInclusive pins that a member touched EXACTLY at
// seenSince is kept, not pruned — ListTodayDashboards documents "seen at or after
// seenSince", and an off-by-one here would silently stop warming a dashboard touched
// at the exact instant the warmer's own window boundary falls on.
//
// MUTATION CHECK: change the prune's exclusive bound from "(cutoff" to the inclusive
// "cutoff" — a member touched at exactly the boundary would be pruned and this fails.
func TestListTodayDashboardsBoundaryIsInclusive(t *testing.T) {
	c, m := newTestDashboardCache(t)
	ctx := context.Background()

	boundary := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if _, err := m.ZAdd(todayDashboardRegistryKey, float64(boundary.Unix()), todayDashboardMember("site-boundary", "hour", 10)); err != nil {
		t.Fatalf("seed boundary member: %v", err)
	}

	got, err := c.ListTodayDashboards(ctx, boundary)
	if err != nil {
		t.Fatalf("ListTodayDashboards: %v", err)
	}
	if len(got) != 1 || got[0].SiteID != "site-boundary" {
		t.Fatalf("got %+v, want the boundary member kept (touched exactly at seenSince)", got)
	}
}

// TestTouchTodayDashboardNeverBlocksTheCaller pins the "must never slow the request"
// requirement: even against a Redis that will not answer at all, the call returns
// promptly — bounded by TouchTodayDashboard's OWN internal deadline, not whatever the
// caller's context happens to allow.
//
// MUTATION CHECK: remove the `context.WithTimeout(ctx, touchTimeout)` wrap so the call
// uses the caller's context as-is — against a context.Background() caller (no
// deadline) and an unreachable Redis, the go-redis client would block for its dial
// timeout (several seconds), which this test's bound catches.
func TestTouchTodayDashboardNeverBlocksTheCaller(t *testing.T) {
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	c := NewDashboardCache(rdb)
	m.Close() // Redis is now unreachable; rdb is NOT closed, so the client will try to dial.

	start := time.Now()
	c.TouchTodayDashboard(context.Background(), "site-a", "hour", 10)
	elapsed := time.Since(start)

	_ = rdb.Close()
	if elapsed > 500*time.Millisecond {
		t.Errorf("TouchTodayDashboard took %v against an unreachable Redis, want well under touchTimeout (%v)", elapsed, touchTimeout)
	}
}

// TestDashboardTTLMissingAndFresh pins DashboardTTL's two outcomes: a key that was
// never set reports (0, false), and a key SetDashboard just wrote reports (~60s, true)
// — built from the SAME key builder GetDashboard/SetDashboard use, which the equal
// arguments below exercise directly.
//
// MUTATION CHECK: have DashboardTTL build its key with a different argument order
// (e.g. swapping startDate/endDate) — the "fresh" sub-test would look up a key that
// was never written and wrongly report missing; this fails.
func TestDashboardTTLMissingAndFresh(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	// start != end deliberately — the mutation check below transposes them.
	const siteID, start, end, interval = "site-a", "2026-10-01", "2026-10-01T00:00", "hour:today"

	t.Run("missing", func(t *testing.T) {
		ttl, exists := c.DashboardTTL(ctx, siteID, start, end, interval, 10, "")
		if exists {
			t.Errorf("DashboardTTL on a never-set key exists=true (ttl=%v), want false", ttl)
		}
	})

	t.Run("fresh after SetDashboard", func(t *testing.T) {
		c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{}, DashboardRangeOpen)
		ttl, exists := c.DashboardTTL(ctx, siteID, start, end, interval, 10, "")
		if !exists {
			t.Fatal("DashboardTTL exists=false right after SetDashboard")
		}
		if ttl < 55*time.Second || ttl > DashboardCacheTTL {
			t.Errorf("DashboardTTL = %v, want close to the unfiltered TTL (%v)", ttl, DashboardCacheTTL)
		}
	})
}

// TestDashboardTTLDropsAsTheEntryAges pins that DashboardTTL falls below the warmer's
// 25s refresh threshold once the entry has aged past it — the behaviour the warmer's
// "missing or TTL < 25s" rule depends on. miniredis's FastForward advances its
// internal clock so a real TTL actually counts down without a real 35s sleep.
//
// MUTATION CHECK: have DashboardTTL ignore the live TTL and instead always return
// (DashboardCacheTTL, true) for an existing key — the FastForward below would have no
// effect on the reported value and this fails.
func TestDashboardTTLDropsAsTheEntryAges(t *testing.T) {
	c, m := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-a", "2026-10-01", "2026-10-01", "hour:today"

	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{}, DashboardRangeOpen)
	m.FastForward(36 * time.Second) // ages the 60s unfiltered entry to ~24s remaining

	ttl, exists := c.DashboardTTL(ctx, siteID, start, end, interval, 10, "")
	if !exists {
		t.Fatal("DashboardTTL exists=false for an entry that has not yet expired")
	}
	if ttl >= 25*time.Second {
		t.Errorf("DashboardTTL = %v after aging past the warmer's 25s threshold, want < 25s", ttl)
	}
}

// * ---- PULSE-223 review follow-up: SetDashboard is a compare-and-set, not a plain SET (major finding 1) ----

// TestSetDashboardRejectsAnOlderSnapshot is the reviewer's own reproduction: an entry built
// from a NEWER snapshot (more pageviews, standing in for "more current data") must survive a
// later write carrying an OLDER snapshot (fewer pageviews), even though the older write
// happens SECOND in wall-clock call order — which is exactly what a plain SET would get wrong.
//
// MUTATION CHECK: replace the Eval-based compare-and-set with a plain c.client.Set (the
// pre-fix behaviour) — this FAILS: GetDashboard after the second SetDashboard returns the
// 2-pageview payload instead of the 5-pageview one. Verified.
func TestSetDashboardRejectsAnOlderSnapshot(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-a", "2026-10-02", "2026-10-02", "hour:today"

	newer := time.Now()
	older := newer.Add(-5 * time.Second)

	// The NEWER snapshot is cached FIRST.
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt: newer,
		Stats:      &database.Stats{Pageviews: 5},
	}, DashboardRangeOpen)

	// An OLDER snapshot (a slower build that started earlier) is cached SECOND — it must be
	// REFUSED, not overwrite the newer entry already there.
	before := testutil.ToFloat64(metrics.CacheStaleWritesRejected.WithLabelValues("dashboard"))
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt: older,
		Stats:      &database.Stats{Pageviews: 2},
	}, DashboardRangeOpen)
	after := testutil.ToFloat64(metrics.CacheStaleWritesRejected.WithLabelValues("dashboard"))
	if after != before+1 {
		t.Errorf("pulse_cache_stale_writes_rejected_total{cache_type=\"dashboard\"} = %v, want %v (+1)", after, before+1)
	}

	cached, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, "")
	if !found {
		t.Fatal("GetDashboard found=false after two SetDashboard calls")
	}
	if cached.Stats == nil || cached.Stats.Pageviews != 5 {
		t.Fatalf("cached Pageviews = %v, want 5 (the NEWER snapshot) to have survived the OLDER write that arrived later",
			cached.Stats)
	}
}

// TestSetDashboardAcceptsANewerSnapshot is the control: a write carrying a NEWER snapshot than
// what is cached DOES overwrite it — the compare-and-set is not a one-way latch.
func TestSetDashboardAcceptsANewerSnapshot(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-a", "2026-10-02", "2026-10-02", "hour:today"

	older := time.Now()
	newer := older.Add(5 * time.Second)

	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt: older,
		Stats:      &database.Stats{Pageviews: 2},
	}, DashboardRangeOpen)
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt: newer,
		Stats:      &database.Stats{Pageviews: 5},
	}, DashboardRangeOpen)

	cached, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, "")
	if !found {
		t.Fatal("GetDashboard found=false after two SetDashboard calls")
	}
	if cached.Stats == nil || cached.Stats.Pageviews != 5 {
		t.Fatalf("cached Pageviews = %v, want 5 (the newer write must win)", cached.Stats)
	}
}

// TestSetDashboardAcceptsAnEqualSnapshot pins the EQUAL-timestamp edge the compare-and-set's
// own comment documents: a write is refused only when an existing entry is STRICTLY newer, so
// two builds racing to cache the identical instant both succeed rather than one arbitrarily
// losing to the other.
//
// MUTATION CHECK: change the Lua script's `tonumber(existing) > tonumber(ARGV[1])` to `>=` —
// this FAILS: the second (equal-timestamp) write is wrongly refused, and GetDashboard keeps
// returning the FIRST write's payload (Pageviews 2) instead of the second's (5).
func TestSetDashboardAcceptsAnEqualSnapshot(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-a", "2026-10-02", "2026-10-02", "hour:today"

	same := time.Now()

	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt: same,
		Stats:      &database.Stats{Pageviews: 2},
	}, DashboardRangeOpen)
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt: same,
		Stats:      &database.Stats{Pageviews: 5},
	}, DashboardRangeOpen)

	cached, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, "")
	if !found {
		t.Fatal("GetDashboard found=false after two SetDashboard calls")
	}
	if cached.Stats == nil || cached.Stats.Pageviews != 5 {
		t.Fatalf("cached Pageviews = %v, want 5 — an EQUAL snapshot must still write through", cached.Stats)
	}
}

// TestSetDashboardConcurrentWritersNewestSnapshotWins drives many goroutines writing the SAME
// key with DISTINCT, randomly-ordered snapshots concurrently — Redis serialises each EVAL, so
// whichever goroutine happens to run LAST must still lose to whichever snapshot is actually
// newest, regardless of execution order.
//
// MUTATION CHECK: in the Lua script, change `tonumber(existing) > tonumber(ARGV[1])` to `>=`
// (refusing a write EQUAL to the stored snapshot too — a plausible-looking "safer" tweak) —
// this test's snapshots are all distinct so it would not catch that specific change, which is
// exactly why TestSetDashboardAcceptsANewerSnapshot (strict >) and the reproduction test above
// (strict <) exist as the real pins; this test's job is only the concurrency claim.
func TestSetDashboardConcurrentWritersNewestSnapshotWins(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-a", "2026-10-02", "2026-10-02", "hour:today"

	base := time.Now()
	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
				SnapshotAt: base.Add(time.Duration(i) * time.Second),
				Stats:      &database.Stats{Pageviews: i},
			}, DashboardRangeOpen)
		}()
	}
	wg.Wait()

	cached, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, "")
	if !found {
		t.Fatal("GetDashboard found=false after the concurrent writers")
	}
	if cached.Stats == nil || cached.Stats.Pageviews != n-1 {
		t.Fatalf("cached Pageviews = %v, want %d (the writer with the newest SnapshotAt, i=%d)",
			cached.Stats, n-1, n-1)
	}
}
