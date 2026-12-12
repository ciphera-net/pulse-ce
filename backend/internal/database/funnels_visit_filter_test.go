package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A page filter keeps whole visits on a funnel's reads (the Postgres leaves here; the ClickHouse statements are held
// equal to them by TestCHFunnelDayStatsEquivalence and TestCHFunnelReadsThroughRouterEqualPostgres). Under "page is
// /checkout" a funnel from / to /checkout read 0 at every step, because the filter was applied to each event row and
// the entry step's / rows were gone. It now keeps every event of each visit that saw /checkout, and the steps match
// inside those visits: the stats, their exit pages, the trend and the breakdown all count the same two visits.
//
// A live database is required: the subject is the SQL.
//
// MUTATION CHECK: splice the filter clause straight into the statements again (the row filter) and every filtered
// number below reads 0.
func TestFunnelPageFilterKeepsWholeVisits(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)
	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Checkout", Value: "/checkout", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "visit-filter", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	// A converts. B never sees /checkout. E sees /checkout only before it enters, so it drops after the entry and
	// leaves for /blog. C sees /checkout and never enters.
	insertFunnelPageview(t, c, site.ID, "vf-a", "/", "desktop", at(9, 0))
	insertFunnelPageview(t, c, site.ID, "vf-a", "/checkout", "desktop", at(9, 5))
	insertFunnelPageview(t, c, site.ID, "vf-b", "/", "mobile", at(10, 0))
	insertFunnelPageview(t, c, site.ID, "vf-b", "/pricing", "mobile", at(10, 5))
	insertFunnelPageview(t, c, site.ID, "vf-e", "/checkout", "desktop", at(11, 0))
	insertFunnelPageview(t, c, site.ID, "vf-e", "/", "desktop", at(11, 5))
	insertFunnelPageview(t, c, site.ID, "vf-e", "/blog", "desktop", at(11, 10))
	insertFunnelPageview(t, c, site.ID, "vf-c", "/checkout", "mobile", at(12, 0))

	// A sub-day range: every read below takes its whole-range statement.
	from, to := at(8, 0), at(13, 0)
	checkout := database.PageFilters{Dimensions: []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/checkout"}}}}
	reached := func(s *database.FunnelStats) [2]int { return [2]int{s.Steps[0].Visitors, s.Steps[1].Visitors} }

	all, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("unfiltered stats: %v", err)
	}
	if got := reached(all); got != [2]int{3, 1} {
		t.Fatalf("unfiltered: %v, want A, B and E entering and A converting (the fixture did not load as written)", got)
	}

	filtered, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, checkout)
	if err != nil {
		t.Fatalf("filtered stats: %v", err)
	}
	if got := reached(filtered); got != [2]int{2, 1} {
		t.Errorf("under page is /checkout: %v, want [2 1] (A and E saw /checkout; A converts)", got)
	}
	if exits := filtered.Steps[0].ExitPages; len(exits) != 1 || exits[0].Path != "/blog" || exits[0].Visitors != 1 {
		t.Errorf("exit pages after the entry under the filter: %+v, want E's /blog", exits)
	}

	trends, err := c.GetFunnelTrends(ctx, funnel.ID, site.ID, from, to, "day", checkout)
	if err != nil {
		t.Fatalf("filtered trends: %v", err)
	}
	entered := 0
	for _, n := range trends.Entered {
		entered += n
	}
	if entered != 2 || len(trends.Overall) == 0 || trends.Overall[0] == nil || *trends.Overall[0] != 50 {
		t.Errorf("trend under the filter: %d entered, rates %v, want 2 entered and 50%%", entered, trends.Overall)
	}

	breakdown, err := c.GetFunnelBreakdown(ctx, funnel.ID, site.ID, 1, "device", from, to, checkout)
	if err != nil {
		t.Fatalf("filtered breakdown: %v", err)
	}
	if len(breakdown.Entries) != 1 || breakdown.Entries[0].Value != "desktop" || breakdown.Entries[0].Entrants != 2 ||
		breakdown.Entries[0].Visitors == nil || *breakdown.Entries[0].Visitors != 1 {
		t.Errorf("breakdown under the filter: %+v, want desktop with 2 entrants and 1 reaching /checkout", breakdown.Entries)
	}
}
