package database

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// fakeCHReadResolver is a minimal, test-only CHReadModeResolver — Track F1's own fabricated
// example surface (plan §2 F1: "add a no-op/example surface only in tests") needs a resolver
// with no real chread.Client/chdash dependency at all, which is also exactly what proves
// routeRead never imports anything beyond this package's own small interface.
type fakeCHReadResolver struct {
	modes     map[string]config.CHReadMode
	available bool
	// sample is PULSE-236 Track F2's own addition — chread.Client.ShadowSample()'s fake
	// counterpart. Deliberately NOT given an implicit "1.0 unless I say otherwise" default: a
	// literal zero value here behaves exactly like an unconfigured chread.Client (ShadowSample
	// 0, "never shadow-compare"), so every PRE-EXISTING shadow test below was updated to set
	// `sample: 1` explicitly rather than this fake silently defaulting the sampling decision for
	// them — the same "zero value is the safe default" discipline chread.Config's own fields
	// already follow.
	sample float64
}

func (f *fakeCHReadResolver) ModeFor(surface string) config.CHReadMode {
	if f == nil || f.modes == nil {
		return config.CHReadOff
	}
	if m, ok := f.modes[surface]; ok {
		return m
	}
	return config.CHReadOff
}

func (f *fakeCHReadResolver) Available() bool {
	return f != nil && f.available
}

func (f *fakeCHReadResolver) ShadowSample() float64 {
	if f == nil {
		return 0
	}
	return f.sample
}

// installCHReadResolver installs r for the test's own lifetime and restores nil (the untouched
// default) afterwards, so no test in this file (or any other in package database) ever observes
// another test's resolver.
func installCHReadResolver(t *testing.T, r CHReadModeResolver) {
	t.Helper()
	// Every router test starts from an idle shadow semaphore: an earlier test's shadow goroutine
	// can still hold a slot for a moment after its counters move (see waitShadowIdle).
	waitShadowIdle(t)
	SetCHReadModeResolver(r)
	t.Cleanup(func() { SetCHReadModeResolver(nil) })
}

func pgOK(result string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return result, nil }
}

func pgErr(err error) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return "", err }
}

// ─── Untagged / unconfigured ctx: invisible to the router ────────────────────────────────────

func TestRouteRead_UntaggedCtx_RunsPostgresOnly(t *testing.T) {
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{"x": config.CHReadOn}})

	var chCalled atomic.Bool
	before := testutil.CollectAndCount(metrics.AnalyticsReadTotal)

	got, err := routeRead(context.Background(), pgOK("pg-result"), func(context.Context) (string, error) {
		chCalled.Store(true)
		return "ch-result", nil
	})

	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	if chCalled.Load() {
		t.Error("ClickHouse arm was called for an untagged ctx")
	}
	if after := testutil.CollectAndCount(metrics.AnalyticsReadTotal); after != before {
		t.Errorf("AnalyticsReadTotal sample count changed for an untagged ctx: %d -> %d", before, after)
	}
}

func TestRouteRead_TaggedCtx_NoResolverInstalled_RunsPostgresOnly(t *testing.T) {
	// No installCHReadResolver call: chReadResolver is nil, the untouched default state every
	// pre-Track-F1 boot (and every test that never calls SetCHReadModeResolver) is in.
	ctx := analytics.WithSurface(context.Background(), "no_resolver_surface")
	var chCalled atomic.Bool

	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		chCalled.Store(true)
		return "ch-result", nil
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	if chCalled.Load() {
		t.Error("ClickHouse arm was called with no resolver installed")
	}
}

// ─── Mode "off" ────────────────────────────────────────────────────────────────────────────────

func TestRouteRead_ModeOff_RunsPostgres_OK(t *testing.T) {
	const surface = "mode_off_ok"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOff}})
	ctx := analytics.WithSurface(context.Background(), surface)

	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", "ok"))
	var chCalled atomic.Bool
	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		chCalled.Store(true)
		return "", nil
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	if chCalled.Load() {
		t.Error("ClickHouse arm was called while mode is off")
	}
	after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", "ok"))
	if after != before+1 {
		t.Errorf("postgres/ok counter = %v, want %v", after, before+1)
	}
}

