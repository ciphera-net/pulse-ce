package chjourneys_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ClickHouse-only tests of the Journeys writer (PUL-17). Env: TEST_CLICKHOUSE_ADDR, and the writer
// identity CLICKHOUSE_TEST_JOURNEYS_WRITER_USERNAME/PASSWORD — in CI the production-shaped user with
// exactly SELECT, INSERT, CREATE TABLE, ALTER DELETE ON pulse.journey_* (cdc-test.yml), so a
// statement the production grant does not cover fails here. Unset, the unrestricted fixture login
// CLICKHOUSE_TEST_WRITER_USERNAME/PASSWORD stands in. Every test writes under its own fresh site id
// in the `pulse` database, so tests never see each other's rows and never touch another suite's
// tables.

func chTestAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse Journeys writer test")
	}
	return addr
}

func openConn(t *testing.T, user, password string) chdriver.Conn {
	t.Helper()
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{chTestAddr(t)},
		Auth: clickhouse.Auth{Database: "pulse", Username: user, Password: password},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// writerConn is the writer identity under test.
func writerConn(t *testing.T) chdriver.Conn {
	t.Helper()
	if u := os.Getenv("CLICKHOUSE_TEST_JOURNEYS_WRITER_USERNAME"); u != "" {
		return openConn(t, u, os.Getenv("CLICKHOUSE_TEST_JOURNEYS_WRITER_PASSWORD"))
	}
	return adminConn(t)
}

// adminConn is the unrestricted fixture login, for what no production identity may do (SYSTEM
// STOP MERGES) and for counting rows independently of the writer.
func adminConn(t *testing.T) chdriver.Conn {
	t.Helper()
	return openConn(t, os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD"))
}

// testStore returns the store under test (as the writer identity) and an admin connection.
func testStore(t *testing.T) (*chjourneys.Store, chdriver.Conn) {
	t.Helper()
	s := chjourneys.NewStore(writerConn(t))
	if err := s.ApplySchema(context.Background()); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return s, adminConn(t)
}

func ptr[T any](v T) *T { return &v }

func flow(session string, pages ...string) database.SessionFlowRecord {
	return database.SessionFlowRecord{SessionID: session, PageSequence: pages, EntryPath: pages[0], ExitPath: pages[len(pages)-1],
		Pageviews: len(pages), DurationSeconds: 12.5, Country: ptr("BE")}
}

func transitionsOf(flows ...database.SessionFlowRecord) map[database.TransitionKey]int {
	out := map[database.TransitionKey]int{}
	for _, f := range flows {
		for i := 0; i+1 < len(f.PageSequence); i++ {
			out[database.TransitionKey{FromPath: f.PageSequence[i], ToPath: f.PageSequence[i+1], StepIndex: i}]++
		}
	}
	return out
}

// stopPointerMerges keeps journey_days' parts unmerged for the test, so FINAL is what collapses a
// replaced day's two pointer rows, never a background merge that happened to run first.
func stopPointerMerges(t *testing.T, conn chdriver.Conn) {
	t.Helper()
	ctx := context.Background()
	if err := conn.Exec(ctx, `SYSTEM STOP MERGES pulse.journey_days`); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	t.Cleanup(func() { _ = conn.Exec(context.Background(), `SYSTEM START MERGES pulse.journey_days`) })
}

func pointerRowCount(t *testing.T, conn chdriver.Conn, siteID string) uint64 {
	t.Helper()
	var n uint64
	if err := conn.QueryRow(context.Background(), `SELECT count() FROM journey_days WHERE site_id = {s:UUID}`, clickhouse.Named("s", siteID)).Scan(&n); err != nil {
		t.Fatalf("count pointers: %v", err)
	}
	return n
}

func dataRowCount(t *testing.T, conn chdriver.Conn, table, siteID string) uint64 {
	t.Helper()
	var n uint64
	if err := conn.QueryRow(context.Background(), `SELECT count() FROM `+table+` WHERE site_id = {s:UUID}`, clickhouse.Named("s", siteID)).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func sessionsOf(r chjourneys.DayRows) string {
	ids := make([]string, len(r.Flows))
	for i, f := range r.Flows {
		ids[i] = f.SessionID
	}
	return strings.Join(ids, ",")
}

// A replaced day reads as exactly its newest write: a session the replacement no longer holds is
// gone (the reason the tables carry a generation instead of upserting rows), with BOTH pointer rows
// still unmerged on disk; an empty replacement reads as no rows at all.
func TestStoreReplacedDayReadsOnlyTheNewestGeneration(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	stopPointerMerges(t, conn)
	brussels, _ := time.LoadLocation("Europe/Brussels")
	day := time.Date(2026, 10, 7, 0, 0, 0, 0, brussels) // 10-06 22:00 UTC: the date must stay 10-07

	a, b, c := flow("s-a", "/", "/x"), flow("s-b", "/", "/y"), flow("s-c", "/z")
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{a, b, c}, transitionsOf(a, b, c)); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{a, c}, transitionsOf(a, c)); err != nil {
		t.Fatalf("replacement: %v", err)
	}
	if n := pointerRowCount(t, conn, site); n != 2 {
		t.Fatalf("pointer rows on disk = %d, want 2 (merges are stopped: FINAL must do the collapsing)", n)
	}
	got, err := s.ReadDay(ctx, site, day)
	if err != nil {
		t.Fatal(err)
	}
	if sessionsOf(got) != "s-a,s-c" || len(got.Transitions) != 1 {
		t.Fatalf("replaced day reads sessions %q and %d transitions, want s-a,s-c and 1", sessionsOf(got), len(got.Transitions))
	}
	pointers, err := s.DayPointers(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pointers["2026-10-07"]; !ok || len(pointers) != 1 {
		t.Fatalf("pointers = %v, want exactly 2026-10-07 (the site-local date, not the UTC one)", pointers)
	}

	if err := s.WriteDay(ctx, site, day, nil, nil); err != nil {
		t.Fatalf("empty replacement: %v", err)
	}
	got, err = s.ReadDay(ctx, site, day)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Flows) != 0 || len(got.Transitions) != 0 {
		t.Fatalf("a day replaced by nothing reads %d flows / %d transitions, want none", len(got.Flows), len(got.Transitions))
	}
	if p := pointersAfter(t, s, site)["2026-10-07"]; !p.Deleted {
		t.Fatalf("the empty replacement is not a tombstone: %+v", p)
	}
}

// TestStoreWritesUnderTheProducersDeadline runs the producer's calls the way production does: from a
// context carrying its 5-minute worker deadline (journeys workerTimeout), as the writer identity with
// its production profile (max_execution_time MAX 180; cdc-test creates it). clickhouse-go sends a
// deadline as max_execution_time = remaining + 5 s, so without chdeadline.Within every statement was
// refused before it ran — and the producer writes ClickHouse first, so the Postgres day would not have
// been written either.
func TestStoreWritesUnderTheProducersDeadline(t *testing.T) {
	s, _ := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	site := uuid.NewString()
	day := time.Date(2003, 3, 3, 0, 0, 0, 0, time.UTC)
	a := flow("s-a", "/", "/x")
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{a}, transitionsOf(a)); err != nil {
		t.Fatalf("WriteDay under a 5-minute deadline: %v", err)
	}
	if got, err := s.ReadDay(ctx, site, day); err != nil || sessionsOf(got) != "s-a" {
		t.Fatalf("ReadDay under a 5-minute deadline: %q, %v", sessionsOf(got), err)
	}
	if _, err := s.PurgeSite(ctx, site); err != nil {
		t.Fatalf("PurgeSite under a 5-minute deadline: %v", err)
	}
}

