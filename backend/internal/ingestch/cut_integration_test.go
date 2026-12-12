package ingestch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/engagementbuffer"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Phase 4 step 7 — THE CUT (design §4A.14). These tests run the ingest path as cmd/server wires it
// with INGEST_TARGET=clickhouse — the real eventbuffer handing every flush to the events lane, the
// real engagement buffer resolving keys and handing touches to the engagement lane, the ingest
// identity with its production profile and grants (.woodpecker/cdc-test.yml) — against real Postgres
// and ClickHouse, and read the result back as the admin login and as the dashboard identity. Named in
// ci/selectors/cdc-test/chdash-equivalence/internal/ingestch/ingest-cut.txt.

// cutWriter opens the ingest identity with Cut set, as cmd/server does under the cut.
func cutWriter(t *testing.T, env chEnv, addr string) *Writer {
	t.Helper()
	w, err := OpenWriter(WriterConfig{
		Addr: []string{addr}, Database: "pulse", Username: env.user, Password: env.pass,
		DialTimeout: 10 * time.Second, Cut: true,
	})
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.ApplyStateSchema(context.Background()); err != nil {
		t.Fatalf("ApplyStateSchema as the ingest identity: %v", err)
	}
	return w
}

// cutSetup is pgSetup plus the cut's own targets: an empty spool for both lanes, and the site's
// ClickHouse rows (events, engagement, markers) removed afterwards.
func cutSetup(t *testing.T, env chEnv) (*database.Client, string) {
	t.Helper()
	c, site := pgSetup(t)
	clear := func() {
		_, _ = c.DB().Exec(`DELETE FROM ingest_spool WHERE target IN ($1, $2)`, TargetEvents, TargetEngagement)
	}
	clear()
	t.Cleanup(func() {
		clear()
		ctx := context.Background()
		for _, table := range []string{"pulse.events", "pulse.ds_dirty", "pulse.event_engagement"} {
			_ = env.admin.Exec(ctx, `ALTER TABLE `+table+` DELETE WHERE site_id = toUUID(?) SETTINGS mutations_sync = 2`, site)
		}
	})
	return c, site
}

// startCutPipeline is one pod's ingest path under the cut: the real eventbuffer writing nothing to
// Postgres and handing every flush to the events lane.
func startCutPipeline(t *testing.T, c *database.Client, ins Inserter, cfg LaneConfig, keys eventbuffer.EventKeySink) (*eventbuffer.EventBuffer, *Lane) {
	t.Helper()
	lane := NewLane(TargetEvents, ins, NewPGSpool(c.GetDB, "cut-test"), fastLane(cfg))
	lane.Start()
	t.Cleanup(lane.Stop)
	eb := eventbuffer.New(c, nil)
	eb.SetClickHouseTarget(lane, keys)
	eb.Start()
	return eb, lane
}

// cutEvents are n pageviews of site with UUIDv7 ids, spread over three 15-minute buckets an hour
// ago, each timestamp carrying sub-microsecond nanoseconds (the stored value is Postgres' rounding).
func cutEvents(site string, n int) []*database.Event {
	base := time.Now().UTC().Add(-time.Hour).Truncate(15 * time.Minute)
	out := make([]*database.Event, n)
	for i := range out {
		ts := base.Add(time.Duration(i%3)*15*time.Minute + time.Duration(i)*time.Millisecond + 123_456_789)
		out[i] = &database.Event{ID: v7At(ts), SiteID: site, SessionID: fmt.Sprintf("cut-s%d", i%7),
			EventName: "pageview", Path: fmt.Sprintf("/p%d", i%5), DeviceType: "desktop", Timestamp: ts, CreatedAt: ts}
	}
	return out
}