func TestRouteRead_ModeOff_RunsPostgres_Error(t *testing.T) {
	const surface = "mode_off_error"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOff}})
	ctx := analytics.WithSurface(context.Background(), surface)

	wantErr := errors.New("boom")
	_, err := routeRead(ctx, pgErr(wantErr), nil)
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", "error")); got != 1 {
		t.Errorf("postgres/error counter = %v, want 1", got)
	}
}

// ─── Global kill switch: ModeFor already folds it in (chread.Client.ModeFor's own contract) —
// routeRead itself has no separate kill-switch branch, so exercising ModeFor returning
// CHReadOff regardless of the fake resolver's own map (simulating the kill switch) proves the
// SAME code path as an ordinary off-mode surface, which is the point: the router does not need
// to know the kill switch exists.

func TestRouteRead_KillSwitch_BehavesLikeModeOff(t *testing.T) {
	const surface = "kill_switch_surface"
	// A resolver whose ModeFor always returns off, exactly what chread.Client.ModeFor returns
	// when KillSwitch is true regardless of this surface's own configured mode.
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: nil})
	ctx := analytics.WithSurface(context.Background(), surface)

	var chCalled atomic.Bool
	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		chCalled.Store(true)
		return "ch-result", nil
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	if chCalled.Load() {
		t.Error("ClickHouse arm was called under the kill switch")
	}
}

// ─── Mode "on" ─────────────────────────────────────────────────────────────────────────────────

func TestRouteRead_ModeOn_ClickHouseSucceeds_ServesClickHouse(t *testing.T) {
	const surface = "mode_on_ch_ok"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOn}})
	ctx := analytics.WithSurface(context.Background(), surface)

	var pgCalled atomic.Bool
	got, err := routeRead(ctx, func(context.Context) (string, error) {
		pgCalled.Store(true)
		return "pg-result", nil
	}, func(context.Context) (string, error) {
		return "ch-result", nil
	})
	if err != nil || got != "ch-result" {
		t.Fatalf("got (%q, %v), want (\"ch-result\", nil)", got, err)
	}
	if pgCalled.Load() {
		t.Error("Postgres leaf was called even though the ClickHouse arm succeeded")
	}
	waitForCounter(t, metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", "ok"), 1, "clickhouse/ok counter")
}

// ─── PUL-16: an "on" surface never falls back to Postgres ─────────────────────────────────────
//
// Ruling 09-10-2026: no Postgres read fallback; ClickHouse runs one replica, so its
// failures are failed reads the caller reports. These tests replaced the ones that pinned the
// old fallback (they fail against it, which is the mutation check in reverse).

// MUTATION CHECK: restoring `return runCHReadPostgres(ctx, surface, pgLeaf, true)` after a
// ClickHouse error fails this test (Postgres called, no error returned).
func TestRouteRead_ModeOn_ClickHouseFails_ReturnsTheErrorNeverPostgres(t *testing.T) {
	const surface = "mode_on_ch_error"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOn}})
	ctx := analytics.WithSurface(context.Background(), surface)

	chErr := errors.New("clickhouse exploded")
	var pgCalled atomic.Bool
	got, err := routeRead(ctx, func(context.Context) (string, error) {
		pgCalled.Store(true)
		return "pg-result", nil
	}, func(context.Context) (string, error) {
		return "", chErr
	})
	if err == nil || got != "" {
		t.Fatalf("got (%q, %v), want (\"\", an error)", got, err)
	}
	if !errors.Is(err, chErr) {
		t.Errorf("err = %v, want it to wrap the ClickHouse arm's own error", err)
	}
	if pgCalled.Load() {
		t.Error("the Postgres leaf was called after a ClickHouse failure; there is no Postgres fallback")
	}
	waitForCounter(t, metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", "error"), 1, "clickhouse/error counter")
	if got := testutil.ToFloat64(metrics.AnalyticsReadErrorTotal.WithLabelValues(surface, "other")); got != 1 {
		t.Errorf("error{other} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", "fallback_ok")); got != 0 {
		t.Errorf("postgres/fallback_ok counter = %v, want 0", got)
	}
}

