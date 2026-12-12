package ingestch

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chwriter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// ─── The ingest identity (design §4A.14) ─────────────────────────────────────────────────────────
//
// pulse_ingest (CLICKHOUSE_TEST_INGEST_WRITER_*) and pulse_backend_writer
// (CLICKHOUSE_TEST_EVENTSTORE_WRITER_*) are created by .woodpecker/cdc-test.yml with exactly the
// grants production gives them and the production profiles. These tests pin the line between them:
// the ingest identity runs the whole ingest path and is refused every maintenance statement, and the
// writer identity is refused every statement only the ingest lanes send. A statement routed to the
// wrong identity therefore fails ACCESS_DENIED instead of quietly spending the other side's memory
// budget. What both legitimately hold (INSERT on pulse.events, pulse.ds_dirty and
// pulse.event_engagement: the lanes, and the restore and the rewrite) is pinned by cmd/server's
// TestIngestHotPathConnectsAsTheIngestIdentity and TestMainRoutesTheIngestPathThroughTheIngestWriter.
// Named in ci/selectors/cdc-test/chdash-equivalence/internal/ingestch/ingest-clickhouse-identity.txt.

// codeAccessDenied is ClickHouse's ACCESS_DENIED.
const codeAccessDenied = 497

func wantAccessDenied(t *testing.T, what string, err error) {
	t.Helper()
	var ex *clickhouse.Exception
	if !errors.As(err, &ex) || ex.Code != codeAccessDenied {
		t.Errorf("%s: err = %v; want ACCESS_DENIED (%d)", what, err, codeAccessDenied)
	}
}

