package journeys

// PUL-17: the Journeys tab's reads on ClickHouse — their only engine since the Postgres
// session_flows / path_transitions were retired (§13 of
// an internal note) — must return exactly what the sessions
// the producer computed say. The fixture runs the REAL producer (processDay for the forward path,
// RebuildRange for a replaced day) with the ClickHouse writer installed, so the store is filled by
// the code that fills it in production; then the readers are checked against the oracle over the
// produced sessions (unbounded_oracle_test.go): chdash.JourneyEntryPointsCH (ties across the LIMIT
// 50 cut-off), the replaced day, the data window's floor, single days, an empty range — in a
// timezone east of UTC and one west of it. The Sankey's (JourneyFlowCH: entry path, each filter
// operator, both together) is TestCHJourneyFlowEqualsTheOracle, over this same fixture. Until the
// retirement both compared ClickHouse with the Postgres readers instead.
//
// Env: TEST_DATABASE_URL, TEST_CLICKHOUSE_ADDR, CLICKHOUSE_USERNAME/PASSWORD (the production-shaped
// readonly pulse_dashboard reader) and CLICKHOUSE_TEST_WRITER_USERNAME/PASSWORD (the journeys
// writer's stand-in). CI: cdc-test.yml's chdash-equivalence step.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

type journeysCH struct {
	store  *chjourneys.Store
	reader *chdash.Client
}

// setupJourneysCH opens the writer (installed as the process's journeys writer for the test) and
// the production-shaped reader, both on the `pulse` database.
func setupJourneysCH(t *testing.T) journeysCH {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping Journeys ClickHouse equivalence test")
	}
	// The writer identity under test: in CI the production-shaped user (cdc-test.yml), else the
	// unrestricted fixture login.
	user, password := os.Getenv("CLICKHOUSE_TEST_JOURNEYS_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_JOURNEYS_WRITER_PASSWORD")
	if user == "" {
		user, password = os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	}
	store, err := chjourneys.Open(chjourneys.Config{Addr: []string{addr}, Database: "pulse", Username: user, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.ApplySchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	chjourneys.SetWriter(store)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })
	reader, err := chdash.NewClient(context.Background(), chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{addr}, Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return journeysCH{store: store, reader: reader}
}

// stopJourneyPointerMerges keeps journey_days unmerged, so a replaced day's two pointer rows are
// collapsed by the readers' FINAL and never by a background merge that happened to run first.
func stopJourneyPointerMerges(t *testing.T) {
	t.Helper()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{os.Getenv("TEST_CLICKHOUSE_ADDR")},
		Auth: clickhouse.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(context.Background(), `SYSTEM STOP MERGES pulse.journey_days`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Exec(context.Background(), `SYSTEM START MERGES pulse.journey_days`)
		_ = conn.Close()
	})
}

// jpv seeds one pageview with the columns Journeys reads. referrer/country "" are NULL.
func jpv(t *testing.T, c *database.Client, siteID, session, path, referrer, country, device string, ts time.Time) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, referrer, country, device_type, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, NULLIF($5, ''), NULLIF($6, ''), $7, $8, false)`,
		id, siteID, session, path, referrer, country, device, ts); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	return id
}

func convictSession(t *testing.T, c *database.Client, siteID, session string) {
	t.Helper()
	verdictID := uuid.NewString()
	now := time.Now()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts
		(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', $2, $3, 'active', 'strong', $4, $4, $4, $5)`,
		verdictID, session, siteID, now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("seed verdict: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $1 WHERE site_id = $2 AND session_id = $3`, verdictID, siteID, session); err != nil {
		t.Fatalf("convict: %v", err)
	}
}

