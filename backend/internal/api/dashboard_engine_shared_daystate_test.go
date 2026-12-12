package api

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-331 (pulse-backend#1056): the card readers' shared build answers multi-day ranges from
// per-day state first, and falls through to the raw build whenever state cannot answer. These
// tests prove the routing without ClickHouse: the day-state attempt and the client's availability
// are swapped, the raw build runs against an unreachable ClickHouse (so "the raw build ran" is
// observable as a dial error), and the watermark pre-wait is a no-op.

// sharedDaystateHarness installs the swaps and returns the stub's call counter.
func sharedDaystateHarness(t *testing.T, mode string, answer func() (*database.TodayDashboard, error)) *atomic.Int32 {
	t.Helper()
	cergResetLiveGate()
	t.Cleanup(cergResetLiveGate)
	// Production's DASHBOARD_CH_MAX_RANGE (745 h): seven closed days are inside it, so a failed
	// state read there is observable as the raw build running (PULSE-346: over the cap the raw
	// build never runs, which a shorter cap here would silently turn every seven-day case into).
	SetDashboardCHGateConfig(745*time.Hour, 2, time.Second)

	cc := newUnreachableCHClient(t)
	prevCfg := daystateEngineConfig()
	SetDaystateEngineConfig(DaystateEngineConfig{Mode: mode, OpenDayMode: "on", Client: cc})
	daystateStubSnapshotAt = time.Now().Add(-10 * time.Second).Truncate(time.Second)
	t.Cleanup(func() { SetDaystateEngineConfig(prevCfg) })

	origAvail := sharedBuildDaystateAvailable
	sharedBuildDaystateAvailable = func(*chdash.Client) bool { return true }
	t.Cleanup(func() { sharedBuildDaystateAvailable = origAvail })

	origWait := dashboardCHPreWait
	dashboardCHPreWait = func(context.Context, *chdash.Client, time.Time, time.Duration) error { return nil }
	t.Cleanup(func() { dashboardCHPreWait = origWait })

	calls := &atomic.Int32{}
	origDS := sharedBuildDaystate
	sharedBuildDaystate = func(_ context.Context, _ *chdash.Client, in database.TodaySinglePassInput, _ string) (*chdash.DaystateResult, error) {
		calls.Add(1)
		lastDaystateInput = in
		dash, err := answer()
		if err != nil {
			return nil, err
		}
		return &chdash.DaystateResult{Dash: dash, SnapshotAt: daystateStubSnapshotAt}, nil
	}
	t.Cleanup(func() { sharedBuildDaystate = origDS })
	return calls
}

// daystateStubSnapshotAt is the pinned snapshot the stubbed day-state attempt reports, set by each
// sharedDaystateHarness: ten seconds in the past, so a test can tell it from the instant a build
// finished, and inside every shared-build TTL, as an eligible state answer always is in production
// (a clean day carries the CDC watermark; a stale-but-allowed one is at most 60 s old for the open
// day, 5 min for a closed one). Since PULSE-349 an entry expires ttl after its own snapshot, so the
// hour-old stub this used to be could never be served from the shared cache at all.
var daystateStubSnapshotAt time.Time

// lastDaystateInput is the input the stubbed day-state attempt last received.
var lastDaystateInput database.TodaySinglePassInput

// sevenClosedDays is a range that per-day state may answer: seven site-local days ending
// yesterday, in a real zone.
func sevenClosedDays(t *testing.T, siteID string) database.TodaySinglePassInput {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	return database.TodaySinglePassInput{SiteID: siteID, StartDate: today.AddDate(0, 0, -7), EndDate: today,
		Timezone: "Asia/Tbilisi", Loc: loc, Limit: 10}
}

func callShared(t *testing.T, in database.TodaySinglePassInput, filter *CompiledDashboardFilter, filters []database.DimensionFilter, live bool, source sharedBuildSource) (*chdash.SharedBuild, error) {
	t.Helper()
	cc := daystateEngineConfig().Client
	return sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, cc, in.SiteID, in, time.Now(), time.Second, filter, database.PageFilters{Dimensions: filters}, live, source)
}

