package daystate_test

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// TestEveryMergeStatementScansOnlyThePinnedGenerations pins PULSE-296's cost fix: every merge
// statement filters BOTH tier scans to the caller's pinned (day, generation) pairs, not only its
// INNER JOIN. Without the filter each scan read and deserialised every generation of every day
// (654 for one open day on production, 05-10-2026) before the join kept one — measured 1,692 ms /
// 1.31 GiB vs 55 ms / 26 MiB for the same answer. Mutation check: removing the predicate from
// tierUnion fails every case.
func TestEveryMergeStatementScansOnlyThePinnedGenerations(t *testing.T) {
	const predicate = "AND (day, generation) IN"
	stmts := map[string]string{
		"headline":    daystate.MergeHeadlineSQL(),
		"series_day":  daystate.MergeSeriesDaySQL(),
		"series_hour": daystate.MergeSeriesHourSQL(),
		"campaigns":   daystate.MergeCampaignsSQL(),
		"goals":       daystate.MergeGoalsSQL(),
	}
	for _, d := range []string{"referrer", "channel", "country", "city", "region", "language",
		"timezone", "browser", "os", "device", "screen_resolution", "language_group"} {
		stmts["dim_"+d] = daystate.MergeDimSQL(d, false)
		stmts["dim_"+d+"_hide"] = daystate.MergeDimSQL(d, true)
	}
	for _, k := range []string{"page", "entry", "exit"} {
		stmts["path_"+k] = daystate.MergePathSQL(k)
	}
	stmts["pages_table"] = daystate.MergePagesTableSQL()
	for name, sql := range stmts {
		scans := strings.Count(sql, "WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}")
		if scans == 0 {
			t.Fatalf("%s: no tier scan found — the test no longer matches tierUnion's shape", name)
		}
		if got := strings.Count(sql, predicate); got != scans {
			t.Errorf("%s: %d of %d tier scans filter to the pinned generations, want all", name, got, scans)
		}
		if !strings.Contains(sql, "{generations:Array(UInt64)}") {
			t.Errorf("%s: does not bind {generations}", name)
		}
	}
}
