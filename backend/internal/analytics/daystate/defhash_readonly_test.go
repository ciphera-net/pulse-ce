package daystate

import (
	"strings"
	"testing"
)

// TestReadOnlyMergeTemplatesStayOutOfDefHash (PULSE-335): MergeAllDimsSQL is a read-only merge over
// columns the schema already defines, and is deliberately not registered in DefHash — registering
// it would mark every built day of every site stale (def_hash_mismatch) until the builder rebuilt
// them all, for a change that touches no stored state (MergeAllDimsSQL's own doc comment).
//
// Also MergeSeriesWeekSQL / MergeSeriesMonthSQL (PULSE-345), for the same reason.
//
// Mutation: add registerFingerprint(func() string { return MergeAllDimsSQL() }) (or the week/month
// templates) to merge.go's init.
func TestReadOnlyMergeTemplatesStayOutOfDefHash(t *testing.T) {
	readOnly := map[string]string{
		"MergeAllDimsSQL":     MergeAllDimsSQL(),
		"MergeSeriesWeekSQL":  MergeSeriesWeekSQL(),
		"MergeSeriesMonthSQL": MergeSeriesMonthSQL(),
	}
	for i, f := range sqlFingerprints() {
		for name, tmpl := range readOnly {
			if f == tmpl {
				t.Fatalf("fingerprint %d is %s: it must stay out of DefHash", i, name)
			}
		}
		if strings.Contains(f, "row_number() OVER (PARTITION BY dim") {
			t.Fatalf("fingerprint %d is MergeAllDimsSQL: it must stay out of DefHash", i)
		}
	}
}
