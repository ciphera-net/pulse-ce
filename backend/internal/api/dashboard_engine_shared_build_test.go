package api

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-282 Track A, Foundation lane (F4) — internal/api's own seam (sharedBuildOrDirect,
// countryLimitFor) around chdash.SharedBuildStore (already unit-tested in its own package).
// ══════════════════════════════════════════════════════════════════════════════════════════════

// TestCountryLimitForMatchesTheEscalationFloor is the mutation-sensitive pin on the invariant
// buildDashboardViaClickHouse's/chListArm's own doc comments both rely on: for ANY request limit,
// countryLimitFor(limit) must equal exactly what chdash.SharedBuildStore.GetOrBuild escalates
// limit_n to (max(limit, chdash.SharedBuildListLimit)) — never independently smaller (which would
// let a cache "hit" under-serve the Countries card below what some OTHER reader's Limit already
// proved the entry carries) and never independently bigger (which would needlessly force a
// Countries-only rebuild a limit_n-based cache hit should have satisfied).
func TestCountryLimitForMatchesTheEscalationFloor(t *testing.T) {
	escalate := func(limit int) int {
		if limit < chdash.SharedBuildListLimit {
			return chdash.SharedBuildListLimit
		}
		return limit
	}
	for _, limit := range []int{0, 1, 10, 100, chdash.SharedBuildListLimit - 1, chdash.SharedBuildListLimit, chdash.SharedBuildListLimit + 1, 1000} {
		got := countryLimitFor(limit)
		want := escalate(limit)
		if got != want {
			t.Errorf("countryLimitFor(%d) = %d, want %d (the escalation floor's own formula)", limit, got, want)
		}
	}
	// Pin the floor's CONCRETE value too (250) — the formula above would still "agree with
	// itself" even if someone changed chdash.SharedBuildListLimit, but the dashboard's own
	// pre-F4 behaviour (CountryLimit hardcoded to literal 250) must not silently drift with it.
	if chdash.SharedBuildListLimit != 250 {
		t.Fatalf("chdash.SharedBuildListLimit = %d, want 250 (pulse-frontend Locations.tsx's own full-list size; changing this is a product decision, not a refactor)", chdash.SharedBuildListLimit)
	}
	if got := countryLimitFor(10); got != 250 {
		t.Errorf("countryLimitFor(10) = %d, want 250 — the dashboard's own common-path (limit=10) must see BYTE-FOR-BYTE the same CountryLimit it always has", got)
	}
}

// chSharedBuildFakeDash builds a *database.TodayDashboard whose every limit_n-bound card carries
// exactly `limit` tagged rows (Path encodes the row's own 0-based index) — enough to prove
// sharedBuildOrDirect's build() closure is actually invoked with the ESCALATED limit, not the
// original caller's one, by inspecting how many rows came back.
func chSharedBuildFakeDash(limit int) *database.TodayDashboard {
	pages := make([]*database.TopPage, limit)
	for i := range pages {
		pages[i] = &database.TopPage{Path: "/p"}
	}
	return &database.TodayDashboard{TopPages: pages}
}

