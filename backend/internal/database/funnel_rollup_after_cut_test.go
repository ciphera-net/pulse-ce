package database_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// The funnels rollup kind after the ingest cut (an internal note
// §4A.14, "The funnels rollup kind after the cut"). After the cut the rollup writer keeps running for
// the funnels kind (pulse.funnel_daily, every saved-funnel view's stored days) and never reads Postgres
// `events`: its site discovery and its conviction-driven dirty marks come from ClickHouse. Real
// ClickHouse (cdc-test.yml's chdash-equivalence step), the production-shaped users.
// ══════════════════════════════════════════════════════════════════════════════════════════════

// chAvailable starts cc's availability probe and waits for it, as cmd/server's router expects.
func chAvailable(t *testing.T, cc *chdash.Client) {
	t.Helper()
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
}

// TestRollupWriterDiscoveryIsTheSameOnBothEngines: on the same traffic (each Postgres row copied into
// pulse.events as pulse-cdc writes it) the writer's discovery on ClickHouse (CH_READ_ROLLUP_DISCOVERY
// on: chdash EventSiteIDsCH through database.DiscoverSites) returns exactly the sites the Postgres probe
// returns for its window: a site with a row two hours ago, and not a site whose only row is six days
// old (before the window) nor one with no row. Then what only ClickHouse can see after the cut: a site
// whose rows were written after it (none in Postgres) is found; a site whose only row is a tombstone,
// and one `sites` no longer has, are not. After the cut the Postgres probe is never the answer: with
// the surface off the discovery is refused.
//
// MUTATION CHECKS: discoverActiveSiteIDsForRollups calling the Postgres leaf only (the post-cut site is
// missing); the window not passed (the six-day-old site is found).
func TestRollupWriterDiscoveryIsTheSameOnBothEngines(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	pg := dbtesting.OpenDB(t)
	ctx := context.Background()
	for _, months := range []int{-1, 0} {
		if _, err := pg.DB().Exec(`SELECT create_monthly_partition($1)`, months); err != nil {
			t.Fatal(err)
		}
	}
	org := dbtesting.SeedOrg(t, pg)
	inWindow, beforeWindow, none := dbtesting.SeedSite(t, pg, org).ID, dbtesting.SeedSite(t, pg, org).ID, dbtesting.SeedSite(t, pg, org).ID
	postCut, tombOnly := dbtesting.SeedSite(t, pg, org).ID, dbtesting.SeedSite(t, pg, org).ID
	gone := uuid.NewString()
	now := time.Now().UTC()
	pgRow := func(site string, ts time.Time) {
		t.Helper()
		if _, err := pg.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
			VALUES ($1, $2, 's', 'pageview', '/', 'desktop', $3, false)`, uuid.NewString(), site, ts); err != nil {
			t.Fatal(err)
		}
	}
	pgRow(inWindow, now.Add(-2*time.Hour))
	pgRow(beforeWindow, now.AddDate(0, 0, -6))
	t.Cleanup(func() {
		_, _ = pg.DB().Exec(`DELETE FROM events WHERE site_id = $1`, inWindow)
		_, _ = pg.DB().Exec(`DELETE FROM events WHERE site_id = $1`, beforeWindow)
	})
	chLoadSiteFixture(t, pg, ch, inWindow)
	chLoadSiteFixture(t, pg, ch, beforeWindow)
	ver := uint64(time.Now().UnixNano())
	chRow := func(site string, deleted uint8) {
		t.Helper()
		ver++
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, _version, _deleted)
			VALUES (?, ?, 's', 'pageview', '/', 'desktop', ?, ?, ?)`, uuid.NewString(), site, chMicros(now.Add(-time.Hour)), ver, deleted); err != nil {
			t.Fatal(err)
		}
	}
	chRow(postCut, 0)
	chRow(tombOnly, 1)
	chRow(gone, 0)
	t.Cleanup(func() {
		for _, s := range []string{inWindow, beforeWindow, postCut, tombOnly, gone} {
			_, _ = ch.ExecContext(context.Background(), `DELETE FROM pulse.events WHERE site_id = ?`, s)
		}
	})

	chAvailable(t, cc)
	database.SetEventSitesCHArm(cc.EventSitesCHArm(30 * time.Second))
	t.Cleanup(func() { database.SetEventSitesCHArm(nil); database.SetCHReadModeResolver(nil) })
	discover := func(mode config.CHReadMode) (map[string]bool, error) {
		database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{
			database.CHRollupDiscoverySurface: mode,
		}}))
		ids, err := aggregator.RollupWriterSites(ctx, pg, now)
		set := map[string]bool{}
		for _, id := range ids {
			set[id] = true
		}
		return set, err
	}
	onPG, err := discover(config.CHReadOff)
	if err != nil {
		t.Fatalf("on Postgres: %v", err)
	}
	onCH, err := discover(config.CHReadOn)
	if err != nil {
		t.Fatalf("on ClickHouse: %v", err)
	}
	for name, site := range map[string]string{"in the window": inWindow, "before the window": beforeWindow, "no row": none} {
		if onPG[site] != onCH[site] {
			t.Errorf("site %s: Postgres %v, ClickHouse %v on the same traffic", name, onPG[site], onCH[site])
		}
	}
	if !onPG[inWindow] || onPG[beforeWindow] || onPG[none] {
		t.Fatalf("fixture self-check: Postgres found in-window %v, before-window %v, no-row %v", onPG[inWindow], onPG[beforeWindow], onPG[none])
	}
	if !onCH[postCut] {
		t.Error("a site whose rows were written after the cut was not discovered: none of its funnel days would be confirmed")
	}
	if onCH[tombOnly] || onCH[gone] {
		t.Errorf("tombstone-only %v, not in `sites` %v; want neither discovered", onCH[tombOnly], onCH[gone])
	}

	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	if _, err := discover(config.CHReadOff); !errors.Is(err, database.ErrPostgresEventsRetired) {
		t.Fatalf("after the cut with the surface off: %v; want the Postgres probe refused", err)
	}
}

