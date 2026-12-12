package daystate_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// dsSeedHold writes one pulse.conviction_holds row (deleted: a release's tombstone) at version ver.
func dsSeedHold(t *testing.T, db *sql.DB, siteID, sessionID string, ts time.Time, ver uint64, deleted bool) {
	t.Helper()
	var del uint8
	if deleted {
		del = 1
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO conviction_holds
		(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		siteID, sessionID, uuid.New().String(), ts, ts, ts, ver, del); err != nil {
		t.Fatalf("dsSeedHold: %v", err)
	}
}

// TestBuildAndMergeHidesAHeldSessionWhole is the per-day state's equivalence for the Phase 3 read
// switch (design 09-10-2026-phase3-conviction-holds-design.md §6.1): a session with one marked row
// and one unmarked row after it — the production shape, a pageview that arrived after the
// conviction — is held, and both the day build and the raw build drop the WHOLE session; a released
// hold (its newest version a tombstone, merges stopped so the older live version is still on disk)
// hides nothing. With CERBERUS_HOLDS_VISIBILITY=off both derivations show the unmarked row again,
// as before the switch.
//
// Mutations: the anti-join missing from buildMarksSQL (the build counts the tail, the raw build does
// not); FINAL missing from the fragment's subquery (the released session stays hidden).
func TestBuildAndMergeHidesAHeldSessionWhole(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)
	if _, err := db.Exec(`SYSTEM STOP MERGES conviction_holds`); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`SYSTEM START MERGES conviction_holds`) })

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day := time.Date(2026, 3, 11, 0, 0, 0, 0, loc)
	dsSeed(t, db, siteID, []rawEvent{
		{sessionID: "keep", visitorID: "v1", path: "/", ts: day.Add(9 * time.Hour)},
		{sessionID: "keep", visitorID: "v1", path: "/pricing", ts: day.Add(9*time.Hour + time.Minute)},
		{sessionID: "mixed", visitorID: "v2", path: "/marked", ts: day.Add(10 * time.Hour), cerberusConvicted: true},
		{sessionID: "mixed", visitorID: "v2", path: "/tail", ts: day.Add(10*time.Hour + 5*time.Minute)},
		{sessionID: "released", visitorID: "v3", path: "/back", ts: day.Add(11 * time.Hour)},
	})
	ver := uint64(time.Now().UnixNano())
	dsSeedHold(t, db, siteID, "mixed", day.Add(10*time.Hour), ver, false)
	dsSeedHold(t, db, siteID, "released", day.Add(11*time.Hour), ver, false)
	dsSeedHold(t, db, siteID, "released", day.Add(11*time.Hour), ver+1, true)
	dsSetWatermark(t, db, 1000)
	cc := dsChClient(t, addr)

	check := func(name string, wantPageviews, wantVisitors int) {
		t.Helper()
		res := buildDay(t, db, siteID, day, loc)
		raw := dsRawDashboard(t, cc, siteID, day, day.AddDate(0, 0, 1), loc)
		got := mergeHeadline(t, db, siteID, []time.Time{day}, []uint64{res.Generation})
		if int(got.Pageviews) != raw.Stats.Pageviews || int(got.Visitors) != raw.Stats.Visitors {
			t.Errorf("%s: state %d pageviews / %d visitors, raw build %d / %d", name, got.Pageviews, got.Visitors, raw.Stats.Pageviews, raw.Stats.Visitors)
		}
		if raw.Stats.Pageviews != wantPageviews || raw.Stats.Visitors != wantVisitors {
			t.Errorf("%s: raw build %d pageviews / %d visitors, want %d / %d", name, raw.Stats.Pageviews, raw.Stats.Visitors, wantPageviews, wantVisitors)
		}
		paths := map[string]bool{}
		for _, p := range raw.TopPages {
			paths[p.Path] = true
		}
		if paths["/tail"] != (wantPageviews == 4) {
			t.Errorf("%s: /tail on the pages card = %v", name, paths["/tail"])
		}
		if !paths["/back"] {
			t.Errorf("%s: the released session's page is missing: a tombstoned hold still hides it", name)
		}
	}
	// keep (2) + released (1); the held session's unmarked /tail is gone with it.
	check("held sessions hidden", 3, 2)

	database.SetHoldsVisibility(false)
	t.Cleanup(func() { database.SetHoldsVisibility(true) })
	// keep (2) + mixed's unmarked /tail (1) + released (1).
	check("CERBERUS_HOLDS_VISIBILITY=off", 4, 3)
}