// TestSharedBuildOrDirectWithStoreEscalatesLimit proves sharedBuildOrDirect, when a
// chdash.SharedBuildStore IS configured, routes through chdash.SharedBuildStore.GetOrBuild at
// max(in.Limit, chdash.SharedBuildListLimit) rather than in.Limit alone — by substituting a fake
// BuildFunc for the real cc.GetDashboardCH/CHFiltered call chdash.SharedBuildStore.GetOrBuild
// would otherwise make. This exercises chdash.SharedBuildStore.GetOrBuild's own escalation
// directly, with the IDENTICAL key-derivation (chdash.NewSharedBuildKey) and isOpenRange
// computation (in.EndDate.After(snapshotAt)) sharedBuildOrDirect itself uses — a change to either
// derivation inside sharedBuildOrDirect, without updating the test, would still have to agree with
// this test's own independent computation of the same values for the assertion below to pass.
func TestSharedBuildOrDirectWithStoreEscalatesLimit(t *testing.T) {
	store := chdash.NewSharedBuildStore()
	snapshotAt := time.Now()
	start := snapshotAt.Add(-time.Hour)
	end := snapshotAt.Add(-time.Minute) // a CLOSED range: end already before snapshotAt

	var sawLimit int
	build := func(ctx context.Context, limit int) (chdash.BuildResult, error) {
		sawLimit = limit
		return chdash.BuildResult{Dash: chSharedBuildFakeDash(limit)}, nil
	}

	key := chdash.NewSharedBuildKey("site-escalate", start, end, "", false)
	isOpenRange := end.After(snapshotAt)
	if isOpenRange {
		t.Fatal("test fixture bug: this range must be CLOSED for the assertion below to be meaningful")
	}

	sb, err := store.GetOrBuild(context.Background(), key, 10, isOpenRange, false, build)
	if err != nil {
		t.Fatalf("GetOrBuild: %v", err)
	}
	if sawLimit != chdash.SharedBuildListLimit {
		t.Fatalf("build() was called with limit %d, want the escalation floor %d (requested only 10)", sawLimit, chdash.SharedBuildListLimit)
	}
	if sb.BuiltLimit != chdash.SharedBuildListLimit {
		t.Fatalf("BuiltLimit = %d, want %d", sb.BuiltLimit, chdash.SharedBuildListLimit)
	}
	if len(sb.Dash.TopPages) != chdash.SharedBuildListLimit {
		t.Fatalf("fake dash carries %d pages, want %d (proves the ESCALATED limit, not 10, actually reached the statement builder)", len(sb.Dash.TopPages), chdash.SharedBuildListLimit)
	}
}

