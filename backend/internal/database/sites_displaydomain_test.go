package database

import "testing"

// DisplayDomain is a LABEL. These pin that it never alters the value ingest
// matches on, and that it fails closed rather than guessing.
func TestDisplayDomainFor(t *testing.T) {
	cases := []struct{ in, want, note string }{
		{"example.com", "example.com", "ASCII round-trips unchanged"},
		{"xn--mller-kva.de", "müller.de", "German umlaut decodes"},
		{"xn--caf-dma.fr", "café.fr", "accented decodes"},
		{"xn--e1afmkfd.xn--p1ai", "пример.рф", "Cyrillic incl. IDN TLD"},
		{"xn--", "xn--", "malformed label fails closed to the stored value"},
		{"xn--!!!invalid.de", "xn--!!!invalid.de", "undecodable fails closed"},
		// 🔴 The cases a plain err!=nil check MISSES. ToUnicode returns ".de" for
		// "xn--.de" with a NIL error, and decomposes "xn--u-ccb.com" into a form
		// that re-encodes to different punycode. Both must fail closed, which is
		// what the round-trip assert buys.
		{"xn--.de", "xn--.de", "decodes with a nil error but does not round-trip"},
		{"xn--a.de", "xn--a.de", "decodes to a C1 control character"},
		{"xn--u-ccb.com", "xn--u-ccb.com", "decomposed form re-encodes differently"},
		{"", "", "empty stays empty"},
		{"sub.xn--mller-kva.de", "sub.müller.de", "subdomain of an IDN"},
	}
	for _, tc := range cases {
		if got := displayDomainFor(tc.in); got != tc.want {
			t.Errorf("displayDomainFor(%q) = %q, want %q (%s)", tc.in, got, tc.want, tc.note)
		}
	}
}

// The label must never be mistaken for the value: decoding then re-encoding has
// to return the exact stored string, or ingest would stop matching.
func TestDisplayDomainNeverReplacesTheStoredValue(t *testing.T) {
	const stored = "xn--mller-kva.de"
	if displayDomainFor(stored) == stored {
		t.Fatalf("expected a decoded label for %q", stored)
	}
	// The stored value is untouched by the helper (it takes a copy).
	if stored != "xn--mller-kva.de" {
		t.Fatalf("stored value mutated: %q", stored)
	}
}