// journeysFixture is five site-local days in loc, each exercising something:
//
//	D0  one session, later convicted and rebuilt to EMPTY: a tombstone, which may not count as the
//	    data window's first day.
//	D1  the shapes: a multi-page path with every filter column set, NULL referrer/country, an
//	    excluded and a convicted pageview, a 12-page session (the stored sequence stops at ten).
//	D2  60 single-page sessions on 60 distinct entry paths that differ in case and punctuation —
//	    all tied at one session, so which of them make the entry points' LIMIT 50 is decided by
//	    the tie-break alone, and en_US collation would order them differently from bytes.
//	D3  REPLACED after its first write: a session convicted and a path renamed (a page rule),
//	    then RebuildRange — the day's old keys must vanish.
//	D4  tied transitions at every step, to pin the order of equal counts.
func journeysFixture(t *testing.T, c *database.Client, ch journeysCH, siteID string, loc *time.Location) (days []time.Time) {
	t.Helper()
	ctx := context.Background()
	local := time.Now().In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	for i := 6; i >= 2; i-- {
		days = append(days, today.AddDate(0, 0, -i))
	}
	at := func(d time.Time, h, m int) time.Time {
		return d.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
	}
	d0, d1, d2, d3, d4 := days[0], days[1], days[2], days[3], days[4]

	jpv(t, c, siteID, "d0-only", "/gone", "", "BE", "desktop", at(d0, 9, 0))

	jpv(t, c, siteID, "a", "/", "https://www.google.com/", "BE", "desktop", at(d1, 8, 0))
	jpv(t, c, siteID, "a", "/pricing", "", "BE", "desktop", at(d1, 8, 1))
	jpv(t, c, siteID, "a", "/signup", "", "BE", "desktop", at(d1, 8, 2))
	jpv(t, c, siteID, "b", "/", "direct", "NL", "mobile", at(d1, 9, 0))
	jpv(t, c, siteID, "b", "/pricing", "", "NL", "mobile", at(d1, 9, 5))
	jpv(t, c, siteID, "c", "/blog", "", "", "mobile", at(d1, 10, 0))
	jpv(t, c, siteID, "c", "/", "", "", "mobile", at(d1, 10, 3))
	jpv(t, c, siteID, "d", "/Blog", "https://news.example/item", "DE", "tablet", at(d1, 11, 0))
	jpv(t, c, siteID, "e", "/", "https://Google.com", "BE", "", at(d1, 12, 0))
	excluded := jpv(t, c, siteID, "e", "/excluded", "", "BE", "", at(d1, 12, 1))
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excluded); err != nil {
		t.Fatal(err)
	}
	jpv(t, c, siteID, "bot", "/", "", "BE", "desktop", at(d1, 13, 0))
	jpv(t, c, siteID, "bot", "/bot", "", "BE", "desktop", at(d1, 13, 1))
	convictSession(t, c, siteID, "bot")
	for i := 0; i < 12; i++ {
		jpv(t, c, siteID, "long", fmt.Sprintf("/p%02d", i), "", "BE", "desktop", at(d1, 14, i))
	}

	for i := 0; i < 60; i++ {
		jpv(t, c, siteID, fmt.Sprintf("tie-%02d", i), fmt.Sprintf("%s%02d", prefixesForTieDay[i%6], 59-i), "", "BE", "desktop", at(d2, 6, i))
	}
	jpv(t, c, siteID, "d2-home", "/", "", "BE", "desktop", at(d2, 7, 0))
	jpv(t, c, siteID, "d2-home", "/pricing", "", "BE", "desktop", at(d2, 7, 1))

	jpv(t, c, siteID, "r1", "/", "", "BE", "desktop", at(d3, 8, 0))
	jpv(t, c, siteID, "r1", "/pricing-old", "", "BE", "desktop", at(d3, 8, 1))
	jpv(t, c, siteID, "r2", "/", "", "FR", "mobile", at(d3, 9, 0))
	jpv(t, c, siteID, "r2", "/later-bot", "", "FR", "mobile", at(d3, 9, 1))

	for i, pair := range [][2]string{{"/x", "/1"}, {"/x", "/2"}, {"/Y", "/1"}, {"/y", "/1"}, {"/-z", "/1"}} {
		s := fmt.Sprintf("t%d", i)
		jpv(t, c, siteID, s, "/", "", "BE", "desktop", at(d4, 9, i*3))
		jpv(t, c, siteID, s, pair[0], "", "BE", "desktop", at(d4, 9, i*3+1))
		jpv(t, c, siteID, s, pair[1], "", "BE", "desktop", at(d4, 9, i*3+2))
	}

	f := NewFlowAggregator(c, time.Hour)
	for _, d := range days {
		if err := f.processDay(ctx, siteID, d, d.AddDate(0, 0, 1)); err != nil {
			t.Fatalf("processDay %s: %v", d.Format("2006-01-02"), err)
		}
	}

	// Replace D0 (to nothing) and D3 (fewer and regrouped keys) the way production does.
	convictSession(t, c, siteID, "d0-only")
	convictSession(t, c, siteID, "r2")
	if _, err := c.DB().Exec(`UPDATE events SET path = '/pricing' WHERE site_id = $1 AND path = '/pricing-old'`, siteID); err != nil {
		t.Fatal(err)
	}
	n, err := RebuildRange(ctx, c, siteID, d0, false)
	if err != nil {
		t.Fatalf("RebuildRange: %v", err)
	}
	if n != 5 {
		t.Fatalf("RebuildRange replaced %d days, want 5", n)
	}
	return days
}

// prefixesForTieDay differ in case and punctuation, so en_US collation (case- and
// punctuation-insensitive at its first level) and byte order rank them differently.
var prefixesForTieDay = []string{"/A", "/a", "/_", "/-", "/B", "/b"}

