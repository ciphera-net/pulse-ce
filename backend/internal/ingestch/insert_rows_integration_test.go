package ingestch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// Writer.InsertRows (PR 3b, the demo site's generator): generated rows and their measures written as the
// WRITER identity, rows acknowledged first and their ds_dirty markers after. These tests run in
// cdc-test.yml's chdash-equivalence step as the restricted users that step creates (pulse_backend_writer
// for the Writer under test, pulse_ingest only to create pulse.event_engagement the way the engagement
// lane does at boot, the unrestricted login to read), and name themselves in
// ci/selectors/cdc-test/chdash-equivalence/internal/ingestch/insert-rows.txt.
//
// They need no Postgres: every site is a fresh random UUID, and its ClickHouse rows are deleted after.

// insertRowsEnv is what every test below starts from: the writer identity as cmd/server opens the
// restore's (MaxOpenConns 2, Cut true), pulse.event_engagement created, and a site of its own.
type insertRowsEnv struct {
	env chEnv
	w   *Writer
}

func insertRowsSetup(t *testing.T) insertRowsEnv {
	t.Helper()
	env := requireCH(t)
	// pulse.event_engagement is created by the engagement lane at boot, as the INGEST identity: the
	// writer identity holds no CREATE TABLE on it (cut_integration_test.go does the same).
	if err := cutWriter(t, env, env.addr).ApplyTargetSchema(context.Background(), TargetEngagement); err != nil {
		t.Fatalf("pulse.event_engagement as the ingest identity: %v", err)
	}
	return insertRowsEnv{env: env, w: maintenanceWriter(t, env)}
}

// insertRowsSite returns a site of its own whose ClickHouse rows (events, engagement, markers) are
// deleted when the test ends.
func (e insertRowsEnv) insertRowsSite(t *testing.T) string {
	t.Helper()
	site := uuid.NewString()
	t.Cleanup(func() {
		for _, table := range []string{"pulse.events", "pulse.ds_dirty", "pulse.event_engagement"} {
			_ = e.env.admin.Exec(context.Background(), `ALTER TABLE `+table+` DELETE WHERE site_id = toUUID(?) SETTINGS mutations_sync = 2`, site)
		}
	})
	return site
}

// insertRowsFixture is n pageviews of site and one engagement row each: UUIDv7 ids, whole-microsecond
// timestamps spread over three 15-minute buckets two to three hours ago (never the future), measures
// with engaged <= visible <= duration. The engagement key is the event's stored timestamp, as the join
// needs.
func insertRowsFixture(site string, n int) ([]Row, []EngagementRow) {
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(15 * time.Minute)
	rows := make([]Row, n)
	eng := make([]EngagementRow, n)
	for i := range rows {
		ts := base.Add(time.Duration(i%3)*15*time.Minute + time.Duration(i)*time.Millisecond + 123*time.Microsecond)
		e := &database.Event{ID: v7At(ts), SiteID: site, SessionID: fmt.Sprintf("ir-s%d", i%7), EventName: "pageview",
			Path: fmt.Sprintf("/p%d", i%5), DeviceType: "desktop", Timestamp: ts, CreatedAt: ts}
		rows[i] = FromEvent(e)
		duration, visible, engaged := 30+float64(i%10), 25+float64(i%10), 20+float64(i%10)
		scroll := int16(10 + i%80)
		eng[i] = EngagementRow{SiteID: site, EventID: e.ID, EventTSMicros: rows[i].TimestampMicros,
			Duration: &duration, VisibleDuration: &visible, EngagedDuration: &engaged, ScrollDepth: &scroll}
	}
	return rows, eng
}

func (e insertRowsEnv) insertRowsCount(t *testing.T, query string, args ...any) uint64 {
	t.Helper()
	return chCount(t, e.env, query, args...)
}

// insertRowsMarkerLSN is the newest marker the site has, 0 when it has none.
func (e insertRowsEnv) insertRowsMarkerLSN(t *testing.T, site string) uint64 {
	t.Helper()
	return e.insertRowsCount(t, `SELECT max(lsn) FROM pulse.ds_dirty WHERE site_id = toUUID(?)`, site)
}

