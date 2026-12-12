package database

import "testing"

// 🔴 SafeTimezoneLiteral IS THE GUARD IN FRONT OF A SQL LITERAL, so this test's job is to watch it
// REJECT things. A guard exercised only on valid input proves nothing: it would pass just as well
// if the function were `return true`.
//
// The value it protects reaches GetTimeSeriesStats from `sites.timezone`, a column a site owner
// sets through PUT /api/v1/sites/:id, and is written into the query with fmt.Sprintf at nine sites.
func TestSafeTimezoneLiteralRejectsAnythingThatCouldEndTheLiteral(t *testing.T) {
	for _, tz := range []string{
		"",                   // empty
		"UTC'",               // a bare closing quote
		"UTC''",              //
		"UTC' OR '1'='1",     // the shape of a predicate escape
		"UTC'; SELECT 1; --", // statement break
		"UTC\"",              // double quote
		"UTC;",               // semicolon alone
		"UTC--",              // comment introducer
		"UTC/*x*/",           // block comment
		"Europe/Brussels ",   // trailing space
		" Europe/Brussels",   // leading space
		"Europe/Brus sels",   // interior space
		"Europe/Brussels\n",  // newline
		"Europe/Brussels\t",  // tab
		"Europe\\Brussels",   // backslash
		"Europe/Brussels%",   // format verb bait
		"$(whoami)",          //
		"a/b/c/d",            // too many segments
		"Not/A/Zone",         // well-shaped, not a real zone
		"Mars/Olympus_Mons",  // ditto
	} {
		t.Run(tz, func(t *testing.T) {
			if SafeTimezoneLiteral(tz) {
				t.Fatalf("accepted %q — this value is interpolated into SQL as a literal", tz)
			}
		})
	}
	// A 65-character name is over the cap even if every character is legal.
	long := "Europe/" + string(make([]byte, 0))
	for len(long) < 65 {
		long += "a"
	}
	if SafeTimezoneLiteral(long) {
		t.Fatalf("accepted a %d-character zone name", len(long))
	}
}

// And the zones real sites actually use must pass, or the guard is a denial of service on the
// product. These are the eleven stored in production on 17-09-2026 plus the awkward real shapes.
func TestSafeTimezoneLiteralAcceptsRealZones(t *testing.T) {
	for _, tz := range []string{
		"UTC", "Europe/Brussels", "Europe/Amsterdam", "Europe/Berlin", "Africa/Cairo",
		"Asia/Karachi", "Asia/Ho_Chi_Minh", "America/Los_Angeles", "America/New_York",
		"America/Argentina/Rio_Gallegos", // three segments, the deepest real shape
		"America/Port-au-Prince",         // hyphens
		"Etc/GMT+3",                      // a plus sign
		"Asia/Saigon",                    // 🔑 Go resolves this; Postgres here does NOT.
	} {
		t.Run(tz, func(t *testing.T) {
			if !SafeTimezoneLiteral(tz) {
				t.Fatalf("rejected %q, which is a real zone a site may legitimately use", tz)
			}
		})
	}
}

// 🔑 THE ONE THAT NAMES THE TWO-LAYER DESIGN. `Asia/Saigon` is SAFE to interpolate — it cannot end
// a literal — and is still not usable, because this Postgres cannot resolve it. That is why
// SafeTimezoneLiteral is not the write-path check: PostgresKnowsTimezone is, and it asks the server
// that actually does the bucketing.
func TestSafeIsNotTheSameAsResolvable(t *testing.T) {
	if !SafeTimezoneLiteral("Asia/Saigon") {
		t.Fatal("Asia/Saigon is structurally safe to interpolate; the sink guard must not be the resolvability check")
	}
}
