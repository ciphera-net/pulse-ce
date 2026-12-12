package database_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── No Postgres `events` statement is added silently (Phase 4 cut gate 9, §4A.15) ──────────────
//
// After the ingest cut (INGEST_TARGET=clickhouse) Postgres `events` receives nothing, and it is to be
// dropped by hand once a backup-retention cycle has passed (Phase 4 design §4A.15, "Dropping Postgres
// `events`"). A statement that still reads it answers from a table frozen at the cut, and nothing
// fails: a dashboard shows nothing past the cut, a detector convicts nothing new, an appeal finds no
// sibling. A statement that still writes it changes a table no reader reads. After the drop either
// fails on a missing relation. The 11-10-2026 inventory found a dozen readers by hand. This guard
// makes the inventory mechanical: every non-test function (or package-level const/var) in the module
// whose string literals read or write `events` (`FROM`/`JOIN`/`UPDATE`/`INTO events` — `DELETE FROM`
// and `INSERT INTO` included; pulse.events never matches), or that builds the registry INSERT for it
// (EventInsertSQL("events", …)), is listed below with how many such statements it holds and why it
// can never run against the table after the cut. cmd/server's TestCutTouchesNoPostgresEvents then
// runs every one that production runs under the cut against a database with the table dropped.
//
// The categories:
//
//   - routed: the Postgres leaf of a read router surface (routeRead / RouteRead / RouteIneligible). After
//     the cut every known surface is on (the boot check) and the router refuses the Postgres leaf
//     (database.PostgresEventsRetired, ingest_cut_reads.go) — an untagged read included (§4A.15).
//   - cut-switched / cut-refused: the code takes ClickHouse (or holds only), or refuses, when the cut is on.
//   - refused at boot: a feature the cut's boot check refuses to start with.
//   - retired rule: a Cerberus rule cerberus.Retired keeps out of the dispatch loop.
//   - writer: a statement that writes or deletes Postgres rows; each says how it is kept off the table
//     after the cut.
//   - cmd tool: an operator tool, which refuses to run under INGEST_TARGET=clickhouse
//     (config.RefusePostgresEventsToolAfterCut, TestEveryOperatorToolReachingPostgresEventsRefusesUnderTheCut).
//   - ClickHouse / test helper: not a Postgres statement after the cut.
//
// A NEW STATEMENT FAILS THIS TEST. Route it (a CH_READ_ surface with a ClickHouse arm and an
// equivalence test), switch it on database.PostgresEventsRetired(), or show why it never runs after
// the cut — then add its line here saying which.
type pgEventsReader struct {
	reads int
	why   string
}