// insertRowsSnapshot is what one pass of the observer saw.
type insertRowsSnapshot struct {
	markerLSN uint64 // newest ds_dirty marker of the site, 0 when none is visible
	events    uint64 // the site's rows in pulse.events
	engaged   uint64 // the site's rows in pulse.event_engagement
}

// insertRowsPassQuery is the observer's whole pass in ONE round trip: three scalar subqueries in one SELECT, the
// newest marker first, then the events, then the measures. A pass used to be three queries, so a slow ClickHouse
// stretched it threefold and the roughly one-second window the control looks for could fall between two passes; one
// query per pass takes each of those threefold-shorter, and TestInsertRowsObserverReadsMarkersBeforeRows holds the
// order the soundness below rests on.
func insertRowsPassQuery(markers, events, engagement string) string {
	return "SELECT (" + markers + "), (" + events + "), (" + engagement + ")"
}

const (
	insertRowsMarkersSub    = `SELECT max(lsn) FROM pulse.ds_dirty WHERE site_id = toUUID(?)`
	insertRowsEventsSub     = `SELECT count() FROM pulse.events WHERE site_id = toUUID(?)`
	insertRowsEngagementSub = `SELECT count() FROM pulse.event_engagement WHERE site_id = toUUID(?)`
)

// insertRowsObserverQuery is what every pass of the observer sends: the markers, then the events, then the measures.
var insertRowsObserverQuery = insertRowsPassQuery(insertRowsMarkersSub, insertRowsEventsSub, insertRowsEngagementSub)

// insertRowsObserve polls a site while a write is in flight and returns, from stop, every snapshot it took,
// the last one taken after stop was called (so after the write returned: the finished state is always
// among them).
//
// Each pass reads the MARKERS first and the rows after, on purpose: rows never disappear during these
// tests, so a marker seen at one instant and a row still missing a moment later proves the row was
// missing when the marker was already visible. The other order would report a violation for a write
// that is perfectly ordered. The markers are synchronous inserts, visible at once; the rows are an
// async insert the server flushes after its 1 s busy timeout, so a marker written BEFORE its rows sits
// in front of them for about a second, which a 10 ms poll cannot miss. The three reads are the scalar
// subqueries of one SELECT (insertRowsPassQuery), which ClickHouse evaluates in the order they are written:
// TestInsertRowsObserverReadsMarkersBeforeRows fails if a server ever stops doing so.
func insertRowsObserve(t *testing.T, env chEnv, site string) (stop func() []insertRowsSnapshot) {
	t.Helper()
	ctx := context.Background()
	pass := func() (insertRowsSnapshot, error) {
		var s insertRowsSnapshot
		if err := env.admin.QueryRow(ctx, insertRowsObserverQuery, site, site, site).Scan(&s.markerLSN, &s.events, &s.engaged); err != nil {
			return s, fmt.Errorf("one pass (markers, events, measures): %w", err)
		}
		return s, nil
	}
	var (
		snaps []insertRowsSnapshot
		quit  = make(chan struct{})
		done  = make(chan struct{})
		once  sync.Once
	)
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			default:
			}
			s, err := pass()
			if err != nil {
				t.Errorf("observer: %v", err)
				return
			}
			snaps = append(snaps, s)
			time.Sleep(10 * time.Millisecond)
		}
	}()
	// A test that fails between starting the observer and stopping it must not leave it polling: its
	// t.Errorf would then land after the test has ended. stop is idempotent for that reason.
	stop = func() []insertRowsSnapshot {
		once.Do(func() {
			close(quit)
			<-done // the goroutine owns snaps until it has returned
			if s, err := pass(); err != nil {
				t.Errorf("observer: final pass: %v", err)
			} else {
				snaps = append(snaps, s)
			}
		})
		return snaps
	}
	t.Cleanup(func() { stop() })
	return stop
}

// insertRowsCountSeen counts the snapshots for which pred holds.
func insertRowsCountSeen(snaps []insertRowsSnapshot, pred func(insertRowsSnapshot) bool) int {
	n := 0
	for _, s := range snaps {
		if pred(s) {
			n++
		}
	}
	return n
}