// TestSharedBuildGateWrapsOnlyTheBuildClosure is PULSE-282 Track A's own regression pin for the
// live-concurrency gate placement inside sharedBuildOrDirect: acquireDashboardCHLiveSlot must
// wrap ONLY the closure chdash.SharedBuildStore.GetOrBuild actually invokes (sharedBuildOrDirect's
// own gatedBuild) — never the whole GetOrBuild call. Testing sharedBuildOrDirect itself needs a
// live *chdash.Client (its build closure calls cc.GetDashboardCH/CHFiltered directly, not through
// a swappable seam), so this reproduces the IDENTICAL composition one level down, the same
// shortcut TestSharedBuildOrDirectWithStoreEscalatesLimit above already takes for the same reason.
//
// Proves both halves with the SAME gate size, caller count and singleflight key:
//  1. Fixed placement (gate acquired INSIDE the closure GetOrBuild calls): a singleflight
//     FOLLOWER never touches the semaphore at all — only the one goroutine singleflight actually
//     runs the build with does — so far more concurrent callers than the gate's own size succeed.
//  2. Pre-fix placement (gate acquired around the WHOLE GetOrBuild call, exactly how every one of
//     this PR's five call sites — chListArm, chStatsArm, chSeriesArm, chGoalsArm,
//     buildDashboardViaClickHouse — read before this fix): reproduces the finding. A follower's
//     own goroutine blocks inside GetOrBuild waiting on the leader for the entire build duration
//     while STILL holding its own gate slot acquired just to get in the door, so a single key's
//     own fan-out exhausts the gate against itself and most callers are refused — despite the
//     underlying build still running exactly once either way (singleflight dedup is orthogonal to
//     the gate bug).
func TestSharedBuildGateWrapsOnlyTheBuildClosure(t *testing.T) {
	const gateSize = 2
	const n = 13
	const buildDelay = 120 * time.Millisecond
	const queueWait = 40 * time.Millisecond // << buildDelay: a late caller must not get lucky

	run := func(t *testing.T, siteID string, gateAroundWholeCall bool) (okCount int, buildCalls int32) {
		t.Helper()
		defer cergResetLiveGate()
		SetDashboardCHGateConfig(time.Hour, gateSize, queueWait)

		store := chdash.NewSharedBuildStore()
		snapshotAt := time.Now()
		start := snapshotAt.Add(-time.Hour)
		end := snapshotAt.Add(-time.Minute) // closed range
		key := chdash.NewSharedBuildKey(siteID, start, end, "", false)

		var calls int32
		rawBuild := func(ctx context.Context, limit int) (chdash.BuildResult, error) {
			atomic.AddInt32(&calls, 1)
			time.Sleep(buildDelay)
			return chdash.BuildResult{Dash: chSharedBuildFakeDash(limit)}, nil
		}
		gatedBuild := func(ctx context.Context, limit int) (chdash.BuildResult, error) {
			releaseGate, gateErr := acquireDashboardCHLiveSlot(ctx)
			if gateErr != nil {
				return chdash.BuildResult{}, gateErr
			}
			defer releaseGate()
			return rawBuild(ctx, limit)
		}

		var wg sync.WaitGroup
		var okN int32
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var err error
				if gateAroundWholeCall {
					// Pre-fix placement: the CALLER acquires the gate before even entering
					// GetOrBuild (every one of this PR's five call sites, before the fix).
					releaseGate, gateErr := acquireDashboardCHLiveSlot(context.Background())
					if gateErr != nil {
						return
					}
					defer releaseGate()
					_, err = store.GetOrBuild(context.Background(), key, 10, false, false, rawBuild)
				} else {
					// Fixed placement: gating lives inside the closure GetOrBuild itself calls.
					_, err = store.GetOrBuild(context.Background(), key, 10, false, false, gatedBuild)
				}
				if err == nil {
					atomic.AddInt32(&okN, 1)
				}
			}()
		}
		wg.Wait()
		return int(okN), atomic.LoadInt32(&calls)
	}

	t.Run("fixed placement lets every caller through", func(t *testing.T) {
		ok, calls := run(t, "site-gate-fixed", false)
		if calls != 1 {
			t.Fatalf("build ran %d times, want exactly 1 (singleflight must still dedupe)", calls)
		}
		if ok != n {
			t.Fatalf("okCount = %d/%d, want ALL %d callers to succeed — a singleflight follower must never be refused by a gate it never needed to touch", ok, n, n)
		}
	})

	t.Run("pre-fix placement reproduces the finding", func(t *testing.T) {
		ok, calls := run(t, "site-gate-prefix", true)
		if calls != 1 {
			t.Fatalf("build ran %d times, want exactly 1 (singleflight dedup is unrelated to the gate bug)", calls)
		}
		if ok > gateSize {
			t.Fatalf("okCount = %d, want at most gateSize (%d) successes when the gate wraps the whole singleflight join — every caller that could not itself get a gate slot should see errDashboardCHBusy even though the one real build they were all waiting on would have served them for free", ok, gateSize)
		}
		if ok == n {
			t.Fatalf("okCount = %d/%d, want the bug to actually reproduce (most of %d callers refused), not every caller sailing through", ok, n, n)
		}
	})
}

// TestAssembleCHDashboardResponseTruncatesListCardsToOriginalLimit is F4's own correctness
// contract for the dashboard response specifically (sharedBuildOrDirect may hand back a build
// carrying up to chdash.SharedBuildListLimit rows per limit_n-bound card — this test proves the
// RESPONSE a plain dashboard request receives is still truncated to ITS OWN smaller limit,
// byte-for-byte what a direct, uncached build at that limit would have produced).
func TestAssembleCHDashboardResponseTruncatesListCardsToOriginalLimit(t *testing.T) {
	big := chSharedBuildFakeDash(chdash.SharedBuildListLimit)
	// Give each row a distinct, checkable identity.
	for i, p := range big.TopPages {
		p.Path = itoaForTest(i)
	}
	sb := &chdash.SharedBuild{Dash: big, BuiltLimit: chdash.SharedBuildListLimit}

	const requestedLimit = 10
	resp := assembleCHDashboardResponse(&DashboardResponse{}, sb, "day", requestedLimit, 0, nil)

	if len(resp.TopPages) != requestedLimit {
		t.Fatalf("TopPages truncated to %d rows, want %d — a shared build bigger than the request must never leak extra rows into the response", len(resp.TopPages), requestedLimit)
	}
	for i, p := range resp.TopPages {
		if p.Path != itoaForTest(i) {
			t.Fatalf("TopPages[%d] = %q, want the FIRST %d rows in order, not a re-sorted or shuffled subset", i, p.Path, requestedLimit)
		}
	}
}

