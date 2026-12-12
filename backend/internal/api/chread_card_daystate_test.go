package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-338 (pulse-backend#1067): the /stats and /daily arms read only their own card from a
// cached shared build or from per-day state before any full build, and fall through to the shared
// build (sharedBuildOrDirect, unchanged) whenever that narrow read cannot answer. Proven through
// the real arms without ClickHouse: the narrow reads, the full day-state build and the client's
// availability are swapped (sharedDaystateHarness), the watermark pre-wait is a no-op, and a raw
// build would fail on the unreachable client.

type cardHarness struct {
	full      *atomic.Int32 // the shared build's full day-state merge (GetSharedBuildDaystate)
	stats     *atomic.Int32
	series    *atomic.Int32
	interval  *atomic.Value
	store     *chdash.SharedBuildStore
	router    *chread.Client
	site      *database.Site
	yesterday [2]time.Time
}

// newCardHarness wires the arms to an unreachable ClickHouse client with a shared build store,
// the full day-state merge answering fullAnswer, and the two narrow reads answering
// statsAnswer/seriesAnswer.
func newCardHarness(t *testing.T, mode string, fullAnswer *database.TodayDashboard,
	statsAnswer func() (*database.Stats, error), seriesAnswer func() ([]*database.DailyStat, error)) *cardHarness {
	t.Helper()
	h := &cardHarness{stats: &atomic.Int32{}, series: &atomic.Int32{}, interval: &atomic.Value{}}
	h.full = sharedDaystateHarness(t, mode, func() (*database.TodayDashboard, error) { return fullAnswer, nil })

	cc := daystateEngineConfig().Client
	h.store = chdash.NewSharedBuildStore()
	prevEngine := dashboardEngineConfig()
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "on", Client: cc, SharedBuilds: h.store})
	t.Cleanup(func() { SetDashboardEngineConfig(prevEngine) })
	h.router = chread.NewClient(chread.Config{Client: cc})

	origStats, origSeries := statsDaystate, seriesDaystate
	statsDaystate = func(context.Context, *chdash.Client, database.TodaySinglePassInput, string) (*database.Stats, error) {
		h.stats.Add(1)
		return statsAnswer()
	}
	seriesDaystate = func(_ context.Context, _ *chdash.Client, _ database.TodaySinglePassInput, interval, _ string) ([]*database.DailyStat, error) {
		h.series.Add(1)
		h.interval.Store(interval)
		return seriesAnswer()
	}
	t.Cleanup(func() { statsDaystate, seriesDaystate = origStats, origSeries })

	h.site = &database.Site{ID: "00000000-0000-0000-0000-00000000c338", Timezone: "Asia/Tbilisi"}
	loc, err := time.LoadLocation(h.site.Timezone)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	h.yesterday = [2]time.Time{today.AddDate(0, 0, -1), today}
	return h
}

func cardCount(card, outcome string) float64 {
	return testutil.ToFloat64(metrics.DaystateCardReadTotal.WithLabelValues(card, outcome))
}

// TestStatsArmReadsTheHeadlineAloneFromDaystate: a closed day's /stats is the narrow headline
// read; the full merge of every card group never runs.
//
// Mutation: remove the narrowCardRead call from chStatsArm and the full merge runs (full = 1,
// stats = 0).
func TestStatsArmReadsTheHeadlineAloneFromDaystate(t *testing.T) {
	want := &database.Stats{Pageviews: 338}
	h := newCardHarness(t, "on", &database.TodayDashboard{Stats: &database.Stats{Pageviews: 1}},
		func() (*database.Stats, error) { return want, nil }, nil)
	before := cardCount("stats", "served_state")

	got, err := chStatsArm(h.router, h.site, h.site.ID, h.yesterday[0], h.yesterday[1], database.PageFilters{})(context.Background())
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got != want {
		t.Fatalf("stats = %+v, want the narrow read's answer", got)
	}
	if h.stats.Load() != 1 || h.full.Load() != 0 {
		t.Fatalf("narrow reads = %d, full merges = %d; want 1 and 0", h.stats.Load(), h.full.Load())
	}
	if d := cardCount("stats", "served_state") - before; d != 1 {
		t.Fatalf("served_state delta = %v, want 1", d)
	}
}