// insertRowsControl runs write on a fresh site under an observer, up to attempts times, and reports whether any pass of
// an attempt satisfied seen, with the number of passes each attempt took (for the failure message). It is the control
// of the order test: the observer must be able to SEE a marker written before its rows. That window is about a second
// (the rows are an async insert), so on a ClickHouse that is slow right now an attempt can fall between two passes
// with nothing wrong with the observer; a control that saw nothing is therefore repeated on a fresh site before the
// observer is called blind. A real blindness shows on every attempt.
func (e insertRowsEnv) insertRowsControl(t *testing.T, attempts int, write func(site string), seen func(insertRowsSnapshot) bool) (saw bool, passes []int) {
	t.Helper()
	for attempt := 0; attempt < attempts; attempt++ {
		site := e.insertRowsSite(t)
		stop := insertRowsObserve(t, e.env, site)
		write(site)
		snaps := stop()
		passes = append(passes, len(snaps))
		if insertRowsCountSeen(snaps, seen) > 0 {
			return true, passes
		}
	}
	return false, passes
}

// insertRowsControlAttempts is how many times a control that saw nothing is repeated before it fails.
const insertRowsControlAttempts = 3

// TestInsertRowsObserverReadsMarkersBeforeRows: the order test below rests on each pass reading the markers BEFORE the
// rows, and a pass is the scalar subqueries of one SELECT (insertRowsPassQuery), which ClickHouse evaluates in the order
// they are written. Two things are held here. The observer's own query (insertRowsObserverQuery) names the markers first,
// then the events, then the measures. And the server does read subqueries in the order they are written: the same template
// is run with subqueries that raise their own name, and the one evaluated first is the one that raises, whichever order
// they are written in. A server that evaluated them in another order, or in parallel, would have the observer report a
// violation for a write that is perfectly ordered, and this fails first.
//
// Mutations: put the events subquery before the markers one in insertRowsObserverQuery (the text check fails), and
// let a ClickHouse that reads subqueries in another order run it (the probe fails).
func TestInsertRowsObserverReadsMarkersBeforeRows(t *testing.T) {
	q := insertRowsObserverQuery
	m, ev, en := strings.Index(q, insertRowsMarkersSub), strings.Index(q, insertRowsEventsSub), strings.Index(q, insertRowsEngagementSub)
	if m < 0 || ev < 0 || en < 0 || !(m < ev && ev < en) {
		t.Fatalf("the observer's query does not read the markers, then the events, then the measures (at %d, %d, %d in %q): a pass would read a row before the marker it is judged against", m, ev, en, q)
	}
	env := requireCH(t)
	const markers, events, measures = "SELECT throwIf(1, 'markers read first')", "SELECT throwIf(1, 'events read first')", "SELECT throwIf(1, 'measures read first')"
	for _, tc := range []struct{ name, query, want string }{
		{"markers written first", insertRowsPassQuery(markers, events, measures), "markers read first"},
		{"events written first", insertRowsPassQuery(events, markers, measures), "events read first"},
		{"measures written first", insertRowsPassQuery(measures, events, markers), "measures read first"},
	} {
		var a, b, c uint8
		err := env.admin.QueryRow(context.Background(), tc.query).Scan(&a, &b, &c)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: the query raised %v, want %q: the subqueries are not evaluated in the order they are written, so the observer's markers-before-rows read is not guaranteed", tc.name, err, tc.want)
		}
	}
}

