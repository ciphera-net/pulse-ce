package database

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"time"
)

// ─── PULSE-236 Track F2 — a reusable, generic shadow comparator ───────────────────────────────
//
// Plan: an internal note §2 F2. This generalises #956
// (internal/api/dashboard_engine.go's shadowCompareDashboardEngine / tspShadowDiffs /
// classifyShadowSkew), which is hand-written for exactly one typed result (*DashboardResponse):
// every new router surface (Track A onward) would otherwise need its own hand-rolled "diff every
// field" function, repeating that file's own shape one surface at a time. ShadowDiff below does
// the SAME structural comparison — ranks and ties via order-sensitive slice/array walking, NULL
// vs 0 via a dedicated "nilness" label distinct from a value mismatch, provenance fields via a
// `shadow:"ignore"` struct tag a surface's own result type opts into — but by reflection over
// ANY typed result, so it needs writing once, here, rather than once per surface.
//
// This lives in package database (not internal/analytics/chread, which cannot be imported here —
// see chread_dispatch.go's own header) because it is pure, generic, and has zero dependency on
// chdash/chfilter: reflect and the standard library are all it needs. routeRead's shadow branch
// (chread_dispatch.go) is the one caller today; a future surface's own equivalence test (F3) is
// the other.

// shadowIgnoreTag is the struct tag value ShadowDiff treats as "this field is provenance, never
// part of the comparison" — e.g. which engine answered, a cache flag, a request id: fields that
// are EXPECTED to differ between the Postgres and ClickHouse builds of the same answer, by
// construction, and must never be reported as a mismatch. A surface's result type opts a field
// out with `shadow:"ignore"` on its struct tag; ShadowSnapshotAt (below) is the usual reason a
// field needs this, since the whole point of that method is to expose two instants that legitimately differ.
const shadowIgnoreTag = "ignore"

// shadowFloatRelativeTolerance is p224vFloatsClose's own 1e-9 relative tolerance (plan §0.1
// point 2: "averages within the existing 1e-9 relative tolerance"), reused here rather than
// reinvented so a shadow comparison in production and an equivalence test in CI apply the exact
// same notion of "close enough" to a float64 that is a sum-of-many-values average rather than an
// exact integer ratio. today_single_pass_pulse224_verification_test.go's own p224vFloatsClose
// doc comment has the measured real-scale case (1.8e-13 relative, pure IEEE754 summation-order
// noise between the two engines) this tolerance exists to absorb without ever widening enough to
// also absorb a REAL divergence.
const shadowFloatRelativeTolerance = 1e-9

// ShadowFieldDiff is one leaf value ShadowDiff found to differ between two typed results. Path
// is a dotted/bracketed field path ("Stats.Pageviews", "TopPages[3].Visitors", "TopPages.len",
// "Stats.nilness") — the ONLY part of a diff that is ever safe to log (chread_dispatch.go's own
// shadow-compare goroutine logs diffs[0].Path and nothing else: a visitor-supplied path, referrer
// or goal name must never reach a log line, the same rule shadowCompareDashboardEngine's own doc
// comment states for tspShadowDiffs). Numeric/GotNumeric/WantNumeric are populated only for a
// leaf whose Kind is an integer or float type, which is what lets ClassifyShadowDiff bound a diff
// by a measured late-row count the same way shadowDiffExplainedByLateRows does for the
// dashboard's own hand-written label set — generalised to work from the diff's OWN recorded
// magnitude instead of a per-label switch statement naming every field by hand.
type ShadowFieldDiff struct {
	Path                    string
	Numeric                 bool
	GotNumeric, WantNumeric float64
}

