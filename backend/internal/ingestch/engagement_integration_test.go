package ingestch

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/engagementbuffer"
)

// Phase 4 step 4 (design §4A.10): the engagement dual write end to end — real engagement buffers
// (two, as two pods), real Postgres UPDATEs, real engagement lanes inserting as the writer identity
// with its production profile and grant — and pulse.event_engagement FINAL then holds, for every
// event row Postgres updated, exactly the measures Postgres holds.

func clearEngagementSpool(t *testing.T, c *database.Client) {
	t.Helper()
	if _, err := c.DB().Exec(`DELETE FROM ingest_spool WHERE target = $1`, TargetEngagement); err != nil {
		t.Fatalf("clear ingest_spool: %v", err)
	}
}

// pgEngagement is every event row of the site with its four measures, as text, keyed by
// (id, timestamp to the microsecond).
func pgEngagement(t *testing.T, c *database.Client, site string) []string {
	t.Helper()
	rows, err := c.DB().Query(`SELECT id::text, to_char(timestamp AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US'),
		duration, scroll_depth, visible_duration, engaged_duration FROM events WHERE site_id = $1`, site)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, ts string
		var d, v, e sql.NullFloat64
		var s sql.NullInt64
		if err := rows.Scan(&id, &ts, &d, &s, &v, &e); err != nil {
			t.Fatal(err)
		}
		if !d.Valid && !s.Valid && !v.Valid && !e.Valid {
			continue // never engaged: no engagement row either
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s|%s", id, ts, nf(d), ni(s), nf(v), nf(e)))
	}
	sort.Strings(out)
	return out
}

func nf(v sql.NullFloat64) string {
	if !v.Valid {
		return "NULL"
	}
	return fmt.Sprint(v.Float64)
}

func ni(v sql.NullInt64) string {
	if !v.Valid {
		return "NULL"
	}
	return fmt.Sprint(v.Int64)
}

// chEngagement is pulse.event_engagement FINAL for the site, in pgEngagement's shape.
func chEngagement(t *testing.T, env chEnv, site string) []string {
	t.Helper()
	rows, err := env.admin.Query(context.Background(), `
		SELECT toString(event_id), formatDateTime(event_ts, '%Y-%m-%d %H:%i:%S.%f', 'UTC'),
		       duration, scroll_depth, visible_duration, engaged_duration
		FROM pulse.event_engagement FINAL WHERE site_id = toUUID(?)`, site)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, ts string
		var d, v, e *float64
		var s *int16
		if err := rows.Scan(&id, &ts, &d, &s, &v, &e); err != nil {
			t.Fatal(err)
		}
		f := func(p *float64) string {
			if p == nil {
				return "NULL"
			}
			return fmt.Sprint(*p)
		}
		ss := "NULL"
		if s != nil {
			ss = fmt.Sprint(*s)
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s|%s", id, ts, f(d), ss, f(v), f(e)))
	}
	sort.Strings(out)
	return out
}