// TestSharedBuildCardReadersAnswerFromDaystate: a multi-day, unfiltered card read is answered by
// per-day state, and the raw build never runs (it would fail on the unreachable ClickHouse).
//
// Mutation: drop the sharedBuildFromDaystate call from sharedBuildOrDirect's build and this fails
// with the raw build's dial error.
func TestSharedBuildCardReadersAnswerFromDaystate(t *testing.T) {
	want := &database.TodayDashboard{Stats: &database.Stats{Pageviews: 42},
		SeriesHour: []*database.DailyStat{{Pageviews: 1}}, SeriesDay: []*database.DailyStat{{Pageviews: 42}}}
	calls := sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return want, nil })
	before := testutil.ToFloat64(metrics.DaystateSharedBuildTotal.WithLabelValues("served_state"))

	sb, err := callShared(t, sevenClosedDays(t, "00000000-0000-0000-0000-00000000c331"), nil, nil, false, sharedBuildDaystateFirst)
	if err != nil {
		t.Fatalf("err = %v, want the day-state answer", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("day-state attempts = %d, want 1", calls.Load())
	}
	if sb.Dash != want {
		t.Fatal("the shared build does not carry the day-state answer")
	}
	if got := sb.SeriesForInterval("hour"); len(got) != 1 || got[0].Pageviews != 1 {
		t.Fatalf("SeriesForInterval(hour) = %v, want the day-state hour series", got)
	}
	if d := testutil.ToFloat64(metrics.DaystateSharedBuildTotal.WithLabelValues("served_state")) - before; d != 1 {
		t.Fatalf("served_state delta = %v, want 1", d)
	}
}

// TestSharedBuildFallsThroughToTheRawBuildWhenStateCannotAnswer: ErrDaystateIneligible and any
// other day-state error both run the raw build (observable here as its dial error), each counted
// under its own outcome, and neither is returned as the caller's error.
func TestSharedBuildFallsThroughToTheRawBuildWhenStateCannotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome string
	}{
		{"ineligible", chdash.ErrDaystateIneligible, "fallback_ineligible"},
		{"error", errors.New("boom"), "fallback_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return nil, tc.err })
			before := testutil.ToFloat64(metrics.DaystateSharedBuildTotal.WithLabelValues(tc.outcome))

			_, err := callShared(t, sevenClosedDays(t, "00000000-0000-0000-0000-00000000c332"), nil, nil, false, sharedBuildDaystateFirst)
			if calls.Load() != 1 {
				t.Fatalf("day-state attempts = %d, want 1", calls.Load())
			}
			if err == nil {
				t.Fatal("no error: the raw build did not run (it must fail on the unreachable ClickHouse)")
			}
			if errors.Is(err, tc.err) {
				t.Fatalf("err = %v: the day-state error reached the caller instead of the raw build running", err)
			}
			if d := testutil.ToFloat64(metrics.DaystateSharedBuildTotal.WithLabelValues(tc.outcome)) - before; d != 1 {
				t.Fatalf("%s delta = %v, want 1", tc.outcome, d)
			}
		})
	}
}