// ShadowDiff performs a structural, order-sensitive, reflection-based comparison of got against
// want (the ClickHouse and Postgres builds of the same answer, in that order — the order matters
// only for which number lands in GotNumeric vs WantNumeric, never for which diffs are found) and
// returns one ShadowFieldDiff per leaf value that differs. An empty, nil result means the two
// are equivalent under every rule below.
//
// Rules, in the order a caller is most likely to hit them:
//   - A struct field tagged `shadow:"ignore"` is skipped entirely — never visited, never a diff,
//     regardless of what its own value is on either side (provenance fields: this file's own
//     header comment).
//   - time.Time compares via Equal, never field-by-field (a wall/monotonic reading difference
//     between two Go values representing the identical instant must never be reported as a
//     diff — reflect's own default struct walk would see different internal fields for the
//     same instant and falsely report one).
//   - A pointer or interface: nil-ness is checked FIRST and labelled ".nilness" when it differs,
//     distinct from and never conflated with a value difference on the pointee — this is the
//     literal "NULL vs 0" case the plan names: *int(nil) vs a pointer to 0 is a nilness diff,
//     never silently read as "0 vs 0" by auto-dereferencing, and never read as a value diff
//     either (a value diff requires BOTH sides to have a value to compare). Both nil: equal,
//     stop. Both non-nil: recurse on the pointee.
//   - A slice or array: nil-ness (slice only; an array cannot be nil) is checked first, same
//     ".nilness" label, for the identical reason a nil slice and an empty slice are different
//     JSON (`null` vs `[]`) and different product behaviour. Otherwise a length difference is
//     reported as ".len" (Numeric, so a later comparison against lateRows can bound it exactly
//     like a dashboard card's own "page.count" label), and every INDEX up to the common length
//     is compared and labelled "[i]..." — order-sensitive by construction, which is what makes
//     this comparator correct for "ranks": a top-N list in a different order IS a real
//     difference (ties at a cutoff order differently between Postgres's collation and
//     ClickHouse's byte ordering, plan §4.2.6 — a known, accepted, not-yet-fixed divergence;
//     ShadowDiff's job is to FIND it, not to silently tolerate it on this comparator's own
//     authority).
//   - A map: nil-ness first, same label; otherwise every key present on EITHER side is visited
//     (a key on one side only is a diff at that key's own path), recursing on shared keys.
//   - An integer, float, string or bool leaf: compared by value. A float uses
//     shadowFloatRelativeTolerance UNLESS want is exactly 0, in which case got must also be
//     exactly 0 (p224vFloatsClose's own "if *want == 0" branch, reused verbatim: a relative
//     tolerance is meaningless against a zero denominator).
//   - Anything else (a channel, a func, an unexported-field-only struct reflect cannot walk
//     further into, etc.): reflect.DeepEqual, so ShadowDiff never panics or silently skips a
//     type it was not specifically written for — it degrades to "equal or not", never to
//     "never checked".
func ShadowDiff[T any](got, want T) []ShadowFieldDiff {
	var out []ShadowFieldDiff
	shadowDiffValue(reflect.ValueOf(got), reflect.ValueOf(want), "", &out)
	return out
}

var shadowTimeType = reflect.TypeOf(time.Time{})

