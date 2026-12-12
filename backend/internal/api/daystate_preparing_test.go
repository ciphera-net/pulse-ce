package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// A long range per-day state does not cover YET answers 503 "try again in a moment" (code range_preparing,
// Retry-After 15); one it can never answer keeps the 422 and its words. These tests need no ClickHouse: the
// day-state reads are swapped for stubs that answer with the read path's own verdicts.

// withBuilderSchedule installs s as the builder's schedule for one test (nil: none installed, the default).
func withBuilderSchedule(t *testing.T, s *daystatebuilder.Schedule) {
	t.Helper()
	daystateBuilderScheduleMu.Lock()
	prev := daystateBuilderSchedule
	daystateBuilderSchedule = s
	daystateBuilderScheduleMu.Unlock()
	t.Cleanup(func() {
		daystateBuilderScheduleMu.Lock()
		daystateBuilderSchedule = prev
		daystateBuilderScheduleMu.Unlock()
	})
}

// cloudCodeDefaultSchedule is the builder's code default in Cloud (DAYSTATE_BACKFILL_DAYS 90).
var cloudCodeDefaultSchedule = &daystatebuilder.Schedule{OpenDayEnabled: true, RecentClosedDays: 5, BackfillDays: 90}

// unservedDays is the read path's refusal for the given site-local days, each with reason.
func unservedDays(reason string, days ...time.Time) *chdash.DaystateIneligibleError {
	e := &chdash.DaystateIneligibleError{}
	for _, d := range days {
		e.Days = append(e.Days, chdash.DayVerdict{Day: d, Reason: reason})
	}
	return e
}

// preparingRange is forty closed site-local days (over DASHBOARD_CH_MAX_RANGE at production's 745 h) of a site stored
// in Asia/Tbilisi that keeps everything, and its today.
func preparingRange(t *testing.T, siteID string) (database.TodaySinglePassInput, time.Time) {
	t.Helper()
	in := fortyClosedDays(t, siteID)
	in.SiteTimezone = in.Timezone
	return in, in.EndDate // EndDate is today's midnight
}