func pointersAfter(t *testing.T, s *chjourneys.Store, site string) map[string]chjourneys.DayPointer {
	t.Helper()
	p, err := s.DayPointers(context.Background(), site)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The writer always outranks what is stored, whatever its clock: a day whose pointer was stamped
// an hour in the future (a replica whose clock is ahead) is still replaced by the next write, and
// a pointer stamped two days in the past never replaces a live write.
//
// MUTATION CHECK: dropping writeDayRows' `newest >= version` bump (the version is then the write
// instant alone) leaves the future-stamped day live after the next write.
func TestStoreLiveWriteOutranksAnySkewedVersion(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	stopPointerMerges(t, conn)
	day := time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)

	live := flow("live", "/new")
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{live}, nil); err != nil {
		t.Fatal(err)
	}
	old := chjourneys.DayRows{SiteID: site, Day: day,
		Flows: []chjourneys.FlowRow{{SessionID: "stale", PageSequence: []string{"/old"}, EntryPath: "/old", ExitPath: "/old", Pageviews: 1}}}
	if _, err := chjourneys.WriteDayRowsAtVersion(ctx, s, old, uint64(time.Now().Add(-48*time.Hour).UnixMicro())); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ReadDay(ctx, site, day); sessionsOf(got) != "live" {
		t.Fatalf("a write stamped in the past replaced the live write: reads %q", sessionsOf(got))
	}

	ahead := old
	ahead.Flows = []chjourneys.FlowRow{{SessionID: "ahead", PageSequence: []string{"/n"}, EntryPath: "/n", ExitPath: "/n", Pageviews: 1}}
	if _, err := chjourneys.WriteDayRowsAtVersion(ctx, s, ahead, uint64(time.Now().Add(time.Hour).UnixMicro())); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ReadDay(ctx, site, day); sessionsOf(got) != "ahead" {
		t.Fatalf("a newer-stamped write did not replace the day: reads %q", sessionsOf(got))
	}

	// The day is now stamped an hour in the future: the next write must still win, by outranking
	// the newest stored version.
	again := flow("after-skew", "/a")
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{again}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ReadDay(ctx, site, day); sessionsOf(got) != "after-skew" {
		t.Fatalf("a live write lost to a future-stamped version: reads %q", sessionsOf(got))
	}
}

