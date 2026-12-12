package chfilter

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// allKnownDimensions is every dimension chfilter claims to compile — the same list
// dimensionColumn carries, plus "channel". Table-driven tests below iterate this rather than the
// map directly so failures name a stable, readable dimension rather than ranging over a map in
// nondeterministic order.
var allKnownDimensions = []string{
	"page", "referrer", "country", "city", "region", "browser", "os", "device",
	"screen_resolution", "utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content",
	"language", "timezone", "event_name", "channel",
}

// TestDimensionsAreValidPostgresDimensions guards ONE direction of the mirror between
// dimensionColumn and database's (unexported) dimensionToColumn: every dimension chfilter
// compiles must also be one Postgres's own ValidDimension accepts. It cannot guard the other
// direction (Postgres gaining a dimension chfilter has never heard of) because dimensionToColumn
// is unexported — there is no way to enumerate it from outside the database package. That gap is
// named, not hidden: see dimensionColumn's doc comment and the "Filters" section of
// an internal note
func TestDimensionsAreValidPostgresDimensions(t *testing.T) {
	for _, d := range allKnownDimensions {
		if !database.ValidDimension(d) {
			t.Errorf("chfilter knows dimension %q but database.ValidDimension rejects it", d)
		}
	}
	if database.ValidDimension("not-a-real-dimension") {
		t.Fatal("sanity check failed: database.ValidDimension accepted a nonsense dimension")
	}
}

// TestEmptyFiltersCompileToNeutral mirrors BuildFilterClause("")/BuildFilterPredicate("TRUE") on
// an empty filter list: where must be a no-op to append, sessionScope must be an always-true
// expression, and there must be no bound parameters.
func TestEmptyFiltersCompileToNeutral(t *testing.T) {
	where, args, sessionScope, err := Compile(nil, "UTC")
	if err != nil {
		t.Fatalf("Compile(nil): %v", err)
	}
	if where != "" {
		t.Errorf("where = %q, want empty", where)
	}
	if sessionScope != "1" {
		t.Errorf("sessionScope = %q, want \"1\"", sessionScope)
	}
	if args != nil {
		t.Errorf("args = %v, want nil", args)
	}
}

func TestUnknownDimensionErrors(t *testing.T) {
	_, _, _, err := Compile([]database.DimensionFilter{
		{Dimension: "not-a-real-dimension", Operator: "is", Values: []string{"x"}},
	}, "UTC")
	if err == nil {
		t.Fatal("expected an error for an unknown dimension, got nil")
	}
}

func TestUnknownOperatorErrors(t *testing.T) {
	_, _, _, err := Compile([]database.DimensionFilter{
		{Dimension: "country", Operator: "not-a-real-operator", Values: []string{"x"}},
	}, "UTC")
	if err == nil {
		t.Fatal("expected an error for an unknown operator, got nil")
	}
}

// TestArgCountMatchesPlaceholderCount is a mechanical guard against the exact class of bug the
// event-column registry's doc comment warns about: a "?" added or removed from the SQL text
// without the matching change to args. It counts placeholders textually and compares against
// len(args) for every operator x dimension x single/multi-value combination.
func TestArgCountMatchesPlaceholderCount(t *testing.T) {
	values := map[bool][]string{false: {"alpha"}, true: {"alpha", "beta", "gamma"}}

	for _, dim := range allKnownDimensions {
		for _, op := range []string{"is", "is_not", "contains", "not_contains"} {
			for _, multi := range []bool{false, true} {
				vals := values[multi]
				t.Run(dim+"/"+op+"/multi="+boolStr(multi), func(t *testing.T) {
					filters := []database.DimensionFilter{{Dimension: dim, Operator: op, Values: vals}}
					where, args, sessionScope, err := Compile(filters, "UTC")
					if err != nil {
						t.Fatalf("Compile: %v", err)
					}
					wantPlaceholders := len(vals)
					if got := strings.Count(where, "?"); got != wantPlaceholders {
						t.Errorf("where has %d '?' placeholders, want %d: %s", got, wantPlaceholders, where)
					}
					if got := strings.Count(sessionScope, "?"); got != wantPlaceholders {
						t.Errorf("sessionScope has %d '?' placeholders, want %d: %s", got, wantPlaceholders, sessionScope)
					}
					if len(args) != wantPlaceholders {
						t.Errorf("len(args) = %d, want %d", len(args), wantPlaceholders)
					}
				})
			}
		}
	}
}

