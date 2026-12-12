package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A rate over an empty population is undefined — not 0, not 100. The API used
// to publish a funnel nobody entered as "0% conversion, 100% dropoff", and a
// trend day with no entrants as a genuine 0.0% point, so an empty day was
// byte-identical to a day where every entrant dropped (the repo's
// nullable-over-sentinel rule, violated inside a struct whose median fields
// already follow it).
//
// A live database is required: the nil/0 decision happens on real query
// results.
//
// MUTATION CHECK: restore `stats.Steps[i].Dropoff = &hundred` for the
// prevCount==0 branch (or assign 0.0 rates when step0Count==0 in trends) and
// this goes red.
func TestFunnelNoDataIsNullNotZero(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)

	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "nullable-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	// Three whole UTC days in the recent past; events exist only on the middle day.
	day2 := time.Now().UTC().AddDate(0, 0, -4).Truncate(24 * time.Hour)
	day1 := day2.AddDate(0, 0, -1)
	day3 := day2.AddDate(0, 0, 1)
	from := day1
	to := day3.Add(24*time.Hour - time.Second)

	t.Run("zero entrants: rates are null, never 0 or 100", func(t *testing.T) {
		stats, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
		if err != nil {
			t.Fatalf("get funnel stats: %v", err)
		}
		for i, s := range stats.Steps {
			if s.Visitors != 0 {
				t.Errorf("step %d: got %d visitors, want 0", i+1, s.Visitors)
			}
			if s.Conversion != nil {
				t.Errorf("step %d: conversion published as %v for a funnel nobody entered; want nil", i+1, *s.Conversion)
			}
			if s.Dropoff != nil {
				t.Errorf("step %d: dropoff published as %v over an empty previous step; want nil", i+1, *s.Dropoff)
			}
		}
	})

	// Middle day only: 2 sessions enter, 1 converts.
	insertFunnelPageview(t, c, site.ID, "null-s1", "/", "desktop", day2.Add(10*time.Hour))
	insertFunnelPageview(t, c, site.ID, "null-s1", "/pricing", "desktop", day2.Add(10*time.Hour+5*time.Minute))
	insertFunnelPageview(t, c, site.ID, "null-s2", "/", "desktop", day2.Add(11*time.Hour))

	t.Run("rates exist exactly where entrants exist", func(t *testing.T) {
		stats, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
		if err != nil {
			t.Fatalf("get funnel stats: %v", err)
		}
		if stats.Steps[1].Conversion == nil || *stats.Steps[1].Conversion != 50.0 {
			t.Errorf("step 2 conversion: got %v, want 50", stats.Steps[1].Conversion)
		}
		if stats.Steps[1].Dropoff == nil || *stats.Steps[1].Dropoff != 50.0 {
			t.Errorf("step 2 dropoff: got %v, want 50", stats.Steps[1].Dropoff)
		}
	})

	t.Run("trend days without entrants are null with a zero denominator", func(t *testing.T) {
		trends, err := c.GetFunnelTrends(ctx, funnel.ID, site.ID, from, to, "day", database.PageFilters{})
		if err != nil {
			t.Fatalf("get funnel trends: %v", err)
		}
		if len(trends.Dates) != 3 {
			t.Fatalf("got %d buckets, want 3 (%v)", len(trends.Dates), trends.Dates)
		}
		wantEntered := []int{0, 2, 0}
		for i, want := range wantEntered {
			if trends.Entered[i] != want {
				t.Errorf("bucket %s: entered %d, want %d", trends.Dates[i], trends.Entered[i], want)
			}
			if want == 0 && trends.Overall[i] != nil {
				t.Errorf("bucket %s: overall published as %v with zero entrants; want nil", trends.Dates[i], *trends.Overall[i])
			}
		}
		if trends.Overall[1] == nil || *trends.Overall[1] != 50.0 {
			t.Errorf("active bucket overall: got %v, want 50", trends.Overall[1])
		}
		// Counts are never null: a day nobody entered completed 0, the active day 1 of 2.
		wantCompleted := []int{0, 1, 0}
		if len(trends.Completed) != len(wantCompleted) {
			t.Fatalf("got %d completed buckets, want %d (%v)", len(trends.Completed), len(wantCompleted), trends.Completed)
		}
		for i, want := range wantCompleted {
			if trends.Completed[i] != want {
				t.Errorf("bucket %s: completed %d, want %d", trends.Dates[i], trends.Completed[i], want)
			}
		}
	})
}
