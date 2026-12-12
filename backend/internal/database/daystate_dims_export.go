package database

// DaystateDim/DaystateDims/DaystateRawCols/DaystateDimOrderBy (PULSE-260) export the SAME
// dimension registry todaySinglePassDims/todaySinglePassRawCols/todaySinglePassDimOrderBy already
// are — a third consumer (internal/analytics/daystate's per-day state builder) needs the identical
// twelve-dimension list the ClickHouse single-pass statement and its Postgres twin already share,
// and a second hand-copied literal of it would be exactly the "two definitions of the same thing
// eventually disagree" trap dimension_rates.go's own doc comment names for bounce/duration. This
// file is pure, additive re-exporting — it defines no new dimension data of its own, changes no
// existing symbol, and is safe to add without touching today_single_pass_sql.go/
// today_single_pass_ch_sql.go at all.

// DaystateRawCols is todaySinglePassRawCols (the 11 raw columns carried from `events` through to
// every per-visit row), unchanged.
var DaystateRawCols = todaySinglePassRawCols

// DaystateDimOrderBy is todaySinglePassDimOrderBy — every ranked standard dimension's ranking.
const DaystateDimOrderBy = todaySinglePassDimOrderBy

// DaystateDim is todaySinglePassDim, field-for-field, with every field exported so a package
// outside `database` can read it. Key/Col/Fallback/ParentCol/ParentFallback/Special/Ranked/
// LimitParam/Hide carry the exact same meaning their lowercase twins document in
// today_single_pass_sql.go — see that file for the authoritative doc comment.
type DaystateDim struct {
	Key            string
	Col            string
	Fallback       string
	ParentCol      string
	ParentFallback string
	Special        string // "" | "channel" | "language_group"
	Ranked         bool
	LimitParam     string // "$6" | "$7" | ""
	Hide           bool
}

// DaystateDims returns todaySinglePassDims converted to the exported shape, in the SAME order —
// a fresh slice per call (today_single_pass_sql.go's own todaySinglePassDims is package-private
// and never mutated by anything in this package, so copying its values is cheap and leaves no
// aliasing hazard for a caller that might otherwise mutate the shared slice).
func DaystateDims() []DaystateDim {
	out := make([]DaystateDim, len(todaySinglePassDims))
	for i, d := range todaySinglePassDims {
		out[i] = DaystateDim{
			Key:            d.key,
			Col:            d.col,
			Fallback:       d.fallback,
			ParentCol:      d.parentCol,
			ParentFallback: d.parentFallback,
			Special:        d.special,
			Ranked:         d.ranked,
			LimitParam:     d.limitParam,
			Hide:           d.hide,
		}
	}
	return out
}
