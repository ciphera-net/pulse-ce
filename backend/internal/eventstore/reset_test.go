package eventstore_test

import (
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// The ClickHouse statements of a site reset (Phase 4 §4A.13), as the write identity. The order and the
// record around them are internal/sitereset's, tested there against both databases.

// A reset deletes the site's rows UP TO its bound, every version of them, and nothing of another site.
//
// MUTATION CHECKS (11-10-2026): `<` for `<=` keeps the row AT the bound and fails; dropping the
// site_id predicate deletes the other site's row and fails; dropping the count-first shortcut sends
// a second mutation and fails the last step.
func TestDeleteSiteEventsThroughKeepsLaterVersions(t *testing.T) {
	s := writerStore(t)
	ctx := context.Background()
	site, other := newSite(t), newSite(t)
	ts := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	before, at, after, otherRow := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	seed(t, site,
		ev{id: before, ts: ts, path: "/before", excluded: boolp(false), version: 100},
		ev{id: at, ts: ts.Add(time.Second), path: "/at", excluded: boolp(false), version: 200},
		ev{id: after, ts: ts.Add(2 * time.Second), path: "/after", excluded: boolp(false), version: 300})
	// A second, newer version of `before` that is still at or below the bound: every version goes.
	seed(t, site, ev{id: before, ts: ts, path: "/before-v2", excluded: boolp(false), version: 150})
	seed(t, other, ev{id: otherRow, ts: ts, path: "/other", excluded: boolp(false), version: 100})

	n, err := s.DeleteSiteEventsThrough(ctx, site, 200, noLock)
	if err != nil {
		t.Fatalf("DeleteSiteEventsThrough: %v", err)
	}
	if n < 2 {
		t.Errorf("counted %d row versions, want at least 2", n)
	}
	got := finalRows(t, site)
	if _, ok := got[after]; !ok || len(got) != 1 {
		t.Fatalf("site rows after the reset: %v; want only the row above the bound", got)
	}
	if _, ok := finalRows(t, other)[otherRow]; !ok {
		t.Fatal("another site's row was deleted")
	}
	if countVersions(t, site) != 1 {
		t.Errorf("%d row versions of the site still visible, want 1 (every version at or below the bound masked)", countVersions(t, site))
	}

	mut := mutationsOn(t, site)
	if n, err := s.DeleteSiteEventsThrough(ctx, site, 200, noLock); err != nil || n != 0 {
		t.Fatalf("a second reset at the same bound = %d, %v; want 0, nil", n, err)
	}
	if after := mutationsOn(t, site); after != mut {
		t.Errorf("a reset with nothing to delete sent a mutation (%d → %d)", mut, after)
	}
}

// stateFixture is per-day state rows written directly (one row per table per (day, generation)).
type stateFixture struct {
	t     *testing.T
	site  string
	day1  time.Time
	day2  time.Time
	admin func(query string, args ...any)
}

func applyDaystateSchema(t *testing.T) {
	t.Helper()
	db := clickhouse.OpenDB(&clickhouse.Options{
		Addr: []string{chAddr(t)},
		Auth: clickhouse.Auth{Database: "pulse", Username: adminUser(), Password: adminPassword()},
	})
	defer db.Close()
	if err := daystate.ApplySchema(context.Background(), db); err != nil {
		t.Fatalf("apply the per-day state schema: %v", err)
	}
}

func newStateSite(t *testing.T) stateFixture {
	t.Helper()
	conn := adminConn(t)
	ctx := context.Background()
	site := uuid.NewString()
	f := stateFixture{t: t, site: site,
		day1: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), day2: time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC),
		admin: func(q string, args ...any) {
			t.Helper()
			if err := conn.Exec(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}}
	t.Cleanup(func() {
		for _, table := range daystate.PhysicalTables() {
			_ = conn.Exec(ctx, `ALTER TABLE pulse.`+table+` DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", site))
		}
	})
	return f
}

// pointer writes a ds_meta row (settled tier unless settling).
func (f stateFixture) pointer(day time.Time, gen uint64, settling bool) {
	table := "ds_meta"
	if settling {
		table = "ds_meta_settling"
	}
	f.admin(`INSERT INTO pulse.`+table+` (site_id, day, generation, tz) VALUES ({s:UUID}, {d:Date}, {g:UInt64}, 'UTC')`,
		clickhouse.Named("s", f.site), clickhouse.Named("d", day.Format("2006-01-02")), clickhouse.Named("g", gen))
}

// rows writes one row of generation gen for day into ds_total and ds_visit (settled tier unless settling).
func (f stateFixture) rows(day time.Time, gen uint64, settling bool) {
	suffix := ""
	if settling {
		suffix = "_settling"
	}
	f.admin(`INSERT INTO pulse.ds_total`+suffix+` (site_id, day, generation, pageviews) VALUES ({s:UUID}, {d:Date}, {g:UInt64}, 7)`,
		clickhouse.Named("s", f.site), clickhouse.Named("d", day.Format("2006-01-02")), clickhouse.Named("g", gen))
	f.admin(`INSERT INTO pulse.ds_visit`+suffix+` (site_id, day, generation, vkey, vmonth, session_id, visit_no, started_at, ended_at, pageviews, events, has_duration_signal, device_type)
		VALUES ({s:UUID}, {d:Date}, {g:UInt64}, 'vk', '2026-09', 'sess', 1, now64(6), now64(6), 1, 1, false, 'desktop')`,
		clickhouse.Named("s", f.site), clickhouse.Named("d", day.Format("2006-01-02")), clickhouse.Named("g", gen))
}

// generations lists the generations of the site's rows in table.
func (f stateFixture) generations(table string) []uint64 {
	f.t.Helper()
	rows, err := adminConn(f.t).Query(context.Background(), `SELECT generation FROM pulse.`+table+` WHERE site_id = {s:UUID} ORDER BY generation`, clickhouse.Named("s", f.site))
	if err != nil {
		f.t.Fatalf("read %s: %v", table, err)
	}
	defer rows.Close()
	var out []uint64
	for rows.Next() {
		var g uint64
		if err := rows.Scan(&g); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, g)
	}
	return out
}

func stateTables() eventstore.StateTables {
	var t eventstore.StateTables
	for _, logical := range daystate.LogicalTables() {
		for _, tier := range []daystate.Tier{daystate.Settled, daystate.Settling} {
			if logical == "ds_meta" {
				t.Pointers = append(t.Pointers, daystate.TableName(logical, tier))
			} else {
				t.Data = append(t.Data, daystate.TableName(logical, tier))
			}
		}
	}
	return t
}

func gens(g ...uint64) string {
	sort.Slice(g, func(i, j int) bool { return g[i] < g[j] })
	return fmt.Sprint(g)
}

// The per-day state goes in two steps. The pointers first, so no reader can find the site's state;
// the rows later, and only the ones at or below the fence that no pointer names, so a build after the
// reset keeps what it wrote.
//
// MUTATION CHECKS (11-10-2026): dropping `generation <= fence` deletes the superseded post-reset
// generation 28 and fails; dropping the NOT IN clause deletes generation 22, which a pointer names
// (a builder whose clock ran behind), and fails; reading the fence from the pointers only (not the
// data tables) misses the crashed build's generation 25 and fails the fence step.
func TestSiteStateGoesPointersFirstThenRowsAtOrBelowTheFence(t *testing.T) {
	s := writerStore(t)
	ctx := context.Background()
	applyDaystateSchema(t)
	site, other := newStateSite(t), newStateSite(t)
	for _, f := range []stateFixture{site, other} {
		f.pointer(f.day1, 10, false)
		f.rows(f.day1, 5, false) // superseded by 10, not yet collected
		f.rows(f.day1, 10, false)
		f.pointer(f.day2, 20, true)
		f.rows(f.day2, 20, true)
		f.rows(f.day2, 25, true) // a build that crashed before its pointer
	}

	fence, err := s.SiteStateFence(ctx, site.site, stateTables(), noLock)
	if err != nil || fence != 25 {
		t.Fatalf("SiteStateFence = %d, %v; want 25 (the crashed build's generation included)", fence, err)
	}
	if _, err := s.DeleteSiteStatePointers(ctx, site.site, stateTables(), noLock); err != nil {
		t.Fatalf("DeleteSiteStatePointers: %v", err)
	}
	if g := site.generations("ds_meta"); len(g) != 0 {
		t.Fatalf("pointers left: %v", g)
	}
	if g := site.generations("ds_meta_settling"); len(g) != 0 {
		t.Fatalf("settling pointers left: %v", g)
	}
	if g := site.generations("ds_total"); gens(g...) != gens(5, 10) {
		t.Fatalf("data rows deleted with the pointers: ds_total %v; the rows wait for phase 2", g)
	}

	// Builds after the reset: generation 30 with its pointer (current), generation 28 superseded by it
	// (a reader may still pin it), and generation 22 with a pointer (a builder whose clock ran behind).
	site.rows(site.day1, 28, false)
	site.rows(site.day1, 30, false)
	site.pointer(site.day1, 30, false)
	site.rows(site.day2, 22, false)
	site.pointer(site.day2, 22, false)

	if _, err := s.DeleteSiteStateThrough(ctx, site.site, fence, stateTables(), noLock); err != nil {
		t.Fatalf("DeleteSiteStateThrough: %v", err)
	}
	if g := site.generations("ds_total"); gens(g...) != gens(22, 28, 30) {
		t.Errorf("ds_total after phase 2: %v; want [22 28 30]", g)
	}
	if g := site.generations("ds_visit"); gens(g...) != gens(22, 28, 30) {
		t.Errorf("ds_visit after phase 2: %v; want [22 28 30]", g)
	}
	if g := site.generations("ds_total_settling"); len(g) != 0 {
		t.Errorf("ds_total_settling after phase 2: %v; want none", g)
	}
	if g := site.generations("ds_meta"); gens(g...) != gens(22, 30) {
		t.Errorf("pointers after phase 2: %v; want the post-reset ones kept", g)
	}
	for table, want := range map[string]string{"ds_meta": gens(10), "ds_meta_settling": gens(20), "ds_total": gens(5, 10), "ds_total_settling": gens(20, 25), "ds_visit": gens(5, 10)} {
		if g := other.generations(table); gens(g...) != want {
			t.Errorf("another site's %s: %v; want %s", table, g, want)
		}
	}
}

func adminUser() string     { return os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME") }
func adminPassword() string { return os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD") }

// engagementSchema is pulse.event_engagement as internal/ingestch/engagement_schema.sql creates it, with the table name
// left open so a test can also make a copy the write identity holds no grant on. 🔴 Every column of that file: CI's
// packages share one ClickHouse and IF NOT EXISTS never adds a column, so a stale copy breaks later inserts.
const engagementSchema = `CREATE TABLE IF NOT EXISTS %s
(
    site_id           UUID,
    event_ts          DateTime64(6, 'UTC'),
    event_id          UUID,
    duration          SimpleAggregateFunction(max, Nullable(Float64)),
    scroll_depth      SimpleAggregateFunction(max, Nullable(Int16)),
    visible_duration  SimpleAggregateFunction(max, Nullable(Float64)),
    engaged_duration  SimpleAggregateFunction(max, Nullable(Float64)),
    human_signals     SimpleAggregateFunction(groupBitOr, Nullable(Int16)),
    _version          SimpleAggregateFunction(max, UInt64)
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(event_ts)
ORDER BY (site_id, event_ts, event_id)`

func engagementRow(t *testing.T, table, site, eventID string, ts time.Time, version uint64) {
	t.Helper()
	if err := adminConn(t).Exec(context.Background(), `INSERT INTO `+table+` (site_id, event_ts, event_id, duration, _version)
		VALUES ({s:UUID}, {ts:DateTime64(6, 'UTC')}, {id:UUID}, 12.5, {v:UInt64})`,
		clickhouse.Named("s", site), clickhouse.Named("ts", ts.UTC()), clickhouse.Named("id", eventID), clickhouse.Named("v", version)); err != nil {
		t.Fatalf("seed engagement: %v", err)
	}
}

func engagementIDs(t *testing.T, site string) map[string]bool {
	t.Helper()
	rows, err := adminConn(t).Query(context.Background(), `SELECT toString(event_id) FROM pulse.event_engagement WHERE site_id = {s:UUID}`, clickhouse.Named("s", site))
	if err != nil {
		t.Fatalf("read engagement: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out[id] = true
	}
	return out
}

// The engagement of the events a reset deleted goes in phase 2, when pulse.event_engagement exists
// (pulse-backend#1141): rows at or before the reset whose event is gone. A kept event's engagement
// stays (accepted before the reset, flushed after it), and so does the engagement of an event that has
// not landed yet (after the reset). With no table there is nothing to do; a table the write identity
// cannot read is an error, never a skip.
//
// MUTATION CHECKS (11-10-2026): dropping the NOT IN clause deletes the kept event's engagement; dropping
// the event_ts bound deletes the not-yet-landed event's; treating every count error as "absent" passes
// the ungranted table silently.
func TestDeleteSiteEngagementThroughTakesTheDeletedEventsOnly(t *testing.T) {
	s := writerStore(t)
	ctx := context.Background()
	admin := adminConn(t)
	if err := admin.Exec(ctx, fmt.Sprintf(engagementSchema, "pulse.event_engagement")); err != nil {
		t.Fatalf("create pulse.event_engagement: %v", err)
	}
	site, other := newSite(t), newSite(t)
	t.Cleanup(func() {
		for _, id := range []string{site, other} {
			_ = admin.Exec(ctx, `ALTER TABLE pulse.event_engagement DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", id))
		}
	})
	resetAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	bound := uint64(resetAt.UnixNano())
	ns := func(t time.Time) uint64 { return uint64(t.UnixNano()) }
	deleted, kept, after := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seed(t, site,
		ev{id: deleted, ts: resetAt.Add(-30 * time.Minute), path: "/a", excluded: boolp(false), version: ns(resetAt.Add(-30 * time.Minute))},
		ev{id: kept, ts: resetAt.Add(-time.Second), path: "/b", excluded: boolp(false), version: ns(resetAt.Add(time.Second))},
		ev{id: after, ts: resetAt.Add(10 * time.Minute), path: "/c", excluded: boolp(false), version: ns(resetAt.Add(10 * time.Minute))})
	notLanded, lateBeacon, otherSites := uuid.NewString(), uuid.NewString(), uuid.NewString()
	engagementRow(t, "pulse.event_engagement", site, deleted, resetAt.Add(-30*time.Minute), 1)
	engagementRow(t, "pulse.event_engagement", site, kept, resetAt.Add(-time.Second), 2)
	engagementRow(t, "pulse.event_engagement", site, after, resetAt.Add(10*time.Minute), 3)
	engagementRow(t, "pulse.event_engagement", site, notLanded, resetAt.Add(20*time.Minute), 4)
	engagementRow(t, "pulse.event_engagement", site, lateBeacon, resetAt.Add(-40*time.Minute), ns(time.Now()))
	engagementRow(t, "pulse.event_engagement", other, otherSites, resetAt.Add(-30*time.Minute), 1)

	if _, err := s.DeleteSiteEventsThrough(ctx, site, bound, noLock); err != nil {
		t.Fatal(err)
	}
	n, present, err := s.DeleteSiteEngagementThrough(ctx, site, bound, noLock)
	if err != nil || !present || n != 2 {
		t.Fatalf("DeleteSiteEngagementThrough = %d, %v, %v; want 2, present, nil", n, present, err)
	}
	got := engagementIDs(t, site)
	want := map[string]bool{kept: true, after: true, notLanded: true}
	if len(got) != len(want) {
		t.Errorf("engagement left: %v; want the kept, the later and the not-yet-landed events'", got)
	}
	for id := range want {
		if !got[id] {
			t.Errorf("engagement of %s was deleted", short(id))
		}
	}
	if !engagementIDs(t, other)[otherSites] {
		t.Error("another site's engagement was deleted")
	}

	defer func(prev string) { eventstore.EngagementTable = prev }(eventstore.EngagementTable)
	eventstore.EngagementTable = "pulse.event_engagement_absent_" + short(uuid.NewString())
	if n, present, err := s.DeleteSiteEngagementThrough(ctx, site, bound, noLock); err != nil || present || n != 0 {
		t.Errorf("with no engagement table: %d, %v, %v; want 0, absent, nil", n, present, err)
	}
	ungranted := "pulse.event_engagement_ungranted_" + short(uuid.NewString())
	if err := admin.Exec(ctx, fmt.Sprintf(engagementSchema, ungranted)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Exec(context.Background(), `DROP TABLE IF EXISTS `+ungranted) })
	eventstore.EngagementTable = ungranted
	if _, present, err := s.DeleteSiteEngagementThrough(ctx, site, bound, noLock); err == nil || present {
		t.Errorf("a table the write identity cannot read: present %v, err %v; want an error", present, err)
	}
}
