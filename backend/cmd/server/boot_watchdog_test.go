package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"
)

// TestBootStartsEveryWorkerLoopInItsOwnGoroutine: a METHOD call in main that hands a worker value
// the process-lifetime context (workerCtx) and is named like a loop (Start…/Run) must be the call of
// a `go` statement. (A package-level Start…(workerCtx), e.g. jobs.StartReportSchedules or
// installsilent.Start, is this codebase's spawn-and-return shape and is not checked.) Such a call returns only at shutdown, so made synchronously it stops boot there —
// what happened on 11-10-2026: `retention.NewEventDeletionWorker(db, alerter).Start(workerCtx)`
// without `go` halted the cut's first production boot after the events lane, before the engagement
// lane and the HTTP listener, and the liveness probe killed every pod.
//
// Mutation check: drop the `go` in front of any `….Start(workerCtx)` in main.go and this fails
// naming it.
func TestBootStartsEveryWorkerLoopInItsOwnGoroutine(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	pkgNames := map[string]bool{}
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		if imp.Name != nil {
			pkgNames[imp.Name.Name] = true
			continue
		}
		parts := strings.Split(p, "/")
		pkgNames[parts[len(parts)-1]] = true
		if len(parts) > 1 { // github.com/redis/go-redis/v9 is package redis-ish: name both
			pkgNames[strings.TrimPrefix(parts[len(parts)-2], "go-")] = true
		}
	}
	inGo := map[*ast.CallExpr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if g, ok := n.(*ast.GoStmt); ok {
			inGo[g.Call] = true
		}
		return true
	})
	checked := 0
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !workerStart.MatchString(sel.Sel.Name) {
			return true
		}
		if id, isIdent := sel.X.(*ast.Ident); isIdent && pkgNames[id.Name] {
			return true // a package-level function, not a worker's method
		}
		for _, a := range call.Args {
			if id, ok := a.(*ast.Ident); ok && id.Name == "workerCtx" {
				checked++
				if !inGo[call] {
					t.Errorf("%s: %s(workerCtx) is called synchronously; a worker loop must run in its own goroutine (`go %s(workerCtx)`), or boot stops here",
						fset.Position(call.Pos()), exprString(call.Fun), exprString(call.Fun))
				}
			}
		}
		return true
	})
	if checked < 15 {
		t.Fatalf("found only %d worker method starts taking workerCtx in main.go; the matcher no longer sees main's workers", checked)
	}
}

// TestBootWatchdogFiresWhenBootStalls: undisarmed, the watchdog fires once with the last stage.
func TestBootWatchdogFiresWhenBootStalls(t *testing.T) {
	fired := make(chan string, 1)
	w := startBootWatchdog(50*time.Millisecond, func(stage string, _ time.Duration) { fired <- stage })
	w.SetStage("opening the ingest lanes")
	select {
	case got := <-fired:
		if got != "opening the ingest lanes" {
			t.Fatalf("fired with stage %q, want the last stage set", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watchdog did not fire on a stalled boot")
	}
}

// TestBootWatchdogStaysQuietOnceDisarmed: Done before the deadline means no fire (and Done twice
// is safe).
func TestBootWatchdogStaysQuietOnceDisarmed(t *testing.T) {
	fired := make(chan string, 1)
	w := startBootWatchdog(100*time.Millisecond, func(stage string, _ time.Duration) { fired <- stage })
	w.Done()
	w.Done()
	select {
	case got := <-fired:
		t.Fatalf("a disarmed watchdog fired (stage %q)", got)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestBootDeadlineFromEnv(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want time.Duration
	}{{"", defaultBootDeadline}, {"60s", 60 * time.Second}, {"nonsense", defaultBootDeadline}, {"-5s", defaultBootDeadline}} {
		t.Setenv(bootDeadlineEnv, tc.v)
		if got := bootDeadline(); got != tc.want {
			t.Errorf("%s=%q: got %s, want %s", bootDeadlineEnv, tc.v, got, tc.want)
		}
	}
}
