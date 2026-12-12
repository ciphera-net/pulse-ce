//go:build !community

package api

// Plans ↔ allowlist parity.
//
// The failure this exists to prevent, in full: `pioneer` shipped on 27-04-2026
// as a real tier in internal/plans/plans.go — five switch arms, its own site
// cap, its own API budget — and AllowedBillingPlanID was never told. Nothing
// broke at compile time, nothing broke in any test, and the entitlement math was
// perfectly correct. The only symptom was that GrantPlanHandler answered 400 for
// the one plan that can ONLY be granted, so the production pioneer org was
// written with hand-SQL, which also skipped its org_audit_log entry. The gap
// survived four months and was found by a recon read, not by the build.
//
// A hardcoded list of plan ids in this file would inherit exactly that failure
// mode: the next tier's author would have to remember to update it, which is the
// thing they already forgot. So the list is DERIVED from plans.go's own syntax —
// every case label of every switch on a `planID string`, plus every key of
// planOrder. Add a tier to plans.go and this test starts demanding it be
// grantable, whether or not anyone remembered this file existed.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"sort"
	"strconv"
	"testing"

	"github.com/ciphera/pulse-backend/internal/billing"
)

// plansSourcePath is read rather than imported because the thing under test is
// the SET of ids plans.go enumerates, and Go gives a caller no way to ask a
// switch statement what it matches on.
const plansSourcePath = "../plans/plans.go"

// knownPlanIDsFloor is the set that must be discoverable for the parse itself to
// be trusted. Without it a plans.go refactor (switches folded into a map, the
// file renamed, the param renamed off `planID`) would make the AST walk return
// nothing and this test would pass vacuously while checking nothing at all —
// the "false green" shape where a check quietly stops measuring its subject.
// This floor never needs to grow: it is a liveness check on the parser, not the
// inventory. The inventory is whatever plans.go actually says.
var knownPlanIDsFloor = []string{"free", "solo", "team", "business", "pioneer", "opensource"}

// TestPlansAreGrantable pins that every plan id the entitlement functions know
// is accepted by AllowedBillingPlanID, which is the gate on
// POST /internal/admin/orgs/:id/grant-plan (GrantPlanHandler).
func TestPlansAreGrantable(t *testing.T) {
	known := planIDsDeclaredInPlansGo(t)

	for _, want := range knownPlanIDsFloor {
		if !slices.Contains(known, want) {
			t.Fatalf("parse of %s found %v, which is missing the known plan %q — "+
				"the AST walk has stopped seeing plans.go's plan ids, so this test is "+
				"no longer checking anything. Fix the walk before trusting a green run.",
				plansSourcePath, known, want)
		}
	}

	for _, planID := range known {
		if _, ok := AllowlistString(planID, "plan_id", AllowedBillingPlanID); !ok {
			t.Errorf("plan %q has entitlements in %s but is not in AllowedBillingPlanID: "+
				"GrantPlanHandler will answer 400 for it and the only way to put an org on "+
				"the plan is hand-SQL, which also skips the audit log. This is the pioneer "+
				"gap; add %q to AllowedBillingPlanID in validate.go.",
				planID, plansSourcePath, planID)
		}
	}
}

// TestGrantOnlyPlansAreUnpriced is the other half of the argument: listing a
// grant-only plan in AllowedBillingPlanID is safe precisely because the plan has
// no price. Every checkout / change-plan path calls GetPriceCentsOK straight
// after the allowlist and 400s a miss, so an unpriced id gets refused a line
// later instead of at the allowlist — it can never reach Mollie, and it can
// never become the €0 charge F-A22 exists to forbid. If someone ever adds one of
// these to priceCatalog, that reasoning collapses and this test says so.
func TestGrantOnlyPlansAreUnpriced(t *testing.T) {
	// "solo" and "team" joined this list on 11-09-2026: retired as purchasable,
	// still valid ids. "startups" had been missing since 05-09-2026.
	grantOnly := []string{"free", "pioneer", "opensource", "startups", "nonprofit", "solo", "team"}

	// Derived from the catalog rather than hardcoded, so a new pageview tier is
	// covered automatically. business is the sample of a priced plan — the only one.
	priced := billing.GetAllPrices()
	businessLimits, ok := priced["business"]
	if !ok || len(businessLimits) == 0 {
		t.Fatalf("price catalog has no limits for business; cannot derive the limits to probe")
	}
	limits := make([]int64, 0, len(businessLimits)+2)
	for limit := range businessLimits {
		limits = append(limits, limit)
	}
	limits = append(limits, PageviewLimitMin, PageviewLimitMax)

	for _, planID := range grantOnly {
		for _, interval := range AllowedBillingInterval {
			for _, limit := range limits {
				if cents, ok := billing.GetPriceCentsOK(planID, limit, interval); ok {
					t.Errorf("GetPriceCentsOK(%q, %d, %q) = %d, true — %q is meant to be "+
						"grant-only and unpriced. A price here makes it purchasable through "+
						"checkout, which the allowlist no longer blocks.",
						planID, limit, interval, cents, planID)
				}
			}
		}
	}
}

// planIDsDeclaredInPlansGo returns every plan id literal that plans.go matches
// on: the case labels of each switch over a `planID string` parameter, and the
// keys of the planOrder map.
func planIDsDeclaredInPlansGo(t *testing.T) []string {
	t.Helper()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, plansSourcePath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", plansSourcePath, err)
	}

	found := map[string]bool{}
	record := func(expr ast.Expr) {
		lit, ok := expr.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return
		}
		if s, err := strconv.Unquote(lit.Value); err == nil && s != "" {
			found[s] = true
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body == nil || !takesPlanIDParam(d.Type) {
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				sw, ok := n.(*ast.SwitchStmt)
				if !ok {
					return true
				}
				if tag, ok := sw.Tag.(*ast.Ident); !ok || tag.Name != "planID" {
					return true
				}
				for _, stmt := range sw.Body.List {
					clause, ok := stmt.(*ast.CaseClause)
					if !ok {
						continue
					}
					// clause.List is nil for `default:` — no ids to collect.
					for _, expr := range clause.List {
						record(expr)
					}
				}
				return true
			})
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if name.Name != "planOrder" || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.CompositeLit)
					if !ok {
						continue
					}
					for _, elt := range lit.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							record(kv.Key)
						}
					}
				}
			}
		}
	}

	ids := make([]string, 0, len(found))
	for id := range found {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// takesPlanIDParam reports whether the function signature has a `planID string`
// parameter — the marker for "this switch is over plan ids".
func takesPlanIDParam(ft *ast.FuncType) bool {
	if ft.Params == nil {
		return false
	}
	for _, field := range ft.Params.List {
		ident, ok := field.Type.(*ast.Ident)
		if !ok || ident.Name != "string" {
			continue
		}
		for _, name := range field.Names {
			if name.Name == "planID" {
				return true
			}
		}
	}
	return false
}