// Every failed read names its class. MUTATION CHECK: removing the AnalyticsReadErrorTotal
// increment in routeRead's CHReadOn branch fails this test.
func TestRouteRead_ModeOn_ErrorCountedByClass(t *testing.T) {
	const surface = "mode_on_error_class"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOn}})
	ctx := analytics.WithSurface(context.Background(), surface)
	if _, err := routeRead(ctx, func(context.Context) (string, error) { return "pg", nil }, func(context.Context) (string, error) {
		return "", errors.New("chdash: live concurrency gate: no free slot within the queue-wait budget")
	}); err == nil {
		t.Fatal("routeRead returned no error for a busy ClickHouse; want the busy error")
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadErrorTotal.WithLabelValues(surface, "busy")); got != 1 {
		t.Errorf("error{busy} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadFallbackTotal.WithLabelValues(surface, "busy")); got != 0 {
		t.Errorf("fallback{busy} = %v, want 0", got)
	}
}

// MUTATION CHECK: routing an unavailable engine to the Postgres leaf (the pre-PUL-16 branch)
// fails this test.
func TestRouteRead_ModeOn_Unavailable_ReturnsErrClickHouseUnavailable(t *testing.T) {
	const surface = "mode_on_unavailable"
	installCHReadResolver(t, &fakeCHReadResolver{available: false, modes: map[string]config.CHReadMode{surface: config.CHReadOn}})
	ctx := analytics.WithSurface(context.Background(), surface)

	var chCalled, pgCalled atomic.Bool
	_, err := routeRead(ctx, func(context.Context) (string, error) {
		pgCalled.Store(true)
		return "pg-result", nil
	}, func(context.Context) (string, error) {
		chCalled.Store(true)
		return "ch-result", nil
	})
	if !errors.Is(err, ErrClickHouseUnavailable) {
		t.Fatalf("err = %v, want ErrClickHouseUnavailable", err)
	}
	if chCalled.Load() || pgCalled.Load() {
		t.Errorf("called clickhouse=%v postgres=%v, want neither while ClickHouse is unavailable", chCalled.Load(), pgCalled.Load())
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadErrorTotal.WithLabelValues(surface, "unavailable")); got != 1 {
		t.Errorf("error{unavailable} = %v, want 1", got)
	}
	if got := chreadErrorClass(err); got != "unavailable" {
		t.Errorf("chreadErrorClass = %q, want unavailable", got)
	}
}

// ─── The one remaining Postgres route: a shape ClickHouse cannot answer yet ───────────────────

const overRangeErrText = "daystate: per-day state cannot answer a range over DASHBOARD_CH_MAX_RANGE"