// TestInsertRowsWritesMarkersOnlyAfterTheirRows: while InsertRows is in flight, a ds_dirty marker is
// never visible before every row it covers is, for the events and for the measures, and every row ends
// up covered by a marker at or above its version.
//
// The observer is proved sensitive in the same test: the lane's own insert, Writer.Insert(TargetEvents),
// writes its markers BEFORE its rows, and the observer must catch that window, for the events and (through
// insertWith with the before-rule) for the engagement rows. A blind observer would pass InsertRows
// whatever its order.
//
// Mutations: markerPolicy{after: false} for the events or for the engagement insert in writeRows (the
// markers before their rows) — each fails here with its own message.
func TestInsertRowsWritesMarkersOnlyAfterTheirRows(t *testing.T) {
	e := insertRowsSetup(t)
	ctx := context.Background()

	// Controls: the lane's order (markers before rows) is visible to the observer. Each control is tried up to
	// insertRowsControlAttempts times, on a fresh site each time, so that a ClickHouse that is slow at that moment
	// does not fail it; an observer that is really blind sees nothing on every attempt.
	const ctlN = 40
	saw, passes := e.insertRowsControl(t, insertRowsControlAttempts, func(site string) {
		rows, _ := insertRowsFixture(site, ctlN)
		if err := e.w.Insert(ctx, TargetEvents, NewBatch(rows, time.Now())); err != nil {
			t.Fatalf("control: Insert(TargetEvents): %v", err)
		}
	}, func(s insertRowsSnapshot) bool { return s.markerLSN > 0 && s.events < ctlN })
	if !saw {
		t.Fatalf("control: the observer never saw the lane's marker (written before its rows) ahead of the rows, in %v passes of %d attempts: it is blind, so its verdict on InsertRows below means nothing", passes, insertRowsControlAttempts)
	}
	saw, passes = e.insertRowsControl(t, insertRowsControlAttempts, func(site string) {
		_, eng := insertRowsFixture(site, ctlN)
		before := markerPolicy{table: "ds_dirty", after: false}
		if err := e.w.insertWith(ctx, TargetEngagement, before, false, []*Batch{NewEngagementBatch(eng, time.Now())}); err != nil {
			t.Fatalf("control: engagement insert with the before-rule: %v", err)
		}
	}, func(s insertRowsSnapshot) bool { return s.markerLSN > 0 && s.engaged < ctlN })
	if !saw {
		t.Fatalf("control: the observer never saw an engagement marker written before its rows ahead of them, in %v passes of %d attempts: it is blind", passes, insertRowsControlAttempts)
	}

	// InsertRows, the events: no pass sees a marker with the events not all visible.
	site := e.insertRowsSite(t)
	rows, _ := insertRowsFixture(site, 40)
	stop := insertRowsObserve(t, e.env, site)
	if err := e.w.InsertRows(ctx, rows, nil); err != nil {
		t.Fatalf("InsertRows (events): %v", err)
	}
	snaps := stop()
	if n := insertRowsCountSeen(snaps, func(s insertRowsSnapshot) bool { return s.markerLSN > 0 && s.events < uint64(len(rows)) }); n != 0 {
		t.Fatalf("%d of %d passes saw a ds_dirty marker while fewer than the %d events were visible: the markers were written before their rows", n, len(snaps), len(rows))
	}
	if n := insertRowsCountSeen(snaps, func(s insertRowsSnapshot) bool { return s.markerLSN > 0 && s.events == uint64(len(rows)) }); n == 0 {
		t.Fatalf("the observer never saw the finished write (marker and every event) in %d passes", len(snaps))
	}
	if n := uncoveredRows(t, e.env, site); n != 0 {
		t.Fatalf("%d rows have no dirty marker at or above their version", n)
	}

	// InsertRows, the measures, in a call of their own on a site of its own, so that any marker seen is
	// theirs: no pass sees one with the measures not all visible.
	engSite := e.insertRowsSite(t)
	_, eng := insertRowsFixture(engSite, 40)
	stop = insertRowsObserve(t, e.env, engSite)
	if err := e.w.InsertRows(ctx, nil, eng); err != nil {
		t.Fatalf("InsertRows (engagement only): %v", err)
	}
	snaps = stop()
	if n := insertRowsCountSeen(snaps, func(s insertRowsSnapshot) bool { return s.markerLSN > 0 && s.engaged < uint64(len(eng)) }); n != 0 {
		t.Fatalf("%d of %d passes saw a ds_dirty marker while fewer than the %d measures were visible: the markers were written before their rows", n, len(snaps), len(eng))
	}
	if n := insertRowsCountSeen(snaps, func(s insertRowsSnapshot) bool { return s.markerLSN > 0 && s.engaged == uint64(len(eng)) }); n == 0 {
		t.Fatalf("the observer never saw the finished engagement write (marker and every measure) in %d passes", len(snaps))
	}
}