func openConnAs(t *testing.T, addr, user, pass string) chdriver.Conn {
	t.Helper()
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{addr},
		Auth: clickhouse.Auth{Database: "pulse", Username: user, Password: pass},
	})
	if err != nil {
		t.Fatalf("open clickhouse as %s: %v", user, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// heldLock stands in for the site's events lock (the statements are refused before it matters).
func heldLock(ctx context.Context, fn func(ctx context.Context) error) error { return fn(ctx) }

// ingestSchemas creates every table the ingest path writes, as the ingest identity (as cmd/server does
// at boot), and returns the cut writer it used.
func ingestSchemas(t *testing.T, env chEnv) *Writer {
	t.Helper()
	ctx := context.Background()
	w := cutWriter(t, env, env.addr) // ingest_state
	for _, target := range []string{TargetShadow, TargetEngagement} {
		if err := w.ApplyTargetSchema(ctx, target); err != nil {
			t.Fatalf("%s's schema as the ingest identity: %v", target, err)
		}
	}
	return w
}

// identitySite is a site id with every ClickHouse row it leaves removed afterwards.
func identitySite(t *testing.T, env chEnv) string {
	t.Helper()
	site := uuid.NewString()
	t.Cleanup(func() {
		ctx := context.Background()
		for _, table := range []string{"pulse.events", "pulse.ds_dirty", "pulse.event_engagement", "pulse.events_shadow", "pulse.ds_dirty_shadow"} {
			_ = env.admin.Exec(ctx, `ALTER TABLE `+table+` DELETE WHERE site_id = toUUID(?) SETTINGS mutations_sync = 2`, site)
		}
	})
	return site
}

// TestIngestIdentityRunsTheWholeIngestPath: as pulse_ingest, with nothing but its grants, every
// statement family the ingest path sends succeeds — the schema of each table it creates, the shadow's
// insert and its markers (ds_dirty_shadow), the cut's insert into pulse.events and its markers
// (ds_dirty), the engagement insert and its after-markers, the freshness row (ingest_state) and the
// engagement key lookup (three columns of pulse.events). The rest of this package's tests run the same
// statements as the same identity through the real lanes, spool and drain.
func TestIngestIdentityRunsTheWholeIngestPath(t *testing.T) {
	env := requireCH(t)
	ctx := context.Background()
	w := ingestSchemas(t, env)
	site := identitySite(t, env)
	now := time.Now()

	shadow := openWriter(t, env, env.addr)
	if err := shadow.Insert(ctx, TargetShadow, NewBatch(rowsOf(newEvents(site, 2)), now)); err != nil {
		t.Fatalf("the shadow's insert and markers as the ingest identity: %v", err)
	}
	events := cutEvents(site, 3)
	if err := w.Insert(ctx, TargetEvents, NewBatch(rowsOf(events), now)); err != nil {
		t.Fatalf("the cut's insert into pulse.events and its markers as the ingest identity: %v", err)
	}
	eng := []EngagementRow{{SiteID: site, EventID: events[0].ID, EventTSMicros: pgMicros(events[0].Timestamp), Duration: fp64(7)}}
	if err := w.Insert(ctx, TargetEngagement, NewEngagementBatch(eng, now)); err != nil {
		t.Fatalf("the engagement insert and its after-markers as the ingest identity: %v", err)
	}
	if err := w.WriteState(ctx, State{Target: TargetEvents, Pod: "identity-" + site[:8], AckedThrough: now, Live: false, UpdatedAt: now}); err != nil {
		t.Fatalf("the freshness row as the ingest identity: %v", err)
	}
	keys, err := w.LookupEventKeys(ctx, idsOf(events))
	if err != nil {
		t.Fatalf("the engagement key lookup as the ingest identity: %v", err)
	}
	if len(keys) != len(events) {
		t.Fatalf("the key lookup resolved %d of %d events", len(keys), len(events))
	}
}

// TestIngestIdentityIsRefusedEveryMaintenanceStatement: each maintenance path, run through its real
// code as pulse_ingest, is refused ACCESS_DENIED — the event store's deletions (internal/eventstore:
// retention, whole-site deletion; the reset and the rewrite need the same ALTER/SELECT), the
// page_daily and funnel_daily writers (internal/analytics/chwriter) — and so is every read or mutation
// of a table the ingest identity only inserts into.
//
// Mutation check: grant pulse_ingest a maintenance privilege in cdc-test.yml (ALTER UPDATE on
// pulse.events, ALTER DELETE on it, SELECT on all of pulse.events, anything on page_daily,
// event_engagement's ALTER, the ds_* state tables) and this fails.
func TestIngestIdentityIsRefusedEveryMaintenanceStatement(t *testing.T) {
	env := requireCH(t)
	ctx := context.Background()
	w := ingestSchemas(t, env)
	site := identitySite(t, env)
	// One real row of the site, so every deletion reaches its mutation.
	if err := w.Insert(ctx, TargetEvents, NewBatch(rowsOf(cutEvents(site, 1)), time.Now())); err != nil {
		t.Fatalf("seed as the ingest identity: %v", err)
	}

	store := eventstore.New(openConnAs(t, env.addr, env.user, env.pass))
	_, err := store.DeleteSiteEvents(ctx, site, heldLock)
	wantAccessDenied(t, "eventstore whole-site deletion as the ingest identity", err)
	_, err = store.DeleteSiteEventsBefore(ctx, site, time.Now().Add(time.Hour), heldLock)
	wantAccessDenied(t, "eventstore retention deletion as the ingest identity", err)
	_, err = store.SiteIDs(ctx)
	if err == nil {
		// SiteIDs reads site_id only, which the key lookup may read; its second half reads
		// event_engagement, which the ingest identity may not.
		t.Error("eventstore orphan listing as the ingest identity succeeded; event_engagement is not readable to it")
	} else {
		wantAccessDenied(t, "eventstore orphan listing as the ingest identity", err)
	}

	cw, err := chwriter.Open(chwriter.Config{Addr: []string{env.addr}, Database: "pulse", Username: env.user, Password: env.pass, DialTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cw.Close() })
	_, err = cw.WriteDay(ctx, site, time.Date(2003, 3, 3, 0, 0, 0, 0, time.UTC), 1, []database.PageDailyRow{{Path: "/a", Pageviews: 1, Visitors: 1}})
	wantAccessDenied(t, "the page_daily writer as the ingest identity", err)
	_, err = cw.DeleteFunnelDailySite(ctx, site)
	wantAccessDenied(t, "the funnel_daily reset as the ingest identity", err)

	conn := openConnAs(t, env.addr, env.user, env.pass)
	for what, q := range map[string]string{
		"an event column the key lookup does not read":          `SELECT path FROM pulse.events WHERE site_id = toUUID('` + site + `')`,
		"a whole-row read of pulse.events (the rewrite's)":      `SELECT * FROM pulse.events WHERE site_id = toUUID('` + site + `')`,
		"a lightweight delete of pulse.events":                  `DELETE FROM pulse.events WHERE site_id = toUUID('` + site + `')`,
		"an update of pulse.events (a conviction mark's shape)": `ALTER TABLE pulse.events UPDATE excluded = true WHERE site_id = toUUID('` + site + `')`,
		"a mutation of pulse.events":                            `ALTER TABLE pulse.events DELETE WHERE site_id = toUUID('` + site + `')`,
		"a read of event_engagement":                            `SELECT count() FROM pulse.event_engagement WHERE site_id = toUUID('` + site + `')`,
		"a mutation of event_engagement (the reset's)":          `ALTER TABLE pulse.event_engagement DELETE WHERE site_id = toUUID('` + site + `')`,
		"a read of ds_dirty (the state builder's)":              `SELECT count() FROM pulse.ds_dirty WHERE site_id = toUUID('` + site + `')`,
		"a mutation of ds_dirty":                                `ALTER TABLE pulse.ds_dirty DELETE WHERE site_id = toUUID('` + site + `')`,
		"a read of ingest_state (the readers' watermark)":       `SELECT count() FROM pulse.ingest_state`,
		"a read of events_shadow (the drift check's)":           `SELECT count() FROM pulse.events_shadow WHERE site_id = toUUID('` + site + `')`,
	} {
		wantAccessDenied(t, what+" as the ingest identity", conn.Exec(ctx, q))
	}
	// And nothing was changed: the deletions are refused at their first mutation, not merely somewhere
	// later (an eventstore deletion also counts event_engagement, which this identity may not read).
	if n := chCount(t, env, `SELECT count() FROM pulse.events FINAL WHERE site_id = toUUID(?)`, site); n != 1 {
		t.Errorf("the site's pulse.events rows after every refused deletion: %d; want the 1 seeded (the ingest identity deleted it)", n)
	}
}

// TestWriterIdentityIsRefusedTheIngestLanesOwnStatements: pulse_backend_writer, with its grants slimmed
// to maintenance, is refused every statement only the ingest lanes send — a lane's freshness row
// (pulse.ingest_state), the shadow's schema, insert and markers (events_shadow, ds_dirty_shadow) and
// the engagement lane's schema (CREATE TABLE event_engagement) — so a lane opened as the writer
// identity fails at once (the lane spools and counts the failure) instead of landing on the
// maintenance budget.
//
// Mutation check: give pulse_backend_writer back any of the removed grants in cdc-test.yml (INSERT or
// CREATE TABLE on events_shadow, ds_dirty_shadow or ingest_state; CREATE TABLE on event_engagement)
// and this fails.
func TestWriterIdentityIsRefusedTheIngestLanesOwnStatements(t *testing.T) {
	env := requireCH(t)
	ctx := context.Background()
	ingestSchemas(t, env)
	site := identitySite(t, env)
	now := time.Now()
	mw := maintenanceWriter(t, env)

	wantAccessDenied(t, "a freshness row as the writer identity",
		mw.WriteState(ctx, State{Target: TargetEvents, Pod: "identity-" + site[:8], AckedThrough: now, Live: true, UpdatedAt: now}))
	wantAccessDenied(t, "the shadow lane's insert as the writer identity",
		mw.Insert(ctx, TargetShadow, NewBatch(rowsOf(newEvents(site, 1)), now)))
	events := cutEvents(site, 1)
	wantAccessDenied(t, "the engagement lane's insert (its schema) as the writer identity",
		mw.Insert(ctx, TargetEngagement, NewEngagementBatch([]EngagementRow{{SiteID: site, EventID: events[0].ID, EventTSMicros: pgMicros(events[0].Timestamp), Duration: fp64(1)}}, now)))

	user := os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME")
	conn := openConnAs(t, env.addr, user, os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_PASSWORD"))
	for what, q := range map[string]string{
		"a raw freshness row":         `INSERT INTO pulse.ingest_state (target, pod, acked_through, live, updated_at) VALUES ('events', 'identity-test', now64(6), 0, now64(6))`,
		"a raw shadow row":            `INSERT INTO pulse.events_shadow (id, site_id, session_id, event_name, path, device_type, timestamp, _version, _deleted) VALUES (generateUUIDv4(), toUUID('` + site + `'), 's', 'pageview', '/', 'desktop', now64(6), 1, 0)`,
		"a raw shadow dirty marker":   `INSERT INTO pulse.ds_dirty_shadow (site_id, bucket, lsn) VALUES (toUUID('` + site + `'), toStartOfFifteenMinutes(now()), 1)`,
		"the ingest_state schema":     `CREATE TABLE IF NOT EXISTS pulse.ingest_state (target String) ENGINE = Memory`,
		"the event_engagement schema": `CREATE TABLE IF NOT EXISTS pulse.event_engagement (site_id UUID) ENGINE = Memory`,
	} {
		wantAccessDenied(t, what+" as the writer identity", conn.Exec(ctx, q))
	}
}
