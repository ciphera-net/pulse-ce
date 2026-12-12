package pagerules

import (
	"regexp"
	"strings"
)

// minIdentifierLikeLen is the shortest segment IsIdentifierLike will call identifier-like on its
// own length. Below it, a segment reads as a short word or abbreviation far more often than an
// opaque token — see the classifier's worked examples in
// an internal note and
// an internal note §2 ("about", 5 bytes, fails on
// length alone).
const minIdentifierLikeLen = 6

var (
	// lowercaseHyphenWordsA matches a single lowercase word, or a hyphenated run of them, where the
	// FIRST segment is letters-only and every later segment is lowercase alphanumeric: "bigcommerce"
	// (zero hyphens — the `*` makes this branch cover plain words too), "aria-meter-name",
	// "aes-256-gcm", "open-source-privacy-tools-2026".
	lowercaseHyphenWordsA = regexp.MustCompile(`^[a-z]+(-[a-z0-9]+)*$`)
	// lowercaseHyphenWordsB matches a hyphenated run of lowercase-alnum segments where even the
	// FIRST segment may itself carry digits, as long as there is at least one hyphen ("web3-tools").
	// The `+` (not `*`) is what keeps a bare alnum token with no hyphen at all — "iphone15" — out of
	// this branch; see IsIdentifierLike's note on it below.
	lowercaseHyphenWordsB = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)+$`)
)

// IsIdentifierLike classifies a single URL path SEGMENT (never a whole path) as opaque-id-shaped,
// for the cardinality-based path-grouping job in internal/pathcardinality (design §2).
//
// It is a companion to isDynamic/AutoGroup above, not a replacement. isDynamic only ever fires
// with zero false-positive risk (a UUID, a 4+ digit number, 16+ hex) and groups unconditionally,
// segment by segment, at ingest. This is a looser shape heuristic that is NEVER trusted alone — the
// path-cardinality job only acts on it in aggregate, gated by the ≥10-identifier-like-children AND
// ≥80%-share thresholds. A single false positive here costs nothing on its own; the share is what
// protects a real collection such as "/learn/pulse" (89 children measured, 0% identifier-like).
//
// A segment is identifier-like when ALL of:
//   - it is at least minIdentifierLikeLen (6) bytes long
//   - it does not contain ':' (a rare path-segment shape this classifier declines to judge)
//   - it is NOT a lowercase, hyphen-separated word or run of words — a slug: "bigcommerce",
//     "aria-meter-name", "aes-256-gcm", "open-source-privacy-tools-2026"
//   - it has letters AND digits, OR it has mixed case (both an upper- and a lower-case letter)
//
// 🔑 "iphone15" is TRUE under this rule — 8 bytes, no hyphen, lowercase letters plus digits — and
// that is a deliberate reading of the spec, not an oversight. A shape-only classifier on ONE
// segment cannot tell "/products/iphone15" (a real, single product page) from an opaque token that
// happens to read as a word followed by a number; the design does not ask it to try. What protects
// a product catalogue whose slugs mostly look like this — "/products/iPhone15Pro" and its siblings
// — from being grouped is the PARENT-LEVEL gate in internal/pathcardinality: learning a parent needs
// >=10 identifier-like children AND they must be >=80% of that parent's distinct children, so a
// catalogue of mostly dictionary-word slugs (or one whose few numbered variants are a small
// minority) never crosses the bar. The design doc's §2 dry run measured this against real
// production parents and found zero false positives.
func IsIdentifierLike(seg string) bool {
	if len(seg) < minIdentifierLikeLen {
		return false
	}
	if strings.Contains(seg, ":") {
		return false
	}
	if lowercaseHyphenWordsA.MatchString(seg) || lowercaseHyphenWordsB.MatchString(seg) {
		return false
	}

	var hasUpper, hasLower, hasDigit bool
	for _, r := range seg {
		switch {
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	letterAndDigit := (hasUpper || hasLower) && hasDigit
	mixedCase := hasUpper && hasLower
	return letterAndDigit || mixedCase
}
