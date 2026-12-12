package database_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/engagementbuffer"
	"github.com/ciphera/pulse-backend/internal/ingestch"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// Phase 4 step 4 — every ClickHouse reader of the four engagement measures, through the shared
// fragment (chevents, CH_ENGAGEMENT_READ=join), equals the same reader over today's columns.
// an internal note §4A.4, §4A.10.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// ONE fixture, three readings of every reader:
//
//   - A, the oracle: Columns mode over pulse.events loaded from Postgres at the END — every beacon
//     applied by Postgres' GREATEST UPDATE, exactly what pulse-cdc gives every reader today (and
//     what each reader's own Postgres-oracle suite already proves right).
//   - B, the claim: Join mode over pulse.events as it stood at T0 — the columns of the beacons
//     applied BEFORE the dual write, and NULL columns for every row written after it (the lean
//     writer never writes them) — plus pulse.event_engagement written by the REAL dual write
//     (engagementbuffer → Postgres UPDATE → ingestch lane → ClickHouse, as the writer identity).
//     That is the cut's own situation: history keeps its columns, new beacons are engagement rows.
//   - C, the sensitivity check: Columns mode over the T0 state. A reader whose answer does not move
//     with the post-T0 beacons (A == C) would pass B == A whether or not it was converted, so the
//     fixture must make A != C for every reader — and does.
//
// The fixture carries every case the design names: a DST day (Australia/Sydney springs forward on
// 2026-10-04, a 23-hour day, with a visit across the jump), a session across a site-local midnight,
// a convicted row and a held session (Phase 3: the convicted session's unmarked row, hidden whole by
// pulse.conviction_holds wherever the reader composes the held set), an excluded row, a quarantined event that keeps receiving beacons, an event never
// engaged, several beacons per event out of order (a later beacon SMALLER) in separate parts, a
// duration-only beacon (visible NULL), v4 and v7 ids, one id on two rows of one site (the second row
// arriving after a beacon), and one id in two sites.
//
// Mutations, each failing here: a reader left on `FROM pulse.events FINAL` (B reads the T0 columns:
// B == C != A); the engagement side read without FINAL (duplicate join matches); the join on
// event_id alone (the second row of the shared id takes the first row's larger beacon); max()
// replaced by any()/anyLast() (the out-of-order beacons); the merge with the row's own columns
// dropped (the legacy beacons vanish).

const (
	ejTZ  = "Australia/Sydney"
	ejTZ2 = "Europe/Brussels"
)

