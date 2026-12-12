package database

import (
	"fmt"
	"strings"
	"time"
)

// EventConditionsCH renders event conditions as row predicates for a ClickHouse statement whose rows carry
// `session_id`. Each condition is one clause,
//
//	AND session_id [NOT] IN (SELECT session_id FROM pulse.events FINAL WHERE <site, range, guards, match>)
//
// and registers its parameters in params under names prefixed ec<i>_ (ec0_ for the first condition). With no
// condition it returns "" and registers nothing, so an unfiltered statement keeps its text byte for byte.
//
// Design: an internal note, section 6.1.
//
//   - It keeps whole visitor-days. Unlike a dimension filter it removes no row of a visitor it keeps, so a
//     statement that cuts visits over the rows it reads still cuts them over all of that visitor's pageviews:
//     bounce, duration, entry and exit stay true.
//   - It carries its own site and range (ec<i>_site, ec<i>_start, ec<i>_end), bound from the request, because
//     the statements it is spliced into name theirs differently (start_date in the dashboard's pass, start in
//     the property reads). It needs nothing from its host but a `session_id` column.
//   - Its parameters are named, never "?": the dimension filter's placeholder rewrite
//     (chdash.bindFilterPlaceholders) rewrites every "?" in a fragment and takes strings only, while this
//     clause binds a UUID and two instants and names a property key several times. The text holds no "?", so
//     that rewrite passes it through untouched.
//   - The subquery reads the population every analytics read reads: the latest version of each row, no
//     tombstone, no excluded row, no held session. A visitor whose only Signup was excluded did not sign up.
//   - A bare condition never matches a pageview: "Event contains page" is the custom events whose name holds
//     "page", never every visitor (the parser refuses "pageview" as a value too).
//   - "contains" is a literal substring match in any case: '%', '_' and '\' in a value match themselves.
//
// Each condition is one more full read of the site's rows in range (measured 15-11-2026: event_name is not in
// the sort key, so no granule is skipped by name), which is why a request carries at most MaxEventConditions.
func EventConditionsCH(conds []EventCondition, siteID string, start, end time.Time, params map[string]any) string {
	var b strings.Builder
	for i, c := range conds {
		b.WriteString(eventConditionCH(c, i, siteID, start, end, params, true))
	}
	return b.String()
}

// EventConditionsCHEstimate is EventConditionsCH's form for a row-count ESTIMATE, which must never come out
// low: the subquery reads pulse.events with no FINAL and none of the population guards, so its set of
// sessions can only be larger than the exact clause's, and a negated condition adds nothing at all (leaving
// out a larger set could under-count). It registers the same names with the same values as EventConditionsCH,
// so the two can share one parameter map.
func EventConditionsCHEstimate(conds []EventCondition, siteID string, start, end time.Time, params map[string]any) string {
	var b strings.Builder
	for i, c := range conds {
		if c.Negate {
			continue
		}
		b.WriteString(eventConditionCH(c, i, siteID, start, end, params, false))
	}
	return b.String()
}

// eventConditionCH renders condition number idx (0-based). exact selects EventConditionsCH's form; false is
// the estimate's (no FINAL, no guards; the caller has already dropped a negated condition).
func eventConditionCH(c EventCondition, idx int, siteID string, start, end time.Time, params map[string]any, exact bool) string {
	p := func(suffix string, v any) string {
		name := fmt.Sprintf("ec%d_%s", idx, suffix)
		params[name] = v
		return name
	}
	site := p("site", siteID)
	from, to := p("start", start.UTC()), p("end", end.UTC())
	match := eventConditionMatchCH(c, p)

	in := "IN"
	if c.Negate {
		in = "NOT IN"
	}
	rng := " AND timestamp >= {" + from + ":DateTime64(6)} AND timestamp <= {" + to + ":DateTime64(6)}"
	if !exact {
		return " AND session_id " + in + " (SELECT session_id FROM pulse.events WHERE site_id = {" + site + ":UUID}" +
			rng + " AND " + match + ")"
	}
	return " AND session_id " + in + " (SELECT session_id FROM pulse.events FINAL WHERE site_id = {" + site +
		":UUID} AND _deleted = 0 AND excluded = false" + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", "= {"+site+":UUID}") +
		rng + " AND " + match + ")"
}

// eventConditionMatchCH is the condition's test on one event row: the event's name, and in the property form
// the property's text (CHJSONTextExpr, the byte-exact twin of Postgres's `->>` that funnel steps use for the
// same test).
func eventConditionMatchCH(c EventCondition, p func(string, any) string) string {
	if c.IsProperty() {
		text := CHJSONTextExpr(p("key", c.Key))
		return "event_name = {" + p("event", c.Event) + ":String} AND " + valuesMatchCH(text, c.Match, c.Values, "v", p)
	}
	return "event_name != 'pageview' AND " + valuesMatchCH("event_name", c.Match, c.Events, "e", p)
}

// valuesMatchCH tests expr against any of values: equal for EventMatchIs, a literal substring in any case
// for EventMatchContains (likePatternEscaper, as funnel steps escape theirs). A NULL expr (an absent
// property) matches nothing: NULL = v and NULL ILIKE v are NULL, which a WHERE drops.
func valuesMatchCH(expr, match string, values []string, prefix string, p func(string, any) string) string {
	parts := make([]string, len(values))
	for j, v := range values {
		name := fmt.Sprintf("%s%d", prefix, j)
		if match == EventMatchContains {
			parts[j] = expr + " ILIKE {" + p(name, "%"+likePatternEscaper.Replace(v)+"%") + ":String}"
		} else {
			parts[j] = "{" + p(name, v) + ":String}"
		}
	}
	if match == EventMatchContains {
		if len(parts) == 1 {
			return parts[0]
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	if len(parts) == 1 {
		return expr + " = " + parts[0]
	}
	return expr + " IN (" + strings.Join(parts, ", ") + ")"
}
