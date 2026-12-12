package api

import (
	"os"
	"strings"
	"testing"
)

// * Ingest has had no quarantine since 26-11-2026 (#1391): the bot filter's request rules judge a request at
// * arrival, and a request they turn away is counted and dropped, never set aside. The handler's comments described
// * the removed branch for two weeks after it went ("the Cerberus quarantine branch", "no quarantine row", "the
// * response-invariance note at the quarantine branch", a note that no longer existed), which is how a reader is
// * sent looking for code that is not there (R92, 12-12-2026).
// *
// * The one mention left is history that is still true of stored data: an identity anchor that names an event set
// * aside before 26-11-2026 is not found (inheritIdentity's guards).
func TestTheIngestHandlerDescribesNoQuarantine(t *testing.T) {
	src, err := os.ReadFile("events.go")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	docStart, docEnd := -1, -1
	for i, l := range lines {
		if strings.HasPrefix(l, "// * inheritIdentity resolves req.AnchorID") {
			docStart = i
		}
		if strings.HasPrefix(l, "func inheritIdentity(") {
			docEnd = i
		}
	}
	if docStart < 0 || docEnd < docStart {
		t.Fatal("inheritIdentity's doc comment not found in events.go: this test reads nothing")
	}
	for i, l := range lines {
		if strings.Contains(strings.ToLower(l), "quarantin") && (i < docStart || i > docEnd) {
			t.Errorf("events.go:%d describes a quarantine ingest no longer has: %s", i+1, strings.TrimSpace(l))
		}
	}
}

// * Ingest's one refusal hides whether a domain is registered from a request sent from another site's page, and from
// * no other: a client that sets Origin to the domain itself is admitted when it is registered, and the answer's timing
// * differs between a cached site and a database read. The comments say exactly that (R92, 12-12-2026); they had said
// * no answer shows whether a domain is registered at all.
func TestTheRefusalSaysWhatItDoesNotHide(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(src)
	}
	siteKey := read("site_key.go")
	start := strings.Index(siteKey, "// refuseIngest answers a visit no site admits")
	end := strings.Index(siteKey, "func refuseIngest(")
	if start < 0 || end < start {
		t.Fatal("refuseIngest's doc comment not found in site_key.go")
	}
	doc := siteKey[start:end]
	for _, want := range []string{"sets Origin (or Referer) to the claimed domain itself", "timing is not evened out"} {
		if !strings.Contains(doc, want) {
			t.Errorf("refuseIngest's doc does not say what the refusal leaves open: no %q", want)
		}
	}
	for file, overclaims := range map[string][]string{
		"site_key.go":            {"nor whether a domain is registered"},
		"events.go":              {"no answer shows whether a domain", "nobody's to learn"},
		"events_refusal_test.go": {"nobody's to learn", "told anyone whether"},
	} {
		src := read(file)
		for _, phrase := range overclaims {
			if strings.Contains(src, phrase) {
				t.Errorf("%s still claims more than holds: %q", file, phrase)
			}
		}
	}
}