// TestSharedBuildNeverTriesDaystateOutsideItsShape: every shape the dashboard's own rule keeps off
// per-day state, plus the dashboard route's raw path and a non-"on" mode, goes straight to the raw
// build without a day-state attempt.
//
// Mutation: drop `source == sharedBuildDaystateFirst` (or `!live`) from sharedBuildOrDirect's
// condition, or the mode check in sharedBuildFromDaystate, and the matching case fails.
func TestSharedBuildNeverTriesDaystateOutsideItsShape(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Tbilisi")
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	for _, tc := range []struct {
		name    string
		mode    string
		in      func(database.TodaySinglePassInput) database.TodaySinglePassInput
		filter  *CompiledDashboardFilter
		filters []database.DimensionFilter
		live    bool
		source  sharedBuildSource
		// openDayOff runs the case with DAYSTATE_OPEN_DAY off (the harness turns it on).
		openDayOff bool
	}{
		{name: "dashboard route raw path", mode: "on", source: sharedBuildRawOnly},
		{name: "live minutes view", mode: "on", live: true, source: sharedBuildDaystateFirst},
		{name: "filtered", mode: "on", filter: &CompiledDashboardFilter{Where: "1"},
			filters: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}, source: sharedBuildDaystateFirst},
		// PULSE-349: Today alone IS tried when DAYSTATE_OPEN_DAY is on (the harness's default);
		// with it off, never.
		{name: "today alone, open day off", mode: "on", source: sharedBuildDaystateFirst, openDayOff: true,
			in: func(in database.TodaySinglePassInput) database.TodaySinglePassInput {
				in.StartDate, in.EndDate = today, today.AddDate(0, 0, 1)
				return in
			}},
		{name: "mode shadow", mode: "shadow", source: sharedBuildDaystateFirst},
		{name: "mode off", mode: "off", source: sharedBuildDaystateFirst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := sharedDaystateHarness(t, tc.mode, func() (*database.TodayDashboard, error) {
				return &database.TodayDashboard{}, nil
			})
			if tc.openDayOff {
				cfg := daystateEngineConfig()
				cfg.OpenDayMode = "off"
				SetDaystateEngineConfig(cfg)
			}
			in := sevenClosedDays(t, "00000000-0000-0000-0000-00000000c333")
			if tc.in != nil {
				in = tc.in(in)
			}
			_, _ = callShared(t, in, tc.filter, tc.filters, tc.live, tc.source)
			if n := calls.Load(); n != 0 {
				t.Fatalf("day-state attempts = %d, want 0", n)
			}
		})
	}
}

// TestSharedBuildDaystateSkipsAnUnavailableClient: a client believed unreachable is never asked,
// and the dashboard route's fallback_unavailable counter is not touched by this path.
func TestSharedBuildDaystateSkipsAnUnavailableClient(t *testing.T) {
	calls := sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
	sharedBuildDaystateAvailable = func(*chdash.Client) bool { return false }
	before := testutil.ToFloat64(metrics.DaystateReadTotal.WithLabelValues("fallback_unavailable"))

	_, _ = callShared(t, sevenClosedDays(t, "00000000-0000-0000-0000-00000000c334"), nil, nil, false, sharedBuildDaystateFirst)
	if n := calls.Load(); n != 0 {
		t.Fatalf("day-state attempts = %d, want 0", n)
	}
	if d := testutil.ToFloat64(metrics.DaystateReadTotal.WithLabelValues("fallback_unavailable")) - before; d != 0 {
		t.Fatalf("pulse_daystate_read_total{fallback_unavailable} moved by %v; that counter is the dashboard route's", d)
	}
}

// TestSharedBuildDaystateNeverMergesWithAZeroLimit: the series arm asks with limit 0, and the
// day-state dimension merge reads 0 as "merge every value". Without a SharedBuildStore (which
// floors every build) the attempt must still be made at the shared build's own floor.
//
// Mutation: drop the floor in sharedBuildFromDaystate and the stub receives Limit 0.
func TestSharedBuildDaystateNeverMergesWithAZeroLimit(t *testing.T) {
	sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
	in := sevenClosedDays(t, "00000000-0000-0000-0000-00000000c335")
	in.Limit, in.CountryLimit = 0, 0

	if _, err := callShared(t, in, nil, nil, false, sharedBuildDaystateFirst); err != nil {
		t.Fatalf("err = %v", err)
	}
	if lastDaystateInput.Limit != chdash.SharedBuildListLimit || lastDaystateInput.CountryLimit != chdash.SharedBuildListLimit {
		t.Fatalf("day-state attempt ran at Limit=%d CountryLimit=%d, want both %d",
			lastDaystateInput.Limit, lastDaystateInput.CountryLimit, chdash.SharedBuildListLimit)
	}
}

