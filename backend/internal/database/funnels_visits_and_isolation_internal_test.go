package database

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
)

// The funnel list (GetAllFunnelStats) answers every funnel it can: one funnel whose read fails is left out and the
// others are answered, where it used to fail the whole list and every funnel of the site with it. When every funnel
// fails the list fails with the error (so an unavailable ClickHouse is still a 503, never an empty list), and so it
// does when the request itself has ended. Run on the whole-range read (a sub-day range), which needs no database.
//
// MUTATION CHECK: fail the list whenever one funnel fails (what the errgroup's first error did) and the first case
// fails.
func TestStatsOfEachFunnelAnswersWithoutTheFunnelThatFailed(t *testing.T) {
	refused := errors.New("injected: ClickHouse refused this funnel's query")
	installFunnelsOnClickHouse(t, &FunnelCHArms{
		DayStats: func(_ context.Context, _ string, steps []FunnelStep, _, _ time.Time, _ PageFilters) (*FunnelDayRollup, error) {
			if steps[len(steps)-1].Value == "/refused" {
				return nil, refused
			}
			return &FunnelDayRollup{Reached: []int{5, 2}, FromPrevTimes: [][]float64{nil, {30, 90}}, FromEntryTimes: [][]float64{nil, {30, 90}}}, nil
		},
	})
	c := &Client{}
	const site = "site-one-funnel-fails"
	from := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	to := from.Add(3 * time.Hour)
	twoSteps := func(id, last string) *Funnel {
		return &Funnel{ID: id, Steps: []FunnelStep{{Value: "/", Type: "exact"}, {Value: last, Type: "exact"}}}
	}
	tooLong := &Funnel{ID: "too-long"}
	for i := 0; i <= MaxFunnelSteps; i++ {
		tooLong.Steps = append(tooLong.Steps, FunnelStep{Order: i, Value: "/", Type: "exact"})
	}
	ctx := analytics.WithSurface(withFunnelQuerySlots(context.Background(), site), CHFunnelsSurface)

	got, err := c.statsOfEachFunnel(ctx, site, []*Funnel{twoSteps("a", "/pricing"), twoSteps("b", "/refused"), twoSteps("c", "/signup"), tooLong}, from, to, PageFilters{})
	if err != nil {
		t.Fatalf("one funnel failed and the list failed with it: %v", err)
	}
	if len(got) != 2 || got["a"] == nil || got["c"] == nil {
		t.Fatalf("the list answered %d funnels (%v), want a and c", len(got), keysOf(got))
	}
	if s := got["a"].Steps; s[0].Visitors != 5 || s[1].Visitors != 2 {
		t.Errorf("funnel a reads %d then %d, want 5 then 2", s[0].Visitors, s[1].Visitors)
	}

	if _, err := c.statsOfEachFunnel(ctx, site, []*Funnel{twoSteps("b", "/refused"), twoSteps("d", "/refused")}, from, to, PageFilters{}); !errors.Is(err, refused) {
		t.Errorf("every funnel failed: err = %v, want the funnels' error", err)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.statsOfEachFunnel(ended, site, []*Funnel{twoSteps("a", "/pricing")}, from, to, PageFilters{}); !errors.Is(err, context.Canceled) {
		t.Errorf("a list whose request ended: err = %v, want context.Canceled", err)
	}
}

func keysOf(m map[string]*FunnelStats) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A page's dimension filter keeps whole visits in every funnel statement on ClickHouse: it goes into a session
// semi-join over the statement's own scan window, never onto the rows the steps match. On the rows, "page is
// /checkout" removed a funnel's first-step events and read 0 at every step. With no filter the statements carry no
// semi-join, and the page's event conditions stay beside it, never inside it.
//
// MUTATION CHECKS: splice filterWhere where it was (after the step conditions) and the semi-join check fails; hand a
// statement's semi-join a window its ev CTE does not read (the day statement the exit pages' window) and the window
// check fails.
func TestFunnelStatementsApplyTheDimensionFilterToWholeVisits(t *testing.T) {
	steps := []FunnelStep{{Value: "/", Type: "exact"}, {Value: "/checkout", Type: "exact"}}
	const filter = " AND path = {wf0:String}"
	const conditions = " AND session_id IN (SELECT session_id FROM pulse.events FINAL WHERE event_name = {ec0_e0:String})"
	statements := []struct {
		name   string
		window string
		build  func(filterWhere, conditionsWhere string) string
	}{
		{"day", funnelDayWindowCH, func(f, c string) string { q, _ := FunnelDayCHSQL(steps, f, "", c); return q }},
		{"exit pages", funnelExitWindowCH, func(f, c string) string { q, _ := FunnelExitPagesCHSQL(steps, 0, f, "", c); return q }},
		{"breakdown", funnelDayWindowCH, func(f, c string) string { q, _ := FunnelBreakdownCHSQL(steps, 2, "country", f, "", c); return q }},
		{"trends", funnelDayWindowCH, func(f, c string) string { q, _ := FunnelTrendsCHSQL(steps, f, "", c); return q }},
	}
	for _, s := range statements {
		unfiltered := s.build("", "")
		if strings.Contains(unfiltered, "{wf0:String}") || strings.Contains(unfiltered, "\t\t\tAND session_id IN") {
			t.Errorf("%s: the unfiltered statement carries a filter or a semi-join", s.name)
		}

		filtered := s.build(filter, conditions)
		semiJoin := funnelVisitFilterCH(filter, s.window)
		if strings.Count(filtered, "{wf0:String}") != 1 || !strings.Contains(filtered, semiJoin+conditions) {
			t.Errorf("%s: the filter is not applied once, to whole visits, with the event conditions beside it:\n%s", s.name, filtered)
		}
		if strings.Contains(filtered, "))"+filter) {
			t.Errorf("%s: the filter is still applied to the rows the steps match", s.name)
		}
		// The semi-join reads the statement's own window: the same bounds appear in the ev CTE and in the semi-join.
		if bounds := strings.TrimPrefix(s.window, " AND "); strings.Count(filtered, bounds) < 2 {
			t.Errorf("%s: the semi-join's window %q is not the statement's own", s.name, bounds)
		}

		conditionsOnly := s.build("", conditions)
		if strings.Contains(conditionsOnly, semiJoin) || strings.Count(conditionsOnly, conditions) != 1 {
			t.Errorf("%s: event conditions alone changed shape", s.name)
		}
	}

	if funnelVisitFilterPG("", funnelRangeWindowPG) != "" || funnelVisitFilterCH("", funnelDayWindowCH) != "" {
		t.Error("no filter must render nothing, so an unfiltered statement keeps its text")
	}
	pg := funnelVisitFilterPG(" AND path = $6", funnelRangeWindowPG)
	if !strings.HasPrefix(pg, " AND session_id IN (SELECT fv.session_id FROM events fv") || !strings.HasSuffix(pg, funnelRangeWindowPG+" AND path = $6)") {
		t.Errorf("the Postgres semi-join is not over the statement's window and filter:\n%s", pg)
	}
}