// TestInsertRowsStampsItsMarkersOneSecondPastTheCallsClock: with the Writer's clock frozen, the rows'
// version is that instant in nanoseconds and every marker's lsn is exactly one second past it (markerSkew,
// the margin a build on a pod whose clock runs a little ahead of this one must not slip through), for the
// events' markers and for the measures'. The ordering test cannot see the margin: an insert takes about a
// second by itself, so a marker stamped with no margin at all still lands past the version.
//
// Mutations: markerSkew set to 0, or to another duration — each fails here.
func TestInsertRowsStampsItsMarkersOneSecondPastTheCallsClock(t *testing.T) {
	e := insertRowsSetup(t)
	ctx := context.Background()
	frozen := time.Now().UTC().Truncate(time.Microsecond)
	e.w.now = func() time.Time { return frozen }
	t.Cleanup(func() { e.w.now = time.Now })
	for _, tc := range []struct {
		name     string
		rows     bool
		measures bool
	}{{"events", true, false}, {"measures", false, true}} {
		site := e.insertRowsSite(t)
		rows, eng := insertRowsFixture(site, 9)
		var callRows []Row
		var callEng []EngagementRow
		if tc.rows {
			callRows = rows
		}
		if tc.measures {
			callEng = eng
		}
		if err := e.w.InsertRows(ctx, callRows, callEng); err != nil {
			t.Fatalf("%s: InsertRows: %v", tc.name, err)
		}
		table := "pulse.events"
		if tc.measures {
			table = "pulse.event_engagement"
		}
		version := e.insertRowsCount(t, `SELECT max(_version) FROM `+table+` WHERE site_id = toUUID(?)`, site)
		if want := uint64(frozen.UnixNano()); version != want {
			t.Fatalf("%s: version %d; want the frozen clock %d", tc.name, version, want)
		}
		// Three buckets, one marker each, all stamped alike.
		var n, distinct uint64
		var lsn uint64
		if err := e.env.admin.QueryRow(ctx, `SELECT count(), uniqExact(lsn), max(lsn) FROM pulse.ds_dirty WHERE site_id = toUUID(?)`, site).Scan(&n, &distinct, &lsn); err != nil {
			t.Fatalf("%s: read the markers: %v", tc.name, err)
		}
		if n != 3 || distinct != 1 {
			t.Fatalf("%s: %d markers with %d distinct lsn; want 3 markers (three 15-minute buckets) stamped alike", tc.name, n, distinct)
		}
		if want := uint64(frozen.Add(time.Second).UnixNano()); lsn != want {
			t.Fatalf("%s: marker lsn %d is %d ns past the call's clock; want exactly one second (%d)", tc.name, lsn, int64(lsn)-int64(version), int64(time.Second))
		}
	}
}

// TestInsertRowsVersionsAreTheNanosecondInstantOfTheCall: every row of a call carries ONE version, the
// call's instant in nanoseconds (above every WAL LSN pulse-cdc ever wrote), never in the future and never
// before the call began, for the events and for the measures.
//
// Mutations: NewBatch / NewEngagementBatch given a microsecond or second instant, or a future one
// (now + a minute), in writeRows — each fails here.
func TestInsertRowsVersionsAreTheNanosecondInstantOfTheCall(t *testing.T) {
	e := insertRowsSetup(t)
	site := e.insertRowsSite(t)
	rows, eng := insertRowsFixture(site, 25)
	start := time.Now()
	if err := e.w.InsertRows(context.Background(), rows, eng); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	end := time.Now()
	for _, table := range []string{"pulse.events", "pulse.event_engagement"} {
		lo := e.insertRowsCount(t, `SELECT min(_version) FROM `+table+` WHERE site_id = toUUID(?)`, site)
		hi := e.insertRowsCount(t, `SELECT max(_version) FROM `+table+` WHERE site_id = toUUID(?)`, site)
		if lo != hi {
			t.Errorf("%s: the rows of one call carry versions %d..%d; want one", table, lo, hi)
		}
		if !daystate.BuiltInNanosecondDomain(lo) {
			t.Errorf("%s: version %d is below the nanosecond domain", table, lo)
		}
		if int64(lo) < start.UnixNano() || int64(hi) > end.UnixNano() {
			t.Errorf("%s: versions %d..%d fall outside the call's window %d..%d: a version is the call's own instant, never the future", table, lo, hi, start.UnixNano(), end.UnixNano())
		}
	}
}