// TestSharedBuildCarriesTheDaystateSnapshotAndSource (PULSE-338): a shared build answered from
// per-day state carries the merge's pinned snapshot and FromDaystate, with and without a store,
// so the dashboard route's Redis compare-and-set sees when the data is known complete, never the
// instant the merge returned.
//
// Mutation: return the day-state Dash without its SnapshotAt from sharedBuildFromDaystate and the
// snapshot check fails; drop FromDaystate and the source check fails.
func TestSharedBuildCarriesTheDaystateSnapshotAndSource(t *testing.T) {
	for _, withStore := range []bool{false, true} {
		t.Run(fmt.Sprintf("store=%v", withStore), func(t *testing.T) {
			sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
			cfg := DashboardEngineConfig{}
			if withStore {
				cfg.SharedBuilds = chdash.NewSharedBuildStore()
			}
			in := sevenClosedDays(t, "00000000-0000-0000-0000-00000000c338")
			sb, err := sharedBuildOrDirect(context.Background(), cfg, daystateEngineConfig().Client, in.SiteID, in, time.Now(), time.Second, nil, database.PageFilters{}, false, sharedBuildDaystateFirst)
			if err != nil {
				t.Fatalf("sharedBuildOrDirect: %v", err)
			}
			if !sb.FromDaystate {
				t.Fatal("FromDaystate = false, want true for a build answered from per-day state")
			}
			if !sb.SnapshotAt.Equal(daystateStubSnapshotAt) {
				t.Fatalf("SnapshotAt = %s, want the merge's pinned %s", sb.SnapshotAt, daystateStubSnapshotAt)
			}
		})
	}
}

// TestDashboardRouteJoinsTheCardReadersDaystateBuild (PULSE-338): the dashboard route's day-state
// branch (buildDashboardOnce → buildDashboardViaClickHouse, sharedBuildDaystateFirst, its own
// limit and interval, no filters, not live) and the card readers of the same range (the stats arm
// at limit 1 and no interval, a list arm at the shared floor) reach ONE build: one day-state merge
// per pod instead of one for the route and one for the cards. The route's response then reads its
// own grain and its own limit back from that build.
//
// Mutation: give the route's call a different key (live=true, or the request's filters hash of a
// non-empty list) or keep buildDashboardViaDaystate as the route's path and the attempt count is 2.
func TestDashboardRouteJoinsTheCardReadersDaystateBuild(t *testing.T) {
	rows := func(n int) []*database.TopPage {
		out := make([]*database.TopPage, n)
		for i := range out {
			out[i] = &database.TopPage{Path: fmt.Sprintf("/p/%d", i), Pageviews: n - i}
		}
		return out
	}
	day := []*database.DailyStat{{Pageviews: 7}}
	hour := []*database.DailyStat{{Pageviews: 1}, {Pageviews: 6}}
	calls := sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) {
		return &database.TodayDashboard{Stats: &database.Stats{Pageviews: 7}, TopPages: rows(40), DailyStats: day, SeriesDay: day, SeriesHour: hour}, nil
	})
	cfg := DashboardEngineConfig{SharedBuilds: chdash.NewSharedBuildStore()}
	cc := daystateEngineConfig().Client
	base := sevenClosedDays(t, "00000000-0000-0000-0000-00000000c339")

	route := base
	route.Interval, route.Limit = "day", 10
	stats := base
	stats.Interval, stats.Limit = "", 1
	list := base
	list.Interval, list.Limit = "", chdash.SharedBuildListLimit

	var routeSB *chdash.SharedBuild
	for i, c := range []struct {
		in      database.TodaySinglePassInput
		filters []database.DimensionFilter
	}{{route, []database.DimensionFilter{}}, {stats, nil}, {list, nil}} {
		sb, err := sharedBuildOrDirect(context.Background(), cfg, cc, c.in.SiteID, c.in, time.Now(), time.Second, nil, database.PageFilters{Dimensions: c.filters}, false, sharedBuildDaystateFirst)
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if i == 0 {
			routeSB = sb
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("day-state merges = %d, want 1 shared by the route and the cards", n)
	}
	resp := assembleCHDashboardResponse(&DashboardResponse{}, routeSB, route.Interval, route.Limit, 3, nil)
	if len(resp.TopPages) != 10 || resp.TopPages[0].Path != "/p/0" {
		t.Fatalf("route TopPages = %d rows (first %v), want the build's first 10", len(resp.TopPages), resp.TopPages)
	}
	if len(resp.DailyStats) != 1 || resp.DailyStats[0].Pageviews != 7 {
		t.Fatalf("route DailyStats = %v, want the day series", resp.DailyStats)
	}
	hourResp := assembleCHDashboardResponse(&DashboardResponse{}, routeSB, "hour", route.Limit, 3, nil)
	if len(hourResp.DailyStats) != 2 {
		t.Fatalf("hour-grain DailyStats = %v, want the hour series", hourResp.DailyStats)
	}
}

