// Package chevents is the ONE place a ClickHouse reader gets the event rows it scans when it reads
// the four engagement measures (duration, visible_duration, engaged_duration, scroll_depth): either
// straight from pulse.events, or from pulse.events with pulse.event_engagement joined on (Phase 4
// step 4, an internal note §4A.4 and §4A.10).
//
// Why a shared fragment and not ten joins: the measures stop living in the event row at the cut
// (§4A.6). Every beacon used to re-write the event row (a Postgres GREATEST UPDATE that CDC copies
// as a new row version, 1.85 versions per event on production); afterwards the beacons are rows of
// their own in pulse.event_engagement, an AggregatingMergeTree whose SimpleAggregateFunction(max, …)
// columns fold them per event. A reader that read `duration` off the row must then read it through
// a join, and there must be exactly one spelling of that join, or the readers drift apart.
//
// Mode Columns renders exactly the text every reader had before this package existed
// (`pulse.events FINAL`, `pulse.events AS e FINAL`), byte for byte, so a reader in Columns mode is
// unchanged — and so is daystate.DefHash, which fingerprints the builder's SQL text.
//
// Mode Join renders a subquery with the same columns, in the same order and of the same types as
// pulse.events, in which each of the four measures is the MAX-MERGE of the row's own column and the
// event's engagement row: the larger value when both are present, the present one when only one is,
// NULL when neither is. That is Postgres' GREATEST rule (a beacon never lowers a measure, NULL stays
// NULL) applied to two lower bounds of the same value:
//
//   - before the cut the row's column is the CDC copy of Postgres' GREATEST result, and every
//     engagement row carries a beacon Postgres had already applied, so the merge equals the column
//     (it can only be fresher, by CDC's ~2 s lag);
//   - after the cut a newly ingested row carries NULL columns (the lean writer never writes them),
//     so the merge equals the engagement row; a row copied from today's table at the cut keeps its
//     columns, and beacons after the cut merge onto them.
//
// So Join is correct on both sides of the cut without a backfill, and Join may be switched on
// before the cut to prove it on production data.
//
// 🔑 THE JOIN SHAPE IS MEASURED, NOT CHOSEN BY TASTE (production, 11-10-2026, the largest site, its
// whole history in a 31-day range, the dashboard profile's 2 threads): a GROUP BY reduction of the
// engagement rows hash-joined onto the events costs 0.52–0.91 GiB and 9–11 CPU-s on its own (the
// hash table holds every engaged event of the range, ~3.7 M), which at 31 full days of that site
// would pass the 1.5e9 per-query cap. Reading the engagement table with FINAL (the engine's own
// sorted merge of the max columns, no hash table) and joining with join_algorithm =
// 'full_sorting_merge' — both inputs already arrive in (site_id, timestamp, id) order, so neither is
// sorted — costs 160 MiB and 2.7 CPU-s for the same scan. The setting sits in the fragment's own
// SETTINGS clause, which ClickHouse scopes to that subquery (EXPLAIN PIPELINE: MergeJoinTransform
// inside, the statement's own joins still hash), so no reader's other joins change algorithm.
//
// The join key is the event row's whole sort key: (site_id, event_ts = timestamp, event_id = id).
// event_ts is the event row's own `timestamp`, exact to the microsecond — the dual write takes it
// from Postgres' UPDATE … RETURNING, so it is right for v4 ids, v7 ids and client idempotency keys
// alike, and two rows that share an id (Postgres' key is (id, timestamp)) keep their own measures.
package chevents

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

// Mode is where a reader takes the four measures from.
type Mode int32

const (
	// Columns reads the measures off the event row (pulse.events, kept current by pulse-cdc from
	// Postgres' engagement UPDATE). Today's behaviour, and the default.
	Columns Mode = iota
	// Join max-merges the event row's measures with its pulse.event_engagement row.
	Join
)

func (m Mode) String() string {
	if m == Join {
		return "join"
	}
	return "columns"
}

// EnvVar selects the mode a process reads with: "columns" (or unset) or "join". Read once at boot
// by every binary that runs a converted reader (cmd/server, cmd/pulse-daystate).
const EnvVar = "CH_ENGAGEMENT_READ"

// ParseMode is strict: anything but "", "columns" or "join" is an error, so a typo cannot silently
// leave a process on the other side of the cut.
func ParseMode(s string) (Mode, error) {
	switch strings.TrimSpace(s) {
	case "", "columns":
		return Columns, nil
	case "join":
		return Join, nil
	}
	return Columns, fmt.Errorf("%s must be columns or join, got %q", EnvVar, s)
}

// LoadFromEnv parses EnvVar and makes it the process's mode.
func LoadFromEnv() (Mode, error) {
	m, err := ParseMode(os.Getenv(EnvVar))
	if err != nil {
		return Columns, err
	}
	SetCurrent(m)
	return m, nil
}

var current atomic.Int32

// Current is the process's mode (Columns until SetCurrent or LoadFromEnv says otherwise).
func Current() Mode { return Mode(current.Load()) }

// SetCurrent sets the process's mode. Production sets it once at boot; tests set and restore it.
func SetCurrent(m Mode) { current.Store(int32(m)) }