// A shared build over DASHBOARD_CH_MAX_RANGE that per-day state could not serve has no
// ClickHouse answer yet; Postgres stays its only implementation until Phase 2. MUTATION CHECK:
// dropping the daystate_ineligible branch makes this read fail instead of being served.
func TestRouteRead_ModeOn_DaystateIneligible_ServedByPostgres(t *testing.T) {
	const surface = "mode_on_over_range"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOn}})
	ctx := analytics.WithSurface(context.Background(), surface)

	var pgSawFallbackMark bool
	got, err := routeRead(ctx, func(pgCtx context.Context) (string, error) {
		pgSawFallbackMark = analytics.IsFallback(pgCtx)
		return "pg-result", nil
	}, func(context.Context) (string, error) {
		return "", errors.New(overRangeErrText)
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	if !pgSawFallbackMark {
		t.Error("the Postgres leaf's ctx was not marked, so a nested read could attempt ClickHouse again")
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadFallbackTotal.WithLabelValues(surface, "daystate_ineligible")); got != 1 {
		t.Errorf("fallback{daystate_ineligible} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadErrorTotal.WithLabelValues(surface, "daystate_ineligible")); got != 0 {
		t.Errorf("error{daystate_ineligible} = %v, want 0 (not a failure)", got)
	}
}

// Inside that Postgres route, a nested read sharing the ctx never attempts ClickHouse again, on
// the same surface or another one (the marker is scoped to the ctx chain).
func TestRouteRead_DaystateIneligible_NestedReadsNeverReattemptClickHouse(t *testing.T) {
	const outerSurface = "over_range_outer"
	const innerSurface = "over_range_inner"
	installCHReadResolver(t, &fakeCHReadResolver{
		available: true,
		modes: map[string]config.CHReadMode{
			outerSurface: config.CHReadOn,
			innerSurface: config.CHReadOn,
		},
	})
	ctx := analytics.WithSurface(context.Background(), outerSurface)

	var outerCH, innerCH atomic.Int32
	outerArm := func(context.Context) (string, error) {
		outerCH.Add(1)
		return "", errors.New(overRangeErrText)
	}
	var sameResult, otherResult string
	outerPgLeaf := func(pgCtx context.Context) (string, error) {
		sameResult, _ = routeRead(pgCtx, pgOK("same-surface-pg"), outerArm)
		otherResult, _ = routeRead(analytics.WithSurface(pgCtx, innerSurface), pgOK("other-surface-pg"), func(context.Context) (string, error) {
			innerCH.Add(1)
			return "inner-ch", nil
		})
		return "outer-pg", nil
	}

	got, err := routeRead(ctx, outerPgLeaf, outerArm)
	if err != nil || got != "outer-pg" {
		t.Fatalf("outer got (%q, %v), want (\"outer-pg\", nil)", got, err)
	}
	if sameResult != "same-surface-pg" || otherResult != "other-surface-pg" {
		t.Errorf("nested results = (%q, %q), want both served by their Postgres leaves", sameResult, otherResult)
	}
	if outerCH.Load() != 1 || innerCH.Load() != 0 {
		t.Errorf("ClickHouse attempts outer=%d inner=%d, want 1 and 0", outerCH.Load(), innerCH.Load())
	}
}

// ─── Mode "shadow" ─────────────────────────────────────────────────────────────────────────────

func TestRouteRead_ModeShadow_ServesPostgres_RunsClickHouseOffPath(t *testing.T) {
	const surface = "mode_shadow_ok"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	chDone := make(chan struct{}, 1)
	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		defer func() { chDone <- struct{}{} }()
		return "ch-result", nil
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil) — shadow must always serve Postgres", got, err)
	}

	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}

	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", "ok")); got != 1 {
		t.Errorf("postgres/ok counter = %v, want 1", got)
	}
	waitForCounter(t, metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", "ok"), 1, "clickhouse/ok counter")
	// Shadow is never a fallback: the Postgres leaf was always going to serve this request.
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", "fallback_ok")); got != 0 {
		t.Errorf("postgres/fallback_ok counter = %v, want 0 (shadow is not a fallback)", got)
	}
}

func TestRouteRead_ModeShadow_ClickHouseErrorNeverAffectsServedResult(t *testing.T) {
	const surface = "mode_shadow_ch_error"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	chDone := make(chan struct{}, 1)
	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		defer func() { chDone <- struct{}{} }()
		return "", errors.New("shadow clickhouse exploded")
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil) — a shadow ClickHouse failure must never surface", got, err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	waitForCounter(t, metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", "error"), 1, "clickhouse/error counter")
}