func shadowDiffValue(g, w reflect.Value, path string, out *[]ShadowFieldDiff) {
	if !g.IsValid() || !w.IsValid() {
		if g.IsValid() != w.IsValid() {
			*out = append(*out, ShadowFieldDiff{Path: path + ".nilness"})
		}
		return
	}

	switch g.Kind() {
	case reflect.Ptr, reflect.Interface:
		gNil, wNil := g.IsNil(), w.IsNil()
		if gNil != wNil {
			*out = append(*out, ShadowFieldDiff{Path: path + ".nilness"})
			return
		}
		if gNil {
			return
		}
		shadowDiffValue(g.Elem(), w.Elem(), path, out)

	case reflect.Struct:
		if g.Type() == shadowTimeType {
			gt, wt := g.Interface().(time.Time), w.Interface().(time.Time)
			if !gt.Equal(wt) {
				*out = append(*out, ShadowFieldDiff{Path: shadowLeafPath(path)})
			}
			return
		}
		t := g.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue // unexported: reflect cannot read it on an arbitrary caller's type anyway
			}
			if f.Tag.Get("shadow") == shadowIgnoreTag {
				continue
			}
			shadowDiffValue(g.Field(i), w.Field(i), shadowJoinPath(path, f.Name), out)
		}

	case reflect.Slice:
		gNil, wNil := g.IsNil(), w.IsNil()
		if gNil != wNil {
			*out = append(*out, ShadowFieldDiff{Path: path + ".nilness"})
			return
		}
		shadowDiffSliceLike(g, w, path, out)

	case reflect.Array:
		shadowDiffSliceLike(g, w, path, out)

	case reflect.Map:
		gNil, wNil := g.IsNil(), w.IsNil()
		if gNil != wNil {
			*out = append(*out, ShadowFieldDiff{Path: path + ".nilness"})
			return
		}
		shadowDiffMap(g, w, path, out)

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		gi, wi := g.Int(), w.Int()
		if gi != wi {
			*out = append(*out, ShadowFieldDiff{Path: shadowLeafPath(path), Numeric: true, GotNumeric: float64(gi), WantNumeric: float64(wi)})
		}

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		gu, wu := g.Uint(), w.Uint()
		if gu != wu {
			*out = append(*out, ShadowFieldDiff{Path: shadowLeafPath(path), Numeric: true, GotNumeric: float64(gu), WantNumeric: float64(wu)})
		}

	case reflect.Float32, reflect.Float64:
		gf, wf := g.Float(), w.Float()
		if !shadowFloatsClose(gf, wf) {
			*out = append(*out, ShadowFieldDiff{Path: shadowLeafPath(path), Numeric: true, GotNumeric: gf, WantNumeric: wf})
		}

	case reflect.String:
		if g.String() != w.String() {
			*out = append(*out, ShadowFieldDiff{Path: shadowLeafPath(path)})
		}

	case reflect.Bool:
		if g.Bool() != w.Bool() {
			*out = append(*out, ShadowFieldDiff{Path: shadowLeafPath(path)})
		}

	default:
		if !reflect.DeepEqual(g.Interface(), w.Interface()) {
			*out = append(*out, ShadowFieldDiff{Path: shadowLeafPath(path)})
		}
	}
}

// shadowDiffSliceLike handles both Slice (nil already ruled out by the caller) and Array.
func shadowDiffSliceLike(g, w reflect.Value, path string, out *[]ShadowFieldDiff) {
	gl, wl := g.Len(), w.Len()
	if gl != wl {
		*out = append(*out, ShadowFieldDiff{Path: path + ".len", Numeric: true, GotNumeric: float64(gl), WantNumeric: float64(wl)})
	}
	n := gl
	if wl < n {
		n = wl
	}
	for i := 0; i < n; i++ {
		shadowDiffValue(g.Index(i), w.Index(i), fmt.Sprintf("%s[%d]", path, i), out)
	}
}

func shadowDiffMap(g, w reflect.Value, path string, out *[]ShadowFieldDiff) {
	seen := make(map[string]bool, g.Len())
	iter := g.MapRange()
	for iter.Next() {
		k := iter.Key()
		ks := shadowMapKeyString(k)
		seen[ks] = true
		wv := w.MapIndex(k)
		kp := fmt.Sprintf("%s[%s]", path, ks)
		if !wv.IsValid() {
			*out = append(*out, ShadowFieldDiff{Path: kp + ".nilness"})
			continue
		}
		shadowDiffValue(iter.Value(), wv, kp, out)
	}
	iter = w.MapRange()
	for iter.Next() {
		k := iter.Key()
		ks := shadowMapKeyString(k)
		if seen[ks] {
			continue
		}
		kp := fmt.Sprintf("%s[%s]", path, ks)
		*out = append(*out, ShadowFieldDiff{Path: kp + ".nilness"})
	}
}

func shadowMapKeyString(k reflect.Value) string {
	if k.Kind() == reflect.String {
		return k.String()
	}
	return fmt.Sprintf("%v", k.Interface())
}

// shadowLeafPath returns path itself, or "." (never the empty string) when path is empty — only
// possible when T itself is a bare leaf type (ShadowDiff[string], as F1's own fabricated test
// surface uses), so a diff still has a non-empty, loggable Path.
func shadowLeafPath(path string) string {
	if path == "" {
		return "."
	}
	return path
}

func shadowJoinPath(path, field string) string {
	if path == "" {
		return field
	}
	return path + "." + field
}