// TestDashboardDaystateSharesBuildGate (PULSE-338, PULSE-346): the route joins the shared build
// only where the card readers' own path would reach it — a store and the ClickHouse engine on and
// reachable for the site — and keeps its own merge everywhere else. Any range: over
// DASHBOARD_CH_MAX_RANGE the shared build answers from per-day state or not at all.
func TestDashboardDaystateSharesBuildGate(t *testing.T) {
	origAvail := sharedBuildDaystateAvailable
	t.Cleanup(func() { sharedBuildDaystateAvailable = origAvail })
	available := true
	sharedBuildDaystateAvailable = func(c *chdash.Client) bool { return c != nil && available }

	cc := newUnreachableCHClient(t)
	site := "00000000-0000-0000-0000-00000000c340"
	ok := DashboardEngineConfig{Mode: "clickhouse", Client: cc, SharedBuilds: chdash.NewSharedBuildStore()}
	for _, tc := range []struct {
		name  string
		cfg   func(DashboardEngineConfig) DashboardEngineConfig
		avail bool
		want  bool
	}{
		{"eligible", nil, true, true},
		{"no store", func(c DashboardEngineConfig) DashboardEngineConfig { c.SharedBuilds = nil; return c }, true, false},
		{"engine postgres", func(c DashboardEngineConfig) DashboardEngineConfig { c.Mode = "postgres"; return c }, true, false},
		{"engine shadow", func(c DashboardEngineConfig) DashboardEngineConfig { c.Mode = "shadow"; return c }, true, false},
		{"no client", func(c DashboardEngineConfig) DashboardEngineConfig { c.Client = nil; return c }, true, false},
		{"client unavailable", nil, false, false},
		{"site not allow-listed", func(c DashboardEngineConfig) DashboardEngineConfig {
			c.Sites = map[string]bool{"other": true}
			return c
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ok
			if tc.cfg != nil {
				cfg = tc.cfg(cfg)
			}
			available = tc.avail
			if got := dashboardDaystateSharesBuild(cfg, site); got != tc.want {
				t.Fatalf("dashboardDaystateSharesBuild = %v, want %v", got, tc.want)
			}
		})
	}
}

// fortyClosedDays is a range over DASHBOARD_CH_MAX_RANGE (745 h) that per-day state may answer:
// forty site-local days ending yesterday.
func fortyClosedDays(t *testing.T, siteID string) database.TodaySinglePassInput {
	t.Helper()
	in := sevenClosedDays(t, siteID)
	in.StartDate = in.EndDate.AddDate(0, 0, -40)
	return in
}

