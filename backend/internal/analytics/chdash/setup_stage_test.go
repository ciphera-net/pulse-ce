package chdash

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestSplitCreateTempAsReadsEveryRealSetupStage: every stage of every setup sequence the client runs
// through execSetupStage is a `CREATE TEMPORARY TABLE <name> AS <select>` the cache can split, with the
// SELECT intact (the INSERT on a cache hit sends exactly that text). A stage it cannot split would run
// as written every time: correct, but the second analysis would silently come back.
func TestSplitCreateTempAsReadsEveryRealSetupStage(t *testing.T) {
	prev := chevents.Current()
	chevents.SetCurrent(chevents.Join)
	defer chevents.SetCurrent(prev)
	setups := map[string][]string{
		"dashboard":          database.BuildTodaySinglePassClickHouseSetupSQL(""),
		"dashboard filtered": database.BuildTodaySinglePassClickHouseSetupSQLFiltered("\n\t\t\tAND (path = {wf0:String})", "path = {wf0:String}"),
		"imported":           database.BuildTodaySinglePassClickHouseImportedSetupSQL(),
		"pages table":        database.PagesTableClickHouseSetupSQL(""),
		"utm dimension":      database.UTMDimensionClickHouseSetupSQL(""),
	}
	for name, setup := range setups {
		for i, stmt := range setup {
			table, sel, ok := splitCreateTempAs(stmt)
			if !ok {
				t.Errorf("%s stage %d is not CREATE TEMPORARY TABLE … AS: %.60q", name, i, stmt)
				continue
			}
			if !strings.HasPrefix(stmt, "CREATE TEMPORARY TABLE "+table+" AS") || !strings.HasSuffix(stmt, sel) {
				t.Errorf("%s stage %d: split %q / %.40q does not rebuild the statement", name, i, table, sel)
			}
			if head := strings.ToUpper(strings.TrimSpace(sel))[:4]; head != "WITH" && head != "SELE" {
				t.Errorf("%s stage %d (%s): the split SELECT starts %q", name, i, table, head)
			}
		}
	}
	if _, _, ok := splitCreateTempAs("DROP TEMPORARY TABLE IF EXISTS ch_src"); ok {
		t.Error("a DROP split as a CREATE … AS")
	}
}

func TestColumnListDDLQuotesNamesAndKeepsTypes(t *testing.T) {
	got := columnListDDL([][2]string{{"id", "UUID"}, {"ts", "DateTime64(6, 'UTC')"}, {"vid", "Tuple(String, UInt64)"}, {"we`ird", "Nullable(String)"}})
	want := "(`id` UUID, `ts` DateTime64(6, 'UTC'), `vid` Tuple(String, UInt64), `we``ird` Nullable(String))"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestTempSchemaCacheStopsAtItsCap(t *testing.T) {
	var c tempSchemaCache
	for i := 0; i < tempSchemaCacheCap; i++ {
		if !c.put(strings.Repeat("x", i+1), "(a UInt8)") {
			t.Fatalf("put %d refused below the cap", i)
		}
	}
	if c.put("one more", "(a UInt8)") {
		t.Fatal("put past the cap stored an entry")
	}
	if !c.put("x", "(b UInt8)") {
		t.Fatal("refreshing an existing entry at the cap was refused")
	}
	c.evict("x")
	if _, ok := c.get("x"); ok {
		t.Fatal("evicted entry still served")
	}
}
