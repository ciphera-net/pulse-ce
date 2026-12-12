package database_test

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestCHMarksReadsAMaterializedSource pins PUL-29's stage layout for every setup that builds ch_marks
// (the dashboard's, filtered or not, the Pages table's, the UTM dimension's), in both engagement read
// modes. ch_src is the one stage that reads the events (through chevents.Source, with every row filter,
// the caller's filter included); ch_marks reads ch_src as a plain table. Measured on production
// (buildCHSrcSQL's doc comment): reading the Join-mode source inline made ch_marks' query analysis cost
// ~175 ms more per build, for the same rows.
func TestCHMarksReadsAMaterializedSource(t *testing.T) {
	const filter = "\n\t\t\tAND (path = {wf0:String})"
	for _, m := range []chevents.Mode{chevents.Columns, chevents.Join} {
		prev := chevents.Current()
		chevents.SetCurrent(m)
		setups := map[string][]string{
			"dashboard":          database.BuildTodaySinglePassClickHouseSetupSQL(""),
			"dashboard filtered": database.BuildTodaySinglePassClickHouseSetupSQLFiltered(filter, "path = {wf0:String}"),
			"pages table":        database.PagesTableClickHouseSetupSQL(filter),
			"utm dimension":      database.UTMDimensionClickHouseSetupSQL(""),
		}
		chevents.SetCurrent(prev)
		for name, setup := range setups {
			if len(setup) < 2 || !strings.HasPrefix(setup[0], "CREATE TEMPORARY TABLE ch_src AS") || !strings.HasPrefix(setup[1], "CREATE TEMPORARY TABLE ch_marks AS") {
				t.Fatalf("%s (%v): setup must start ch_src, ch_marks", name, m)
			}
			src, marks := setup[0], setup[1]
			if !strings.Contains(src, "FROM pulse.events FINAL") && !strings.Contains(src, "FROM (SELECT * FROM pulse.events FINAL") {
				t.Errorf("%s (%v): ch_src does not read the events", name, m)
			}
			if m == chevents.Join && !strings.Contains(src, chevents.EngagementTable) {
				t.Errorf("%s (join): ch_src does not merge %s", name, chevents.EngagementTable)
			}
			for _, need := range []string{"_deleted = 0", "excluded = false", "{start_date:DateTime64(6)}", "{end_date:DateTime64(6)}", "do_not_merge_across_partitions_select_final = 1"} {
				if !strings.Contains(src, need) {
					t.Errorf("%s (%v): ch_src lacks %q", name, m, need)
				}
			}
			if strings.Contains(name, "filtered") || name == "pages table" {
				if !strings.Contains(src, filter) {
					t.Errorf("%s (%v): the row filter is not in ch_src", name, m)
				}
			}
			if !strings.Contains(marks, "FROM ch_src") {
				t.Errorf("%s (%v): ch_marks does not read ch_src", name, m)
			}
			for i, stmt := range setup[1:] {
				for _, table := range []string{"pulse.events", chevents.EngagementTable, "pulse.conviction_holds"} {
					if strings.Contains(stmt, table) && !strings.HasPrefix(stmt, "CREATE TEMPORARY TABLE ch_eq_visits") {
						t.Errorf("%s (%v): stage %d reads %s; only ch_src (and the filtered entry/exit population) may", name, m, i+1, table)
					}
				}
			}
		}
	}
	for name, drops := range map[string][]string{"dashboard": database.TodaySinglePassClickHouseDropSQL, "pages table": database.PagesTableClickHouseDropSQL} {
		marks, src := -1, -1
		for i, d := range drops {
			switch d {
			case "DROP TEMPORARY TABLE IF EXISTS ch_marks":
				marks = i
			case "DROP TEMPORARY TABLE IF EXISTS ch_src":
				src = i
			}
		}
		if marks < 0 || src < marks {
			t.Errorf("%s drops must remove ch_marks, then ch_src: %v", name, drops)
		}
	}
}

// TestPagesListReadsTheTablesSource: the Pages list's hours and scroll reads stage exactly the
// first stage of the Pages table's setup (ch_src, the caller's filter in it), in both engagement
// read modes, so their rows are the table's and the dashboard's. Their statements read ch_src only.
func TestPagesListReadsTheTablesSource(t *testing.T) {
	const filter = "\n\t\t\tAND (path = {wf0:String})"
	for _, m := range []chevents.Mode{chevents.Columns, chevents.Join} {
		prev := chevents.Current()
		chevents.SetCurrent(m)
		list, table := database.PagesListClickHouseSetupSQL(filter), database.PagesTableClickHouseSetupSQL(filter)
		chevents.SetCurrent(prev)
		if len(list) != 1 || list[0] != table[0] {
			t.Fatalf("%v: the pages list's setup must be the pages table's first stage (ch_src), got %d stages", m, len(list))
		}
	}
	reads := []string{database.PageHoursClickHouseSQL}
	for _, by := range database.PageScrollDimensions {
		q, err := database.PageScrollClickHouseSQL(by)
		if err != nil {
			t.Fatal(err)
		}
		reads = append(reads, q)
	}
	for i, q := range reads {
		for _, table := range []string{"pulse.events", chevents.EngagementTable, "pulse.conviction_holds", "ch_marks"} {
			if strings.Contains(q, table) {
				t.Errorf("read %d reads %s; it reads ch_src only", i, table)
			}
		}
		if !strings.Contains(q, "FROM ch_src") {
			t.Errorf("read %d does not read ch_src", i)
		}
	}
	found := false
	for _, d := range database.TodaySinglePassClickHouseDropSQL {
		found = found || d == "DROP TEMPORARY TABLE IF EXISTS ch_src"
	}
	if !found {
		t.Error("the drops chdash runs around every staged read no longer remove ch_src, which the pages list's reads stage")
	}
}