func TestStoreResetSiteTombstonesEveryDayEvenAFutureStampedOne(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	d1 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	if err := s.WriteDay(ctx, site, d1, []database.SessionFlowRecord{flow("a", "/")}, nil); err != nil {
		t.Fatal(err)
	}
	future := chjourneys.DayRows{SiteID: site, Day: d2,
		Flows: []chjourneys.FlowRow{{SessionID: "b", PageSequence: []string{"/"}, EntryPath: "/", ExitPath: "/", Pageviews: 1}}}
	if _, err := chjourneys.WriteDayRowsAtVersion(ctx, s, future, uint64(time.Now().Add(time.Hour).UnixMicro())); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetSite(ctx, site); err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Time{d1, d2} {
		got, err := s.ReadDay(ctx, site, d)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Flows) != 0 {
			t.Errorf("%s still reads %d flows after the reset", d.Format("2006-01-02"), len(got.Flows))
		}
	}
	// And the reset site starts over cleanly: a later write is live again.
	if err := s.WriteDay(ctx, site, d1, []database.SessionFlowRecord{flow("c", "/")}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ReadDay(ctx, site, d1); sessionsOf(got) != "c" {
		t.Fatalf("a write after the reset reads %q, want c", sessionsOf(got))
	}
}

func TestStorePurgeRetentionDeletesOnlyDaysBeforeTheCutoff(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site, other := uuid.NewString(), uuid.NewString()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		f := flow(fmt.Sprintf("s%d", i), "/", "/next")
		for _, id := range []string{site, other} {
			if err := s.WriteDay(ctx, id, base.AddDate(0, 0, i), []database.SessionFlowRecord{f}, transitionsOf(f)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The cutoff is an instant mid-day; its calendar date (04-03) is the first day kept.
	cutoff := time.Date(2026, 4, 3, 17, 30, 0, 0, time.UTC)
	n, err := s.PurgeRetention(ctx, site, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if n != 6 { // 2 days × (pointer + flow + transition)
		t.Fatalf("purged %d rows, want 6", n)
	}
	p := pointersAfter(t, s, site)
	if _, ok := p["2026-04-02"]; ok || len(p) != 2 {
		t.Fatalf("pointers after purge = %v, want 2026-04-03 and 2026-04-04 only", p)
	}
	if got := dataRowCount(t, conn, "journey_flows", site); got != 2 {
		t.Fatalf("flows left = %d, want 2", got)
	}
	if got := dataRowCount(t, conn, "journey_transitions", site); got != 2 {
		t.Fatalf("transitions left = %d, want 2", got)
	}
	if got := dataRowCount(t, conn, "journey_flows", other); got != 4 {
		t.Fatalf("another site lost rows: %d flows left, want 4", got)
	}
	// Nothing left to purge: no mutation, zero rows.
	if n, err := s.PurgeRetention(ctx, site, cutoff); err != nil || n != 0 {
		t.Fatalf("second purge = %d, %v; want 0, nil", n, err)
	}
}

// GC deletes exactly the data rows no live pointer names — a replaced day's old generation and
// every row of a tombstoned day — and only once the live pointer is older than the grace.
func TestStoreGCDeletesSupersededAndTombstonedRowsOnlyAfterTheGrace(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	d1 := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	a, b := flow("a", "/", "/1"), flow("b", "/", "/2")
	for _, w := range []struct {
		day   time.Time
		flows []database.SessionFlowRecord
	}{{d1, []database.SessionFlowRecord{a, b}}, {d1, []database.SessionFlowRecord{a}}, {d2, []database.SessionFlowRecord{b}}, {d2, nil}} {
		if err := s.WriteDay(ctx, site, w.day, w.flows, transitionsOf(w.flows...)); err != nil {
			t.Fatal(err)
		}
	}
	if got := dataRowCount(t, conn, "journey_flows", site); got != 4 {
		t.Fatalf("flows before GC = %d, want 4 (2 + 1 for d1, 1 for d2)", got)
	}
	// GC is store-wide (one pass a day for every site), so this site's own rows are what is
	// counted, not the pass's total: other tests' superseded rows go in the same pass.
	if _, err := s.GCSupersededWithGrace(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := dataRowCount(t, conn, "journey_flows", site); got != 4 {
		t.Fatalf("GC inside the grace deleted this site's rows: %d flows left, want 4", got)
	}
	// Past the grace on both clocks (every generation and every pointer of this site is older
	// than 2 s). Never a zero grace here: GC is store-wide, and a zero grace would also reach a
	// write another package's test has in flight when packages run in parallel.
	time.Sleep(gcTestGrace + 500*time.Millisecond)
	if _, err := s.GCSupersededWithGrace(ctx, gcTestGrace); err != nil {
		t.Fatal(err)
	}
	// Left: d1's live generation only (1 flow, 1 transition). Gone: d1's first generation (2 + 2)
	// and every row of the tombstoned d2 (1 + 1).
	if got := dataRowCount(t, conn, "journey_flows", site); got != 1 {
		t.Fatalf("flows after GC = %d, want 1", got)
	}
	if got := dataRowCount(t, conn, "journey_transitions", site); got != 1 {
		t.Fatalf("transitions after GC = %d, want 1", got)
	}
	if got, _ := s.ReadDay(ctx, site, d1); sessionsOf(got) != "a" || len(got.Transitions) != 1 {
		t.Fatalf("GC changed the live day: reads %q / %d transitions", sessionsOf(got), len(got.Transitions))
	}
}

func TestStorePurgeSiteDeletesEveryRowOfThatSiteOnly(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	gone, kept := uuid.NewString(), uuid.NewString()
	day := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	f := flow("x", "/", "/y")
	for _, id := range []string{gone, kept} {
		if err := s.WriteDay(ctx, id, day, []database.SessionFlowRecord{f}, transitionsOf(f)); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := s.SiteIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, id := range ids {
		if id == gone || id == kept {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("SiteIDs does not list both sites")
	}
	if n, err := s.PurgeSite(ctx, gone); err != nil || n != 3 {
		t.Fatalf("PurgeSite = %d, %v; want 3, nil", n, err)
	}
	for _, table := range []string{"journey_days", "journey_flows", "journey_transitions"} {
		if got := dataRowCount(t, conn, table, gone); got != 0 {
			t.Errorf("%s still holds %d rows of the purged site", table, got)
		}
		if got := dataRowCount(t, conn, table, kept); got != 1 {
			t.Errorf("%s lost the other site's row (%d left)", table, got)
		}
	}
}

// CH_READ_JOURNEYS_READ must match the writer: not off without one (a frozen copy served with no
// error), on with one (the Journeys store is ClickHouse only, so off or shadow is an outage of the
// tab, not a rollback).
//
// MUTATION CHECK: dropping the second case (a writer with the surface not on) passes "off", "" and
// "shadow" with a writer.
func TestRequireReadsMatchWriter(t *testing.T) {
	var w chjourneys.Writer = &chjourneys.Store{}
	for _, tc := range []struct {
		mode    string
		writer  chjourneys.Writer
		wantErr bool
	}{
		{"off", nil, false}, {"", nil, false}, {"on", nil, true}, {"shadow", nil, true},
		{"on", w, false}, {"shadow", w, true}, {"off", w, true}, {"", w, true},
	} {
		if err := chjourneys.RequireReadsMatchWriter(tc.mode, tc.writer); (err != nil) != tc.wantErr {
			t.Errorf("mode %q, writer %v: err = %v, want error %v", tc.mode, tc.writer != nil, err, tc.wantErr)
		}
	}
}

// gcTestGrace is the GC grace the interleaving tests run with: long enough that a generation
// minted during the test is inside it, short enough to wait out.
const gcTestGrace = 2 * time.Second

// 🔴 PR review, HIGH: a rewrite in flight has written its data rows and not yet its pointer, so its
// generation is "not live". GC used to delete such rows whenever the day's PREVIOUS pointer was
// older than the grace, and the pointer then landed naming a generation short of rows. Here GC runs
// at exactly that moment, from inside the real writer.
func TestStoreGCNeverDeletesAGenerationInFlight(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	day := time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)
	a := flow("a", "/", "/x")
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{a}, transitionsOf(a)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(gcTestGrace + 500*time.Millisecond) // the day's pointer (A) is now older than the grace

	b1, b2 := flow("b1", "/", "/y"), flow("b2", "/", "/z")
	var during uint64 = 999
	chjourneys.SetBeforePointerHook(s, func() {
		if _, err := s.GCSupersededWithGrace(ctx, gcTestGrace); err != nil {
			t.Errorf("gc: %v", err)
		}
		during = dataRowCount(t, conn, "journey_flows", site)
	})
	err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{b1, b2}, transitionsOf(b1, b2))
	chjourneys.SetBeforePointerHook(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if during != 3 {
		t.Fatalf("flows while B was in flight = %d after GC, want 3 (A's 1 and B's 2): GC deleted an unpublished generation", during)
	}
	got, err := s.ReadDay(ctx, site, day)
	if err != nil {
		t.Fatal(err)
	}
	if sessionsOf(got) != "b1,b2" || len(got.Transitions) != 2 {
		t.Fatalf("the day went live as %q with %d transitions, want b1,b2 and 2", sessionsOf(got), len(got.Transitions))
	}
}

// The other half of the same guarantee: a write slower than its limit is not published, so a
// generation old enough for GC to have touched can never go live.
func TestStoreRefusesToPublishAWriteOlderThanItsLimit(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	day := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{flow("a", "/")}, nil); err != nil {
		t.Fatal(err)
	}
	chjourneys.SetMaxWriteAge(s, 50*time.Millisecond)
	chjourneys.SetBeforePointerHook(s, func() { time.Sleep(150 * time.Millisecond) })
	err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{flow("slow", "/")}, nil)
	chjourneys.SetBeforePointerHook(s, nil)
	chjourneys.SetMaxWriteAge(s, 0)
	if err == nil {
		t.Fatal("a write slower than its limit was published")
	}
	if got, _ := s.ReadDay(ctx, site, day); sessionsOf(got) != "a" {
		t.Fatalf("the day reads %q, want the previous generation a", sessionsOf(got))
	}
}

// Rows of a write that died before its pointer, for a day that has no pointer at all, are
// collected once their own generation is past the grace (before, GC only looked at days with a
// pointer, so these stayed forever).
func TestStoreGCCollectsAnUnpublishedGenerationPastTheGrace(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	old := uint64(time.Now().Add(-time.Hour).UnixMicro())
	if err := conn.Exec(ctx, `INSERT INTO journey_flows (site_id, flow_date, generation, session_id, page_sequence, entry_path, exit_path, pageviews)
		VALUES ({s:UUID}, '2026-08-12', {g:UInt64}, 'dead', ['/'], '/', '/', 1)`, clickhouse.Named("s", site), clickhouse.Named("g", old)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GCSupersededWithGrace(ctx, gcTestGrace); err != nil {
		t.Fatal(err)
	}
	if got := dataRowCount(t, conn, "journey_flows", site); got != 0 {
		t.Fatalf("%d rows of a never-published generation survived GC", got)
	}
}

// 🔴 PR review, HIGH: PurgeSite deleted the pointer table first and SiteIDs read only pointers, so
// a pass that failed after the first table orphaned the rest for good. Pointers now go last, and
// discovery reads all three tables.
func TestStorePurgeSiteThatFailsPartWayIsFoundAndFinishedNextPass(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	f := flow("x", "/", "/y")
	if err := s.WriteDay(ctx, site, time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC), []database.SessionFlowRecord{f}, transitionsOf(f)); err != nil {
		t.Fatal(err)
	}
	chjourneys.SetBeforeDeleteHook(s, func(table string) error {
		if table == "journey_transitions" {
			return errors.New("injected failure")
		}
		return nil
	})
	_, err := s.PurgeSite(ctx, site)
	chjourneys.SetBeforeDeleteHook(s, nil)
	if err == nil {
		t.Fatal("PurgeSite succeeded with a table's delete failing")
	}
	if got := dataRowCount(t, conn, "journey_days", site); got != 1 {
		t.Fatalf("pointers after a part-way failure = %d, want 1 (the pointer table goes last)", got)
	}
	if !containsID(t, s, site) {
		t.Fatal("SiteIDs no longer finds a site whose purge failed part-way")
	}
	if _, err := s.PurgeSite(ctx, site); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"journey_days", "journey_flows", "journey_transitions"} {
		if got := dataRowCount(t, conn, table, site); got != 0 {
			t.Errorf("%s still holds %d rows after the second pass", table, got)
		}
	}
	if containsID(t, s, site) {
		t.Fatal("SiteIDs still lists a fully purged site")
	}
}

// A site whose only rows are data rows (no pointer ever landed) is still discovered.
func TestStoreSiteIDsFindsASiteWithDataRowsOnly(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	if err := conn.Exec(ctx, `INSERT INTO journey_transitions (site_id, transition_date, generation, step_index, from_path, to_path, session_count)
		VALUES ({s:UUID}, '2026-07-03', 1, 0, '/', '/a', 1)`, clickhouse.Named("s", site)); err != nil {
		t.Fatal(err)
	}
	if !containsID(t, s, site) {
		t.Fatal("SiteIDs misses a site that has transitions but no pointer")
	}
	if _, err := s.PurgeSite(ctx, site); err != nil {
		t.Fatal(err)
	}
	if got := dataRowCount(t, conn, "journey_transitions", site); got != 0 {
		t.Fatalf("%d transitions left", got)
	}
}

func containsID(t *testing.T, s *chjourneys.Store, site string) bool {
	t.Helper()
	ids, err := s.SiteIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == site {
			return true
		}
	}
	return false
}

// The production writer user is capped at 1e8 bytes per query and per user; writeBatchRows' doc
// comment has the measured curve (11.9 MiB per 10,000-row insert of the largest day, 51.6 MiB at
// 20,000). Raising the constant past the measured knee needs a new measurement, not a reflex.
func TestWriteBatchStaysUnderTheWriterCap(t *testing.T) {
	if chjourneys.WriteBatchRows > 10000 {
		t.Fatalf("writeBatchRows = %d: above 10,000 one insert of the largest day was measured at 51.6 MiB of a 1e8-byte cap shared by every write in flight", chjourneys.WriteBatchRows)
	}
}

// A day larger than one batch is written as several inserts of ONE generation and reads back whole.
func TestStoreWritesADayLargerThanOneBatch(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	n := 2*chjourneys.WriteBatchRows + 7
	flows := make([]database.SessionFlowRecord, n)
	tr := map[database.TransitionKey]int{}
	for i := range flows {
		flows[i] = flow(fmt.Sprintf("s%06d", i), "/", fmt.Sprintf("/p%d", i))
		tr[database.TransitionKey{FromPath: "/", ToPath: fmt.Sprintf("/p%d", i), StepIndex: 0}] = 1
	}
	if err := s.WriteDay(ctx, site, time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC), flows, tr); err != nil {
		t.Fatal(err)
	}
	if got := dataRowCount(t, conn, "journey_flows", site); got != uint64(n) {
		t.Fatalf("flows written = %d, want %d", got, n)
	}
	if got := dataRowCount(t, conn, "journey_transitions", site); got != uint64(n) {
		t.Fatalf("transitions written = %d, want %d", got, n)
	}
	var gens uint64
	if err := conn.QueryRow(ctx, `SELECT uniqExact(generation) FROM journey_flows WHERE site_id = {s:UUID}`, clickhouse.Named("s", site)).Scan(&gens); err != nil {
		t.Fatal(err)
	}
	if gens != 1 {
		t.Fatalf("the day was written as %d generations, want 1", gens)
	}
}

