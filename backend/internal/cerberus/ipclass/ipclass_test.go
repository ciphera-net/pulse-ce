package ipclass

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/cerberus/classify"
)

const header = "# format_rev: 1\n# built_at: 2026-08-10T00:00:00Z\n"

// TestLongestPrefixWins, and the specific case it exists for: a mobile carrier's allocation
// sitting INSIDE a transit or hosting block.
//
// A linear scan over an unsorted list answers with whichever entry it happens to reach first,
// which on the incumbent implementation is file order. Here the more specific prefix wins, so a
// carrier /20 inside a datacenter /12 classifies as a carrier — and that is the direction that
// protects people: a mobile ASN with a hosting sub-allocation still egresses real humans, and
// misclassifying them costs exactly the population this system has already false-positived.
func TestLongestPrefixWins(t *testing.T) {
	tbl, err := Parse(strings.NewReader(header +
		"10.0.0.0/8\tdatacenter\n" +
		"10.1.0.0/16\tmobile_carrier\n" +
		"192.0.2.0/24\tresidential\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	cases := []struct {
		ip   string
		want classify.ASNClass
	}{
		{"10.1.2.3", classify.ASNMobileCarrier},
		{"10.9.9.9", classify.ASNDatacenter},
		{"192.0.2.7", classify.ASNResidential},
		{"8.8.8.8", classify.ASNUnknown},
		{"not-an-ip", classify.ASNUnknown},
		{"", classify.ASNUnknown},
	}
	for _, tc := range cases {
		if got := tbl.Lookup(tc.ip); got != tc.want {
			t.Errorf("Lookup(%q) = %q, want %q", tc.ip, got, tc.want)
		}
	}
}

// TestUnknownIsNotResidential.
//
// The single most important property in this package, and the one a boolean cannot express. The
// incumbent is a datacenter yes/no, so everything unlisted is implicitly "a person" — including
// the CGNAT pools that egress a customer's real audience. The carrier list ships incomplete by
// construction, so an unlisted network must land on a value that means nothing.
func TestUnknownIsNotResidential(t *testing.T) {
	tbl, err := Parse(strings.NewReader(header + "203.0.113.0/24\tdatacenter\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := tbl.Lookup("198.51.100.1"); got != classify.ASNUnknown {
		t.Fatalf("an address with no entry classified as %q — `unknown` must never collapse into `residential`", got)
	}
	// * And `unknown` may not be written into the file: it would be a prefix asserting that
	// * nothing is known about it, which is not a fact anyone can establish.
	if _, err := Parse(strings.NewReader(header + "198.51.100.0/24\tunknown\n")); err == nil {
		t.Error("an artefact declaring a prefix `unknown` was accepted")
	}
}

// TestIPv6IsNotSpecialCased. The incumbent is IPv4-only, so every IPv6 visitor is silently
// unclassified — and nothing anywhere says so.
func TestIPv6IsNotSpecialCased(t *testing.T) {
	tbl, err := Parse(strings.NewReader(header + "2001:db8::/32\tdatacenter\n1.2.3.0/24\tresidential\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := tbl.Lookup("2001:db8::1"); got != classify.ASNDatacenter {
		t.Errorf("IPv6 lookup = %q, want datacenter", got)
	}
	// * A v4-mapped v6 address must answer as the v4 address it is, or a client arriving over a
	// * dual-stack proxy is classified differently from the same client arriving directly.
	if got := tbl.Lookup("::ffff:1.2.3.4"); got != classify.ASNResidential {
		t.Errorf("v4-mapped lookup = %q, want residential", got)
	}
}

// TestArtefactRejectsWhatCannotBeTrusted covers the three ways a load goes wrong quietly.
func TestArtefactRejectsWhatCannotBeTrusted(t *testing.T) {
	if _, err := Parse(strings.NewReader("# format_rev: 99\n1.2.3.0/24\tdatacenter\n")); err == nil {
		t.Error("an artefact in an unknown format was accepted — a loader that cannot tell formats apart reads next year's file as this year's")
	}
	if _, err := Parse(strings.NewReader(header)); err == nil {
		t.Error("an artefact with no prefixes was accepted — it would silently classify the whole internet as unknown")
	}
	if _, err := Parse(strings.NewReader(header + "1.2.3.0/24\tsomething-else\n")); err == nil {
		t.Error("an artefact with an unknown class was accepted")
	}
}

// TestShrunkArtefactIsRefused.
//
// A truncated fetch produces a perfectly valid, much smaller artefact. Installing one would
// reclassify most of the internet as `unknown`, silently, and every rule downstream would read
// that as "nothing established". This is the failure mode that has no error message unless
// somebody writes one.
func TestShrunkArtefactIsRefused(t *testing.T) {
	big := header
	for i := 0; i < 100; i++ {
		big += "10." + itoa(i) + ".0.0/16\tdatacenter\n"
	}
	full, err := Parse(strings.NewReader(big))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	Swap(full)
	t.Cleanup(func() { Swap(&Table{}) })

	dir := t.TempDir()
	small := dir + "/small.tsv"
	writeFile(t, small, header+"10.0.0.0/16\tdatacenter\n")

	res, err := LoadFrom(small)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if res.Rejected == "" {
		t.Fatal("a table 99% smaller than the one in force was installed without complaint")
	}
	if Current().Len() != 100 {
		t.Fatalf("the previous table was replaced anyway (%d prefixes in force)", Current().Len())
	}

	// * The straddle: a table of comparable size MUST install, or the check above would also pass
	// * against a loader that never installs anything.
	ok := dir + "/ok.tsv"
	writeFile(t, ok, big)
	if res, err := LoadFrom(ok); err != nil || res.Rejected != "" {
		t.Fatalf("a same-size table was refused: %v %q", err, res.Rejected)
	}
}

// TestEmbeddedFallbackParses. It is the boot fallback for a missing mount, so it has to be valid
// in the binary — and if it is not, the failure is at boot in production, not here.
func TestEmbeddedFallbackParses(t *testing.T) {
	tbl, err := Parse(strings.NewReader(embedded))
	if err != nil {
		t.Fatalf("the embedded artefact does not parse: %v", err)
	}
	if tbl.Len() < 1000 {
		t.Fatalf("the embedded artefact holds %d prefixes; the list it was seeded from had ~2,500", tbl.Len())
	}
	if tbl.BuiltAt().IsZero() {
		t.Error("the embedded artefact has no built_at, so its staleness cannot be reported")
	}
	// * Every seeded entry is `datacenter`, and that is deliberate: the list it came from was a
	// * boolean and carries no information about carriers or residential networks. Asserting it
	// * here so that a future edit which invents carrier data has to justify itself.
	for _, e := range tbl.entries {
		if e.class != classify.ASNDatacenter {
			t.Fatalf("the embedded fallback claims %q for %s — it is seeded from a datacenter-only list and must not invent anything else", e.class, e.prefix)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := writeStringFile(path, content); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