// EventsTable and EngagementTable are the two tables the fragment reads.
const (
	EventsTable     = "pulse.events"
	EngagementTable = "pulse.event_engagement"
)

// Measures are the four engagement columns, in pulse.events' own column order.
var Measures = []string{"duration", "scroll_depth", "visible_duration", "engaged_duration"}

// Scope bounds what one statement reads, applied to BOTH sides of the join (an engagement scan
// without the reader's site and time bounds would read every site's history).
//
//   - Sites is a predicate over the bare column site_id ("site_id = {site_id:UUID}",
//     "site_id IN {sites:Array(UUID)}", "site_id IN (SELECT site_id FROM cand)"), or "" for every
//     site.
//   - Time renders a predicate over the named time column (timestamp on the events side, event_ts
//     on the engagement side), or is nil for no time bound. Between/HalfOpen/AtLeast build the
//     common ones.
//
// Both must admit every row the reader's own WHERE admits (they are applied inside the fragment;
// the reader keeps its own WHERE, so a wider scope costs reads, never correctness).
type Scope struct {
	Sites string
	Time  func(col string) string
	// EngagementInput (Join only) adds the column engagement_human_signals: the `hs` bits the
	// event's engagement reports carried (tracker 1.11.0 and later), folded with groupBitOr, NULL
	// when no report carried them. Only the bot filter's end-of-visit read asks for it; with it off,
	// every reader renders exactly as before.
	EngagementInput bool
}

// Between is lo <= col AND col <= hi.
func Between(lo, hi string) func(string) string {
	return func(col string) string { return fmt.Sprintf("%[1]s >= %[2]s AND %[1]s <= %[3]s", col, lo, hi) }
}

// HalfOpen is lo <= col AND col < hi.
func HalfOpen(lo, hi string) func(string) string {
	return func(col string) string { return fmt.Sprintf("%[1]s >= %[2]s AND %[1]s < %[3]s", col, lo, hi) }
}

// AtLeast is col >= lo.
func AtLeast(lo string) func(string) string {
	return func(col string) string { return fmt.Sprintf("%s >= %s", col, lo) }
}

// Source renders a FROM item over the event rows for mode m. alias is the reader's own table alias
// ("" for none). In Columns mode it is exactly the reader's former text.
func Source(m Mode, alias string, sc Scope) string {
	if m != Join {
		if alias == "" {
			return EventsTable + " FINAL"
		}
		return EventsTable + " AS " + alias + " FINAL"
	}
	out := "(" + joinSQL(sc) + ")"
	if alias != "" {
		out += " AS " + alias
	}
	return out
}

// The fragment's own aliases: distinctive, so they never meet a reader's.
const (
	rowAlias = "_ce_row"
	engAlias = "_ce_eng"
)

func where(sc Scope, timeCol string) string {
	var preds []string
	if sc.Sites != "" {
		preds = append(preds, "("+sc.Sites+")")
	}
	if sc.Time != nil {
		preds = append(preds, "("+sc.Time(timeCol)+")")
	}
	if len(preds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(preds, " AND ")
}

// MergeExpr is the max-merge of the row's measure col and the engagement row's: Postgres'
// `GREATEST(COALESCE(t.x, 0), u.x)` rule with NULL meaning "not reported" on either side. Spelled
// with if() rather than greatest() because greatest()'s NULL handling is a server setting
// (least_greatest_legacy_null_behavior; today_single_pass_ch_sql.go's chLegacyPageTimeExpr has the
// history), and this must not depend on it.
func MergeExpr(rowCol, engCol string) string {
	return fmt.Sprintf("if(%[2]s IS NULL, %[1]s, if(%[1]s IS NULL, %[2]s, greatest(%[1]s, %[2]s)))", rowCol, engCol)
}

// EngagementInputColumn is the column Scope.EngagementInput adds.
const EngagementInputColumn = "engagement_human_signals"

func joinSQL(sc Scope) string {
	repl := make([]string, len(Measures))
	for i, c := range Measures {
		repl[i] = MergeExpr(rowAlias+"."+c, engAlias+"."+c) + " AS " + c
	}
	extra, engCols := "", strings.Join(Measures, ", ")
	if sc.EngagementInput {
		extra = ", " + engAlias + ".human_signals AS " + EngagementInputColumn
		engCols += ", human_signals"
	}
	return "SELECT " + rowAlias + ".* REPLACE (" + strings.Join(repl, ", ") + ")" + extra +
		"\n\t\t\tFROM (SELECT * FROM " + EventsTable + " FINAL" + where(sc, "timestamp") + ") AS " + rowAlias +
		"\n\t\t\tLEFT JOIN (SELECT site_id, event_ts, event_id, " + engCols +
		" FROM " + EngagementTable + " FINAL" + where(sc, "event_ts") + ") AS " + engAlias +
		"\n\t\t\tON " + engAlias + ".site_id = " + rowAlias + ".site_id AND " + engAlias + ".event_ts = " + rowAlias +
		".timestamp AND " + engAlias + ".event_id = " + rowAlias + ".id" +
		"\n\t\t\tSETTINGS join_algorithm = 'full_sorting_merge'"
}
