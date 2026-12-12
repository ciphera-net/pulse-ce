package database

import (
	"reflect"
	"strings"
	"testing"
)

// countingScanner stands in for *sql.Row so the siteColumns/scanSiteRow pairing
// can be checked without a database — scanSiteRow takes the rowScanner
// interface precisely so it is substitutable here.
type countingScanner struct{ targets int }

func (c *countingScanner) Scan(dest ...any) error {
	c.targets = len(dest)
	return nil
}

func countSiteColumns() int {
	n := 0
	for _, col := range strings.Split(siteColumns, ",") {
		if strings.TrimSpace(col) != "" {
			n++
		}
	}
	return n
}

// The two halves are hand-maintained and drift silently in BOTH directions:
// a column added to the SELECT but not to the Scan fails at runtime with a
// column-count error, while a field scanned but never selected is worse — it
// stays zero forever and looks like missing data rather than a bug. That is
// exactly what happened to detected_framework, which was written by
// /detect-framework but absent from siteColumns, so every client read it as
// unset for the life of the feature.
func TestSiteColumnsMatchScanTargets(t *testing.T) {
	var s countingScanner
	if _, err := scanSiteRow(&s); err != nil {
		t.Fatalf("scanSiteRow returned an error with a stub scanner: %v", err)
	}

	if want := countSiteColumns(); s.targets != want {
		t.Fatalf("siteColumns lists %d columns but scanSiteRow scans %d targets — "+
			"the two must stay in column-order lockstep", want, s.targets)
	}
}

// detected_framework is the site's platform. It has to be SELECTed, or
// detection writes to a column no read path ever returns.
func TestSiteColumnsIncludeDetectedFramework(t *testing.T) {
	if !strings.Contains(siteColumns, "detected_framework") {
		t.Fatal("siteColumns must select detected_framework, or the platform is write-only")
	}
}

// An unset platform must reach the client as an explicit null, not as an absent
// key: the install panel distinguishes "no platform chosen yet" from "not
// loaded", and omitempty collapses those two into the same payload.
func TestDetectedFrameworkSerializesWhenNull(t *testing.T) {
	field, ok := reflect.TypeOf(Site{}).FieldByName("DetectedFramework")
	if !ok {
		t.Fatal("Site.DetectedFramework is missing")
	}
	if strings.Contains(field.Tag.Get("json"), "omitempty") {
		t.Fatal("Site.DetectedFramework must NOT be omitempty — an unset platform has to serialize as null")
	}
}