func TestRouteRead_ModeShadow_Unavailable_SkipsClickHouseEntirely(t *testing.T) {
	const surface = "mode_shadow_unavailable"
	// sample: 1 — Available()==false must skip the attempt regardless of sampling, and this
	// proves it rather than leaving sample at its zero value where the two reasons overlap.
	installCHReadResolver(t, &fakeCHReadResolver{available: false, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	var chCalled atomic.Bool
	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		chCalled.Store(true)
		return "ch-result", nil
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	// Give a wrongly-spawned goroutine a moment to prove itself, same budget the shadow-ran
	// cases above wait up to — if nothing arrives, that silence IS the assertion.
	time.Sleep(50 * time.Millisecond)
	if chCalled.Load() {
		t.Error("shadow mode attempted ClickHouse while the engine is unavailable")
	}
}

func TestRouteRead_ModeShadow_SemaphoreFull_SkipsRatherThanQueues(t *testing.T) {
	const surface = "mode_shadow_sem_full"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	// chreadShadowSem is sized 2 (package-level, shared pod-wide) — fill both slots with
	// attempts that block until released, then prove a THIRD shadow attempt is skipped
	// immediately rather than queuing behind them.
	release := make(chan struct{})
	blocking := func(context.Context) (string, error) {
		<-release
		return "ch-result", nil
	}
	for i := 0; i < cap(chreadShadowSem); i++ {
		if _, err := routeRead(ctx, pgOK("pg-result"), blocking); err != nil {
			t.Fatalf("priming call %d failed: %v", i, err)
		}
	}
	defer close(release)

	// Give the two priming goroutines a moment to actually acquire their semaphore slots
	// before the third call checks whether a slot is free.
	time.Sleep(20 * time.Millisecond)

	var thirdChCalled atomic.Bool
	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		thirdChCalled.Store(true)
		return "ch-result", nil
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	time.Sleep(20 * time.Millisecond)
	if thirdChCalled.Load() {
		t.Error("a third shadow attempt ran even though the semaphore was full")
	}
}

// ─── Latency metric ────────────────────────────────────────────────────────────────────────────

func TestRouteRead_RecordsLatencyForBothEngines(t *testing.T) {
	const surface = "latency_both_engines"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOn}})
	ctx := analytics.WithSurface(context.Background(), surface)

	chCountBefore := testutil.CollectAndCount(metrics.AnalyticsReadSeconds)
	if _, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		return "ch-result", nil
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if after := testutil.CollectAndCount(metrics.AnalyticsReadSeconds); after <= chCountBefore {
		t.Errorf("AnalyticsReadSeconds sample count did not grow: %d -> %d", chCountBefore, after)
	}
}

// ─── PULSE-236 Track F2: sample-rate gating ────────────────────────────────────────────────────

func TestShadowSampled_BoundaryValuesAreDeterministic(t *testing.T) {
	cases := []struct {
		rate float64
		want bool
	}{
		{0, false},
		{-1, false},
		{1, true},
		{2, true},
	}
	for _, tc := range cases {
		if got := shadowSampled(tc.rate); got != tc.want {
			t.Errorf("shadowSampled(%v) = %v, want %v", tc.rate, got, tc.want)
		}
	}
}

// TestShadowSampled_MidRateIsRoughlyProportionate is intentionally statistical, over a large N
// and a wide tolerance band, because shadowSampled's 0 < rate < 1 branch is a bare
// rand.Float64() < rate with no seam to make deterministic — the boundary test above already
// covers the two cases that MUST be exact (0 and 1) without touching rand at all.
func TestShadowSampled_MidRateIsRoughlyProportionate(t *testing.T) {
	const rate = 0.5
	const n = 20000
	sampled := 0
	for i := 0; i < n; i++ {
		if shadowSampled(rate) {
			sampled++
		}
	}
	got := float64(sampled) / float64(n)
	if got < 0.4 || got > 0.6 {
		t.Errorf("shadowSampled(%v) over %d trials sampled %v, want within [0.4, 0.6]", rate, n, got)
	}
}

