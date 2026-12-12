package database

import (
	"context"
	"regexp"
	"time"
)

// Site timezones are used in TWO places that disagree about what a timezone is, and a value both
// of them must accept is narrower than either alone.
//
// 🔴 WHY THIS FILE EXISTS (17-09-2026). `sites.timezone` had no validation on any write path — the
// only constraint in the database is `timezone <> ''`. Two separate faults followed from that:
//
//  1. A value Go accepts and Postgres does not. One site was stored as `Asia/Saigon`, which
//     `time.LoadLocation` resolves (it is a link in Go's embedded tzdata) and this Postgres does
//     NOT have in `pg_timezone_names`. Thirty-eight app queries bucket by `AT TIME ZONE <site tz>`
//     — visitor-identity months, the time series, uptime — so the first event that site receives
//     turns a stored string into a query error. It has no traffic yet, which is the only reason
//     nobody has seen it.
//
//  2. 🔴 THE SAME UNVALIDATED STRING IS INTERPOLATED INTO SQL. `GetTimeSeriesStats` builds its
//     query with `fmt.Sprintf` and writes the timezone into it as a literal at nine sites, with no
//     quoting helper anywhere in the package. The value reaches there from `PUT /api/v1/sites/:id`,
//     which stores whatever it is given. That is owner-authenticated, and scoped to the owner's own
//     site, but it is a string from a request body reaching a query as syntax.
//
// The fix is deliberately two independent layers, because either alone leaves a hole: validating
// writes does nothing about the rows already stored, and sanitising the sink does nothing about a
// site whose dashboard errors on every read.

// timezoneShape is the character set an IANA zone name can use: letters, digits, and the four
// punctuation marks that appear in real names (`America/Argentina/Rio_Gallegos`, `Etc/GMT+3`,
// `America/Port-au-Prince`). It admits no quote, no semicolon, no whitespace and no parenthesis, so
// a value that passes cannot terminate a SQL literal.
//
// ⚠️ It is a NECESSARY condition, never a sufficient one. It is the cheap structural gate in front
// of the two real registries below; it is not a substitute for either.
var timezoneShape = regexp.MustCompile(`^[A-Za-z0-9_+\-]+(/[A-Za-z0-9_+\-]+){0,2}$`)

