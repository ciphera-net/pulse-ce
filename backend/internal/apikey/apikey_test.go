package apikey

import (
	"regexp"
	"strings"
	"testing"
)

func TestGenerateProducesAParseableToken(t *testing.T) {
	for _, prefix := range []string{PrefixLive, PrefixTest} {
		t.Run(prefix, func(t *testing.T) {
			token, hash, last4, err := Generate(prefix)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}

			gotPrefix, err := Parse(token)
			if err != nil {
				t.Fatalf("Parse(%q): %v", token, err)
			}
			if gotPrefix != prefix {
				t.Errorf("prefix: got %q, want %q", gotPrefix, prefix)
			}
			if !strings.HasPrefix(token, prefix+"_") {
				t.Errorf("token %q does not start with %q", token, prefix)
			}
			if len(hash) != 32 {
				t.Errorf("hash length: got %d, want 32", len(hash))
			}
			if len(last4) != last4Chars {
				t.Errorf("last4: got %q (%d chars), want %d", last4, len(last4), last4Chars)
			}
			if !strings.HasSuffix(strings.Split(token, "_")[3], last4) {
				t.Errorf("last4 %q is not the tail of the secret segment in %q", last4, token)
			}
		})
	}
}

func TestGenerateRejectsAnUnknownPrefix(t *testing.T) {
	for _, prefix := range []string{"", "pulse_sk", "pulse_pk_live", "stripe_sk_live"} {
		if _, _, _, err := Generate(prefix); err == nil {
			t.Errorf("Generate(%q): expected an error, got nil", prefix)
		}
	}
}

// * Every token must be unique — a collision would mean two organizations sharing
// * one credential, and the unique index on key_hash would reject the second
// * insert with a confusing error rather than the real problem.
func TestGenerateIsUnique(t *testing.T) {
	const runs = 500
	seen := make(map[string]bool, runs)
	for i := 0; i < runs; i++ {
		token, _, _, err := Generate(PrefixLive)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if seen[token] {
			t.Fatalf("duplicate token after %d generations: %q", i, token)
		}
		seen[token] = true
	}
}

func TestHashIsStableAndDistinct(t *testing.T) {
	tokenA, hashA, _, _ := Generate(PrefixLive)
	_, hashB, _, _ := Generate(PrefixLive)

	if string(Hash(tokenA)) != string(hashA) {
		t.Error("Hash(token) does not match the digest Generate returned — auth lookups would never match")
	}
	if string(hashA) == string(hashB) {
		t.Error("two distinct tokens produced the same digest")
	}
	if strings.Contains(string(hashA), tokenA) {
		t.Error("the digest contains the token verbatim")
	}
}

func TestParseRejectsMalformedTokens(t *testing.T) {
	valid, _, _, _ := Generate(PrefixLive)
	parts := strings.Split(valid, "_")
	// * pulse, sk, live, <secret>, <checksum>
	secret, sum := parts[3], parts[4]

	cases := []struct {
		name  string
		token string
	}{
		{"empty", ""},
		{"no separators", "notatoken"},
		{"prefix only", PrefixLive},
		{"missing checksum", PrefixLive + "_" + secret},
		{"unknown prefix", "pulse_pk_live_" + secret + "_" + sum},
		{"another vendor's prefix", "stripe_sk_live_" + secret + "_" + sum},
		{"truncated secret", PrefixLive + "_" + secret[:20] + "_" + sum},
		{"overlong secret", PrefixLive + "_" + secret + "aaaa_" + sum},
		{"truncated checksum", PrefixLive + "_" + secret + "_" + sum[:3]},
		{"wrong checksum", PrefixLive + "_" + secret + "_aaaaaa"},
		{"non-base32 secret", PrefixLive + "_" + strings.Repeat("!", 26) + "_" + sum},
		{"uppercase secret", PrefixLive + "_" + strings.ToUpper(secret) + "_" + sum},
		{"trailing whitespace", valid + " "},
		{"leading whitespace", " " + valid},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.token); err == nil {
				t.Errorf("Parse(%q): expected an error, got nil", tc.token)
			}
		})
	}
}

// * The checksum binds the prefix to the secret, so a live secret cannot be
// * replayed as a test key (or the reverse) by swapping the prefix.
func TestParseRejectsAPrefixSwap(t *testing.T) {
	live, _, _, _ := Generate(PrefixLive)
	parts := strings.Split(live, "_")
	secret, sum := parts[3], parts[4]

	swapped := PrefixTest + "_" + secret + "_" + sum
	if _, err := Parse(swapped); err == nil {
		t.Error("a live secret re-labelled as a test key parsed successfully — the checksum is not binding the prefix")
	}
}

// * Parse must never be mistaken for authentication: a well-formed token that was
// * never issued still parses. This encodes that expectation so nobody "optimises"
// * the database lookup away on the strength of a passing Parse.
func TestParseAcceptsAWellFormedButNeverIssuedToken(t *testing.T) {
	token, _, _, err := Generate(PrefixLive)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, err := Parse(token); err != nil {
		t.Fatalf("Parse rejected a well-formed token: %v", err)
	}
	// * Nothing was persisted. Parse succeeding here is correct and is exactly why
	// * the middleware must still resolve the digest against a live row.
}