func TestRouteRead_ModeShadow_SampleZero_SkipsClickHouseEntirely(t *testing.T) {
	const surface = "mode_shadow_sample_zero"
	// sample left at its zero value, deliberately — the resolver's own default for a surface
	// nobody has tuned a shadow sample rate for.
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	var chCalled atomic.Bool
	got, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		chCalled.Store(true)
		return "ch-result", nil
	})
	if err != nil || got != "pg-result" {
		t.Fatalf("got (%q, %v), want (\"pg-result\", nil)", got, err)
	}
	time.Sleep(50 * time.Millisecond)
	if chCalled.Load() {
		t.Error("shadow mode attempted ClickHouse with ShadowSample()==0")
	}
}

func TestRouteRead_ModeShadow_PostgresError_NeverAttemptsCompare(t *testing.T) {
	const surface = "mode_shadow_pg_error"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	var chCalled atomic.Bool
	wantErr := errors.New("postgres down")
	_, err := routeRead(ctx, pgErr(wantErr), func(context.Context) (string, error) {
		chCalled.Store(true)
		return "ch-result", nil
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	time.Sleep(50 * time.Millisecond)
	if chCalled.Load() {
		t.Error("shadow mode attempted the ClickHouse arm despite the Postgres leaf itself failing — nothing to compare against")
	}
}

// ─── PULSE-236 Track F2: the generic shadow comparison itself ─────────────────────────────────

// shadowCompareResult is a tiny struct, rather than a bare string, for the comparison tests
// below — a bare string equality collapses "equal" and "mismatch" into the same shape ShadowDiff
// already has dedicated unit tests for (chread_shadow_compare_test.go); these exercise routeRead's
// OWN wiring of ShadowDiff/ClassifyShadowDiff/AnalyticsReadCompareTotal, not ShadowDiff's rules.
type shadowCompareResult struct {
	Pageviews int
}

func TestRouteRead_ModeShadow_Compare_Equal(t *testing.T) {
	const surface = "mode_shadow_compare_equal"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	before := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "equal"))
	chDone := make(chan struct{}, 1)
	_, err := routeRead(ctx,
		func(context.Context) (shadowCompareResult, error) { return shadowCompareResult{Pageviews: 7}, nil },
		func(context.Context) (shadowCompareResult, error) {
			defer func() { chDone <- struct{}{} }()
			return shadowCompareResult{Pageviews: 7}, nil
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	waitForCounter(t, metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "equal"), before+1, "compare/equal counter")
}

func TestRouteRead_ModeShadow_Compare_Mismatch(t *testing.T) {
	const surface = "mode_shadow_compare_mismatch"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	before := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "mismatch"))
	chDone := make(chan struct{}, 1)
	_, err := routeRead(ctx,
		func(context.Context) (shadowCompareResult, error) { return shadowCompareResult{Pageviews: 7}, nil },
		func(context.Context) (shadowCompareResult, error) {
			defer func() { chDone <- struct{}{} }()
			return shadowCompareResult{Pageviews: 9}, nil
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	// shadowCompareResult implements neither ShadowSnapshotAt nor ShadowLateRowCounter, so
	// ClassifyShadowDiff's safe default applies: "mismatch", never "ingest_skew".
	waitForCounter(t, metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "mismatch"), before+1, "compare/mismatch counter")
}

func TestRouteRead_ModeShadow_Compare_ChErrorCountsAsChError(t *testing.T) {
	const surface = "mode_shadow_compare_ch_error"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	before := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "ch_error"))
	chDone := make(chan struct{}, 1)
	_, err := routeRead(ctx,
		func(context.Context) (shadowCompareResult, error) { return shadowCompareResult{Pageviews: 7}, nil },
		func(context.Context) (shadowCompareResult, error) {
			defer func() { chDone <- struct{}{} }()
			return shadowCompareResult{}, errors.New("clickhouse exploded")
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	waitForCounter(t, metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "ch_error"), before+1, "compare/ch_error counter")
}