func engagementPhysicalRows(t *testing.T, env chEnv, site string) uint64 {
	t.Helper()
	var n uint64
	if err := env.admin.QueryRow(context.Background(),
		`SELECT count() FROM pulse.event_engagement WHERE site_id = toUUID(?)`, site).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func seedEvent(t *testing.T, c *database.Client, site, id string, ts time.Time) {
	t.Helper()
	if err := c.CreateEvent(context.Background(), &database.Event{ID: id, SiteID: site, SessionID: "s-" + id[:8],
		EventName: "pageview", Path: "/", DeviceType: "desktop", Timestamp: ts, CreatedAt: ts}); err != nil {
		t.Fatalf("seed event: %v", err)
	}
}

// TestIngestEngagementDualWriteFoldsLikePostgres: two pods' engagement buffers apply beacons to the
// same events in every order — a later, SMALLER beacon, two pods writing one event, a beacon that
// reports only some measures, one event id on two rows (Postgres' key is (id, timestamp)), v4 and
// v7 ids, an event that does not exist — and pulse.event_engagement FINAL equals Postgres, event row
// by event row, keyed by each row's own (timestamp, id), with merges stopped so FINAL itself folds
// the unmerged parts.
//
// Mutations: fold with any/anyLast instead of max (engagement_schema.sql); key the row on the id's
// time instead of the event row's timestamp; drop the Postgres UPDATE from the dual write — each
// fails here.
func TestIngestEngagementDualWriteFoldsLikePostgres(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	if _, err := c.DB().Exec(`SELECT create_monthly_partition(-1)`); err != nil {
		t.Fatal(err)
	}
	clearEngagementSpool(t, c)
	t.Cleanup(func() { clearEngagementSpool(t, c) })
	ctx := context.Background()
	w := openWriter(t, env, env.addr)
	if err := w.ApplyTargetSchema(ctx, TargetEngagement); err != nil {
		t.Fatalf("ApplyTargetSchema as the writer identity: %v", err)
	}
	if err := env.admin.Exec(ctx, `SYSTEM STOP MERGES pulse.event_engagement`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.admin.Exec(context.Background(), `SYSTEM START MERGES pulse.event_engagement`) })

	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	v4a, v4b := uuid.NewString(), uuid.NewString()
	v7a, v7b, dup := database.NewEventID(), database.NewEventID(), database.NewEventID()
	seedEvent(t, c, site, v4a, base.Add(1*time.Minute+123456*time.Nanosecond))
	seedEvent(t, c, site, v4b, base.Add(2*time.Minute))
	seedEvent(t, c, site, v7a, base.Add(3*time.Minute+999999*time.Microsecond))
	seedEvent(t, c, site, v7b, base.Add(4*time.Minute))
	seedEvent(t, c, site, dup, base.Add(5*time.Minute))

	spool := NewPGSpool(c.GetDB, "test")
	podA := NewLane(TargetEngagement, w, spool, LaneConfig{})
	podB := NewLane(TargetEngagement, w, spool, LaneConfig{})
	podA.Start()
	podB.Start()
	bufA := engagementbuffer.New(c, engagementbuffer.Config{})
	bufB := engagementbuffer.New(c, engagementbuffer.Config{})
	for _, p := range []struct {
		b *engagementbuffer.Buffer
		l *Lane
	}{{bufA, podA}, {bufB, podB}} {
		if err := p.b.SetSink(p.l); err != nil {
			t.Fatal(err)
		}
	}
	f := func(v float64) *float64 { return &v }
	i := func(v int) *int { return &v }
	// Each beacon is its own flush, and each flush waits out the async-insert window (1 s), so every
	// beacon lands in a part of its own: with merges stopped, FINAL — not the insert — folds them.
	beacon := func(b *engagementbuffer.Buffer, u database.EngagementUpdate) {
		t.Helper()
		b.Enqueue(u)
		if err := b.FlushNow(ctx); err != nil {
			t.Fatalf("flush: %v", err)
		}
		time.Sleep(1200 * time.Millisecond)
	}
	// v4a: a later beacon reports SMALLER numbers (a stale timer flushed late) — max keeps the first.
	beacon(bufA, database.EngagementUpdate{EventID: v4a, Duration: 50, VisibleDuration: f(40), EngagedDuration: f(30), ScrollDepth: i(80)})
	beacon(bufB, database.EngagementUpdate{EventID: v4a, Duration: 10, VisibleDuration: f(5), EngagedDuration: f(1), ScrollDepth: i(5)})
	// v4b: a duration-only beacon (a tracker before visible/engaged existed): those stay NULL.
	beacon(bufA, database.EngagementUpdate{EventID: v4b, Duration: 1300})
	// v7a: the two pods alternate, each measure peaking in a different beacon.
	beacon(bufA, database.EngagementUpdate{EventID: v7a, Duration: 5, ScrollDepth: i(90)})
	beacon(bufB, database.EngagementUpdate{EventID: v7a, Duration: 30, VisibleDuration: f(2)})
	beacon(bufA, database.EngagementUpdate{EventID: v7a, Duration: 20, VisibleDuration: f(25), EngagedDuration: f(0)})
	// dup: one id, two rows. The first beacon reaches only the first row; the second row then
	// arrives (a client idempotency key reused later); the next beacon updates both.
	beacon(bufB, database.EngagementUpdate{EventID: dup, Duration: 300, ScrollDepth: i(70)})
	seedEvent(t, c, site, dup, base.Add(6*time.Minute))
	beacon(bufA, database.EngagementUpdate{EventID: dup, Duration: 4, ScrollDepth: i(3)})
	// An id no row has: Postgres updates nothing, so ClickHouse gets nothing.
	beacon(bufA, database.EngagementUpdate{EventID: uuid.NewString(), Duration: 7})
	// v7b: no beacon at all.

	want := pgEngagement(t, c, site)
	if len(want) != 5 { // v4a, v4b, v7a, dup ×2
		t.Fatalf("Postgres has %d engaged rows, want 5: %v", len(want), want)
	}
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if strings.Join(chEngagement(t, env, site), "\n") == strings.Join(want, "\n") {
			break
		}
	}
	podA.Stop()
	podB.Stop()
	if got := chEngagement(t, env, site); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("event_engagement FINAL differs from Postgres:\nclickhouse:\n%s\npostgres:\n%s",
			strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := engagementPhysicalRows(t, env, site); n != 9 {
		t.Fatalf("%d physical engagement rows, want 9 (one per beacon per touched row, unmerged: FINAL did the folding)", n)
	}
	if n := spoolBatches(t, c); n != 0 {
		t.Fatalf("%d batches spooled with a healthy ClickHouse", n)
	}
}

// TestIngestEngagementSpoolRoundTripsThroughPostgres: an engagement batch written to ingest_spool
// comes back from a claim as the same batch — format 2, the same rows, version and token — so a
// drained batch replays bit for bit.
func TestIngestEngagementSpoolRoundTripsThroughPostgres(t *testing.T) {
	c, _ := pgSetup(t)
	clearEngagementSpool(t, c)
	t.Cleanup(func() { clearEngagementSpool(t, c) })
	ctx := context.Background()
	spool := NewPGSpool(c.GetDB, "test")
	var rows []EngagementRow
	for _, tc := range engagementTouches() {
		rows = append(rows, FromEngagementTouch(tc))
	}
	b := NewEngagementBatch(rows, time.Now())
	if err := spool.Put(ctx, TargetEngagement, b); err != nil {
		t.Fatal(err)
	}
	var format, count int
	if err := c.DB().QueryRow(`SELECT format, row_count FROM ingest_spool WHERE target = $1`, TargetEngagement).Scan(&format, &count); err != nil {
		t.Fatal(err)
	}
	if format != spoolFormatEngagement || count != 2 {
		t.Fatalf("spooled as format %d with %d rows", format, count)
	}
	got, err := spool.Claim(ctx, TargetEngagement, "o", 10, 100, time.Minute)
	if err != nil || len(got) != 1 || got[0].DecodeErr != nil {
		t.Fatalf("claim: %v %+v", err, got)
	}
	back := got[0].Batch
	if back.Version != b.Version || back.Token != b.Token || len(back.Rows) != 0 || !reflect.DeepEqual(back.Engagement, b.Engagement) {
		t.Fatalf("spool changed the batch:\n%+v\n%+v", back, b)
	}
	if st, err := spool.Stats(ctx, TargetShadow); err != nil || st.Rows != 0 {
		t.Fatalf("an engagement batch counted under the events target: %+v %v", st, err)
	}
}