// TestDaystateRangePreparing: the classification itself, from the read path's verdicts and the builder's schedule.
//
// MUTATION CHECKS: drop the open_day_build check (that case says preparing while this server never reads the open
// day from state); drop the timezone check (the UTC fallback case says preparing for state that could never match);
// drop the definition check (Cloud's mismatch case says preparing while its builder runs the old definition);
// replace BuildsAll with "true" (every never case says preparing).
func TestDaystateRangePreparing(t *testing.T) {
	in, today := preparingRange(t, "00000000-0000-0000-0000-0000000d5001")
	now := time.Now()
	sched := *cloudCodeDefaultSchedule
	yesterday, twoAgo := today.AddDate(0, 0, -1), today.AddDate(0, 0, -2)

	utcFallback := in
	utcFallback.Timezone, utcFallback.SiteTimezone = "UTC", "Asia/Tbilisi"
	keepsOneMonth := in
	keepsOneMonth.RetentionMonths = 1
	openDayOff := sched
	openDayOff.OpenDayEnabled = false

	staleOrOtherDefinition := &chdash.DaystateIneligibleError{Days: []chdash.DayVerdict{
		{Day: twoAgo, Reason: "stale_closed"}, {Day: yesterday, Reason: chdash.VerdictDefHashMismatch}, {Day: today, Reason: "stale_open"}}}

	const inProcess, ownDeployment = true, false
	for _, tc := range []struct {
		name      string
		err       error
		in        database.TodaySinglePassInput
		sched     daystatebuilder.Schedule
		inProcess bool
		want      bool
	}{
		{"a new site: days not built yet", unservedDays("no_meta", twoAgo, yesterday, today), in, sched, ownDeployment, true},
		{"days stale or built under another definition, the builder in this process", staleOrOtherDefinition, in, sched, inProcess, true},
		{"a timezone change being rebuilt", unservedDays("tz_mismatch", yesterday), in, sched, ownDeployment, true},
		{"wrapped, as a caller receives it", fmt.Errorf("day-state read: %w", unservedDays("no_meta", yesterday)), in, sched, ownDeployment, true},

		{"days stale or built under another definition, the builder a Deployment of its own", staleOrOtherDefinition, in, sched, ownDeployment, false},
		{"a day past the builder's horizon", unservedDays("no_meta", yesterday, today.AddDate(0, 0, -91)), in, sched, ownDeployment, false},
		{"a day before the builder's retention cutoff", unservedDays("no_meta", today.AddDate(0, 0, -35)), keepsOneMonth, sched, ownDeployment, false},
		{"today, on a server that never reads it from state", unservedDays(chdash.VerdictOpenDayBuild, today), in, sched, inProcess, false},
		{"today, with a builder that does not keep it", unservedDays("no_meta", today), in, openDayOff, ownDeployment, false},
		{"a day in the future", unservedDays("no_meta", today.AddDate(0, 0, 1)), in, sched, inProcess, false},
		{"the read fell back to UTC for its zone", unservedDays("no_meta", yesterday), utcFallback, sched, inProcess, false},
		{"no ingest watermark", &chdash.DaystateIneligibleError{NoWatermark: true}, in, sched, inProcess, false},
		{"no day named", chdash.ErrDaystateIneligible, in, sched, inProcess, false},
		{"a day-state failure that is not an ineligibility", errors.New("code: 241, MEMORY_LIMIT_EXCEEDED"), in, sched, inProcess, false},
		{"never asked", nil, in, sched, inProcess, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := daystateRangePreparing(tc.err, tc.in, tc.sched, tc.inProcess, now); got != tc.want {
				t.Fatalf("daystateRangePreparing = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDaystateUnservedError: the over-range error is the same errSharedBuildOverRange every caller counts as
// daystate_ineligible (its text included, which the read router classifies by), with database.ErrRangePreparing
// added only when the builder has still to build the days, and never while no schedule is installed.
func TestDaystateUnservedError(t *testing.T) {
	in, today := preparingRange(t, "00000000-0000-0000-0000-0000000d5002")
	pending := unservedDays("no_meta", today.AddDate(0, 0, -1))
	never := unservedDays("no_meta", today.AddDate(0, 0, -200))

	withBuilderSchedule(t, nil)
	if err := daystateUnservedError(pending, in); !errors.Is(err, errSharedBuildOverRange) || errors.Is(err, database.ErrRangePreparing) {
		t.Fatalf("no schedule installed: %v; want errSharedBuildOverRange, not preparing", err)
	}
	withBuilderSchedule(t, cloudCodeDefaultSchedule)
	err := daystateUnservedError(pending, in)
	if !errors.Is(err, errSharedBuildOverRange) || !errors.Is(err, database.ErrRangePreparing) {
		t.Fatalf("days still to build: %v; want errSharedBuildOverRange and ErrRangePreparing", err)
	}
	if !strings.Contains(err.Error(), errSharedBuildOverRange.Error()) {
		t.Fatalf("%q lost errSharedBuildOverRange's text, which the read router classifies by", err)
	}
	if err := daystateUnservedError(never, in); !errors.Is(err, errSharedBuildOverRange) || errors.Is(err, database.ErrRangePreparing) {
		t.Fatalf("a day it never builds: %v; want errSharedBuildOverRange, not preparing", err)
	}
	if err := daystateUnservedError(nil, in); err != errSharedBuildOverRange {
		t.Fatalf("state never asked: %v; want errSharedBuildOverRange", err)
	}
}

// TestRespondAnalyticsReadErrorRangePreparing pins the contract the dashboard is built against: a refusal whose only
// cause is per-day state still being prepared is 503, Retry-After 15, never stored, with exactly the body
// {"error": "This range is still being prepared. Try again in a moment.", "code": "range_preparing"}; any other
// refusal keeps its 422 and words. Neither carries the underlying error text.
//
// MUTATION CHECK: the ErrRangePreparing case placed after ErrPostgresEventsRetired (a preparing refusal is one too)
// answers the preparing case 422.
func TestRespondAnalyticsReadErrorRangePreparing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	preparing := fmt.Errorf("stats: %w", &database.PostgresReadRefusedError{Surface: "stats", Reason: "daystate_ineligible", Preparing: true})
	never := fmt.Errorf("stats: %w", &database.PostgresReadRefusedError{Surface: "stats", Reason: "daystate_ineligible"})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Header("Cache-Control", "private, max-age=60, stale-while-revalidate=120") // as CacheControlMiddleware sets it
	respondAnalyticsReadError(c, preparing, "Failed to get stats")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "15" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("preparing: %d, Retry-After %q, Cache-Control %q; want 503, 15, no-store", w.Code, w.Header().Get("Retry-After"), w.Header().Get("Cache-Control"))
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("preparing body: %v", err)
	}
	want := map[string]any{"error": "This range is still being prepared. Try again in a moment.", "code": "range_preparing"}
	if len(body) != len(want) || body["error"] != want["error"] || body["code"] != want["code"] {
		t.Fatalf("preparing body = %v, want exactly %v", body, want)
	}

	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	respondAnalyticsReadError(c, never, "Failed to get stats")
	if w.Code != http.StatusUnprocessableEntity || w.Header().Get("Retry-After") != "" || strings.Contains(w.Body.String(), "range_preparing") {
		t.Fatalf("never: %d, Retry-After %q, %s; want 422 without Retry-After or code", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "This view can't be built for this range and these filters. Choose a shorter range or remove a filter.") {
		t.Fatalf("never: %s; want today's words", w.Body.String())
	}
	for _, b := range []string{w.Body.String()} {
		if strings.Contains(b, "refused") || strings.Contains(b, "daystate") || strings.Contains(b, "postgres") {
			t.Fatalf("a body carries the underlying error: %s", b)
		}
	}
}

// TestSharedBuildOverTheCapSaysWhenStateIsPreparing: the card readers' shared build (and the dashboard's shared
// branch, which joins it) over DASHBOARD_CH_MAX_RANGE fails with errSharedBuildOverRange when state cannot answer,
// and carries ErrRangePreparing exactly when the builder has still to build the days state could not serve.
//
// MUTATION CHECK: sharedBuildOrDirect returning the bare errSharedBuildOverRange (dropping the day-state error)
// fails the first case.
func TestSharedBuildOverTheCapSaysWhenStateIsPreparing(t *testing.T) {
	in, today := preparingRange(t, "00000000-0000-0000-0000-0000000d5003")
	withBuilderSchedule(t, cloudCodeDefaultSchedule)
	for _, tc := range []struct {
		name          string
		stateErr      error
		wantPreparing bool
	}{
		{"a new site's days not built yet", unservedDays("no_meta", today.AddDate(0, 0, -2), today.AddDate(0, 0, -1)), true},
		{"a day past the builder's horizon", unservedDays("no_meta", today.AddDate(0, 0, -120)), false},
		{"today, never read from state here", unservedDays(chdash.VerdictOpenDayBuild, today), false},
		{"a day-state failure", errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return nil, tc.stateErr })
			_, err := callShared(t, in, nil, nil, false, sharedBuildDaystateFirst)
			if !errors.Is(err, errSharedBuildOverRange) {
				t.Fatalf("err = %v; want errSharedBuildOverRange (no raw build over the cap)", err)
			}
			if got := errors.Is(err, database.ErrRangePreparing); got != tc.wantPreparing {
				t.Fatalf("preparing = %v, want %v (err %v)", got, tc.wantPreparing, err)
			}
		})
	}
}

// TestPagesTableOverTheCapSaysWhenStateIsPreparing: the Pages table's own per-day-state read, refused over the cap,
// says the same.
func TestPagesTableOverTheCapSaysWhenStateIsPreparing(t *testing.T) {
	in, today := preparingRange(t, "00000000-0000-0000-0000-0000000d5004")
	sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
	withBuilderSchedule(t, cloudCodeDefaultSchedule)
	site := &database.Site{ID: in.SiteID, Timezone: in.Timezone}
	for _, tc := range []struct {
		name          string
		stateErr      error
		wantPreparing bool
	}{
		{"days not built yet", unservedDays("no_meta", today.AddDate(0, 0, -1)), true},
		{"a day past the builder's horizon", unservedDays("no_meta", today.AddDate(0, 0, -120)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := pagesTableDaystate
			pagesTableDaystate = func(context.Context, *chdash.Client, string, string, *time.Location, time.Time, time.Time, int, string) ([]*database.PageTableRow, error) {
				return nil, tc.stateErr
			}
			t.Cleanup(func() { pagesTableDaystate = orig })
			arm := pagesTableArmWith(chread.NewClient(chread.Config{Client: daystateEngineConfig().Client}), site, in.SiteID, in.StartDate, in.EndDate, nil, 100,
				func(context.Context, *chdash.Client, database.TodaySinglePassInput, time.Time, time.Duration, string, []any, int) ([]*database.PageTableRow, error) {
					t.Fatal("the raw build ran over the cap")
					return nil, nil
				})
			_, err := arm(context.Background())
			if !errors.Is(err, errSharedBuildOverRange) || errors.Is(err, database.ErrRangePreparing) != tc.wantPreparing {
				t.Fatalf("err = %v; want errSharedBuildOverRange, preparing %v", err, tc.wantPreparing)
			}
		})
	}
}

// TestWeekMonthSeriesUnservedIsTheOverRangeRefusal: the week/month chart has no answer but per-day state, so a range
// state cannot serve is the shared build's over-range case (the router counts it daystate_ineligible and, after the
// cut, refuses it), saying when the builder has still to build it. Returned bare, the router classed it "other" and
// the route answered 500.
func TestWeekMonthSeriesUnservedIsTheOverRangeRefusal(t *testing.T) {
	in, today := preparingRange(t, "00000000-0000-0000-0000-0000000d5005")
	sharedDaystateHarness(t, "on", func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
	withBuilderSchedule(t, cloudCodeDefaultSchedule)
	site := &database.Site{ID: in.SiteID, Timezone: in.Timezone}
	for _, tc := range []struct {
		name          string
		stateErr      error
		wantOverRange bool
		wantPreparing bool
	}{
		{"days not built yet", unservedDays("no_meta", today.AddDate(0, 0, -1)), true, true},
		{"a day past the builder's horizon", unservedDays("no_meta", today.AddDate(0, 0, -120)), true, false},
		{"a ClickHouse failure stays itself", errors.New("code: 241, MEMORY_LIMIT_EXCEEDED"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := seriesWeekMonthDaystate
			seriesWeekMonthDaystate = func(context.Context, *chdash.Client, database.TodaySinglePassInput, string, string) ([]*database.DailyStat, error) {
				return nil, tc.stateErr
			}
			t.Cleanup(func() { seriesWeekMonthDaystate = orig })
			arm := chSeriesWeekMonthArm(chread.NewClient(chread.Config{Client: daystateEngineConfig().Client}), site, in.SiteID, in.StartDate, in.EndDate, "week")
			_, err := arm(context.Background())
			if errors.Is(err, errSharedBuildOverRange) != tc.wantOverRange || errors.Is(err, database.ErrRangePreparing) != tc.wantPreparing {
				t.Fatalf("err = %v; want over-range %v, preparing %v", err, tc.wantOverRange, tc.wantPreparing)
			}
		})
	}
}

// preparingTestResolver serves one surface "on" against a ClickHouse believed available.
type preparingTestResolver struct{ surface string }

func (r preparingTestResolver) ModeFor(surface string) config.CHReadMode {
	if surface == r.surface {
		return config.CHReadOn
	}
	return config.CHReadOff
}
func (preparingTestResolver) Available() bool       { return true }
func (preparingTestResolver) ShadowSample() float64 { return 0 }

// TestCardReadStillPreparingAnswers503: a card route's whole chain after the cut, without ClickHouse: the arm's
// over-range error goes through the real read router (database.RouteRead), which refuses it, and the handler's
// respondAnalyticsReadError answers. Days the builder has still to build: 503 range_preparing. A day it never builds:
// the 422 as before. The Postgres leaf never runs.
func TestCardReadStillPreparingAnswers503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	in, today := preparingRange(t, "00000000-0000-0000-0000-0000000d5006")
	withBuilderSchedule(t, cloudCodeDefaultSchedule)
	setIngestCut(t, true)
	database.SetCHReadModeResolver(preparingTestResolver{surface: CHStatsSurface})
	t.Cleanup(func() { database.SetCHReadModeResolver(nil) })

	for _, tc := range []struct {
		name       string
		stateErr   error
		wantStatus int
	}{
		{"days not built yet", unservedDays("no_meta", today.AddDate(0, 0, -3), today.AddDate(0, 0, -2), today.AddDate(0, 0, -1)), http.StatusServiceUnavailable},
		{"a day past the builder's horizon", unservedDays("no_meta", today.AddDate(0, 0, -150)), http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := analytics.WithSurface(context.Background(), CHStatsSurface)
			_, err := database.RouteRead(ctx, func(context.Context) (*database.Stats, error) {
				t.Fatal("the Postgres leaf ran after the cut")
				return nil, nil
			}, func(context.Context) (*database.Stats, error) {
				return nil, daystateUnservedError(tc.stateErr, in)
			})
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			respondAnalyticsReadError(c, err, "Failed to get stats")
			if w.Code != tc.wantStatus {
				t.Fatalf("status %d (%s), want %d", w.Code, w.Body.String(), tc.wantStatus)
			}
			if got := strings.Contains(w.Body.String(), `"code":"range_preparing"`); got != (tc.wantStatus == http.StatusServiceUnavailable) {
				t.Fatalf("body %s: range_preparing present = %v", w.Body.String(), got)
			}
		})
	}
}

// TestPerCardRefusalCarriesPreparing: the dashboard route's refusal (both of its day-state branches end there) is
// Preparing exactly when its cause says so, and the route then answers 503.
func TestPerCardRefusalCarriesPreparing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	preparing := fmt.Errorf("%w (%w)", errSharedBuildOverRange, database.ErrRangePreparing)
	for _, tc := range []struct {
		name       string
		cause      error
		wantStatus int
	}{
		{"days still to build", preparing, http.StatusServiceUnavailable},
		{"a range it never builds", errSharedBuildOverRange, http.StatusUnprocessableEntity},
		{"a shape no engine takes", nil, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refusePerCardAfterCut("00000000-0000-0000-0000-0000000d5007", "daystate_ineligible", false, tc.cause)
			if !errors.Is(err, database.ErrPostgresEventsRetired) {
				t.Fatalf("err = %v; want a refusal", err)
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			respondDashboardBuildError(c, err)
			if w.Code != tc.wantStatus {
				t.Fatalf("status %d (%s), want %d", w.Code, w.Body.String(), tc.wantStatus)
			}
		})
	}
}