func TestRouteRead_ModeShadow_Compare_SemaphoreFull_CountsSkippedBusy(t *testing.T) {
	const surface = "mode_shadow_compare_sem_full"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	release := make(chan struct{})
	blocking := func(context.Context) (string, error) {
		<-release
		return "x", nil
	}
	for i := 0; i < cap(chreadShadowSem); i++ {
		if _, err := routeRead(ctx, pgOK("pg-result"), blocking); err != nil {
			t.Fatalf("priming call %d failed: %v", i, err)
		}
	}
	defer close(release)
	time.Sleep(20 * time.Millisecond)

	before := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "skipped_busy"))
	if _, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		return "ch-result", nil
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "skipped_busy")); after != before+1 {
		t.Errorf("compare/skipped_busy counter = %v, want %v", after, before+1)
	}
}

// ─── PULSE-291 part B: ClassifyShadowDiff wired through routeRead's own shadow path ───────────
//
// These exercise the FULL plumbing — routeRead captures pgSnapshotAt and reads rangeEnd off ctx,
// runCHReadShadowCompare installs analytics.ShadowSkewMeta on the detached ctx it hands the
// ClickHouse arm, and the arm below fills it exactly the way a real Track A arm would
// (internal/api/dashboard_engine.go's publishShadowSkewMeta) — never ClassifyShadowDiff called
// directly (chread_shadow_compare_test.go already pins that function's own rules in isolation).

func TestRouteRead_ModeShadow_Compare_IngestSkewViaShadowSkewMeta_OpenRange(t *testing.T) {
	const surface = "mode_shadow_skew_open_range"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})

	now := time.Now()
	ctx := analytics.WithSurface(context.Background(), surface)
	ctx = analytics.WithRangeEnd(ctx, now.Add(time.Hour)) // open range: reaches past "now"

	before := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "ingest_skew"))
	chDone := make(chan struct{}, 1)
	_, err := routeRead(ctx,
		func(context.Context) (shadowCompareResult, error) { return shadowCompareResult{Pageviews: 100}, nil },
		func(chCtx context.Context) (shadowCompareResult, error) {
			defer func() { chDone <- struct{}{} }()
			if meta, ok := analytics.ShadowSkewMetaFrom(chCtx); ok {
				meta.SetCHSkew(now, func(context.Context, time.Time) (int, error) { return 3, nil })
			}
			return shadowCompareResult{Pageviews: 102}, nil // diff of 2, within 3 measured late rows
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	waitForCounter(t, metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "ingest_skew"), before+1, "compare/ingest_skew counter")
}

func TestRouteRead_ModeShadow_Compare_ClosedRangeStaysMismatchDespiteLateRows(t *testing.T) {
	const surface = "mode_shadow_skew_closed_range"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})

	now := time.Now()
	ctx := analytics.WithSurface(context.Background(), surface)
	ctx = analytics.WithRangeEnd(ctx, now.Add(-time.Hour)) // CLOSED range: already before "now"

	before := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "mismatch"))
	chDone := make(chan struct{}, 1)
	_, err := routeRead(ctx,
		func(context.Context) (shadowCompareResult, error) { return shadowCompareResult{Pageviews: 100}, nil },
		func(chCtx context.Context) (shadowCompareResult, error) {
			defer func() { chDone <- struct{}{} }()
			if meta, ok := analytics.ShadowSkewMetaFrom(chCtx); ok {
				// The SAME late-row count as the open-range test above — only the range changes.
				meta.SetCHSkew(now, func(context.Context, time.Time) (int, error) { return 3, nil })
			}
			return shadowCompareResult{Pageviews: 102}, nil
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	waitForCounter(t, metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "mismatch"), before+1, "compare/mismatch counter")
}

