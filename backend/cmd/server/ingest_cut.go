package main

import (
	"strings"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ingestCutProblems lists every setting that contradicts INGEST_TARGET=clickhouse (Phase 4 step 7,
// design §4A.14). After the cut Postgres `events` receives nothing, so anything still reading or
// convicting through it would be served from a table frozen at the cut; each is refused at boot
// instead, so the cut is all or nothing. config.ApplyIngestCut has already refused the flag
// contradictions it can see (INGEST_SHADOW, INGEST_ENGAGEMENT, CH_ENGAGEMENT_READ); the read
// surfaces are checked where they are resolved (cmd/server main).
func ingestCutProblems(cfg *config.Config) []string {
	var out []string
	if cfg.DashboardEngine != "clickhouse" {
		out = append(out, "DASHBOARD_ENGINE must be clickhouse (got "+quoteOrUnset(cfg.DashboardEngine)+"): the Postgres dashboard engine reads `events`")
	}
	if strings.TrimSpace(cfg.DashboardEngineSites) != "" {
		out = append(out, "DASHBOARD_ENGINE_SITES must be empty: a site outside the allowlist is served by the Postgres engine, which reads `events`")
	}
	if cfg.TodaySinglePass != "" && cfg.TodaySinglePass != "off" {
		out = append(out, "TODAY_SINGLE_PASS must be off (got "+quoteOrUnset(cfg.TodaySinglePass)+"): the single pass reads `events`")
	}
	if !cfg.CHReadsEnabled {
		out = append(out, "CH_READS must be on: its kill switch sends every read surface to Postgres `events`")
	}
	if cfg.CerberusHoldsVisibilityOff {
		out = append(out, "CERBERUS_HOLDS_VISIBILITY must not be off: off hides only the per-row mark, and after the cut a conviction marks no row (the hold is the conviction), so every session convicted since the cut would be counted")
	}
	if cfg.ClickHouseAddr == "" || cfg.ClickHouseWriterUsername == "" {
		out = append(out, "CLICKHOUSE_ADDR and CLICKHOUSE_WRITER_USERNAME are required: page-rule rewrites, deletions, site resets and quarantine restores act on pulse.events as the writer identity")
	}
	return out
}

// ingestCutRollupWriterProblems lists what the rollup writer needs under the cut when it runs
// (ROLLUP_WRITER_ENABLED; production runs it). It keeps running after the cut for the funnels kind
// (pulse.funnel_daily, every saved-funnel view's stored days): without it a post-cut closed day is
// never confirmed, and a pre-cut day a conviction, a restore or a page-rule rewrite dirties keeps its
// stale numbers forever, because the readers serve a confirmed day dirty or not. What it must not do
// is read Postgres `events`, frozen at the cut:
//   - its site discovery reads ClickHouse only with CH_READ_ROLLUP_DISCOVERY on;
//   - the funnels kind's day read reads ClickHouse only with CH_READ_FUNNEL_DAILY on.
//
// The funnels kind is the only kind there is: the dashboard kind, whose day read was the other
// reader of `events`, no longer exists (dashboard_daily was retired, migration 242), so there is
// nothing to retire at boot and no kind to refuse. The conviction-driven dirty marks need no flag:
// their spans come from ClickHouse once the hold is the conviction (database.ConvictionChangedSpans),
// which the cut installs. The every-surface check (ingestCutSurfacesNotOn) already requires both
// surfaces on; naming them here keeps the writer's own requirement true if that check ever changes,
// and says why.
func ingestCutRollupWriterProblems(enabled bool, modes map[string]config.CHReadMode) []string {
	if !enabled {
		return nil
	}
	var out []string
	for _, s := range []struct{ surface, why string }{
		{database.CHRollupDiscoverySurface, "the rollup writer's site discovery would probe Postgres `events`, find no site after the cut and confirm no funnel day"},
		{database.CHFunnelDailySurface, "the funnels kind's day read would read Postgres `events`"},
	} {
		if modes[s.surface] != config.CHReadOn {
			out = append(out, chread.SurfaceEnvVar(s.surface)+" must be on while ROLLUP_WRITER_ENABLED is (got "+quoteOrUnset(string(modes[s.surface]))+"): "+s.why)
		}
	}
	return out
}

func quoteOrUnset(v string) string {
	if v == "" {
		return "unset"
	}
	return `"` + v + `"`
}

// clickHouseWithoutTheCutProblems lists what reads ClickHouse with INGEST_TARGET not clickhouse (Phase 4
// §4A.15). pulse-cdc, which copied Postgres `events` into ClickHouse before the cut, is retired: such a
// process would serve a copy frozen at its retirement, and the only watermark left (the ingest
// writer's) does not move without the cut, so it refuses to start. With the cut, or with every read on
// Postgres (staging, local development), there is nothing to refuse. Without the cut cmd/server opens
// no dashboard ClickHouse client at all (main.go).
func clickHouseWithoutTheCutProblems(cfg *config.Config, ingestCut bool, known []string, modes map[string]config.CHReadMode) []string {
	if ingestCut {
		return nil
	}
	var out []string
	if cfg.DashboardEngine != "" && cfg.DashboardEngine != "postgres" {
		out = append(out, "DASHBOARD_ENGINE="+cfg.DashboardEngine+" needs INGEST_TARGET=clickhouse: pulse-cdc is retired, so nothing copies Postgres `events` into ClickHouse before the cut")
	}
	if cfg.DashboardCHDaystate != "" && cfg.DashboardCHDaystate != "off" {
		out = append(out, "DASHBOARD_CH_DAYSTATE="+cfg.DashboardCHDaystate+" needs INGEST_TARGET=clickhouse: the per-day state is built only at the ingest watermark (pulse-daystate refuses to start without the cut)")
	}
	if cfg.CHReadsEnabled {
		for _, surface := range known {
			if m := modes[surface]; m != "" && m != config.CHReadOff {
				out = append(out, chread.SurfaceEnvVar(surface)+"="+string(m)+" needs INGEST_TARGET=clickhouse: pulse-cdc is retired, so nothing copies Postgres `events` into ClickHouse before the cut")
			}
		}
	}
	return out
}

// ingestCutSurfacesNotOn lists every read surface that is not on, as `CH_READ_<SURFACE>=<mode>`: after
// the cut a surface off or in shadow is served from Postgres `events`, frozen at the cut.
func ingestCutSurfacesNotOn(known []string, modes map[string]config.CHReadMode) []string {
	var out []string
	for _, surface := range known {
		if modes[surface] != config.CHReadOn {
			out = append(out, chread.SurfaceEnvVar(surface)+"="+string(modes[surface]))
		}
	}
	return out
}
