package database_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// A funnel that counts only some visits (migration 291), end to end on ClickHouse.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Per day, four visits take Home → Pricing (two of them on to Signup): two came from Google Ads (UTM source google,
// UTM medium cpc; one signs up), one from the newsletter (signs up), one with no campaign. Only the landing page
// carries the campaign, as the tracker sends it. A funnel saved with the Google Ads visits counts two visits a day on
// every read: its stats (from the stored days the rollup writer counted on its visits, and live), its list entry,
// its daily trend, its breakdown, a sub-day range (the whole-range statement) and the editor's preview; the same
// funnel without visits counts all four. A page filter on top is a second whole-visit filter ("saw /signup" and "came
// from Google Ads" each hold for the whole visit). A change to the visits is a change of the funnel's definition, and
// a rename keeps them. On Postgres, which has one whole-visit filter, a funnel with visits is refused, never counted
// on every visit.
//
// MUTATION CHECKS: the writer passes nil visits (writeOneFunnelDay) → the stored days and the saved stats read the
// unfiltered 4 a day; a reader leaves pf.FunnelVisits unset (GetFunnelStats, statsOfEachFunnel, GetFunnelTrends,
// GetFunnelBreakdown) → that read counts every visit; the statements join the visits into the page filter's
// predicate → the "page filter on top" case reads 0; UpdateFunnelWithVisits ignores the visits in definitionChanged →
// the edit is served the old visits' stored days.
func TestFunnelVisitsCountOnlyTheirVisits(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	mem := dbtesting.UseMemFunnelDaily(t)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM funnels WHERE site_id = $1`, siteID)
	})

	from, to := rrDayStart(5), rrDayStart(1)
	end := to.AddDate(0, 0, 1).Add(-time.Microsecond)
	ev := func(session, path, source, medium string, ts time.Time) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(session), path: path, utmSource: source, utmMedium: medium, ts: ts})
	}
	for i := 5; i >= 1; i-- {
		d := rrDayStart(i)
		k := fmt.Sprintf("sv%d", i)
		ev(k+"g", "/", "google", "cpc", d.Add(9*time.Hour))
		ev(k+"g", "/pricing", "", "", d.Add(9*time.Hour+2*time.Minute))
		ev(k+"g", "/signup", "", "", d.Add(9*time.Hour+5*time.Minute))
		ev(k+"h", "/", "google", "cpc", d.Add(10*time.Hour))
		ev(k+"h", "/pricing", "", "", d.Add(10*time.Hour+90*time.Second))
		ev(k+"n", "/", "newsletter", "email", d.Add(11*time.Hour))
		ev(k+"n", "/pricing", "", "", d.Add(11*time.Hour+40*time.Second))
		ev(k+"n", "/signup", "", "", d.Add(11*time.Hour+3*time.Minute))
		ev(k+"o", "/", "", "", d.Add(12*time.Hour))
		ev(k+"o", "/pricing", "", "", d.Add(12*time.Hour+time.Minute))
	}

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
		{Order: 2, Name: "Signup", Value: "/signup", Type: "exact"},
	}
	googleAds := []database.FunnelVisitCondition{
		{Dimension: "utm_source", Operator: "is", Values: []string{"google"}},
		{Dimension: "utm_medium", Operator: "is", Values: []string{"cpc"}},
	}
	newsletter := []database.FunnelVisitCondition{{Dimension: "utm_source", Operator: "is", Values: []string{"newsletter"}}}
	ads, err := c.CreateFunnelWithVisits(ctx, siteID, "visits-google-ads", "", steps, googleAds)
	if err != nil {
		t.Fatal(err)
	}
	if len(ads.Visits) != 2 || ads.Visits[0].Values[0] != "google" {
		t.Fatalf("the created funnel's visits read back as %+v", ads.Visits)
	}
	every, err := c.CreateFunnel(ctx, siteID, "visits-every", "", steps)
	if err != nil {
		t.Fatal(err)
	}
	if every.Visits == nil || len(every.Visits) != 0 {
		t.Fatalf("a funnel without visits must read [] (never null), got %#v", every.Visits)
	}

	// Postgres: refused, never counted on every visit.
	if _, err := c.GetFunnelStats(ctx, ads.ID, siteID, from, end, database.PageFilters{}); !errors.Is(err, database.ErrFunnelVisitsNoPostgres) {
		t.Fatalf("Postgres answered a funnel with visits with %v, want ErrFunnelVisitsNoPostgres", err)
	}

	write := func() {
		t.Helper()
		if _, err := aggregator.WriteKindRollupRange(ctx, c, aggregator.RollupKindFunnels, siteID,
			time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC),
			time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}
	write()
	// The writer counted the funnel's stored days on its visits: two visits a day reach Home, one reaches Signup.
	for i := 5; i >= 1; i-- {
		date := rrDayStart(i).Format("2006-01-02")
		stored := mem.Funnel(siteID, ads.ID, date)
		if stored[1].Reached != 2 || stored[3].Reached != 1 {
			t.Fatalf("stored day %s of the Google Ads funnel: Home %d, Signup %d; want 2 and 1 (counted on its visits)", date, stored[1].Reached, stored[3].Reached)
		}
		if plain := mem.Funnel(siteID, every.ID, date); plain[1].Reached != 4 || plain[3].Reached != 2 {
			t.Fatalf("stored day %s of the funnel without visits: Home %d, Signup %d; want 4 and 2", date, plain[1].Reached, plain[3].Reached)
		}
	}

	var chCtx context.Context
	for _, e := range fdrEngines(t, c, siteID) {
		if e.name == "clickhouse" {
			chCtx = e.ctx
		}
	}
	reach := func(s *database.FunnelStats) [3]int {
		return [3]int{s.Steps[0].Visitors, s.Steps[1].Visitors, s.Steps[2].Visitors}
	}
	expect := func(label string, s *database.FunnelStats, err error, want [3]int) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if got := reach(s); got != want {
			t.Fatalf("%s: reached %v, want %v", label, got, want)
		}
	}

	saved, err := c.GetFunnelStats(chCtx, ads.ID, siteID, from, end, database.PageFilters{})
	expect("saved Google Ads funnel, five days", saved, err, [3]int{10, 10, 5})
	plain, err := c.GetFunnelStats(chCtx, every.ID, siteID, from, end, database.PageFilters{})
	expect("the same steps without visits", plain, err, [3]int{20, 20, 10})
	preview, err := c.PreviewFunnelStatsWithVisits(chCtx, siteID, steps, database.VisitFiltersOf(googleAds), from, end)
	expect("the editor's preview with the visits", preview, err, [3]int{10, 10, 5})

	list, err := c.GetAllFunnelStats(chCtx, siteID, from, end, database.PageFilters{})
	if err != nil {
		t.Fatal(err)
	}
	expect("the list entry", list[ads.ID], nil, [3]int{10, 10, 5})
	expect("the list entry without visits", list[every.ID], nil, [3]int{20, 20, 10})

	trends, err := c.GetFunnelTrends(chCtx, ads.ID, siteID, from, end, "day", database.PageFilters{})
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range trends.Dates {
		if trends.Entered[i] != 2 {
			t.Fatalf("trend %s entered %d, want 2 (the day's Google Ads visits)", d, trends.Entered[i])
		}
	}

	breakdown, err := c.GetFunnelBreakdown(chCtx, ads.ID, siteID, 0, "utm_source", from, end, database.PageFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if len(breakdown.Entries) != 1 || breakdown.Entries[0].Value != "google" || breakdown.Entries[0].Entrants != 10 ||
		breakdown.Entries[0].Visitors == nil || *breakdown.Entries[0].Visitors != 10 {
		t.Fatalf("breakdown of Home by UTM source: %+v, want google alone with 10 entrants and 10 visitors", breakdown.Entries)
	}

	// A sub-day range takes the whole-range statement, not the stored days.
	d3 := rrDayStart(3)
	sub, err := c.GetFunnelStats(chCtx, ads.ID, siteID, d3.Add(8*time.Hour), d3.Add(13*time.Hour), database.PageFilters{})
	expect("a sub-day range", sub, err, [3]int{2, 2, 1})

	// A page filter on top is a second whole-visit filter: the Google Ads visits that saw /signup.
	signup := database.PageFilters{Dimensions: []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/signup"}}}}
	both, err := c.GetFunnelStats(chCtx, ads.ID, siteID, from, end, signup)
	expect("Google Ads visits that saw /signup", both, err, [3]int{5, 5, 5})
	plainSignup, err := c.GetFunnelStats(chCtx, every.ID, siteID, from, end, signup)
	expect("every visit that saw /signup", plainSignup, err, [3]int{10, 10, 10})

	// A change to the visits is a change of the definition: the edit reads the new visits at once (its stored days
	// predate it), and again from storage once the writer has rewritten them.
	before := fdrDefinedAt(t, c, ads.ID)
	time.Sleep(5 * time.Millisecond)
	if _, err := c.UpdateFunnelWithVisits(ctx, ads.ID, siteID, "visits-newsletter", "", steps, newsletter); err != nil {
		t.Fatal(err)
	}
	if after := fdrDefinedAt(t, c, ads.ID); !after.After(before) {
		t.Fatalf("definition_changed_at did not move on a change of visits (%v → %v)", before, after)
	}
	edited, err := c.GetFunnelStats(chCtx, ads.ID, siteID, from, end, database.PageFilters{})
	expect("after the edit, before the rewrite", edited, err, [3]int{5, 5, 5})
	write()
	edited, err = c.GetFunnelStats(chCtx, ads.ID, siteID, from, end, database.PageFilters{})
	expect("after the edit and the rewrite", edited, err, [3]int{5, 5, 5})

	// A rename through UpdateFunnel (a client that knows nothing of visits) keeps them and the definition.
	defined := fdrDefinedAt(t, c, ads.ID)
	renamed, err := c.UpdateFunnel(ctx, ads.ID, siteID, "visits-renamed", "", steps)
	if err != nil {
		t.Fatal(err)
	}
	if len(renamed.Visits) != 1 || renamed.Visits[0].Values[0] != "newsletter" {
		t.Fatalf("a rename changed the visits: %+v", renamed.Visits)
	}
	if !fdrDefinedAt(t, c, ads.ID).Equal(defined) {
		t.Fatal("a rename moved definition_changed_at")
	}
	// [] counts every visit again.
	cleared, err := c.UpdateFunnelWithVisits(ctx, ads.ID, siteID, "visits-cleared", "", steps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared.Visits) != 0 {
		t.Fatalf("visits not cleared: %+v", cleared.Visits)
	}
	all, err := c.GetFunnelStats(chCtx, ads.ID, siteID, from, end, database.PageFilters{})
	expect("visits cleared", all, err, [3]int{20, 20, 10})
}