func cleanupJourneySite(t *testing.T, c *database.Client, siteID string) {
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE scope_site_id = $1`, siteID)
	})
	cleanupJourneyTables(t, c, siteID)
}

func fmtEntries(es []*database.EntryPoint) string {
	var b strings.Builder
	for _, e := range es {
		fmt.Fprintf(&b, "  %s ×%d\n", e.Path, e.SessionCount)
	}
	return b.String()
}

// MUTATION CHECKS (each alone, restored after): the oracle's entry points without the byte-order
// tie-break, or not cut at 50 → the tie day's comparison fails; the floor read counting
// tombstones (FirstDaySQL without `sessions > 0`) → the floor is D0, not D1.
func TestCHJourneysReadsMatchTheProducedSessions(t *testing.T) {
	for _, tz := range []string{"Europe/Brussels", "America/New_York"} {
		t.Run(strings.ReplaceAll(tz, "/", "_"), func(t *testing.T) {
			testCHJourneysReadsMatchTheProducedSessions(t, tz)
		})
	}
}

func testCHJourneysReadsMatchTheProducedSessions(t *testing.T, tz string) {
	c := dbtesting.OpenDB(t)
	ch := setupJourneysCH(t)
	stopJourneyPointerMerges(t)
	ctx := context.Background()
	ensureJourneyEventPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneySite(t, c, site.ID)
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = $1 WHERE id = $2`, tz, site.ID); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation(tz)
	days := journeysFixture(t, c, ch, site.ID, loc)
	d0, d1, d2, d3, d4 := days[0], days[1], days[2], days[3], days[4]
	sessions := producedSessions(t, c, site.ID, days)
	// The handler's own bounds: site-local midnight to the last day's final microsecond.
	endOf := func(d time.Time) time.Time { return d.AddDate(0, 0, 1).Add(-time.Microsecond) }

	type rng struct {
		name       string
		start, end time.Time
		wantRows   bool
	}
	ranges := []rng{
		{"all five days", d0, endOf(d4), true},
		{"the replaced day alone", d3, endOf(d3), true},
		{"the tie day alone", d2, endOf(d2), true},
		{"the tombstoned day alone", d0, endOf(d0), false},
		{"empty range a month back", d0.AddDate(0, -1, 0), endOf(d0.AddDate(0, -1, 3)), false},
	}

	for _, r := range ranges {
		for _, filters := range [][]database.DimensionFilter{nil,
			{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
			{{Dimension: "device", Operator: "is_not", Values: []string{"tablet"}}}} {
			want := oracleEntryPoints(t, c, sessions, r.start, r.end, filters)
			got, err := ch.reader.JourneyEntryPointsCH(ctx, site.ID, r.start, r.end, database.PageFilters{Dimensions: filters})
			if err != nil {
				t.Fatalf("%s / entry points %v: clickhouse err %v", r.name, filters, err)
			}
			if !reflect.DeepEqual(want, got) {
				t.Errorf("%s / entry points %v differ\noracle:\n%sclickhouse:\n%s", r.name, filters, fmtEntries(want), fmtEntries(got))
			}
			if r.wantRows && filters == nil && len(want) == 0 {
				t.Errorf("%s / entry points: no rows in the oracle", r.name)
			}
		}
	}

	// The tie day: 61 entry paths, 60 of them tied at one session — exactly 50 come back (the same
	// as the oracle's, asserted above), in byte order after "/". Stated by hand here too, so the
	// oracle's own tie-break is not the only witness.
	entries, err := ch.reader.JourneyEntryPointsCH(ctx, site.ID, d2, endOf(d2), database.PageFilters{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/"}
	for i := 0; i < 60; i++ {
		want = append(want, fmt.Sprintf("%s%02d", prefixesForTieDay[i%6], 59-i))
	}
	sort.Strings(want) // byte order, every path tied at one session
	want = want[:50]
	gotPaths := make([]string, len(entries))
	for i, e := range entries {
		gotPaths[i] = e.Path
	}
	if !reflect.DeepEqual(gotPaths, want) {
		t.Fatalf("tie day entry points:\n got  %v\n want %v (the 50 byte-smallest of 61 tied paths)", gotPaths, want)
	}

	// The replaced day: its old keys are gone. Read as the Sankey the tab draws (/journeys/flow at
	// the widest depth): exactly one hop, / -> /pricing by one session.
	replaced, err := ch.reader.JourneyFlowCH(ctx, site.ID, d3, endOf(d3), database.JourneyFlowMaxDepth, "", database.PageFilters{})
	if err != nil {
		t.Fatal(err)
	}
	wantReplaced := database.NewJourneyFlow(database.JourneyFlowMaxDepth)
	if err := wantReplaced.SetColumn(0, 1, 1, []database.JourneyFlowPage{{Path: "/", Sessions: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := wantReplaced.SetColumn(1, 1, 1, []database.JourneyFlowPage{{Path: "/pricing", Sessions: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := wantReplaced.AddLink(database.JourneyFlowLink{Hop: 0, From: 0, To: 0, Sessions: 1}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(replaced, wantReplaced) {
		t.Fatalf("replaced day reads\nclickhouse %+v\nwant only / -> /pricing ×1 (the regrouped path, the convicted session gone)", replaced)
	}

	// The data window's floor: D1 — D0 is a tombstone (its only session was convicted and the day
	// rebuilt to nothing). The oracle's first day with a session says the same.
	chFirst, ok, err := ch.reader.JourneyFirstDayCH(ctx, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	oracleFirst := ""
	for _, s := range sessions {
		if d := s.FlowDate.Format("2006-01-02"); oracleFirst == "" || d < oracleFirst {
			oracleFirst = d
		}
	}
	if !ok || chFirst != d1.Format("2006-01-02") || oracleFirst != chFirst {
		t.Fatalf("first day: clickhouse %q (ok=%v), the produced sessions' %q; want both %s", chFirst, ok, oracleFirst, d1.Format("2006-01-02"))
	}
}

// The ordering promise of writeDayCH: a ClickHouse write the store refuses records nothing — no
// completion marker — so the next cycle offers the day again; and with the writer back, the same
// day is written and completed. With no writer installed at all the day is refused the same way:
// it is never recorded complete when it is stored nowhere.
//
// MUTATION CHECK: writeDayCH returning nil with no writer (its behaviour before the retirement)
// fails the first assertion — the day is recorded complete with nothing stored.
func TestProcessDayWritesClickHouseFirstAndStopsWhenItFails(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureJourneyEventPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneySite(t, c, site.ID)
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -2)
	jpv(t, c, site.ID, "s", "/", "", "BE", "desktop", day.Add(9*time.Hour))
	jpv(t, c, site.ID, "s", "/next", "", "BE", "desktop", day.Add(9*time.Hour+time.Minute))

	f := NewFlowAggregator(c, time.Hour)
	completed := func() (n int) {
		t.Helper()
		if err := c.DB().QueryRow(`SELECT count(*) FROM journey_day_state WHERE site_id = $1`, site.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	chjourneys.SetWriter(nil)
	if err := f.processDay(ctx, site.ID, day, day.AddDate(0, 0, 1)); !errors.Is(err, chjourneys.ErrNoWriter) {
		t.Fatalf("processDay with no writer installed: err %v, want chjourneys.ErrNoWriter", err)
	}
	if n := completed(); n != 0 {
		t.Fatalf("a day stored nowhere was recorded complete (%d completion rows)", n)
	}

	w := &recordingWriter{fail: errors.New("clickhouse is down")}
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })

	if err := f.processDay(ctx, site.ID, day, day.AddDate(0, 0, 1)); err == nil {
		t.Fatal("processDay succeeded with the ClickHouse write failing")
	}
	if n := completed(); n != 0 {
		t.Fatalf("a refused ClickHouse write still recorded the day complete (%d completion rows)", n)
	}

	w.fail = nil
	if err := f.processDay(ctx, site.ID, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	var sessions int
	if err := c.DB().QueryRow(`SELECT sessions FROM journey_day_state WHERE site_id = $1`, site.ID).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 1 || w.writes != 1 || w.lastSessions != 1 {
		t.Fatalf("after the retry: a completion row of %d sessions, %d ClickHouse writes of %d sessions; want 1, 1, 1",
			sessions, w.writes, w.lastSessions)
	}
}

// recordingWriter is a chjourneys.Writer that counts day writes and can be told to fail them.
type recordingWriter struct {
	fail         error
	writes       int
	lastSessions int
}

func (w *recordingWriter) WriteDay(_ context.Context, _ string, _ time.Time, flows []database.SessionFlowRecord, _ map[database.TransitionKey]int) error {
	if w.fail != nil {
		return w.fail
	}
	w.writes++
	w.lastSessions = len(flows)
	return nil
}
func (w *recordingWriter) ResetSite(context.Context, string) error { return w.fail }
func (w *recordingWriter) PurgeRetention(context.Context, string, time.Time) (uint64, error) {
	return 0, w.fail
}
func (w *recordingWriter) GCSuperseded(context.Context) (uint64, error)      { return 0, w.fail }
func (w *recordingWriter) SiteIDs(context.Context) ([]string, error)         { return nil, w.fail }
func (w *recordingWriter) PurgeSite(context.Context, string) (uint64, error) { return 0, w.fail }
