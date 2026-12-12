package api

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNoClickHouseArmTakesItsOwnSnapshot (PULSE-308) is a source guard: no ClickHouse read in the
// packages that build arms may take its watermark-wait snapshot from its own time.Now(). Each arm
// must read the request's snapshot (database.ReadSnapshotAt), or a request that runs N arms waits
// for the CDC watermark N times (0.3–0.8 s each, measured 05-10-2026). chdash's
// TestEveryArmWaitsForTheRequestSnapshot proves the chdash arms behaviourally; this catches the
// api-side arms (chread_*.go, stats.go's dashboard build) and any arm added later, in any of the
// scanned packages.
//
// The two shapes it rejects are the two this codebase used: `snapshotAt := time.Now()` and a
// `time.Now()` (or `time.Now().UTC()`) passed straight in front of `watermarkBudget`.
//
// Mutation-verified: restoring `snapshotAt := time.Now()` in chread_lists.go, or
// `time.Now(), watermarkBudget` in chread_pages_table.go, fails this test.
func TestNoClickHouseArmTakesItsOwnSnapshot(t *testing.T) {
	bad := []*regexp.Regexp{
		regexp.MustCompile(`\bsnapshotAt\s*:?=\s*time\.Now\(\)`),
		regexp.MustCompile(`time\.Now\(\)(\.UTC\(\))?\s*,\s*watermarkBudget\b`),
	}
	dirs := []string{".", "../analytics/chdash", "../billing"}
	scanned := 0
	for _, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			scanned++
			for i, line := range strings.Split(string(src), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				for _, re := range bad {
					if re.MatchString(line) {
						t.Errorf("%s:%d takes its own ClickHouse snapshot; use database.ReadSnapshotAt(ctx): %s", f, i+1, strings.TrimSpace(line))
					}
				}
			}
		}
	}
	if scanned < 50 {
		t.Fatalf("scanned only %d files; the guard is not looking where the arms live", scanned)
	}
}