// TestSharedBuildOverTheRangeCapIsStateOrNothing (PULSE-346): a shared build over
// DASHBOARD_CH_MAX_RANGE is served from per-day state, and when state cannot answer it the build
// fails with errSharedBuildOverRange and the raw build never runs (with an unreachable ClickHouse a
// raw attempt would surface as a dial error instead). Inside the cap the raw build still runs.
//
// Mutation: drop the chStatsRangeEligible check from sharedBuildOrDirect's build and the
// "state cannot answer" case fails with the raw build's dial error.
func TestSharedBuildOverTheRangeCapIsStateOrNothing(t *testing.T) {
	want := &database.TodayDashboard{Stats: &database.Stats{Pageviews: 40}}

	calls := sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return want, nil })
	sb, err := callShared(t, fortyClosedDays(t, "00000000-0000-0000-0000-00000000c346"), nil, nil, false, sharedBuildDaystateFirst)
	if err != nil || sb.Dash != want || !sb.FromDaystate {
		t.Fatalf("over the cap, state answers: sb=%v err=%v, want the state answer", sb, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("day-state attempts = %d, want 1", calls.Load())
	}

	for _, stateErr := range []error{chdash.ErrDaystateIneligible, errors.New("boom")} {
		sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return nil, stateErr })
		_, err = callShared(t, fortyClosedDays(t, "00000000-0000-0000-0000-00000000c347"), nil, nil, false, sharedBuildDaystateFirst)
		if !errors.Is(err, errSharedBuildOverRange) {
			t.Fatalf("over the cap, state fails with %v: err = %v, want errSharedBuildOverRange (no raw build)", stateErr, err)
		}
	}

	sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return nil, chdash.ErrDaystateIneligible })
	_, err = callShared(t, sevenClosedDays(t, "00000000-0000-0000-0000-00000000c348"), nil, nil, false, sharedBuildDaystateFirst)
	if err == nil || errors.Is(err, errSharedBuildOverRange) {
		t.Fatalf("inside the cap, state fails: err = %v, want the raw build's own error", err)
	}
}

