package database

import (
	"context"
	"testing"
	"time"
)

// * Test-only exports for the external database_test package. Compiled only
// * under `go test`, so nothing here widens the package's real API.

// SetClockForTest freezes the package's notion of "now" (today_single_pass.go's timeNow, read by
// todayOnlyRange to decide where site-local "today" is) to the given instant, for the life of the
// calling test — restored to the real clock in t.Cleanup. Tests that build "today"-relative
// fixtures call this once, at setup, with the SAME instant they then derive "today" from
// (rollup_reader_equivalence_test.go's rrSetup/rrDayStart/rrTodayTS), so the eligibility decision
// and the fixtures it reads can never disagree, no matter how long the test runs or whether it
// straddles a real site-local midnight while running (PULSE-340).
func SetClockForTest(t *testing.T, now time.Time) {
	t.Helper()
	orig := timeNow
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = orig })
}

// PurgeMCPGrantsQuery is the exact statement PurgeMCPExpired runs on
// mcp_grants, so a test can EXPLAIN it rather than a copy that could drift.
const PurgeMCPGrantsQuery = purgeMCPGrantsQuery

// ImportedSpanForTest is every leaf read's entry to the imported-history seam, so a test can
// prove the ImportableDimensions allowlist is enforced where the reads enter, not described.
func ImportedSpanForTest(c *Client, ctx context.Context, siteID string, start, end time.Time, filters []DimensionFilter, dimension string) (*ImportedSpan, error) {
	return c.importedSpan(ctx, siteID, start, end, filters, dimension)
}

// ImportedTablesForTest is the purger's hand-kept list, so a test can hold it against the catalogue.
func ImportedTablesForTest() []string { return append([]string(nil), importedTables...) }

// FunnelDayStatsForTest is queryFunnelDayStats on the pool with filters — the Postgres per-day
// funnel primitive the ClickHouse twin (FunnelDayCHSQL) is held equal to (PULSE-236 Track D).
func FunnelDayStatsForTest(c *Client, ctx context.Context, siteID string, steps []FunnelStep, dayStart, dayEnd time.Time, filters []DimensionFilter) (*FunnelDayRollup, error) {
	d, err := queryFunnelDayStats(ctx, c.getDB(), siteID, steps, dayStart, dayEnd, filters)
	if err != nil {
		return nil, err
	}
	return &FunnelDayRollup{Reached: d.reached, FromPrevTimes: d.fromPrevTimes, FromEntryTimes: d.fromEntryTimes}, nil
}

// ExitPagesForStepForTest is getExitPagesForStep — the Postgres funnel exit-pages query the
// ClickHouse twin (FunnelExitPagesCHSQL) is held equal to (PULSE-236 Track D).
func ExitPagesForStepForTest(c *Client, ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, filters []DimensionFilter, stepIdx int) ([]ExitPage, error) {
	return c.getExitPagesForStep(ctx, siteID, steps, from, to, filters, stepIdx)
}

// CountDistinctVisitorsPGForTest runs the roster total's Postgres statement over one inclusive range.
func CountDistinctVisitorsPGForTest(c *Client, ctx context.Context, siteID string, r VisitorLiveRange, timezone string) (int, error) {
	return c.countDistinctVisitorsPG(ctx, siteID, r.From, r.To, timezone)
}

// RawRecencyPGForTest runs one recency walk segment on Postgres (rawRangeSegment).
func RawRecencyPGForTest(c *Client, ctx context.Context, siteID string, r VisitorLiveRange, desc bool, limit int) ([]VisitorRecencyCandidate, error) {
	got, err := c.rawRangeSegment(siteID, r.From, r.To, desc).fetch(ctx, limit)
	out := make([]VisitorRecencyCandidate, len(got))
	for i, k := range got {
		out[i] = VisitorRecencyCandidate{Key: k.vkey, Extremum: k.extremum}
	}
	return out, err
}

// JourneyDayRowsPGForTest exposes the Journeys producer's Postgres row source (PULSE-305).
func JourneyDayRowsPGForTest(c *Client, ctx context.Context, siteID string, dayStart, dayEnd time.Time, fn func(JourneyEventRow) error) error {
	return c.streamJourneyDayRowsPG(ctx, siteID, dayStart, dayEnd, fn)
}

// CalmTeamNamesForTest is every generated team name (calmTeamNames), so the
// default-team tests can seed teams holding all but a chosen few.
func CalmTeamNamesForTest() []string { return calmTeamNames() }
