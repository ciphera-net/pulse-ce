package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
)

// "Match any" (dashboard plan R65; design an internal note): the wire, the two
// parsers, the compile, the keys, the Postgres refusal and the export's note. The end-to-end proof on ClickHouse is
// match_any_e2e_test.go.

func TestMatchAnyParses(t *testing.T) {
	pricing := database.DimensionFilter{Dimension: "page", Operator: "is", Values: []string{"/pricing"}}
	mobile := database.DimensionFilter{Dimension: "device", Operator: "is", Values: []string{"mobile"}}
	cases := []struct {
		raw     string
		want    database.PageFilters
		wantMsg string
	}{
		// Today's strings read as they always did.
		{raw: "v2:page|is|/pricing,device|is|mobile", want: database.PageFilters{Dimensions: []database.DimensionFilter{pricing, mobile}}},
		{raw: "any:v2:page|is|/pricing,device|is|mobile", want: database.PageFilters{Dimensions: []database.DimensionFilter{pricing, mobile}, Any: true}},
		// One filter: any and all are the same page, written as All so it keys and caches as it always has.
		{raw: "any:v2:page|is|/pricing", want: database.PageFilters{Dimensions: []database.DimensionFilter{pricing}}},
		{raw: "any:v2:", want: database.PageFilters{}},
		{raw: "any:page|is|/pricing,device|is|mobile", wantMsg: errMatchAnyNeedsV2},
		{raw: "any:v2:page|is|/pricing,event|is|signup", wantMsg: errMatchAnyWithEvents},
		{raw: "any:v2:page|is|/pricing,event_name|is|signup", wantMsg: errMatchAnyWithEvtName},
		// A reader that does not know the prefix reads a legacy string and refuses its first dimension.
		{raw: "v2:any:page|is|/pricing", wantMsg: "Unknown filter dimension: any:page"},
	}
	for _, c := range cases {
		got, msg := parsePageFilterString(c.raw)
		if msg != c.wantMsg {
			t.Errorf("%q: message %q, want %q", c.raw, msg, c.wantMsg)
			continue
		}
		if c.wantMsg != "" {
			continue
		}
		if got.Any != c.want.Any || len(got.Dimensions) != len(c.want.Dimensions) ||
			(len(c.want.Dimensions) > 0 && !reflect.DeepEqual(got.Dimensions, c.want.Dimensions)) {
			t.Errorf("%q: %+v, want %+v", c.raw, got, c.want)
		}
	}
}

func TestTheFlatParserRefusesMatchAny(t *testing.T) {
	// A reader still on ParseFilters holds a flat list, which cannot carry the mode: it would answer "Match all".
	if _, msg := parseFilterString("any:v2:page|is|/pricing,device|is|mobile"); msg != errFilterAnyNotHere {
		t.Fatalf("parseFilterString(any, two filters) = %q, want %q", msg, errFilterAnyNotHere)
	}
	// With one filter the page is All, which a flat list carries as it always has.
	if got, msg := parseFilterString("any:v2:page|is|/pricing"); msg != "" || len(got) != 1 {
		t.Fatalf("parseFilterString(any, one filter) = %v, %q; want the filter", got, msg)
	}
	// Saved filter sets validate through the dashboard's own parser, so a saved Any set is accepted where it is read.
	if _, msg := parsePageFilterString("any:v2:page|is|/pricing,device|is|mobile"); msg != "" {
		t.Fatalf("parsePageFilterString(any) = %q, want no refusal", msg)
	}
}

func TestMatchAnyCompilesTheSameClausesWithOr(t *testing.T) {
	filters := []database.DimensionFilter{
		{Dimension: "page", Operator: "is", Values: []string{"/pricing"}},
		{Dimension: "device", Operator: "is", Values: []string{"mobile"}},
	}
	allWhere, allArgs, allScope, err := chfilter.Compile(filters, "")
	if err != nil {
		t.Fatal(err)
	}
	anyWhere, anyArgs, anyScope, err := chfilter.CompileMatch(filters, "", true)
	if err != nil {
		t.Fatal(err)
	}
	// The same clauses in the same order: the arguments do not move.
	if !reflect.DeepEqual(allArgs, anyArgs) {
		t.Fatalf("args under any %v, under all %v: they must be the same values in the same order", anyArgs, allArgs)
	}
	if strings.Count(allWhere, " AND ") != 2 || strings.Contains(allWhere, " OR ") {
		t.Fatalf("all's where = %q", allWhere)
	}
	if !strings.HasPrefix(anyWhere, " AND ((") || strings.Count(anyWhere, ") OR (") != 1 || strings.Count(anyWhere, " AND ") != 1 {
		t.Fatalf("any's where = %q, want one AND opening one OR group", anyWhere)
	}
	// Under any the session form is the row form's OR, bare.
	if anyWhere != " AND ("+anyScope+")" || strings.Contains(anyScope, " AND ") || !strings.Contains(allScope, ") AND (") {
		t.Fatalf("scopes: any %q (where %q), all %q", anyScope, anyWhere, allScope)
	}
	// CompileMatch(false) is Compile exactly.
	w, a, s, _ := chfilter.CompileMatch(filters, "", false)
	if w != allWhere || s != allScope || !reflect.DeepEqual(a, allArgs) {
		t.Fatalf("CompileMatch(false) differs from Compile")
	}
	// The dashboard's compile carries the mode, so a build can refuse a page with Any that arrives without it.
	compiled, ok := compilePageFilter(database.PageFilters{Dimensions: filters, Any: true})
	if !ok || compiled == nil || !compiled.Any || compiled.Where != anyWhere {
		t.Fatalf("compilePageFilter(any) = %+v, %v", compiled, ok)
	}
}

