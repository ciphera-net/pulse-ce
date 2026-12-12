package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// workerStart matches a call that starts background work: x.Start(), x.Run(ctx), StartRefreshLoop,
// jobs.StartIrisOutboxDrainer, installsilent.Start, ...
var workerStart = regexp.MustCompile(`^(Start\w*|Run)$`)

// startsThatTouchNoStoredEvents are background starts that may precede the cut's installs because
// they can never reach an event read or write. Add one only with the reason.
var startsThatTouchNoStoredEvents = map[string]string{
	// Builds the in-memory place-name index from the GeoIP file; reads no database at all.
	"geoip.StartPlaceIndexBuild": "in-memory GeoIP index build",
	// Pings the dashboard ClickHouse client (SELECT 1) to drive Available(); reads no table.
	"chEngineClient.StartAvailabilityProbe": "ClickHouse liveness probe",
	// Pings the jobs pool's client (PUL-96) the same way; reads no table.
	"chJobsClient.StartAvailabilityProbe": "ClickHouse liveness probe (jobs pool)",
	// And the Cerberus pool's (PUL-96).
	"chCerberusClient.StartAvailabilityProbe": "ClickHouse liveness probe (Cerberus pool)",
}

// TestBootInstallsTheCutSinksBeforeAnyWorkerStarts pins the boot order of the ingest cut (Phase 4
// design §4A.14): under INGEST_TARGET=clickhouse the cut is declared, and every sink and source a
// running worker can reach is installed — the event store (retention, page-rule rewrites, deletions,
// resets) and the conviction spans (the aggregator's self-heal) — BEFORE the first goroutine or worker
// start in main. Until 11-10-2026 the installs sat at the end of boot, after the previous bot filter's
// delayed evaluator and the retention purger had started, so a conviction in that window read no rows
// from the frozen Postgres `events` and recorded a conviction that hid nothing.
//
// Mutation check: move the "THE CUT'S SINKS" block back after `go retentionPurger.Start(workerCtx)` and
// this fails naming the worker it now follows.
func TestBootInstallsTheCutSinksBeforeAnyWorkerStarts(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var mainFn *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "main" && fn.Recv == nil {
			mainFn = fn
		}
	}
	if mainFn == nil {
		t.Fatal("no func main in main.go")
	}

	installs := map[string][]token.Pos{} // "declareIngestCut", "eventstore.SetTarget", ...
	firstWorker, firstWorkerWhat := token.NoPos, ""
	noteWorker := func(pos token.Pos, what string) {
		if firstWorker == token.NoPos || pos < firstWorker {
			firstWorker, firstWorkerWhat = pos, what
		}
	}
	ast.Inspect(mainFn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GoStmt:
			noteWorker(x.Pos(), "go "+exprString(x.Call.Fun))
		case *ast.CallExpr:
			name := exprString(x.Fun)
			switch name {
			case "declareIngestCut", "eventstore.SetTarget", "database.SetConvictionSpans":
				installs[name] = append(installs[name], x.Pos())
			}
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && workerStart.MatchString(sel.Sel.Name) {
				if _, exempt := startsThatTouchNoStoredEvents[name]; !exempt {
					noteWorker(x.Pos(), name)
				}
			}
		}
		return true
	})
	if firstWorker == token.NoPos {
		t.Fatal("found no worker start in main: the matcher is broken")
	}
	for _, name := range []string{"declareIngestCut", "eventstore.SetTarget", "database.SetConvictionSpans"} {
		pos := installs[name]
		if len(pos) != 1 {
			t.Errorf("%s: %d calls in main; want exactly 1", name, len(pos))
			continue
		}
		if pos[0] > firstWorker {
			t.Errorf("%s (line %d) runs after %s (line %d) has started: a worker can reach the cut's Postgres fallback before its sink is installed",
				name, fset.Position(pos[0]).Line, firstWorkerWhat, fset.Position(firstWorker).Line)
		}
	}
}

func exprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprString(x.X) + "." + x.Sel.Name
	case *ast.CallExpr:
		return exprString(x.Fun) + "()"
	case *ast.FuncLit:
		return "func literal"
	case *ast.ParenExpr:
		return exprString(x.X)
	}
	return "?"
}

// TestDeclareIngestCutDeclaresEveryFallbackRefusal: the one declaration main makes under
// INGEST_TARGET=clickhouse turns on BOTH refusals — the database's (reads retired, the self-heal's spans
// refuse without their ClickHouse source) and the event store's (event-changing operations refuse
// without a Store) — so no cut path can see "not installed" as "Postgres".
func TestDeclareIngestCutDeclaresEveryFallbackRefusal(t *testing.T) {
	t.Cleanup(func() {
		database.SetPostgresEventsRetired(false)
		eventstore.Require(false)
	})
	eventstore.SetTarget(nil)
	declareIngestCut()
	if !database.PostgresEventsRetired() {
		t.Error("declareIngestCut did not retire Postgres events")
	}
	if _, err := eventstore.Resolve(); err != eventstore.ErrNotInstalled {
		t.Errorf("declareIngestCut: eventstore.Resolve with no store = %v; want ErrNotInstalled", err)
	}
}
