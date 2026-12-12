package database

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A funnel's own visits (migration 291) keep whole visits in every funnel statement on ClickHouse, in a session
// semi-join of their own beside the page's: "visits from Google Ads" and "visits that saw /checkout" each keep the
// visits they describe, where one predicate for both would need a single event to be the ad's landing and the
// checkout at once. Without visits a statement's text is unchanged.
//
// MUTATION CHECKS: join visitsWhere into filterWhere's semi-join (one predicate) and the "two semi-joins" check fails;
// drop the visits' semi-join from a statement and its "applied once" check fails.
func TestFunnelStatementsApplyTheFunnelsVisitsBesideThePageFilter(t *testing.T) {
	steps := []FunnelStep{{Value: "/", Type: "exact"}, {Value: "/checkout", Type: "exact"}}
	const filter = " AND path = {wf0:String}"
	const visits = " AND utm_source = {wv0:String} AND utm_medium = {wv1:String}"
	statements := []struct {
		name   string
		window string
		build  func(filterWhere, visitsWhere string) string
	}{
		{"day", funnelDayWindowCH, func(f, v string) string { q, _ := FunnelDayCHSQL(steps, f, v, ""); return q }},
		{"exit pages", funnelExitWindowCH, func(f, v string) string { q, _ := FunnelExitPagesCHSQL(steps, 0, f, v, ""); return q }},
		{"breakdown", funnelDayWindowCH, func(f, v string) string { q, _ := FunnelBreakdownCHSQL(steps, 2, "country", f, v, ""); return q }},
		{"trends", funnelDayWindowCH, func(f, v string) string { q, _ := FunnelTrendsCHSQL(steps, f, v, ""); return q }},
	}
	const semiJoin = "AND session_id IN (SELECT session_id FROM pulse.events FINAL"
	for _, s := range statements {
		pageOnly := s.build(filter, "")
		if strings.Contains(pageOnly, "{wv0:String}") || strings.Count(pageOnly, semiJoin) != 1 {
			t.Errorf("%s: a statement without visits carries more than the page's semi-join:\n%s", s.name, pageOnly)
		}
		if strings.Count(s.build(filter, visits), semiJoin) != 2 {
			t.Errorf("%s: the page's filter and the funnel's visits are not two semi-joins", s.name)
		}
		onlyVisits := s.build("", visits)
		if strings.Count(onlyVisits, "{wv0:String}") != 1 || !strings.Contains(onlyVisits, funnelVisitFilterCH(visits, s.window)) {
			t.Errorf("%s: the visits are not applied once, to whole visits:\n%s", s.name, onlyVisits)
		}
		both := s.build(filter, visits)
		pageJoin, visitsJoin := funnelVisitFilterCH(filter, s.window), funnelVisitFilterCH(visits, s.window)
		if !strings.Contains(both, pageJoin+visitsJoin) {
			t.Errorf("%s: the page's filter and the funnel's visits are not two semi-joins side by side:\n%s", s.name, both)
		}
		if strings.Contains(both, filter+visits) || strings.Contains(both, visits+filter) {
			t.Errorf("%s: the visits share the page filter's predicate", s.name)
		}
	}
}

// A change to a funnel's visits is a change of its definition, like a change to its steps: the field, the operator,
// the values and their order all count. A rename does not reach this comparison (UpdateFunnel's own).
func TestFunnelVisitsDefineTheFunnel(t *testing.T) {
	g := []FunnelVisitCondition{{Dimension: "utm_source", Operator: "is", Values: []string{"google"}}, {Dimension: "utm_medium", Operator: "is", Values: []string{"cpc"}}}
	same := []FunnelVisitCondition{{Dimension: "utm_source", Operator: "is", Values: []string{"google"}}, {Dimension: "utm_medium", Operator: "is", Values: []string{"cpc"}}}
	if !funnelVisitsDefineTheSameFunnel(g, same) || !funnelVisitsDefineTheSameFunnel(nil, []FunnelVisitCondition{}) {
		t.Fatal("equal visits (or none and none) must define the same funnel")
	}
	changed := map[string][]FunnelVisitCondition{
		"a value":        {{Dimension: "utm_source", Operator: "is", Values: []string{"bing"}}, g[1]},
		"an operator":    {{Dimension: "utm_source", Operator: "is_not", Values: []string{"google"}}, g[1]},
		"a field":        {{Dimension: "referrer", Operator: "is", Values: []string{"google"}}, g[1]},
		"the order":      {g[1], g[0]},
		"one less":       {g[0]},
		"none":           nil,
		"one value more": {{Dimension: "utm_source", Operator: "is", Values: []string{"google", "bing"}}, g[1]},
	}
	for name, v := range changed {
		if funnelVisitsDefineTheSameFunnel(g, v) {
			t.Errorf("%s changed and the funnel still reads as the same", name)
		}
	}
	if got := VisitFiltersOf(nil); got != nil {
		t.Errorf("no visits must be no filter, got %+v", got)
	}
	f := VisitFiltersOf(g)
	if len(f) != 2 || f[0].Dimension != "utm_source" || f[1].Values[0] != "cpc" {
		t.Errorf("the visits as filters: %+v", f)
	}
	f[0].Values[0] = "mutated"
	if g[0].Values[0] != "google" {
		t.Error("the filters share the funnel's value slices")
	}
}

// A Postgres read leaf has one whole-visit filter, the page's: it refuses a funnel with visits (a 422 through
// ErrPostgresEventsRetired) rather than count every visit, and the funnel's visits never make a page "filtered", so
// the rollup stays usable for a funnel with visits (its stored days are counted on them).
func TestFunnelVisitsOnThePostgresLeafAndTheRollupGate(t *testing.T) {
	leaf := func(context.Context) (int, error) { return 7, nil }
	pf := PageFilters{FunnelVisits: []DimensionFilter{{Dimension: "utm_source", Operator: "is", Values: []string{"google"}}}}
	_, err := pgLeafForPage(pf, leaf)(context.Background())
	if !errors.Is(err, ErrFunnelVisitsNoPostgres) || !errors.Is(err, ErrPostgresEventsRetired) {
		t.Fatalf("a Postgres leaf answered a funnel with visits with %v", err)
	}
	if n, err := pgLeafForPage(PageFilters{}, leaf)(context.Background()); err != nil || n != 7 {
		t.Fatalf("a Postgres leaf without visits changed: %d %v", n, err)
	}
	if !pf.Empty() {
		t.Fatal("a funnel's visits made the page filtered")
	}
	day := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if !funnelRangeIsRollupEligible(day, day.AddDate(0, 0, 3).Add(-time.Microsecond), pf) {
		t.Fatal("a day-aligned read of a funnel with visits does not use the rollup")
	}
}
