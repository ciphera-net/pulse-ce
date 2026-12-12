package main

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/config"
)

// demoSiteBootError is the boot rule for DEMO_SITE_GENERATOR=on (PUL-34 PR 3b, an internal note
// 20-10-2026-pul34-pr3b-generator-plan.md §5): the generator writes the synthetic demo site into
// ClickHouse pulse.events and pulse.event_engagement through ingestch.Writer.InsertRows, as the WRITER
// identity, on the ingest cut, so it refuses to start unless both exist. With the flag off it is nil
// whatever else is configured, which is every environment today.
//
//   - The cut (INGEST_TARGET=clickhouse): ClickHouse is the system of record only there. Without it the
//     events the pages read are Postgres `events`, which the generator never writes, so "on" would fill
//     the ClickHouse side of a site whose readers look elsewhere.
//   - The writer identity (CLICKHOUSE_WRITER_USERNAME, with CLICKHOUSE_ADDR): InsertRows runs on its own
//     connection as pulse_backend_writer, never on the ingest identity (the hot path's budget, whose
//     exhaustion refused real ingest on 11-10-2026), and there is no fallback to it.
//
// Staging's manifest (OPS-26) gives it both: ClickHouse and Redis sidecars on the pod's own loopback,
// empty at every start, so where staging runs that shape this rule does not stop the flag. Set there, the
// generator would write the synthetic site into that sidecar and nowhere else: production's
// clickhouse-0 admits no staging pod. The staging manifest leaves the flag unset.
// Both findings are reported together, so one boot log line names everything to fix.
//
// This is cmd/server's rule and not config.Load's, deliberately: cmd/migrate and the operator tools also
// call Load, and a flag meant for the server must not stop a migration.
func demoSiteBootError(cfg *config.Config, ingestCut bool) error {
	if !cfg.DemoSiteGenerator {
		return nil
	}
	var missing []string
	if !ingestCut {
		missing = append(missing, "INGEST_TARGET=clickhouse (the ingest cut: ClickHouse is the system of record only there)")
	}
	if cfg.ClickHouseWriterUsername == "" || cfg.ClickHouseAddr == "" {
		missing = append(missing, "CLICKHOUSE_WRITER_USERNAME with CLICKHOUSE_ADDR (the generator writes as the writer identity, with no fallback to the ingest identity)")
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("DEMO_SITE_GENERATOR=on needs %s", strings.Join(missing, " and "))
}
