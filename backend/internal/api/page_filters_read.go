package api

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The read half of the event filter (design: an internal note,
// sections 6.3 and 7). A dashboard reader that honours event conditions parses the page with ParsePageFilters, hands
// the whole database.PageFilters to its ClickHouse gate and arm, and routes through routeReadForPage, so its Postgres
// leaf refuses a page with conditions instead of answering with them left out. Event conditions exist only on
// ClickHouse: a request ClickHouse cannot answer is a 422, never a Postgres answer for every visitor.

// errEventFilterOnPostgres is what a Postgres leaf answers to a page with event conditions. It wraps
// database.ErrPostgresEventsRetired, so respondAnalyticsReadError answers the same 422 as any other shape ClickHouse
// cannot build ("Choose a shorter range or remove a filter"). Since the ingest cut no production read reaches a
// Postgres leaf; this holds the rule in a test lane and on a staging process with a surface turned off.
//
// It is the database package's own value (database.ErrEventConditionsNoPostgres, which the funnel leaves there
// return), so one errors.Is names a refused condition whichever layer refused it (the export's 422 relies on it).
var errEventFilterOnPostgres = database.ErrEventConditionsNoPostgres

// pgLeafForPage wraps a Postgres leaf so that it refuses a page carrying event conditions (errEventFilterOnPostgres)
// or Any (database.ErrMatchAnyNoPostgres) and runs unchanged otherwise.
func pgLeafForPage[T any](pf database.PageFilters, leaf func(context.Context) (T, error)) func(context.Context) (T, error) {
	switch {
	case pf.HasEvents():
		return func(context.Context) (T, error) {
			var zero T
			return zero, errEventFilterOnPostgres
		}
	case pf.Any:
		// Match any (design 16-11-2026-match-any-filter-design.md §4): the Postgres builders join with AND only.
		return func(context.Context) (T, error) {
			var zero T
			return zero, database.ErrMatchAnyNoPostgres
		}
	}
	return leaf
}

// routeReadForPage is database.RouteRead for a dashboard reader that honours event conditions: the ClickHouse arm
// answers as ever, and the Postgres leaf refuses a page with conditions (pgLeafForPage).
func routeReadForPage[T any](ctx context.Context, pf database.PageFilters, pgLeaf, chArm func(context.Context) (T, error)) (T, error) {
	return database.RouteRead(ctx, pgLeafForPage(pf, pgLeaf), chArm)
}
