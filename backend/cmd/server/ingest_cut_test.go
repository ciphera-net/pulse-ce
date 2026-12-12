package main

import (
	"os"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestIngestCutRefusesEverySettingThatWouldReadFrozenPostgres (Phase 4 step 7): the cut is all or
// nothing — a Postgres dashboard engine, the read kill switch, holds visibility off, or no writer
// identity each refuse to start.
func TestIngestCutRefusesEverySettingThatWouldReadFrozenPostgres(t *testing.T) {
	ok := func() *config.Config {
		return &config.Config{DashboardEngine: "clickhouse", CHReadsEnabled: true,
			ClickHouseAddr: "ch:9000", ClickHouseWriterUsername: "pulse_backend_writer"}
	}
	if p := ingestCutProblems(ok()); len(p) != 0 {
		t.Fatalf("a consistent configuration was refused: %v", p)
	}
	for _, tc := range []struct {
		name string
		mod  func(c *config.Config)
		want string
	}{
		{"postgres engine", func(c *config.Config) { c.DashboardEngine = "postgres" }, "DASHBOARD_ENGINE"},
		{"shadow engine", func(c *config.Config) { c.DashboardEngine = "shadow" }, "DASHBOARD_ENGINE"},
		{"kill switch", func(c *config.Config) { c.CHReadsEnabled = false }, "CH_READS"},
		{"holds visibility off", func(c *config.Config) { c.CerberusHoldsVisibilityOff = true }, "CERBERUS_HOLDS_VISIBILITY"},
		{"no writer", func(c *config.Config) { c.ClickHouseWriterUsername = "" }, "CLICKHOUSE_WRITER_USERNAME"},
	} {
		c := ok()
		tc.mod(c)
		p := ingestCutProblems(c)
		if len(p) != 1 || !strings.Contains(p[0], tc.want) {
			t.Errorf("%s: problems %v; want one naming %s", tc.name, p, tc.want)
		}
	}
}

// TestMainOpensTheDashboardReaderOnlyUnderTheCut (Phase 4 step 8): the dashboard engine's ClickHouse
// client, and since PUL-96 the jobs pool's and Cerberus's, are opened only with the cut, from one
// configuration (dashboardCHConfig, which differs only in its pools), and with chdash's only production
// watermark (the ingest writer's): no pre-cut fixture reader. Without the cut nothing is opened, so
// nothing can wait on a watermark that never moves.
//
// Mutation: open any on the old condition (DASHBOARD_ENGINE or DASHBOARD_CH_DAYSTATE), open a fourth,
// or pass a PreCutWatermark, and this fails.
func TestMainOpensTheDashboardReaderOnlyUnderTheCut(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if !strings.Contains(s, "\tif ingestCut {\n\t\tchEngineClient = chdash.Open(dashboardCHConfig(cfg, cfg.ClickHouseMaxOpenConns, cfg.ClickHouseMaxIdleConns))\n") {
		t.Error("main.go does not open the dashboard ClickHouse client under `if ingestCut {` alone")
	}
	if !strings.Contains(s, "\t\tdefer chEngineClient.Close()\n\t\tchJobsClient = chdash.Open(dashboardCHConfig(cfg, cfg.ClickHouseJobsMaxOpenConns, cfg.ClickHouseJobsMaxOpenConns))\n") {
		t.Error("main.go does not open the jobs pool's client right after the dashboard's, under the same `if ingestCut {`")
	}
	if !strings.Contains(s, "\t\tdefer chJobsClient.Close()\n\t\tchCerberusClient = chdash.Open(dashboardCHConfig(cfg, cfg.ClickHouseCerberusMaxOpenConns, cfg.ClickHouseCerberusMaxOpenConns))\n") {
		t.Error("main.go does not open Cerberus's client right after the jobs pool's, under the same `if ingestCut {`")
	}
	if n := strings.Count(s, "chdash.Open("); n != 3 {
		t.Errorf("main.go opens %d chdash clients; want exactly the cut's three (the dashboard's, the jobs pool's and Cerberus's)", n)
	}
	arms, err := os.ReadFile("ch_arms.go")
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{"main.go": s, "ch_arms.go": string(arms)} {
		if strings.Contains(src, "PreCutWatermark") {
			t.Errorf("%s passes a pre-cut watermark reader: production reads the ingest watermark only", name)
		}
	}
}

// TestMainStartsTheColumnFillCanaryOnTheSystemOfRecord (Phase 4 step 8): the canary samples `events`
// where events are written — ClickHouse pulse.events through the cut's dashboard client, Postgres
// without the cut — on the Postgres pool resolved per call (db.GetDB), never the pool of the moment.
//
// Mutation: hand the canary no ClickHouse source under the cut, or *database.Client, and this fails.
func TestMainStartsTheColumnFillCanaryOnTheSystemOfRecord(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{
		"var columnFillEvents dataquality.EventsColumnFill\n\tif ingestCut {\n\t\tcolumnFillEvents = chJobsClient\n\t}",
		"dataquality.NewChecker(db.GetDB, columnFillEvents, distLock, time.Hour)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("main.go does not contain %q", want)
		}
	}
}

