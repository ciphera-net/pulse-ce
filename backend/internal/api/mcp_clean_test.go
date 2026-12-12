package api

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanVisitorString(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain path untouched", "/pricing?plan=pro", "/pricing?plan=pro"},
		{"C0 controls removed", "/a\x00b\x07c\x1bd", "/abcd"},
		{"ANSI escape leaves no ESC byte", "\x1b[31mred\x1b[0m", "[31mred[0m"},
		{"C1 and DEL removed", "a\u0085b\u009bc\x7fd", "abcd"},
		{"zero-width removed", "ig\u200bnore\u200c pre\u200dvious\ufeff", "ignore previous"},
		{"bidi overrides removed", "/\u202egnp.exe\u202c", "/gnp.exe"},
		{"bidi isolates removed", "a\u2066b\u2069c", "abc"},
		{"tag characters removed (ASCII smuggling)", "hi\U000E0041\U000E0042\U000E007F", "hi"},
		{"whitespace collapsed, newlines too", "  line one\n\n\tline   two \r\n", "line one line two"},
		{"invalid UTF-8 replaced", "a\xffb", "a�b"},
		{"empty stays empty", "", ""},
		{"only invisibles becomes empty", "\u200b\u202e\x00", ""},
		// * Found by the M2 review: the first cut enumerated ranges and missed these.
		{"variation selectors removed (byte smuggling)", "a\ufe0f\U000E0100b\U000E01EFc", "abc"},
		{"soft hyphen removed", "in\u00advis\u00adible", "invisible"},
		{"combining grapheme joiner removed", "a\u034fb", "ab"},
		{"Hangul fillers removed", "x\u115f\u1160\u3164\uffa0y", "xy"},
		{"interlinear annotations removed", "a\ufff9b\ufffac\ufffbd", "abcd"},
		{"Mongolian vowel separator removed", "a\u180eb", "ab"},
		// * Ordinary international text must survive untouched.
		{"accents kept", "Zürich naïve café", "Zürich naïve café"},
		{"CJK kept", "/ja/日本語のページ", "/ja/日本語のページ"},
		{"RTL letters kept, marks gone", "\u200fمرحبا", "مرحبا"},
		{"emoji keeps its glyph, loses only its selector", "love \u2764\ufe0f and \U0001F600", "love \u2764 and \U0001F600"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CleanVisitorString(tc.in); got != tc.want {
				t.Errorf("CleanVisitorString(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// * The cap is 200 characters INCLUDING the ellipsis, measured in runes, so a
// * multi-byte value is never cut mid-character.
func TestCleanVisitorStringTruncates(t *testing.T) {
	long := strings.Repeat("é", 500)
	got := CleanVisitorString(long)
	if n := utf8.RuneCountInString(got); n != 200 {
		t.Errorf("truncated to %d runes, want 200", n)
	}
	if !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Errorf("truncation must end in … and stay valid UTF-8: %q", got[len(got)-8:])
	}

	exact := strings.Repeat("a", 200)
	if got := CleanVisitorString(exact); got != exact {
		t.Error("a value of exactly 200 characters must not be truncated")
	}
	// * Whitespace collapsed BEFORE counting: 300 spaces between two words is
	// * one space, not a truncation.
	if got := CleanVisitorString("a" + strings.Repeat(" ", 300) + "b"); got != "a b" {
		t.Errorf("got %q", got)
	}
}

// * No output of the cleaner may contain a character the cleaner exists to
// * remove, whatever the input — checked over every rune in the ranges.
func TestCleanVisitorStringNeverEmitsWhatItStrips(t *testing.T) {
	var b strings.Builder
	for _, rg := range [][2]rune{{0, 0x20}, {0x7f, 0x9f}, {0xad, 0xad}, {0x34f, 0x34f}, {0x115f, 0x1160}, {0x180b, 0x180f}, {0x200b, 0x200f}, {0x202a, 0x202e}, {0x2060, 0x206f}, {0x3164, 0x3164}, {0xfe00, 0xfe0f}, {0xfeff, 0xfeff}, {0xffa0, 0xffa0}, {0xfff9, 0xfffb}, {0xe0000, 0xe01ef}} {
		for r := rg[0]; r <= rg[1]; r++ {
			b.WriteString("x")
			b.WriteRune(r)
		}
	}
	for _, r := range CleanVisitorString(b.String()) {
		if isInvisibleOrControl(r) || (r < 0x20) {
			t.Fatalf("output contains %U", r)
		}
	}
}