// shadowFloatsClose is p224vFloatsClose's own rule (today_single_pass_pulse224_verification_test.go),
// restated as a boolean rather than a *testing.T assertion so production code can use it too: want
// == 0 demands got be exactly 0 (a relative tolerance is meaningless against a zero denominator),
// otherwise the relative difference must be within shadowFloatRelativeTolerance.
func shadowFloatsClose(got, want float64) bool {
	if want == 0 {
		return got == 0
	}
	rel := math.Abs(got-want) / math.Abs(want)
	return rel <= shadowFloatRelativeTolerance
}

// ─── Skew classification (design doc §5.4) ─────────────────────────────────────────────────────

// ShadowSnapshotAt is implemented by a typed result that can report the engine-side instant its
// own answer is accurate THROUGH — design doc
// an internal note §5.4's own `S` (the Postgres
// build's snapshot, time.Now() at dispatch) and `SnapshotAt = min(S, W*)` (ClickHouse's achieved
// watermark-bounded snapshot). Optional: a result type that does not implement it is compared
// STRICTLY by ClassifyShadowDiff below — any diff is "mismatch", with no ingest-skew allowance,
// which is the safe default (never invent a skew window this type never promised). A field
// backing this method on a result struct that is ALSO walked by ShadowDiff should carry
// `shadow:"ignore"` — the two engines' own snapshot instants are EXPECTED to differ (ClickHouse's
// is bounded by its own watermark wait; Postgres's never waits at all) and must never be reported
// as a mismatch by the structural comparator above.
type ShadowSnapshotAt interface {
	ShadowSnapshotAt() time.Time
}

// ShadowLateRowCounter is implemented by the ClickHouse-side ("got") typed result when it can
// measure how many rows landed, in the underlying event table, with a created_at at or after
// since — design doc §5.4's own measurement, generalised from classifyShadowSkew's lateRowCounter
// (internal/api/dashboard_engine_shadow_skew.go) from "a *chdash.Client method bound to one
// siteID" to "whatever the closure that built this ClickHouse result already has bound": the
// closure that calls chdash.Client.GetDashboardCH (or any future surface's own ClickHouse arm)
// already knows its own siteID, start/end and chdash.Client — binding those into a method on its
// OWN result type costs that surface nothing extra and needs no new parameter threaded through
// routeRead's already-tested two-closure signature. A result that does not implement this is
// compared strictly by ClassifyShadowDiff — the same safe default ShadowSnapshotAt's own doc
// comment describes, and for the identical reason: never invent a measurement capability a type
// never promised.
type ShadowLateRowCounter interface {
	ShadowLateRowCount(ctx context.Context, since time.Time) (int, error)
}

// ShadowSkewMargin is shadowSkewCreatedAtMargin's own value (internal/api/dashboard_engine.go),
// reused verbatim rather than redefined: the 1s eventbuffer flush interval plus a second of
// headroom for CDC apply ordering and ordinary clock/scheduling slop — see that constant's own
// doc comment for the full measurement. Erring wide here only widens what CAN be classified
// ingest_skew, never what IS (shadowDiffWithinMagnitude below still requires every diff's
// magnitude to fit inside the MEASURED late-row count), so it can never turn a real mismatch into
// a false "skew".
const ShadowSkewMargin = 2 * time.Second