// TestSeriesArmReadsOneGrainAloneFromDaystate: /daily asks the narrow read for exactly its own
// interval, for both grains.
//
// Mutation: pass a fixed "day" (or the shape's "day") to seriesDaystate from chSeriesArm and the
// hour case fails.
func TestSeriesArmReadsOneGrainAloneFromDaystate(t *testing.T) {
	for _, interval := range []string{"hour", "day"} {
		t.Run(interval, func(t *testing.T) {
			want := []*database.DailyStat{{Pageviews: 7}}
			h := newCardHarness(t, "on", &database.TodayDashboard{}, nil,
				func() ([]*database.DailyStat, error) { return want, nil })

			got, err := chSeriesArm(h.router, h.site, h.site.ID, h.yesterday[0], h.yesterday[1], interval, database.PageFilters{})(context.Background())
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if len(got) != 1 || got[0] != want[0] {
				t.Fatalf("series = %v, want the narrow read's answer", got)
			}
			if h.series.Load() != 1 || h.full.Load() != 0 {
				t.Fatalf("narrow reads = %d, full merges = %d; want 1 and 0", h.series.Load(), h.full.Load())
			}
			if got := h.interval.Load(); got != interval {
				t.Fatalf("narrow read asked for %v, want %s", got, interval)
			}
		})
	}
}

// TestCardArmsUseACachedSharedBuildFirst: a live shared build for the same key answers both arms
// with no read at all, so a card read beside a dashboard view still shares its numbers.
//
// Mutation: drop the Peek branch from narrowCardRead and the narrow reads run (stats/series = 1).
func TestCardArmsUseACachedSharedBuildFirst(t *testing.T) {
	cached := &database.TodayDashboard{Stats: &database.Stats{Pageviews: 99},
		SeriesHour: []*database.DailyStat{{Pageviews: 3}}, SeriesDay: []*database.DailyStat{{Pageviews: 99}}}
	h := newCardHarness(t, "on", &database.TodayDashboard{},
		func() (*database.Stats, error) { return &database.Stats{}, nil },
		func() ([]*database.DailyStat, error) { return nil, nil })

	in := buildTodaySinglePassInputForCH(h.site, h.site.ID, h.yesterday[0], h.yesterday[1], "", 1, false)
	key := chdash.NewSharedBuildKey(h.site.ID, in.StartDate, in.EndDate, cache.FilterHash(nil), false)
	if _, err := h.store.GetOrBuild(context.Background(), key, 0, false, false,
		func(context.Context, int) (chdash.BuildResult, error) { return chdash.BuildResult{Dash: cached}, nil }); err != nil {
		t.Fatal(err)
	}
	beforeStats, beforeSeries := cardCount("stats", "cached_build"), cardCount("series", "cached_build")

	stats, err := chStatsArm(h.router, h.site, h.site.ID, h.yesterday[0], h.yesterday[1], database.PageFilters{})(context.Background())
	if err != nil || stats != cached.Stats {
		t.Fatalf("stats = %+v, %v; want the cached build's", stats, err)
	}
	series, err := chSeriesArm(h.router, h.site, h.site.ID, h.yesterday[0], h.yesterday[1], "hour", database.PageFilters{})(context.Background())
	if err != nil || len(series) != 1 || series[0] != cached.SeriesHour[0] {
		t.Fatalf("series = %v, %v; want the cached build's hour grain", series, err)
	}
	if h.stats.Load()+h.series.Load()+h.full.Load() != 0 {
		t.Fatalf("reads ran: narrow stats %d, narrow series %d, full %d; want none", h.stats.Load(), h.series.Load(), h.full.Load())
	}
	if cardCount("stats", "cached_build")-beforeStats != 1 || cardCount("series", "cached_build")-beforeSeries != 1 {
		t.Fatal("cached_build was not counted once per card")
	}
}