// TestWhereAndSessionScopeAreTheSameClausesTwoWays pins the documented relationship between the
// two return values and rowClauses: both where and sessionScope are built from the EXACT same
// []string a single rowClauses call returns (Compile never calls it twice), where joining them
// with database.BuildFilterClause's convention (" AND " before each clause) and sessionScope with
// database.BuildFilterPredicate's (each clause parenthesized, joined by ") AND ("). This is a
// white-box test, calling rowClauses directly, because the two renderings' own separators (" AND
// " in one, ") AND (" in the other) can themselves appear INSIDE a single multi-value clause
// (e.g. not_contains's "(col NOT ILIKE ? AND col NOT ILIKE ?)"), which makes splitting either
// rendered string back into clauses by its separator ambiguous — reconstructing from the known
// clause list sidesteps that rather than relying on fragile string surgery.
func TestWhereAndSessionScopeAreTheSameClausesTwoWays(t *testing.T) {
	filters := []database.DimensionFilter{
		{Dimension: "country", Operator: "is", Values: []string{"BE"}},
		{Dimension: "browser", Operator: "not_contains", Values: []string{"bot", "crawler"}},
	}
	clauses, clauseArgs, err := rowClauses(filters)
	if err != nil {
		t.Fatalf("rowClauses: %v", err)
	}
	wantWhere := " AND " + strings.Join(clauses, " AND ")
	wantScope := "(" + strings.Join(clauses, ") AND (") + ")"

	where, args, sessionScope, err := Compile(filters, "UTC")
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if where != wantWhere {
		t.Errorf("where = %q, want %q", where, wantWhere)
	}
	if sessionScope != wantScope {
		t.Errorf("sessionScope = %q, want %q", sessionScope, wantScope)
	}
	if len(args) != len(clauseArgs) {
		t.Errorf("Compile args len = %d, rowClauses args len = %d", len(args), len(clauseArgs))
	}
}

// TestChannelUsesClassifierExpression confirms the "channel" dimension compiles against the
// classifier expression (not a literal "channel" column, which does not exist on the events
// table in either engine) and that it is parenthesized before the operator is applied, exactly
// as filterRowClauses wraps channelCaseExpr for every operator.
func TestChannelUsesClassifierExpression(t *testing.T) {
	where, args, _, err := Compile([]database.DimensionFilter{
		{Dimension: "channel", Operator: "is", Values: []string{"Organic Search"}},
	}, "UTC")
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !strings.Contains(where, "CASE") || !strings.Contains(where, "utm_medium") {
		t.Errorf("channel filter did not compile against the classifier expression: %s", where)
	}
	if len(args) != 1 || args[0] != "Organic Search" {
		t.Errorf("args = %v, want [\"Organic Search\"]", args)
	}
}

// TestContainsWrapsValueInWildcardsAsOneParam asserts the bound parameter carries the '%'
// wildcards, not the SQL text — "contains"/"not_contains" must never concatenate a value into
// the query, and the wildcard wrapping is data (part of the bound string), not syntax.
func TestContainsWrapsValueInWildcardsAsOneParam(t *testing.T) {
	_, args, _, err := Compile([]database.DimensionFilter{
		{Dimension: "page", Operator: "contains", Values: []string{"pricing"}},
	}, "UTC")
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if len(args) != 1 || args[0] != "%pricing%" {
		t.Errorf("args = %v, want [\"%%pricing%%\"]", args)
	}
}

