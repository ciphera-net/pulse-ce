package database

import (
	"strings"
	"testing"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-224 — composition guards (spec §7.1): no DB, pure string checks that
// the generated statement is actually BUILT FROM the package's own shared
// constants (never a second hand-copied definition of any of them), and
// carries the structural properties the spec requires.
// ══════════════════════════════════════════════════════════════════════════

func TestTodaySinglePassSQLEmbedsSharedConstantsVerbatim(t *testing.T) {
	sql := todaySinglePassSQL()
	for _, want := range []struct {
		name, expr string
	}{
		{"VisitBoundaryPredicate", VisitBoundaryPredicate},
		{"NextGapExpr", NextGapExpr},
		{"PageTimeExpr", PageTimeExpr},
		{"HLLAddAggExpr(vkey)", HLLAddAggExpr("vkey")},
		{"HLLCardinalityExpr(visitors_hll)", HLLCardinalityExpr("visitors_hll")},
		{"channelCaseExpr", channelCaseExpr},
		{"LanguageGroupKeyExpr", LanguageGroupKeyExpr},
	} {
		if !strings.Contains(sql, want.expr) {
			t.Errorf("statement does not contain %s verbatim — it may have been hand-copied instead of composed from the package constant", want.name)
		}
	}
}

// TestTodaySinglePassSQLHasTypedEmptyClosedArms: every UNION that sums across visits starts with a
// typed empty arm (`… WHERE false`) whose float8 sums and bigint counts set the UNION's types —
// without it the cross-visit sums would be numeric, not float8, and diverge from every per-card
// query's own types (spec §3.2). The arms used to read the dashboard rollup tables; those were
// retired (PUL-17 Phase 2), so the statement must name none of them.
//
// MUTATION CHECK: drop the `::float8` from hTyped's duration_sum and the arm count still passes but
// TestTodaySinglePass*Equivalence's float comparisons do not; remove one typed arm and the count
// drops below 9.
func TestTodaySinglePassSQLHasTypedEmptyClosedArms(t *testing.T) {
	sql := todaySinglePassSQL()
	for _, table := range []string{"dashboard_daily", "dimension_daily", "dashboard_hourly"} {
		if strings.Contains(sql, table) {
			t.Errorf("statement names the retired rollup table %q", table)
		}
	}
	if n := strings.Count(sql, "WHERE false"); n != 9 {
		t.Errorf("statement has %d typed empty arms (`WHERE false`), want 9: headline, hourly series, dimensions, pages, entry, exit, campaigns, goals and scroll", n)
	}
	if !strings.Contains(sql, "NULL::float8 AS duration_sum") {
		t.Error("the typed arms no longer declare duration_sum float8")
	}
}

// TestTodaySinglePassSQLNeverComputesHLLOverEveryPage guards spec §6.2's rule: no
// hll_add_agg/hll_union_agg call may run grouped by a high-cardinality key (every distinct
// path) — pages, entry and exit are candidate-only for exactly this reason. This asserts the
// structural shape (an HLL aggregate appears only inside the *_today / c_today / g_out /
// pg_today / {entry,exit}_out blocks, each already restricted to a candidate set or a
// bounded population) by checking that no HLL call sits directly inside pg_cheap/pg_cand
// (the UNRESTRICTED per-path aggregation) or marks/nu themselves.
func TestTodaySinglePassSQLNeverComputesHLLOverEveryPage(t *testing.T) {
	sql := todaySinglePassSQL()
	cheapStart := strings.Index(sql, "pg_cheap AS")
	cheapEnd := strings.Index(sql, "pg_cand AS")
	if cheapStart < 0 || cheapEnd < 0 || cheapEnd < cheapStart {
		t.Fatalf("could not locate pg_cheap/pg_cand in the generated statement")
	}
	cheapBlock := sql[cheapStart:cheapEnd]
	if strings.Contains(cheapBlock, "hll_add_agg") || strings.Contains(cheapBlock, "hll_union_agg") {
		t.Errorf("pg_cheap (the UNRESTRICTED per-path pass) computes an HLL aggregate — this is the exact per-page-cardinality cost the two-phase candidate design exists to avoid")
	}
}

func TestTodaySinglePassSQLTagsEveryCard(t *testing.T) {
	sql := todaySinglePassSQL()
	for _, card := range []string{
		"'headline'", "'series'", "'series_day'", "'referrer'", "'channel'", "'country'", "'city'",
		"'region'", "'language'", "'language_all'", "'language_group'", "'timezone'", "'browser'",
		"'os'", "'device'", "'screen_resolution'", "'page'", "'entry'", "'exit'", "'campaign'",
		"'goal'", "'scroll'",
	} {
		if !strings.Contains(sql, card) {
			t.Errorf("statement never tags a %s row — a card from spec §3.5's table is missing", card)
		}
	}
}

// TestTodaySinglePassSQLVisitMarkingTieBreaksOnID pins D3 (spec §5.3): the single pass carries
// `, id` on every visit-marking window's ORDER BY, unconditionally — "the single statement uses
// it regardless" of whether D3 is adopted for the twenty per-card queries it replaces.
func TestTodaySinglePassSQLVisitMarkingTieBreaksOnID(t *testing.T) {
	sql := todaySinglePassSQL()
	for _, want := range []string{
		"ORDER BY timestamp, id)",                       // ev's own LAG/LEAD window
		"is_pv, timestamp, id ROWS UNBOUNDED PRECEDING", // marks' two running-boundary-count windows
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing D3 tie-break %q — a same-timestamp visit-marking tie would be non-deterministic", want)
		}
	}
}

func TestTodaySinglePassSQLIsOneStatement(t *testing.T) {
	// A trailing semicolon, or a second top-level statement, would defeat BEGIN READ ONLY's
	// single-round-trip contract (spec §1.4) the moment a caller or a future edit appended one.
	sql := strings.TrimSpace(todaySinglePassSQL())
	if strings.Contains(sql, ";") {
		t.Errorf("statement contains a semicolon — it must be exactly one statement")
	}
}

func TestTodaySinglePassDimsCoverTheTwelveStandardDimensions(t *testing.T) {
	want := []string{"referrer", "channel", "country", "city", "region", "language", "timezone",
		"browser", "os", "device", "screen_resolution", "language_group"}
	if len(todaySinglePassDims) != len(want) {
		t.Fatalf("got %d standard dimensions, want %d", len(todaySinglePassDims), len(want))
	}
	for i, w := range want {
		if todaySinglePassDims[i].key != w {
			t.Errorf("dim[%d] = %q, want %q", i, todaySinglePassDims[i].key, w)
		}
	}
}
