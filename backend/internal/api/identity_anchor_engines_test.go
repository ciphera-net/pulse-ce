package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════
// Phase 4 step 5 — the identity anchor's database arm on ClickHouse.
// Design: an internal note §4.3, §4A.12.
// ══════════════════════════════════════════════════════════════════════════
//
// The anchor's guards are split across two layers: the READ (site, window, conviction: the per-row
// mark — the anchor is exempt from Phase 3's held set on both engines, design §4A.12) and the HANDLER (kind, stored browser/OS, the day and the identity window), which
// judges whatever the read returned. Moving the read to ClickHouse is only safe if, for every case a
// guard exists for, the request ends with the SAME identity and the SAME outcome cell whichever engine
// answered. So this test runs the real inheritIdentity over the real database.Client twice per case —
// CH_READ_IDENTITY_ANCHOR off (Postgres `events`) and on (ClickHouse `pulse.events FINAL`, as the
// production pulse_dashboard user) — and requires both to equal each other AND the outcome the case
// exists for (two engines agreeing on the wrong answer is not a pass). Both id versions run through
// every guard that reads: v4 is the bounded 32-day search, v7 the primary-key range around its own
// instant.
//
// Kill tests (11-10-2026, design §4A.12): each of these edits to the ClickHouse statement turned this
// test red, and it was green again once restored — dropping the site filter, the lower bound, the
// upper bound, FINAL, the per-row mark; swapping the browser/OS or the session/visitor columns; a
// constant event name; and ADDING the held set (database.HeldSessionsExcludedCH), which would refuse
// the held session's unmarked rows that Postgres lets inherit. Two edits do NOT
// fail it, by construction: `_deleted = 0` (FINAL on ReplacingMergeTree(_version, _deleted) already
// drops a tombstoned row on 25.8; kept for parity with every reader) and the v4 candidate's own bounds
// (the outer range carries the window; those bounds only limit what the candidate step reads).

// anchorEnginesTimeout is the ClickHouse arm's per-attempt budget in these tests. Production's is
// database.FastQueryTimeout (3 s; measured ~11 ms for v7 and 0.12–0.27 s for v4 on the busiest
// site); these tests prove equivalence, not latency, and a loaded CI node or laptop must not turn a
// slow answer into an "engines disagree" (a local run under load average 42 timed out at 3 s).
const anchorEnginesTimeout = 30 * time.Second

// v7At mints a UUIDv7 whose embedded instant is at (the production ids come from
// database.NewEventID at the instant of the request; a test needs one in the past).
func v7At(t *testing.T, at time.Time) string {
	t.Helper()
	var u uuid.UUID
	if _, err := rand.Read(u[:]); err != nil {
		t.Fatalf("v7At: %v", err)
	}
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(at.UnixMilli())<<16)
	copy(u[:6], ms[:6])
	u[6] = (u[6] & 0x0f) | 0x70 // version 7
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return u.String()
}

type anchorRow struct {
	id, site, session, visitor, name, browser, os string
	ts                                            time.Time
	excluded                                      bool
	verdict                                       *string
}

func anchorEnginesInsert(t *testing.T, db *database.Client, r anchorRow) {
	t.Helper()
	if _, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, browser, os, timestamp, excluded, cerberus_verdict_id)
		VALUES ($1, $2, $3, $4, $5, '/', 'desktop', $6, $7, $8, $9, $10)`,
		r.id, r.site, r.session, r.visitor, r.name, r.browser, r.os, r.ts, r.excluded, r.verdict); err != nil {
		t.Fatalf("seed event %s: %v", r.id, err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE id = $1`, r.id) })
}

