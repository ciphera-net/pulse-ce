// Command clickhouse-schema creates the ClickHouse tables pulse-cdc used to create on every start —
// pulse.events, pulse.ds_dirty and pulse.conviction_holds (internal/cdc/schema.sql, every statement
// CREATE … IF NOT EXISTS) — and pulse.event_engagement, the engagement lane's table
// (internal/ingestch/engagement_schema.sql, applied by the lane's own ApplyTargetSchema). pulse-cdc's
// watermark table is not among them (Phase 4 step 8): nothing in production reads it. pulse-cdc was
// retired with Phase 4 §4A.15 (events are written to ClickHouse directly, holds by the session-holds
// carrier), so nothing in the running estate creates those tables any more: production has them; a
// fresh ClickHouse (CI, a disaster-recovery rebuild before its restore, a Community Edition install)
// gets them from here, as the admin login.
//
// event_engagement is here because readers start with the server: the engagement lane creates its
// table on its first pass, and on a fresh ClickHouse the bot filter's settle pass and the orphan sweep
// read it a few milliseconds before that, failing with code 60 (UNKNOWN_TABLE). Measured on a fresh
// Community Edition install, 08-12-2026; community_boot_test.go fails on that code since. pulse.ingest_state,
// the ingest lanes' freshness table, is here for the same reason: the server creates it when its writers
// start, and the path-cardinality job read it seconds earlier (the boot test, the same evening).
//
//	CLICKHOUSE_ADDR=clickhouse:9000 CLICKHOUSE_USER=cdc CLICKHOUSE_PASSWORD=… CLICKHOUSE_DATABASE=pulse \
//	  go run ./cmd/clickhouse-schema
//
// The database is created first if it does not exist. Exit code 0 = applied, 1 = failed.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/ingestch"
)

func main() { os.Exit(run(os.Getenv)) }

func run(getenv func(string) string) int {
	cfg := &cdc.Config{
		ClickHouseAddr:     getenv("CLICKHOUSE_ADDR"),
		ClickHouseUser:     getenv("CLICKHOUSE_USER"),
		ClickHousePassword: getenv("CLICKHOUSE_PASSWORD"),
		ClickHouseDatabase: getenv("CLICKHOUSE_DATABASE"),
	}
	if cfg.ClickHouseAddr == "" {
		fmt.Fprintln(os.Stderr, "CLICKHOUSE_ADDR is required")
		return 1
	}
	if cfg.ClickHouseDatabase == "" {
		cfg.ClickHouseDatabase = "pulse"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ch, err := cdc.ConnectClickHouse(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		return 1
	}
	defer ch.Close()
	if err := ch.ApplySchema(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "apply schema: %v\n", err)
		return 1
	}
	// * The engagement table, through the lane's own writer, so its DDL and its statement splitting
	// * have one home (internal/ingestch).
	w, err := ingestch.OpenWriter(ingestch.WriterConfig{
		Addr:         []string{cfg.ClickHouseAddr},
		Database:     cfg.ClickHouseDatabase,
		Username:     cfg.ClickHouseUser,
		Password:     cfg.ClickHousePassword,
		MaxOpenConns: 1,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "open the engagement writer: %v\n", err)
		return 1
	}
	defer w.Close()
	if err := w.ApplyTargetSchema(ctx, ingestch.TargetEngagement); err != nil {
		fmt.Fprintf(os.Stderr, "apply the engagement schema: %v\n", err)
		return 1
	}
	// * The ingest lanes' freshness table (pulse.ingest_state): the server creates it when its writers start, and the
	// * path-cardinality job read it seconds earlier on a fresh install (code 60, measured 08-12-2026).
	if err := w.ApplyStateSchema(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "apply the ingest state schema: %v\n", err)
		return 1
	}
	fmt.Printf("applied the ClickHouse schema to %s\n", cfg.ClickHouseDatabase)
	return 0
}
