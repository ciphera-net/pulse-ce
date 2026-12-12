package database

import (
	"context"
	"errors"
	"fmt"
)

// PageFilters is a page's parsed `filters` parameter: today's flat list of row tests (Dimensions) and the
// event conditions (Events), which keep or drop whole visitor-days.
//
// Design: an internal note (sections 4 to 6), ruled
// 15-11-2026 (dashboard plan R45). Two lists, not one more dimension in the flat list, on purpose (design
// section 5):
//
//   - A dimension filter is a test on ONE row. An event condition is a test on a VISITOR-DAY: "the visitors
//     who did it, with everything else they did that day". Every pageview of such a visitor stays, which no
//     row test can say.
//   - The Postgres builders skip a dimension they do not know, silently (filterRowClauses' `continue`). An
//     event condition carried as a dimension would be left out by any reader still on such a leaf, and the
//     page would answer as if it were not there.
//   - A new type is a list the compiler keeps: a reader that must honour event conditions takes PageFilters,
//     and every reader still taking []DimensionFilter is closed by its parser (api.ParseFilters refuses a
//     request with an event condition), so none answers with one left out.
//
// The zero value filters nothing.
type PageFilters struct {
	Dimensions []DimensionFilter
	Events     []EventCondition
	// Any is "Match any" (dashboard plan R65; design an internal note): a
	// row counts when it fits ANY dimension filter, instead of every one. The zero value is "Match all", so every
	// literal written before it existed keeps its meaning. The parser sets it only for two filters or more (with
	// one, any and all are the same page) and never beside an event condition, which keeps visitor-days and does
	// not join the union yet. A flat []DimensionFilter cannot carry it: a reader handed only Dimensions would join
	// them with AND, so every such hand-off refuses a page with Any (api.ParseFilters, pgLeafForPage).
	Any bool
	// FunnelVisits are a saved funnel's own conditions (Funnel.Visits, migration 291), set by the funnel readers
	// from the funnel they read, never by a request. A funnel statement keeps only the visits that meet every one of
	// them, as a whole-visit filter of its own beside the page's (Dimensions keep whole visits too, but under Any or
	// beside a page path they could not share one predicate). They are part of what the funnel IS, not a filter on
	// the page: Empty ignores them, so the rollup stays usable for a funnel with visits, whose stored days the writer
	// counts on the same conditions (internal/aggregator, writeOneFunnelDay).
	FunnelVisits []DimensionFilter
}

// EventCondition keeps (or, negated, drops) every row of every visitor-day that holds at least one row of
// the event, optionally with one property matching. A visitor-day is one session_id: since 27-10-2026 a
// visitor is known for one site-local day and no longer, so this is the unit the page's "Visitors" counts.
//
// Two forms:
//
//   - bare: Events holds one or more event names (lower case, as stored); Event and Key are "".
//     "Event is Signup, Purchase" keeps the visitors who did either.
//   - property: Event and Key name one event and one of its properties; Events is nil. "Signup: plan is pro"
//     keeps the visitors with at least one Signup whose plan is pro. An outbound link is this form on the
//     event outbound_link and its property url.
//
// Negate turns the whole sentence around ("did not"): "Event is not Signup" keeps the visitors with no
// Signup, and "Signup: plan is not pro" the visitors with no Signup whose plan is pro (someone who signed
// up for another plan stays, and so does someone who never signed up). It is never a test per row.
type EventCondition struct {
	Negate bool     // is_not, not_contains: the visitor-days WITHOUT such a row
	Match  string   // EventMatchIs (equal to any value) or EventMatchContains (holds any value, any case)
	Events []string // the bare form: any of these event names
	Event  string   // the property form: exactly this event ...
	Key    string   // ... and this property key
	Values []string // ... whose value equals, or holds, any of these
}

// EventCondition.Match's two values.
const (
	EventMatchIs       = "is"
	EventMatchContains = "contains"
)