// TestValuesNeverConcatenatedIntoSQL is an injection-style guard: a value carrying SQL
// metacharacters must appear ONLY in args, never spliced into the returned SQL text — "bound
// parameters only" is a hard requirement of PULSE-236's filter stream, not a style preference.
func TestValuesNeverConcatenatedIntoSQL(t *testing.T) {
	evil := "'; DROP TABLE events; --"
	for _, op := range []string{"is", "is_not", "contains", "not_contains"} {
		where, args, sessionScope, err := Compile([]database.DimensionFilter{
			{Dimension: "country", Operator: op, Values: []string{evil}},
		}, "UTC")
		if err != nil {
			t.Fatalf("Compile(%s): %v", op, err)
		}
		if strings.Contains(where, "DROP TABLE") || strings.Contains(sessionScope, "DROP TABLE") {
			t.Fatalf("op %s: filter value leaked into SQL text: where=%q sessionScope=%q", op, where, sessionScope)
		}
		found := false
		for _, a := range args {
			if s, ok := a.(string); ok && strings.Contains(s, "DROP TABLE") {
				found = true
			}
		}
		if !found {
			t.Fatalf("op %s: filter value did not reach args at all", op)
		}
	}
}

// TestPgCompatibleLikePattern pins every case pgCompatibleLikePattern's doc comment claims,
// measured directly against both engines (see that comment for the exact psql/ClickHouse-HTTP
// probes). Each case names the value, the pattern this function must produce, and — in the
// comment — what matching it against would have to do in Postgres for the two to agree.
func TestPgCompatibleLikePattern(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"plain value, no metacharacters", "pricing", "%pricing%"},
		{"bare percent is a real wildcard", "%", "%%%"},
		{"bare underscore is a real wildcard", "_", "%_%"},
		{"escaped percent stays a literal percent", `100\%`, `%100\%%`},
		{"escaped underscore stays a literal underscore", `a\_b`, `%a\_b%`},
		{"escaped backslash is one literal backslash", `a\\b`, `%a\\b%`},
		// The case this function exists for: Postgres drops the backslash and forces the
		// following ordinary character literal, so the EFFECTIVE pattern has no backslash
		// in it — "contains" a backslash followed by an ordinary char never requires the
		// stored value to literally contain that backslash.
		{"backslash before an ordinary character is dropped", `O'Brien\special`, "%O'Brienspecial%"},
		{"backslash before an ordinary character, unicode", `caf\é`, "%café%"},
		// A value ending in a lone (unpaired) backslash consumes the WRAPPING trailing '%',
		// turning it from a wildcard into a required literal '%' — see the doc comment's
		// boundary-interaction paragraph and its two psql probes.
		{"trailing unpaired backslash eats the wrapping wildcard", `foo\`, `%foo\%`},
		{"trailing PAIRED backslashes do not eat the wrapping wildcard", `foo\\`, `%foo\\%`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pgCompatibleLikePattern(tc.value); got != tc.want {
				t.Errorf("pgCompatibleLikePattern(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// TestPageScrollColumnsAreTheFilterColumns: the scroll read partitions each `by` on the column a
// `<by> is <value>` filter compares, so a row of its answer is the filtered dashboard's scroll
// depth by construction.
func TestPageScrollColumnsAreTheFilterColumns(t *testing.T) {
	for _, by := range database.PageScrollDimensions {
		col, ok := database.PageScrollColumn(by)
		if !ok {
			t.Fatalf("PageScrollColumn(%q) unknown", by)
		}
		if want := dimensionColumn[by]; col != want {
			t.Errorf("by=%s partitions on %q; the filter compares %q", by, col, want)
		}
		clause, _, err := rowClauses([]database.DimensionFilter{{Dimension: by, Operator: "is", Values: []string{"x"}}})
		if err != nil || len(clause) != 1 || clause[0] != col+" = ?" {
			t.Errorf("by=%s: the is-filter renders %v (%v), want %q", by, clause, err, col+" = ?")
		}
	}
}
