package database_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
)

// TestCHRealtimeVisitorsEquivalence pins chdash.Client.RealtimeVisitorsCH against the Postgres leaf
// it replaces (GetRealtimeVisitorsCount, PUL-17): distinct sessions with a counted pageview in the
// last five minutes — not an older pageview, not a custom event alone, not an excluded or convicted
// one — and a conviction that lands INSIDE the window (a newer row version, not yet merged) is
// honoured at once.
//
// MUTATION CHECKS: dropping the conviction predicate counts the convicted session from the start;
// dropping FINAL counts rt-s2's old, unexcluded row version after the exclusion step (1, not 0).
// 🔁 Corrected 14-11-2026: this said dropping FINAL failed the conviction step. Since the ingest cut
// a conviction is a hold (pulse.conviction_holds), not a newer version of the event row, so the
// conviction step passes with or without FINAL (measured with the mutation); the exclusion step
// below is the one that still needs FINAL.
func TestCHRealtimeVisitorsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	now := time.Now()

	s1 := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-s1", visitorID: "rt-v1", path: "/a", ts: now.Add(-1 * time.Minute)})
	s2 := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-s2", visitorID: "rt-v2", path: "/b", ts: now.Add(-2 * time.Minute)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-s2", visitorID: "rt-v2", eventName: "signup", path: "/b", ts: now.Add(-110 * time.Second)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-old", visitorID: "rt-v3", path: "/a", ts: now.Add(-10 * time.Minute)})
	ex := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-excluded", visitorID: "rt-v4", path: "/a", ts: now.Add(-1 * time.Minute)})
	mustMarkExcluded(t, c, ex)
	conv := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-convicted", visitorID: "rt-v5", path: "/a", ts: now.Add(-90 * time.Second)})
	mustMarkConvicted(t, c, siteID, "rt-convicted", conv)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-event-only", visitorID: "rt-v6", eventName: "click", path: "/a", ts: now.Add(-1 * time.Minute)})
	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	compare := func(step string, want int) {
		t.Helper()
		pg, err := c.GetRealtimeVisitorsCount(ctx, siteID)
		if err != nil {
			t.Fatalf("%s: GetRealtimeVisitorsCount: %v", step, err)
		}
		got, err := cc.RealtimeVisitorsCH(ctx, siteID, time.Now(), time.Second)
		if err != nil {
			t.Fatalf("%s: RealtimeVisitorsCH: %v", step, err)
		}
		if pg != want || got != want {
			t.Errorf("%s: Postgres %d, ClickHouse %d, want %d", step, pg, got, want)
		}
	}
	compare("initial", 2)

	// A conviction landing inside the window reaches ClickHouse as a NEWER version of rt-s1's row.
	// Merges are stopped so the old, unconvicted version is still there when the count runs — a
	// background merge would otherwise collapse it first and the test would not exercise FINAL.
	if _, err := ch.ExecContext(ctx, `SYSTEM STOP MERGES pulse.events`); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	t.Cleanup(func() { _, _ = ch.ExecContext(context.Background(), `SYSTEM START MERGES pulse.events`) })
	mustMarkConvicted(t, c, siteID, "rt-s1", s1)
	chLoadSiteFixture(t, c, ch, siteID)
	var stale uint64
	if err := ch.QueryRowContext(ctx, `SELECT uniqExact(session_id) FROM pulse.events
		WHERE site_id = toUUID(?) AND _deleted = 0 AND excluded = false AND cerberus_verdict_id IS NULL
		  AND event_name = 'pageview' AND timestamp > now64(6) - INTERVAL 5 MINUTE`, siteID).Scan(&stale); err != nil {
		t.Fatalf("count without FINAL: %v", err)
	}
	if stale != 2 {
		t.Fatalf("without FINAL the stale version should still count rt-s1 (2 sessions), got %d — the fixture no longer exercises FINAL", stale)
	}
	compare("after a conviction inside the window", 1)

	// A pageview excluded after it was stored (a page rule, an exclusion edit) reaches ClickHouse as a
	// newer row version too, and with merges still stopped only FINAL keeps the old, counted one out.
	mustMarkExcluded(t, c, s2)
	chLoadSiteFixture(t, c, ch, siteID)
	compare("after an exclusion inside the window", 0)
}

