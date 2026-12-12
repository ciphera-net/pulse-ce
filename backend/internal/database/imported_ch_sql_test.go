package database

import (
	"fmt"
	"strings"
	"testing"
)

// importedCHMarkers are names that only a build merging imported history may carry: the two
// imported setup stages, the merged CTEs, the presence-flag columns, the copy's database and the
// merge's parameters.
var importedCHMarkers = []string{
	"ch_imp", "ch_dim_merged", "pg_merged", "entry_merged", "exit_merged", "c_merged", "g_merged",
	"no_native", "has_imported", "pulse_imported", "{imp_",
}

// TestCHImportedFinalQueryLeavesTheOthersByteIdentical (PUL-17, design §5.4 "golden SQL"): a
// ClickHouse build with no imported-history merge runs exactly the statements it ran before the
// merge existed. Two halves:
//
//   - no statement of an unmerged build — the unfiltered and filtered setup stages, the final
//     statement with and without the minute series, the filtered final statement, the drop list —
//     carries any imported-only name (importedCHMarkers);
//   - the merged build only ADDS: its setup sequence is the unmerged one byte for byte followed by
//     ch_imp and ch_dim_merged, and its drop list is the unmerged one preceded by their two drops.
//
// The byte-for-byte equality of the unmerged statements with origin/main's was also measured once,
// at the PR, by hashing both (the design doc's as-built section); this test keeps the property.
//
// Mutation: make pg_cheap's imported UNION unconditional (drop `if o.imported`) → the first half
// fails on TodaySinglePassClickHouseSQL.
func TestCHImportedFinalQueryLeavesTheOthersByteIdentical(t *testing.T) {
	unmerged := map[string]string{
		"TodaySinglePassClickHouseSQL":       TodaySinglePassClickHouseSQL,
		"TodaySinglePassClickHouseMinuteSQL": TodaySinglePassClickHouseMinuteSQL,
		"filtered final statement":           BuildTodaySinglePassClickHouseFinalQuery("session_id IN (SELECT 1)"),
		"buildTodaySinglePassCHFinalQuery":   buildTodaySinglePassCHFinalQuery("", false),
	}
	for i, s := range TodaySinglePassClickHouseSetupSQL() {
		unmerged[fmt.Sprintf("setup[%d]", i)] = s
	}
	for i, s := range BuildTodaySinglePassClickHouseSetupSQLFiltered("country = 'BE'", "session_id IN (SELECT 1)") {
		unmerged[fmt.Sprintf("filtered setup[%d]", i)] = s
	}
	for i, s := range TodaySinglePassClickHouseDropSQL {
		unmerged[fmt.Sprintf("drop[%d]", i)] = s
	}
	for name, sql := range unmerged {
		for _, m := range importedCHMarkers {
			if strings.Contains(sql, m) {
				t.Errorf("%s (a build that merges nothing) carries the imported-only name %q", name, m)
			}
		}
	}
	if got, want := buildTodaySinglePassCHFinalQueryWith(chFinalQueryOpts{}), buildTodaySinglePassCHFinalQuery("", false); got != want {
		t.Error("the options form with imported=false is not the statement the plain builder returns")
	}

	merged := BuildTodaySinglePassClickHouseImportedSetupSQL()
	base := TodaySinglePassClickHouseSetupSQL()
	if len(merged) != len(base)+2 {
		t.Fatalf("merged setup has %d stages, want the %d unmerged ones plus ch_imp and ch_dim_merged", len(merged), len(base))
	}
	for i := range base {
		if merged[i] != base[i] {
			t.Errorf("merged setup stage %d differs from the unmerged one: a merge must only add stages", i)
		}
	}
	if !strings.Contains(merged[len(base)], "CREATE TEMPORARY TABLE ch_imp") || !strings.Contains(merged[len(base)+1], "CREATE TEMPORARY TABLE ch_dim_merged") {
		t.Error("the two added stages are not ch_imp then ch_dim_merged")
	}
	drops := TodaySinglePassClickHouseImportedDropSQL
	if len(drops) != len(TodaySinglePassClickHouseDropSQL)+2 || strings.Join(drops[2:], "\n") != strings.Join(TodaySinglePassClickHouseDropSQL, "\n") {
		t.Error("the merged drop list is not the unmerged one preceded by the two imported stages' drops")
	}
	for _, m := range []string{"ch_imp", "ch_dim_merged", "pg_merged", "g_merged", "has_imported"} {
		if !strings.Contains(TodaySinglePassClickHouseImportedSQL+strings.Join(merged, "\n"), m) {
			t.Errorf("control: the merged build does not carry %q", m)
		}
	}
}
