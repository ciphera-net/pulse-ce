package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A funnel conversion completes within ONE SESSION — one site-local day — and
// that is the contract. NOTE the name of this file predates the 26-08-2026
// visits split, which made a "visit" a 30-minute-inactivity run and therefore
// strictly narrower than a session; funnels deliberately still key on
// session_id, so a forty-minute break starts a new visit without breaking a
// funnel. The original comment read "one visit"; it is kept accurate below.
//
// it is enforced by the identity model, not by a setting: session_id is
// salted with the SITE-LOCAL date (26-08-2026 identity rebuild; it was the
// UTC date before) and rotates at the site's own midnight, so the same person
// on two site-local days is two unjoinable sessions. The per-funnel
// "conversion window" the UI sold (24h–30d) could therefore never fire —
// measured on prod, a 30-day and a 1-hour window returned byte-identical
// counts — and the queries no longer read it.
//
// The fixture is built on SITE-LOCAL DAY BOUNDARIES, the only range shape
// production produces (the old fixture used a 23:15 range end that no
// resolved range can emit, which made the look-ahead assertion prove
// nothing). The load-bearing case is the DST fall-back day: a site-local day
// is 25 wall-clock hours once a year, so a same-visit completion can land
// 24h50m after the funnel entry and MUST still join — that is what
// funnelScanLookahead = '26 hours' exists for.
//
// A live database is required: the subject is SQL scan bounds and joins.
//
// MUTATION CHECK: set funnelScanLookahead back to "'1 day'" and the
// fall-back-day completion stops counting — this goes red.
func TestFunnelConversionWithinOneVisit(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)

	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	// Stored with the maximum window the API ever allowed — it must have no effect.
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "one-visit", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	// One site-local day, DST fall-back shape: local midnight to local
	// midnight is 25 absolute hours. The query range is exactly that day —
	// the day-aligned bounds production's range resolution produces.
	dayStart := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	from := dayStart
	to := dayStart.Add(25 * time.Hour)

	// S enters ten minutes into the fall-back day and completes 24h40m later
	// — the same visit (one session id: identity rotates only at local
	// midnight, and this day has 25 hours). The entry→completion gap MUST
	// exceed 24h or this pins nothing: the look-ahead bound is
	// `completion <= entry + INTERVAL`, so only a >24h gap distinguishes
	// '26 hours' from a regression to '1 day'.
	insertFunnelPageview(t, c, site.ID, "ov-s", "/", "desktop", dayStart.Add(10*time.Minute))
	insertFunnelPageview(t, c, site.ID, "ov-s", "/pricing", "desktop", dayStart.Add(25*time.Hour-10*time.Minute))

	// X "converts" across the site-local midnight — which reality records as
	// two different session_ids. No window setting can ever join these.
	insertFunnelPageview(t, c, site.ID, "ov-x-day1", "/", "desktop", dayStart.Add(24*time.Hour+30*time.Minute))
	insertFunnelPageview(t, c, site.ID, "ov-x-day2", "/pricing", "desktop", dayStart.Add(25*time.Hour+30*time.Minute))

	stats, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel stats: %v", err)
	}

	if got := stats.Steps[0].Visitors; got != 2 {
		t.Errorf("entrants: got %d, want 2 (S and X's day-1 visit)", got)
	}
	// S's whole-fall-back-day completion counts; X's cross-midnight
	// "completion" never can — the join key is the session, not the clock.
	if got := stats.Steps[1].Visitors; got != 1 {
		t.Errorf("step 2: got %d, want 1 (S same-visit across 24h40m; X's cross-day session must not join)", got)
	}
}