// TestCardArmsFallThroughToTheSharedBuild: an ineligible day and any other day-state error both
// run the shared build exactly as before (its full day-state merge answers here), each counted
// under its own outcome, and neither reaches the caller.
//
// Mutation: return the narrow read's error from narrowCardRead (or ok=true on an error) and the
// arm fails or returns nil.
func TestCardArmsFallThroughToTheSharedBuild(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome string
	}{
		{"ineligible", chdash.ErrDaystateIneligible, "fallback_ineligible"},
		{"error", errors.New("boom"), "fallback_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := &database.TodayDashboard{Stats: &database.Stats{Pageviews: 5}}
			h := newCardHarness(t, "on", full, func() (*database.Stats, error) { return nil, tc.err }, nil)
			before := cardCount("stats", tc.outcome)

			got, err := chStatsArm(h.router, h.site, h.site.ID, h.yesterday[0], h.yesterday[1], database.PageFilters{})(context.Background())
			if err != nil {
				t.Fatalf("err = %v, want the shared build's answer", err)
			}
			if got != full.Stats {
				t.Fatalf("stats = %+v, want the shared build's", got)
			}
			if h.stats.Load() != 1 || h.full.Load() != 1 {
				t.Fatalf("narrow reads = %d, full merges = %d; want 1 and 1", h.stats.Load(), h.full.Load())
			}
			if d := cardCount("stats", tc.outcome) - before; d != 1 {
				t.Fatalf("%s delta = %v, want 1", tc.outcome, d)
			}
		})
	}
}

// TestCardArmsNeverTryTheNarrowReadOutsideItsShape: filtered, today alone with DAYSTATE_OPEN_DAY
// off, a non-"on" mode and a shadow comparison never reach the narrow read. (Today alone with the
// open day on DOES — PULSE-349, TestCardArmsTryTheNarrowReadForTodayWithOpenDayState.)
//
// Mutation: drop the daystateRangeShapeOK call, the mode check or the shadow check from
// narrowCardRead and the matching case fails.
func TestCardArmsNeverTryTheNarrowReadOutsideItsShape(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		today   bool
		shadow  bool
		filters []database.DimensionFilter
		// openDayOff runs the case with DAYSTATE_OPEN_DAY off (the harness turns it on).
		openDayOff bool
	}{
		{name: "filtered", mode: "on", filters: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}},
		{name: "today alone, open day off", mode: "on", today: true, openDayOff: true},
		{name: "mode shadow", mode: "shadow"},
		{name: "mode off", mode: "off"},
		{name: "shadow comparison", mode: "on", shadow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCardHarness(t, tc.mode, &database.TodayDashboard{Stats: &database.Stats{}},
				func() (*database.Stats, error) { return &database.Stats{}, nil }, nil)
			if tc.openDayOff {
				cfg := daystateEngineConfig()
				cfg.OpenDayMode = "off"
				SetDaystateEngineConfig(cfg)
			}
			start, end := h.yesterday[0], h.yesterday[1]
			if tc.today {
				start, end = h.yesterday[1], h.yesterday[1].AddDate(0, 0, 1)
			}
			ctx := context.Background()
			if tc.shadow {
				ctx = analytics.MarkShadowRead(ctx)
			}
			_, _ = chStatsArm(h.router, h.site, h.site.ID, start, end, database.PageFilters{Dimensions: tc.filters})(ctx)
			if n := h.stats.Load(); n != 0 {
				t.Fatalf("narrow reads = %d, want 0", n)
			}
		})
	}
}

// TestCardArmsTryTheNarrowReadForTodayWithOpenDayState (PULSE-349): with DAYSTATE_OPEN_DAY on,
// Today alone is a card shape per-day state answers — /stats reads the headline from the open
// day's state instead of running the raw build for Today.
//
// Mutation: make daystateCardRangeShapeOK refuse Today alone regardless of the open-day mode (the
// previous rule) and the narrow read count is 0.
func TestCardArmsTryTheNarrowReadForTodayWithOpenDayState(t *testing.T) {
	h := newCardHarness(t, "on", &database.TodayDashboard{Stats: &database.Stats{}},
		func() (*database.Stats, error) { return &database.Stats{Pageviews: 3}, nil }, nil)
	start, end := h.yesterday[1], h.yesterday[1].AddDate(0, 0, 1)
	got, err := chStatsArm(h.router, h.site, h.site.ID, start, end, database.PageFilters{})(context.Background())
	if err != nil {
		t.Fatalf("today: %v", err)
	}
	if n := h.stats.Load(); n != 1 {
		t.Fatalf("narrow reads = %d, want 1 (Today alone from the open day's state)", n)
	}
	if got == nil || got.Pageviews != 3 {
		t.Fatalf("stats = %+v, want the state answer (pageviews 3)", got)
	}
}
