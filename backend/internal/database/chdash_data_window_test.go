package database_test

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// TestCHFirstCountedPageviewEquivalence pins chdash.Client.FirstCountedPageviewCH against the
// Postgres leaf it replaces (firstCountedPageview, through FirstCountedPageviewAt; PUL-17): the
// first counted native pageview — not a custom event, not an excluded or convicted pageview — and
// an empty site has none. Then a conviction lands on that first pageview AFTER ClickHouse holds it
// (merges stopped, so the stale unconvicted version is still there): the ordered candidate is that
// stale row, the FINAL confirmation over its day finds nothing counted, and the search must move on
// to the next counted pageview two days later.
//
// MUTATION CHECKS: returning the candidate without the FINAL confirmation answers the convicted
// pageview; giving up after an unconfirmed window answers "none".
func TestCHFirstCountedPageviewEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	at := func(d, h int) time.Time { return time.Date(2026, time.September, d, h, 0, 0, 0, rrLoc) }

	compare := func(step string, want *time.Time) {
		t.Helper()
		pg, err := c.FirstCountedPageviewAt(ctx, siteID)
		if err != nil {
			t.Fatalf("%s: FirstCountedPageviewAt: %v", step, err)
		}
		ch, err := cc.FirstCountedPageviewCH(ctx, siteID, time.Now(), time.Second)
		if err != nil {
			t.Fatalf("%s: FirstCountedPageviewCH: %v", step, err)
		}
		if !sameFirst(pg, sql.NullTime{}) && want == nil {
			t.Fatalf("%s: Postgres oracle found %v, fixture expects none", step, pg)
		}
		if want != nil && (pg == nil || !pg.Equal(*want)) {
			t.Fatalf("%s: Postgres oracle = %v, fixture expects %v (fixture/oracle mismatch)", step, pg, *want)
		}
		if !sameFirst(pg, ch) {
			t.Errorf("%s: Postgres %v, ClickHouse %+v", step, pg, ch)
		}
	}

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)
	compare("empty site", nil)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fw-ev", visitorID: "fw-v0", eventName: "signup", path: "/a", ts: at(20, 10)})
	ex := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fw-ex", visitorID: "fw-v1", path: "/a", ts: at(20, 11)})
	mustMarkExcluded(t, c, ex)
	conv := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fw-conv", visitorID: "fw-v2", path: "/a", ts: at(21, 9)})
	mustMarkConvicted(t, c, siteID, "fw-conv", conv)
	first := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fw-a", visitorID: "fw-v3", path: "/a", ts: at(23, 8)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fw-b", visitorID: "fw-v4", path: "/b", ts: at(25, 12)})
	chLoadSiteFixture(t, c, ch, siteID)
	want := at(23, 8)
	compare("first counted pageview", &want)

	if _, err := ch.ExecContext(ctx, `SYSTEM STOP MERGES pulse.events`); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	t.Cleanup(func() { _, _ = ch.ExecContext(context.Background(), `SYSTEM START MERGES pulse.events`) })
	mustMarkConvicted(t, c, siteID, "fw-a", first)
	chLoadSiteFixture(t, c, ch, siteID)
	want = at(25, 12)
	compare("first counted pageview convicted after ClickHouse held it", &want)
}

func sameFirst(pg *time.Time, ch sql.NullTime) bool {
	if pg == nil || !ch.Valid {
		return pg == nil && !ch.Valid
	}
	return pg.Equal(ch.Time)
}