func TestRouteRead_ModeShadow_Compare_DiffLargerThanLateRowsStaysMismatch(t *testing.T) {
	const surface = "mode_shadow_skew_exceeds_magnitude"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})

	now := time.Now()
	ctx := analytics.WithSurface(context.Background(), surface)
	ctx = analytics.WithRangeEnd(ctx, now.Add(time.Hour)) // open range, same as the ingest_skew case

	before := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "mismatch"))
	chDone := make(chan struct{}, 1)
	_, err := routeRead(ctx,
		func(context.Context) (shadowCompareResult, error) { return shadowCompareResult{Pageviews: 100}, nil },
		func(chCtx context.Context) (shadowCompareResult, error) {
			defer func() { chDone <- struct{}{} }()
			if meta, ok := analytics.ShadowSkewMetaFrom(chCtx); ok {
				meta.SetCHSkew(now, func(context.Context, time.Time) (int, error) { return 1, nil }) // only 1 late row
			}
			return shadowCompareResult{Pageviews: 110}, nil // diff of 10 — exceeds 1 measured late row
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	waitForCounter(t, metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "mismatch"), before+1, "compare/mismatch counter")
}

// ─── PULSE-291 part A: the live-gate-busy sentinel is its own compare result, never ch_error ───

func TestRouteRead_ModeShadow_Compare_LiveGateBusy_CountsSkippedLiveBusy(t *testing.T) {
	const surface = "mode_shadow_live_gate_busy"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{surface: config.CHReadShadow}})
	ctx := analytics.WithSurface(context.Background(), surface)

	chErrorBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", "error"))
	skippedLiveBusyBefore := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "skipped_live_busy"))
	chErrorCompareBefore := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "ch_error"))

	chDone := make(chan struct{}, 1)
	_, err := routeRead(ctx, pgOK("pg-result"), func(context.Context) (string, error) {
		defer func() { chDone <- struct{}{} }()
		return "", analytics.ErrShadowLiveBusy
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-chDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow ClickHouse arm never ran")
	}
	waitForCounter(t, metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "skipped_live_busy"), skippedLiveBusyBefore+1, "compare/skipped_live_busy counter")
	// Never double-counted as a ClickHouse error of any kind — the arm never actually called
	// ClickHouse, so neither AnalyticsReadTotal's clickhouse/error cell nor the generic
	// compare/ch_error cell may move.
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", "error")); got != chErrorBefore {
		t.Errorf("AnalyticsReadTotal clickhouse/error = %v, want unchanged at %v — a gate-busy skip never attempted ClickHouse", got, chErrorBefore)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "ch_error")); got != chErrorCompareBefore {
		t.Errorf("AnalyticsReadCompareTotal ch_error = %v, want unchanged at %v", got, chErrorCompareBefore)
	}
}

// waitForCounter polls c until it reaches want, failing after 2 s. The shadow path increments its
// counters on its own goroutine AFTER the ClickHouse arm returns (runCHReadShadowCompare), so a
// test that waits only for the arm to return and then reads a counter once races that increment
// (#1001: it failed CI three times on 04-10-2026 under load). On a synchronous path the counter is
// already final and this returns at once.
func waitForCounter(t *testing.T, c prometheus.Collector, want float64, what string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := testutil.ToFloat64(c)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%s = %v, want %v", what, got, want)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitShadowIdle waits until no shadow comparison holds a chreadShadowSem slot. A shadow goroutine
// increments its counters and only THEN releases its slot (a deferred receive), so a test that has
// just seen its counter move can return while its goroutine still holds a slot for a moment. The
// semaphore is package-wide (2 slots): a test that primes it to full must start from empty, or one
// of its priming calls is itself skipped and the slot frees under it (CI pipeline 2356, 05-10-2026:
// "compare/skipped_busy counter = 1, want 2"); and any shadow test's own attempt is skipped if two
// earlier goroutines still hold both slots. installCHReadResolver calls this for every router test.
func waitShadowIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(chreadShadowSem) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("a shadow comparison from an earlier test still holds %d chreadShadowSem slot(s) after 2 s", len(chreadShadowSem))
		}
		time.Sleep(time.Millisecond)
	}
}
