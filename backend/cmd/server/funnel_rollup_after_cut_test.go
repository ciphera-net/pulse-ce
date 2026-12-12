package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestIngestCutRunsTheRollupWriterForTheFunnelsKindOnly (§4A.14, "The funnels rollup kind after the
// cut"): under the cut the rollup writer keeps running, for the funnels kind (pulse.funnel_daily, every
// saved-funnel view's stored days), and never on Postgres `events`. With the writer on, the boot refuses
// its discovery surface or the funnels kind's day read not on; with the writer off nothing is asked of
// it. The funnels kind is the only kind registered: the dashboard kind no longer exists (dashboard_daily
// was retired, migration 242), so nothing is retired at boot and no other kind can reach `events`.
//
// MUTATION CHECKS: ingestCutRollupWriterProblems not checking a surface, or accepting shadow (the
// named rows); a second kind registered (the registry row).
func TestIngestCutRunsTheRollupWriterForTheFunnelsKindOnly(t *testing.T) {
	on := func() map[string]config.CHReadMode {
		return map[string]config.CHReadMode{
			database.CHRollupDiscoverySurface: config.CHReadOn,
			database.CHFunnelDailySurface:     config.CHReadOn,
		}
	}
	if p := ingestCutRollupWriterProblems(true, on()); len(p) != 0 {
		t.Fatalf("the funnels kind on ClickHouse was refused: %v", p)
	}
	if p := ingestCutRollupWriterProblems(false, map[string]config.CHReadMode{}); len(p) != 0 {
		t.Fatalf("the writer off was asked for something: %v", p)
	}
	for _, tc := range []struct {
		name  string
		modes func() map[string]config.CHReadMode
		want  string
	}{
		{"discovery off", func() map[string]config.CHReadMode { m := on(); delete(m, database.CHRollupDiscoverySurface); return m }, "CH_READ_ROLLUP_DISCOVERY"},
		{"discovery shadow", func() map[string]config.CHReadMode {
			m := on()
			m[database.CHRollupDiscoverySurface] = config.CHReadShadow
			return m
		}, "CH_READ_ROLLUP_DISCOVERY"},
		{"day read off", func() map[string]config.CHReadMode {
			m := on()
			m[database.CHFunnelDailySurface] = config.CHReadOff
			return m
		}, "CH_READ_FUNNEL_DAILY"},
	} {
		p := ingestCutRollupWriterProblems(true, tc.modes())
		if len(p) != 1 || !strings.Contains(p[0], tc.want) {
			t.Errorf("%s: problems %v; want one naming %s", tc.name, p, tc.want)
		}
	}

	// The registry the writer runs at boot: the funnels kind alone.
	if kinds := aggregator.RegisteredRollupKinds(); !slices.Equal(kinds, []aggregator.RollupKind{aggregator.RollupKindFunnels}) {
		t.Fatalf("the registered rollup kinds are %v; want the funnels kind alone", kinds)
	}
}

// TestTheRollupDiscoverySurfaceIsKnownToTheCut: the writer's discovery is a known read surface, so
// the cut's every-surface check requires it on too; and main.go checks the writer through
// ingestCutRollupWriterProblems, once.
//
// MUTATION CHECKS: dropping database.CHRollupDiscoverySurface from knownCHReadSurfaceList; the
// writer check removed.
func TestTheRollupDiscoverySurfaceIsKnownToTheCut(t *testing.T) {
	b, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	src := string(b)
	if !strings.Contains(src, "knownCHReadSurfaces := knownCHReadSurfaceList()") {
		t.Fatal("main.go does not resolve the surfaces of knownCHReadSurfaceList")
	}
	if !slices.Contains(knownCHReadSurfaceList(), database.CHRollupDiscoverySurface) {
		t.Fatal("database.CHRollupDiscoverySurface is not in knownCHReadSurfaces: the cut would not require CH_READ_ROLLUP_DISCOVERY on, and CH_READ_ROLLUP_DISCOVERY would never be resolved")
	}
	for _, call := range []string{"ingestCutRollupWriterProblems(cfg.RollupWriterEnabled, chReadSurfaceModes)"} {
		if n := strings.Count(src, call); n != 1 {
			t.Errorf("main.go holds %q %d times; want exactly once", call, n)
		}
	}
}