// TestOverRangeDaystateEligible (PULSE-346): which card reads over DASHBOARD_CH_MAX_RANGE are
// admitted to ClickHouse — exactly the unfiltered, whole-day ranges per-day state may answer, with
// DASHBOARD_CH_DAYSTATE "on" — and that a range inside the cap is left to the ordinary gate.
func TestOverRangeDaystateEligible(t *testing.T) {
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-00000000c349")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-00000000c349")
	filtered := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
	for _, tc := range []struct {
		name       string
		mode       string
		start, end time.Time
		filters    []database.DimensionFilter
		noLoc      bool
		want       bool
	}{
		{name: "forty whole days", mode: "on", start: forty.StartDate, end: forty.EndDate, want: true},
		{name: "inside the cap", mode: "on", start: seven.StartDate, end: seven.EndDate, want: false},
		{name: "filtered", mode: "on", start: forty.StartDate, end: forty.EndDate, filters: filtered, want: false},
		{name: "starts mid-day", mode: "on", start: forty.StartDate.Add(3 * time.Hour), end: forty.EndDate, want: false},
		{name: "no location", mode: "on", start: forty.StartDate, end: forty.EndDate, noLoc: true, want: false},
		{name: "mode shadow", mode: "shadow", start: forty.StartDate, end: forty.EndDate, want: false},
		{name: "mode off", mode: "off", start: forty.StartDate, end: forty.EndDate, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedDaystateHarness(t, tc.mode, func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
			loc := forty.Loc
			if tc.noLoc {
				loc = nil
			}
			if got := chOverRangeDaystateEligible(tc.start, tc.end, database.PageFilters{Dimensions: tc.filters}, loc); got != tc.want {
				t.Fatalf("chOverRangeDaystateEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDashboardDaystateShareRangeOK (PULSE-338 review): inside DASHBOARD_CH_MAX_RANGE the route
// joins only a range the list/series/goals arms would send to ClickHouse themselves
// (chDashboardRangeEligible); over it any range may join, because the flight is per-day state or
// nothing there. The gate itself is covered by TestDashboardRangeEligibilityGate.
//
// Mutation: drop the over-cap short-circuit (return chDashboardRangeEligible alone, or
// chStatsRangeEligible alone as the first cut did) and both over-cap cases fail.
func TestDashboardDaystateShareRangeOK(t *testing.T) {
	sevenDays := sevenClosedDays(t, "00000000-0000-0000-0000-00000000c350")
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-00000000c350")
	prev := dashboardCHGateConfigSnapshot()
	t.Cleanup(func() {
		dashboardCHGateMu.Lock()
		dashboardCHGateCfg = prev
		dashboardCHGateMu.Unlock()
	})

	SetDashboardCHGateConfig(745*time.Hour, 2, time.Second)
	if !dashboardDaystateShareRangeOK(context.Background(), nil, "s", sevenDays.StartDate, sevenDays.EndDate) {
		t.Fatal("inside the cap: want the route to join")
	}
	SetDashboardCHGateConfig(745*time.Hour, 2, time.Second)
	if !dashboardDaystateShareRangeOK(context.Background(), nil, "s", forty.StartDate, forty.EndDate) {
		t.Fatal("over the cap: want the route to join (state or nothing)")
	}
	SetDashboardCHGateConfig(24*time.Hour, 2, time.Second)
	if !dashboardDaystateShareRangeOK(context.Background(), nil, "s", sevenDays.StartDate, sevenDays.EndDate) {
		t.Fatal("over a 24 h cap: want the route to join (state or nothing)")
	}
}

// TestUncachedSharedBuildKeepsANewerDaystatePin (PULSE-338 review): without a SharedBuildStore, a
// day-state build's pinned snapshot is kept even when it is NEWER than the request's own instant
// (the watermark moved on while the build waited for it), exactly as GetOrBuild keeps it; only a
// pin after the build finished is clamped.
//
// Mutation: clamp the uncached path to the request instant (`if res.SnapshotAt.Before(snapshotAt)`)
// and the newer pin is discarded.
func TestUncachedSharedBuildKeepsANewerDaystatePin(t *testing.T) {
	sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
	requestAt := time.Now().Add(-10 * time.Second)
	pinned := time.Now().Add(-2 * time.Second)
	orig := sharedBuildDaystate
	t.Cleanup(func() { sharedBuildDaystate = orig })
	sharedBuildDaystate = func(context.Context, *chdash.Client, database.TodaySinglePassInput, string) (*chdash.DaystateResult, error) {
		return &chdash.DaystateResult{Dash: &database.TodayDashboard{}, SnapshotAt: pinned}, nil
	}
	in := sevenClosedDays(t, "00000000-0000-0000-0000-00000000c351")
	sb, err := sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, daystateEngineConfig().Client, in.SiteID, in, requestAt, time.Second, nil, database.PageFilters{}, false, sharedBuildDaystateFirst)
	if err != nil {
		t.Fatalf("sharedBuildOrDirect: %v", err)
	}
	if !sb.SnapshotAt.Equal(pinned) {
		t.Fatalf("SnapshotAt = %s, want the newer pin %s (request instant %s)", sb.SnapshotAt, pinned, requestAt)
	}
}

// TestCardShapeAdmitsTodayAloneOnlyWithOpenDayState (PULSE-349): the card readers' shape rule
// admits Today by itself when DAYSTATE_OPEN_DAY is "on" (the open day's state is kept within the
// 60 s envelope), and refuses it when "off"; the dashboard route's rule still refuses Today alone.
//
// Mutation: pass openDayMode=="on" as false in daystateCardRangeShapeOK and the "on" case fails;
// make daystateRangeShapeOK allow Today alone and the dashboard-route case fails.
func TestCardShapeAdmitsTodayAloneOnlyWithOpenDayState(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	end := today.AddDate(0, 0, 1).Add(-time.Microsecond)
	if !daystateCardRangeShapeOK(database.PageFilters{}, "hour", today, end, loc, "on") {
		t.Fatal("Today alone with DAYSTATE_OPEN_DAY on: want admitted for card reads")
	}
	if daystateCardRangeShapeOK(database.PageFilters{}, "hour", today, end, loc, "off") {
		t.Fatal("Today alone with DAYSTATE_OPEN_DAY off: want refused")
	}
	if daystateRangeShapeOK(database.PageFilters{}, true, "hour", today, end, loc) {
		t.Fatal("dashboard route: Today alone must stay refused")
	}
	filtered := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"GE"}}}
	if daystateCardRangeShapeOK(database.PageFilters{Dimensions: filtered}, "hour", today, end, loc, "on") {
		t.Fatal("a filtered Today: want refused")
	}
	if daystateCardRangeShapeOK(database.PageFilters{}, "hour", today.Add(2*time.Hour), end, loc, "on") {
		t.Fatal("a rolling window starting mid-day: want refused (PULSE-339)")
	}
}