func eventsFinalIDs(t *testing.T, env chEnv, site string) []string {
	t.Helper()
	rows, err := env.admin.Query(context.Background(), `SELECT toString(id) FROM pulse.events FINAL WHERE site_id = toUUID(?) ORDER BY 1`, site)
	if err != nil {
		t.Fatalf("pulse.events final ids: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

func pgEventRows(t *testing.T, c *database.Client, site string) int {
	t.Helper()
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM events WHERE site_id = $1`, site).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func cutLosses() float64 {
	total := testutil.ToFloat64(metrics.EventsDropped)
	for _, r := range []string{"rejected", "retry_full", "shutdown"} {
		total += testutil.ToFloat64(metrics.EventsLost.WithLabelValues(r))
	}
	for _, target := range []string{TargetEvents, TargetEngagement} {
		for _, r := range []string{"queue_full", "hold_full", "shutdown", "panic"} {
			total += testutil.ToFloat64(metrics.IngestCHLost.WithLabelValues(target, r))
		}
	}
	return total
}

// uncoveredRows counts the site's rows in pulse.events whose (site, 15-minute bucket) has no marker
// in pulse.ds_dirty at or above the row's version: a row the per-day state builder could miss.
func uncoveredRows(t *testing.T, env chEnv, site string) uint64 {
	t.Helper()
	return chCount(t, env, `
		SELECT countIf(m.lsn < e.v)
		FROM (SELECT toDateTime(toStartOfFifteenMinutes(timestamp)) AS b, _version AS v FROM pulse.events WHERE site_id = toUUID(?)) e
		LEFT JOIN (SELECT bucket, max(lsn) AS lsn FROM pulse.ds_dirty WHERE site_id = toUUID(?) GROUP BY bucket) m ON e.b = m.bucket`,
		site, site)
}

// TestCutEventsLandOnceInClickHouseAndNeverInPostgres: under the cut every accepted event reaches
// pulse.events once (one version per id, a nanosecond version above every WAL LSN), Postgres `events`
// receives nothing, every row is covered by a dirty marker at or above its version written before it,
// and the ingest watermark — read by the dashboard identity, and by the builder's daystate function —
// passes every version once the lane has acknowledged them.
//
// Mutations: the eventbuffer also (or only) writing Postgres; the events target without markers or
// with markers after the rows at a lower lsn; readers still on the CDC watermark — each fails here.
func TestCutEventsLandOnceInClickHouseAndNeverInPostgres(t *testing.T) {
	env := requireCH(t)
	c, site := cutSetup(t, env)
	w := cutWriter(t, env, env.addr)
	beforeLoss := cutLosses()

	eb, lane := startCutPipeline(t, c, w, LaneConfig{State: w, Pod: "cut-a-" + site[:8]}, nil)
	events := cutEvents(site, 300)
	enqueueAll(t, eb, events)
	eb.Stop()
	waitFor(t, 60*time.Second, "every event in pulse.events", func() bool { return len(eventsFinalIDs(t, env, site)) == len(events) })

	if got := eventsFinalIDs(t, env, site); !equalStrings(got, idsOf(events)) {
		t.Fatalf("pulse.events FINAL holds %d rows for %d events (or a different id set)", len(got), len(events))
	}
	if n := pgEventRows(t, c, site); n != 0 {
		t.Fatalf("Postgres events holds %d rows of the site after the cut; want 0", n)
	}
	var minVersion, maxVersion, physical, maxVersions uint64
	if err := env.admin.QueryRow(context.Background(),
		`SELECT min(_version), max(_version), count(), max(v) FROM (SELECT _version, uniqExact(_version) OVER (PARTITION BY id) AS v FROM pulse.events WHERE site_id = toUUID(?))`,
		site).Scan(&minVersion, &maxVersion, &physical, &maxVersions); err != nil {
		t.Fatal(err)
	}
	if physical != uint64(len(events)) || maxVersions != 1 {
		t.Fatalf("physical rows %d, versions per id %d; want %d and 1", physical, maxVersions, len(events))
	}
	if !daystate.BuiltInNanosecondDomain(minVersion) {
		t.Fatalf("a row carries version %d, below the nanosecond domain (%d): it would lose to a CDC write", minVersion, daystate.NanosecondDomainFloor)
	}
	if n := uncoveredRows(t, env, site); n != 0 {
		t.Fatalf("%d rows have no dirty marker at or above their version", n)
	}

	// Readers: the dashboard identity, on the ingest watermark, passes every version.
	dash := dashboardClient(t, env, chdash.Config{})
	waitFor(t, 30*time.Second, "the ingest watermark past every version", func() bool {
		wm, err := dash.IngestWatermark(context.Background())
		return err == nil && uint64(wm.UnixNano()) >= maxVersion
	})
	if err := dash.WaitForWatermark(context.Background(), time.Unix(0, int64(maxVersion)), 10*time.Second); err != nil {
		t.Fatalf("a reader on the ingest watermark waits past the acknowledged rows: %v", err)
	}
	// The builder's watermark is the same signal in the lsn domain.
	admin := clickhouse.OpenDB(&clickhouse.Options{Addr: []string{env.addr},
		Auth: clickhouse.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")}})
	defer admin.Close()
	lsn, commit, err := daystate.IngestWatermark(context.Background(), admin)
	if err != nil || lsn < maxVersion || uint64(commit.UnixNano()) != lsn {
		t.Fatalf("daystate.IngestWatermark = %d, %v, %v; want ≥ %d and the commit time equal to the lsn", lsn, commit, err, maxVersion)
	}
	lane.Stop()
	if cutLosses() != beforeLoss {
		t.Fatal("a loss counter moved")
	}
	// The shadow's marker table exists only once a shadow lane has run on this server (a fresh CI
	// ClickHouse runs this test first): absent, the cut cannot have written into it.
	if chCount(t, env, `SELECT count() FROM system.tables WHERE database = 'pulse' AND name = 'ds_dirty_shadow'`) > 0 {
		if n := chCount(t, env, `SELECT count() FROM pulse.ds_dirty_shadow WHERE site_id = toUUID(?)`, site); n != 0 {
			t.Fatalf("the cut wrote %d markers into the shadow's table", n)
		}
	}
}

// TestCutClickHouseOutageSpoolsThenDrainsEveryRow: ClickHouse taken away mid-stream (every connection
// reset, new ones refused) spools the lane's batches in Postgres ingest_spool; once it is back every
// row lands exactly once, Postgres `events` still holds nothing, and nothing is counted lost.
func TestCutClickHouseOutageSpoolsThenDrainsEveryRow(t *testing.T) {
	env := requireCH(t)
	c, site := cutSetup(t, env)
	proxy := startProxy(t, env.addr)
	w := cutWriter(t, env, proxy.addr())
	beforeLoss := cutLosses()
	spooledBefore := testutil.ToFloat64(metrics.EventsSpooled.WithLabelValues(TargetEvents))

	eb, lane := startCutPipeline(t, c, w, LaneConfig{State: w, Pod: "cut-b-" + site[:8], AttemptTimeout: 3 * time.Second}, nil)
	events := cutEvents(site, 600)
	enqueueAll(t, eb, events[:200])
	waitFor(t, 30*time.Second, "the first rows in pulse.events", func() bool { return len(eventsFinalIDs(t, env, site)) > 0 })
	restore := outage(t, proxy)
	enqueueAll(t, eb, events[200:400])
	waitFor(t, 30*time.Second, "a batch spooled", func() bool {
		return testutil.ToFloat64(metrics.EventsSpooled.WithLabelValues(TargetEvents)) > spooledBefore
	})
	restore()
	enqueueAll(t, eb, events[400:])
	eb.Stop()
	waitFor(t, 90*time.Second, "every row in pulse.events", func() bool { return len(eventsFinalIDs(t, env, site)) == len(events) })
	waitFor(t, 30*time.Second, "the spool empty", func() bool {
		var n int
		_ = c.DB().QueryRow(`SELECT count(*) FROM ingest_spool WHERE target = $1`, TargetEvents).Scan(&n)
		return n == 0
	})
	lane.Stop()

	if got := eventsFinalIDs(t, env, site); !equalStrings(got, idsOf(events)) {
		t.Fatalf("pulse.events FINAL holds %d rows for %d events after the outage", len(got), len(events))
	}
	if n := chCount(t, env, `SELECT max(v) FROM (SELECT uniqExact(_version) AS v FROM pulse.events WHERE site_id = toUUID(?) GROUP BY id)`, site); n != 1 {
		t.Fatalf("an id carries %d versions after spool and replay; want 1", n)
	}
	if n := pgEventRows(t, c, site); n != 0 {
		t.Fatalf("Postgres events holds %d rows of the site; want 0", n)
	}
	if n := uncoveredRows(t, env, site); n != 0 {
		t.Fatalf("%d replayed rows have no dirty marker at or above their version", n)
	}
	if cutLosses() != beforeLoss {
		t.Fatal("a loss counter moved through the outage")
	}
}

// engagementPipeline is the engagement half of one pod under the cut: the engagement buffer applying
// with ingestch.EngagementApplier (no Postgres UPDATE of `events`) and the engagement lane writing
// pulse.event_engagement with markers after the rows.
func engagementPipeline(t *testing.T, c *database.Client, w *Writer, cache *EventKeyCache) (*engagementbuffer.Buffer, *Lane) {
	t.Helper()
	lane := NewLane(TargetEngagement, w, NewPGSpool(c.GetDB, "cut-test"), fastLane(LaneConfig{}))
	lane.Start()
	t.Cleanup(lane.Stop)
	buf := engagementbuffer.New(&EngagementApplier{Cache: cache, Lookup: w, Quarantined: c}, engagementbuffer.Config{FlushInterval: time.Hour})
	if err := buf.SetSink(lane); err != nil {
		t.Fatal(err)
	}
	return buf, lane
}

func fp64(v float64) *float64 { return &v }
func ip0(v int) *int          { return &v }

// TestCutEngagementResolvesKeysAndMerges: beacons for events written under the cut resolve each event's
// STORED key (Postgres' microsecond rounding of the timestamp) from ClickHouse by id, fold by max in
// pulse.event_engagement exactly as Postgres' GREATEST did (a later, smaller beacon loses), join onto
// their event rows on the whole sort key, write their dirty markers after the rows, never touch
// Postgres `events`; an instant-path quarantined id is applied to quarantined_events as before, and an
// unknown id is missing.
//
// Mutations: the key taken from the unrounded timestamp; the engagement markers skipped under the cut;
// the applier falling back to Postgres `events` — each fails here.
func TestCutEngagementResolvesKeysAndMerges(t *testing.T) {
	env := requireCH(t)
	c, site := cutSetup(t, env)
	w := cutWriter(t, env, env.addr)
	if err := w.ApplyTargetSchema(context.Background(), TargetEngagement); err != nil {
		t.Fatalf("engagement schema as the writer identity: %v", err)
	}
	eb, lane := startCutPipeline(t, c, w, LaneConfig{State: w, Pod: "cut-c-" + site[:8]}, nil)
	events := cutEvents(site, 6)
	enqueueAll(t, eb, events)
	eb.Stop()
	waitFor(t, 60*time.Second, "every event in pulse.events", func() bool { return len(eventsFinalIDs(t, env, site)) == len(events) })
	lane.Stop()

	qts := time.Now().UTC().Add(-time.Hour)
	q := &database.Event{ID: v7At(qts), SiteID: site, SessionID: "cut-q", EventName: "pageview", Path: "/q",
		DeviceType: "desktop", Timestamp: qts}
	// * The previous bot filter's pre-storage write, as it left the row (its writer is gone; the table stays until
	// * Cerberus v2's PR 3, and so does the engagement batch's fallback onto it).
	if _, err := c.DB().Exec(`INSERT INTO quarantined_events (id, site_id, session_id, event_name, path, device_type, timestamp,
		detection_reason, detection_method, confidence_score, quarantined_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'test_rule', 'instant', 0.9, now())`,
		q.ID, q.SiteID, q.SessionID, q.EventName, q.Path, q.DeviceType, q.Timestamp); err != nil {
		t.Fatalf("seed a quarantined event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM quarantined_events WHERE site_id = $1`, site) })

	buf, elane := engagementPipeline(t, c, w, nil)
	engInserted := func() float64 {
		return testutil.ToFloat64(metrics.IngestCHRowsInserted.WithLabelValues(TargetEngagement, "live")) +
			testutil.ToFloat64(metrics.IngestCHRowsInserted.WithLabelValues(TargetEngagement, "drain"))
	}
	insertedBefore := engInserted()
	unknown := database.NewEventID()
	beacons := []database.EngagementUpdate{
		{EventID: events[0].ID, Duration: 30, VisibleDuration: fp64(20), ScrollDepth: ip0(50), EngagedDuration: fp64(10)},
		{EventID: events[1].ID, Duration: 5},
		{EventID: q.ID, Duration: 7},
		{EventID: unknown, Duration: 1},
	}
	for _, b := range beacons {
		if !buf.Enqueue(b) {
			t.Fatal("engagement buffer refused a beacon")
		}
	}
	if err := buf.FlushNow(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// A later, SMALLER beacon for events[0] in its own flush: max keeps the earlier values.
	buf.Enqueue(database.EngagementUpdate{EventID: events[0].ID, Duration: 3, ScrollDepth: ip0(10)})
	if err := buf.FlushNow(context.Background()); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	// Four touches acknowledged: events[0], events[1] and the quarantined id from the first flush (a
	// quarantined touch is written too, design §4A.10 decision 3), the late beacon from the second.
	// Counted from the lane, not from physical rows: a background merge folds rows of one key.
	waitFor(t, 60*time.Second, "every engagement touch acknowledged", func() bool { return engInserted()-insertedBefore >= 4 })
	elane.Stop()

	// The join every reader takes (chevents' whole-key join) attaches the measures to their events.
	var joined uint64
	var d0, v0, e0 float64
	var s0 int16
	if err := env.admin.QueryRow(context.Background(), `
		SELECT count(), anyIf(g.duration, e.id = toUUID(?)), anyIf(g.visible_duration, e.id = toUUID(?)),
		       anyIf(g.engaged_duration, e.id = toUUID(?)), anyIf(g.scroll_depth, e.id = toUUID(?))
		FROM (SELECT site_id, timestamp, id FROM pulse.events FINAL WHERE site_id = toUUID(?)) e
		INNER JOIN (SELECT site_id, event_ts, event_id, duration, visible_duration, engaged_duration, scroll_depth
		            FROM pulse.event_engagement FINAL WHERE site_id = toUUID(?)) g
		  ON e.site_id = g.site_id AND e.timestamp = g.event_ts AND e.id = g.event_id`,
		events[0].ID, events[0].ID, events[0].ID, events[0].ID, site, site).Scan(&joined, &d0, &v0, &e0, &s0); err != nil {
		t.Fatal(err)
	}
	if joined != 2 {
		t.Fatalf("%d engagement rows join their event on the whole key; want 2 (a key from the unrounded timestamp attaches nothing)", joined)
	}
	if d0 != 30 || v0 != 20 || e0 != 10 || s0 != 50 {
		t.Fatalf("events[0] measures %v/%v/%v/%v; want 30/20/10/50 (max over both beacons)", d0, v0, e0, s0)
	}
	// Markers: every engaged event's bucket carries a marker above the engagement row's version.
	if n := chCount(t, env, `
		SELECT countIf(m.lsn <= g.v)
		FROM (SELECT toDateTime(toStartOfFifteenMinutes(event_ts)) AS b, _version AS v FROM pulse.event_engagement WHERE site_id = toUUID(?)) g
		LEFT JOIN (SELECT bucket, max(lsn) AS lsn FROM pulse.ds_dirty WHERE site_id = toUUID(?) GROUP BY bucket) m ON g.b = m.bucket`,
		site, site); n != 0 {
		t.Fatalf("%d engagement rows have no dirty marker written after them", n)
	}
	if n := pgEventRows(t, c, site); n != 0 {
		t.Fatalf("Postgres events holds %d rows; want 0", n)
	}
	var qd sql.NullFloat64
	if err := c.DB().QueryRow(`SELECT duration FROM quarantined_events WHERE id = $1`, q.ID).Scan(&qd); err != nil || !qd.Valid || qd.Float64 != 7 {
		t.Fatalf("the quarantined event's duration = %v, %v; want 7 (applied to quarantined_events)", qd, err)
	}
	if n := chCount(t, env, `SELECT count() FROM pulse.event_engagement WHERE event_id = toUUID(?)`, unknown); n != 0 {
		t.Fatalf("an unknown id wrote %d engagement rows", n)
	}
}

// TestCutEventKeyCacheResolvesWithoutClickHouse: a key the eventbuffer's flush cached resolves a beacon
// with no ClickHouse read at all (ClickHouse refusing every lookup), carrying the stored microsecond.
func TestCutEventKeyCacheResolvesWithoutClickHouse(t *testing.T) {
	rdb := newMiniRedis(t)
	cache := NewEventKeyCache(rdb)
	e := &database.Event{ID: database.NewEventID(), SiteID: "11111111-2222-3333-4444-555555555555", Timestamp: time.Unix(1_700_000_000, 123_457_500).UTC()}
	cache.PutEvents(context.Background(), []*database.Event{e})
	a := &EngagementApplier{Cache: cache, Lookup: failingLookup{}, Quarantined: noQuarantine{}}
	applied, _, missing, touched, err := a.ApplyEngagementBatchTouched(context.Background(), []database.EngagementUpdate{{EventID: e.ID, Duration: 4}})
	if err != nil || applied != 1 || len(missing) != 0 || len(touched) != 1 {
		t.Fatalf("applied %d missing %v touched %d err %v; want 1, none, 1, nil", applied, missing, len(touched), err)
	}
	// 123,457.5 µs: Postgres rounds half to even (123,458), a truncation would give 123,457 and the
	// engagement row would join nothing.
	if got, want := touched[0].Timestamp, time.Unix(1_700_000_000, 123_458_000).UTC(); !got.Equal(want) || touched[0].SiteID != e.SiteID {
		t.Fatalf("touch key (%s, %s); want (%s, %s): Postgres' rounding of the timestamp", touched[0].SiteID, got, e.SiteID, want)
	}
	// A miss goes to ClickHouse, whose failure fails the batch (kept and retried by the buffer).
	if _, _, _, _, err := a.ApplyEngagementBatchTouched(context.Background(), []database.EngagementUpdate{{EventID: database.NewEventID(), Duration: 1}}); err == nil {
		t.Fatal("a miss with ClickHouse failing returned no error: the beacon would be dropped as missing")
	}
}

type failingLookup struct{}

func (failingLookup) LookupEventKeys(context.Context, []string) (map[string]EventKey, error) {
	return nil, errors.New("clickhouse down")
}

type noQuarantine struct{}

func (noQuarantine) ApplyQuarantinedEngagementBatchTouched(_ context.Context, b []database.EngagementUpdate) (int, []string, []database.EngagementTouch, error) {
	ids := make([]string, len(b))
	for i, u := range b {
		ids[i] = u.EventID
	}
	return 0, ids, nil, nil
}

// --- the dashboard on the same events, before and after the cut -------------------------------------

// cdcCopy writes site's Postgres rows into pulse.events the way pulse-cdc does (every column's text
// form through the registry's Parse, flushed by the CDC Writer, a WAL-LSN-sized version): the world
// before the cut.
func cdcCopy(t *testing.T, env chEnv, c *database.Client, site string) {
	t.Helper()
	ctx := context.Background()
	ch, err := cdc.ConnectClickHouse(ctx, &cdc.Config{ClickHouseAddr: env.addr,
		ClickHouseUser: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), ClickHousePassword: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD"),
		ClickHouseDatabase: "pulse"})
	if err != nil {
		t.Fatalf("connect the CDC writer: %v", err)
	}
	defer ch.Close()
	textCols := make([]string, len(cdc.Columns))
	for i, col := range cdc.Columns {
		textCols[i] = col.Name + "::text"
		if col.Name == "excluded" || col.Name == "is_datacenter" {
			textCols[i] = fmt.Sprintf("CASE WHEN %[1]s THEN 't' WHEN NOT %[1]s THEN 'f' END", col.Name)
		}
	}
	rows, err := c.DB().Query(`SELECT `+strings.Join(textCols, ", ")+` FROM events WHERE site_id = $1`, site)
	if err != nil {
		t.Fatal(err)
	}
	var out []cdc.Row
	for rows.Next() {
		texts := make([]sql.NullString, len(cdc.Columns))
		dest := make([]any, len(texts))
		for i := range texts {
			dest[i] = &texts[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		vals := make([]any, len(texts))
		for i, col := range cdc.Columns {
			if !texts[i].Valid {
				continue
			}
			v, err := col.Parse(texts[i].String)
			if err != nil {
				t.Fatalf("CDC parse of %s %q: %v", col.Name, texts[i].String, err)
			}
			vals[i] = v
		}
		out = append(out, cdc.Row{Values: vals, Version: 1_500_000_000_000, Op: "insert"})
	}
	rows.Close()
	if err := cdc.NewWriter(ch).Flush(ctx, out); err != nil {
		t.Fatalf("CDC flush: %v", err)
	}
}

// eqFixture is a small, varied day of traffic for site: several sessions, entries and exits, a custom
// event, referrers, countries, UTM tags, and engagement on most pageviews.
func eqFixture(site string, day time.Time) ([]*database.Event, []database.EngagementUpdate) {
	str := func(s string) *string { return &s }
	var evs []*database.Event
	var eng []database.EngagementUpdate
	countries := []string{"BE", "NL", "DE", "US"}
	refs := []string{"Google", "Twitter", ""}
	for s := 0; s < 12; s++ {
		session := fmt.Sprintf("eq-s%02d", s)
		at := day.Add(time.Duration(s)*37*time.Minute + 13*time.Second)
		for p := 0; p < 1+s%4; p++ {
			pts := at.Add(time.Duration(p)*time.Minute + 123_456_789)
			e := &database.Event{ID: v7At(pts), SiteID: site, SessionID: session, EventName: "pageview",
				Path: fmt.Sprintf("/page/%d", (s+p)%5), DeviceType: []string{"desktop", "mobile"}[s%2],
				Country: str(countries[s%len(countries)]), Browser: str("Chrome"), OS: str("macOS"),
				Timestamp: pts, CreatedAt: at}
			if r := refs[s%len(refs)]; r != "" && p == 0 {
				e.Referrer = str(r)
			}
			if s%5 == 0 {
				e.UTMSource, e.UTMCampaign = str("news"), str("oct")
			}
			evs = append(evs, e)
			if (s+p)%3 != 0 {
				eng = append(eng, database.EngagementUpdate{EventID: e.ID, Duration: float64(10 + s + p),
					VisibleDuration: fp64(float64(5 + p)), ScrollDepth: ip0(10 * (p + 1)), EngagedDuration: fp64(float64(3 + s%4))})
			}
		}
		if s%3 == 0 {
			evs = append(evs, &database.Event{ID: v7At(at.Add(30 * time.Second)), SiteID: site, SessionID: session, EventName: "signup",
				Path: "/page/0", DeviceType: "desktop", Timestamp: at.Add(30 * time.Second), CreatedAt: at})
		}
	}
	return evs, eng
}

func cloneFor(site string, src []*database.Event, eng []database.EngagementUpdate) ([]*database.Event, []database.EngagementUpdate) {
	idMap := map[string]string{}
	out := make([]*database.Event, len(src))
	for i, e := range src {
		cp := *e
		cp.SiteID = site
		cp.ID = v7At(e.Timestamp)
		idMap[e.ID] = cp.ID
		out[i] = &cp
	}
	outEng := make([]database.EngagementUpdate, len(eng))
	for i, u := range eng {
		u.EventID = idMap[u.EventID]
		outEng[i] = u
	}
	return out, outEng
}

// TestCutDashboardReadsTheSameBeforeAndAfterTheCut: the same traffic, written once the way production
// writes it before the cut (Postgres, the engagement UPDATE, pulse-cdc's copy into pulse.events) and
// once under the cut (the events lane, beacons through the key-resolving applier into
// pulse.event_engagement, nothing in Postgres), gives a byte-identical dashboard from the raw build as
// the dashboard identity in join mode — every card, every row.
func TestCutDashboardReadsTheSameBeforeAndAfterTheCut(t *testing.T) {
	env := requireCH(t)
	c, before := cutSetup(t, env)
	after := cutSiteOn(t, env, c)
	ctx := context.Background()
	w := cutWriter(t, env, env.addr)
	if err := w.ApplyTargetSchema(ctx, TargetEngagement); err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Add(-26 * time.Hour).Truncate(24 * time.Hour)
	if day.Month() != time.Now().UTC().Month() {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition(-1)`); err != nil {
			t.Fatal(err)
		}
	}
	evsBefore, engBefore := eqFixture(before, day)
	evsAfter, engAfter := cloneFor(after, evsBefore, engBefore)

	// Before the cut: Postgres, its engagement UPDATE, CDC's copy.
	for _, e := range evsBefore {
		if err := c.CreateEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, missing, err := c.ApplyEngagementBatch(ctx, engBefore); err != nil || len(missing) != 0 {
		t.Fatalf("Postgres engagement: missing %v, %v", missing, err)
	}
	cdcCopy(t, env, c, before)

	// After the cut.
	eb, lane := startCutPipeline(t, c, w, LaneConfig{State: w, Pod: "cut-eq-" + after[:8]}, nil)
	enqueueAll(t, eb, evsAfter)
	eb.Stop()
	waitFor(t, 60*time.Second, "the cut's rows", func() bool { return len(eventsFinalIDs(t, env, after)) == len(evsAfter) })
	buf, elane := engagementPipeline(t, c, w, nil)
	for _, u := range engAfter {
		buf.Enqueue(u)
	}
	if err := buf.FlushNow(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, "the cut's engagement", func() bool {
		return chCount(t, env, `SELECT count() FROM pulse.event_engagement FINAL WHERE site_id = toUUID(?)`, after) == uint64(len(engAfter))
	})
	elane.Stop()
	if n := pgEventRows(t, c, after); n != 0 {
		t.Fatalf("the cut wrote %d rows into Postgres events", n)
	}

	prev := chevents.Current()
	chevents.SetCurrent(chevents.Join)
	t.Cleanup(func() { chevents.SetCurrent(prev) })
	dash := dashboardClient(t, env, chdash.Config{})
	read := func(site string) string {
		in := database.TodaySinglePassInput{SiteID: site, StartDate: day, EndDate: day.Add(24*time.Hour - time.Microsecond),
			Timezone: "UTC", Loc: time.UTC, SeriesEnd: day.Add(24*time.Hour - time.Microsecond), Interval: "hour",
			Limit: 10, CountryLimit: 250, GoalsLimit: 100}
		d, err := dash.GetDashboardCH(ctx, in, day.Add(24*time.Hour), 10*time.Second)
		if err != nil {
			t.Fatalf("GetDashboardCH(%s): %v", site, err)
		}
		js, _ := json.MarshalIndent(d, "", " ")
		return string(js)
	}
	a, b := read(before), read(after)
	lane.Stop()
	if a != b {
		t.Fatalf("the dashboard differs before and after the cut on the same traffic:\nbefore:\n%s\nafter:\n%s", a, b)
	}
	if !strings.Contains(a, "/page/") {
		t.Fatalf("the dashboard read nothing:\n%s", a)
	}
}

// cutSiteOn seeds a second site on c, removed with the first's cleanup pattern.
func cutSiteOn(t *testing.T, env chEnv, c *database.Client) string {
	t.Helper()
	site := seedSecondSite(t, c)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, table := range []string{"pulse.events", "pulse.ds_dirty", "pulse.event_engagement"} {
			_ = env.admin.Exec(ctx, `ALTER TABLE `+table+` DELETE WHERE site_id = toUUID(?) SETTINGS mutations_sync = 2`, site)
		}
	})
	return site
}

func seedSecondSite(t *testing.T, c *database.Client) string {
	t.Helper()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site) })
	return site
}

func newMiniRedis(t *testing.T) *redis.Client {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// v7At is a UUIDv7 minted at ts, as the ingest handler mints an event's id at the instant it takes the
// event's timestamp (the lookup by id reads inside the id's own instant ± EventKeyMintSlack).
func v7At(ts time.Time) string {
	u := uuid.Must(uuid.NewV7())
	ms := uint64(ts.UnixMilli())
	for i := 0; i < 6; i++ {
		u[i] = byte(ms >> (40 - 8*i))
	}
	return u.String()
}
