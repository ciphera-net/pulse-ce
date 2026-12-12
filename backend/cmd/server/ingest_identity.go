package main

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/ingestch"
)

// ─── The ingest hot path's own ClickHouse identity (design §4A.14, "the ingest identity") ────────
//
// pulse-backend writes ClickHouse as TWO identities, each with its own memory budget:
//
//   - the ingest identity (CLICKHOUSE_INGEST_*, pulse_ingest): internal/ingestch's lanes — the event
//     and engagement inserts, their dirty markers, the per-pod freshness row (pulse.ingest_state), the
//     spool drain's re-inserts — and the engagement key lookup by id. Nothing else.
//   - the writer identity (CLICKHOUSE_WRITER_*, pulse_backend_writer): everything else pulse-backend
//     writes — page_daily, funnel_daily, Journeys, the imported mirror, the page-rule rewrite and the
//     deletions (internal/eventstore), the site reset, retention and the deletion worker.
//
// On 11-10-2026 at 18:42 UTC the writer identity's per-user memory budget ran out under evening load
// once the engagement dual write had joined it, and page_daily reads were refused. Under the cut every
// event insert would also run on that budget, so a heavy rollup, rewrite, deletion or reset could
// starve ingestion, and ingestion the rollups. Each side now has its own.

// ingestFlagsOn names the settings that put the ingest lanes to work (INGEST_TARGET=clickhouse forces
// INGEST_ENGAGEMENT on in config.ApplyIngestCut, so it is named alone).
func ingestFlagsOn(cfg *config.Config) []string {
	var on []string
	if cfg.IngestTarget == config.IngestTargetClickHouse {
		on = append(on, "INGEST_TARGET=clickhouse")
	} else if cfg.IngestEngagement {
		on = append(on, "INGEST_ENGAGEMENT=on")
	}
	if cfg.IngestShadow {
		on = append(on, "INGEST_SHADOW=on")
	}
	return on
}

// ingestIdentityBootError is the boot rule: when INGEST_SHADOW=on, INGEST_ENGAGEMENT=on or
// INGEST_TARGET=clickhouse, the ingest identity must be configured, and must not be the writer
// identity. There is NO fallback to CLICKHOUSE_WRITER_*: a silent fallback would put ingestion back on
// the writer's shared budget, the exact failure this identity exists to end. With none of the three
// on, the ingest identity is optional (and unused).
//
// The Community Edition runs on ONE login (config.oneClickHouseLogin fills both pairs with
// CLICKHOUSE_USERNAME's), so there the two may be the same: an install's one ClickHouse has no per-user
// budgets for the split to protect. It still needs the ingest pair to be set, which the default does.
func ingestIdentityBootError(cfg *config.Config) error {
	on := ingestFlagsOn(cfg)
	if len(on) == 0 {
		return nil
	}
	if cfg.ClickHouseIngestUsername == "" {
		return fmt.Errorf("%s writes ClickHouse as the ingest identity, but CLICKHOUSE_INGEST_USERNAME / CLICKHOUSE_INGEST_PASSWORD are unset "+
			"(no fallback to CLICKHOUSE_WRITER_*: ingestion would share the writer identity's memory budget again)", strings.Join(on, ", "))
	}
	if cfg.ClickHouseIngestUsername == cfg.ClickHouseWriterUsername && !edition.IsCommunity() {
		return fmt.Errorf("CLICKHOUSE_INGEST_USERNAME is the writer identity (%s): the ingest lanes need their own ClickHouse user and memory budget, "+
			"set CLICKHOUSE_INGEST_USERNAME / CLICKHOUSE_INGEST_PASSWORD to it", cfg.ClickHouseIngestUsername)
	}
	return nil
}

func clickHouseAddrs(cfg *config.Config) []string { return strings.Split(cfg.ClickHouseAddr, ",") }

// ingestWriterConfig is the connection of every ingest lane (shadow, events, engagement), their
// freshness rows and the engagement key lookup: the INGEST identity.
func ingestWriterConfig(cfg *config.Config, cut bool) ingestch.WriterConfig {
	return ingestch.WriterConfig{
		Addr:        clickHouseAddrs(cfg),
		Database:    cfg.ClickHouseDatabase,
		Username:    cfg.ClickHouseIngestUsername,
		Password:    cfg.ClickHouseIngestPassword,
		DialTimeout: cfg.ClickHouseDialTimeout,
		Cut:         cut,
	}
}

// demoSiteWriterConfig is the demo site's generator's connection (internal/demosite, PUL-34 PR 3b,
// ingestch.Writer.InsertRows): the WRITER identity, opened only with DEMO_SITE_GENERATOR=on. Its own
// pool, so a year of backfill never queues behind ingest, and never on the ingest budget. Two connections: the worker writes one call at a time.
func demoSiteWriterConfig(cfg *config.Config) ingestch.WriterConfig {
	return ingestch.WriterConfig{
		Addr:         clickHouseAddrs(cfg),
		Database:     cfg.ClickHouseDatabase,
		Username:     cfg.ClickHouseWriterUsername,
		Password:     cfg.ClickHouseWriterPassword,
		DialTimeout:  cfg.ClickHouseDialTimeout,
		MaxOpenConns: 2,
		Cut:          true,
	}
}

// eventStoreConfig is the page-rule rewrite's and the deletion primitive's connection under the cut
// (internal/eventstore: rewrites, retention, whole-site deletions, site resets, the deletion worker):
// the WRITER identity.
func eventStoreConfig(cfg *config.Config) eventstore.Config {
	return eventstore.Config{
		Addr:        clickHouseAddrs(cfg),
		Database:    cfg.ClickHouseDatabase,
		Username:    cfg.ClickHouseWriterUsername,
		Password:    cfg.ClickHouseWriterPassword,
		DialTimeout: cfg.ClickHouseDialTimeout,
	}
}
