package daystate

import (
	"strings"
	"testing"
)

// TestImportedMergeTemplatesStayOutOfDefHash (PUL-17): the imported-history merge statements
// (merge_imported.go) are read-only over columns the schema already defines, like
// MergeAllDimsSQL (TestReadOnlyMergeTemplatesStayOutOfDefHash). Registering one would change
// DefHash and make every built day of every site ineligible until the builder rebuilt them all —
// the coordination point the imported-history design's §4.4 names.
//
// Mutation: add registerFingerprint(func() string { return MergeGoalsImportedSQL() }) to merge.go's
// init.
func TestImportedMergeTemplatesStayOutOfDefHash(t *testing.T) {
	imported := map[string]string{
		"MergeDimImportedSQL(referrer)": MergeDimImportedSQL("referrer", false),
		"MergeDimImportedSQL(city)":     MergeDimImportedSQL("city", true),
		"MergeAllDimsImportedSQL":       MergeAllDimsImportedSQL(),
		"MergePathImportedSQL(page)":    MergePathImportedSQL("page"),
		"MergePathImportedSQL(entry)":   MergePathImportedSQL("entry"),
		"MergeCampaignsImportedSQL":     MergeCampaignsImportedSQL(),
		"MergeGoalsImportedSQL":         MergeGoalsImportedSQL(),
	}
	for i, f := range sqlFingerprints() {
		for name, tmpl := range imported {
			if f == tmpl {
				t.Fatalf("fingerprint %d is %s: it must stay out of DefHash", i, name)
			}
		}
		if strings.Contains(f, "pulse_imported") || strings.Contains(f, "{imp_") {
			t.Fatalf("fingerprint %d reads imported history: no imported-history statement may enter DefHash", i)
		}
	}
}
