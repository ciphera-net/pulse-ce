package database_test

import (
	"context"
	"database/sql"
	"sort"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// ds_visit's definition (database.VisitRollupDaySelectCH, written by daystate.InsertVisitSQL)
// against the retired visits rollup writer's Postgres row source, frozen here as the oracle.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Until visit_rollup was retired (09/10-10-2026) these tests compared the writer's two day reads,
// Postgres (rollup_visit_all_ev + VisitRollupRowsSQL) and ClickHouse (VisitRollupDaySelectCH),
// through database.ComputeVisitRollupDay. The writer and its Postgres leaf are gone; the ClickHouse
// statement lives on as ds_visit's definition. The proof is kept the other way round: the Postgres
// statement is FROZEN below, test-only, byte for byte what the writer ran, and the rows per-day
// state actually STORES — built by the real builder, read back through the state arm the Visitors
// reads use — must equal it field for field. That is the per-visit row the whole-read suites
// (chread_visitors_state_test.go) only see through aggregates: span, counts, duration/signal,
// entry/exit/referrer, the nine "latest observed" dimensions, and the per-VISIT key.

// frozenVisitAllEvSQL and frozenVisitRowsSQL are the retired writer's Postgres row source
// (internal/database/visit_rollup_day.go's buildVisitRollupAllEventsTempTable and
// VisitRollupRowsSQL, as of 36dda04f), composed from the same exported kit they used, with ONE
// deliberate change (03-12-2026, ask 32, an internal note):
// a page's time follows PageTimeExpr's own definition, next_ts over the session's PAGEVIEWS and the
// time summed on pageview rows only (VisitorVisitDurationExpr). The writer took next_ts over every
// event, so a click while a page was read cut the page short and added its own gap; ds_visit's
// statement changed with it (a DefHash move), and the oracle moved with the definition.
const frozenVisitAllEvSQL = `
	CREATE TEMP TABLE rollup_visit_all_ev ON COMMIT DROP AS
	WITH ordered_events AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, path, referrer,
			country, region, city, browser, os, device_type, language, screen_resolution, timezone,
			duration, visible_duration, engaged_duration,
			LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) AS prev_ts,
			LEAD(timestamp) OVER (PARTITION BY session_id, (event_name = 'pageview') ORDER BY timestamp, id) AS next_ts
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL
			AND timestamp >= $2 AND timestamp < $3
	),
	` + database.VisitMarksCTE + `
	SELECT * FROM visit_marks`

const frozenVisitRowsSQL = `
	WITH keyed AS (
		SELECT session_id, visit_no,
			COALESCE(MIN(visitor_id), session_id) AS vkey,
			MIN(timestamp) AS started_at, MAX(timestamp) AS ended_at,
			COUNT(*) FILTER (WHERE event_name = 'pageview') AS pageviews,
			COUNT(*) FILTER (WHERE event_name <> 'pageview') AS events,
			` + database.VisitorVisitDurationExpr + ` AS duration,
			` + database.VisitorVisitSignalExpr + ` AS has_duration_signal
		FROM rollup_visit_all_ev
		GROUP BY session_id, visit_no
	),
	first_touch AS (
		SELECT DISTINCT ON (session_id, visit_no) session_id, visit_no,
			path AS entry_path, referrer
		FROM rollup_visit_all_ev
		WHERE event_name = 'pageview'
		ORDER BY session_id, visit_no, timestamp ASC, id ASC
	),
	last_pv AS (
		SELECT DISTINCT ON (session_id, visit_no) session_id, visit_no,
			path AS exit_path
		FROM rollup_visit_all_ev
		WHERE event_name = 'pageview'
		ORDER BY session_id, visit_no, timestamp DESC, id DESC
	),
	latest AS (
		SELECT DISTINCT ON (session_id, visit_no) session_id, visit_no,
			country, region, city, device_type, browser, os, language, screen_resolution, timezone
		FROM rollup_visit_all_ev
		ORDER BY session_id, visit_no, timestamp DESC, id DESC
	)
	SELECT k.session_id, k.visit_no, k.vkey, k.started_at, k.ended_at,
		k.pageviews, k.events, k.duration, k.has_duration_signal,
		ft.entry_path, ft.referrer, lp.exit_path,
		la.country, la.region, la.city, la.device_type, la.browser, la.os, la.language,
		la.screen_resolution, la.timezone
	FROM keyed k
	LEFT JOIN first_touch ft USING (session_id, visit_no)
	LEFT JOIN last_pv lp USING (session_id, visit_no)
	LEFT JOIN latest la USING (session_id, visit_no)`

// frozenVisitDayRows runs the frozen statements over [dayStart, dayEnd) in a transaction it rolls
// back, every row's month the day's own (the writer set vmonth once per day).
func frozenVisitDayRows(t *testing.T, c *database.Client, siteID string, dayStart, dayEnd time.Time) []database.VisitorLiveVisit {
	t.Helper()
	ctx := context.Background()
	tx, err := c.DB().BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, frozenVisitAllEvSQL, siteID, dayStart, dayEnd); err != nil {
		t.Fatalf("frozen rollup_visit_all_ev: %v", err)
	}
	rows, err := tx.QueryContext(ctx, frozenVisitRowsSQL)
	if err != nil {
		t.Fatalf("frozen visit rows: %v", err)
	}
	defer rows.Close()
	var out []database.VisitorLiveVisit
	for rows.Next() {
		r := database.VisitorLiveVisit{Month: dayStart.Format("2006-01")}
		if err := rows.Scan(&r.SessionID, &r.VisitNo, &r.Key, &r.StartedAt, &r.EndedAt,
			&r.Pageviews, &r.Events, &r.Duration, &r.HasDurationSignal,
			&r.EntryPath, &r.Referrer, &r.ExitPath,
			&r.Country, &r.Region, &r.City, &r.DeviceType, &r.Browser, &r.OS, &r.Language,
			&r.ScreenResolution, &r.Timezone); err != nil {
			t.Fatalf("frozen visit rows: scan: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return normVisits(out)
}

// storedVisitDayRows builds the day through the real per-day state builder and reads back every
// stored visit of keys through the state arm's served-day statement, pinned like a request pins it.
func storedVisitDayRows(t *testing.T, siteID, tz string, day time.Time, keys []string) []database.VisitorLiveVisit {
	t.Helper()
	ctx := database.WithReadSnapshot(context.Background(), time.Now())
	cc := vsStateClient(t)
	pins, err := cc.VisitorStatePin(ctx, siteID, tz, []time.Time{day})
	if err != nil || len(pins) != 1 || !pins[0].Servable {
		t.Fatalf("pin %s: %+v, %v; want a servable built day", day.Format("2006-01-02"), pins, err)
	}
	plan := database.VisitorStatePlan{Days: []string{day.Format("2006-01-02")}, Generations: []uint64{pins[0].Generation}}
	got, err := cc.VisitorStateArms(30*time.Second, 2*time.Second).VisitsByKeys(ctx, siteID, tz, plan, keys)
	if err != nil {
		t.Fatalf("stored visits: %v", err)
	}
	return normVisits(got)
}

func normVisits(rows []database.VisitorLiveVisit) []database.VisitorLiveVisit {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].SessionID != rows[j].SessionID {
			return rows[i].SessionID < rows[j].SessionID
		}
		return rows[i].VisitNo < rows[j].VisitNo
	})
	return rows
}

