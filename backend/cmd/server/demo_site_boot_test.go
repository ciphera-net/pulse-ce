package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
)

// TestDemoSiteGeneratorBootRule (PUL-34 PR 3b): DEMO_SITE_GENERATOR=on refuses to start unless the ingest
// cut is on AND the writer identity is configured, naming whichever is missing (both, on staging); with
// the flag off nothing is ever refused, whatever else is configured. Every flag x cut x writer
// combination, plus the shapes that matter: production (cut, writer), staging (no ClickHouse at all), a
// writer without its address, and the ingest identity alone, which must not stand in for the writer.
//
// Mutation checks: return nil from demoSiteBootError, drop the cut check, drop the writer check, accept
// the ingest identity as the writer, or refuse with the flag off — each fails here.
func TestDemoSiteGeneratorBootRule(t *testing.T) {
	const (
		cutNeed    = "INGEST_TARGET=clickhouse"
		writerNeed = "CLICKHOUSE_WRITER_USERNAME"
	)
	for _, tc := range []struct {
		name      string
		generator bool
		cut       bool
		cfg       config.Config // the ClickHouse identities, as Load leaves them
		wantNeeds []string      // substrings the refusal must carry; empty means no refusal
		wantNot   []string      // substrings it must not carry
	}{
		{"off, production shape", false, true, writerCfg(), nil, nil},
		{"off, staging shape", false, false, config.Config{}, nil, nil},
		{"off, no cut with a writer", false, false, writerCfg(), nil, nil},
		{"off, cut with no writer", false, true, config.Config{}, nil, nil},
		{"on, cut and writer (production)", true, true, writerCfg(), nil, nil},
		{"on, no cut", true, false, writerCfg(), []string{cutNeed}, []string{writerNeed}},
		{"on, no writer", true, true, config.Config{ClickHouseAddr: "ch:9000"}, []string{writerNeed}, []string{cutNeed}},
		{"on, neither (staging)", true, false, config.Config{}, []string{cutNeed, writerNeed}, nil},
		{"on, a writer without its address", true, true, config.Config{ClickHouseWriterUsername: "pulse_backend_writer", ClickHouseWriterPassword: "w"}, []string{writerNeed}, []string{cutNeed}},
		{"on, the ingest identity alone", true, true, config.Config{
			ClickHouseAddr: "ch:9000", ClickHouseIngestUsername: "pulse_ingest", ClickHouseIngestPassword: "i",
		}, []string{writerNeed}, []string{cutNeed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.DemoSiteGenerator = tc.generator
			err := demoSiteBootError(&cfg, tc.cut)
			if len(tc.wantNeeds) == 0 {
				if err != nil {
					t.Fatalf("refused: %v; want the server to start", err)
				}
				return
			}
			if err == nil {
				t.Fatal("DEMO_SITE_GENERATOR=on started without what the generator writes through")
			}
			for _, want := range append([]string{"DEMO_SITE_GENERATOR=on"}, tc.wantNeeds...) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			for _, not := range tc.wantNot {
				if strings.Contains(err.Error(), not) {
					t.Errorf("the refusal names %q although that is configured: %v", not, err)
				}
			}
		})
	}
}

func writerCfg() config.Config {
	return config.Config{
		ClickHouseAddr:           "ch:9000",
		ClickHouseWriterUsername: "pulse_backend_writer", ClickHouseWriterPassword: "w",
		ClickHouseIngestUsername: "pulse_ingest", ClickHouseIngestPassword: "i",
	}
}

// TestMainRunsTheDemoSiteBootRuleBeforeAnythingStarts pins the wiring the way TestMainRoutesTheIngestPath...
// pins the ingest identity's: main calls demoSiteBootError exactly once, with (cfg, ingestCut), on the
// error path logs and exits 1, and does it before the first goroutine or worker start, so a pod that
// must be refused has started nothing.
//
// Mutation checks: delete the call, pass another cut value, drop the os.Exit, or move the call after
// `go agg.Start(workerCtx)` — each fails here.
func TestMainRunsTheDemoSiteBootRuleBeforeAnythingStarts(t *testing.T) {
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

	var rule []*ast.IfStmt
	firstStart, firstStartWhat := token.NoPos, ""
	noteStart := func(pos token.Pos, what string) {
		if firstStart == token.NoPos || pos < firstStart {
			firstStart, firstStartWhat = pos, what
		}
	}
	ast.Inspect(mainFn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt:
			if as, ok := x.Init.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
				if call, ok := as.Rhs[0].(*ast.CallExpr); ok && exprString(call.Fun) == "demoSiteBootError" {
					rule = append(rule, x)
				}
			}
		case *ast.GoStmt:
			noteStart(x.Pos(), "go "+exprString(x.Call.Fun))
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && workerStart.MatchString(sel.Sel.Name) {
				if _, exempt := startsThatTouchNoStoredEvents[exprString(x.Fun)]; !exempt {
					noteStart(x.Pos(), exprString(x.Fun))
				}
			}
		}
		return true
	})
	if firstStart == token.NoPos {
		t.Fatal("found no goroutine or worker start in main: the matcher is broken")
	}
	if len(rule) != 1 {
		t.Fatalf("main calls demoSiteBootError in %d `if err := ...; err != nil` statements; want exactly 1", len(rule))
	}
	ifs := rule[0]
	call := ifs.Init.(*ast.AssignStmt).Rhs[0].(*ast.CallExpr)
	if len(call.Args) != 2 || exprString(call.Args[0]) != "cfg" || exprString(call.Args[1]) != "ingestCut" {
		t.Errorf("demoSiteBootError is called with %d argument(s) (%s); want (cfg, ingestCut): the cut main declared, not a value of its own",
			len(call.Args), argStrings(call.Args))
	}
	if cond, ok := ifs.Cond.(*ast.BinaryExpr); !ok || cond.Op != token.NEQ || exprString(cond.X) != "err" || exprString(cond.Y) != "nil" {
		t.Errorf("the refusal is not guarded by `err != nil`")
	}
	exits := false
	ast.Inspect(ifs.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && exprString(c.Fun) == "os.Exit" && len(c.Args) == 1 {
			if lit, ok := c.Args[0].(*ast.BasicLit); ok && lit.Value == "1" {
				exits = true
			}
		}
		return true
	})
	if !exits {
		t.Error("the refusal does not os.Exit(1): the server would go on to start")
	}
	if ifs.Pos() > firstStart {
		t.Errorf("the boot rule (line %d) runs after %s (line %d) has started something: a refused pod must start nothing",
			fset.Position(ifs.Pos()).Line, firstStartWhat, fset.Position(firstStart).Line)
	}
}

func argStrings(args []ast.Expr) string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = exprString(a)
	}
	return strings.Join(out, ", ")
}
