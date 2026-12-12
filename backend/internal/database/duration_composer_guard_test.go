package database

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestEveryDurationComposerCarriesNextTs is the structural guard for PageTimeExpr.
//
// The expression reads three things its composer must select into ordered_events:
// `next_ts` (LEAD over the session), `engaged_duration` and `visible_duration`. A
// composer that keeps the old LAG-only CTE does not fail to compile — it fails at
// query time with "column next_ts does not exist", on one dashboard block, in
// production, for the first customer who opens it. And a composer that selects
// next_ts but forgets engaged_duration compiles AND runs: it silently reports the
// bounded legacy estimate for rows that carry a real measurement, a second
// definition of the metric living beside the first (the F16 defect).
//
// So: every raw SQL literal that computes prev_ts over a session must also compute
// next_ts, and — unless it carries every column with `s.*` / `SELECT *` — must name
// engaged_duration and visible_duration. Same scanning discipline as
// TestEveryEventReadCarriesTheConvictionFilter: raw string literals only.
func TestEveryDurationComposerCarriesNextTs(t *testing.T) {
	roots := []string{"..", "../../internal", "../../cmd"}
	seen := map[string]bool{}
	var files []string
	for _, root := range roots {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			abs, _ := filepath.Abs(path)
			if seen[abs] {
				return nil
			}
			seen[abs] = true
			files = append(files, path)
			return nil
		})
	}
	if len(files) < 20 {
		t.Fatalf("the walk found only %d source files — it is not looking where it thinks it is", len(files))
	}

	literal := regexp.MustCompile("(?s)`[^`]*`")
	// (?:,\s*(?:s\.)?id)? tolerates D3's tie-break (PULSE-224 review, spec Section 5.3):
	// "ORDER BY timestamp, id" (or "s.timestamp, s.id") is still the same session-ordering CTE
	// shape this guard exists to find, just with the deterministic tie-break appended.
	prevTs := regexp.MustCompile(`(?i)LAG\((?:s\.)?timestamp\)\s+OVER\s*\(PARTITION BY (?:s\.)?session_id ORDER BY (?:s\.)?timestamp(?:,\s*(?:s\.)?id)?\)\s+AS\s+prev_ts`)
	nextTs := regexp.MustCompile(`(?i)LEAD\((?:s\.)?timestamp\)\s+OVER\s*\(PARTITION BY (?:s\.)?session_id ORDER BY (?:s\.)?timestamp(?:,\s*(?:s\.)?id)?\)\s+AS\s+next_ts`)

	checked := 0
	var offenders []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, lit := range literal.FindAllString(string(src), -1) {
			if !prevTs.MatchString(lit) {
				continue
			}
			checked++
			// * A CTE that orders sessions but never reads a duration (the scroll-depth
			// * distribution) composes VisitMarksCTE, not PageTimeExpr; it needs no bound.
			if !strings.Contains(lit, "duration") {
				continue
			}
			if !nextTs.MatchString(lit) {
				offenders = append(offenders, f+": selects prev_ts but not next_ts (PageTimeExpr will fail at query time)")
				continue
			}
			for _, col := range []string{"engaged_duration", "visible_duration"} {
				if !strings.Contains(lit, col) {
					offenders = append(offenders, f+": selects next_ts but not "+col+" (PageTimeExpr would silently use a different definition)")
				}
			}
		}
	}

	if checked < 8 {
		t.Fatalf("only %d session-ordering CTEs were found — the pattern is wrong, and this test would pass while checking almost nothing", checked)
	}
	if len(offenders) > 0 {
		t.Errorf("%d composer(s) of the visit-duration constants are missing a column PageTimeExpr reads:\n  %s",
			len(offenders), strings.Join(offenders, "\n  "))
	}
}
