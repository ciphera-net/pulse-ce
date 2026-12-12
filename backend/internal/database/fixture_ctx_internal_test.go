package database

import (
	"context"
	"time"
)

// fixtureCtx is dbtesting.FixtureCtx for this package's internal tests, which cannot import
// dbtesting (dbtesting imports this package): a floor under every query deadline of a FIXTURE call
// (a funnel the test then reads), never under the call the test asserts on. See FixtureCtx's own
// comment for the CI failures it exists for.
func fixtureCtx(ctx context.Context) context.Context {
	return WithRelaxedDeadline(ctx, 30*time.Second)
}