// TestInsertRowsReplayKeepsOneFinalRowPerKey: the same rows written again, by a retry or a re-run of a
// day, land at a higher version and FINAL keeps one row per key — for the events and the measures — and
// the later call's values are the ones kept (a re-run that changes a non-key column replaces it).
//
// Mutations: a fresh event id or a shifted timestamp per call (the generator's old failure mode: every
// re-run ADDS rows), or a version that does not rise (a constant) — each fails here.
func TestInsertRowsReplayKeepsOneFinalRowPerKey(t *testing.T) {
	e := insertRowsSetup(t)
	ctx := context.Background()
	site := e.insertRowsSite(t)
	const n = 20
	rows, eng := insertRowsFixture(site, n)
	finalEvents := func() uint64 {
		return e.insertRowsCount(t, `SELECT count() FROM pulse.events FINAL WHERE site_id = toUUID(?)`, site)
	}
	finalEngagement := func() uint64 {
		return e.insertRowsCount(t, `SELECT count() FROM pulse.event_engagement FINAL WHERE site_id = toUUID(?)`, site)
	}

	// The version FINAL keeps is the newest written, so it must rise with every call (a replay that
	// wrote the same version would tie and keep either row).
	finalVersion := func() uint64 {
		return e.insertRowsCount(t, `SELECT max(_version) FROM pulse.events FINAL WHERE site_id = toUUID(?)`, site)
	}
	var previous uint64
	for call := 1; call <= 2; call++ {
		if err := e.w.InsertRows(ctx, rows, eng); err != nil {
			t.Fatalf("InsertRows, call %d: %v", call, err)
		}
		if got := finalEvents(); got != n {
			t.Fatalf("after call %d pulse.events FINAL holds %d rows; want %d (one per key)", call, got, n)
		}
		if got := finalEngagement(); got != n {
			t.Fatalf("after call %d pulse.event_engagement FINAL holds %d rows; want %d (one per key)", call, got, n)
		}
		if v := finalVersion(); v <= previous {
			t.Fatalf("after call %d the version FINAL keeps is %d, not above the previous call's %d", call, v, previous)
		} else {
			previous = v
		}
	}

	// A third call, same keys, a different path: the later version replaces the earlier row.
	replayed := make([]Row, len(rows))
	copy(replayed, rows)
	for i := range replayed {
		replayed[i].Path = "/replayed"
	}
	if err := e.w.InsertRows(ctx, replayed, nil); err != nil {
		t.Fatalf("InsertRows, third call: %v", err)
	}
	if got := finalEvents(); got != n {
		t.Fatalf("after the third call pulse.events FINAL holds %d rows; want %d", got, n)
	}
	if got := e.insertRowsCount(t, `SELECT countIf(path = '/replayed') FROM pulse.events FINAL WHERE site_id = toUUID(?)`, site); got != n {
		t.Fatalf("%d of %d rows carry the third call's path: a later version must replace an earlier one", got, n)
	}
	if v := finalVersion(); v <= previous {
		t.Fatalf("after the third call the version FINAL keeps is %d, not above the previous call's %d", v, previous)
	}
}

