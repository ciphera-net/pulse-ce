package eventstore_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// The ClickHouse tests run in CI's chdash-equivalence step (.woodpecker/cdc-test.yml), where pulse.events
// and pulse.ds_dirty exist (pulse-cdc's schema, applied by that step) and pulse_backend_writer holds the
// grants this package documents. The Store under test connects as that identity
// (CLICKHOUSE_TEST_EVENTSTORE_WRITER_*), never the admin user, so a statement the grants do not cover
// fails here first. Fixtures and assertions use the admin login (CLICKHOUSE_TEST_WRITER_*).

func chAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse eventstore test")
	}
	return addr
}

func openConn(t *testing.T, user, password string) chdriver.Conn {
	t.Helper()
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{chAddr(t)},
		Auth: clickhouse.Auth{Database: "pulse", Username: user, Password: password},
	})
	if err != nil {
		t.Fatalf("open clickhouse as %s: %v", user, err)
	}
	if err := conn.Ping(context.Background()); err != nil {
		t.Fatalf("ping clickhouse as %s: %v", user, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func adminConn(t *testing.T) chdriver.Conn {
	t.Helper()
	return openConn(t, os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD"))
}

// writerStore is the Store as production runs it: the write identity. The test refuses to fall back to
// the admin login — a pass as admin proves nothing about the grants.
func writerStore(t *testing.T) *eventstore.Store {
	t.Helper()
	chAddr(t) // skips without ClickHouse
	u := os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME")
	if u == "" {
		t.Fatal("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME is unset: the eventstore tests must run as the write identity")
	}
	return eventstore.New(openConn(t, u, os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_PASSWORD")))
}

type ev struct {
	id        string
	ts        time.Time
	path      string
	rawPath   *string
	excluded  *bool
	version   uint64
	deleted   uint8
	session   string
	country   string
	duration  float64
	verdictID *string
}

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }

func newSite(t *testing.T) string {
	t.Helper()
	site := uuid.NewString()
	t.Cleanup(func() {
		conn := adminConn(t)
		ctx := context.Background()
		_ = conn.Exec(ctx, `ALTER TABLE pulse.events DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", site))
		_ = conn.Exec(ctx, `ALTER TABLE pulse.ds_dirty DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", site))
	})
	return site
}

func seed(t *testing.T, site string, evs ...ev) {
	t.Helper()
	conn := adminConn(t)
	ctx := context.Background()
	b, err := conn.PrepareBatch(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, raw_path, excluded, device_type, country, timestamp, duration, cerberus_verdict_id, _version, _deleted)`)
	if err != nil {
		t.Fatalf("prepare seed: %v", err)
	}
	for _, e := range evs {
		var verdict *uuid.UUID
		if e.verdictID != nil {
			u := uuid.MustParse(*e.verdictID)
			verdict = &u
		}
		country := e.country
		if err := b.Append(uuid.MustParse(e.id), uuid.MustParse(site), e.session, "pageview", e.path, e.rawPath, e.excluded, "desktop", &country, e.ts, &e.duration, verdict, e.version, e.deleted); err != nil {
			t.Fatalf("append seed: %v", err)
		}
	}
	if err := b.Send(); err != nil {
		t.Fatalf("send seed: %v", err)
	}
}

type row struct {
	path     string
	rawPath  *string
	excluded *bool
	version  uint64
	rest     uint64 // a hash of every other column
}

// finalRows reads the site's rows as every reader does (FINAL), keyed by id.
func finalRows(t *testing.T, site string) map[string]row {
	t.Helper()
	rows, err := adminConn(t).Query(context.Background(), `
		SELECT toString(id), path, raw_path, excluded, _version,
		       sipHash64(tuple(* EXCEPT (path, raw_path, excluded, _version)))
		FROM pulse.events FINAL WHERE site_id = {s:UUID}`, clickhouse.Named("s", site))
	if err != nil {
		t.Fatalf("read final rows: %v", err)
	}
	defer rows.Close()
	out := map[string]row{}
	for rows.Next() {
		var id string
		var r row
		if err := rows.Scan(&id, &r.path, &r.rawPath, &r.excluded, &r.version, &r.rest); err != nil {
			t.Fatalf("scan final row: %v", err)
		}
		out[id] = r
	}
	return out
}

func countVersions(t *testing.T, site string) uint64 {
	t.Helper()
	var n uint64
	if err := adminConn(t).QueryRow(context.Background(), `SELECT count() FROM pulse.events WHERE site_id = {s:UUID}`, clickhouse.Named("s", site)).Scan(&n); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	return n
}

type marker struct {
	bucket time.Time
	lsn    uint64
}

func markers(t *testing.T, site string) []marker {
	t.Helper()
	rows, err := adminConn(t).Query(context.Background(), `SELECT bucket, max(lsn) FROM pulse.ds_dirty WHERE site_id = {s:UUID} GROUP BY bucket ORDER BY bucket`, clickhouse.Named("s", site))
	if err != nil {
		t.Fatalf("read markers: %v", err)
	}
	defer rows.Close()
	var out []marker
	for rows.Next() {
		var m marker
		if err := rows.Scan(&m.bucket, &m.lsn); err != nil {
			t.Fatalf("scan marker: %v", err)
		}
		out = append(out, m)
	}
	return out
}

func mutationsOn(t *testing.T, site string) uint64 {
	t.Helper()
	var n uint64
	if err := adminConn(t).QueryRow(context.Background(), `SELECT count() FROM system.mutations WHERE database = 'pulse' AND table = 'events' AND position(command, {s:String}) > 0`, clickhouse.Named("s", site)).Scan(&n); err != nil {
		t.Fatalf("count mutations: %v", err)
	}
	return n
}

func short(s string) string { return strings.SplitN(s, "-", 2)[0] }

// noLock stands in for the site's events lock where a test does not exercise it (the lock itself is
// tested in internal/reprocess and internal/retention against Postgres).
func noLock(ctx context.Context, fn func(ctx context.Context) error) error { return fn(ctx) }
