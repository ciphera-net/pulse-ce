// Package eventstoretest is test-only plumbing for the packages that switch between the two systems
// of record (internal/reprocess, internal/retention): a Store connected as the write identity, an
// admin connection for fixtures, and Install, which makes ClickHouse the system of record for one
// test. Nothing outside _test.go files imports it.
package eventstoretest

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/eventstore"
)

func open(t *testing.T, user, password string) chdriver.Conn {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping a test that needs ClickHouse as the system of record")
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{addr},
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

// Admin is the fixture connection (CLICKHOUSE_TEST_WRITER_*).
func Admin(t *testing.T) chdriver.Conn {
	t.Helper()
	return open(t, os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD"))
}

// Install makes ClickHouse the system of record for the rest of the test, connected as the write
// identity (CLICKHOUSE_TEST_EVENTSTORE_WRITER_*; never the admin login, which would hide a missing
// grant), and restores Postgres when the test ends.
func Install(t *testing.T) *eventstore.Store {
	t.Helper()
	u := os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME")
	if u == "" {
		if os.Getenv("TEST_CLICKHOUSE_ADDR") == "" {
			t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping a test that needs ClickHouse as the system of record")
		}
		t.Fatal("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME is unset: these tests must run as the write identity")
	}
	s := eventstore.New(open(t, u, os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_PASSWORD")))
	eventstore.SetTarget(s)
	t.Cleanup(func() { eventstore.SetTarget(nil) })
	return s
}

// CleanupSite removes a site's pulse.events rows and dirty markers when the test ends.
func CleanupSite(t *testing.T, siteID string) {
	t.Helper()
	conn := Admin(t)
	t.Cleanup(func() {
		ctx := context.Background()
		_ = conn.Exec(ctx, `ALTER TABLE pulse.events DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", siteID))
		_ = conn.Exec(ctx, `ALTER TABLE pulse.ds_dirty DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", siteID))
	})
}

// SeedRow inserts one pageview row into pulse.events with a CDC-domain version and returns its id.
func SeedRow(t *testing.T, siteID, path string, ts time.Time) string {
	t.Helper()
	id := uuid.NewString()
	b, err := Admin(t).PrepareBatch(context.Background(), `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, excluded, device_type, timestamp, _version, _deleted)`)
	if err != nil {
		t.Fatalf("prepare seed: %v", err)
	}
	if err := b.Append(uuid.MustParse(id), uuid.MustParse(siteID), uuid.NewString(), "pageview", path, false, "desktop", ts, uint64(1_500_000_000_000), uint8(0)); err != nil {
		t.Fatalf("append seed: %v", err)
	}
	if err := b.Send(); err != nil {
		t.Fatalf("send seed: %v", err)
	}
	return id
}

// Path returns the row's current path as every reader sees it (FINAL), or ok=false when no visible
// row has that id.
func Path(t *testing.T, siteID, id string) (path string, ok bool) {
	t.Helper()
	rows, err := Admin(t).Query(context.Background(), `SELECT path FROM pulse.events FINAL WHERE site_id = {s:UUID} AND id = {id:UUID}`,
		clickhouse.Named("s", siteID), clickhouse.Named("id", id))
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return "", false
	}
	if err := rows.Scan(&path); err != nil {
		t.Fatalf("scan row: %v", err)
	}
	return path, true
}