// TestInsertRowsEngagementMeasuresOnlyGrow: pulse.event_engagement keeps the maximum of each measure
// per event. A replay with smaller values changes nothing; a larger one raises them; a replay that does
// not report a measure (nil) never erases it; and an engagement-only call (no event rows) is the way a
// page still open has its measures raised later, and writes its own markers.
//
// Mutations: a plain MergeTree table (the table is not this package's to change), measures written as
// zero for nil, or an engagement-only call that writes no markers — each fails here.
func TestInsertRowsEngagementMeasuresOnlyGrow(t *testing.T) {
	e := insertRowsSetup(t)
	ctx := context.Background()
	site := e.insertRowsSite(t)
	rows, _ := insertRowsFixture(site, 3)
	key := func(i int) EngagementRow {
		return EngagementRow{SiteID: site, EventID: rows[i].ID, EventTSMicros: rows[i].TimestampMicros}
	}
	measure := func(r EngagementRow, d, v, g float64, s int16) EngagementRow {
		r.Duration, r.VisibleDuration, r.EngagedDuration, r.ScrollDepth = &d, &v, &g, &s
		return r
	}
	type measures struct {
		duration, visible, engaged float64
		scroll                     int16
	}
	read := func(i int) measures {
		var m measures
		var d, v, g *float64
		var s *int16
		err := e.env.admin.QueryRow(ctx, `SELECT duration, visible_duration, engaged_duration, scroll_depth FROM pulse.event_engagement FINAL
			WHERE site_id = toUUID(?) AND event_id = toUUID(?)`, site, rows[i].ID).Scan(&d, &v, &g, &s)
		if err != nil {
			t.Fatalf("read the measures of event %d: %v", i, err)
		}
		if d == nil || v == nil || g == nil || s == nil {
			t.Fatalf("event %d: a measure is NULL: %v %v %v %v", i, d, v, g, s)
		}
		m.duration, m.visible, m.engaged, m.scroll = *d, *v, *g, *s
		return m
	}

	// The events, then the first measures with them.
	if err := e.w.InsertRows(ctx, rows, []EngagementRow{measure(key(0), 10, 8, 6, 40), measure(key(1), 10, 8, 6, 40), measure(key(2), 10, 8, 6, 40)}); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if got, want := read(0), (measures{10, 8, 6, 40}); got != want {
		t.Fatalf("first write: %+v; want %+v", got, want)
	}

	// Smaller values on every measure: nothing is lowered.
	if err := e.w.InsertRows(ctx, nil, []EngagementRow{measure(key(0), 5, 4, 3, 10)}); err != nil {
		t.Fatalf("InsertRows (smaller): %v", err)
	}
	if got, want := read(0), (measures{10, 8, 6, 40}); got != want {
		t.Fatalf("after a replay with smaller measures: %+v; want %+v unchanged: a measure never goes down", got, want)
	}

	// Larger ones raise them; the other events keep theirs.
	if err := e.w.InsertRows(ctx, nil, []EngagementRow{measure(key(0), 20, 15, 12, 90)}); err != nil {
		t.Fatalf("InsertRows (larger): %v", err)
	}
	if got, want := read(0), (measures{20, 15, 12, 90}); got != want {
		t.Fatalf("after a replay with larger measures: %+v; want %+v", got, want)
	}
	if got, want := read(1), (measures{10, 8, 6, 40}); got != want {
		t.Fatalf("an event the later calls did not name changed: %+v; want %+v", got, want)
	}

	// A call that reports only the duration raises it and leaves the other measures where they were.
	partial := key(0)
	d := 25.0
	partial.Duration = &d
	lsnBefore := e.insertRowsMarkerLSN(t, site)
	if err := e.w.InsertRows(ctx, nil, []EngagementRow{partial}); err != nil {
		t.Fatalf("InsertRows (duration only): %v", err)
	}
	if got, want := read(0), (measures{25, 15, 12, 90}); got != want {
		t.Fatalf("after a call that reports only the duration: %+v; want %+v: an unreported measure is not erased", got, want)
	}
	if lsnAfter := e.insertRowsMarkerLSN(t, site); lsnAfter <= lsnBefore {
		t.Fatalf("an engagement-only call left the newest marker at %d (was %d): the day would never be rebuilt with the raised measure", lsnAfter, lsnBefore)
	}
}