// * MCP credentials: one shape per kind, and a token is accepted only under
// * the prefix it was minted with — an access token presented as a refresh
// * token (or as an API key) is junk before any lookup.
func TestMCPTokensParseOnlyUnderTheirOwnPrefix(t *testing.T) {
	kinds := []string{PrefixMCPAccess, PrefixMCPRefresh, PrefixMCPCode}
	for _, kind := range kinds {
		tok, hash, err := GenerateMCP(kind)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(tok, kind+"_") || len(tok) != len(kind)+1+secretChars+1+checksumChars {
			t.Errorf("%s: bad shape %q", kind, tok)
		}
		if string(hash) != string(Hash(tok)) {
			t.Errorf("%s: hash is not Hash(token)", kind)
		}
		for _, other := range kinds {
			err := ParseMCP(tok, other)
			if (other == kind) != (err == nil) {
				t.Errorf("ParseMCP(%s token, %s) = %v", kind, other, err)
			}
		}
		if _, err := Parse(tok); err == nil {
			t.Errorf("%s token parsed as an API key", kind)
		}
		// * A secret moved onto another kind's prefix fails its checksum.
		swapped := PrefixMCPRefresh + tok[len(kind):]
		if kind != PrefixMCPRefresh && ParseMCP(swapped, PrefixMCPRefresh) == nil {
			t.Errorf("%s secret transplanted onto pulse_rt parsed", kind)
		}
	}
	if _, _, err := GenerateMCP(PrefixLive); err == nil {
		t.Error("GenerateMCP must refuse an API-key prefix")
	}
	if ParseMCP("pulse_at_short_abcdef", PrefixMCPAccess) == nil {
		t.Error("a truncated token parsed")
	}
}

// * The WordPress-connect credentials: a code and a status token parse only
// * under their own prefix, never as each other, an MCP credential or an API
// * key, and no other kind parses as one of them.
// *
// * MUST FAIL ON: a shared checksum between the two prefixes; ParseWordPress
// * accepting an MCP prefix; the status token's shape drifting from the one the
// * plugin checks (^pulse_ws_[a-z2-7]{26}_[a-z2-7]{6}$).
func TestWordPressTokensParseOnlyUnderTheirOwnPrefix(t *testing.T) {
	kinds := []string{PrefixWordPressCode, PrefixWordPressStatus}
	shape := regexp.MustCompile(`^pulse_w[cs]_[a-z2-7]{26}_[a-z2-7]{6}$`)
	for _, kind := range kinds {
		tok, hash, err := GenerateWordPress(kind)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(tok, kind+"_") || !shape.MatchString(tok) {
			t.Errorf("%s: bad shape %q", kind, tok)
		}
		if string(hash) != string(Hash(tok)) {
			t.Errorf("%s: hash is not Hash(token)", kind)
		}
		for _, other := range kinds {
			if err := ParseWordPress(tok, other); (other == kind) != (err == nil) {
				t.Errorf("ParseWordPress(%s token, %s) = %v", kind, other, err)
			}
		}
		for _, mcp := range []string{PrefixMCPAccess, PrefixMCPRefresh, PrefixMCPCode} {
			if ParseMCP(tok, mcp) == nil {
				t.Errorf("%s token parsed as %s", kind, mcp)
			}
		}
		if _, err := Parse(tok); err == nil {
			t.Errorf("%s token parsed as an API key", kind)
		}
		// * A secret moved onto the other kind's prefix fails its checksum.
		other := PrefixWordPressStatus
		if kind == PrefixWordPressStatus {
			other = PrefixWordPressCode
		}
		if ParseWordPress(other+tok[len(kind):], other) == nil {
			t.Errorf("%s secret transplanted onto %s parsed", kind, other)
		}
	}
	// * And the other way round: no other kind parses here.
	for _, mcp := range []string{PrefixMCPAccess, PrefixMCPRefresh, PrefixMCPCode} {
		tok, _, err := GenerateMCP(mcp)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range kinds {
			if ParseWordPress(tok, kind) == nil {
				t.Errorf("an %s token parsed as %s", mcp, kind)
			}
		}
	}
	key, _, _, err := Generate(PrefixLive)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range kinds {
		if ParseWordPress(key, kind) == nil {
			t.Errorf("an API key parsed as %s", kind)
		}
		if _, _, err := GenerateWordPress(PrefixMCPAccess); err == nil {
			t.Error("GenerateWordPress must refuse an MCP prefix")
		}
		if ParseWordPress(kind+"_short_abcdef", kind) == nil {
			t.Errorf("a truncated %s token parsed", kind)
		}
	}
	if ParseWordPress("", PrefixWordPressStatus) == nil || ParseWordPress("pulse_ws", PrefixWordPressStatus) == nil {
		t.Error("an empty or bare-prefix token parsed")
	}
	if err := ParseWordPress("anything", PrefixLive); err == nil {
		t.Error("ParseWordPress must refuse a prefix that is not a WordPress kind")
	}
}
