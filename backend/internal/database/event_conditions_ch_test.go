package database_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The event condition's ClickHouse clause as text (design: an internal note
// 15-11-2026-event-and-outbound-link-filter-design.md, section 6.1). What it means on rows is pinned on a real
// ClickHouse by event_conditions_ch_integration_test.go; these pin what the statements it is spliced into rely
// on: its own named parameters, no "?", and the estimate form that can only over-count.

var (
	ecSite  = "6f1c1f3e-0d3e-4a39-9a43-6a4b1f0c2d11"
	ecStart = time.Date(2026, 11, 1, 0, 0, 0, 0, time.FixedZone("CET", 3600))
	ecEnd   = time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
)

func TestNoEventConditionLeavesNoTrace(t *testing.T) {
	params := map[string]any{}
	if got := database.EventConditionsCH(nil, ecSite, ecStart, ecEnd, params); got != "" {
		t.Errorf("no condition rendered %q", got)
	}
	if got := database.EventConditionsCHEstimate(nil, ecSite, ecStart, ecEnd, params); got != "" {
		t.Errorf("no condition rendered an estimate %q", got)
	}
	if len(params) != 0 {
		t.Errorf("no condition registered parameters: %v", params)
	}
}

func TestEventConditionClauseShape(t *testing.T) {
	conds := []database.EventCondition{
		{Match: database.EventMatchIs, Events: []string{"signup", "purchase"}},
		{Negate: true, Match: database.EventMatchContains, Event: "outbound_link", Key: "url", Values: []string{"git_hub%", "a\\b"}},
	}
	params := map[string]any{}
	sql := database.EventConditionsCH(conds, ecSite, ecStart, ecEnd, params)

	if strings.Contains(sql, "?") {
		t.Errorf("the clause holds a '?', which the dimension filter's placeholder rewrite would take for its own:\n%s", sql)
	}
	first, second, ok := strings.Cut(sql, " AND session_id NOT IN (")
	if !ok {
		t.Fatalf("the negated condition is not a NOT IN:\n%s", sql)
	}
	if !strings.HasPrefix(first, " AND session_id IN (SELECT session_id FROM pulse.events FINAL WHERE site_id = {ec0_site:UUID} AND _deleted = 0 AND excluded = false") {
		t.Errorf("the first condition's head:\n%s", first)
	}
	if !strings.HasPrefix(second, "SELECT session_id FROM pulse.events FINAL WHERE site_id = {ec1_site:UUID} AND _deleted = 0 AND excluded = false") {
		t.Errorf("the second condition's head:\n%s", second)
	}
	for _, want := range []string{
		"timestamp >= {ec0_start:DateTime64(6)} AND timestamp <= {ec0_end:DateTime64(6)}",
		"event_name != 'pageview' AND event_name IN ({ec0_e0:String}, {ec0_e1:String})",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("the bare condition lacks %q:\n%s", want, first)
		}
	}
	for _, want := range []string{
		"event_name = {ec1_event:String} AND ",
		"{ec1_key:String}",
		" ILIKE {ec1_v0:String} OR ",
		" ILIKE {ec1_v1:String})",
	} {
		if !strings.Contains(second, want) {
			t.Errorf("the property condition lacks %q:\n%s", want, second)
		}
	}
	if strings.Contains(second, "pageview") {
		t.Errorf("the property form names pageview (its event is fixed):\n%s", second)
	}
	// Held sessions are left out inside the subquery, under the condition's own site parameter.
	if database.HoldsVisibility() && !strings.Contains(first, "FROM pulse.conviction_holds FINAL WHERE _deleted = 0 AND site_id = {ec0_site:UUID}") {
		t.Errorf("the subquery does not leave out held sessions:\n%s", first)
	}

	wantParams := map[string]any{
		"ec0_site": ecSite, "ec0_start": ecStart.UTC(), "ec0_end": ecEnd.UTC(), "ec0_e0": "signup", "ec0_e1": "purchase",
		"ec1_site": ecSite, "ec1_start": ecStart.UTC(), "ec1_end": ecEnd.UTC(), "ec1_event": "outbound_link", "ec1_key": "url",
		// "contains" is a literal substring: the value's '%', '_' and '\' match themselves.
		"ec1_v0": `%git\_hub\%%`, "ec1_v1": `%a\\b%`,
	}
	if len(params) != len(wantParams) {
		t.Errorf("%d parameters, want %d: %v", len(params), len(wantParams), params)
	}
	for k, want := range wantParams {
		got, ok := params[k]
		if !ok {
			t.Errorf("parameter %s missing", k)
			continue
		}
		if gt, isTime := got.(time.Time); isTime {
			if !gt.Equal(want.(time.Time)) || gt.Location() != time.UTC {
				t.Errorf("parameter %s = %v, want %v in UTC", k, gt, want)
			}
			continue
		}
		if got != want {
			t.Errorf("parameter %s = %#v, want %#v", k, got, want)
		}
	}
	// Every parameter the text names is registered, and the other way round.
	for k := range params {
		if !strings.Contains(sql, "{"+k+":") {
			t.Errorf("parameter %s is registered but the text never names it", k)
		}
	}
}

