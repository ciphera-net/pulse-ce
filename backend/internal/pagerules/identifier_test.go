package pagerules

import "testing"

// TestIsIdentifierLike covers every example class in design §2
// (an internal note) and the
// audit's own path-segment shapes
// (an internal note).
func TestIsIdentifierLike(t *testing.T) {
	tests := []struct {
		name string
		seg  string
		want bool
	}{
		// * Real-content slugs (§2's "the parents with the most distinct children are real
		// * content" table) — must stay FALSE, or the classifier would collapse
		// * /learn/pulse, /glossary, /blog into :id.
		{"aria-meter-name (glossary term, hyphenated lowercase words)", "aria-meter-name", false},
		{"bigcommerce (single lowercase word)", "bigcommerce", false},
		{"aes-256-gcm (hyphenated lowercase word with a digit run)", "aes-256-gcm", false},
		{"open-source-privacy-tools-2026 (long hyphenated lowercase run)", "open-source-privacy-tools-2026", false},
		{"about (below the length floor)", "about", false},
		{"pricing (single lowercase word, length 7)", "pricing", false},

		// 🔑 iphone15: the spec lists this alongside the real-content slugs with a "?", asking
		// for a decision. Decision: TRUE. It is 8 bytes, has no hyphen, and is lowercase
		// letters plus digits — letters+digits is one of the two qualifying conditions, so the
		// classifier calls it identifier-like on its own. What keeps a real product page like
		// this from being auto-grouped is NOT this function: it is the parent-level ≥10-children
		// AND ≥80%-share gate in internal/pathcardinality, which the design's dry run measured
		// finds zero false positives on real production parents. See the doc comment on
		// IsIdentifierLike for the full reasoning.
		{"iphone15 (letters+digits, no hyphen — TRUE by the rule, protected at the parent level)", "iphone15", true},

		// * Opaque tokens — must stay TRUE, these are exactly what the job exists to catch.
		{"Abc123XyZqRt (mixed case + digits)", "Abc123XyZqRt", true},
		{"YmlnZ2VzdC (base64-shaped, mixed case)", "YmlnZ2VzdC", true},
		{"V1StGXR8_Z5jdHi6B-myT (mixed case token with underscore and hyphen)", "V1StGXR8_Z5jdHi6B-myT", true},
		{"N4bQ7xLk2WtP (12-char base62 invite code)", "N4bQ7xLk2WtP", true},
		{"b0215b118273fa58fb02579c9730f37a (32-char lowercase hex, letters+digits)", "b0215b118273fa58fb02579c9730f37a", true},

		// * Edge cases worth pinning explicitly.
		{"empty segment", "", false},
		{"exactly at the length floor, lowercase+digit", "ab12cd", true},
		{"one below the length floor, lowercase+digit", "ab12c", false},
		{"contains a colon", "user:123456", false},
		// * Pure digits have no letter at all, so they satisfy neither "letters+digits" nor
		// * "mixed case" and this classifier says false — that is fine, isDynamic/AutoGroup
		// * already groups a pure 4+ digit segment by shape, unconditionally, before this
		// * classifier is ever consulted.
		{"pure digits, long (shape rules already catch this, not this classifier)", "1234567890", false},
		{"single hyphen, both sides alnum with digits, no letters-only first segment", "web3-tools2", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsIdentifierLike(tt.seg); got != tt.want {
				t.Errorf("IsIdentifierLike(%q) = %v, want %v", tt.seg, got, tt.want)
			}
		})
	}
}
