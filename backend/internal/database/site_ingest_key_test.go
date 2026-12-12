package database

import (
	"strings"
	"testing"
)

// * IsSiteKey holds a string to the shape migration 289's CHECK holds every stored key to: exactly 16 characters of
// * 0-9a-f. The CHECK itself is proven against Postgres in site_key_db_test.go.
// *
// * MUTATION CHECK: accept upper case (the column never holds it) or any length and rows go red.
func TestIsSiteKey(t *testing.T) {
	for s, want := range map[string]bool{
		"0123456789abcdef":         true,
		"ffffffffffffffff":         true,
		"0000000000000000":         true,
		"0123456789ABCDEF":         false,
		"0123456789abcde":          false,
		"0123456789abcdef0":        false,
		"0123456789abcdeg":         false,
		"0123456789abcde ":         false,
		"0123456789abcdé":          false,
		"":                         false,
		"example.com":              false,
		strings.Repeat("a", 1<<12): false,
	} {
		if got := IsSiteKey(s); got != want {
			t.Errorf("IsSiteKey(%q) = %v, want %v", s, got, want)
		}
	}
}