func TestOneValueIsAnEqualityAndOneContainsIsOneLike(t *testing.T) {
	params := map[string]any{}
	sql := database.EventConditionsCH([]database.EventCondition{
		{Match: database.EventMatchIs, Event: "signup", Key: "plan", Values: []string{"pro"}},
		{Match: database.EventMatchContains, Events: []string{"sign"}},
	}, ecSite, ecStart, ecEnd, params)
	if !strings.Contains(sql, " = {ec0_v0:String})") {
		t.Errorf("one value is not an equality:\n%s", sql)
	}
	if !strings.Contains(sql, "event_name != 'pageview' AND event_name ILIKE {ec1_e0:String})") {
		t.Errorf("one contains is not one ILIKE:\n%s", sql)
	}
	if params["ec1_e0"] != "%sign%" {
		t.Errorf("contains pattern = %v", params["ec1_e0"])
	}
}

// The estimate can only over-count: no FINAL and no guards (its session set can only be larger), and a negated
// condition adds nothing (leaving out a larger set could under-count). It names the same parameters with the
// same values, so it can share the exact form's map.
func TestTheEstimateFormCanOnlyOverCount(t *testing.T) {
	conds := []database.EventCondition{
		{Negate: true, Match: database.EventMatchIs, Events: []string{"signup"}},
		{Match: database.EventMatchIs, Event: "signup", Key: "plan", Values: []string{"pro"}},
	}
	exactParams, estParams := map[string]any{}, map[string]any{}
	exact := database.EventConditionsCH(conds, ecSite, ecStart, ecEnd, exactParams)
	est := database.EventConditionsCHEstimate(conds, ecSite, ecStart, ecEnd, estParams)

	if strings.Count(est, " AND session_id ") != 1 || strings.Contains(est, "NOT IN") {
		t.Errorf("the estimate keeps a negated condition, or drops the positive one:\n%s", est)
	}
	for _, banned := range []string{"FINAL", "_deleted", "excluded", "conviction_holds", "cerberus_verdict_id"} {
		if strings.Contains(est, banned) {
			t.Errorf("the estimate carries %q, which could only shrink its count:\n%s", banned, est)
		}
	}
	if !strings.Contains(est, "{ec1_site:UUID}") || strings.Contains(est, "ec0_") {
		t.Errorf("the estimate does not keep the conditions' own numbering:\n%s", est)
	}
	for k, v := range estParams {
		if ev, ok := exactParams[k]; !ok || !sameParam(ev, v) {
			t.Errorf("estimate parameter %s = %v, exact form has %v", k, v, ev)
		}
	}
	if strings.Count(exact, " AND session_id ") != 2 {
		t.Errorf("the exact form does not carry both conditions:\n%s", exact)
	}
}

func sameParam(a, b any) bool {
	if at, ok := a.(time.Time); ok {
		bt, ok := b.(time.Time)
		return ok && at.Equal(bt)
	}
	return a == b
}