// MaxEventConditions is the most event conditions one request may carry. Each condition is one more full
// read of the range, whatever the event's frequency (measured on production 15-11-2026, design section 9):
// at the recorded worst case that is about 10 s a condition on top of a filtered build's 10 s, so one
// condition fits the build's 30 second limit and two reach it.
const MaxEventConditions = 2

// MaxEventPropertyKeyLen is the longest property key a condition may name, in bytes: native ingest refuses a
// longer one (internal/api/events.go), so no stored property has one.
const MaxEventPropertyKeyLen = 200

// IsProperty reports whether c is the property form (one event, one key).
func (c EventCondition) IsProperty() bool { return c.Key != "" }

// Operator is c's wire operator: is, is_not, contains or not_contains.
func (c EventCondition) Operator() string {
	op := c.Match
	if c.Negate {
		op = map[string]string{EventMatchIs: "is_not", EventMatchContains: "not_contains"}[c.Match]
	}
	return op
}

// Empty reports whether p filters nothing.
func (p PageFilters) Empty() bool { return len(p.Dimensions) == 0 && len(p.Events) == 0 }

// HasEvents reports whether p carries at least one event condition.
func (p PageFilters) HasEvents() bool { return len(p.Events) > 0 }

// ErrMatchAnyNoPostgres is what a Postgres leaf answers to a page with Any: its builders join every filter with
// AND (filterRowClauses, BuildFilterPredicate), so a read that did not reach ClickHouse would answer "Match all"
// for a "Match any" page. It wraps ErrPostgresEventsRetired, so the API answers the 422 any shape ClickHouse
// cannot build gets.
var ErrMatchAnyNoPostgres = fmt.Errorf("match any has no Postgres form: %w", ErrPostgresEventsRetired)

// ErrMatchAnyNeedsFilteredBuild is what a ClickHouse build answers to a page with Any that reached it without the
// OR form of its filter: a wiring fault, like ErrEventConditionsNeedFilteredBuild, since the unfiltered build and
// per-day state know only "Match all".
var ErrMatchAnyNeedsFilteredBuild = errors.New("match any needs the filtered ClickHouse build")

// ErrFunnelVisitsNoPostgres is what a Postgres read leaf answers to a funnel with visits: its builders have one
// whole-visit filter, the page's, and a read with the visits left out would count every visit. It wraps
// ErrPostgresEventsRetired, so the API answers the 422 any shape ClickHouse cannot build gets. (The rollup writer's
// Postgres leaf applies the visits itself, QueryFunnelDayStatsTx: a day has no page filter.)
var ErrFunnelVisitsNoPostgres = fmt.Errorf("a funnel's visits have no Postgres read form: %w", ErrPostgresEventsRetired)

// ErrEventConditionsNoPostgres is what a Postgres leaf answers to event conditions: they exist only on ClickHouse
// (design 15-11-2026-event-and-outbound-link-filter-design.md §6.3), so a read that did not reach ClickHouse has no
// answer for them. It wraps ErrPostgresEventsRetired, so the API answers the 422 any shape ClickHouse cannot build
// gets, never an answer with the conditions left out.
var ErrEventConditionsNoPostgres = fmt.Errorf("event conditions have no Postgres form: %w", ErrPostgresEventsRetired)

// pgLeafForPage wraps a Postgres leaf so it refuses a page with event conditions (ErrEventConditionsNoPostgres),
// with Any (ErrMatchAnyNoPostgres) or a funnel with visits (ErrFunnelVisitsNoPostgres), and runs unchanged
// otherwise. The API package has its own twin for the leaves it routes itself.
func pgLeafForPage[T any](pf PageFilters, leaf func(context.Context) (T, error)) func(context.Context) (T, error) {
	switch {
	case len(pf.FunnelVisits) > 0:
		return func(context.Context) (T, error) {
			var zero T
			return zero, ErrFunnelVisitsNoPostgres
		}
	case pf.HasEvents():
		return func(context.Context) (T, error) {
			var zero T
			return zero, ErrEventConditionsNoPostgres
		}
	case pf.Any:
		return func(context.Context) (T, error) {
			var zero T
			return zero, ErrMatchAnyNoPostgres
		}
	}
	return leaf
}