func TestMatchAnyHasAKeyOfItsOwn(t *testing.T) {
	dims := []database.DimensionFilter{
		{Dimension: "page", Operator: "is", Values: []string{"/pricing"}},
		{Dimension: "device", Operator: "is", Values: []string{"mobile"}},
	}
	swapped := []database.DimensionFilter{dims[1], dims[0]}
	all := cache.PageFilterHash(database.PageFilters{Dimensions: dims})
	any := cache.PageFilterHash(database.PageFilters{Dimensions: dims, Any: true})
	// All keeps the key every filter had before the mode existed, so no cached key moves on deploy.
	if all != cache.FilterHash(dims) {
		t.Fatalf("All's key %s moved from FilterHash's %s", all, cache.FilterHash(dims))
	}
	if any == all {
		t.Fatalf("Any and All share the key %s: one page would be served the other's numbers", any)
	}
	// Any of A and B is any of B and A.
	if got := cache.PageFilterHash(database.PageFilters{Dimensions: swapped, Any: true}); got != any {
		t.Fatalf("Any's key depends on the filters' order: %s and %s", any, got)
	}
}

func TestPostgresLeavesRefuseMatchAny(t *testing.T) {
	ran := false
	leaf := func(context.Context) (int, error) { ran = true; return 1, nil }
	pf := database.PageFilters{Dimensions: []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/a"}}, {Dimension: "device", Operator: "is", Values: []string{"mobile"}}}, Any: true}
	if _, err := pgLeafForPage(pf, leaf)(context.Background()); !errors.Is(err, database.ErrMatchAnyNoPostgres) || ran {
		t.Fatalf("a Postgres leaf under Any: err %v, ran %v; want ErrMatchAnyNoPostgres and the leaf untouched", err, ran)
	}
	// It answers the 422 every shape ClickHouse cannot build gets.
	if !errors.Is(database.ErrMatchAnyNoPostgres, database.ErrPostgresEventsRetired) {
		t.Fatal("ErrMatchAnyNoPostgres does not wrap ErrPostgresEventsRetired")
	}
	pf.Any = false
	if v, err := pgLeafForPage(pf, leaf)(context.Background()); err != nil || v != 1 || !ran {
		t.Fatalf("a Postgres leaf under All: %v, %v, ran %v; want it to run", v, err, ran)
	}
}

func TestTheExportSaysWhenItsFiltersMatchAny(t *testing.T) {
	if got := exportFiltersLabel(false); got != "Filters: " {
		t.Fatalf("All's label = %q, want the label every export has carried", got)
	}
	if got := exportFiltersLabel(true); !strings.Contains(got, "match any") || !strings.HasPrefix(got, "Filters") {
		t.Fatalf("Any's label = %q", got)
	}
	in := &exportInput{PageviewFilters: []database.DimensionFilter{{Dimension: "page"}}, EventFilters: []database.DimensionFilter{{Dimension: "page"}}, Any: true}
	if !in.pageviewPage().Any || !in.eventPage().Any {
		t.Fatal("the export's tables lose Any when their pages are rebuilt from the flat lists")
	}
}

// TestPageFiltersRebuiltFromAPageKeepAny holds the design's rule 3 (section 4): a reader that rebuilds a page's
// filters from parts copies its event conditions AND its mode. The export and the dashboard's build each did so
// without the mode before Match any existed, which would have answered "Match all" for a "Match any" page. A
// literal that names Events took them from a parsed page, so it must name Any too.
func TestPageFiltersRebuiltFromAPageKeepAny(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	literal := regexp.MustCompile(`PageFilters\{[^}]*Events:[^}]*\}`)
	seen := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range literal.FindAllString(string(src), -1) {
			seen++
			if !strings.Contains(m, "Any:") {
				t.Errorf("%s: %s copies a page's event conditions without its Any", f, m)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no PageFilters literal with Events found: the scan no longer sees the code it guards")
	}
}