// ClassifyShadowDiff decides whether a non-empty ShadowDiff result is a real mismatch or an
// artifact of rows that landed between the Postgres build's own snapshot and the (later)
// ClickHouse build's — classifyShadowSkew's own algorithm (internal/api/dashboard_engine_shadow_skew.go),
// generalised to any pair of typed results via the two optional interfaces above instead of one
// hand-written *DashboardResponse/*chdash.Client pairing. diffs is assumed non-empty (ShadowDiff's
// own "equal" case is len(diffs)==0 and callers check that first, same convention
// shadowCompareDashboardEngine already follows with tspShadowDiffs).
//
// Every one of the following, in order, forces the safe default ("mismatch", 0) — "never assume
// skew in either direction" (classifyShadowSkew's own doc comment) generalises to "never classify
// skew without BOTH an actual measurement AND a result type that opted into being measured":
//   - got does not implement ShadowSnapshotAt, or want does not: no basis to reason about timing
//     at all.
//   - got does not implement ShadowLateRowCounter: nothing TO measure with.
//   - rangeEnd is non-zero and before got's own SnapshotAt: the request's own range is already
//     fully closed with respect to the ClickHouse side's snapshot, so there is no "still
//     arriving" window to credit — classifyShadowSkew's identical in.EndDate.Before(snapshotAt)
//     short-circuit, now checked against the CH side's OWN snapshot rather than a single shared
//     one, which is exactly what design §5.4 says must change once ClickHouse's snapshot can lag
//     behind Postgres's by up to the watermark allowance.
//   - the measured late-row count is <= 0, or the measurement itself errors: a quiet surface (or
//     one this call could not measure) is never credited with skew it cannot prove happened.
//   - shadowDiffWithinMagnitude reports false: at least one diff is not a bounded numeric
//     magnitude (a nilness/string/bool diff, or a numeric one bigger than the measured late-row
//     count) — exactly shadowDiffExplainedByLateRows' own "any non-magnitude diff forces false
//     unconditionally" rule, generalised from a per-label switch to the diffs' own recorded
//     Numeric/GotNumeric/WantNumeric fields.
//
// 🔑 PULSE-291 part B: the late-row window now starts at the EARLIER of the two sides' own
// snapshots minus ShadowSkewMargin — never chSnapshotAt alone. On the router path (unlike the
// dashboard's own older shadowCompareDashboardEngine, which serves and snapshots both engines
// from the same moment) the Postgres leaf is read FIRST and the ClickHouse arm's own snapshot can
// lag behind it by the live-gate wait plus the watermark wait, so a row created between the
// Postgres read and the (later) ClickHouse snapshot is "late" with respect to BOTH sides, not just
// the ClickHouse one — anchoring only at chSnapshotAt would miss exactly that window and
// undercount lateRows, turning a real ingest-skew case into an unexplained "mismatch". A want that
// reports a ZERO snapshot (every caller besides the router's own shadowSkewResult, and any want
// that implements the interface without a meaningful instant) leaves the window anchored at
// chSnapshotAt alone, byte-for-byte this function's behaviour before this change — so no existing
// caller's classification can change.
func ClassifyShadowDiff(ctx context.Context, diffs []ShadowFieldDiff, got, want any, rangeEnd time.Time) (result string, lateRows int) {
	gotSnap, ok := got.(ShadowSnapshotAt)
	if !ok {
		return "mismatch", 0
	}
	wantSnap, ok := want.(ShadowSnapshotAt)
	if !ok {
		return "mismatch", 0
	}
	chSnapshotAt := gotSnap.ShadowSnapshotAt()
	if chSnapshotAt.IsZero() {
		return "mismatch", 0
	}
	if !rangeEnd.IsZero() && rangeEnd.Before(chSnapshotAt) {
		return "mismatch", 0
	}
	counter, ok := got.(ShadowLateRowCounter)
	if !ok {
		return "mismatch", 0
	}
	anchor := chSnapshotAt
	if pgSnapshotAt := wantSnap.ShadowSnapshotAt(); !pgSnapshotAt.IsZero() && pgSnapshotAt.Before(anchor) {
		anchor = pgSnapshotAt
	}
	since := anchor.Add(-ShadowSkewMargin)
	n, err := counter.ShadowLateRowCount(ctx, since)
	if err != nil || n <= 0 {
		return "mismatch", 0
	}
	if shadowDiffWithinMagnitude(diffs, n) {
		return "ingest_skew", n
	}
	return "mismatch", n
}

// shadowDiffWithinMagnitude reports whether EVERY diff is a numeric leaf whose magnitude (the
// absolute difference between GotNumeric and WantNumeric) is bounded by lateRows — one late
// pageview can move any single integer count by at most 1, the same reasoning
// shadowDiffExplainedByLateRows applies per dashboard-card label, generalised here to run over
// whatever leaves ShadowDiff actually found rather than a hand-maintained switch over every
// field name a future surface might have.
func shadowDiffWithinMagnitude(diffs []ShadowFieldDiff, lateRows int) bool {
	if lateRows <= 0 || len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		if !d.Numeric {
			return false
		}
		delta := d.GotNumeric - d.WantNumeric
		if delta < 0 {
			delta = -delta
		}
		if delta > float64(lateRows) {
			return false
		}
	}
	return true
}