// TestIngestCutNeedsEveryReadSurfaceOn: a surface off, in shadow or unset is named; all on passes.
func TestIngestCutNeedsEveryReadSurfaceOn(t *testing.T) {
	known := []string{"stats", "lists", "identity_anchor"}
	modes := map[string]config.CHReadMode{"stats": config.CHReadOn, "lists": config.CHReadShadow}
	got := ingestCutSurfacesNotOn(known, modes)
	if len(got) != 2 || got[0] != "CH_READ_LISTS=shadow" || got[1] != "CH_READ_IDENTITY_ANCHOR=" {
		t.Fatalf("surfaces not on: %v; want lists (shadow) and identity_anchor (unset)", got)
	}
	modes["lists"], modes["identity_anchor"] = config.CHReadOn, config.CHReadOn
	if got := ingestCutSurfacesNotOn(known, modes); len(got) != 0 {
		t.Fatalf("all on, still refused: %v", got)
	}
}

// TestClickHouseReadsRefuseToBootWithoutTheCut (Phase 4 §4A.15): pulse-cdc is retired, so before the cut
// nothing copies Postgres `events` into ClickHouse; a process that would read ClickHouse without the cut
// refuses to start, and one whose every read is Postgres's (staging, local development) starts as before.
func TestClickHouseReadsRefuseToBootWithoutTheCut(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "clickHouseWithoutTheCutProblems(cfg, ingestCut, knownCHReadSurfaces, chReadSurfaceModes)") {
		t.Error("main.go does not run clickHouseWithoutTheCutProblems at boot")
	}
	known := []string{database.CHIdentityAnchorSurface, database.CHFunnelDailySurface}
	off := map[string]config.CHReadMode{database.CHIdentityAnchorSurface: config.CHReadOff, database.CHFunnelDailySurface: config.CHReadOff}
	withOne := func(m config.CHReadMode) map[string]config.CHReadMode {
		return map[string]config.CHReadMode{database.CHIdentityAnchorSurface: config.CHReadOff, database.CHFunnelDailySurface: m}
	}
	for _, tc := range []struct {
		name  string
		cfg   config.Config
		cut   bool
		modes map[string]config.CHReadMode
		want  string
	}{
		{"cut, ClickHouse everywhere", config.Config{DashboardEngine: "clickhouse", CHReadsEnabled: true}, true, withOne(config.CHReadOn), ""},
		{"no cut, every read on Postgres", config.Config{DashboardEngine: "postgres", CHReadsEnabled: true}, false, off, ""},
		{"no cut, engine unset", config.Config{CHReadsEnabled: true}, false, off, ""},
		{"no cut, ClickHouse engine", config.Config{DashboardEngine: "clickhouse", CHReadsEnabled: true}, false, off, "DASHBOARD_ENGINE=clickhouse"},
		{"no cut, shadow engine", config.Config{DashboardEngine: "shadow", CHReadsEnabled: true}, false, off, "DASHBOARD_ENGINE=shadow"},
		{"no cut, a surface on", config.Config{DashboardEngine: "postgres", CHReadsEnabled: true}, false, withOne(config.CHReadOn), "CH_READ_FUNNEL_DAILY=on"},
		{"no cut, day-state off", config.Config{DashboardEngine: "postgres", DashboardCHDaystate: "off", CHReadsEnabled: true}, false, off, ""},
		{"no cut, day-state on", config.Config{DashboardEngine: "postgres", DashboardCHDaystate: "on", CHReadsEnabled: true}, false, off, "DASHBOARD_CH_DAYSTATE=on"},
		{"no cut, day-state in shadow", config.Config{DashboardEngine: "postgres", DashboardCHDaystate: "shadow", CHReadsEnabled: true}, false, off, "DASHBOARD_CH_DAYSTATE=shadow"},
		{"cut, day-state on", config.Config{DashboardEngine: "clickhouse", DashboardCHDaystate: "on", CHReadsEnabled: true}, true, withOne(config.CHReadOn), ""},
		{"no cut, a surface in shadow", config.Config{DashboardEngine: "postgres", CHReadsEnabled: true}, false, withOne(config.CHReadShadow), "CH_READ_FUNNEL_DAILY=shadow"},
		{"no cut, kill switch sends every surface to Postgres", config.Config{DashboardEngine: "postgres", CHReadsEnabled: false}, false, withOne(config.CHReadOn), ""},
	} {
		got := clickHouseWithoutTheCutProblems(&tc.cfg, tc.cut, known, tc.modes)
		switch {
		case tc.want == "" && len(got) != 0:
			t.Errorf("%s: refused %v; want it to start", tc.name, got)
		case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)):
			t.Errorf("%s: problems %v; want one naming %s", tc.name, got, tc.want)
		}
	}
}
