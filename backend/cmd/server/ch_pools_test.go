package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"
)

// PUL-96: the dashboard user's ClickHouse connections are three pools: one for customer requests (c,
// chEngineClient), one for the in-process jobs no customer request waits on (jobs, chJobsClient), and one,
// chCerberusClient, that since the previous bot filter's deletion (26-11-2026) serves the aggregator's
// self-heal only. A job never holds a connection a customer's read waits for. These tests pin which side
// each reader is on.

// jobArms are the setters in installClickHouseArms whose arm only in-process jobs reach, each with the job.
var jobArms = map[string]string{
	"SetJourneyCHArm":     "the Journeys flow aggregator's day read (and reprocessing, which no request waits on)",
	"SetEventSitesCHArm":  "the producers' hourly site discovery",
	"SetPathCensusCHArm":  "the hourly path-cardinality census",
	"SetPageDailyCHArm":   "the page_daily writer's day read (and reprocessing)",
	"SetFunnelDailyCHArm": "the funnels rollup writer's day read",
	"SetPageDecayCHArm":   "the hourly page decay watcher",
	"SetTopPathsCHArm":    "the daily Search index check's choice of pages",
}

// armReceivers maps each database.Set* setter installClickHouseArms calls to the client its arm is built
// on: the receiver of the argument's method call (database.SetX(c.XArm(...)) -> "c").
func armReceivers(t *testing.T) map[string]string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "ch_arms.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "installClickHouseArms" {
			continue
		}
		for _, stmt := range fn.Body.List {
			es, ok := stmt.(*ast.ExprStmt)
			if !ok {
				continue
			}
			call, ok := es.X.(*ast.CallExpr)
			if !ok {
				continue
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "database" {
				continue
			}
			if len(call.Args) == 1 {
				if inner, ok := call.Args[0].(*ast.CallExpr); ok {
					if isel, ok := inner.Fun.(*ast.SelectorExpr); ok {
						if recv, ok := isel.X.(*ast.Ident); ok {
							if _, dup := out[sel.Sel.Name]; dup {
								t.Fatalf("%s is called twice: an arm is installed once, on one pool", sel.Sel.Name)
							}
							out[sel.Sel.Name] = recv.Name
							continue
						}
					}
				}
			}
			t.Fatalf("%s's argument is not a method call on a client: read the arm's pool by hand", sel.Sel.Name)
		}
	}
	if len(out) < 15 {
		t.Fatalf("found %d setters in installClickHouseArms, want at least 15", len(out))
	}
	return out
}

// TestArmsAreOnTheirPools: every job arm is built on jobs, every other arm (a customer request reaches it, a
// job perhaps too) on c.
//
// Mutation: build a job arm on c (SetFunnelDailyCHArm) or a customer arm on jobs (SetVisitorCHArms), and this
// fails naming it.
func TestArmsAreOnTheirPools(t *testing.T) {
	got := armReceivers(t)
	for _, list := range []map[string]string{jobArms} {
		for setter := range list {
			if _, ok := got[setter]; !ok {
				t.Errorf("%s is listed, but installClickHouseArms no longer calls it", setter)
			}
		}
	}
	names := make([]string, 0, len(got))
	for name := range got {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, setter := range names {
		want, why := "c", "a customer request reaches it"
		if reason, ok := jobArms[setter]; ok {
			want, why = "jobs", reason
		}
		if got[setter] != want {
			t.Errorf("%s is built on %q, want %q (%s)", setter, got[setter], want, why)
		}
	}
}

// TestMainHandsEachReaderItsPool: main gives the jobs pool's client to every reader only in-process jobs use,
// the third pool's to the self-heal's spans, and keeps the dashboard's on every reader a customer request reaches
// (the engine, the read router, billing), including the ones a job also builds through (the warmer and the
// report schedules go through the engine, so they stay on the customer pool, as before).
//
// Mutation: hand any of these another client and this fails naming the line.
func TestMainHandsEachReaderItsPool(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for want, n := range map[string]int{
		"installClickHouseArms(chEngineClient, chJobsClient, cfg)": 1,
		// The jobs pool.
		"usagechecker.NewUsageChecker(db, cfg, alerter, pageviewLimiter, distLock, 6*time.Hour, chJobsClient)": 1,
		"rhythm = chJobsClient":                            1,
		"columnFillEvents = chJobsClient":                  1,
		"ingestch.NewDriftChecker(db.GetDB, chJobsClient,": 2,
		"DayState:  chJobsClient,":                         1,
		// The third pool: the aggregator's self-heal.
		"database.SetConvictionSpans(chCerberusClient)": 1,
		// The customer pool.
		"Client:          chEngineClient,":        1, // the dashboard engine (and the warmer, the report schedules)
		"Client:      chEngineClient,":            1, // the day-state read path
		"Client:       chEngineClient,":           1, // the ClickHouse read router
		"wireBillingUsageCH(chEngineClient, cfg)": 1, // billing usage (Cloud only, cloud.go)
	} {
		if got := strings.Count(s, want); got != n {
			t.Errorf("main.go has %q %d times, want %d", want, got, n)
		}
	}
}
