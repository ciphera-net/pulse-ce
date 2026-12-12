package ingestch

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
)

// Step 3's DB-backed tests (design §4A.3, §4A.9): dirty markers before rows, the freshness row and how
// readers read it, the accepted counter in Postgres and the drift check. ClickHouse is written as the
// writer identity (production profile and grants, .woodpecker/cdc-test.yml) and read as the dashboard
// identity (pulse_dashboard, CLICKHOUSE_USERNAME/_PASSWORD, the same step's env) — the identities
// production uses for each. Named in cdc-test.yml's ingestch -run selector.

// dashboardClient is chdash as cmd/server opens it: the read-only dashboard identity, and no
// PreCutWatermark (the ingest writer's watermark, chdash's only production freshness signal).
func dashboardClient(t *testing.T, env chEnv, cfg chdash.Config) *chdash.Client {
	t.Helper()
	user, pass := os.Getenv("CLICKHOUSE_USERNAME"), os.Getenv("CLICKHOUSE_PASSWORD")
	if user == "" {
		t.Skip("CLICKHOUSE_USERNAME (the dashboard identity) not set; skipping")
	}
	cfg.Addr, cfg.Database, cfg.Username, cfg.Password = []string{env.addr}, "pulse", user, pass
	cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.DialTimeout = 2, 2, 10*time.Second
	c, err := chdash.NewClient(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open the dashboard client: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func chCount(t *testing.T, env chEnv, query string, args ...any) uint64 {
	t.Helper()
	var n uint64
	if err := env.admin.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// addAccepted adds counts as a one-flush writer of its own.
func addAccepted(t *testing.T, store *PGAcceptedStore, counts ...AcceptedCount) {
	t.Helper()
	applied, err := store.AddAccepted(context.Background(), AcceptedFlush{Writer: uuid.NewString(), Seq: 1, Counts: counts})
	if err != nil || !applied {
		t.Fatalf("add accepted %+v: applied %v, %v", counts, applied, err)
	}
}

func retireRow(t *testing.T, w *Writer, target, pod string) {
	t.Helper()
	now := time.Now()
	if err := w.WriteState(context.Background(), State{Target: target, Pod: pod, AckedThrough: now, Live: false, UpdatedAt: now}); err != nil {
		t.Errorf("retire %s/%s: %v", target, pod, err)
	}
}

// TestIngestDirtyMarkersAreWrittenBeforeTheRows: with the marker table refusing the insert, the
// writer writes NO row (the batch fails and would be spooled); with it back, the same batch lands with
// one marker per (site, 15-minute bucket) carrying the batch's version.
//
// Mutation: write the rows before the markers in Writer.insert and the first half fails (the rows
// land, then the markers fail: data in ClickHouse with no marker covering it).
func TestIngestDirtyMarkersAreWrittenBeforeTheRows(t *testing.T) {
	env := requireCH(t)
	_, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	ctx := context.Background()
	if err := w.ApplySchema(ctx); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	// Swap in a table of the same name the marker INSERT cannot write (no such columns).
	for _, q := range []string{
		`DROP TABLE IF EXISTS ds_dirty_shadow_kept`,
		`RENAME TABLE ds_dirty_shadow TO ds_dirty_shadow_kept`,
		`CREATE TABLE ds_dirty_shadow (x UInt8) ENGINE = MergeTree ORDER BY x`,
	} {
		if err := env.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		for _, q := range []string{`DROP TABLE IF EXISTS ds_dirty_shadow`, `RENAME TABLE ds_dirty_shadow_kept TO ds_dirty_shadow`} {
			if err := env.admin.Exec(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	t.Cleanup(restore)

	now := time.Now().UTC()
	events := newEvents(site, 6)
	for i, e := range events[3:] {
		e.Timestamp = now.Add(-time.Duration(20+i) * time.Minute) // another bucket or two
		e.CreatedAt = e.Timestamp
	}
	b := NewBatch(rowsOf(events), now)
	if err := w.Insert(ctx, TargetShadow, b); err == nil {
		t.Fatal("the insert succeeded although its dirty markers could not be written")
	}
	if rows, _ := chPhysical(t, env, site); rows != 0 {
		t.Fatalf("%d rows reached events_shadow although their markers were refused: markers must come first", rows)
	}

	restore()
	if err := w.Insert(ctx, TargetShadow, b); err != nil {
		t.Fatalf("insert with the marker table back: %v", err)
	}
	if got := len(chFinalIDs(t, env, site)); got != len(events) {
		t.Fatalf("events_shadow holds %d rows, want %d", got, len(events))
	}
	wantBuckets := map[int64]bool{}
	for _, r := range b.Rows {
		wantBuckets[r.Timestamp().Truncate(dirtyBucketWidth).Unix()] = true
	}
	rows, err := env.admin.Query(ctx, `SELECT toUnixTimestamp(bucket), max(lsn) FROM ds_dirty_shadow WHERE site_id = ? GROUP BY bucket`, site)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := 0
	for rows.Next() {
		var bucket uint32
		var lsn uint64
		if err := rows.Scan(&bucket, &lsn); err != nil {
			t.Fatal(err)
		}
		if !wantBuckets[int64(bucket)] || lsn != b.Version {
			t.Fatalf("marker (%d, lsn %d); want one of the batch's buckets at lsn %d", bucket, lsn, b.Version)
		}
		got++
	}
	if got != len(wantBuckets) {
		t.Fatalf("%d markers for %d buckets", got, len(wantBuckets))
	}
}

// TestIngestShadowSignalsNeverReachTheReaders: the shadow pipeline (real eventbuffer → Postgres →
// lane with its freshness row) covers every shadow row with a marker whose lsn is at least the row's
// version, and writes its freshness row under events_shadow — while pulse.ds_dirty (the day-state
// builder's signal) gets nothing and no freshness row exists for 'events' (the one readers would wait
// on after the cut). The shadow's own watermark, read as the dashboard identity, reaches every row
// written, and the retired row drops the pod at once.
//
// Mutations: point the shadow's markers at ds_dirty, or write the freshness row under 'events', and
// this fails.
func TestIngestShadowSignalsNeverReachTheReaders(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	ctx := context.Background()
	if err := w.ApplySchema(ctx); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	if err := w.ApplyStateSchema(ctx); err != nil {
		t.Fatalf("ApplyStateSchema as the writer identity: %v", err)
	}
	dash := dashboardClient(t, env, chdash.Config{})
	pod := "test-signals-" + uuid.NewString()[:8]
	lane := NewLane(TargetShadow, w, NewPGSpool(c.GetDB, pod), fastLane(LaneConfig{State: w, Pod: pod}))
	lane.Start()
	t.Cleanup(lane.Stop)
	eb := eventbuffer.New(c, nil)
	eb.SetShadow(lane)
	eb.Start()

	now := time.Now().UTC()
	events := newEvents(site, 90)
	for i, e := range events {
		e.Timestamp = now.Add(-time.Duration(i%3) * 16 * time.Minute) // three buckets
		e.CreatedAt = e.Timestamp
	}
	enqueueAll(t, eb, events)
	eb.Stop()
	waitFor(t, 60*time.Second, "every row in events_shadow", func() bool { return len(chFinalIDs(t, env, site)) == len(events) })

	if n := chCount(t, env, `SELECT count() FROM (
		SELECT e._version AS v, m.lsn AS lsn
		  FROM (SELECT site_id, toStartOfFifteenMinutes(timestamp) AS bucket, _version FROM events_shadow FINAL WHERE site_id = ?) e
		  LEFT JOIN (SELECT site_id, bucket, max(lsn) AS lsn FROM ds_dirty_shadow WHERE site_id = ? GROUP BY site_id, bucket) m
		    ON e.site_id = m.site_id AND e.bucket = m.bucket) WHERE lsn < v`, site, site); n != 0 {
		t.Fatalf("%d shadow rows have no marker at or above their version", n)
	}
	if n := chCount(t, env, `SELECT count() FROM ds_dirty WHERE site_id = ?`, site); n != 0 {
		t.Fatalf("the shadow wrote %d markers into pulse.ds_dirty, the day-state builder's signal", n)
	}
	if n := chCount(t, env, `SELECT count() FROM ingest_state WHERE pod = ? AND target != ?`, pod, TargetShadow); n != 0 {
		t.Fatalf("the shadow wrote %d freshness rows under a target other than %s", n, TargetShadow)
	}
	var maxVersion uint64
	if err := env.admin.QueryRow(ctx, `SELECT max(_version) FROM events_shadow WHERE site_id = ?`, site).Scan(&maxVersion); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "the shadow's watermark past every written row", func() bool {
		wm, err := dash.IngestWatermarkFor(ctx, TargetShadow)
		return err == nil && wm.UnixNano() >= int64(maxVersion)
	})

	lane.Stop()
	if wm, err := dash.IngestWatermarkFor(ctx, TargetShadow); err != nil || !wm.IsZero() {
		t.Fatalf("after the only lane stopped the shadow's watermark is %v (err %v); want none: no live pod", wm, err)
	}
}

// TestIngestWatermarkCountsOnlyLiveFreshPods: readers take min(acked_through) over each pod's NEWEST
// row, counting only pods that are live and fresher than 30 s; with none, the watermark is the zero
// time (stale against any snapshot). The rows are written as the writer identity, read as the
// dashboard identity.
//
// Mutations: drop the freshness condition (the stale pod's hour-old value wins), drop the live
// condition (the retired pod's two-hour-old value wins), or take min over every row instead of each
// pod's newest (pod D's superseded row wins): this fails each way.
func TestIngestWatermarkCountsOnlyLiveFreshPods(t *testing.T) {
	env := requireCH(t)
	w := openWriter(t, env, env.addr)
	ctx := context.Background()
	if err := w.ApplyStateSchema(ctx); err != nil {
		t.Fatalf("ApplyStateSchema: %v", err)
	}
	dash := dashboardClient(t, env, chdash.Config{})
	target := "test-wm-" + uuid.NewString()[:8]
	if wm, err := dash.IngestWatermarkFor(ctx, target); err != nil || !wm.IsZero() {
		t.Fatalf("no rows: %v, %v; want the zero time", wm, err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	write := func(pod string, acked, updated time.Time, live bool) {
		t.Helper()
		if err := w.WriteState(ctx, State{Target: target, Pod: pod, AckedThrough: acked, Live: live, UpdatedAt: updated}); err != nil {
			t.Fatalf("WriteState %s: %v", pod, err)
		}
	}
	write("a", now.Add(-10*time.Second), now, true)                 // live, fresh: counts
	write("b", now.Add(-time.Hour), now.Add(-time.Minute), true)    // live, stale: a dead pod
	write("c", now.Add(-time.Hour), now.Add(-6*time.Second), true)  // retired below
	write("c", now.Add(-2*time.Hour), now.Add(-time.Second), false) // its newest row: retired
	write("d", now.Add(-50*time.Minute), now.Add(-20*time.Second), true)
	write("d", now.Add(-3*time.Second), now, true) // d's newest row
	wm, err := dash.IngestWatermarkFor(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-10 * time.Second); !wm.Equal(want) {
		t.Fatalf("watermark %v, want pod a's %v (b stale, c retired, d's newest row later)", wm, want)
	}
	write("a", now, now.Add(time.Millisecond), false)
	write("d", now, now.Add(time.Millisecond), false)
	if wm, err := dash.IngestWatermarkFor(ctx, target); err != nil || !wm.IsZero() {
		t.Fatalf("every pod retired or stale: %v, %v; want the zero time", wm, err)
	}
}

// TestReadersWaitOnTheIngestWatermark (Phase 4 step 8): a dashboard client opened as cmd/server opens
// it (no PreCutWatermark) waits on the ingest writer's freshness rows for 'events' and on nothing else:
// with the only live pod acknowledged behind the snapshot its wait is stale although a pre-cut stamp
// says everything is applied, and once the pod passes the snapshot it is through. A client given the
// pre-cut fixture reader reads the stamp instead, whatever the ingest rows say.
//
// Mutation: make the default read any other watermark (pulse.cdc_state, as before pulse-cdc's
// retirement) and the first wait returns nil instead of ErrWatermarkStale.
func TestReadersWaitOnTheIngestWatermark(t *testing.T) {
	env := requireCH(t)
	w := openWriter(t, env, env.addr)
	ctx := context.Background()
	if err := w.ApplyStateSchema(ctx); err != nil {
		t.Fatalf("ApplyStateSchema: %v", err)
	}
	stamps := clickhouse.OpenDB(&clickhouse.Options{Addr: []string{env.addr}, Auth: clickhouse.Auth{Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")}})
	t.Cleanup(func() { _ = stamps.Close() })
	snapshot := time.Now().UTC()
	pod := "test-readers-" + uuid.NewString()[:8]
	ingestAt := func(acked time.Time) {
		t.Helper()
		if err := w.WriteState(ctx, State{Target: chdash.IngestWatermarkTarget, Pod: pod, AckedThrough: acked, Live: true, UpdatedAt: time.Now()}); err != nil {
			t.Fatalf("WriteState: %v", err)
		}
	}
	t.Cleanup(func() { retireRow(t, w, chdash.IngestWatermarkTarget, pod) })
	// Leave the pre-cut stamp where the other suites expect it: an hour ahead.
	t.Cleanup(func() { _ = precut.StampAhead(context.Background(), stamps, 0) })

	if err := precut.StampAt(ctx, stamps, 0, snapshot.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ingestAt(snapshot.Add(-time.Hour))
	def := dashboardClient(t, env, chdash.Config{})
	if err := def.WaitForWatermark(ctx, snapshot, 300*time.Millisecond); !errors.Is(err, chdash.ErrWatermarkStale) {
		t.Fatalf("the default client's wait with the ingest watermark behind: %v; want ErrWatermarkStale (it must wait on pulse.ingest_state alone)", err)
	}
	ingestAt(snapshot.Add(time.Hour))
	if err := def.WaitForWatermark(ctx, snapshot, 2*time.Second); err != nil {
		t.Fatalf("the default client's wait with the ingest watermark past the snapshot: %v; want nil", err)
	}

	if err := precut.StampAt(ctx, stamps, 0, snapshot.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	preCut := dashboardClient(t, env, chdash.Config{PreCutWatermark: precut.Watermark})
	if err := preCut.WaitForWatermark(ctx, snapshot, 300*time.Millisecond); !errors.Is(err, chdash.ErrWatermarkStale) {
		t.Fatalf("a pre-cut fixture client's wait with its stamp behind: %v; want ErrWatermarkStale (it reads the stamp, not the ingest rows)", err)
	}
}

// TestIngestAcceptedCountsAddAcrossPods: two pods' counters add into the same rows — sequentially and
// while flushing concurrently on overlapping keys — so the table holds every accepted event.
//
// Mutation: make the upsert set (accepted = EXCLUDED.accepted) instead of add and this fails.
func TestIngestAcceptedCountsAddAcrossPods(t *testing.T) {
	c := dbtesting.OpenDB(t)
	sites := []string{dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID, dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID}
	store := NewPGAcceptedStore(c.GetDB)
	podA, podB := NewAcceptedCounter(store, time.Hour), NewAcceptedCounter(store, time.Hour)
	day := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	accept := func(ctr *AcceptedCounter, site string, n int, ts time.Time) {
		for i := 0; i < n; i++ {
			ctr.Accepted(&database.Event{ID: uuid.NewString(), SiteID: site, Timestamp: ts})
		}
	}
	read := func(site string, d time.Time) int64 {
		t.Helper()
		var n int64
		err := c.DB().QueryRow(`SELECT COALESCE((SELECT accepted FROM ingest_accepted_daily WHERE site_id = $1 AND day = $2::date), 0)`,
			site, d.Format("2006-01-02")).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	accept(podA, sites[0], 3, day)
	accept(podB, sites[0], 2, day)
	podA.Flush()
	podB.Flush()
	accept(podA, sites[0], 4, day)
	podA.Flush()
	if got := read(sites[0], day); got != 9 {
		t.Fatalf("accepted = %d after 3 + 2 + 4 from two pods; want 9", got)
	}

	// Concurrent flushes over overlapping keys in different orders: no deadlock, nothing lost.
	var wg sync.WaitGroup
	for _, ctr := range []*AcceptedCounter{podA, podB} {
		wg.Add(1)
		go func(ctr *AcceptedCounter) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				for d := 0; d < 3; d++ {
					accept(ctr, sites[(i+d)%2], 1, day.AddDate(0, 0, d))
				}
				ctr.Flush()
			}
		}(ctr)
	}
	wg.Wait()
	total := int64(0)
	for _, s := range sites {
		for d := 0; d < 3; d++ {
			total += read(s, day.AddDate(0, 0, d))
		}
	}
	if total != 9+2*20*3 {
		t.Fatalf("total accepted %d, want %d", total, 9+2*20*3)
	}
}

// TestIngestDriftCheckComparesEveryStoredRow: a closed day where the shadow holds every accepted event
// — two of them excluded by a page rule and two convicted, one row replayed — reports nothing
// missing; three accepted events that never arrived are reported against their site; a day still
// spooled, still settling, before INGEST_DRIFT_SINCE, or of a deleted site, is not compared. The rows
// are counted as the dashboard identity, through chdash.
//
// Mutations: count only non-excluded or only unconvicted rows (missing 4 / 2), or count without
// FINAL (stored 11): this fails each way.
func TestIngestDriftCheckComparesEveryStoredRow(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	ctx := context.Background()
	if err := w.ApplySchema(ctx); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	dash := dashboardClient(t, env, chdash.Config{})
	store := NewPGAcceptedStore(c.GetDB)
	// A day of its own (2001–2024), so no other test's rows or counts share it.
	day := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rand.Intn(8000))
	end := day.AddDate(0, 0, 1)

	insert := func(id string, excluded bool, verdict *string, version uint64) {
		t.Helper()
		if err := env.admin.Exec(ctx, `INSERT INTO events_shadow (id, site_id, session_id, event_name, path, device_type,
			timestamp, properties, excluded, cerberus_verdict_id, _version, _deleted)
			VALUES (?, ?, ?, 'pageview', '/', 'desktop', ?, '{}', ?, ?, ?, 0)`,
			id, site, uuid.NewString(), day.Add(10*time.Hour), excluded, verdict, version); err != nil {
			t.Fatalf("insert shadow row: %v", err)
		}
	}
	verdict := uuid.NewString()
	ids := make([]string, 10)
	for i := range ids {
		ids[i] = uuid.NewString()
		var convicted *string
		if i == 8 || i == 9 {
			convicted = &verdict
		}
		insert(ids[i], i == 6 || i == 7, convicted, 100)
	}
	insert(ids[0], false, nil, 100) // a replay: same key, same version
	addAccepted(t, store, AcceptedCount{SiteID: site, Day: day, N: 10})
	// A deleted site's accepted events are not compared.
	gone := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	addAccepted(t, store, AcceptedCount{SiteID: gone, Day: day, N: 5})
	if _, err := c.DB().Exec(`DELETE FROM sites WHERE id = $1`, gone); err != nil {
		t.Fatalf("delete site: %v", err)
	}

	check := func(since time.Time, now time.Time) DriftDay {
		t.Helper()
		d := NewDriftChecker(c.GetDB, dash, DriftConfig{Target: TargetShadow, Since: since, Window: 1})
		d.now = func() time.Time { return now }
		res, err := d.Check(ctx)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		for _, dd := range res.Days {
			if dd.Day.Equal(day) {
				return dd
			}
		}
		return DriftDay{Skipped: "absent"}
	}
	settled := end.Add(2 * time.Hour)

	dd := check(day, settled)
	if dd.Skipped != "" || dd.Accepted != 10 || dd.Stored != 10 || dd.Missing != 0 || dd.Excess != 0 {
		t.Fatalf("every accepted event stored (2 excluded, 2 convicted, 1 replayed): got %+v; want accepted 10, stored 10, nothing missing", dd)
	}

	addAccepted(t, store, AcceptedCount{SiteID: site, Day: day, N: 3})
	dd = check(day, settled)
	if dd.Missing != 3 || len(dd.Short) != 1 || dd.Short[0].SiteID != site || dd.Short[0].Accepted != 13 || dd.Short[0].Stored != 10 {
		t.Fatalf("three accepted events never stored: got %+v; want 3 missing on site %s (13 vs 10)", dd, site)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM ingest_drift_days WHERE target = $1 AND day = $2::date`, TargetShadow, day.Format("2006-01-02"))
	})
	var recorded int64
	if err := c.DB().QueryRow(`SELECT missing FROM ingest_drift_days WHERE target = $1 AND day = $2::date`,
		TargetShadow, day.Format("2006-01-02")).Scan(&recorded); err != nil || recorded != 3 {
		t.Fatalf("ingest_drift_days records missing %d (%v) for the short day; want 3", recorded, err)
	}

	if dd := check(day, end.Add(30*time.Minute)); dd.Skipped != "settling" {
		t.Fatalf("a day that ended 30 minutes ago was %+v; want skipped as settling", dd)
	}
	if dd := check(end, settled); dd.Skipped != "absent" {
		t.Fatalf("a day before INGEST_DRIFT_SINCE was %+v; want it left out", dd)
	}
	sp := NewPGSpool(c.GetDB, "drift-test")
	b := NewBatch(rowsOf(newEvents(site, 1)), day.Add(23*time.Hour))
	b.Rows[0].TimestampMicros, b.Rows[0].CreatedAtMicros = day.Add(23*time.Hour).UnixMicro(), nil
	if err := sp.Put(ctx, TargetShadow, b); err != nil {
		t.Fatal(err)
	}
	if dd := check(day, settled); dd.Skipped != DriftSpooled || !dd.Carried || dd.Missing != 3 {
		t.Fatalf("a day with a batch still spooled was %+v; want skipped as spooled, its recorded 3 missing still reported", dd)
	}
	clearSpool(t, c)
}

// TestIngestAcceptedFlushIsAppliedOnce (review finding, 11-10): a flush is added once per (writer,
// seq) — the same flush sent again (the counter's retry after a lost answer, or database/sql re-sending
// the statement) adds nothing, also when both copies race; an older number adds nothing; another
// writer's flush adds; writers idle past the retention are pruned. An additive upsert alone counted a
// retried flush twice, which the drift check reads as a loss.
//
// Mutation: drop `WHERE w.last_seq < EXCLUDED.last_seq` from AddAccepted and this fails (10 after
// the same 5 sent twice).
func TestIngestAcceptedFlushIsAppliedOnce(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	store := NewPGAcceptedStore(c.GetDB)
	ctx := context.Background()
	day := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rand.Intn(8000))
	read := func() int64 {
		t.Helper()
		var n int64
		if err := c.DB().QueryRow(`SELECT COALESCE((SELECT accepted FROM ingest_accepted_daily WHERE site_id = $1 AND day = $2::date), 0)`,
			site, day.Format("2006-01-02")).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	add := func(f AcceptedFlush, wantApplied bool, wantTotal int64) {
		t.Helper()
		applied, err := store.AddAccepted(ctx, f)
		if err != nil {
			t.Fatalf("AddAccepted(seq %d): %v", f.Seq, err)
		}
		if applied != wantApplied || read() != wantTotal {
			t.Fatalf("AddAccepted(writer %s, seq %d, %+v): applied %v, total %d; want applied %v, total %d",
				f.Writer[:8], f.Seq, f.Counts, applied, read(), wantApplied, wantTotal)
		}
	}
	w1, w2 := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM ingest_accepted_writers WHERE writer IN ($1, $2)`, w1, w2) })
	counts := func(n int64) []AcceptedCount { return []AcceptedCount{{SiteID: site, Day: day, N: n}} }

	add(AcceptedFlush{Writer: w1, Seq: 1, Counts: counts(5)}, true, 5)
	add(AcceptedFlush{Writer: w1, Seq: 1, Counts: counts(5)}, false, 5) // the same flush again
	add(AcceptedFlush{Writer: w1, Seq: 2, Counts: counts(3)}, true, 8)
	add(AcceptedFlush{Writer: w1, Seq: 1, Counts: counts(100)}, false, 8) // an older number
	add(AcceptedFlush{Writer: w2, Seq: 1, Counts: counts(2)}, true, 10)   // another writer

	// Two copies of one flush at once (a statement re-sent while the first is still running): one adds.
	var wg sync.WaitGroup
	results := make([]bool, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			applied, err := store.AddAccepted(ctx, AcceptedFlush{Writer: w2, Seq: 2, Counts: counts(4)})
			if err != nil {
				t.Errorf("concurrent AddAccepted: %v", err)
			}
			results[i] = applied
		}(i)
	}
	wg.Wait()
	if results[0] == results[1] || read() != 14 {
		t.Fatalf("two concurrent copies of one flush: applied %v, total %d; want exactly one applied, 14", results, read())
	}

	// A writer idle past the retention is pruned; one that flushed recently is kept.
	if _, err := c.DB().Exec(`UPDATE ingest_accepted_writers SET updated_at = now() - interval '31 days' WHERE writer = $1`, w1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PruneWriters(ctx, AcceptedWriterRetention); err != nil {
		t.Fatalf("PruneWriters: %v", err)
	}
	var left []string
	rows, err := c.DB().Query(`SELECT writer::text FROM ingest_accepted_writers WHERE writer IN ($1, $2)`, w1, w2)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var w string
		if err := rows.Scan(&w); err != nil {
			t.Fatal(err)
		}
		left = append(left, w)
	}
	rows.Close()
	if len(left) != 1 || left[0] != w2 {
		t.Fatalf("writers left after pruning %v; want only the recent one %s", left, w2)
	}
}

// TestIngestDriftStoreScopesTheSpoolToTheDayAndKeepsVerdicts (review finding, 11-10): a spooled batch
// holds back only the days its rows can belong to — between its oldest row and the instant it was
// formed — so one batch ClickHouse keeps refusing no longer stops every later day from being compared;
// a batch formed just after midnight with a row from just before holds back both days. A verdict is
// replaced by a newer comparison only, never by an older one (two pods run the check).
//
// Mutations: drop `AND batch_version >= $3` from Spooled (the day after a stuck batch is held back), or
// the compared_at guard from Record (an older comparison wins): this fails each way.
func TestIngestDriftStoreScopesTheSpoolToTheDayAndKeepsVerdicts(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	target := "drift-store-" + uuid.NewString()[:8]
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM ingest_spool WHERE target = $1`, target)
		_, _ = c.DB().Exec(`DELETE FROM ingest_drift_days WHERE target = $1`, target)
	})
	store := pgDriftStore{pool: c.GetDB}
	sp := NewPGSpool(c.GetDB, "drift-store-test")
	x := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rand.Intn(8000))
	put := func(rowsAt, formedAt time.Time) {
		t.Helper()
		b := NewBatch(rowsOf(newEvents(uuid.NewString(), 2)), formedAt)
		for i := range b.Rows {
			b.Rows[i].TimestampMicros, b.Rows[i].CreatedAtMicros = rowsAt.UnixMicro(), nil
		}
		if err := sp.Put(ctx, target, b); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(day time.Time, want bool, what string) {
		t.Helper()
		got, err := store.Spooled(ctx, target, day, day.AddDate(0, 0, 1))
		if err != nil {
			t.Fatalf("Spooled: %v", err)
		}
		if got != want {
			t.Fatalf("%s: Spooled(%s) = %v; want %v", what, day.Format("2006-01-02"), got, want)
		}
	}

	put(x.Add(10*time.Hour), x.Add(10*time.Hour+time.Second)) // stuck since x 10:00
	expect(x, true, "the stuck batch's own day")
	expect(x.AddDate(0, 0, -1), false, "the day before it")
	expect(x.AddDate(0, 0, 1), false, "the day after it")
	expect(x.AddDate(0, 0, 5), false, "a day long after it")

	midnight := x.AddDate(0, 0, 2)
	put(midnight.Add(-time.Second), midnight.Add(time.Second)) // formed just after midnight, a row from just before
	expect(midnight.AddDate(0, 0, -1), true, "the day of its oldest row")
	expect(midnight, true, "the day it was formed")
	expect(midnight.AddDate(0, 0, 1), false, "the day after it was formed")

	t0 := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)
	record := func(missing uint64, at time.Time) {
		t.Helper()
		if err := store.Record(ctx, target, DriftVerdict{Day: x, Accepted: 10, Stored: 10 - missing, Missing: missing, ComparedAt: at}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	verdict := func() DriftVerdict {
		t.Helper()
		vs, err := store.Verdicts(ctx, target, x, x.AddDate(0, 0, 1))
		if err != nil {
			t.Fatalf("Verdicts: %v", err)
		}
		if len(vs) != 1 {
			t.Fatalf("Verdicts over one day returned %d", len(vs))
		}
		return vs[DayKey(x)]
	}
	record(5, t0)
	record(0, t0.Add(-time.Minute)) // an older comparison (another pod, slower)
	if v := verdict(); v.Missing != 5 || !v.Day.Equal(x) {
		t.Fatalf("after an older comparison the verdict is %+v; want the newer one, missing 5", v)
	}
	record(0, t0.Add(time.Hour))
	if v := verdict(); v.Missing != 0 || v.Stored != 10 {
		t.Fatalf("after a newer comparison the verdict is %+v; want missing 0", v)
	}
	if vs, err := store.Verdicts(ctx, target, x.AddDate(0, 0, 1), x.AddDate(0, 0, 3)); err != nil || len(vs) != 0 {
		t.Fatalf("Verdicts outside the recorded day: %v, %v; want none", vs, err)
	}
}