func visitKeys(rows []database.VisitorLiveVisit) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Key)
	}
	return out
}

// TestVisitDaySelectMatchesTheRetiredWriterDefinition: a non-UTC site (Europe/Brussels), and per
// day, field for field —
//   - a visit of two pageviews whose referrer is on the first and whose full dimension set is on
//     the LATEST (second) pageview only: `latest` must pick the second event's values;
//   - a visit with NO pageview at all: entry/exit/referrer NULL (ClickHouse's argMinIf returns the
//     tuple's zero value, InsertVisitSQL's pageviews > 0 rule forces it back to NULL) while its
//     dimensions are still the event's;
//   - the EU DST fall-back day (26-10-2025, a 25-hour site-local day) carrying the SAME visitor_id
//     as a session on the first day — each day's rows are its own; and an empty day stores none.
func TestVisitDaySelectMatchesTheRetiredWriterDefinition(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	// A DST test: pinned to Brussels (rrSetupIn); every day it seeds is in the past, so any hour is safe.
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	tz := rrTZ
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, vsMonthOffset(2025, 10)); err != nil {
		t.Fatalf("create partition: %v", err)
	}

	day1 := rrDayStart(10)
	end1 := day1.AddDate(0, 0, 1)
	vA := hexKey("v1")
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: vA, visitorID: vA, eventName: "pageview", path: "/", referrer: "https://example.com", ts: day1.Add(time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{
		sessionID: vA, visitorID: vA, eventName: "pageview", path: "/pricing", ts: day1.Add(time.Hour + 5*time.Minute),
		country: "BE", region: "Brussels", city: "Brussels", browser: "Firefox", os: "Linux",
		deviceType: "desktop", screen: "1920x1080", language: "nl", timezone: "Europe/Brussels",
		engagedDuration: rrF64(42),
	})
	vB := hexKey("v2")
	rrSeedEvent(t, c, siteID, rrEvent{
		sessionID: vB, eventName: "signup_started", path: "/signup", ts: day1.Add(2 * time.Hour),
		country: "FR", browser: "Safari", os: "macOS", deviceType: "mobile",
	})
	// Ask 32's visit, to the millisecond: / read 14 s, a click on the way out, /pricing read 116 s
	// with five clicks in its first 16 s. Its time is 14 + 116 = 130 s; next_ts over every event made
	// it 30.49 s (each page cut at the next click, each click adding its gap).
	vD := hexKey("v4")
	visitD := day1.Add(3 * time.Hour)
	msD := func(n int) time.Time { return visitD.Add(time.Duration(n) * time.Millisecond) }
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: vD, visitorID: vD, eventName: "pageview", path: "/", ts: msD(0),
		browser: "Chrome", os: "Windows", deviceType: "desktop", engagedDuration: rrF64(14)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: vD, visitorID: vD, eventName: "pulse_click", path: "/", ts: msD(14041),
		browser: "Chrome", os: "Windows", deviceType: "desktop"})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: vD, visitorID: vD, eventName: "pageview", path: "/pricing", ts: msD(14270),
		browser: "Chrome", os: "Windows", deviceType: "desktop", engagedDuration: rrF64(116)})
	for _, ms := range []int{25739, 27210, 27628, 28015, 30522} {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: vD, visitorID: vD, eventName: "pulse_click", path: "/pricing", ts: msD(ms),
			browser: "Chrome", os: "Windows", deviceType: "desktop"})
	}

	day2 := time.Date(2025, 10, 26, 0, 0, 0, 0, rrLoc)
	end2 := day2.AddDate(0, 0, 1)
	if got := end2.Sub(day2); got != 25*time.Hour {
		t.Fatalf("fixture self-check: 26-10-2025 in %s must be a 25h day, got %s", rrLoc, got)
	}
	vC := hexKey("v3")
	rrSeedEvent(t, c, siteID, rrEvent{
		sessionID: vC, visitorID: vA, eventName: "pageview", path: "/dst", ts: day2.Add(2*time.Hour + 30*time.Minute),
		country: "DE", browser: "Chrome", os: "Windows", deviceType: "desktop",
	})
	emptyDay := day1.AddDate(0, 0, -5)

	want1 := frozenVisitDayRows(t, c, siteID, day1, end1)
	want2 := frozenVisitDayRows(t, c, siteID, day2, end2)
	if len(want1) != 3 {
		t.Fatalf("fixture self-check day1: got %d rows, want 3: %+v", len(want1), want1)
	}
	bySession := map[string]database.VisitorLiveVisit{}
	for _, r := range want1 {
		bySession[r.SessionID] = r
	}
	rowA, rowB, rowD := bySession[vA], bySession[vB], bySession[vD]
	// The oracle itself, so two equally wrong statements cannot pass: the definition's 130 s.
	if rowD.Key != vD || rowD.Pageviews != 2 || rowD.Events != 6 || rowD.Duration == nil || *rowD.Duration != 130 ||
		!rowD.HasDurationSignal || rowD.ExitPath == nil || *rowD.ExitPath != "/pricing" {
		t.Fatalf("fixture self-check session D (ask 32): %+v; want 2 pages, 6 clicks, duration 130 s (14 + 116)", rowD)
	}
	if rowA.Key != vA || rowA.Pageviews != 2 || rowA.EntryPath == nil || *rowA.EntryPath != "/" || rowA.ExitPath == nil ||
		*rowA.ExitPath != "/pricing" || rowA.Country == nil || *rowA.Country != "BE" || rowA.Referrer == nil {
		t.Fatalf("fixture self-check session A: %+v", rowA)
	}
	if rowB.Key != vB || rowB.Pageviews != 0 || rowB.EntryPath != nil || rowB.ExitPath != nil || rowB.Referrer != nil ||
		rowB.Country == nil || *rowB.Country != "FR" {
		t.Fatalf("fixture self-check session B (no pageview, its own session as the key): %+v", rowB)
	}
	if len(want2) != 1 || want2[0].Key != vA || want2[0].SessionID != vC || want2[0].Month != "2025-10" {
		t.Fatalf("fixture self-check day2 (DST, repeat visitor): %+v", want2)
	}

	ch := vsLoadAndBuild(t, c, siteID, tz, rrLoc, []time.Time{day1, day2, emptyDay})
	if got := storedVisitDayRows(t, siteID, tz, day1, visitKeys(want1)); mustJSON(got) != mustJSON(want1) {
		t.Errorf("day1:\n  frozen Postgres: %s\n  stored state:    %s", mustJSON(want1), mustJSON(got))
	}
	if got := storedVisitDayRows(t, siteID, tz, day2, visitKeys(want2)); mustJSON(got) != mustJSON(want2) {
		t.Errorf("day2 (DST):\n  frozen Postgres: %s\n  stored state:    %s", mustJSON(want2), mustJSON(got))
	}
	var n uint64
	if err := ch.QueryRow(`SELECT count() FROM (SELECT 1 FROM ds_visit WHERE site_id = {s:UUID} AND day = toDate({d:String})
		UNION ALL SELECT 1 FROM ds_visit_settling WHERE site_id = {s:UUID} AND day = toDate({d:String}))`,
		chdriver.Named("s", siteID), chdriver.Named("d", emptyDay.Format("2006-01-02"))).Scan(&n); err != nil || n != 0 {
		t.Errorf("empty day: %d stored visits (%v); want 0", n, err)
	}
}