// TestInsertRowsWritesItsMarkersWhateverTheWritersCutFlag: InsertRows names its marker policy itself, so
// a Writer opened without Cut (the flag markerPolicy reads for a lane's engagement insert) writes the
// same markers after the same rows, for the events and for the measures. A generator whose writer
// config forgot Cut would otherwise raise its measures with no marker, and the day-state builder would
// never rebuild the day.
//
// Mutation: take the engagement insert's policy from w.markerPolicy(TargetEngagement) in writeRows, and
// the measures' markers vanish for this Writer.
func TestInsertRowsWritesItsMarkersWhateverTheWritersCutFlag(t *testing.T) {
	e := insertRowsSetup(t)
	user, pass := os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_PASSWORD")
	w, err := OpenWriter(WriterConfig{Addr: []string{e.env.addr}, Database: "pulse", Username: user, Password: pass,
		DialTimeout: 10 * time.Second, MaxOpenConns: 2, Cut: false})
	if err != nil {
		t.Fatalf("OpenWriter as the writer identity without Cut: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	site := e.insertRowsSite(t)
	rows, eng := insertRowsFixture(site, 12)
	if err := w.InsertRows(context.Background(), rows, nil); err != nil {
		t.Fatalf("InsertRows (events): %v", err)
	}
	eventsLSN := e.insertRowsMarkerLSN(t, site)
	if eventsLSN == 0 {
		t.Fatal("no marker after the events were written")
	}
	if err := w.InsertRows(context.Background(), nil, eng); err != nil {
		t.Fatalf("InsertRows (engagement only): %v", err)
	}
	if lsn := e.insertRowsMarkerLSN(t, site); lsn <= eventsLSN {
		t.Fatalf("newest marker lsn %d after the measures, was %d after the events: a Writer without Cut wrote the measures with no marker", lsn, eventsLSN)
	}
	if n := uncoveredRows(t, e.env, site); n != 0 {
		t.Fatalf("%d rows have no dirty marker at or above their version", n)
	}
}

// TestInsertRowsRefusesMoreThanTheCallCap: more than MaxInsertRows event rows, or more than
// MaxInsertRows engagement rows, are refused whole with ErrInsertTooLarge BEFORE anything is sent (the
// Writer here has no connection at all, so any attempt would panic), and an empty call is a no-op.
//
// Mutations: the cap removed, raised, or applied to the events only — each fails here.
func TestInsertRowsRefusesMoreThanTheCallCap(t *testing.T) {
	w := &Writer{} // no connection and no clock: the refusal must come before either is used
	ctx := context.Background()
	call := func(rows, eng int) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("the call went past the cap to the connection and panicked there: %v", r)
			}
		}()
		return w.InsertRows(ctx, make([]Row, rows), make([]EngagementRow, eng))
	}
	for _, tc := range []struct {
		name      string
		rows, eng int
	}{
		{"one event row over the cap", MaxInsertRows + 1, 0},
		{"one engagement row over the cap", 0, MaxInsertRows + 1},
		{"both over the cap", MaxInsertRows + 1, MaxInsertRows + 1},
		{"events over the cap with a small engagement slice", MaxInsertRows + 1, 5},
		{"engagement over the cap with a small events slice", 5, MaxInsertRows + 1},
	} {
		if err := call(tc.rows, tc.eng); !errors.Is(err, ErrInsertTooLarge) {
			t.Errorf("%s: err = %v; want ErrInsertTooLarge", tc.name, err)
		}
	}
	if err := w.InsertRows(ctx, nil, nil); err != nil {
		t.Errorf("an empty call: %v; want nil", err)
	}
	if MaxInsertRows != 4000 {
		t.Errorf("MaxInsertRows = %d; the plan fixes it at 4,000 (the writer identity's 100 MB per-query budget)", MaxInsertRows)
	}
}

// TestInsertRowsTakesAFullChunkUnderTheWriterBudget: a call of exactly MaxInsertRows events and
// MaxInsertRows measures goes through the restricted writer, whose profile (cdc-test.yml creates
// production's) refuses a query over 100 MB: both inserts are acknowledged and every row is visible.
// The cap is only worth stating if a full chunk fits.
//
// Mutation: MaxInsertRows raised far past the budget (to 400,000, say): this test then sends a chunk of
// that size, the server refuses the insert and the test fails on that error.
func TestInsertRowsTakesAFullChunkUnderTheWriterBudget(t *testing.T) {
	e := insertRowsSetup(t)
	site := e.insertRowsSite(t)
	rows, eng := insertRowsFixture(site, MaxInsertRows)
	if err := e.w.InsertRows(context.Background(), rows, eng); err != nil {
		t.Fatalf("a full chunk of %d rows through the writer identity: %v", MaxInsertRows, err)
	}
	if got := e.insertRowsCount(t, `SELECT count() FROM pulse.events FINAL WHERE site_id = toUUID(?)`, site); got != MaxInsertRows {
		t.Fatalf("pulse.events holds %d rows of the chunk; want %d", got, MaxInsertRows)
	}
	if got := e.insertRowsCount(t, `SELECT count() FROM pulse.event_engagement FINAL WHERE site_id = toUUID(?)`, site); got != MaxInsertRows {
		t.Fatalf("pulse.event_engagement holds %d rows of the chunk; want %d", got, MaxInsertRows)
	}
	if n := uncoveredRows(t, e.env, site); n != 0 {
		t.Fatalf("%d rows of the chunk have no dirty marker at or above their version", n)
	}
}
