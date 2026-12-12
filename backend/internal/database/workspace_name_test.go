package database

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// PULSE-92 (§5): the calm name generator moved over from ciphera-id, with its
// tests. Pure functions — no DB, no context.

// slugFormat mirrors the ^[a-z0-9-]{3,30}$ shape §3's create/rename routes
// validate a hand-typed slug against (ID's regex, per the build spec).
var slugFormat = regexp.MustCompile(`^[a-z0-9-]+$`)

func TestGeneratedTeamSlugsAreDistinctAndValid(t *testing.T) {
	// The name pool is 32x32 = 1024, small enough that bare slugs would
	// collide almost at once. The random suffix is what makes them usable as
	// a globally unique key; this asserts it is actually doing that.
	seen := map[string]bool{}
	for i := 0; i < 400; i++ {
		name, _, err := PickCalmTeamName(nil)
		if err != nil {
			t.Fatalf("name: %v", err)
		}
		slug, err := GenerateCalmTeamSlug(name)
		if err != nil {
			t.Fatalf("slug: %v", err)
		}
		if !slugFormat.MatchString(slug) {
			t.Fatalf("slug %q (from %q) does not match %v", slug, name, slugFormat)
		}
		if len(slug) < 3 || len(slug) > 30 {
			t.Fatalf("slug %q is %d chars, outside 3..30", slug, len(slug))
		}
		seen[slug] = true
	}
	if len(seen) < 395 {
		t.Errorf("only %d distinct slugs in 400 draws — the suffix is not adding the entropy the "+
			"unique constraint depends on", len(seen))
	}
}

func TestSlugifyTeamNameMatchesTheFrontendRule(t *testing.T) {
	// The same typed name must slugify identically whether a person creates a
	// team by hand or the server makes one. That equivalence is a contract;
	// the name vocabulary is not.
	for _, tc := range []struct{ in, want string }{
		{"Quiet Forge", "quiet-forge"},
		{"Acme Corp.", "acme-corp"},
		{"  Múller  &  Sons ", "m-ller-sons"},
		{"---", "team"},
		{"", "team"},
	} {
		if got := SlugifyTeamName(tc.in); got != tc.want {
			t.Errorf("SlugifyTeamName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// 14-11-2026: a generated name never repeats while one is free
// (an internal note). Pure: the taken set
// is built here; CreateDefaultOrganizationWithOwner's DB test covers the read
// and the lock.

func TestCalmTeamNamesAreDistinctAndFitTheNameRule(t *testing.T) {
	names := calmTeamNames()
	if len(names) != 1024 {
		t.Fatalf("%d generated names, want 32 x 32 = 1024", len(names))
	}
	seen := map[string]bool{}
	for _, n := range names {
		// The create route's rule (2 to 50 characters after sanitizing, no CR, LF or NUL): the default team skips
		// that route's validation, so every generated name must already meet it.
		if l := utf8.RuneCountInString(n); l < 2 || l > 50 {
			t.Errorf("%q is %d characters, outside 2..50", n, l)
		}
		if strings.ContainsAny(n, "\r\n\x00") {
			t.Errorf("%q holds a character the name sanitizer removes", n)
		}
		key := strings.ToLower(n)
		if seen[key] {
			t.Errorf("%q appears twice (case-insensitively)", n)
		}
		seen[key] = true
	}
}

// takenAllBut returns a taken set holding every generated name except keep, lowercased as the DB read returns them.
func takenAllBut(keep ...string) map[string]struct{} {
	skip := map[string]bool{}
	for _, k := range keep {
		skip[k] = true
	}
	taken := map[string]struct{}{}
	for _, n := range calmTeamNames() {
		if !skip[n] {
			taken[strings.ToLower(n)] = struct{}{}
		}
	}
	return taken
}

func TestPickCalmTeamNameDrawsOnlyFreeNames(t *testing.T) {
	a, b := "Quiet Workshop", "Kindly Printworks" // the first and the last name in the pool
	taken := takenAllBut(a, b)
	got := map[string]int{}
	for i := 0; i < 200; i++ {
		name, repeat, err := PickCalmTeamName(taken)
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		if repeat {
			t.Fatalf("repeat = true with two names free")
		}
		if name != a && name != b {
			t.Fatalf("drew %q, which another team holds; only %q and %q are free", name, a, b)
		}
		got[name]++
	}
	// Uniform among the free names: in 200 draws each of the two appears (the chance one never does is 2^-199).
	if got[a] == 0 || got[b] == 0 {
		t.Errorf("draws = %v, want both free names drawn", got)
	}
}

func TestPickCalmTeamNameRepeatsOnlyWhenEveryNameIsTaken(t *testing.T) {
	name, repeat, err := PickCalmTeamName(takenAllBut())
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if !repeat {
		t.Errorf("repeat = false with every name taken, want true")
	}
	if !slices.Contains(calmTeamNames(), name) {
		t.Errorf("drew %q, which is not a generated name", name)
	}

	if _, repeat, _ := PickCalmTeamName(takenAllBut("Northern Bindery")); repeat {
		t.Errorf("repeat = true with one name free, want false")
	}
}
