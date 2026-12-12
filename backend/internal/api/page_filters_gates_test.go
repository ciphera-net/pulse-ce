package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The gates under event conditions (design: an internal note,
// sections 6.3 and 9). A condition is a filter wherever a gate asks "is this request filtered?": it never reaches
// per-day state or the unfiltered build, and a filtered build over the range cap spends its scan budget once per
// read of the range, the build's own and one per condition.

var ecSignup = database.EventCondition{Match: database.EventMatchIs, Events: []string{"signup"}}

func TestCompilePageFilterCarriesTheConditions(t *testing.T) {
	if f, ok := compilePageFilter(database.PageFilters{}); f != nil || !ok {
		t.Errorf("no filter: (%v, %v), want (nil, true): the unfiltered build", f, ok)
	}
	f, ok := compilePageFilter(database.PageFilters{Events: []database.EventCondition{ecSignup}})
	if !ok || f == nil || f.Where != "" || len(f.Events) != 1 {
		t.Fatalf("conditions alone: (%+v, %v), want a filter with no row fragment carrying the condition", f, ok)
	}
	f, ok = compilePageFilter(database.PageFilters{
		Dimensions: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
		Events:     []database.EventCondition{ecSignup},
	})
	if !ok || f == nil || f.Where == "" || len(f.Events) != 1 {
		t.Errorf("a dimension and a condition: (%+v, %v), want both", f, ok)
	}
	if got := chListFilterOrNil(database.PageFilters{Events: []database.EventCondition{ecSignup}}); got == nil || len(got.Events) != 1 {
		t.Errorf("chListFilterOrNil dropped the conditions: %+v", got)
	}
}

func TestAConditionIsAFilterToEveryShapeGate(t *testing.T) {
	loc := time.UTC
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	start, end := today.AddDate(0, 0, -7), today.Add(-time.Microsecond)
	events := database.PageFilters{Events: []database.EventCondition{ecSignup}}

	if !daystateRangeShape(database.PageFilters{}, true, "day", start, end, loc, false) {
		t.Fatal("control: an unfiltered closed week is not per-day state's shape")
	}
	if daystateRangeShape(events, true, "day", start, end, loc, false) {
		t.Error("a page with only a condition is per-day state's shape: it would be answered for every visitor")
	}
	if daystateCardRangeShapeOK(events, "day", start, end, loc, "on") || daystateRangeShapeOK(events, true, "day", start, end, loc) {
		t.Error("a card read with a condition is per-day state's shape")
	}

	flSetBudget(t, 10_000_000)
	prevGate := dashboardCHGateConfigSnapshot()
	t.Cleanup(func() {
		dashboardCHGateMu.Lock()
		dashboardCHGateCfg = prevGate
		dashboardCHGateMu.Unlock()
	})
	SetDashboardCHGateConfig(745*time.Hour, 2, time.Second)
	longStart := today.AddDate(0, 0, -40)
	if !chOverRangeFilteredEligible(longStart, end, events, "day") {
		t.Error("a 40-day range with a condition is not admitted to the filtered raw build")
	}
	if chOverRangeFilteredEligible(longStart, end, database.PageFilters{}, "day") {
		t.Error("control: an unfiltered 40-day range is admitted to the filtered raw build")
	}
}

// A condition arriving without its compiled filter would reach the unfiltered build or per-day state, which cannot
// honour it: refused as the wiring fault it is.
func TestSharedBuildRefusesConditionsWithoutTheirFilter(t *testing.T) {
	cc, _ := flGuardHarness(t, 1, nil)
	in := sevenClosedDays(t, "00000000-0000-0000-0000-0000000ec001")
	pf := database.PageFilters{Events: []database.EventCondition{ecSignup}}
	_, err := sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, cc, in.SiteID, in, time.Now(), time.Second, nil, pf, false, sharedBuildDaystateFirst)
	if !errors.Is(err, database.ErrEventConditionsNeedFilteredBuild) {
		t.Errorf("err = %v, want ErrEventConditionsNeedFilteredBuild", err)
	}
	_, err = sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, cc, in.SiteID, in, time.Now(), time.Second,
		&CompiledDashboardFilter{SessionScope: "1"}, pf, false, sharedBuildDaystateFirst)
	if !errors.Is(err, database.ErrEventConditionsNeedFilteredBuild) {
		t.Errorf("a compiled filter without the conditions: err = %v, want ErrEventConditionsNeedFilteredBuild", err)
	}
}

func TestScanGuardCountsOneReadPerCondition(t *testing.T) {
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000ec002")
	shared := func(cc *chdash.Client, pf database.PageFilters) error {
		filter, ok := compilePageFilter(pf)
		if !ok {
			return errors.New("does not compile")
		}
		_, err := sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, cc, forty.SiteID, forty, time.Now(), time.Second, filter, pf, false, sharedBuildDaystateFirst)
		return err
	}
	purchase := database.EventCondition{Match: database.EventMatchIs, Events: []string{"purchase"}}

	// 4 M versions against a 10 M budget: two reads (one condition) are 8 M and fit, so the raw build runs (and
	// fails to dial the unreachable test server); three reads (two conditions) are 12 M and are refused.
	cc, calls := flGuardHarness(t, 4_000_000, nil)
	flSetBudget(t, 10_000_000)
	if err := shared(cc, database.PageFilters{Events: []database.EventCondition{ecSignup}}); err == nil || errors.Is(err, errFilteredOverBudget) {
		t.Errorf("one condition: err = %v, want the raw build to run (a dial error), never errFilteredOverBudget", err)
	}
	if err := shared(cc, database.PageFilters{Events: []database.EventCondition{ecSignup, purchase}}); !errors.Is(err, errFilteredOverBudget) {
		t.Errorf("two conditions: err = %v, want errFilteredOverBudget (3 reads of 4 M versions over 10 M)", err)
	}
	if calls.Load() != 2 {
		t.Errorf("scan estimates = %d, want 2", calls.Load())
	}
}

// The unfiltered build has nowhere to put a condition, so it refuses one before any query (defence in depth: the
// wiring check above keeps such an input from reaching it).
func TestTheUnfilteredBuildRefusesAnEventCondition(t *testing.T) {
	cc := newUnreachableCHClient(t)
	in := sevenClosedDays(t, "00000000-0000-0000-0000-0000000ec003")
	in.Events = []database.EventCondition{ecSignup}
	if _, err := cc.GetDashboardCH(context.Background(), in, time.Now(), time.Second); !errors.Is(err, database.ErrEventConditionsNeedFilteredBuild) {
		t.Errorf("err = %v, want ErrEventConditionsNeedFilteredBuild before any query", err)
	}
}

// Imported days are never merged under a condition (an import has no visitor to test): the request stays on
// ClickHouse with the imported days left out, as under a pageview filter.
func TestImportedHistoryIsLeftOutUnderAnEventCondition(t *testing.T) {
	scope := chStatsImportScopeCovering("2026-01-01", "2026-06-30")
	start := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7).Add(-time.Microsecond)
	d := decideImportedRead(context.Background(), mergingGate(CHListsSurface), scope, start, end,
		database.PageFilters{Events: []database.EventCondition{ecSignup}})
	if !d.ok || d.merge != nil || d.err != nil {
		t.Errorf("decision = %+v, want ok with nothing merged", d)
	}
}
