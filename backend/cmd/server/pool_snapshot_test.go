package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// poolSnapshotMethods return the database client's CURRENT pool. Called, they are a snapshot.
var poolSnapshotMethods = map[string]bool{"GetDB": true, "DB": true, "WriterDB": true}

// TestBootNeverHandsAPoolSnapshotToAComponent: nothing in cmd/server passes the result of
// `x.GetDB()` / `x.DB()` / `x.WriterDB()` to a call or puts it in a composite literal. The database
// client swaps its pool on every Vault credential rotation (about every 53 minutes) and closes the
// old one ten seconds later (database.Client.Reconnect), so a component handed the *sql.DB at boot
// fails every statement with `sql: database is closed` from then on. That happened in production on
// 11-10-2026: main.go gave the ingest spool, the accepted counter and the drift check `db.GetDB()`,
// and every pod's spool, accepted counts and freshness row (acked_through reads the spool) stopped
// working about 53 minutes after boot. Hand over the method value (`db.GetDB`, an ingestch.Pool)
// so the pool is resolved per call. Calling a method on the result (`db.GetDB().QueryRowContext`)
// is per call and allowed.
//
// Mutation check: put `()` back after any `db.GetDB` handed to ingestch in main.go and this fails
// naming the line.
func TestBootNeverHandsAPoolSnapshotToAComponent(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	methodValues := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		isSnapshot := func(e ast.Expr) bool {
			call, ok := e.(*ast.CallExpr)
			if !ok || len(call.Args) != 0 {
				return false
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			return ok && poolSnapshotMethods[sel.Sel.Name]
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				for _, a := range n.Args {
					if isSnapshot(a) {
						t.Errorf("%s: %s is handed to %s: a pool snapshot breaks at the next credential rotation; pass the method value (%s) instead",
							fset.Position(a.Pos()), exprString(a), exprString(n.Fun), strings.TrimSuffix(exprString(a), "()"))
					}
					if sel, ok := a.(*ast.SelectorExpr); ok && poolSnapshotMethods[sel.Sel.Name] {
						methodValues++
					}
				}
			case *ast.CompositeLit:
				for _, el := range n.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						el = kv.Value
					}
					if isSnapshot(el) {
						t.Errorf("%s: %s is stored in a composite literal: a pool snapshot breaks at the next credential rotation",
							fset.Position(el.Pos()), exprString(el))
					}
				}
			}
			return true
		})
	}
	if methodValues < 6 {
		t.Fatalf("found only %d pool method values handed to components in cmd/server (the ingest spools, the accepted store, the drift checks); the matcher no longer sees the wiring", methodValues)
	}
}
