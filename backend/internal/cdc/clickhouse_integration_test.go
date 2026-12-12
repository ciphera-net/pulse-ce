package cdc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ClickHouse-only tests: they need CDC_TEST_CLICKHOUSE_ADDR (a real clickhouse-server's
// native-protocol address) but NOT Postgres. They pin what the fixture loaders rely on: the schema
// applies idempotently, and the Writer's rows fold under ReplacingMergeTree FINAL as pulse-cdc's did
// (insert, update, delete, re-insert, replay).
//
// Run with, against the throwaway containers this programme's sessions use:
//
//	CDC_TEST_CLICKHOUSE_ADDR=127.0.0.1:19150 \
//	CDC_TEST_CLICKHOUSE_USER=cdc CDC_TEST_CLICKHOUSE_PASSWORD=cdcpass \
//	go test ./internal/cdc/ -run TestCH -v

func testClickHouseAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("CDC_TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("CDC_TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse-backed cdc test")
	}
	return addr
}

func randSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return hex.EncodeToString(b)
}

// newTestClickHouse opens a connection to a freshly created, uniquely named
// database on the test ClickHouse server, applies the schema, and registers
// cleanup (drop the database) via t.Cleanup — so tests never share state and
// never need manual teardown.
func newTestClickHouse(t *testing.T) *ClickHouse {
	t.Helper()
	cfg := &Config{
		ClickHouseAddr:     testClickHouseAddr(t),
		ClickHouseUser:     envDefault("CDC_TEST_CLICKHOUSE_USER", "default"),
		ClickHousePassword: os.Getenv("CDC_TEST_CLICKHOUSE_PASSWORD"),
		ClickHouseDatabase: "cdc_test_" + randSuffix(t),
	}
	ctx := context.Background()
	ch, err := ConnectClickHouse(ctx, cfg)
	if err != nil {
		t.Fatalf("ConnectClickHouse: %v", err)
	}
	if err := ch.ApplySchema(ctx); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	t.Cleanup(func() {
		_ = ch.conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+cfg.ClickHouseDatabase)
		_ = ch.Close()
	})
	return ch
}

func envDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// baseValues returns a full, valid Columns-ordered value slice for one
// synthetic row, with every nullable column nil except where overridden —
// callers mutate the few columns a test cares about.
func baseValues(id, siteID string, ts time.Time) []any {
	v := make([]any, len(Columns))
	for i, c := range Columns {
		switch c.Name {
		case "id":
			v[i] = id
		case "site_id":
			v[i] = siteID
		case "session_id":
			v[i] = "s1"
		case "event_name":
			v[i] = "pageview"
		case "path":
			v[i] = "/"
		case "device_type":
			v[i] = "desktop"
		case "timestamp":
			v[i] = ts
		case "created_at":
			v[i] = ts
		case "excluded":
			v[i] = false
		default:
			v[i] = nil
		}
	}
	return v
}

func countFinal(t *testing.T, ch *ClickHouse, siteID string) int {
	t.Helper()
	var n uint64
	if err := ch.conn.QueryRow(context.Background(),
		"SELECT count() FROM events FINAL WHERE site_id = ? AND _deleted = 0", siteID,
	).Scan(&n); err != nil {
		t.Fatalf("countFinal: %v", err)
	}
	return int(n)
}

func TestCHWriterInsertUpdateDeleteReinsert(t *testing.T) {
	ch := newTestClickHouse(t)
	w := NewWriter(ch)
	ctx := context.Background()

	id := uuid.NewString()
	siteID := uuid.NewString()
	ts := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	// v1: insert
	v1 := baseValues(id, siteID, ts)
	if err := w.Flush(ctx, []Row{{Values: v1, Version: 1, Deleted: 0, Op: "insert"}}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if got := countFinal(t, ch, siteID); got != 1 {
		t.Fatalf("after insert: FINAL count = %d, want 1", got)
	}

	// v2: update (duration set)
	v2 := baseValues(id, siteID, ts)
	durIdx := colIndex(t, "duration")
	v2[durIdx] = 5.5
	if err := w.Flush(ctx, []Row{{Values: v2, Version: 2, Deleted: 0, Op: "update"}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := countFinal(t, ch, siteID); got != 1 {
		t.Fatalf("after update: FINAL count = %d, want 1 (not duplicated)", got)
	}
	if d := finalDuration(t, ch, id); d != 5.5 {
		t.Errorf("duration after update = %v, want 5.5", d)
	}

	// v3: delete (tombstone)
	tomb := make([]any, len(Columns))
	for i, c := range Columns {
		switch c.Name {
		case "id":
			tomb[i] = id
		case "site_id":
			tomb[i] = siteID
		case "timestamp":
			tomb[i] = ts
		default:
			tomb[i] = nil
		}
	}
	if err := w.Flush(ctx, []Row{{Values: tomb, Version: 3, Deleted: 1, Op: "delete"}}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := countFinal(t, ch, siteID); got != 0 {
		t.Fatalf("after delete: FINAL count = %d, want 0", got)
	}

	// v4: re-insert of the SAME id+timestamp (quarantine-restore shape)
	v4 := baseValues(id, siteID, ts)
	v4[durIdx] = 9.0
	if err := w.Flush(ctx, []Row{{Values: v4, Version: 4, Deleted: 0, Op: "insert"}}); err != nil {
		t.Fatalf("re-insert: %v", err)
	}
	if got := countFinal(t, ch, siteID); got != 1 {
		t.Fatalf("after re-insert: FINAL count = %d, want 1", got)
	}
	if d := finalDuration(t, ch, id); d != 9.0 {
		t.Errorf("duration after re-insert = %v, want 9.0", d)
	}
}

// TestCHReplayIsIdempotent pins the property crash/restart recovery depends
// on: applying the exact same batch (same _version) twice must not change the
// FINAL row count or content — a crash between ClickHouse accepting a batch
// and Postgres confirming it replays that batch, and replay must be a no-op.
func TestCHReplayIsIdempotent(t *testing.T) {
	ch := newTestClickHouse(t)
	w := NewWriter(ch)
	ctx := context.Background()

	id := uuid.NewString()
	siteID := uuid.NewString()
	ts := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	values := baseValues(id, siteID, ts)
	row := Row{Values: values, Version: 1, Deleted: 0, Op: "insert"}

	if err := w.Flush(ctx, []Row{row}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if err := w.Flush(ctx, []Row{row}); err != nil {
		t.Fatalf("replayed apply: %v", err)
	}
	if got := countFinal(t, ch, siteID); got != 1 {
		t.Fatalf("after replaying the same batch: FINAL count = %d, want 1", got)
	}
}

func TestCHApplySchemaIsIdempotent(t *testing.T) {
	ch := newTestClickHouse(t)
	// newTestClickHouse already applied it once; applying again must not error.
	if err := ch.ApplySchema(context.Background()); err != nil {
		t.Fatalf("second ApplySchema: %v", err)
	}
}

func colIndex(t *testing.T, name string) int {
	t.Helper()
	for i, c := range Columns {
		if c.Name == name {
			return i
		}
	}
	t.Fatalf("column %q not in the registry", name)
	return -1
}

// finalDuration is the row's duration as FINAL reads it.
func finalDuration(t *testing.T, ch *ClickHouse, id string) float64 {
	t.Helper()
	var d *float64
	if err := ch.conn.QueryRow(context.Background(), "SELECT duration FROM events FINAL WHERE id = ? AND _deleted = 0", id).Scan(&d); err != nil {
		t.Fatalf("read duration: %v", err)
	}
	if d == nil {
		return 0
	}
	return *d
}