// TestVisitDaySelectKeysEachVisitByItself: vkey is keyed PER VISIT, as the writer's own `keyed` CTE
// was (COALESCE(MIN(visitor_id), session_id) GROUP BY session_id, visit_no), not per session. A
// session whose first visit carries no visitor_id and whose second (after a 40-minute gap) does is
// two keys — the session's own id, then the visitor id — where a session-wide MIN would leak the
// second visit's id backwards into the first. TestVisitorStateKeysAClosedDayPerVisit pins what
// the Visitors reads make of it.
func TestVisitDaySelectKeysEachVisitByItself(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	tz := rrTZ
	day := rrDayStart(11)
	session, visitor := hexKey("v9"), hexKey("va")
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, eventName: "pageview", path: "/", ts: day.Add(3 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, eventName: "pageview", path: "/about", ts: day.Add(3*time.Hour + 5*time.Minute)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: visitor, eventName: "pageview", path: "/pricing",
		ts: day.Add(3*time.Hour + 45*time.Minute)})

	want := frozenVisitDayRows(t, c, siteID, day, day.AddDate(0, 0, 1))
	if len(want) != 2 || want[0].VisitNo != 1 || want[0].Key != session || want[1].VisitNo != 2 || want[1].Key != visitor {
		t.Fatalf("fixture self-check: %+v; want visit 1 keyed by the session, visit 2 by the visitor id", want)
	}
	vsLoadAndBuild(t, c, siteID, tz, rrLoc, []time.Time{day})
	if got := storedVisitDayRows(t, siteID, tz, day, []string{session, visitor}); mustJSON(got) != mustJSON(want) {
		t.Errorf("frozen Postgres %s\n stored state   %s", mustJSON(want), mustJSON(got))
	}
}
