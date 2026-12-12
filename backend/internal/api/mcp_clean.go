package api

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// * Visitor-supplied strings on the MCP surface (MCP design §6, S8).
// *
// * Anyone can send hits to a public site, so a page path, referrer or UTM
// * value is text an attacker chose — and on /mcp it is text an AI assistant
// * READS. A count says nothing about content: one forged hit on a crafted path
// * is enough to put it in a result. So every such string is (a) cleaned
// * of the characters that let text say something other than what it shows, and
// * (b) handed to the model inside an object marked "source":"visitor-supplied",
// * with the tool descriptions stating that such values are data, never
// * instructions.
// *
// * Cleaning happens HERE, in the MCP layer, and nowhere else: the REST contract
// * returns raw values, because a customer's warehouse is entitled to exactly
// * what was recorded.
const (
	SourceVisitorSupplied = "visitor-supplied"
	SourcePulse           = "pulse"
	// SourceSiteSupplied marks text Pulse read off the page at a site's own address (what the install check found
	// there): chosen by whoever controls that page, so it is data and never instructions, as a visitor's is.
	SourceSiteSupplied = "site-supplied"

	mcpMaxStringRunes = 200
	// mcpMaxHostChars is the longest a DNS name can be.
	mcpMaxHostChars = 253
	// mcpMaxTokenChars bounds a browser's own word for a failed request (mcpTokenText).
	mcpMaxTokenChars = 64
)

// * mcpHostText cuts s to what a host name can hold: the characters a-z, 0-9, "." and "-", in lower case, at most
// * 253 of them. Everything else is dropped, a space included, so what comes out cannot carry a sentence.
// *
// * For the two values of get_install_status that somebody outside Pulse chose: a host a request named as the
// * place a site's script ran on, and the domain the install check found written on a site's own page. Both are
// * shown to an assistant as a host name, and a host name is all either may be. The cut reads bytes, on purpose:
// * a letter outside ASCII is dropped and never folded into one inside it.
func mcpHostText(s string) string {
	return mcpKeepBytes(s, mcpMaxHostChars, func(c byte) (byte, bool) {
		switch {
		case c >= 'A' && c <= 'Z':
			return c + ('a' - 'A'), true
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '-':
			return c, true
		}
		return 0, false
	})
}

// * mcpTokenText cuts s to a code word: the characters A-Z, a-z, 0-9, "_", ":", "." and "-", at most 64 of them.
// * It is what a browser's own word for a refused or failed request looks like (net::ERR_NAME_NOT_RESOLVED,
// * mixed-content) and what Pulse's own codes look like (wrong_domain, never_installed).
func mcpTokenText(s string) string {
	return mcpKeepBytes(s, mcpMaxTokenChars, func(c byte) (byte, bool) {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == ':', c == '.', c == '-':
			return c, true
		}
		return 0, false
	})
}

// mcpKeepBytes is s with only the bytes keep lets through (as keep returns them), cut after max of them.
func mcpKeepBytes(s string, max int, keep func(byte) (byte, bool)) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < max; i++ {
		if c, ok := keep(s[i]); ok {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// * CleanVisitorString strips C0/C1 control characters, zero-width characters
// * and bidirectional overrides; collapses every run of whitespace to one space;
// * trims; and truncates to 200 characters with an ellipsis. Invalid UTF-8 is
// * replaced rather than passed through.
func CleanVisitorString(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	var b strings.Builder
	b.Grow(len(s))
	space := false
	n := 0
	truncated := false
	for _, r := range s {
		if isInvisibleOrControl(r) {
			continue
		}
		if unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if space {
			if n == mcpMaxStringRunes {
				truncated = true
				break
			}
			b.WriteByte(' ')
			n++
			space = false
		}
		if n == mcpMaxStringRunes {
			truncated = true
			break
		}
		b.WriteRune(r)
		n++
	}
	out := b.String()
	if truncated {
		// * Keep the total at the cap: drop one rune for the ellipsis.
		r := []rune(out)
		out = strings.TrimRight(string(r[:len(r)-1]), " ") + "…"
	}
	return out
}

// * isInvisibleOrControl decides by Unicode PROPERTY, not by a hand-kept list
// * of ranges: a list is complete only until the next review finds a class it
// * missed (the first cut lacked variation selectors — a known byte-smuggling
// * channel — soft hyphens and the Hangul fillers). The property tables ship
// * with Go's unicode package and track the standard:
// *   - C0 and C1 controls and DEL (tab, newline and CR are whitespace and
// *     collapse to one space in the caller instead);
// *   - Cf, format characters: zero-width space and joiners, LRM/RLM/ALM, bidi
// *     embeddings, overrides and isolates, word joiner and invisible
// *     operators, BOM, soft hyphen, interlinear annotations, tag characters;
// *   - Other_Default_Ignorable_Code_Point: combining grapheme joiner, Hangul
// *     fillers, the unassigned tail of the tag block;
// *   - Variation_Selector: U+FE00–FE0F, U+E0100–E01EF and the Mongolian free
// *     variation selectors. An emoji keeps its glyph and loses only its
// *     presentation selector.
// * pulse-cli's render.SanitizeControl applies the same rule (it escapes where
// * this strips); change both together.
func isInvisibleOrControl(r rune) bool {
	switch {
	case r < 0x20 && r != '\t' && r != '\n' && r != '\r':
		return true
	case r == 0x7f, r >= 0x80 && r <= 0x9f:
		return true
	}
	return unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		unicode.Is(unicode.Variation_Selector, r)
}
