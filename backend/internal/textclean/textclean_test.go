package textclean

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"/pricing":                              "/pricing",
		"  Direct / None  ":                     "Direct / None",
		"<script>alert(1)</script>":             "scriptalert(1)/script",
		"a\x00b\x07c\x7fd\u0085e":               "abcde",
		"line\nbreak\ttab\r":                    "linebreaktab",
		"zero\u200bwidth\u200djoin\ufeffbom":    "zerowidthjoinbom",
		"bidi\u202eoverride\u2066isolate\u2069": "bidioverrideisolate",
		"soft\u00adhyphen\u034fcgj":             "softhyphencgj",
		"emoji\ufe0f\U000E0100":                 "emoji",
		"para\u2028sep\u2029x":                  "parasepx",
		"Crème brûlée /café":                    "Crème brûlée /café",
		"\u200b\u200b":                          "",
		"bad\xffutf8":                           "bad\ufffdutf8",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
		if !utf8.ValidString(Clean(in)) {
			t.Errorf("Clean(%q) is not valid UTF-8", in)
		}
	}
}

// A cap cuts at a rune boundary: never half a character.
func TestTruncateBytes(t *testing.T) {
	s := "ab" + strings.Repeat("é", 3) // 2 + 6 bytes
	for n, want := range map[int]string{0: "", 1: "a", 2: "ab", 3: "ab", 4: "abé", 5: "abé", 8: s, 100: s} {
		if got := TruncateBytes(s, n); got != want || !utf8.ValidString(got) {
			t.Errorf("TruncateBytes(%q, %d) = %q, want %q", s, n, got, want)
		}
	}
}
