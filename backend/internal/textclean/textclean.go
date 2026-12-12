// Package textclean cleans text a customer's file supplied before Pulse stores it (the analytics
// import's upload pipeline, PULSE-107; design an internal note
// §3.12b M2-l(5)).
//
// A value in an exported file is text somebody else's tracker recorded — a page path, a referrer, a
// campaign tag — and every string Pulse shows next to its own must say what it shows. So a stored
// value is valid UTF-8 and carries no character that renders as nothing or reorders what follows it.
//
// It is deliberately NOT the MCP layer's CleanVisitorString (internal/api/mcp_clean.go), whose own
// comment scopes it to the MCP surface: that one collapses white space and ellipsises at 200 runes
// for a model to read, while this one is the ingest rule for STORED values, whose length caps belong
// to each field (TruncateBytes). They share the same Unicode property test for what is invisible.
package textclean

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Clean returns s as valid UTF-8 — each invalid byte sequence replaced by U+FFFD, visibly — with
// every control, invisible and bidirectional-formatting rune removed, and '<' and '>' removed (native
// ingest's stripHTML rule, F-12), then trimmed of surrounding white space. Nothing else changes: case,
// inner spaces and punctuation are the value's own.
func Clean(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\ufffd")
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '<' || r == '>' || removed(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// removed decides by Unicode PROPERTY, the rule mcp_clean.go's isInvisibleOrControl documents,
// because a hand-kept list of ranges is complete only until the next review finds a class it missed:
//   - Cc, every C0 and C1 control and DEL — tab and line breaks included: a stored key has no lines;
//   - Cf, format characters: zero-width space and joiners, LRM/RLM/ALM, the bidi embeddings,
//     overrides and isolates, word joiner, BOM, soft hyphen, tag characters;
//   - Other_Default_Ignorable_Code_Point and Variation_Selector (a known byte-smuggling channel);
//   - Zl and Zp, the line and paragraph separators.
func removed(r rune) bool {
	return unicode.IsControl(r) ||
		unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		unicode.Is(unicode.Variation_Selector, r) ||
		unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

// TruncateBytes returns s cut to at most n bytes at a rune boundary, so a multi-byte character is
// never split into invalid UTF-8. s is assumed valid (Clean's output).
func TruncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
