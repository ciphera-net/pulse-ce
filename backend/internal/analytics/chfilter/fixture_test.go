package chfilter

// Comparison-test fixture generation. Shared by compare_test.go's Postgres and ClickHouse
// loaders so both engines are seeded from the IDENTICAL in-memory rows — the only way a
// row-for-row comparison means anything.

import (
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// fixtureEvent is one fixture row, carrying everything database.Event carries PLUS the two
// pipeline-owned facts (Excluded already lives on Event; Convicted does not, because
// cerberus_verdict_id has no Bind — see eventcols.go) that both the Postgres and ClickHouse
// loaders need to reproduce the SAME "never counts" predicate PULSE-236's exactness contract
// requires chfilter's callers to apply around whatever Compile returns.
type fixtureEvent struct {
	ev        *database.Event
	convicted bool
}

// strp/f64p mirror eventcols.go's own s()/f() helpers (unexported there) for building *string /
// *float64 fixture fields.
func strp(v string) *string { return &v }

// fixtureBaseTime anchors every fixture row so results never depend on when the test ran.
var fixtureBaseTime = time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC)

// buildFixture returns the fixture event set for siteID: enough sessions and adversarial values
// to exercise every (dimension, operator) pair chfilter compiles, plus the specific traps the
// exactness contract names — NULL vs empty string, mixed case, literal LIKE metacharacters in a
// value, and non-ASCII case folding (the Turkish dotted/dotless I family, precomposed accents).
//
// Session shape matters as much as the per-row values: PULSE-229's qualifying-session semantics
// (see chfilter.go's Compile doc comment) only differ from a plain row filter when a session's
// rows DISAGREE on the filtered dimension — so several sessions below deliberately mix a
// matching row with a non-matching one, entry page != the row that matches.
func buildFixture(siteID string) []fixtureEvent {
	type rowSpec struct {
		path                                                             string
		country, city, region, browser, os, deviceType, screenRes        *string
		referrer, utmSource, utmMedium, utmCampaign, utmTerm, utmContent *string
		language, timezone, eventName                                    *string
		excluded, convicted                                              bool
	}
	type sessionSpec struct {
		id   string
		rows []rowSpec
	}
	dt := func(s string) *string { return strp(s) }

	sessions := []sessionSpec{
		// S1: a plain, fully-populated session — the "nothing adversarial" control.
		{"s1", []rowSpec{
			{path: "/", country: dt("BE"), city: dt("Brussels"), region: dt("Flanders"), browser: dt("Chrome"), os: dt("macOS"), deviceType: dt("desktop"), screenRes: dt("1920x1080"), referrer: dt("https://google.com"), utmSource: dt("newsletter"), utmMedium: dt("email"), utmCampaign: dt("spring_sale"), utmTerm: dt("shoes"), utmContent: dt("bannerA"), language: dt("en-GB"), timezone: dt("Europe/Brussels"), eventName: dt("pageview")},
			{path: "/pricing", country: dt("BE"), city: dt("Brussels"), region: dt("Flanders"), browser: dt("Chrome"), os: dt("macOS"), deviceType: dt("desktop"), screenRes: dt("1920x1080"), referrer: dt("https://google.com"), utmSource: dt("newsletter"), utmMedium: dt("email"), utmCampaign: dt("spring_sale"), utmTerm: dt("shoes"), utmContent: dt("bannerA"), language: dt("en-GB"), timezone: dt("Europe/Brussels"), eventName: dt("pageview")},
		}},
		// S2: every nullable dimension is NULL — the all-NULL control for is/is_not/contains/not_contains.
		{"s2", []rowSpec{
			{path: "/about", deviceType: dt("mobile"), eventName: dt("pageview")},
			{path: "/about/team", deviceType: dt("mobile"), eventName: dt("pageview")},
		}},
		// S3: empty string vs NULL — must NOT compare equal to each other under "is", and
		// hideUnknown-style COALESCE elsewhere must not leak into chfilter's own comparisons.
		{"s3", []rowSpec{
			{path: "/x", country: dt(""), utmSource: dt(""), utmMedium: nil, deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		// S4: mixed case across rows of the SAME session — "is"/"is_not" are case-SENSITIVE
		// (plain =/!=), "contains"/"not_contains" are case-INSENSITIVE (ILIKE). A filter on
		// browser="chrome" with "is" must therefore qualify a DIFFERENT session than the same
		// value with "contains".
		{"s4", []rowSpec{
			{path: "/a", browser: dt("Chrome"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/b", browser: dt("CHROME"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/c", browser: dt("chrome"), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		// S5: literal LIKE metacharacters in a stored value. Postgres's filterRowClauses never
		// escapes a filter VALUE's own '%'/'_' either, so a value of exactly "%" or "_" used with
		// "contains" is "match everything non-null" in both engines, not "match a literal percent
		// sign" — this session's rows exist to prove chfilter does not silently add escaping that
		// would make it disagree with Postgres.
		{"s5", []rowSpec{
			{path: "/d", browser: dt("100% Edge"), utmCampaign: dt("launch_q4"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/e", browser: dt("Edge Classic"), utmCampaign: dt("launch-q4"), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		// S6: non-ASCII case folding — precomposed accents and the Turkish dotted/dotless I
		// family, the one place ClickHouse's ILIKE and Postgres's (locale-dependent) ILIKE are
		// most likely to disagree. Documented in the coverage table either way.
		{"s6", []rowSpec{
			{path: "/f", city: dt("MÜNCHEN"), language: dt("de-DE"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/g", city: dt("münchen"), language: dt("de-DE"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/h", city: dt("İstanbul"), language: dt("tr-TR"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/i", city: dt("istanbul"), language: dt("tr-TR"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/j", city: dt("ISTANBUL"), language: dt("tr-TR"), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		// S7/S8: qualifying-session shape (PULSE-229) — within ONE session, only ONE row matches
		// a given filter. A plain row-level WHERE and a session-qualifying predicate must
		// disagree here by construction: the row-level set contains only the matching row's id;
		// the session-qualifying set contains every row's id in s7 (and none of s8's, which never
		// matches at all).
		{"s7", []rowSpec{
			{path: "/landing", country: dt("US"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/landing/next", country: dt("BE"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/landing/exit", country: dt("BE"), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		{"s8", []rowSpec{
			{path: "/other", country: dt("FR"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/other/next", country: dt("FR"), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		// S9: multi-value "is"/"is_not"/"contains"/"not_contains" lists.
		{"s9", []rowSpec{
			{path: "/k", language: dt("en-US"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/l", language: dt("en-GB"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/m", language: dt("fr-FR"), deviceType: dt("desktop"), eventName: dt("pageview")},
			{path: "/n", language: dt("de-DE"), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		// S10: the "channel" computed dimension — one row per classifier branch that reads
		// utm_medium, one that falls through to a referrer-based branch, one with neither
		// (-> Unknown), one explicit Direct.
		{"s10", []rowSpec{
			{path: "/o", utmMedium: dt("cpc"), deviceType: dt("desktop"), eventName: dt("pageview")},                          // Paid Search
			{path: "/p", referrer: dt("https://www.google.com/search"), deviceType: dt("desktop"), eventName: dt("pageview")}, // Organic Search
			{path: "/q", referrer: dt("https://chat.openai.com/"), deviceType: dt("desktop"), eventName: dt("pageview")},      // AI (LIKE '%openai.%')
			{path: "/r", referrer: dt("direct"), deviceType: dt("desktop"), eventName: dt("pageview")},                        // Direct
			{path: "/s", deviceType: dt("desktop"), eventName: dt("pageview")},                                                // Unknown (no referrer, no utm_medium)
			{path: "/t", referrer: dt(""), deviceType: dt("desktop"), eventName: dt("pageview")},                              // Unknown (empty, not NULL)
		}},
		// S11: event_name filtering, including a non-pageview custom event.
		{"s11", []rowSpec{
			{path: "/checkout", eventName: dt("pageview"), deviceType: dt("desktop")},
			{path: "/checkout", eventName: dt("purchase"), deviceType: dt("desktop")},
		}},
		// S12: excluded=true and convicted rows — must never appear in ANY engine's result for
		// ANY filter, proving the base predicate (excluded=false AND cerberus_verdict_id IS NULL)
		// the integrator wraps Compile's output in behaves identically either side. Values
		// deliberately COLLIDE with S1's so "the filter matched but the row was excluded/
		// convicted" is actually exercised rather than vacuously true.
		{"s12", []rowSpec{
			{path: "/pricing", country: dt("BE"), browser: dt("Chrome"), deviceType: dt("desktop"), eventName: dt("pageview"), excluded: true},
			{path: "/pricing", country: dt("BE"), browser: dt("Chrome"), deviceType: dt("desktop"), eventName: dt("pageview"), convicted: true},
		}},
		// S13: unicode beyond Latin — a 4-byte UTF-8 emoji and CJK, equality/contains only (no
		// case concept), to prove multi-byte values round-trip and compare identically.
		{"s13", []rowSpec{
			{path: "/u", utmCampaign: dt("🚀 launch"), city: dt("東京"), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
		// S14: a value containing a single quote and backslash — the injection-shaped adversarial
		// case TestValuesNeverConcatenatedIntoSQL covers in isolation; here it must also survive a
		// REAL round trip through both engines' bound-parameter path end to end.
		{"s14", []rowSpec{
			{path: "/v", utmTerm: dt(`O'Brien\special`), deviceType: dt("desktop"), eventName: dt("pageview")},
		}},
	}

	var out []fixtureEvent
	n := 0
	for _, s := range sessions {
		for _, r := range s.rows {
			n++
			e := &database.Event{
				ID:               fmt.Sprintf("00000000-0000-0000-0000-%012d", n),
				SiteID:           siteID,
				SessionID:        s.id,
				VisitorID:        strp(fmt.Sprintf("visitor-%s", s.id)),
				EventName:        derefOr(r.eventName, "pageview"),
				Path:             r.path,
				Excluded:         r.excluded,
				Referrer:         r.referrer,
				Country:          r.country,
				City:             r.city,
				Region:           r.region,
				Language:         r.language,
				Timezone:         r.timezone,
				DeviceType:       derefOr(r.deviceType, "desktop"),
				ScreenResolution: r.screenRes,
				Browser:          r.browser,
				OS:               r.os,
				Timestamp:        fixtureBaseTime.Add(time.Duration(n) * time.Minute),
				CreatedAt:        fixtureBaseTime.Add(time.Duration(n) * time.Minute),
				UTMSource:        r.utmSource,
				UTMMedium:        r.utmMedium,
				UTMCampaign:      r.utmCampaign,
				UTMTerm:          r.utmTerm,
				UTMContent:       r.utmContent,
				Properties:       database.JSONBMap{},
			}
			out = append(out, fixtureEvent{ev: e, convicted: r.convicted})
		}
	}
	return out
}

func derefOr(s *string, def string) string {
	if s == nil {
		return def
	}
	return *s
}