// The fixture's window: Sydney's Oct 3, 4 and 5 (Oct 4 is the 23-hour day).
var (
	ejFrom   = time.Date(2026, 10, 2, 14, 0, 0, 0, time.UTC)           // Oct 3 00:00 AEST
	ejTo     = time.Date(2026, 10, 5, 12, 59, 59, 999999000, time.UTC) // Oct 5 23:59:59.999999 AEDT
	ejDay    = time.Date(2026, 10, 3, 14, 0, 0, 0, time.UTC)           // Oct 4 00:00 AEST
	ejDayEnd = time.Date(2026, 10, 4, 13, 0, 0, 0, time.UTC)           // Oct 5 00:00 AEDT
	ejAt     = func(h, m int) time.Time { return ejDay.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
)

type ejFixture struct {
	pg         *database.Client
	site       string  // Australia/Sydney
	site2      string  // Europe/Brussels
	ch         *sql.DB // the unrestricted test login: loads fixtures
	dash       *sql.DB // the production-shaped pulse_dashboard user: every reader runs as it
	ids        []string
	sessions   map[string]string // label -> session id
	visitorA   string
	verdictC   string
	sessAround map[string]time.Time
}

// ejCols is every pulse.events column a converted reader reads, in load order.
var ejCols = []string{"id", "site_id", "session_id", "visitor_id", "event_name", "path", "referrer", "raw_referrer",
	"country", "city", "region", "device_type", "screen_resolution", "browser", "os", "language", "timezone",
	"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "timestamp",
	"duration", "visible_duration", "engaged_duration", "scroll_depth",
	"excluded", "cerberus_verdict_id", "properties", "raw_path", "is_datacenter", "human_signals"}

// ejLoad replaces the sites' rows in pulse.events with Postgres' current rows (tombstone, then insert
// fresh at a higher version), as chLoadSiteFixture does, over every column the readers read. With
// onlyIDs it adds just those rows, without tombstoning; strip writes them with NULL measures — a row
// the lean writer wrote.
func ejLoad(t *testing.T, f *ejFixture, onlyIDs []string, strip bool) {
	t.Helper()
	ctx := context.Background()
	cols := strings.Join(ejCols, ", ")
	ver := time.Now().UnixNano()
	pgWhere, args := "site_id IN ($1, $2)", []any{f.site, f.site2}
	if onlyIDs != nil {
		pgWhere, args = "id = ANY($1::uuid[])", []any{"{" + strings.Join(onlyIDs, ",") + "}"}
	} else {
		for _, s := range []string{f.site, f.site2} {
			if _, err := f.ch.ExecContext(ctx, fmt.Sprintf(`INSERT INTO pulse.events (%s, _version, _deleted)
				SELECT %s, {ver:UInt64}, 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID} AND _deleted = 0`, cols, cols),
				chdriver.Named("site_id", s), chdriver.Named("ver", uint64(ver))); err != nil {
				t.Fatalf("ejLoad: tombstone: %v", err)
			}
		}
	}
	sel := make([]string, len(ejCols))
	for i, c := range ejCols {
		switch c {
		case "id", "site_id", "cerberus_verdict_id", "properties":
			sel[i] = c + "::text"
		case "timestamp":
			sel[i] = `to_char(timestamp AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US')`
		default:
			sel[i] = c
		}
	}
	rows, err := f.pg.DB().QueryContext(ctx, `SELECT `+strings.Join(sel, ", ")+` FROM events WHERE `+pgWhere, args...)
	if err != nil {
		t.Fatalf("ejLoad: read postgres: %v", err)
	}
	defer rows.Close()
	insert := fmt.Sprintf(`INSERT INTO pulse.events (%s, _version, _deleted) VALUES (%s, ?, ?)`, cols, placeholders(len(ejCols)))
	for rows.Next() {
		var (
			id, site, session, name, device, ts string
			visitor, path, ref, rawRef, country, city, region, screen, browser, osv, lang, tz,
			us, um, uc, ut, uco, verdict, props, rawPath sql.NullString
			d, v, e        sql.NullFloat64
			scroll, hs     sql.NullInt64
			excluded, isDC sql.NullBool
		)
		if err := rows.Scan(&id, &site, &session, &visitor, &name, &path, &ref, &rawRef, &country, &city, &region, &device,
			&screen, &browser, &osv, &lang, &tz, &us, &um, &uc, &ut, &uco, &ts, &d, &v, &e, &scroll, &excluded, &verdict,
			&props, &rawPath, &isDC, &hs); err != nil {
			t.Fatalf("ejLoad: scan: %v", err)
		}
		if strip {
			d, v, e, scroll = sql.NullFloat64{}, sql.NullFloat64{}, sql.NullFloat64{}, sql.NullInt64{}
		}
		if _, err := f.ch.ExecContext(ctx, insert, id, site, session, nullStr(visitor), name, path.String, nullStr(ref), nullStr(rawRef),
			nullStr(country), nullStr(city), nullStr(region), device, nullStr(screen), nullStr(browser), nullStr(osv), nullStr(lang),
			nullStr(tz), nullStr(us), nullStr(um), nullStr(uc), nullStr(ut), nullStr(uco), ts, nullF64(d), nullF64(v), nullF64(e),
			nullI64(scroll), nullBool(excluded), nullStr(verdict), nullStr(props), nullStr(rawPath), nullBool(isDC), nullI64(hs),
			uint64(ver+1), uint8(0)); err != nil {
			t.Fatalf("ejLoad: insert %s: %v", id, err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := precut.StampAhead(ctx, f.ch, 0); err != nil {
		t.Fatalf("ejLoad: watermark: %v", err)
	}
}

func ejSeed(t *testing.T, f *ejFixture, site, id, session, visitor, name string, ts time.Time, extra map[string]any) {
	t.Helper()
	cols := []string{"id", "site_id", "session_id", "visitor_id", "event_name", "path", "device_type", "browser", "os", "country", "timestamp", "excluded"}
	vals := []any{id, site, session, nullIfEmpty(visitor), name, "/" + name + "/" + id[:4], "desktop", "Chrome", "Windows", "AU", ts, false}
	for k, v := range extra {
		found := false
		for i, c := range cols {
			if c == k {
				vals[i], found = v, true
			}
		}
		if !found {
			cols, vals = append(cols, k), append(vals, v)
		}
	}
	ph := make([]string, len(cols))
	for i := range ph {
		ph[i] = "$" + strconv.Itoa(i+1)
	}
	if _, err := f.pg.DB().Exec(`INSERT INTO events (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(ph, ", ")+`)`, vals...); err != nil {
		t.Fatalf("ejSeed %s: %v", id, err)
	}
	f.ids = append(f.ids, id)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ejF(v float64) *float64 { return &v }
func ejI(v int) *int         { return &v }

// ejSetup builds the fixture through T0 and the dual write, and returns it with pulse.events in the
// T0 state.
func ejSetup(t *testing.T) *ejFixture {
	t.Helper()
	chAddr(t)
	writerUser := os.Getenv("CLICKHOUSE_TEST_INGEST_WRITER_USERNAME")
	if writerUser == "" {
		t.Skip("CLICKHOUSE_TEST_INGEST_WRITER_USERNAME not set; skipping")
	}
	ctx := context.Background()
	pg := dbtesting.OpenDB(t)
	now := time.Now().UTC()
	months := (2026*12 + 10) - (now.Year()*12 + int(now.Month()))
	if _, err := pg.DB().Exec(`SELECT create_monthly_partition($1)`, months); err != nil {
		t.Fatalf("partition: %v", err)
	}
	org := dbtesting.SeedOrg(t, pg)
	f := &ejFixture{pg: pg, site: dbtesting.SeedSite(t, pg, org).ID, site2: dbtesting.SeedSite(t, pg, org).ID,
		sessions: map[string]string{}, sessAround: map[string]time.Time{}}
	for site, tz := range map[string]string{f.site: ejTZ, f.site2: ejTZ2} {
		if _, err := pg.DB().Exec(`UPDATE sites SET timezone = $1 WHERE id = $2`, tz, site); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []string{f.site, f.site2} {
			_, _ = pg.DB().Exec(`DELETE FROM events WHERE site_id = $1`, s)
			_, _ = pg.DB().Exec(`DELETE FROM quarantined_events WHERE site_id = $1`, s)
			_, _ = pg.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, s)
		}
		_, _ = pg.DB().Exec(`DELETE FROM ingest_spool WHERE target = $1`, ingestch.TargetEngagement)
	})
	f.ch = chRawConnIn(t, "pulse")
	f.dash = chdriver.OpenDB(&chdriver.Options{
		Addr: []string{chAddr(t)},
		Auth: chdriver.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD")},
	})
	t.Cleanup(func() { _ = f.dash.Close() })

	sess := func(label string) string {
		s := hexKey("e4" + label)
		f.sessions[label] = s
		return s
	}
	v4 := func() string { return uuid.NewString() }
	v7 := database.NewEventID
	f.visitorA = hexKey("e4va")

	// ── Phase 0: the events (Postgres), no measures — ingest never writes them.
	pvA1, pvA2, evA3, pvA4 := v4(), v7(), v7(), v4()
	// A visit across the DST jump: 01:50 AEST (15:50Z) → 03:05 AEDT (16:05Z), 15 real minutes.
	ejSeed(t, f, f.site, pvA1, sess("a"), f.visitorA, "pageview", time.Date(2026, 10, 3, 15, 50, 0, 123456000, time.UTC), nil)
	ejSeed(t, f, f.site, pvA2, sess("a"), f.visitorA, "pageview", time.Date(2026, 10, 3, 16, 5, 0, 0, time.UTC), nil)
	ejSeed(t, f, f.site, evA3, sess("a"), f.visitorA, "signup", time.Date(2026, 10, 3, 16, 6, 0, 0, time.UTC), nil)
	ejSeed(t, f, f.site, pvA4, sess("a"), f.visitorA, "pageview", time.Date(2026, 10, 3, 16, 20, 0, 0, time.UTC), nil)
	// A session across the site-local midnight (Oct 5 00:00 AEDT = Oct 4 13:00Z).
	pvB1, pvB2 := v7(), v4()
	ejSeed(t, f, f.site, pvB1, sess("b"), "", "pageview", time.Date(2026, 10, 4, 12, 50, 0, 0, time.UTC), nil)
	ejSeed(t, f, f.site, pvB2, sess("b"), "", "pageview", time.Date(2026, 10, 4, 13, 10, 0, 0, time.UTC), nil)
	pvC1, pvC2 := v7(), v4()
	ejSeed(t, f, f.site, pvC1, sess("c"), "", "pageview", ejAt(12, 0), nil) // convicted below
	// Unmarked, in the convicted session: hidden whole by the session's hold (Phase 3) wherever a
	// reader composes the held set, and still read by the detectors, which are exempt.
	ejSeed(t, f, f.site, pvC2, f.sessions["c"], "", "pageview", ejAt(12, 5), nil)
	pvD1 := v4()
	ejSeed(t, f, f.site, pvD1, sess("d"), "", "pageview", ejAt(13, 0), map[string]any{"excluded": true})
	dupID := v7()
	ejSeed(t, f, f.site, dupID, sess("e"), "", "pageview", ejAt(15, 0), nil)
	// * f and g are also on the displaced-clock profile (an Americas clock, an Australian address, desktop
	// * Chrome at 1920x1080, human_signals 60): f's partial scroll arrives only through the dual write
	// * (its one release), g never engages (a candidate in every reading).
	dcp := func(m map[string]any) map[string]any {
		m["timezone"], m["screen_resolution"], m["human_signals"] = "America/Los_Angeles", "1920x1080", 60
		return m
	}
	pvF1 := v7()
	ejSeed(t, f, f.site, pvF1, sess("f"), "", "pageview", ejAt(16, 0), dcp(map[string]any{"is_datacenter": true, "referrer": "example.com"}))
	// Two more datacenter sessions: one never engaged (a candidate in every reading), one engaged
	// only BEFORE the dual write (credible through its own columns alone).
	pvG1, pvH1 := v4(), v7()
	ejSeed(t, f, f.site, pvG1, sess("g"), "", "pageview", ejAt(16, 10), dcp(map[string]any{"is_datacenter": true, "referrer": "example.org"}))
	ejSeed(t, f, f.site, pvH1, sess("h"), "", "pageview", ejAt(16, 20), map[string]any{"is_datacenter": true, "referrer": "example.net"})
	pvQ1 := v4()
	ejSeed(t, f, f.site, pvQ1, sess("q"), "", "pageview", ejAt(17, 0), nil)
	pvN1 := v4()
	ejSeed(t, f, f.site, pvN1, sess("n"), "", "pageview", ejAt(18, 0), nil) // never engaged
	sharedID := v4()
	ejSeed(t, f, f.site, sharedID, sess("y"), "", "pageview", ejAt(19, 0), nil)
	ejSeed(t, f, f.site2, sharedID, hexKey("e4y2"), "", "pageview", ejAt(19, 0).Add(time.Second), nil) // (id, timestamp) is the key
	for label := range f.sessions {
		f.sessAround[label] = ejAt(12, 0)
	}
	f.sessAround["a"] = time.Date(2026, 10, 3, 16, 5, 0, 0, time.UTC)
	f.sessAround["b"] = time.Date(2026, 10, 4, 12, 50, 0, 0, time.UTC)

	// ── Phase 1: beacons BEFORE the dual write — Postgres' UPDATE alone (they live in the columns).
	if _, _, _, err := pg.ApplyEngagementBatch(ctx, []database.EngagementUpdate{
		{EventID: pvA1, Duration: 40, VisibleDuration: ejF(35), EngagedDuration: ejF(30), ScrollDepth: ejI(20)},
		{EventID: pvA2, Duration: 10, VisibleDuration: ejF(10), EngagedDuration: ejF(5), ScrollDepth: ejI(10)},
		{EventID: pvQ1, Duration: 12},
		{EventID: pvH1, Duration: 3, ScrollDepth: ejI(40)},
	}); err != nil {
		t.Fatal(err)
	}
	convictPreviousSession(t, pg, f.site, f.sessions["q"])
	f.verdictC = uuid.NewString()
	mustExecT(t, pg, `INSERT INTO cerberus_verdicts
		(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', $2, $3, 'active', 'strong', now(), now(), now(), now() + interval '1 day')`,
		f.verdictC, f.sessions["c"], f.site)
	mustExecT(t, pg, `UPDATE events SET cerberus_verdict_id = $1 WHERE id = $2`, f.verdictC, pvC1)

	// ── T0: pulse.events as it stands — legacy columns, NULL columns everywhere else.
	ejLoad(t, f, nil, false)
	// The held set on both engines (invariant H: session c has a marked row, so it is held), as every
	// equivalence suite loads it. Holds do not change after T0, so the oracle's reload keeps them.
	holdsVer := uint64(time.Now().UnixNano())
	chLoadSiteHolds(t, pg, f.ch, f.site, holdsVer, holdsVer+1)

	// ── Phase 2: the dual write — a real engagement buffer, a real lane, the writer identity.
	w, err := ingestch.OpenWriter(ingestch.WriterConfig{Addr: []string{chAddr(t)}, Database: "pulse", Username: writerUser,
		Password: os.Getenv("CLICKHOUSE_TEST_INGEST_WRITER_PASSWORD"), DialTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	// The table exists from here on (the writer creates it, as at boot). Merges stopped, so every flush
	// stays a part of its own and the readers' FINAL — not a background merge — folds an event's
	// beacons: a reader reading the table without FINAL joins such an event once per part.
	if err := w.ApplyTargetSchema(ctx, ingestch.TargetEngagement); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ch.Exec(`SYSTEM STOP MERGES pulse.event_engagement`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.ch.Exec(`SYSTEM START MERGES pulse.event_engagement`) })
	lane := ingestch.NewLane(ingestch.TargetEngagement, w, ingestch.NewPGSpool(pg.GetDB, "ej"), ingestch.LaneConfig{})
	lane.Start()
	t.Cleanup(lane.Stop)
	buf := engagementbuffer.New(pg, engagementbuffer.Config{})
	if err := buf.SetSink(lane); err != nil {
		t.Fatal(err)
	}
	flush := func(us ...database.EngagementUpdate) {
		t.Helper()
		for _, u := range us {
			buf.Enqueue(u)
		}
		if err := buf.FlushNow(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1200 * time.Millisecond) // past the async-insert window: each flush its own part
	}
	flush(
		database.EngagementUpdate{EventID: pvA2, Duration: 50, VisibleDuration: ejF(45), EngagedDuration: ejF(20)},
		database.EngagementUpdate{EventID: pvA4, Duration: 100, VisibleDuration: ejF(90), EngagedDuration: ejF(80), ScrollDepth: ejI(90)},
		database.EngagementUpdate{EventID: pvB1, Duration: 1300}, // duration only: visible/engaged stay NULL
		database.EngagementUpdate{EventID: pvC1, Duration: 7, VisibleDuration: ejF(7)},
		database.EngagementUpdate{EventID: pvC2, Duration: 25, VisibleDuration: ejF(20), ScrollDepth: ejI(70)},
		database.EngagementUpdate{EventID: pvD1, Duration: 9, ScrollDepth: ejI(50)},
		database.EngagementUpdate{EventID: dupID, Duration: 300, VisibleDuration: ejF(300), EngagedDuration: ejF(250), ScrollDepth: ejI(80)},
		database.EngagementUpdate{EventID: pvF1, Duration: 20, VisibleDuration: ejF(5), ScrollDepth: ejI(40)},
		database.EngagementUpdate{EventID: pvQ1, Duration: 60, ScrollDepth: ejI(30)}, // lands in quarantined_events
		database.EngagementUpdate{EventID: sharedID, Duration: 15, VisibleDuration: ejF(15), EngagedDuration: ejF(15)},
	)
	// The shared id's second row arrives after its first beacon (a client key reused later): the
	// lean writer writes it with no measures.
	ejSeed(t, f, f.site, dupID, f.sessions["e"], "", "pageview", ejAt(15, 30), nil)
	ejLoad(t, f, []string{dupID}, true)
	flush(
		database.EngagementUpdate{EventID: pvA2, Duration: 30, EngagedDuration: ejF(40), ScrollDepth: ejI(60)},
		database.EngagementUpdate{EventID: pvA4, Duration: 20, VisibleDuration: ejF(20), EngagedDuration: ejF(10), ScrollDepth: ejI(5)},
		database.EngagementUpdate{EventID: dupID, Duration: 4, VisibleDuration: ejF(4), EngagedDuration: ejF(2), ScrollDepth: ejI(3)},
	)
	// Every touched row's engagement in ClickHouse: 12 keys, the last flush's included.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var keys, last uint64
		if err := f.ch.QueryRowContext(ctx, `SELECT count(), countIf(event_id = toUUID({dup:String}) AND duration = 300)
			FROM pulse.event_engagement FINAL WHERE site_id IN ({s1:UUID}, {s2:UUID})`,
			chdriver.Named("dup", dupID), chdriver.Named("s1", f.site), chdriver.Named("s2", f.site2)).Scan(&keys, &last); err != nil {
			t.Fatal(err)
		}
		if keys == 12 && last == 1 {
			var both uint64
			_ = f.ch.QueryRowContext(ctx, `SELECT count() FROM pulse.event_engagement FINAL WHERE event_id = toUUID({dup:String})`,
				chdriver.Named("dup", dupID)).Scan(&both)
			if both == 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the dual write did not reach ClickHouse: %d keys", keys)
		}
	}
	return f
}

// ejRows runs query on one pinned connection as the production-shaped dashboard user, after any
// setup statements, and returns every row as text, sorted. Floats are printed to 12 significant
// digits: a sum's last bit depends on the order ClickHouse adds, which a different plan may change.
func ejRows(t *testing.T, db *sql.DB, setup []string, drops []string, query string, args ...any) []string {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, d := range drops {
		_, _ = conn.ExecContext(ctx, d)
	}
	defer func() {
		for _, d := range drops {
			_, _ = conn.ExecContext(ctx, d)
		}
	}()
	for _, s := range setup {
		if _, err := conn.ExecContext(ctx, s, args...); err != nil {
			t.Fatalf("setup: %v\n%s", err, s)
		}
	}
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatalf("query: %v\n%s", err, query)
	}
	defer rows.Close()
	cts, err := rows.ColumnTypes()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cts))
		for i, ct := range cts {
			vals[i] = reflect.New(ct.ScanType()).Interface()
		}
		if err := rows.Scan(vals...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = ejFmt(reflect.ValueOf(v).Elem())
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func ejFmt(v reflect.Value) string {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return "NULL"
		}
		v = v.Elem()
	}
	switch x := v.Interface().(type) {
	case time.Time:
		return x.UTC().Format("2006-01-02 15:04:05.000000")
	case float64:
		return strconv.FormatFloat(x, 'g', 12, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'g', 12, 32)
	}
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
		parts := make([]string, v.Len())
		for i := range parts {
			parts[i] = ejFmt(v.Index(i))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	return fmt.Sprint(v.Interface())
}

// ejOwn keeps the rows that name one of the fixture's sites (the cross-site Cerberus statements see
// every site in the window; other tests' rows are not this test's subject).
func ejOwn(rows []string, f *ejFixture) []string {
	var out []string
	for _, r := range rows {
		if strings.Contains(r, f.site) || strings.Contains(r, f.site2) {
			out = append(out, r)
		}
	}
	return out
}

// ejReader is one converted statement: how to run it, in a given mode, against the current state.
type ejReader struct {
	name string
	run  func(t *testing.T, f *ejFixture, m chevents.Mode) []string
}

func ejReaders() []ejReader {
	n := chdriver.Named
	siteRange := func(f *ejFixture) []any {
		return []any{n("site_id", f.site), n("tz", ejTZ), n("start_date", ejFrom), n("end_date", ejTo)}
	}
	day := func(f *ejFixture) []any {
		return []any{n("site_id", f.site), n("day_start", ejDay), n("day_end", ejDayEnd)}
	}
	withMode := func(m chevents.Mode, fn func()) {
		prev := chevents.Current()
		chevents.SetCurrent(m)
		defer chevents.SetCurrent(prev)
		fn()
	}
	// ch_marks is the setup's second stage: it reads ch_src, which reads the events through
	// chevents.Source (buildCHSrcSQL, PUL-29).
	chMarksDrops := []string{"DROP TEMPORARY TABLE IF EXISTS ch_marks", "DROP TEMPORARY TABLE IF EXISTS ch_src"}
	return []ejReader{
		{"dashboard raw build (ch_marks; also the Pages table and UTM setups)", func(t *testing.T, f *ejFixture, m chevents.Mode) (out []string) {
			withMode(m, func() {
				out = ejRows(t, f.dash, database.BuildTodaySinglePassClickHouseSetupSQL("")[:2], chMarksDrops,
					"SELECT * FROM ch_marks", siteRange(f)...)
			})
			return out
		}},
		{"dashboard raw build, filtered (ch_marks)", func(t *testing.T, f *ejFixture, m chevents.Mode) (out []string) {
			withMode(m, func() {
				out = ejRows(t, f.dash, database.BuildTodaySinglePassClickHouseSetupSQLFiltered("\n\t\t\tAND (event_name = 'pageview')", "")[:2],
					chMarksDrops, "SELECT * FROM ch_marks", siteRange(f)...)
			})
			return out
		}},
		{"day-state build (dstate_marks)", func(t *testing.T, f *ejFixture, m chevents.Mode) (out []string) {
			withMode(m, func() {
				out = ejRows(t, f.dash, daystate.SetupSQL()[:1], []string{"DROP TEMPORARY TABLE IF EXISTS dstate_marks"},
					"SELECT * FROM dstate_marks", n("site_id", f.site), n("tz", ejTZ), n("chunk_start", ejFrom), n("chunk_end", ejTo))
			})
			return out
		}},
		{"day-state ds_visit (VisitRollupDaySelectCH)", func(t *testing.T, f *ejFixture, m chevents.Mode) []string {
			return ejRows(t, f.dash, nil, nil, database.VisitRollupDaySelectCH(m), day(f)...)
		}},
		{"visitors raw visits (VisitorRawVisitsByKeysCHSQL)", func(t *testing.T, f *ejFixture, m chevents.Mode) []string {
			return ejRows(t, f.dash, nil, nil, database.VisitorRawVisitsByKeysCHSQL(m, 1), n("site_id", f.site), n("tz", ejTZ),
				n("from0", ejFrom), n("to0", ejTo), n("keys", []string{f.visitorA, f.sessions["b"], f.sessions["e"]}))
		}},
		{"visit events (VisitEventsCHSQL)", func(t *testing.T, f *ejFixture, m chevents.Mode) []string {
			return ejRows(t, f.dash, nil, nil, database.VisitEventsCHSQL(m), n("site_id", f.site), n("session_id", f.sessions["a"]),
				n("key", f.visitorA), n("start", ejFrom), n("end", ejTo), n("visit_no", int64(1)),
				n("page_limit", uint32(100)), n("page_offset", uint32(0)))
		}},
		{"journeys day (JourneyDayCHSQL)", func(t *testing.T, f *ejFixture, m chevents.Mode) []string {
			return ejRows(t, f.dash, nil, nil, database.JourneyDayCHSQL(m), day(f)...)
		}},
	}
}

// TestCHEngagementJoinEquivalenceEveryReader is the claim: for every converted reader, Join over
// the T0 rows plus the dual write's engagement rows equals Columns over Postgres' final rows.
func TestCHEngagementJoinEquivalenceEveryReader(t *testing.T) {
	f := ejSetup(t)
	readers := ejReaders()
	b, c := make([][]string, len(readers)), make([][]string, len(readers))
	for i, r := range readers {
		b[i] = r.run(t, f, chevents.Join)
		c[i] = r.run(t, f, chevents.Columns)
	}
	ejLoad(t, f, nil, false) // pulse-cdc's view: Postgres as it is now
	for i, r := range readers {
		a := r.run(t, f, chevents.Columns)
		if len(a) == 0 {
			t.Errorf("%s: the oracle returned no rows — the fixture does not reach this reader", r.name)
			continue
		}
		if strings.Join(a, "\n") == strings.Join(c[i], "\n") {
			t.Errorf("%s: the post-T0 beacons change nothing this reader returns, so this suite could not tell "+
				"a converted reader from an unconverted one — the fixture must reach it", r.name)
		}
		if strings.Join(a, "\n") != strings.Join(b[i], "\n") {
			t.Errorf("%s: Join over the T0 rows and pulse.event_engagement differs from Columns over Postgres' rows\n"+
				"columns (oracle):\n%s\njoin:\n%s", r.name, strings.Join(a, "\n"), strings.Join(b[i], "\n"))
		}
	}
}

// TestCHEngagementJoinDashboardAndDayStateEndToEnd runs the two readers the design orders first
// through their real executors: the dashboard's raw ClickHouse build (chdash.GetDashboardCH, every
// setup stage and the final query) and the per-day state builder (daystate.BuildChunk, every table
// it writes). Join over the T0 rows equals Columns over the final rows, card for card and row for row.
func TestCHEngagementJoinDashboardAndDayStateEndToEnd(t *testing.T) {
	f := ejSetup(t)
	ctx := context.Background()
	loc, _ := time.LoadLocation(ejTZ)
	cc := chClientIn(t, "pulse")
	in := database.TodaySinglePassInput{SiteID: f.site, StartDate: ejFrom, EndDate: ejTo, Timezone: ejTZ, Loc: loc,
		SeriesEnd: ejTo, Interval: "day", Limit: 10, CountryLimit: 250, GoalsLimit: 100}
	dashboard := func(m chevents.Mode) string {
		prev := chevents.Current()
		chevents.SetCurrent(m)
		defer chevents.SetCurrent(prev)
		d, err := cc.GetDashboardCH(ctx, in, time.Now(), 5*time.Second)
		if err != nil {
			t.Fatalf("GetDashboardCH(%v): %v", m, err)
		}
		js, _ := json.MarshalIndent(d, "", " ")
		return string(js)
	}
	if err := daystate.ApplySchema(ctx, f.ch); err != nil {
		t.Fatal(err)
	}
	days := []time.Time{time.Date(2026, 10, 3, 0, 0, 0, 0, loc), time.Date(2026, 10, 4, 0, 0, 0, 0, loc), time.Date(2026, 10, 5, 0, 0, 0, 0, loc)}
	build := func(m chevents.Mode) string {
		prev := chevents.Current()
		chevents.SetCurrent(m)
		defer chevents.SetCurrent(prev)
		lsn, commit, err := precut.Watermark(ctx, f.ch)
		if err != nil {
			t.Fatal(err)
		}
		res, err := daystate.NewBuilder(f.ch).BuildChunk(ctx, daystate.BuildChunkInput{SiteID: f.site, TZ: ejTZ, Loc: loc, Days: days,
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commit})
		if err != nil {
			t.Fatalf("BuildChunk(%v): %v", m, err)
		}
		var all []string
		for _, logical := range daystate.LogicalTables() {
			if logical == "ds_meta" {
				continue
			}
			table := daystate.TableName(logical, daystate.Settled)
			rows := ejRows(t, f.ch, nil, nil, fmt.Sprintf(`SELECT %s FROM pulse.%s
				WHERE site_id = {site_id:UUID} AND generation = {g:UInt64}`, ejStateColumns(t, f.ch, table), table),
				chdriver.Named("site_id", f.site), chdriver.Named("g", res.Generation))
			for _, r := range rows {
				all = append(all, logical+": "+r)
			}
		}
		return strings.Join(all, "\n")
	}
	joinDash, joinState := dashboard(chevents.Join), build(chevents.Join)
	t0Dash, t0State := dashboard(chevents.Columns), build(chevents.Columns)
	ejLoad(t, f, nil, false)
	colDash, colState := dashboard(chevents.Columns), build(chevents.Columns)
	if colDash == t0Dash || colState == t0State {
		t.Fatal("the post-T0 beacons do not change the dashboard or the day state: the fixture does not reach them")
	}
	if joinDash != colDash {
		t.Errorf("dashboard: Join differs from Columns\ncolumns:\n%s\njoin:\n%s", colDash, joinDash)
	}
	if colState == "" || joinState != colState {
		t.Errorf("day state: Join differs from Columns\ncolumns:\n%s\njoin:\n%s", colState, joinState)
	}
}

// ejStateColumns is a per-day state table's columns but its generation, with every aggregate state
// finalized (a state's bytes are not comparable; its value is).
func ejStateColumns(t *testing.T, ch *sql.DB, table string) string {
	t.Helper()
	rows, err := ch.Query(`SELECT name, type FROM system.columns WHERE database = 'pulse' AND table = {t:String} ORDER BY position`,
		chdriver.Named("t", table))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			t.Fatal(err)
		}
		switch {
		case name == "generation":
		case strings.HasPrefix(typ, "AggregateFunction"):
			cols = append(cols, "finalizeAggregation("+name+") AS "+name)
		default:
			cols = append(cols, name)
		}
	}
	if len(cols) == 0 {
		t.Fatalf("no columns for %s", table)
	}
	return strings.Join(cols, ", ")
}
