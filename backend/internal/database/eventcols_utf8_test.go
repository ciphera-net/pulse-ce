package database

import (
	"testing"
	"unicode/utf8"
)

// TestEventBindArgsMakesEveryStringValidUTF8 pins validUTF8Arg (PULSE-212): string and *string
// columns are repaired, valid values pass through untouched, other types are left alone.
func TestEventBindArgsMakesEveryStringValidUTF8(t *testing.T) {
	bad := "/\xe5\x87"
	ref := "r\xff"
	ok := "/über"
	e := &Event{Path: bad, Referrer: &ref, City: &ok, EventName: "pageview"}
	for i, a := range EventBindArgs(e, nil, OwnerIngest) {
		switch v := a.(type) {
		case string:
			if !utf8.ValidString(v) {
				t.Errorf("arg %d is invalid UTF-8: %q", i, v)
			}
		case *string:
			if v != nil && !utf8.ValidString(*v) {
				t.Errorf("arg %d is invalid UTF-8: %q", i, *v)
			}
		}
	}
	if got := validUTF8Arg(bad); got != "/�" {
		t.Errorf("validUTF8Arg(%q) = %q, want %q", bad, got, "/�")
	}
	if got := validUTF8Arg(&ok).(*string); got != &ok {
		t.Error("a valid *string must be passed through without a copy")
	}
	if ref != "r\xff" {
		t.Error("validUTF8Arg must not modify the caller's string through the pointer")
	}
	if got := validUTF8Arg(42); got != 42 {
		t.Errorf("validUTF8Arg(42) = %v, want it untouched", got)
	}
}