// TestCHRealtimePagesEquivalence pins chdash.Client.RealtimePagesCH (14-11-2026,
// an internal note): the live pages list counts,
// per path, the same sessions RealtimeVisitorsCH counts (a counted pageview in the last five
// minutes, not excluded, not convicted), a session on every path it viewed; most visitors first,
// ties by path, at most limit; and a conviction that lands inside the window removes the session
// at once, as it leaves the realtime view.
//
// MUTATION CHECKS: dropping the conviction predicate counts rt-p-convicted on /a from the start;
// dropping the event_name predicate counts rt-p-click on /c; dropping excluded = false counts
// rt-p-excluded on /a; dropping FINAL keeps rt-p-s7's old, unexcluded row version on /d after the
// exclusion step (a conviction is a hold, not a row version, so only that step needs FINAL).
func TestCHRealtimePagesEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	now := time.Now()

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-s1", visitorID: "rt-p-v1", path: "/a", ts: now.Add(-1 * time.Minute)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-s1", visitorID: "rt-p-v1", path: "/b", ts: now.Add(-2 * time.Minute)})
	s2 := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-s2", visitorID: "rt-p-v2", path: "/b", ts: now.Add(-3 * time.Minute)})
	s7 := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-s7", visitorID: "rt-p-v7", path: "/d", ts: now.Add(-1 * time.Minute)})
	conv := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-convicted", visitorID: "rt-p-v3", path: "/a", ts: now.Add(-90 * time.Second)})
	mustMarkConvicted(t, c, siteID, "rt-p-convicted", conv)
	ex := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-excluded", visitorID: "rt-p-v4", path: "/a", ts: now.Add(-1 * time.Minute)})
	mustMarkExcluded(t, c, ex)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-old", visitorID: "rt-p-v5", path: "/c", ts: now.Add(-10 * time.Minute)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rt-p-click", visitorID: "rt-p-v6", eventName: "click", path: "/c", ts: now.Add(-1 * time.Minute)})
	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	render := func(pages []chdash.RealtimePage) string {
		parts := make([]string, 0, len(pages))
		for _, p := range pages {
			parts = append(parts, fmt.Sprintf("%s=%d", p.Path, p.Visitors))
		}
		return strings.Join(parts, " ")
	}
	check := func(step string, limit int, want string) {
		t.Helper()
		pages, err := cc.RealtimePagesCH(ctx, siteID, time.Now(), limit, time.Second)
		if err != nil {
			t.Fatalf("%s: RealtimePagesCH: %v", step, err)
		}
		if got := render(pages); got != want {
			t.Errorf("%s: pages = %q, want %q", step, got, want)
		}
	}
	check("initial", 20, "/b=2 /a=1 /d=1")
	check("limit 2 cuts the tie by path", 2, "/b=2 /a=1")

	// Merges are stopped so every older row version stays beside the newer one.
	if _, err := ch.ExecContext(ctx, `SYSTEM STOP MERGES pulse.events`); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	t.Cleanup(func() { _, _ = ch.ExecContext(context.Background(), `SYSTEM START MERGES pulse.events`) })

	// A conviction inside the window (the orb's late-bot case): the session leaves the list at once.
	mustMarkConvicted(t, c, siteID, "rt-p-s2", s2)
	chLoadSiteFixture(t, c, ch, siteID)
	check("after a conviction inside the window", 20, "/a=1 /b=1 /d=1")

	// A pageview excluded after it was stored reaches ClickHouse as a newer row version; only FINAL
	// keeps the old, counted version out.
	mustMarkExcluded(t, c, s7)
	chLoadSiteFixture(t, c, ch, siteID)
	check("after an exclusion inside the window", 20, "/a=1 /b=1")

	if _, err := cc.RealtimePagesCH(ctx, siteID, time.Now(), 0, time.Second); err == nil {
		t.Error("limit 0 was accepted, want an error")
	}
}
