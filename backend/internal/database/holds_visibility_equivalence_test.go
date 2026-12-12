//go:build !community

package database_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestHeldSessionHiddenWholeOnBothEngines is the Phase 3 read switch's equivalence (design
// 09-10-2026-phase3-conviction-holds-design.md §1.3, §6.1). One site-day, three sessions:
//
//   - keep: an ordinary visit;
//   - mixed: one marked row and an unmarked row five minutes later — the production shape (every
//     unmarked row of a held session measured on 10-10-2026 arrived after the session's last mark);
//   - released (third part): the mixed session after its mark is cleared, its ClickHouse hold a
//     tombstone over an older live version with merges stopped.
//
// Each step asserts the ClickHouse dashboard build against the Postgres per-card oracles
// (p224vCompareEverything), the billing count on both engines (the IN-list scope), the nightly
// drift check's live count (CountVisiblePageviews) against the build, and the exact expected
// numbers, so a defect common to both engines cannot hide behind the comparison.
//
// Mutations, each killed here: the ClickHouse fragment missing from buildCHMarksSQL (the build counts
// the tail, the oracle does not); the Postgres fragment missing from GetStatsForDateRange (the other
// way round); a wrong holds scope (`!=` for `=`: the held set is the other sites', the tail comes
// back); FINAL dropped from the fragment's subquery (the released session stays hidden on ClickHouse
// only); CERBERUS_HOLDS_VISIBILITY ignored (off still hides the tail).
func TestHeldSessionHiddenWholeOnBothEngines(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ch := chRawConn(t)
	ctx := context.Background()
	if _, err := ch.Exec(`SYSTEM STOP MERGES pulse.conviction_holds`); err != nil {
		t.Fatalf("SYSTEM STOP MERGES pulse.conviction_holds: %v", err)
	}
	t.Cleanup(func() { _, _ = ch.Exec(`SYSTEM START MERGES pulse.conviction_holds`) })
	var orgID string
	if err := c.DB().QueryRow(`SELECT organization_id::text FROM sites WHERE id = $1`, siteID).Scan(&orgID); err != nil {
		t.Fatalf("site org: %v", err)
	}

	now := time.Now().In(rrLoc)
	start := bruDate(now.Year(), now.Month(), now.Day()).AddDate(0, 0, -2)
	end := start.AddDate(0, 0, 1).Add(-time.Microsecond)
	at := func(h, m int) time.Time { return start.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hv-keep", visitorID: "hv-v1", path: "/keep", country: "BE", ts: at(9, 0), engagedDuration: rrF64(11)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hv-keep", visitorID: "hv-v1", path: "/keep-2", country: "BE", ts: at(9, 1), engagedDuration: rrF64(12)})
	markedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hv-mixed", visitorID: "hv-v2", path: "/marked", country: "FR", ts: at(10, 0), engagedDuration: rrF64(30)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hv-mixed", visitorID: "hv-v2", path: "/tail", country: "FR", ts: at(10, 5), engagedDuration: rrF64(40)})
	mustMarkConvicted(t, c, siteID, "hv-mixed", markedID)
	chLoadSiteFixture(t, c, ch, siteID) // derives and copies the hold (chLoadSiteHolds)

	var pgHolds, chHolds int
	if err := c.DB().QueryRow(`SELECT count(*) FROM cerberus_session_holds WHERE site_id = $1`, siteID).Scan(&pgHolds); err != nil {
		t.Fatalf("count postgres holds: %v", err)
	}
	if err := ch.QueryRow(`SELECT count() FROM pulse.conviction_holds FINAL WHERE site_id = ? AND _deleted = 0`, siteID).Scan(&chHolds); err != nil {
		t.Fatalf("count clickhouse holds: %v", err)
	}
	if pgHolds != 1 || chHolds != 1 {
		t.Fatalf("fixture holds: postgres %d, clickhouse %d, want 1 and 1", pgHolds, chHolds)
	}

	check := func(name string, wantPageviews, wantVisitors int, tailVisible bool) {
		t.Helper()
		dash := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
		p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "hour", 10, 250, 100, false, dash)
		if dash.Stats.Pageviews != wantPageviews || dash.Stats.Visitors != wantVisitors {
			t.Errorf("%s: ClickHouse build %d pageviews / %d visitors, want %d / %d", name, dash.Stats.Pageviews, dash.Stats.Visitors, wantPageviews, wantVisitors)
		}
		sawTail := false
		for _, p := range dash.TopPages {
			sawTail = sawTail || p.Path == "/tail"
		}
		if sawTail != tailVisible {
			t.Errorf("%s: /tail on the pages card = %v, want %v", name, sawTail, tailVisible)
		}
		pg, err := c.GetOrgPageviewUsage(ctx, orgID, start, end)
		if err != nil {
			t.Fatalf("%s: GetOrgPageviewUsage: %v", name, err)
		}
		chn, err := cc.GetOrgPageviewUsageCH(ctx, []string{siteID}, start, end, time.Now(), time.Second)
		if err != nil {
			t.Fatalf("%s: GetOrgPageviewUsageCH: %v", name, err)
		}
		if int(pg) != wantPageviews || int(chn) != wantPageviews {
			t.Errorf("%s: billed pageviews postgres %d, clickhouse %d, want %d", name, pg, chn, wantPageviews)
		}
		live, err := c.CountVisiblePageviews(ctx, siteID, start, end)
		if err != nil {
			t.Fatalf("%s: CountVisiblePageviews: %v", name, err)
		}
		if live != wantPageviews {
			t.Errorf("%s: the drift check's live count is %d, the build %d", name, live, dash.Stats.Pageviews)
		}
	}

	// keep's two pageviews; the held session is gone whole, its unmarked /tail with it.
	check("held session hidden", 2, 1, false)

	database.SetHoldsVisibility(false)
	t.Cleanup(func() { database.SetHoldsVisibility(true) })
	// The rollback state: as before the switch, the unmarked /tail counts.
	check("CERBERUS_HOLDS_VISIBILITY=off", 3, 2, true)
	database.SetHoldsVisibility(true)

	// Release: the mark is cleared in Postgres; reloading tombstones the ClickHouse hold over its
	// older live version (merges stopped, so FINAL must do the collapsing) and Postgres' sync deletes
	// its own. Every row of the session counts again.
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = NULL WHERE id = $1`, markedID); err != nil {
		t.Fatalf("clear mark: %v", err)
	}
	chLoadSiteFixture(t, c, ch, siteID)
	var versions int
	if err := ch.QueryRow(`SELECT count() FROM pulse.conviction_holds WHERE site_id = ?`, siteID).Scan(&versions); err != nil {
		t.Fatalf("count hold versions: %v", err)
	}
	if versions < 2 {
		t.Fatalf("the released hold has %d stored version(s); the FINAL case needs the live one and its tombstone unmerged", versions)
	}
	check("hold released", 4, 2, true)
}

// heldSessionsFragment matches either engine's rendering of the held-session fragment.
var heldSessionsFragment = regexp.MustCompile(
	` AND \([a-z.]*site_id, [a-z.]*session_id\) NOT IN \(SELECT site_id, session_id FROM pulse\.conviction_holds FINAL WHERE _deleted = 0 AND site_id (?:= \{[a-z_]+:UUID\}|IN \{[a-z_]+:Array\(UUID\)\})\)` +
		`| AND NOT EXISTS \(SELECT 1 FROM cerberus_session_holds held WHERE held\.site_id = [a-z_]+\.site_id AND held\.session_id = [a-z_]+\.session_id\)`)

// perRowMarkCH matches MarkedRowsExcludedCH's rendering under CERBERUS_HOLDS_VISIBILITY=off.
var perRowMarkCH = regexp.MustCompile(` AND [a-z.]*cerberus_verdict_id IS NULL`)

// TestHoldsVisibilityOffRendersThePreSwitchStatements pins the rollback lever: with
// CERBERUS_HOLDS_VISIBILITY=off every statement renders exactly as it did before the switch. On, a
// Postgres statement renders the same text plus the fragment and nothing else, and a ClickHouse
// statement renders it with the per-row mark REPLACED by the fragment (Phase 4 §4A.15: the held set is
// the only conviction record a ClickHouse read filters on) — no `cerberus_verdict_id IS NULL` left.
// (The day-state build's twin, and the DefHash that moves with it, is daystate's
// TestDefHashMovesWithHoldsVisibility.)
//
// Mutations: render the fragment regardless of the mode (off then still contains it); render the
// per-row mark regardless of the mode (on then still contains it).
func TestHoldsVisibilityOffRendersThePreSwitchStatements(t *testing.T) {
	steps := []database.FunnelStep{{Order: 1, Type: "exact", Value: "/a"}, {Order: 2, Type: "exact", Value: "/b"}}
	render := func() map[string]string {
		out := map[string]string{
			"VisitorRawSessionKeysCHSQL":    database.VisitorRawSessionKeysCHSQL(2),
			"VisitorActiveKeysCHSQL":        database.VisitorActiveKeysCHSQL(),
			"VisitorRawAggCHSQL":            database.VisitorRawAggCHSQL(2),
			"VisitorRawVisitsByKeysCHSQL":   database.VisitorRawVisitsByKeysCHSQL(chevents.Columns, 2),
			"VisitEventsCHSQL":              database.VisitEventsCHSQL(chevents.Columns),
			"VisitRollupDaySelectCH":        database.VisitRollupDaySelectCH(chevents.Columns),
			"PageDailyDayCHSQL":             database.PageDailyDayCHSQL(),
			"PageDailyRowsSQL":              database.PageDailyRowsSQL(),
			"PathCensusCHSQL":               database.PathCensusCHSQL(),
			"PathCensusSQL":                 database.PathCensusSQL(),
			"JourneyDayCHSQL":               database.JourneyDayCHSQL(chevents.Columns),
			"JourneyDayRowsSQL":             database.JourneyDayRowsSQL(),
			"OrgPageviewUsageClickHouseSQL": database.OrgPageviewUsageClickHouseSQL(),
			"OrgEventsByMonthClickHouseSQL": database.OrgEventsByMonthClickHouseSQL(),
			"SiteEventsClickHouseSQL":       database.SiteEventsClickHouseSQL(),
			"TodaySinglePassSetup":          strings.Join(database.TodaySinglePassClickHouseSetupSQL(), ";\n"),
			"TodaySinglePassSetupFiltered":  strings.Join(database.BuildTodaySinglePassClickHouseSetupSQLFiltered(" AND path = {wf0:String}", "path = {wf0:String}"), ";\n"),
			"TodaySinglePassImportedSetup":  strings.Join(database.BuildTodaySinglePassClickHouseImportedSetupSQL(), ";\n"),
		}
		q, _ := database.FunnelDayCHSQL(steps, "", "", "")
		out["FunnelDayCHSQL"] = q
		q, _ = database.FunnelExitPagesCHSQL(steps, 0, "", "", "")
		out["FunnelExitPagesCHSQL"] = q
		// * A dimension filter keeps whole visits through a second read of pulse.events, which
		// * follows the switch like the statement's own scan.
		q, _ = database.FunnelDayCHSQL(steps, " AND path = {wf0:String}", "", "")
		out["FunnelDayCHSQL filtered"] = q
		q, _ = database.FunnelExitPagesCHSQL(steps, 0, " AND path = {wf0:String}", "", "")
		out["FunnelExitPagesCHSQL filtered"] = q
		return out
	}
	if !database.HoldsVisibility() {
		t.Fatal("the process default must hide held sessions")
	}
	on := render()
	database.SetHoldsVisibility(false)
	t.Cleanup(func() { database.SetHoldsVisibility(true) })
	off := render()
	for name, o := range on {
		f := off[name]
		if strings.Contains(f, "conviction_holds") || strings.Contains(f, "cerberus_session_holds") {
			t.Errorf("%s renders the held-session fragment with CERBERUS_HOLDS_VISIBILITY=off", name)
		}
		if !strings.Contains(o, "conviction_holds") && !strings.Contains(o, "cerberus_session_holds") {
			t.Errorf("%s does not render the held-session fragment by default", name)
		}
		clickhouse := strings.Contains(o, "pulse.")
		if clickhouse && strings.Contains(o, "cerberus_verdict_id IS NULL") {
			t.Errorf("%s still filters on the per-row mark by default: on ClickHouse the held set is the only conviction record", name)
		}
		if clickhouse {
			if !strings.Contains(f, "cerberus_verdict_id IS NULL") {
				t.Errorf("%s lost the per-row mark under CERBERUS_HOLDS_VISIBILITY=off: the rollback state would hide no conviction", name)
			}
			f = perRowMarkCH.ReplaceAllString(f, "")
		}
		if stripped := heldSessionsFragment.ReplaceAllString(o, ""); stripped != f {
			t.Errorf("%s differs between the modes by more than the conviction filter", name)
		}
	}
}