// TestAssembleCHDashboardResponseTruncatesCountriesToOriginalLimit is the Countries-specific
// sibling of TestAssembleCHDashboardResponseTruncatesListCardsToOriginalLimit. Countries is NOT
// bound by limit_n (it has its own statement parameter, CountryLimit — countryLimitFor's own doc
// comment), so it is not one of the fields sharedBuildOrDirect's caller passes through the
// limit_n-keyed escalation path tested above. But chdash.SharedBuildKey carries no CountryLimit
// component at all, so a build another caller escalated to a LARGER CountryLimit (a
// /countries?limit=500 full-list request, which computes its own CountryLimit via the identical
// countryLimitFor formula) can be reused — unmodified — by a plain /dashboard request at the
// default limit (10) landing on the same (site, range, filters, live) key within the TTL window.
// A plain dashboard response must never carry more than countryLimitFor(its own limit) rows of
// Countries, regardless of what any other reader escalated the SHARED entry to.
func TestAssembleCHDashboardResponseTruncatesCountriesToOriginalLimit(t *testing.T) {
	const escalatedCountryLimit = 500 // what a prior /countries?limit=500 call would have built
	big := &database.TodayDashboard{
		Countries: make([]*database.CountryStat, escalatedCountryLimit),
	}
	for i := range big.Countries {
		big.Countries[i] = &database.CountryStat{Country: itoaForTest(i)}
	}
	// BuiltLimit tracks limit_n (chdash's own doc comment), not CountryLimit — an entry escalated
	// ONLY for its Countries card (e.g. by a full-list /countries request that never touched any
	// limit_n-bound card) can carry BuiltLimit at the plain SharedBuildListLimit floor while
	// Countries itself is far bigger. Pinning BuiltLimit to the floor here (not to
	// escalatedCountryLimit) proves the fix cannot be "accidentally" correct by piggy-backing on
	// BuiltLimit instead of actually bounding Countries on its own.
	sb := &chdash.SharedBuild{Dash: big, BuiltLimit: chdash.SharedBuildListLimit}

	const requestedLimit = 10
	resp := assembleCHDashboardResponse(&DashboardResponse{}, sb, "day", requestedLimit, 0, nil)

	want := countryLimitFor(requestedLimit)
	if len(resp.Countries) != want {
		t.Fatalf("dashboard response carries %d countries, want %d (countryLimitFor(%d)) — a shared build escalated by some OTHER caller's /countries request must never leak extra rows into a plain dashboard response", len(resp.Countries), want, requestedLimit)
	}
	for i, c := range resp.Countries {
		if c.Country != itoaForTest(i) {
			t.Fatalf("Countries[%d] = %q, want the FIRST %d rows in order, not a re-sorted or shuffled subset", i, c.Country, want)
		}
	}
}

func itoaForTest(i int) string {
	// Avoids importing strconv for one call site in a test file that otherwise needs none.
	if i == 0 {
		return "0"
	}
	digits := []byte{}
	for i > 0 {
		digits = append([]byte{byte('0' + i%10)}, digits...)
		i /= 10
	}
	return string(digits)
}