// A read pins (day, generation) and then reads by it. A generation superseded a moment ago may be
// pinned by a read still in flight, so GC keeps it while its day's pointer is younger than the
// grace — even when the generation itself is old — and collects it once the pointer is not.
func TestStoreGCSparesASupersededGenerationWhileItsDayChangedRecently(t *testing.T) {
	s, conn := testStore(t)
	ctx := context.Background()
	site := uuid.NewString()
	day := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{flow("old", "/")}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(gcTestGrace + 500*time.Millisecond) // generation "old" is past the grace
	if err := s.WriteDay(ctx, site, day, []database.SessionFlowRecord{flow("new", "/")}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GCSupersededWithGrace(ctx, gcTestGrace); err != nil {
		t.Fatal(err)
	}
	if got := dataRowCount(t, conn, "journey_flows", site); got != 2 {
		t.Fatalf("flows right after the day changed = %d, want 2: GC took the generation a read may still have pinned", got)
	}
	time.Sleep(gcTestGrace + 500*time.Millisecond)
	if _, err := s.GCSupersededWithGrace(ctx, gcTestGrace); err != nil {
		t.Fatal(err)
	}
	if got := dataRowCount(t, conn, "journey_flows", site); got != 1 {
		t.Fatalf("flows once the change is past the grace = %d, want 1", got)
	}
}
