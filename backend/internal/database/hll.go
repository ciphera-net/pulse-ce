package database

import "fmt"

// HLLLog2m, HLLRegWidth, HLLExpThresh and HLLSparseOn are the ONE set of `postgresql-hll`
// parameters every rollup sketch in the product is built with (PULSE-182, migration 207,
// design doc §3/§6a option A). A sketch built with one set of parameters cannot be unioned with
// one built under another — hll_union requires matching schema — so these constants, and
// HLLAddAggExpr below, are the single place that can ever set them. Nothing else in this codebase
// may spell out `14, 5, -1, 1` by hand.
//
//   - log2m=14      → 16,384 registers, ±0.81% standard error, ~10 KB per DENSE sketch. Chosen
//     for the scale design §3 sizes against (a 10M-pageview/month site's ~193k-237k
//     headline visitors/day): accurate enough that the error is smaller than the
//     day-to-day noise in the traffic itself, cheap enough that per-dimension-value
//     sketches barely register against the exact-table alternative.
//   - regwidth=5    → the extension's own default register width; nothing in this product's
//     scale needs the wider (and larger) option.
//   - expthresh=-1  → AUTO. Below the threshold the extension stores the exact SET of hashes
//     and HLLCardinality is EXACT — zero error — until the set is large enough
//     that the probabilistic estimator's own bound actually applies. A low-traffic
//     site-day or a long-tail dimension value therefore pays no accuracy cost at
//     all, not just a small one.
//   - sparseon=1    → stay in the small sparse representation as long as possible. A sketch
//     for a handful of visitors costs tens of bytes under this setting, not the
//     ~10 KB a dense sketch would cost regardless of how few keys it holds —
//     which matters because dimension_daily mints one sketch per (day, dimension,
//     value), and most values on most days are small.
//
// hll_union (the `||` operator, or hll_union_agg across rows) is register-wise MAX and therefore
// LOSSLESS: merging N days' sketches built under these parameters produces the same error bound
// as one sketch built directly over the whole N-day set. The error does not compound with the
// number of days or dimension-value sketches unioned — this is what makes "one sketch per
// site-local day" a sound basis for an arbitrary multi-day range read.
const (
	HLLLog2m     = 14
	HLLRegWidth  = 5
	HLLExpThresh = -1
	HLLSparseOn  = 1
)

// HLLAddAggExpr is the SQL aggregate expression that turns a column of raw text keys (always a
// vkey — COALESCE(MIN(visitor_id), session_id), migration 163, the SAME key every live headline
// and dimension card dedupes visitors on) into one HyperLogLog sketch over whatever rows the
// surrounding GROUP BY produces.
//
// Every statement that mints a sketch — the Postgres today statement (today_single_pass_sql.go);
// dashboard_daily and dimension_daily did until they were retired (PUL-17 Phase 2) — composes this
// function rather than spelling hll_add_agg(...) by hand, so the parameters above can never drift
// between two sketches that must one day be unioned together.
//
// 🔴 COALESCEd against hll_empty(...), and that is load-bearing, not decoration. hll_add_agg is
// an aggregate: over ZERO input rows (a day whose only traffic was retroactively convicted down
// to nothing, or a dimension value with no qualifying visits left after a prune) it returns SQL
// NULL, not an empty sketch — proven by TestDashboardRollupsSelfHealOnConvictionAndRestore (retired
// with dashboard_daily), which failed on exactly this ("converting NULL to float64", hll_cardinality(NULL) is NULL) the first
// time a fully-convicted day reached this expression. Every other counter in this schema already
// follows the "a day with nothing counted stores a real 0, never a missing value" rule (the
// COALESCE(SUM(...), 0) pattern throughout rollups.go); an HLL sketch is no exception; a day with
// zero visitors must report hll_cardinality = 0, the same measured zero COUNT(DISTINCT vkey)
// already gives it in visitors_day, not an absence a reader could mistake for "not computed".
func HLLAddAggExpr(keyExpr string) string {
	params := fmt.Sprintf("%d, %d, %d, %d", HLLLog2m, HLLRegWidth, HLLExpThresh, HLLSparseOn)
	return fmt.Sprintf("COALESCE(hll_add_agg(hll_hash_text(%s), %s), hll_empty(%s))", keyExpr, params, params)
}

// HLLCardinalityExpr is the READ side of the same contract: merge every already-built sketch in
// colExpr's column (hll_union_agg is register-wise MAX, lossless — see the package doc above) and
// read its estimated cardinality in one step. Every rollup-backed reader that answers a
// multi-day/multi-value "visitors" figure from a UNION of dashboard_daily/dimension_daily rows
// (PULSE-182 reader, §0) composes this rather than spelling the two calls separately, so a day
// with zero visitors (hll_empty(), never NULL — see HLLAddAggExpr above) reads a real 0 through
// the same path a populated sketch does.
//
// 🔴 COALESCEd to 0, and that is load-bearing, not decoration — the mirror image of
// HLLAddAggExpr's own COALESCE. hll_union_agg is an aggregate: over ZERO input ROWS (an empty
// site, an empty range, a dimension value with no closed-day AND no today row at all) it returns
// SQL NULL, not an empty sketch, and hll_cardinality(NULL) is NULL — proven by
// TestRollupReaderEmptySite, which failed on exactly this ("converting NULL to int") the first
// time an ungrouped headline aggregate reached this expression over a site with no rows at all.
// visitors is never a *float64/nullable field anywhere in this product (F11 reserves NULL for an
// unmeasured RATE, never a count) — a day or a dimension value with no qualifying traffic reports
// a real 0 visitors, exactly like visitors_day already does.
func HLLCardinalityExpr(colExpr string) string {
	return fmt.Sprintf("COALESCE(hll_cardinality(hll_union_agg(%s)), 0)::bigint", colExpr)
}