// anchorEnginesCopyToClickHouse copies the sites' events and Postgres holds into pulse.events and
// pulse.conviction_holds — the CDC stream's job in production, the shape of internal/database's
// chLoadSiteFixture here (fresh rows, version 1). A fresh CDC watermark goes with them so a miss is
// never mistaken for "not applied yet".
func anchorEnginesCopyToClickHouse(t *testing.T, ctx context.Context, db *database.Client, ch *sql.DB, siteIDs ...string) {
	t.Helper()
	for _, siteID := range siteIDs {
		rows, err := db.DB().QueryContext(ctx, `
			SELECT id::text, site_id::text, session_id, visitor_id, event_name, path, device_type, browser, os, timestamp, excluded, cerberus_verdict_id::text
			  FROM events WHERE site_id = $1`, siteID)
		if err != nil {
			t.Fatalf("read postgres events: %v", err)
		}
		for rows.Next() {
			var id, sid, session, name, path, device string
			var visitor, browser, os, verdict sql.NullString
			var ts time.Time
			var excluded bool
			if err := rows.Scan(&id, &sid, &session, &visitor, &name, &path, &device, &browser, &os, &ts, &excluded, &verdict); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events
				(id, site_id, session_id, visitor_id, event_name, path, device_type, browser, os, timestamp, excluded, cerberus_verdict_id, _version, _deleted)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 0)`,
				id, sid, session, e2eNullStr(visitor), name, path, device, e2eNullStr(browser), e2eNullStr(os), ts.UTC(), excluded, e2eNullStr(verdict)); err != nil {
				t.Fatalf("copy event %s: %v", id, err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		rows.Close()
		holds, err := db.DB().QueryContext(ctx, `
			SELECT session_id, verdict_id::text, first_at, last_at, held_since FROM cerberus_session_holds WHERE site_id = $1`, siteID)
		if err != nil {
			t.Fatalf("read postgres holds: %v", err)
		}
		for holds.Next() {
			var session, verdict string
			var first, last, since time.Time
			if err := holds.Scan(&session, &verdict, &first, &last, &since); err != nil {
				t.Fatalf("scan hold: %v", err)
			}
			if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds
				(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, ?, ?, ?, ?, ?, 1, 0)`,
				siteID, session, verdict, first.UTC(), last.UTC(), since.UTC()); err != nil {
				t.Fatalf("copy hold: %v", err)
			}
		}
		holds.Close()
	}
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("watermark: %v", err)
	}
}

func anchorEnginesResetRouter(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		database.SetCHReadModeResolver(nil)
		database.SetIdentityAnchorCHArm(nil)
	})
}

// anchorOutcomeDelta runs fn and returns the one outcome cell it moved ("" if none, "many" if more).
func anchorOutcomeDelta(t *testing.T, fn func()) string {
	t.Helper()
	before := map[string]float64{}
	for _, o := range metrics.IdentityAnchorOutcomes {
		before[o] = testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues(o))
	}
	fn()
	moved := ""
	for _, o := range metrics.IdentityAnchorOutcomes {
		if testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues(o)) != before[o] {
			if moved != "" {
				return "many"
			}
			moved = o
		}
	}
	return moved
}

func readTotal(engine, result string) float64 {
	return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHIdentityAnchorSurface, engine, result))
}

