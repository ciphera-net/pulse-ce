package database

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNoQuarantineReadIgnoresTombstones scans this package's source and requires every read of
// quarantined_events to be scoped to live rows. The previous bot filter's code is gone (26-11-2026), and
// its table stays until Cerberus v2's PR 3: the Settings page's "earlier" row reads it (botfilter_summary.go).
//
// A behavioural test can only cover the queries someone remembered to exercise. This covers the
// ones nobody thought about — which is the failure mode, since the cost of forgetting the filter
// is that a customer is told their traffic is still being filtered after we gave it back, and the
// query that forgets it looks completely ordinary.
//
// It runs without a database, in the `unit` step, because DB tests here are selected by a
// hand-maintained -run regex and can silently not run.
func TestNoQuarantineReadIgnoresTombstones(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var offenders []string
	reads := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read source: %v", err)
		}
		n, off := quarantineReadOffenders(f, string(src))
		reads += n
		offenders = append(offenders, off...)
	}
	if reads == 0 {
		t.Fatal("no read of quarantined_events found: the scan is not looking where it thinks it is")
	}
	if len(offenders) > 0 {
		t.Fatalf("%d read(s) of quarantined_events do not filter tombstoned rows.\n"+
			"A restored row must not read as a live quarantine — the customer would be told their "+
			"traffic is still filtered after we gave it back.\n"+
			"Add `restored_at IS NULL`, or say `restored_at IS NOT NULL` if the query genuinely "+
			"wants withdrawn decisions.\n\n%s",
			len(offenders), strings.Join(offenders, "\n"))
	}
}

// quarantineReadOffenders returns how many raw string literals of one file read quarantined_events, and those
// that do not filter tombstoned rows.
func quarantineReadOffenders(file, text string) (int, []string) {
	// * Every query is a raw string literal, so the literal is the unit of analysis.
	// * That is far more robust than trying to find statement boundaries inside SQL, and it is
	// * why the tombstone predicate is written out at each query rather than interpolated: a
	// * predicate hidden behind a %s cannot be verified by reading the source.
	lits := regexp.MustCompile("(?s)`[^`]*`").FindAllStringIndex(text, -1)

	var offenders []string
	reads := 0
	for _, loc := range lits {
		lit := text[loc[0]:loc[1]]
		lower := strings.ToLower(lit)
		if !strings.Contains(lower, "from quarantined_events") {
			continue
		}
		reads++
		// * Writers, and the ledger read that deliberately wants withdrawn decisions.
		if strings.Contains(lower, "insert into cerberus_decisions") ||
			strings.Contains(lower, "restored_at is not null") ||
			strings.Contains(lower, "restored_at = now()") {
			continue
		}
		if strings.Contains(lower, "restored_at is null") {
			continue
		}
		line := 1 + strings.Count(text[:loc[0]], "\n")
		offenders = append(offenders, "  "+file+":"+itoa(line)+"  "+trim(lit))
	}

	return reads, offenders
}

func trim(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
