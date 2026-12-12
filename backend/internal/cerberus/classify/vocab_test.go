package classify

import "testing"

// TestEveryVocabularyIsTotal.
//
// These columns carry TEXT with no database CHECK, by design — a Postgres enum would bake our
// vocabulary into an adopter's schema. What replaces the CHECK is this: an exhaustive Valid(), and
// a test that every declared value passes it and a fabricated one does not. Without the second
// half, a Valid() that returned true unconditionally would pass the first.
func TestEveryVocabularyIsTotal(t *testing.T) {
	for _, c := range AllUAClasses() {
		if !c.Valid() {
			t.Errorf("UAClass %q is in the enum but fails Valid()", c)
		}
	}
	for _, c := range AllASNClasses() {
		if !c.Valid() {
			t.Errorf("ASNClass %q is in the enum but fails Valid()", c)
		}
	}
	for _, s := range AllReferrerSources() {
		if !s.Valid() {
			t.Errorf("ReferrerSource %q is in the enum but fails Valid()", s)
		}
	}
	if UAClass("residential").Valid() || ASNClass("browser").Valid() || ReferrerSource("document").Valid() {
		t.Error("Valid() accepts a value outside its own vocabulary, so it is checking nothing")
	}
}

// TestOnlyDocumentReferrerIsObservedProvenance.
//
// This single predicate closes three of the four known referrer bypasses. `utm_source`, `source`
// and `ref` are query parameters the visitor's own URL supplies; `ua_inference` invents a label
// from a header; `sticky` copies one out of a cache. None of them is evidence Pulse observed, and
// no allowlist may be granted on any of them.
func TestOnlyDocumentReferrerIsObservedProvenance(t *testing.T) {
	observed := 0
	for _, s := range AllReferrerSources() {
		if s.Observed() {
			observed++
			if s != RefDocumentReferrer {
				t.Errorf("%q claims to be observed provenance", s)
			}
		}
	}
	if observed != 1 {
		t.Fatalf("%d provenances claim to be observed, want exactly 1", observed)
	}
	// * The corrected branch is the trap: a REAL referrer was seen, and then the label was
	// * replaced from the User-Agent. The label is no longer the thing that was observed.
	if RefDocumentReferrerCorrected.Observed() {
		t.Error("a UA-corrected label counts as observed provenance — the label is not what was observed")
	}
}
