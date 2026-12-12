package chdash

import (
	"context"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/cdc/precut"
)

// TestDayStateVerdictsReadTheIngestWatermarkAfterTheCut (Phase 4 step 7, step 8): a client opened as
// production opens it (no PreCutWatermark) judges per-day state against the ingest writer's watermark,
// in the domain the builder builds in — lsn = acked_through in nanoseconds, commit time =
// acked_through — and only a client given a pre-cut fixture reader reads anything else. Mutations:
// daystateWatermark ignoring the reader, or a default that reads another watermark, fail here.
func TestDayStateVerdictsReadTheIngestWatermarkAfterTheCut(t *testing.T) {
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping")
	}
	// The fixture row is written as the admin login: CLICKHOUSE_TEST_WRITER_* where a step sets it,
	// else CLICKHOUSE_USERNAME (daystate-equivalence runs this package as the admin login itself).
	adminUser, adminPass := os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	if adminUser == "" {
		adminUser, adminPass = os.Getenv("CLICKHOUSE_USERNAME"), os.Getenv("CLICKHOUSE_PASSWORD")
	}
	ctx := context.Background()
	admin, err := chdriver.Open(&chdriver.Options{Addr: []string{addr},
		Auth: chdriver.Auth{Database: "pulse", Username: adminUser, Password: adminPass}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.Exec(ctx, `CREATE TABLE IF NOT EXISTS pulse.ingest_state (target LowCardinality(String), pod String,
		acked_through DateTime64(9, 'UTC'), live UInt8, updated_at DateTime64(9, 'UTC'))
		ENGINE = ReplacingMergeTree(updated_at) ORDER BY (target, pod) TTL toDateTime(updated_at) + INTERVAL 1 DAY`); err != nil {
		t.Fatal(err)
	}
	pod := "chdash-cut-" + uuid.NewString()[:8]
	acked := time.Date(2001, 2, 3, 4, 5, 6, 789_000_123, time.UTC)
	write := func(live uint8) {
		if err := admin.Exec(ctx, `INSERT INTO pulse.ingest_state (target, pod, acked_through, live, updated_at)
			VALUES ('events', ?, toDateTime64('2001-02-03 04:05:06.789000123', 9, 'UTC'), ?, now64(9, 'UTC'))`,
			pod, live); err != nil {
			t.Fatal(err)
		}
	}
	write(1)
	t.Cleanup(func() { write(0) })

	open := func(preCut PreCutWatermark) *Client {
		c := Open(Config{Addr: []string{addr}, Database: "pulse",
			Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
			MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second, PreCutWatermark: preCut})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	lsn, commit, err := open(nil).daystateWatermark(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if lsn != uint64(acked.UnixNano()) || !commit.Equal(acked) {
		t.Fatalf("the default client's day-state watermark = (%d, %s); want (%d, %s): the ingest writer's, in nanoseconds", lsn, commit, acked.UnixNano(), acked)
	}
	if lsn, _, _ := open(precut.Watermark).daystateWatermark(ctx); lsn == uint64(acked.UnixNano()) {
		t.Fatal("a client given a pre-cut fixture reader read the ingest watermark")
	}
}
