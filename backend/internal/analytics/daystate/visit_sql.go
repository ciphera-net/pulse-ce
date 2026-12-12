package daystate

import (
	"fmt"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The Visitors surface's per-day state: ds_visit and ds_visitor_set ───────────────────────────
//
// Design and measurements: an internal note
//
// The Visitors surface (internal/database/visitors.go, visitors_state.go) answers closed site-local
// days from these two tables and the rest of a range from raw events. They replaced Postgres
// visit_rollup (migration 208) and visitor_month_presence / visitor_presence_days (214), which were
// retired on 09/10-10-2026 with the visits rollup writer. They are built by the per-day state
// builder like every other ds_* table: per (site, day, generation), pointed to by ds_meta,
// invalidated by ds_dirty markers, the site's timezone and DefHash, collected by the same GC and
// purged by the same retention pass (internal/analytics/daystatebuilder, dataLogicalTables).
//
// 🔑 WHY HERE AND NOT A WRITE FROM THE SERVER. pulse-backend's server connects to ClickHouse as
// pulse_dashboard: readonly=2, so ClickHouse refuses its INSERTs whatever is granted. The state
// builder already has the one writer identity whose prefix grant covers a new ds_* table
// (`pulse_daystate`: SELECT, INSERT, CREATE TABLE ON pulse.ds_*), and already owns everything a
// derived ClickHouse table needs — a generation pointer that is atomic by construction,
// conviction/engagement invalidation at LSN precision, a timezone-change rebuild,
// superseded-generation GC and the retention purge.
//
// 🔑 THE ROWS ARE WHAT visit_rollup HELD. InsertVisitSQL selects from database.VisitRollupDaySelectCH,
// the statement the retired visits rollup writer read (under CH_READ_VISIT_ROLLUP) before it
// upserted visit_rollup; the only transform is that writer's own pageviews > 0 rule for
// entry/exit/referrer, moved into SQL. TestVisitDaySelectMatchesTheRetiredWriterDefinition holds
// the stored rows to a frozen copy of the writer's Postgres row source.

func init() {
	for _, tier := range []Tier{Settled, Settling} {
		t := tier
		// Columns whatever the mode — buildMarksSQL's fingerprint explains why.
		registerFingerprint(func() string { return insertVisitSQL(t, chevents.Columns) })
		registerFingerprint(func() string { return InsertVisitorSetSQL(t) })
	}
}

// InsertVisitSQL writes one closed site-local day's visits for one generation. Named parameters:
// {site_id:UUID}, {day_start:DateTime64(6)}, {day_end:DateTime64(6)} (the day's bounds — the
// inner statement's own), {day_str:String}, {vmonth:String} (the day's own "YYYY-MM": a visit
// cannot cross a site-local midnight, so the day's month IS every visit's month, exactly as the
// retired writer set vmonth once per day), {generation:UInt64}, and {built_at:DateTime64(6)} on
// the settling tier.
//
// One statement per DAY, never one per chunk: VisitRollupDaySelectCH partitions its windows by
// session over a single day's rows, which is the per-day computation the Postgres writer ran. A
// multi-day statement would number a midnight-crossing session's visits across the boundary.
func InsertVisitSQL(tier Tier) string { return insertVisitSQL(tier, chevents.Current()) }

func insertVisitSQL(tier Tier, m chevents.Mode) string {
	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, vkey, vmonth, session_id, visit_no,
			started_at, ended_at, pageviews, events, duration, has_duration_signal,
			entry_path, exit_path, referrer,
			country, region, city, device_type, browser, os, language, screen_resolution, timezone%s)
		SELECT {site_id:UUID}, toDate({day_str:String}), {generation:UInt64}, vkey, {vmonth:String}, session_id,
			toUInt32(visit_no), started_at, ended_at, toUInt32(pageviews), toUInt32(events), duration, has_duration_signal,
			if(pageviews > 0, entry_path, NULL), if(pageviews > 0, exit_path, NULL), if(pageviews > 0, referrer, NULL),
			country, region, city, device_type, browser, os, language, screen_resolution, timezone%s
		FROM (%s)
		SETTINGS do_not_merge_across_partitions_select_final = 1`,
		TableName("ds_visit", tier), settlingCols(tier), settlingSelect(tier), database.VisitRollupDaySelectCH(m))
}

// InsertVisitorSetSQL writes the day's identity set from the ds_visit rows InsertVisitSQL just
// wrote for the SAME generation (same tier, same connection — an INSERT is visible to the next
// statement). A day with no visits writes no row; the merge reads that as an empty set. Named
// parameters: {site_id:UUID}, {day_str:String}, {generation:UInt64}, {built_at:DateTime64(6)} on
// the settling tier.
func InsertVisitorSetSQL(tier Tier) string {
	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, identities%s)
		SELECT {site_id:UUID}, day, {generation:UInt64}, uniqExactState(vkey, vmonth)%s
		FROM %s
		WHERE site_id = {site_id:UUID} AND day = toDate({day_str:String}) AND generation = {generation:UInt64}
		GROUP BY day`,
		TableName("ds_visitor_set", tier), settlingCols(tier), settlingSelect(tier), TableName("ds_visit", tier))
}

// VisitStateUnion reads cols from both tiers of a Visitors state table (ds_visit or
// ds_visitor_set) for the caller's pinned (day, generation) pairs — tierUnion's twin with one
// optional extra predicate (a key filter), for the Visitors read path. Named parameters:
// {site_id:UUID}, {days:Array(Date)}, {generations:Array(UInt64)}. NOT registered in DefHash: a
// read-only template over columns the schema already defines (TestReadOnlyMergeTemplatesStayOutOfDefHash's
// rule) — changing a read must never mark every built day stale.
//
// ds_goal is read here too (20-11-2026, the Visitors page's Converted figure): the same day's build writes every
// table at one generation, so the (day, generation) pairs the Visitors pin serves from ds_visit name the same build's
// ds_goal rows.
func VisitStateUnion(logical, cols, extraWhere string) string {
	if logical != "ds_visit" && logical != "ds_visitor_set" && logical != "ds_goal" {
		panic(fmt.Sprintf("daystate: VisitStateUnion: %q is not a Visitors state table", logical))
	}
	where := ""
	if extraWhere != "" {
		where = " AND (" + extraWhere + ")"
	}
	return fmt.Sprintf(`(
		SELECT %[2]s FROM %[1]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
			AND (day, generation) IN %[4]s%[5]s
		UNION ALL
		SELECT %[2]s FROM %[3]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
			AND (day, generation) IN %[4]s%[5]s
	)`, TableName(logical, Settled), cols, TableName(logical, Settling), pinnedGenerations(), where)
}
