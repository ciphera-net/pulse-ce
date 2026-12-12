package classify

import "testing"

// * The four values in this block were captured from the LIVE bunny.net edge against
// * pulse-api-staging.ciphera.net on 12-08-2026, not constructed. They are the evidence that the
// * header arrives, that it varies with the handshake, and that a caller cannot choose it.
const (
	liveCurlDefault = "t13d4907h2_0d8feac7bc37_7395dae3b2f3" // curl, TLS 1.3, h2
	liveCurlTLS12   = "t12d4605h2_85626a9a5f7f_72d5d7dee592" // curl --tlsv1.2 --tls-max 1.2
	liveCurlHTTP11  = "t13d4907h1_0d8feac7bc37_7395dae3b2f3" // curl --http1.1
)

func TestJA4_LiveEdgeSamples(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want JA4Class
	}{
		{"tls1.3 h2 is modern", liveCurlDefault, JA4BrowserModern},
		{"tls1.2 downgrades to legacy", liveCurlTLS12, JA4BrowserLegacy},
		{"http/1.1 alpn is still modern tls", liveCurlHTTP11, JA4BrowserModern},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := JA4(tc.raw); got != tc.want {
				t.Fatalf("JA4(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// * The forgery result is an infrastructure property, not a code property, so it cannot be asserted
// * here. What CAN be asserted is that the two live samples differ — if the edge ever started
// * emitting a constant, this test still passes but the signal is worthless. Guard the property the
// * signal actually depends on: that different handshakes produce different classes.
func TestJA4_HandshakeShapeChangesClass(t *testing.T) {
	if JA4(liveCurlDefault) == JA4(liveCurlTLS12) {
		t.Fatal("TLS 1.3 and TLS 1.2 samples classified identically; the class carries no information")
	}
}

func TestJA4_EmptyIsNotUnknown(t *testing.T) {
	// * The distinction the whole column rests on: no header observed is not the same fact as a
	// * header that failed to parse. Collapsing them lets a rule read "bypassed the CDN" as "clean".
	for _, raw := range []string{"", "   ", "\t"} {
		if got := JA4(raw); got != "" {
			t.Fatalf("JA4(%q) = %q, want empty so the caller stores NULL", raw, got)
		}
	}
	if JA4("nonsense") != JA4Unknown {
		t.Fatal("a present-but-unparseable header must be unknown, not empty")
	}
}

func TestJA4_NoALPN(t *testing.T) {
	// * "00" in the ALPN position: no mainstream browser does this.
	if got := JA4("t13d490700_0d8feac7bc37_7395dae3b2f3"); got != JA4NoALPN {
		t.Fatalf("got %q, want %q", got, JA4NoALPN)
	}
	// * no_alpn must win over the version bucket — a TLS 1.3 handshake with no ALPN is the more
	// * specific observation and must not be flattened into browser_modern.
	if got := JA4("t13d490700"); got != JA4NoALPN {
		t.Fatalf("bare JA4_a with no ALPN: got %q, want %q", got, JA4NoALPN)
	}
}

func TestJA4_NoSNIBeatsNoALPN(t *testing.T) {
	// * Precedence is deliberate: no_sni indicates an edge assumption is wrong and must not be
	// * masked by the more common no_alpn.
	if got := JA4("t13i490700_a_b"); got != JA4NoSNI {
		t.Fatalf("got %q, want %q", got, JA4NoSNI)
	}
}

func TestJA4_QUICIsClassified(t *testing.T) {
	if got := JA4("q13d4907h3_0d8feac7bc37_7395dae3b2f3"); got != JA4BrowserModern {
		t.Fatalf("QUIC h3: got %q, want %q", got, JA4BrowserModern)
	}
}

func TestJA4_MalformedIsUnknownNotGarbage(t *testing.T) {
	// * Every one of these is a present header. None may produce a value outside the vocabulary,
	// * and none may produce empty (which the caller would store as NULL = never observed).
	for _, raw := range []string{
		"t13d4907",                   // too short
		"t13d4907h2x",                // too long
		"x13d4907h2",                 // unknown transport
		"t99d4907h2",                 // unknown version
		"t13x4907h2",                 // unknown SNI flag
		"t00d4907h2",                 // version unknown to the edge
		"________",                   // separators only
		"_0d8feac7bc37_7395dae3b2f3", // empty JA4_a
	} {
		got := JA4(raw)
		if got == "" {
			t.Fatalf("JA4(%q) returned empty; a present header must never look like an absent one", raw)
		}
		if !got.Valid() {
			t.Fatalf("JA4(%q) = %q, which is outside the vocabulary", raw, got)
		}
	}
}

func TestJA4Class_ValidIsTotal(t *testing.T) {
	// * Mirrors the totality test the other vocabularies carry: every declared constant must be
	// * accepted, and nothing else may be.
	for _, c := range AllJA4Classes() {
		if !c.Valid() {
			t.Fatalf("%q is in AllJA4Classes but Valid() rejects it", c)
		}
	}
	if len(AllJA4Classes()) != 5 {
		t.Fatalf("vocabulary size changed to %d; update the column comment in migration 133 too",
			len(AllJA4Classes()))
	}
	for _, bad := range []JA4Class{"", "browser", "bot", "datacenter", "BROWSER_MODERN"} {
		if bad.Valid() {
			t.Fatalf("%q must not be valid", bad)
		}
	}
}

// * Whatever the edge sends, the derivation must land inside the vocabulary or return empty. This
// * is the guard that stops an upstream grammar change from writing an uninterpretable string.
func TestJA4_TotalOverArbitraryInput(t *testing.T) {
	inputs := []string{
		"", " ", "t", "tt", "t13d4907h2", liveCurlDefault, liveCurlTLS12, liveCurlHTTP11,
		"q13d4907h3", "d13d4907h2", "t13i4907h2", "t10d0102h1", "ts3d0102h1",
		"totally-different-format", "t13d4907h2_", "_", "__",
	}
	for _, in := range inputs {
		got := JA4(in)
		if got != "" && !got.Valid() {
			t.Fatalf("JA4(%q) = %q, outside the vocabulary", in, got)
		}
	}
}
