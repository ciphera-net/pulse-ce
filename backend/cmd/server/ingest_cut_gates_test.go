package main

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
)

// TestIngestCutRefusesThePostgresDashboardPaths (cut gate 8): the Today single pass and a
// DASHBOARD_ENGINE_SITES allowlist both serve dashboards from Postgres `events` whatever
// DASHBOARD_ENGINE says (the single pass runs before either ClickHouse engine; a site outside the
// allowlist never reaches them), so each is refused at boot under the cut. The rollup writer is not
// refused here any more: it keeps running for the funnels kind, and what it needs is checked once the
// read surfaces are resolved (ingestCutRollupWriterProblems, TestIngestCutRunsTheRollupWriterForTheFunnelsKindOnly).
func TestIngestCutRefusesThePostgresDashboardPaths(t *testing.T) {
	ok := func() *config.Config {
		return &config.Config{DashboardEngine: "clickhouse", CHReadsEnabled: true,
			ClickHouseAddr: "ch:9000", ClickHouseWriterUsername: "pulse_backend_writer", TodaySinglePass: "off"}
	}
	if p := ingestCutProblems(ok()); len(p) != 0 {
		t.Fatalf("a consistent configuration was refused: %v", p)
	}
	withWriter := ok()
	withWriter.RollupWriterEnabled = true
	if p := ingestCutProblems(withWriter); len(p) != 0 {
		t.Fatalf("the rollup writer was refused under the cut: %v; it keeps running for the funnels kind", p)
	}
	for _, tc := range []struct {
		name string
		mod  func(c *config.Config)
		want string
	}{
		{"single pass on", func(c *config.Config) { c.TodaySinglePass = "on" }, "TODAY_SINGLE_PASS"},
		{"single pass shadow", func(c *config.Config) { c.TodaySinglePass = "shadow" }, "TODAY_SINGLE_PASS"},
		{"engine allowlist", func(c *config.Config) { c.DashboardEngineSites = "a,b" }, "DASHBOARD_ENGINE_SITES"},
	} {
		c := ok()
		tc.mod(c)
		p := ingestCutProblems(c)
		if len(p) != 1 || !strings.Contains(p[0], tc.want) {
			t.Errorf("%s: problems %v; want one naming %s", tc.name, p, tc.want)
		}
	}
}