// SafeTimezoneLiteral reports whether tz may be written into SQL as a literal.
//
// 🔑 IT IS THE SINK-SIDE GUARD AND IT MUST STAY EVEN AFTER EVERY WRITE PATH VALIDATES. There are
// already rows in production that predate write validation, a future migration or console edit can
// set the column directly, and the caller that interpolates is several packages away from the
// caller that stores. A guard at the point of interpolation is the one that cannot be bypassed by
// a new write path somebody adds later.
func SafeTimezoneLiteral(tz string) bool {
	if tz == "" || len(tz) > 64 || !timezoneShape.MatchString(tz) {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

// CanonicalizeTimezone maps a legacy IANA link name to the canonical zone it points at,
// and returns anything else unchanged.
//
// 🔑 IT IS PURE AND TAKES NO CONTEXT, so the mapping can be tested without a database —
// which matters, because the table it reads is generated and the interesting assertions are
// about the table, not about SQL.
func CanonicalizeTimezone(tz string) string {
	if canonical, ok := timezoneAliases[tz]; ok {
		return canonical
	}
	return tz
}

// CanonicalTimezone normalises tz to its canonical IANA name and reports whether THIS
// server's Postgres can resolve the result. The returned string is the value to STORE.
//
// 🔴 IT REPLACED A BOOLEAN-RETURNING VALIDATOR ON PURPOSE (21-09-2026). The previous
// signature was `PostgresKnowsTimezone(ctx, tz) (bool, error)`, and a caller that asked
// "is this acceptable?" then stored its OWN input — which is exactly how an unresolvable
// link name reached the column in the first place. Returning the canonical string makes
// the compiler force every call site to store what the server resolved, so the class of
// bug cannot come back by somebody adding a fourth write path.
//
// ⚠️ Normalise FIRST, validate SECOND. The reverse order is the bug this fixes: the check
// was correct and only its position was wrong, so do not be tempted to loosen it. A zone
// this returns false for is genuinely unusable by the bucketing queries.
func (c *Client) CanonicalTimezone(ctx context.Context, tz string) (string, bool, error) {
	// 🔴 NEVER REWRITE A VALUE THAT ALREADY WORKS. The alias table is the IANA `backward`
	// file, and that file contains links whose alias side this server resolves perfectly
	// well — `UTC` links to `Etc/UTC`, and `UTC` is `defaultSiteTimezone`. Normalising
	// unconditionally would therefore silently restamp every new site's default, change
	// what customers see, and break any comparison against the literal "UTC", to fix a
	// problem those rows never had. Ask the server first; only reach for the table when
	// the answer is no.
	if ok, err := c.postgresKnowsTimezone(ctx, tz); err != nil {
		return "", false, err
	} else if ok {
		return tz, true, nil
	}

	canonical := CanonicalizeTimezone(tz)
	if canonical == tz {
		// Not an alias, and the server does not know it: genuinely unusable.
		return "", false, nil
	}
	ok, err := c.postgresKnowsTimezone(ctx, canonical)
	if err != nil {
		return "", false, err
	}
	return canonical, ok, nil
}

// timezoneListTimeout is the budget for reading pg_timezone_names, which is not a single-row lookup.
//
// 🔴 IT WAS FastQueryTimeout UNTIL 12-12-2026, AND THAT REFUSED A NEW SERVER'S FIRST SITE. The view loads EVERY zone
// file Postgres has (599 on the Community Edition's Postgres) to answer for one name. On a fresh Community Edition
// server with 1 CPU and 2 GB, the first site saved after the account step ran past 3 s while those files were still
// cold: the save answered 500 and the new admin landed on an empty "Add a site". Measured there afterwards: 0.8-1.2 s
// with the page cache dropped on the idle server, 1.8 s during a restart of the stack, about 40 ms warm.
//
// ⚠️ Keep the view, not a cheaper one-zone probe such as `now() AT TIME ZONE $1`: that probe also accepts the time
// zone abbreviations and POSIX names Postgres knows. On a Postgres without the legacy zone files (Debian trixie's;
// production's lacked `CET` on 21-09-2026, timezone_aliases.go), 16 of Go's 598 zone names pass it and not the view,
// `CET` among them, which the bucketing queries then read as a fixed offset with no summer time, where the view sends
// `CET` on to `Europe/Brussels`. Measured 12-12-2026 on postgres:16-trixie, and on the Community Edition's
// postgres:16-alpine, where all 598 agree.
const timezoneListTimeout = SlowQueryTimeout

// postgresKnowsTimezone reports whether THIS server can resolve the zone.
//
// 🔑 GO'S TZDATA AND POSTGRES'S ARE DIFFERENT SETS, which is the whole point. Go carries the full
// IANA database including link names; Postgres ships its own list and this one does not contain
// `Asia/Saigon` (the canonical `Asia/Ho_Chi_Minh` is there). A value that only Go accepts is stored
// happily and then fails at read time, in SQL, for every site-local bucket.
//
// It is a query rather than a baked-in list on purpose: the answer belongs to the server actually
// running the bucketing, and a hardcoded copy would drift with the next Postgres upgrade.
//
// 🔑 UNEXPORTED SINCE 21-09-2026 so that CanonicalTimezone is the only way in. It is still
// the real check; it simply must not be reachable without the normalisation in front of it.
func (c *Client) postgresKnowsTimezone(ctx context.Context, tz string) (bool, error) {
	if !SafeTimezoneLiteral(tz) {
		return false, nil
	}
	ctx, cancel := withTimeout(ctx, timezoneListTimeout)
	defer cancel()
	var ok bool
	// * Parameterised, not interpolated — this function exists because of an interpolation.
	if err := c.getDB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name = $1)`, tz).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}