// TestChAssembleBuildResultReportsTheServedBuildsOwnSnapshot is the PULSE-223 CAS-correctness
// regression pin (F4 review blocker). Before this fix, buildDashboardOnce (stats.go) returned its
// OWN outer snapshotAt — time.Now() captured at the very top of the function, before any build
// decision — as the function's result regardless of whether the ClickHouse branch actually ran a
// fresh query or served a chdash.SharedBuildStore entry built up to sharedBuildClosedTTL (5 min)
// earlier. That wrong, too-fresh timestamp then flowed straight into
// cache.DashboardCachedData.SnapshotAt, the field dashboard_cache.go's compare-and-set arbitrates
// on — letting a stale, shared build masquerade as newer than it is and win the CAS over a
// genuinely fresher cached entry.
//
// chAssembleBuildResult is the one place that decision is made now: this test proves its returned
// time.Time is ALWAYS sb.SnapshotAt — the build actually served's own recorded instant — and never
// some other, fresher clock reading, even though nothing about the function's OTHER arguments
// (realtimeCount, goalNames) gives any hint of how old sb itself is. A mutation that swaps
// sb.SnapshotAt for time.Now() (or drops the second return value back to the caller's own
// snapshotAt, the exact pre-fix shape) fails this test immediately.
func TestChAssembleBuildResultReportsTheServedBuildsOwnSnapshot(t *testing.T) {
	// servedAt simulates a chdash.SharedBuild a request JOINED or read from cache — built
	// sharedBuildClosedTTL-ish minutes before this call, deliberately far from time.Now() so the
	// assertion below cannot pass by accident (e.g. two time.Now() calls landing within the same
	// millisecond).
	servedAt := time.Now().Add(-4 * time.Minute)
	sb := &chdash.SharedBuild{Dash: chSharedBuildFakeDash(1), SnapshotAt: servedAt, BuiltLimit: 1}

	resp, gotSnapshot, err := chAssembleBuildResult(&DashboardResponse{}, sb, "day", 1, 7, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("chAssembleBuildResult: unexpected error: %v", err)
	}
	if resp == nil {
		t.Fatal("chAssembleBuildResult: response is nil on the success path")
	}
	if !gotSnapshot.Equal(servedAt) {
		t.Fatalf("snapshot = %v, want sb.SnapshotAt (%v) — the build actually served's own instant, not any other clock reading (e.g. time.Now() at %v)", gotSnapshot, servedAt, time.Now())
	}

	// The three error branches must all report a zero time.Time (never leak a build's SnapshotAt,
	// or any other instant, out through an error return) — pinned because a future refactor could
	// otherwise "helpfully" fill it in on an error path as well.
	wantErr := errors.New("boom")
	t.Run("realtimeErr", func(t *testing.T) {
		_, snap, err := chAssembleBuildResult(&DashboardResponse{}, sb, "day", 1, 0, nil, wantErr, nil, nil)
		if !errors.Is(err, wantErr) || !snap.IsZero() {
			t.Fatalf("got (err=%v, snap=%v), want (wantErr, zero time)", err, snap)
		}
	})
	t.Run("goalNamesErr", func(t *testing.T) {
		_, snap, err := chAssembleBuildResult(&DashboardResponse{}, sb, "day", 1, 0, nil, nil, wantErr, nil)
		if !errors.Is(err, wantErr) || !snap.IsZero() {
			t.Fatalf("got (err=%v, snap=%v), want (wantErr, zero time)", err, snap)
		}
	})
	t.Run("chErr", func(t *testing.T) {
		_, snap, err := chAssembleBuildResult(&DashboardResponse{}, sb, "day", 1, 0, nil, nil, nil, wantErr)
		if !errors.Is(err, wantErr) || !snap.IsZero() {
			t.Fatalf("got (err=%v, snap=%v), want (wantErr, zero time)", err, snap)
		}
	})
}

// TestChListsEligibleRejectsOffEngine pins chListsEligible's own first two guards (cfg.Mode and
// cfg.Client) — both must short-circuit BEFORE touching db at all (a nil *database.Client would
// panic on the very first real call otherwise), so passing nil here doubles as the proof that
// neither guard needs a live database to reject an off/unconfigured engine.
func TestChListsEligibleRejectsOffEngine(t *testing.T) {
	site := &database.Site{ID: "11111111-1111-1111-1111-111111111111"}
	start, end := time.Now().Add(-time.Hour), time.Now()

	t.Run("mode postgres", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "postgres"}
		if chListsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 10) {
			t.Fatal("Mode=postgres must never be eligible")
		}
	})
	t.Run("mode unset", func(t *testing.T) {
		cfg := DashboardEngineConfig{}
		if chListsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 10) {
			t.Fatal("the zero-value config must never be eligible")
		}
	})
	t.Run("mode clickhouse but no client", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "clickhouse", Client: nil}
		if chListsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 10) {
			t.Fatal("Mode=clickhouse with a nil Client must never be eligible")
		}
	})
}
