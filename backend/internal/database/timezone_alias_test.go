package database

import "testing"

// The four aliases that were MEASURED as unresolvable by production Postgres on
// 21-09-2026, plus the shapes that must survive untouched.
//
// 🔴 `Asia/Calcutta` is the one that matters most: Chrome 145 returns it even when the
// operating system zone is set to the canonical `Asia/Kolkata`, so there is no
// browser-side workaround and every Chrome user in India hit a 400 at site creation.
func TestCanonicalizeTimezone_MapsMeasuredAliases(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Asia/Calcutta", "Asia/Kolkata"},                          // India — the reported defect
		{"Asia/Saigon", "Asia/Ho_Chi_Minh"},                        // Vietnam, the zone one site was stored with
		{"Europe/Kiev", "Europe/Kyiv"},                             // Ukraine
		{"Asia/Rangoon", "Asia/Yangon"},                            // Myanmar
		{"America/Buenos_Aires", "America/Argentina/Buenos_Aires"}, // three-segment target
		{"Asia/Katmandu", "Asia/Kathmandu"},
	} {
		if got := CanonicalizeTimezone(tc.in); got != tc.want {
			t.Errorf("CanonicalizeTimezone(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// 🔴 THE CONTROL, AND THE ASSERTION THAT MATTERS MOST. A normalisation bug that returned
// something for everything — or that quietly accepted unknown input — would satisfy every
// test above and look like success. These must pass through UNCHANGED, so that the
// server-resolvability check downstream still gets a chance to reject them.
func TestCanonicalizeTimezone_LeavesEverythingElseAlone(t *testing.T) {
	for _, in := range []string{
		"Asia/Kolkata",      // already canonical — must not be re-mapped
		"Europe/Brussels",   // canonical, never an alias
		"Not/AZone",         // structurally plausible, entirely fictional
		"",                  // empty: the caller's sentinel, not ours to invent a value for
		"'; DROP TABLE x--", // shape the sink-side guard exists for
	} {
		if got := CanonicalizeTimezone(in); got != in {
			t.Errorf("CanonicalizeTimezone(%q) = %q, want it unchanged", in, got)
		}
	}
}

// Canonicalising twice must equal canonicalising once. The update path relies on this:
// it normalises at the early gate and CanonicalTimezone normalises again downstream.
func TestCanonicalizeTimezone_IsIdempotent(t *testing.T) {
	for alias := range timezoneAliases {
		once := CanonicalizeTimezone(alias)
		if twice := CanonicalizeTimezone(once); twice != once {
			t.Errorf("not idempotent for %q: once=%q twice=%q", alias, once, twice)
		}
	}
}

// 🔑 THE SAFETY PROPERTY OF THE GENERATED TABLE: no target may itself be an alias, or a
// single pass would leave a value that is still not canonical. Checked over the whole
// table rather than a sample, because the table is generated and nobody reads 252 rows.
func TestTimezoneAliases_NoTargetIsItselfAnAlias(t *testing.T) {
	if len(timezoneAliases) == 0 {
		t.Fatal("alias table is empty — generation failed")
	}
	for alias, target := range timezoneAliases {
		if _, chained := timezoneAliases[target]; chained {
			t.Errorf("%q -> %q, but %q is itself an alias (chain)", alias, target, target)
		}
		if alias == target {
			t.Errorf("%q maps to itself", alias)
		}
	}
}

// Every canonical target must satisfy the sink-side guard, since the whole point is that
// the normalised value is the one written to the column and later interpolated into SQL.
func TestTimezoneAliases_EveryTargetIsASafeLiteral(t *testing.T) {
	for alias, target := range timezoneAliases {
		if !SafeTimezoneLiteral(target) {
			t.Errorf("target %q (from %q) fails SafeTimezoneLiteral", target, alias)
		}
	}
}

// 🔴 `UTC` IS AN ALIAS IN THE IANA TABLE (it links to `Etc/UTC`) AND IS ALSO
// `defaultSiteTimezone`. This pins the reason CanonicalTimezone asks Postgres BEFORE
// consulting the table: the pure function does map it, and applying that unconditionally
// would restamp every new site `Etc/UTC` — a silent, product-wide change to fix a problem
// those rows never had. The control test above caught this during the original build,
// which is the only reason this note exists.
func TestCanonicalizeTimezone_UTCIsAnAliasWhichIsWhyOrderMatters(t *testing.T) {
	if got := CanonicalizeTimezone("UTC"); got != "Etc/UTC" {
		t.Fatalf("expected the IANA table to link UTC -> Etc/UTC, got %q", got)
	}
}