// TestFunnelRollupKindRunsOnClickHouseAfterTheCut, end to end, with the cut on (Postgres `events`
// retired, the hold the conviction, every read surface the writer uses on ClickHouse, the funnels kind
// the only one registered: the dashboard kind no longer exists, migration 242):
//
//  1. A pre-cut day (six days ago, outside today/yesterday/the day before) is written: three entrants,
//     two reach step 2 (one of them the session convicted later).
//  2. Events land in ClickHouse ONLY (yesterday: two entrants, both reach step 2; nothing in Postgres)
//     and one writer pass computes yesterday from them: the site is found by the ClickHouse discovery
//     alone and the day is stored and confirmed. The pass writes no dashboard kind row.
//  3. After the cut, a session on the pre-cut day and one on yesterday are convicted through the real
//     path (MoveToQuarantine: under the cut it writes holds, carried to pulse.conviction_holds here as
//     pulse-cdc carries them). The next pass derives both from the ledger with their spans from
//     ClickHouse, dirties both days and recomputes them: the stored numbers change (the pre-cut day
//     3/2 → 2/1, yesterday 2/2 → 1/1). The readers would otherwise keep serving the old ones forever,
//     since they serve a confirmed day dirty or not.
//
// MUTATION CHECKS: the discovery on the Postgres probe only (step 2's pass is refused, yesterday is
// never stored); the conviction derivation on its old Postgres join (yesterday's session has no Postgres
// row: yesterday is never dirtied and stays 2/2); the dirty rows not read (neither day changes).
func TestFunnelRollupKindRunsOnClickHouseAfterTheCut(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	w := fdWriter(t)
	pg := dbtesting.OpenDB(t)
	ctx := context.Background()
	for _, months := range []int{-1, 0} {
		if _, err := pg.DB().Exec(`SELECT create_monthly_partition($1)`, months); err != nil {
			t.Fatal(err)
		}
	}
	site := dbtesting.SeedSite(t, pg, dbtesting.SeedOrg(t, pg)).ID
	loc := rrLoc
	if _, err := pg.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, site, loc.String()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM events WHERE site_id = $1`, `DELETE FROM rollup_state WHERE site_id = $1`,
			`DELETE FROM cerberus_decisions WHERE site_id = $1`, `DELETE FROM cerberus_session_holds WHERE site_id = $1`, `DELETE FROM funnels WHERE site_id = $1`} {
			_, _ = pg.DB().Exec(q, site)
		}
		for _, q := range []string{`DELETE FROM pulse.events WHERE site_id = ?`, `DELETE FROM pulse.conviction_holds WHERE site_id = ?`, `DELETE FROM pulse.funnel_daily WHERE site_id = ?`} {
			_, _ = ch.ExecContext(context.Background(), q, site)
		}
	})
	funnel, err := pg.CreateFunnel(dbtesting.FixtureCtx(ctx), site, "after-the-cut", "", []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}

	localNow := time.Now().In(loc)
	today := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	preCut, yesterday := today.AddDate(0, 0, -6), today.AddDate(0, 0, -1)
	ver := uint64(time.Now().UnixNano())
	chEvent := func(session, path string, ts time.Time) {
		t.Helper()
		ver++
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted)
			VALUES (?, ?, ?, 'pageview', ?, 'desktop', ?, false, ?, 0)`, uuid.NewString(), site, session, path, chMicros(ts), ver); err != nil {
			t.Fatal(err)
		}
	}
	bothEngines := func(session, path string, ts time.Time) {
		t.Helper()
		if _, err := pg.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', $4, 'desktop', $5, false)`, uuid.NewString(), site, session, path, ts); err != nil {
			t.Fatal(err)
		}
		chEvent(session, path, ts)
	}
	// The pre-cut day's history is in both stores (pulse-cdc copied it).
	bothEngines("keep-1", "/", preCut.Add(9*time.Hour))
	bothEngines("keep-1", "/pricing", preCut.Add(9*time.Hour+time.Minute))
	bothEngines("bot-1", "/", preCut.Add(10*time.Hour))
	bothEngines("bot-1", "/pricing", preCut.Add(10*time.Hour+time.Minute))
	bothEngines("solo", "/", preCut.Add(11*time.Hour))
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatal(err)
	}

	// The cut, as cmd/server wires it for the writer.
	chAvailable(t, cc)
	database.SetFunnelDailyCHWriter(w)
	database.SetFunnelDailyCHArm(cc.FunnelDailyCHArm(30*time.Second, 5*time.Second))
	// The real discovery statement, kept to this test's site: the shared test ClickHouse holds other
	// tests' recent rows, whose sites' days this test has no business writing.
	database.SetEventSitesCHArm(func(ctx context.Context, from, to time.Time) (map[string]bool, error) {
		all, err := cc.EventSiteIDsCH(ctx, from, to)
		if err != nil {
			return nil, err
		}
		return map[string]bool{site: all[site]}, nil
	})
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{
		database.CHRollupDiscoverySurface: config.CHReadOn,
		database.CHFunnelDailySurface:     config.CHReadOn,
	}}))
	database.SetConvictionSpans(cc)
	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() {
		database.SetPostgresEventsRetired(false)
		database.SetConvictionSpans(nil)
		database.SetCHReadModeResolver(nil)
		database.SetEventSitesCHArm(nil)
		database.SetFunnelDailyCHArm(nil)
		database.SetFunnelDailyCHWriter(nil)
	})

	stored := func(day time.Time) [2]int64 {
		t.Helper()
		rows, _ := fdCHRows(t, ch, site)
		date := day.Format("2006-01-02")
		var out [2]int64
		for i := range out {
			r, ok := rows[fmt.Sprintf("%s|%s|%d", date, funnel.ID, i+1)]
			if !ok {
				return [2]int64{-1, -1}
			}
			out[i] = r.Reached
		}
		return out
	}

	// 1. The pre-cut day, written.
	if _, err := aggregator.WriteKindRollupForDay(ctx, pg, aggregator.RollupKindFunnels, site, preCut, preCut.AddDate(0, 0, 1), aggregator.DayKindBackfill); err != nil {
		t.Fatalf("write the pre-cut day: %v", err)
	}
	if got := stored(preCut); got != [2]int64{3, 2} {
		t.Fatalf("fixture self-check: the pre-cut day stores %v, want [3 2]", got)
	}

	// 2. Events in ClickHouse only, and a pass.
	chEvent("keep-2", "/", yesterday.Add(9*time.Hour))
	chEvent("keep-2", "/pricing", yesterday.Add(9*time.Hour+time.Minute))
	chEvent("bot-2", "/", yesterday.Add(10*time.Hour))
	chEvent("bot-2", "/pricing", yesterday.Add(10*time.Hour+time.Minute))
	aggregator.NewRollupWriter(pg, time.Hour).RunOnce(ctx)
	if got := stored(yesterday); got != [2]int64{2, 2} {
		t.Fatalf("yesterday, from rows in ClickHouse only, stores %v after a pass; want [2 2]", got)
	}
	var confirmed bool
	if err := pg.DB().QueryRow(`SELECT computed_at >= $3 FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
		site, yesterday.Format("2006-01-02"), yesterday.AddDate(0, 0, 1)).Scan(&confirmed); err != nil || !confirmed {
		t.Fatalf("yesterday's rollup_state after the pass: confirmed %v, %v; want written after its end", confirmed, err)
	}
	var dashboardRows int
	if err := pg.DB().QueryRow(`SELECT count(*) FROM rollup_state WHERE site_id = $1 AND kind = 'dashboard'`, site).Scan(&dashboardRows); err != nil || dashboardRows != 0 {
		t.Fatalf("dashboard kind rows after a pass under the cut: %d, %v; want none", dashboardRows, err)
	}

	// 3. The bot filter holds two sessions after the cut, one on the pre-cut day and one on yesterday. It
	// writes pulse.conviction_holds directly, at a nanosecond version, and records no decision; the rollup
	// writer's dirty marks learn of the holds from those writes (database.ConvictionChangedSpans).
	//
	// The version is the clock AT THE WRITE, as the settle loop's is (botfiltersettle: now.UnixNano()). The
	// writer recomputes a day only when a change is newer than the day's computation (computed_at <
	// decided_at), and yesterday was computed by the pass above, after this test's first version was taken:
	// a hold stamped with that older version reads as already incorporated and nothing is recomputed.
	if now := uint64(time.Now().UnixNano()); now > ver {
		ver = now
	}
	for _, h := range []struct {
		session string
		at      time.Time
	}{{"bot-1", preCut.Add(10 * time.Hour)}, {"bot-2", yesterday.Add(10 * time.Hour)}} {
		ver++
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds (site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0)`, site, h.session, uuid.NewString(), chMicros(h.at), chMicros(h.at.Add(time.Minute)), chMicros(time.Now().UTC()), ver); err != nil {
			t.Fatal(err)
		}
	}
	aggregator.NewRollupWriter(pg, time.Hour).RunOnce(ctx)
	if got := stored(preCut); got != [2]int64{2, 1} {
		t.Errorf("the pre-cut day stores %v after a hold made after the cut, want [2 1]", got)
	}
	if got := stored(yesterday); got != [2]int64{1, 1} {
		t.Errorf("yesterday stores %v after a hold of a session whose rows are only in ClickHouse, want [1 1]", got)
	}
}