func TestIdentityAnchorGuardsAgreeOnBothEngines(t *testing.T) {
	// * The monthly identity window this test compares across the engines exists only before
	// * the daily-key switch: from each site's own 27 October 2026 no visitor_id is inherited.
	// * Pinned, as daily_identity_test.go requires of every test that asserts one regime;
	// * unpinned, it went red on 27-10-2026. The daily regime's anchor rules are tested there.
	withLegacyIdentity(t)
	anchorEnginesResetRouter(t)
	ctx := context.Background()
	db := dbtesting.OpenDB(t)
	addr, writerUser, writerPass, dashUser, dashPass := e2eCHEnv(t)
	ch := e2eCHRawConn(t, addr, writerUser, writerPass)
	for _, m := range []int{-2, -1, 0} {
		if _, err := db.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create partition %d: %v", m, err)
		}
	}

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	other := dbtesting.SeedSite(t, db, orgID)
	// * Device info stored, a 30-day identity window, UTC: the profile and window guards both have
	// * something to compare.
	site.CollectDeviceInfo = true
	site.IdentityWindowDays = 30
	site.Timezone = "UTC"
	loc := siteIdentityLocation(site)

	browser, osName := parseBrowser(chromeMac), parseOSWithHint(chromeMac, "")
	if browser == "" || osName == "" {
		t.Fatalf("fixture: the request UA must parse (browser %q, os %q)", browser, osName)
	}
	now := time.Now()
	row := func(id string, siteID string, ts time.Time, name string) anchorRow {
		// * Not derived from the id: v7 ids minted at one instant share their leading characters.
		k := uuid.New().String()[:13]
		return anchorRow{id: id, site: siteID, session: "anchor-eng-s-" + k, visitor: "anchor-eng-v-" + k,
			name: name, browser: browser, os: osName, ts: ts}
	}

	type tc struct {
		name string
		row  *anchorRow // nil: no row (unknown id / malformed)
		id   string     // when row is nil
		want string
	}
	var cases []tc
	add := func(name string, r anchorRow, want string) {
		rr := r
		cases = append(cases, tc{name: name, row: &rr, want: want})
	}
	for _, v := range []struct {
		label string
		mint  func(at time.Time) string
	}{
		{"v7", func(at time.Time) string { return v7At(t, at) }},
		{"v4", func(time.Time) string { return uuid.New().String() }},
	} {
		at := now.Add(-time.Second)
		add(v.label+" pageview: inherited", row(v.mint(at), site.ID, at, "pageview"), "inherited")
		r := row(v.mint(at), site.ID, at, "pageview")
		r.excluded = true
		add(v.label+" page-rule-excluded pageview: still an anchor", r, "inherited")
		add(v.label+" custom event: refused_kind", row(v.mint(at), site.ID, at, "outbound_link"), "refused_kind")
		r = row(v.mint(at), site.ID, at, "pageview")
		r.browser = "Firefox"
		add(v.label+" stored browser differs: refused_profile", r, "refused_profile")
		r = row(v.mint(at), site.ID, at, "pageview")
		r.os = "Linux"
		add(v.label+" stored OS differs: refused_profile", r, "refused_profile")
		old := now.Add(-31 * 24 * time.Hour)
		add(v.label+" 31 days old: refused_window", row(v.mint(old), site.ID, old, "pageview"), "refused_window")
		gone := now.Add(-40 * 24 * time.Hour)
		add(v.label+" 40 days old: not_found", row(v.mint(gone), site.ID, gone, "pageview"), "not_found")
		add(v.label+" another site's pageview: not_found", row(v.mint(at), other.ID, at, "pageview"), "not_found")
		cases = append(cases, tc{name: v.label + " unknown id: not_found", id: v.mint(at), want: "not_found"})
	}
	// * A v7 id whose row sits two hours from the id's own instant (a client idempotency key that
	// * happens to be a v7): outside the mint slack on both engines.
	add("v7 row 2 h before its id's instant: not_found", row(v7At(t, now.Add(-time.Second)), site.ID, now.Add(-2*time.Hour), "pageview"), "not_found")
	add("v7 row 3 h after its id's instant: not_found", row(v7At(t, now.Add(-3*time.Hour)), site.ID, now.Add(-time.Second), "pageview"), "not_found")
	// * A row deleted after it reached ClickHouse: gone from Postgres, a newer tombstone version in
	// * ClickHouse over the live one.
	deletedV7, deletedV4 := v7At(t, now.Add(-time.Second)), uuid.New().String()
	add("v7 deleted pageview: not_found", row(deletedV7, site.ID, now.Add(-time.Second), "pageview"), "not_found")
	add("v4 deleted pageview: not_found", row(deletedV4, site.ID, now.Add(-time.Second), "pageview"), "not_found")
	cases = append(cases, tc{name: "malformed id", id: "not-a-uuid", want: "malformed"})

	// * Conviction: marked pageviews are refused; an UNMARKED pageview of the same (held) session is
	// * INHERITED on both engines — the anchor is exempt from Phase 3's held set (design §4A.12), so the
	// * request joins the held session, which the holds rule hides whole. Both id versions each. And a
	// * marked pageview whose session has NO hold (drift between the two, which the daily holds check
	// * reports): the per-row mark refuses it on both engines.
	convictedSession := "anchor-eng-convicted-" + uuid.New().String()[:8]
	markedID := v7At(t, now.Add(-time.Hour))
	markedV4 := uuid.New().String()
	driftID := v7At(t, now.Add(-time.Second))
	add("v7 marked pageview whose session has no hold: not_found", row(driftID, site.ID, now.Add(-time.Second), "pageview"), "not_found")
	heldV7 := v7At(t, now.Add(-time.Second))
	heldV4 := uuid.New().String()
	for _, c := range []struct {
		id, label, want string
		ts              time.Time
	}{
		{markedID, "v7 convicted (marked) pageview: not_found", "not_found", now.Add(-time.Hour)},
		{markedV4, "v4 convicted (marked) pageview: not_found", "not_found", now.Add(-time.Hour)},
		{heldV7, "v7 unmarked pageview of a held session: inherited", "inherited", now.Add(-time.Second)},
		{heldV4, "v4 unmarked pageview of a held session: inherited", "inherited", now.Add(-time.Second)},
	} {
		r := row(c.id, site.ID, c.ts, "pageview")
		r.session = convictedSession
		add(c.label, r, c.want)
	}

	for _, c := range cases {
		if c.row != nil {
			anchorEnginesInsert(t, db, *c.row)
		}
	}
	verdict := dbtesting.PreviousVerdict(t, db, site.ID)
	if _, err := db.DB().Exec(`UPDATE events SET cerberus_verdict_id = $2 WHERE id = ANY($1::uuid[])`, "{"+markedID+","+markedV4+","+driftID+"}", verdict); err != nil {
		t.Fatalf("convict: %v", err)
	}
	dbtesting.SyncPreviousHolds(t, db, site.ID, []string{convictedSession})
	// * The held-session cases prove the exemption only if the session really is held, on both engines.
	var held int
	if err := db.DB().QueryRow(`SELECT count(*) FROM cerberus_session_holds WHERE site_id = $1 AND session_id = $2`, site.ID, convictedSession).Scan(&held); err != nil || held != 1 {
		t.Fatalf("fixture: the convicted session must be held (holds %d, %v)", held, err)
	}
	anchorEnginesCopyToClickHouse(t, ctx, db, ch, site.ID, other.ID)
	var chHeld uint64
	if err := ch.QueryRowContext(ctx, `SELECT count() FROM pulse.conviction_holds FINAL WHERE site_id = {site:UUID} AND session_id = {s:String} AND _deleted = 0`,
		chdriver.Named("site", site.ID), chdriver.Named("s", convictedSession)).Scan(&chHeld); err != nil || chHeld != 1 {
		t.Fatalf("fixture: the convicted session must be held in ClickHouse (holds %d, %v)", chHeld, err)
	}
	for _, id := range []string{deletedV7, deletedV4} {
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events
			(id, site_id, session_id, visitor_id, event_name, path, device_type, browser, os, timestamp, excluded, cerberus_verdict_id, _version, _deleted)
			SELECT id, site_id, session_id, visitor_id, event_name, path, device_type, browser, os, timestamp, excluded, cerberus_verdict_id, 2, 1
			  FROM pulse.events WHERE site_id = {site:UUID} AND id = {id:UUID} AND _version = 1`,
			chdriver.Named("site", site.ID), chdriver.Named("id", id)); err != nil {
			t.Fatalf("tombstone %s: %v", id, err)
		}
		if _, err := db.DB().Exec(`DELETE FROM events WHERE id = $1`, id); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
	}

	cc, err := chdash.NewClient(ctx, chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{addr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetIdentityAnchorCHArm(cc.IdentityAnchorCHArm(anchorEnginesTimeout))
	engines := map[string]*chread.Client{
		"postgres":   chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHIdentityAnchorSurface: config.CHReadOff}}),
		"clickhouse": chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHIdentityAnchorSurface: config.CHReadOn}}),
	}

	type answer struct{ session, visitor, outcome string }
	const derivedSession, derivedVisitor = "derived-session", "derived-visitor"
	reads := map[string]float64{}
	for _, engine := range []string{"postgres", "clickhouse"} {
		reads[engine] = readTotal(engine, "ok")
	}
	notVisibleBefore := testutil.ToFloat64(metrics.IdentityAnchorNotVisible)
	lookups := 0
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			id := c.id
			if c.row != nil {
				id = c.row.id
			}
			if _, ok := database.NewIdentityAnchorLookup(site.ID, id, time.Now()); ok {
				lookups++
			}
			got := map[string]answer{}
			for _, engine := range []string{"postgres", "clickhouse"} {
				database.SetCHReadModeResolver(engines[engine])
				var a answer
				a.outcome = anchorOutcomeDelta(t, func() {
					req := &EventRequest{AnchorID: id}
					a.session, a.visitor = inheritIdentity(ctx, db, nil, site, req, chromeMac, loc, derivedSession, derivedVisitor)
				})
				got[engine] = a
			}
			if got["postgres"] != got["clickhouse"] {
				t.Fatalf("engines disagree: postgres %+v, clickhouse %+v", got["postgres"], got["clickhouse"])
			}
			if got["postgres"].outcome != c.want {
				t.Fatalf("both engines answered %+v, want outcome %q — the case does not exercise its guard", got["postgres"], c.want)
			}
			inherited := got["postgres"].session != derivedSession || got["postgres"].visitor != derivedVisitor
			if inherited != (c.want == "inherited") {
				t.Fatalf("identity %+v does not match outcome %q", got["postgres"], c.want)
			}
			if c.want == "inherited" && (got["postgres"].session != c.row.session || got["postgres"].visitor != c.row.visitor) {
				t.Fatalf("inherited %+v, want the anchor's session %q and visitor %q", got["postgres"], c.row.session, c.row.visitor)
			}
		})
	}
	// * Each engine really answered every read (no silent Postgres read under "on", none skipped).
	for _, engine := range []string{"postgres", "clickhouse"} {
		if d := readTotal(engine, "ok") - reads[engine]; int(d) != lookups {
			t.Errorf("pulse_analytics_read_total{surface=identity_anchor,engine=%s,result=ok} rose by %v, want %d", engine, d, lookups)
		}
	}
	if d := testutil.ToFloat64(metrics.IdentityAnchorNotVisible) - notVisibleBefore; d != 0 {
		t.Errorf("pulse_identity_anchor_not_visible_total rose by %v with the watermark ahead of every anchor, want 0", d)
	}
}

// fakeAnchorResolver serves the anchor surface "on" against a ClickHouse believed available or not.
type fakeAnchorResolver struct{ available bool }

func (f fakeAnchorResolver) ModeFor(surface string) config.CHReadMode {
	if surface == database.CHIdentityAnchorSurface {
		return config.CHReadOn
	}
	return config.CHReadOff
}
func (f fakeAnchorResolver) Available() bool       { return f.available }
func (f fakeAnchorResolver) ShadowSample() float64 { return 0 }

// TestIdentityAnchorClickHouseFailureKeepsTheDerivedIdentity is the refusal contract on ClickHouse:
// a lookup that cannot be answered — ClickHouse believed down, or the read itself failing — is
// outcome="error", counted as a ClickHouse read error, and the request keeps its own derived
// identity. Never a failed request, and never a silent Postgres read (PUL-16: an "on" surface has no
// Postgres fallback; the Postgres store here would answer, so a fallback would show as inherited).
func TestIdentityAnchorClickHouseFailureKeepsTheDerivedIdentity(t *testing.T) {
	anchorEnginesResetRouter(t)
	ctx := context.Background()
	db := dbtesting.OpenDB(t)
	if _, err := db.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create partition: %v", err)
	}
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	site.CollectDeviceInfo = true
	site.IdentityWindowDays = 30
	site.Timezone = "UTC"
	at := time.Now().Add(-time.Second)
	r := anchorRow{id: v7At(t, at), site: site.ID, session: "anchor-fail-s", visitor: "anchor-fail-v", name: "pageview",
		browser: parseBrowser(chromeMac), os: parseOSWithHint(chromeMac, ""), ts: at}
	anchorEnginesInsert(t, db, r)

	// * Control: Postgres answers this anchor, so a fallback would be visible as an inheritance.
	database.SetCHReadModeResolver(nil)
	if s, _ := inheritIdentity(ctx, db, nil, site, &EventRequest{AnchorID: r.id}, chromeMac, siteIdentityLocation(site), "derived-s", "derived-v"); s != r.session {
		t.Fatalf("control: Postgres did not answer the anchor (session %q)", s)
	}

	for _, c := range []struct {
		name      string
		available bool
		arm       database.IdentityAnchorCHArm
	}{
		{"clickhouse believed down", false, nil},
		{"the read fails", true, func(context.Context, database.IdentityAnchorLookup) (*database.IdentityAnchor, error) {
			return nil, errors.New("code: 241, memory limit exceeded")
		}},
		{"no arm installed", true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			database.SetCHReadModeResolver(fakeAnchorResolver{available: c.available})
			database.SetIdentityAnchorCHArm(c.arm)
			errBefore := readTotal("clickhouse", "error")
			pgBefore := readTotal("postgres", "ok") + readTotal("postgres", "fallback_ok")
			var s, v string
			outcome := anchorOutcomeDelta(t, func() {
				s, v = inheritIdentity(ctx, db, nil, site, &EventRequest{AnchorID: r.id}, chromeMac, siteIdentityLocation(site), "derived-s", "derived-v")
			})
			if outcome != "error" {
				t.Fatalf("outcome %q, want error", outcome)
			}
			if s != "derived-s" || v != "derived-v" {
				t.Fatalf("identity (%q, %q), want the derived pair", s, v)
			}
			if d := readTotal("clickhouse", "error") - errBefore; d != 1 {
				t.Fatalf("pulse_analytics_read_total{identity_anchor,clickhouse,error} rose by %v, want 1", d)
			}
			if d := readTotal("postgres", "ok") + readTotal("postgres", "fallback_ok") - pgBefore; d != 0 {
				t.Fatalf("Postgres served %v read(s) under on, want 0", d)
			}
		})
	}
}