var postgresEventsReaders = map[string]pgEventsReader{
	"cmd/renormalize-legacy-paths/main.go:renormalizeSite":                         {3, "cmd tool: refuses to run under INGEST_TARGET=clickhouse (config.RefusePostgresEventsToolAfterCut)"},
	"internal/aggregator/aggregator.go:activeSiteIDsInWindowProbeSQL":              {1, "routed: page_daily, via DiscoverSites (the router refuses its Postgres leaf after the cut)"},
	"internal/aggregator/rollup_writer.go:discoverActiveSiteIDsForRollupsProbeSQL": {1, "routed: rollup_discovery, via DiscoverSites (the router refuses its Postgres leaf after the cut)"},
	"internal/cdc/clickhouse.go:Writer.Flush":                                      {1, "ClickHouse: the fixture writer's INSERT into pulse.events (the connection's database), never Postgres"},
	"internal/database/billing.go:Client.GetOrgPageviewUsage":                      {1, "routed: billing_usage (the router refuses its Postgres leaf after the cut)"},
	"internal/database/data_window.go:Client.firstCountedPageview":                 {1, "routed: data_window (the router refuses its Postgres leaf after the cut)"},
	"internal/database/dbtesting/closed_day.go:SeedDayVisits":                      {2, "test helper"},
	"internal/database/dbtesting/previous_filter.go:ConvictPrevious":               {3, "test helper: the previous bot filter's conviction, written directly"},
	"internal/database/dbtesting/previous_filter.go:PreviousVerdict":               {1, "test helper: its cleanup clears the verdict's marks"},
	"internal/database/dbtesting/previous_filter.go:ReleasePrevious":               {1, "test helper: the previous bot filter's release, written directly"},
	"internal/database/dbtesting/previous_filter.go:SyncPreviousHolds":             {1, "test helper: the previous bot filter's holds, derived from the marks"},
	"internal/database/dimension_rates.go:dimensionRatesBreakdown":                 {1, "routed: lists and the consumers (the router refuses its Postgres leaf after the cut)"},
	"internal/database/drift_count.go:Client.CountVisiblePageviews":                {1, "cut-switched: ClickHouse after the cut (gate 9c)"},
	"internal/database/engagement_batch.go:engagementSteps":                        {1, "writer, cut-refused: the engagement buffer's Postgres UPDATE refuses after the cut (applyEngagementBatchTouched); ingestch.EngagementApplier applies only the quarantined step"},
	"internal/database/events.go:Client.CreateEvent":                               {1, "writer, cut-refused: refuses after the cut; reached only without an event buffer, which cmd/server always starts"},
	"internal/database/events.go:Client.GetRealtimeVisitorsCount":                  {1, "routed: realtime (the router refuses its Postgres leaf after the cut)"},
	"internal/database/events.go:Client.UpdateEventMetrics":                        {1, "writer, cut-refused: no production caller (the engagement batch's test reference); refuses after the cut"},
	"internal/database/events.go:Client.deleteEventsBatch":                         {2, "writer, cut-refused: refuses after the cut (ErrPostgresEventsRetired); DeleteEventsBySiteID deletes nothing there and retention deletes from ClickHouse (eventstore)"},
	"internal/database/funnels_breakdown.go:Client.GetFunnelBreakdown":             {1, "routed: funnels (the router refuses its Postgres leaf after the cut)"},
	"internal/database/funnels_day.go:queryFunnelDayStats":                         {1, "routed: funnels, funnel_daily (the router refuses its Postgres leaf after the cut)"},
	"internal/database/funnels_stats.go:Client.getExitPagesForStep":                {2, "routed: funnels (the router refuses its Postgres leaf after the cut)"},
	"internal/database/funnels_stats.go:Client.getFunnelStatsOptimized":            {1, "routed: funnels (the router refuses its Postgres leaf after the cut)"},
	"internal/database/funnels_stats.go:Client.getFunnelTrendRows":                 {1, "routed: funnels (the router refuses its Postgres leaf after the cut)"},
	"internal/database/funnels_stats.go:funnelVisitFilterPG":                       {1, "routed: funnels, funnel_daily (the visit-level filter of the five Postgres leaves above, which the router refuses after the cut)"},
	"internal/database/identity_anchor.go:Client.GetIdentityAnchor":                {1, "routed: identity_anchor (the router refuses its Postgres leaf after the cut)"},
	"internal/database/journeys_day.go:JourneyDayRowsSQL":                          {1, "routed: journeys (the router refuses its Postgres leaf after the cut)"},
	"internal/database/language_groups.go:languageGroupStatsQuery":                 {1, "routed: lists (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/page_daily_day.go:PageDailyRowsSQL":                         {1, "routed: page_daily (the router refuses its Postgres leaf after the cut)"},
	"internal/database/pages_table.go:pagesTableQueryFor":                          {1, "routed: pages_table (the router refuses its Postgres leaf after the cut)"},
	"internal/database/path_census.go:PathCensusSQL":                               {1, "routed: path_cardinality (the router refuses its Postgres leaf after the cut)"},
	"internal/database/selfheal_spans.go:Client.ConvictionChangedSpans":            {1, "cut-switched: spans from ClickHouse after the cut (gate 9c)"},
	"internal/database/sites.go:Client.resetSiteData":                              {1, "cut-switched: the analytics reset takes the ClickHouse path under the cut (sitereset passes the recording), and refuses after the cut without one"},
	"internal/database/sites_overview.go:dailyVisitorsBatchSQL":                    {1, "routed: site_list (the router refuses its Postgres leaf after the cut)"},
	"internal/database/stats.go:Client.GetCampaigns":                               {2, "routed: campaigns and the consumers (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/stats.go:Client.GetEventPropertyKeys":                       {1, "routed: event_properties (the router refuses its Postgres leaf after the cut)"},
	"internal/database/stats.go:Client.GetEventPropertyValues":                     {1, "routed: event_properties (the router refuses its Postgres leaf after the cut)"},
	"internal/database/stats.go:Client.GetFilteredStatsForDateRange":               {1, "routed: stats and the consumers (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/stats.go:Client.GetGoalCounts":                              {1, "routed: goals and the consumers (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/stats.go:Client.GetScrollDepthDistribution":                 {1, "cut-switched: only the dashboard per-card path, refused after the cut (gate 8)"},
	"internal/database/stats.go:Client.GetStatsForDateRange":                       {1, "routed: stats and the consumers (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/stats.go:Client.GetTimeSeriesStats":                         {6, "routed: series and the consumers (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/stats.go:Client.GetTopPagesWithVisitors":                    {1, "routed: export (the router refuses its Postgres leaf after the cut)"},
	"internal/database/stats_event_properties.go:Client.GetEventPropertyStats":     {1, "routed: export (the router refuses its Postgres leaf after the cut)"},
	"internal/database/stats_extra.go:Client.GetEntryPages":                        {1, "routed: lists (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/stats_extra.go:Client.GetExitPages":                         {1, "routed: lists (the router refuses its Postgres leaf after the cut); the per-card path refuses after the cut"},
	"internal/database/stats_utm.go:utmDimensionLiveBreakdown":                     {2, "routed: the consumers (export, public API) (the router refuses its Postgres leaf after the cut)"},
	"internal/database/today_single_pass_sql.go:buildTodaySinglePassQuery":         {1, "cut-switched: the single pass never runs after the cut, and TODAY_SINGLE_PASS on is refused at boot (gate 8)"},
	"internal/database/visitor_recency.go:Client.rawRangeSegment":                  {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/database/visitor_recency.go:visitorScopeCTEsForKeys":                 {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/database/visitors.go:Client.ActiveVisitorKeys":                       {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/database/visitors.go:Client.countDistinctVisitorsPG":                 {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/database/visitors.go:Client.listVisitEventsPG":                       {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/database/visitors.go:visitorAttributesQuery":                         {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/database/visitors.go:visitorScopeCTEs":                               {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/database/visitors.go:visitorScopeCTEsForKey":                         {1, "routed: visitors (the router refuses its Postgres leaf after the cut)"},
	"internal/eventbuffer/buffer.go:EventBuffer.flushBatch":                        {1, "writer, cut-switched: with SetClickHouseTarget (cmd/server under the cut) every batch goes to the ClickHouse lane and this INSERT is never prepared"},
	"internal/journeys/aggregator.go:activeSiteIDsEverProbeSQL":                    {1, "routed: journeys, via DiscoverSites (the router refuses its Postgres leaf after the cut)"},
	"internal/pagerules/reprocess.go:Reprocessor.Run":                              {2, "cut-switched: reprocess.Trigger rewrites on ClickHouse when eventstore is the system of record, and refuses when it is declared and not installed"},
	"internal/retention/soft_delete_purge.go:SoftDeletePurger.purgeSite":           {1, "writer, cut-switched: under the cut the purge deletes the site row only (event_deletions, migration 240, deletes its ClickHouse events; the FK cascade takes the pre-cut rows until the drop)"},
}

var readsPostgresEvents = regexp.MustCompile(`(?i)\b(FROM|JOIN|UPDATE|INTO)\s+(ONLY\s+)?events\b`)

// insertsIntoPostgresEvents reports a call EventInsertSQL("events", …): the registry-built INSERT
// names the table in an argument, never in a literal the pattern above can see.
func insertsIntoPostgresEvents(n ast.Node) bool {
	call, ok := n.(*ast.CallExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	name := ""
	switch f := call.Fun.(type) {
	case *ast.Ident:
		name = f.Name
	case *ast.SelectorExpr:
		name = f.Sel.Name
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	return name == "EventInsertSQL" && ok && lit.Kind == token.STRING && lit.Value == `"events"`
}

// postgresEventsReads walks the module's non-test Go files and counts, per function or package-level
// const/var, the string literals' reads of `events`.
func postgresEventsReads(t *testing.T) (map[string]int, int) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	got := map[string]int{}
	files := 0
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if rel == "vendor" || rel == "testdata" || strings.HasSuffix(rel, "/testdata") || (strings.HasPrefix(rel, ".") && rel != ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		rel = filepath.ToSlash(rel)
		count := func(key string, n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if c := len(readsPostgresEvents.FindAllStringIndex(lit.Value, -1)); c > 0 {
						got[rel+":"+key] += c
					}
				}
				if insertsIntoPostgresEvents(n) {
					got[rel+":"+key]++
				}
				return true
			})
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				name := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) > 0 {
					typ := d.Recv.List[0].Type
					if s, ok := typ.(*ast.StarExpr); ok {
						typ = s.X
					}
					if ix, ok := typ.(*ast.IndexExpr); ok {
						typ = ix.X
					}
					if id, ok := typ.(*ast.Ident); ok {
						name = id.Name + "." + name
					}
				}
				count(name, d)
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					if vs, ok := sp.(*ast.ValueSpec); ok {
						for i, nm := range vs.Names {
							if i < len(vs.Values) {
								count(nm.Name, vs.Values[i])
							}
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got, files
}

// TestNoUnlistedPostgresEventsReader fails on a reader of Postgres `events` that is not listed, on a
// listed one whose number of reads changed (a statement added to it), and on a listed one that is gone
// (a stale line hides the next real one).
func TestNoUnlistedPostgresEventsReader(t *testing.T) {
	got, files := postgresEventsReads(t)
	if files < 500 || len(got) < 50 {
		t.Fatalf("the walk read %d files and found %d readers: it is not looking where it thinks it is, and would pass vacuously", files, len(got))
	}
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	for k := range postgresEventsReaders {
		if _, ok := got[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		want, listed := postgresEventsReaders[k]
		switch {
		case !listed:
			t.Errorf("%s reads Postgres `events` %d time(s) and is not listed: after the ingest cut that table holds nothing "+
				"written since. Route it (a CH_READ_ surface), switch it on database.PostgresEventsRetired(), or show why it "+
				"never runs after the cut, and list it in postgresEventsReaders saying which", k, got[k])
		case got[k] == 0:
			t.Errorf("%s is listed but reads Postgres `events` no more: remove its line", k)
		case got[k] != want.reads:
			t.Errorf("%s reads Postgres `events` %d time(s), the list says %d: a statement was added or removed; "+
				"check the new one never answers after the cut, then update the count", k, got[k], want.reads)
		case strings.TrimSpace(want.why) == "":
			t.Errorf("%s is listed without a reason", k)
		}
	}
}

// TestThePostgresEventsReaderGuardSeesANewReader is the guard on the guard: a synthetic file holding a
// reader in a function, one in a const, a writer of each kind, a registry INSERT and decoys (a
// comment, pulse.events, quarantined_events, event_deletions, EventInsertSQL of another table) yields
// exactly the six statements.
func TestThePostgresEventsReaderGuardSeesANewReader(t *testing.T) {
	src := "package p\n\n// A comment quoting `SELECT 1 FROM events` is not a reader.\n" +
		"const q = `SELECT id FROM events WHERE x = 1`\n" +
		"func (c *T) read() string { return \"SELECT 1 FROM pulse.events\" + ` JOIN events e ON true` }\n" +
		"func (c *T) write() { _ = `UPDATE events SET x = 1`; _ = `DELETE FROM events WHERE y`; _ = `INSERT INTO events (id) VALUES (1)` }\n" +
		"func (c *T) decoys() { _ = `UPDATE quarantined_events SET x = 1`; _ = `INSERT INTO event_deletions (site_id) VALUES (1)`; _ = EventInsertSQL(\"quarantined_events\", nil) }\n" +
		"func (c *T) registry() { _ = database.EventInsertSQL(\"events\", nil) }\n"
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(f, func(x ast.Node) bool {
		if lit, ok := x.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			n += len(readsPostgresEvents.FindAllStringIndex(lit.Value, -1))
		}
		if insertsIntoPostgresEvents(x) {
			n++
		}
		return true
	})
	if n != 6 {
		t.Fatalf("found %d statements, want 6 (the const, the JOIN, the UPDATE, the DELETE, the INSERT and the registry INSERT; never a comment, pulse.events or another table)", n)
	}
}

// toolReachableEventsMethods are the *database.Client methods whose Postgres path reads or writes
// `events`. An operator tool is its own process and declares no cut, so it always takes that path:
// a conviction marks, a restore inserts, a release unmarks, a re-evaluation reads siblings.
var toolReachableEventsMethods = []string{
	"DeleteEventsBySiteID", "PurgeExpiredEventsBatch", "ResetSiteData",
	"CreateEvent", "UpdateEventMetrics", "ApplyEngagementBatch", "ApplyEngagementBatchTouched",
}

// TestEveryOperatorToolReachingPostgresEventsRefusesUnderTheCut (Phase 4 §4A.15): every cmd/ program
// that reads or writes Postgres `events` — a literal statement, or a call of a method above — refuses
// to run under INGEST_TARGET=clickhouse (config.RefusePostgresEventsToolAfterCut; cerberus-holds-sync's
// own refuseAfterIngestCut predates it), so after the drop no tool reaches the missing table, and
// before it none answers about pre-cut history or writes a table no reader reads. cmd/server and the
// tools that never touch the table (migrate, clickhouse-schema, pulse-daystate, ...) are found by the
// same walk and need nothing.
//
// A tool written FOR the cut (cerberus-backfill-sealed-ch) is the inverse: it calls
// config.RequireIngestCutForTool, so it runs only with the cut on, and declares the cut itself with
// database.SetPostgresEventsRetired(true), or through cuttool.Install, before it connects, so every method above takes its
// ClickHouse / holds branch (the branches cmd/server's TestCutTouchesNoPostgresEvents runs with the
// table dropped). It passes only with BOTH calls: the refusal alone would let it run on a process that
// never declared the cut, where those methods act on Postgres `events`.
func TestEveryOperatorToolReachingPostgresEventsRefusesUnderTheCut(t *testing.T) {
	clientType := reflect.TypeOf(&database.Client{})
	touching := map[string]bool{}
	for _, m := range toolReachableEventsMethods {
		if _, ok := clientType.MethodByName(m); !ok {
			t.Fatalf("toolReachableEventsMethods names %s, which *database.Client does not have: a renamed method would let its callers through", m)
		}
		touching[m] = true
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := os.ReadDir(filepath.Join(root, "cmd"))
	if err != nil {
		t.Fatal(err)
	}
	reached := 0
	for _, d := range dirs {
		if !d.IsDir() || d.Name() == "server" {
			continue
		}
		dir := filepath.Join(root, "cmd", d.Name())
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		var why []string
		refuses, requiresCut, declaresCut := false, false, false
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					if x.Kind == token.STRING && readsPostgresEvents.MatchString(x.Value) {
						why = append(why, "a statement on `events`")
					}
				case *ast.CallExpr:
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
						if touching[sel.Sel.Name] {
							why = append(why, sel.Sel.Name)
						}
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "config" && sel.Sel.Name == "RefusePostgresEventsToolAfterCut" {
							refuses = true
						}
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "config" && sel.Sel.Name == "RequireIngestCutForTool" {
							requiresCut = true
						}
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "cuttool" && sel.Sel.Name == "Install" {
							declaresCut = true // cuttool.Install declares the cut (TestInstallDeclaresTheCut)
						}
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "database" && sel.Sel.Name == "SetPostgresEventsRetired" &&
							len(x.Args) == 1 {
							if arg, ok := x.Args[0].(*ast.Ident); ok && arg.Name == "true" {
								declaresCut = true
							}
						}
					}
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "refuseAfterIngestCut" {
						refuses = true
					}
				}
				return true
			})
		}
		if len(why) == 0 {
			continue
		}
		if requiresCut && declaresCut && !refuses {
			// * Written for the cut: it never runs where these methods reach Postgres `events`.
			continue
		}
		if requiresCut && !declaresCut {
			t.Errorf("cmd/%s requires the cut (config.RequireIngestCutForTool) but never declares it (cuttool.Install or database.SetPostgresEventsRetired(true)): its %s would take the Postgres path", d.Name(), strings.Join(why, ", "))
			continue
		}
		reached++
		if !refuses {
			t.Errorf("cmd/%s reaches Postgres `events` (%s) and does not refuse under INGEST_TARGET=clickhouse: call config.RefusePostgresEventsToolAfterCut before it connects", d.Name(), strings.Join(why, ", "))
		}
	}
	// * The floor is a check on the walk itself (zero would mean it looks nowhere). It was 15 until the previous bot
	// * filter's operator tools and cerberus-holds-sync were deleted (26-11-2026); one tool reaches Postgres `events` since.
	if reached < 1 {
		t.Fatalf("only %d tools reach Postgres `events`: the walk is not looking where it thinks it is", reached)
	}
}
