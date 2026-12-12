package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/edition"
)

// TestIngestIdentityBootRule (design §4A.14): with INGEST_SHADOW=on, INGEST_ENGAGEMENT=on or
// INGEST_TARGET=clickhouse the server refuses to start unless the ingest identity is configured, and
// names both env vars; it also refuses the writer identity passed off as the ingest one. With none of
// the three on, the ingest identity is optional. Every flag × configured / unconfigured / the writer.
//
// Mutation checks: return nil from ingestIdentityBootError (the boot rule removed), drop one flag from
// ingestFlagsOn, or fall back to the writer identity when the ingest one is unset — each fails here.
func TestIngestIdentityBootRule(t *testing.T) {
	type flags struct {
		name               string
		shadow, engagement bool
		cut                bool
	}
	cases := []flags{
		{name: "nothing on"},
		{name: "INGEST_SHADOW=on", shadow: true},
		{name: "INGEST_ENGAGEMENT=on", engagement: true},
		{name: "INGEST_TARGET=clickhouse", cut: true},
		{name: "INGEST_SHADOW=on + INGEST_ENGAGEMENT=on", shadow: true, engagement: true},
	}
	build := func(t *testing.T, f flags, ingestUser string) *config.Config {
		t.Helper()
		c := &config.Config{
			IngestShadow: f.shadow, IngestEngagement: f.engagement, IngestTarget: config.IngestTargetPostgres,
			CHEngagementRead:         chevents.Columns,
			ClickHouseAddr:           "ch:9000",
			ClickHouseWriterUsername: "pulse_backend_writer", ClickHouseWriterPassword: "w",
		}
		if ingestUser != "" {
			c.ClickHouseIngestUsername, c.ClickHouseIngestPassword = ingestUser, "i"
		}
		if f.cut {
			// As config.Load leaves it: the cut forces the engagement lane on.
			c.IngestTarget = config.IngestTargetClickHouse
			if err := config.ApplyIngestCut(c, "", ""); err != nil {
				t.Fatalf("ApplyIngestCut: %v", err)
			}
		}
		return c
	}
	for _, f := range cases {
		anyOn := f.shadow || f.engagement || f.cut
		t.Run(f.name+"/configured", func(t *testing.T) {
			if err := ingestIdentityBootError(build(t, f, "pulse_ingest")); err != nil {
				t.Fatalf("a configured ingest identity was refused: %v", err)
			}
		})
		t.Run(f.name+"/unconfigured", func(t *testing.T) {
			err := ingestIdentityBootError(build(t, f, ""))
			if !anyOn {
				if err != nil {
					t.Fatalf("no ingest lane is on, yet the absent ingest identity was refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("a lane is on with no ingest identity, and the server would start (on the writer's budget, or not writing at all)")
			}
			for _, want := range []string{"CLICKHOUSE_INGEST_USERNAME", "CLICKHOUSE_INGEST_PASSWORD"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %s: %v", want, err)
				}
			}
			flag := strings.SplitN(f.name, " + ", 2)[0]
			if !strings.Contains(err.Error(), flag) {
				t.Errorf("the refusal does not name the setting that needs the identity (%s): %v", flag, err)
			}
		})
		t.Run(f.name+"/the writer identity", func(t *testing.T) {
			err := ingestIdentityBootError(build(t, f, "pulse_backend_writer"))
			if edition.IsCommunity() {
				// * The Community Edition runs on one login (TestCommunityIngestMayUseTheWritersLogin).
				if err != nil {
					t.Fatalf("the Community Edition's one login was refused: %v", err)
				}
				return
			}
			if anyOn && (err == nil || !strings.Contains(err.Error(), "CLICKHOUSE_INGEST_USERNAME")) {
				t.Fatalf("the writer identity as the ingest identity: %v; want a refusal naming CLICKHOUSE_INGEST_USERNAME", err)
			}
			if !anyOn && err != nil {
				t.Fatalf("no ingest lane is on, yet it was refused: %v", err)
			}
		})
	}
}

// TestIngestHotPathConnectsAsTheIngestIdentity: the connection every ingest lane, freshness row and
// key lookup is opened with carries the INGEST identity; the event store's (rewrite, deletions, resets,
// retention, the deletion worker) and the demo site generator's carry the WRITER identity.
//
// Mutation check: route ingestWriterConfig back to CLICKHOUSE_WRITER_* (or either maintenance config
// to CLICKHOUSE_INGEST_*) and this fails.
func TestIngestHotPathConnectsAsTheIngestIdentity(t *testing.T) {
	cfg := &config.Config{
		ClickHouseAddr: "ch-a:9000,ch-b:9000", ClickHouseDatabase: "pulse",
		ClickHouseWriterUsername: "pulse_backend_writer", ClickHouseWriterPassword: "writer-secret",
		ClickHouseIngestUsername: "pulse_ingest", ClickHouseIngestPassword: "ingest-secret",
	}
	for _, cut := range []bool{false, true} {
		in := ingestWriterConfig(cfg, cut)
		if in.Username != "pulse_ingest" || in.Password != "ingest-secret" {
			t.Fatalf("the ingest lanes connect as %q (password %q); want the ingest identity", in.Username, in.Password)
		}
		if in.Cut != cut || in.Database != "pulse" || len(in.Addr) != 2 {
			t.Fatalf("ingest writer config %+v (cut %v)", in, cut)
		}
	}
	if e := eventStoreConfig(cfg); e.Username != "pulse_backend_writer" || e.Password != "writer-secret" {
		t.Fatalf("the event store connects as %q; want the writer identity", e.Username)
	}
	// The demo site's generator (PUL-34 PR 3b) writes a year of backfill: maintenance, on its own small pool.
	if d := demoSiteWriterConfig(cfg); d.Username != "pulse_backend_writer" || d.Password != "writer-secret" || !d.Cut || d.MaxOpenConns != 2 {
		t.Fatalf("the demo site's generator connects as %q (cut %v, %d connections); want the writer identity, the cut, 2 connections", d.Username, d.Cut, d.MaxOpenConns)
	}
}

// TestMainRoutesTheIngestPathThroughTheIngestWriter pins cmd/server's wiring of the two identities
// (the shape routes_permission_guard_test.go uses for routes): the boot rule runs; the ingest writer
// is opened with ingestWriterConfig and EVERY lane, freshness row (LaneConfig.State) and the
// engagement key lookup take it; the event store is opened with the writer's config, the demo site's
// generator with its own; and no third ingestch writer exists to route a lane through by accident.
//
// Mutation checks: open the ingest writer with demoSiteWriterConfig, hand a lane or its State another
// writer, or delete the boot-rule call — each fails here.
func TestMainRoutesTheIngestPathThroughTheIngestWriter(t *testing.T) {
	b, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	src := string(b)
	mustOnce := func(what, re string) {
		t.Helper()
		if n := len(regexp.MustCompile(re).FindAllString(src, -1)); n != 1 {
			t.Errorf("%s: %d matches of %s in main.go; want exactly 1", what, n, re)
		}
	}
	mustOnce("the boot rule", `ingestIdentityBootError\(cfg\)`)
	mustOnce("the ingest writer", `ingestch\.OpenWriter\(ingestWriterConfig\(cfg, ingestCut\)\)`)
	mustOnce("the event store", `eventstore\.Open\(eventStoreConfig\(cfg\)\)`)
	mustOnce("the key lookup", `Lookup: ingestWriter\b`)
	mustOnce("the demo site's writer", `ingestch\.OpenWriter\(demoSiteWriterConfig\(cfg\)\)`)
	if n := strings.Count(src, "ingestch.OpenWriter("); n != 2 {
		t.Errorf("main.go opens %d ingestch writers; want 2 (the ingest identity's and the demo site generator's)", n)
	}
	lanes := regexp.MustCompile(`ingestch\.NewLane\(ingestch\.Target\w+, (\w+),`).FindAllStringSubmatch(src, -1)
	if len(lanes) != 3 {
		t.Errorf("main.go builds %d ingest lanes; want 3 (shadow, events, engagement)", len(lanes))
	}
	for _, m := range lanes {
		if m[1] != "ingestWriter" {
			t.Errorf("a lane writes through %s; every lane must take ingestWriter (the ingest identity)", m[1])
		}
	}
	for _, m := range regexp.MustCompile(`LaneConfig\{State: (\w+)`).FindAllStringSubmatch(src, -1) {
		if m[1] != "ingestWriter" {
			t.Errorf("a lane's freshness row is written through %s; want ingestWriter", m[1])
		}
	}
}
