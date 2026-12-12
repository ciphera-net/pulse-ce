package database

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestEventVisitorIDIsNeverSerialised pins the invariant the Visitors surface was built
// AROUND rather than through.
//
// The surface exposes a visitor key — deliberately, to an authenticated site member on
// their own dashboard, gated on a per-site toggle. It does that through DEDICATED wire
// types (VisitorListRow, VisitorProfile). The Event struct is a different thing: it is
// what exports, the admin surface and every other read serialise, and its VisitorID must
// stay `json:"-"` forever. The comment on that field says so; this makes the compiler and
// the test suite say so too.
func TestEventVisitorIDIsNeverSerialised(t *testing.T) {
	field, ok := reflect.TypeOf(Event{}).FieldByName("VisitorID")
	if !ok {
		t.Fatal("Event has no VisitorID field — if it was renamed, this pin must follow it")
	}
	if got := field.Tag.Get("json"); got != "-" {
		t.Fatalf(`Event.VisitorID json tag = %q, want "-". `+
			`Serialising it would put a visitor identity into exports, /internal/admin and every `+
			`other Event-shaped response at once — the Visitors surface uses dedicated wire types `+
			`precisely so this one never has to change.`, got)
	}

	// Belt and braces: the tag could be right and a MarshalJSON override could still emit it.
	id := "deadbeefdeadbeefdeadbeefdeadbeef"
	blob, err := json.Marshal(Event{VisitorID: &id, SessionID: "s", Timestamp: time.Now()})
	if err != nil {
		t.Fatalf("marshal Event: %v", err)
	}
	if strings.Contains(string(blob), id) {
		t.Errorf("a marshalled Event contains the visitor id:\n%s", blob)
	}
}

// TestVisitorRangeFloorTakesTheLaterOfEpochAndRetention pins the max() in §5's floor.
//
// The retention arm is dormant in production today (every site reaches back past the
// epoch), which is exactly why it needs a test: nothing else would notice if it were
// wrong until the first site whose retention outgrew the epoch got a fabricated-looking
// journey across a purged month.
func TestVisitorRangeFloorTakesTheLaterOfEpochAndRetention(t *testing.T) {
	now := time.Date(2027, 6, 15, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		retention int
		want      time.Time
	}{
		{"keep forever (0) uses the epoch", 0, VisitorIdentityEpoch},
		{"36 months reaches past the epoch, so the epoch wins", 36, VisitorIdentityEpoch},
		{"6 months is later than the epoch and wins", 6, now.AddDate(0, -6, 0)},
		{"1 month wins by a mile", 1, now.AddDate(0, -1, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := VisitorRangeFloor(&Site{DataRetentionMonths: tc.retention}, now)
			if !got.Equal(tc.want) {
				t.Errorf("floor = %s, want %s", got, tc.want)
			}
			if got.Before(VisitorIdentityEpoch) {
				t.Errorf("floor %s is before the identity epoch — pre-epoch rows have no visitor_id "+
					"and would be labelled with a month they do not have", got)
			}
		})
	}

	if got := VisitorRangeFloor(nil, now); !got.Equal(VisitorIdentityEpoch) {
		t.Errorf("nil site floor = %s, want the epoch", got)
	}
}

// TestDecodePropertiesSurvivesEveryJSONShape pins D6's decoder against the payload a
// customer's own site can author. JSONBMap (map[string]string) would fail Scan on any of
// the non-string cases here, and a failing Scan takes the whole trail down rather than
// one chip.
func TestDecodePropertiesSurvivesEveryJSONShape(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want map[string]string
	}{
		{"strings", `{"plan":"pro"}`, map[string]string{"plan": "pro"}},
		{"number", `{"seats":4}`, map[string]string{"seats": "4"}},
		{"bool", `{"trial":true}`, map[string]string{"trial": "true"}},
		{"null", `{"ref":null}`, map[string]string{"ref": "null"}},
		{"nested object", `{"m":{"a":1}}`, map[string]string{"m": `{"a":1}`}},
		{"array", `{"tags":["a","b"]}`, map[string]string{"tags": `["a","b"]`}},
		{"empty object is nothing to say", `{}`, nil},
		{"malformed yields nothing, not an error", `not json`, nil},
		{"empty input", ``, nil},
		{"a quoted value keeps its quotes off", `{"q":"he said \"hi\""}`, map[string]string{"q": `he said "hi"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeProperties([]byte(tc.raw))
			if len(got) != len(tc.want) {
				t.Fatalf("got %d keys %v, want %d %v", len(got), got, len(tc.want), tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("[%q] = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

// TestVisitorSortAllowlistIsClosed pins that the ORDER BY can only ever be built from
// values this map owns. The map's keys are what a caller may send; its values are the
// only strings that reach the query text.
func TestVisitorSortAllowlistIsClosed(t *testing.T) {
	want := map[string]string{
		"last_seen": "last_seen", "first_seen": "first_seen",
		"pageviews": "pageviews", "visits": "visits", "events": "events",
	}
	if len(VisitorSortColumns) != len(want) {
		t.Fatalf("VisitorSortColumns has %d entries, want %d", len(VisitorSortColumns), len(want))
	}
	for k, v := range want {
		got, ok := VisitorSortColumns[k]
		if !ok {
			t.Errorf("missing sort key %q", k)
			continue
		}
		if got != v {
			t.Errorf("sort %q maps to %q, want %q", k, got, v)
		}
	}
	// Every mapped value must be a bare identifier. If one ever grows a space, a comma or
	// a quote it has stopped being a column name and started being SQL.
	for k, v := range VisitorSortColumns {
		if strings.ContainsAny(v, " \t\n;'\"(),") {
			t.Errorf("sort %q maps to %q, which is not a bare column identifier", k, v)
		}
	}
}

// TestVisitorQueriesCarryTheConvictionFilter is a narrower, louder sibling of
// TestEveryEventReadCarriesTheConvictionFilter, aimed at this file specifically.
//
// The package-wide guard scans backtick literals; these queries are built by concatenating
// consts, so this states the property about the ASSEMBLED text a caller actually sends.
func TestVisitorQueriesCarryTheConvictionFilter(t *testing.T) {
	assembled := map[string]string{
		"visitorScopeCTEs()":       visitorScopeCTEs(),
		"visitorAttributesQuery()": visitorAttributesQuery(),
	}
	for name, sql := range assembled {
		if !strings.Contains(sql, "cerberus_verdict_id IS NULL") {
			t.Errorf("%s reads events without the conviction filter — a site owner would see the bots Cerberus convicted", name)
		}
		if !strings.Contains(sql, "excluded = false") {
			t.Errorf("%s reads events without the excluded filter", name)
		}
	}
	// The dedup key must be the SESSION-level form. The row-level COALESCE is a different
	// definition of "one visitor" and would disagree with the dashboard headline.
	if !strings.Contains(visitorScopeCTEs(), "COALESCE(MIN(visitor_id), session_id)") {
		t.Error("visitorScopeCTEs() no longer uses the estate's session-level dedup key")
	}
}

// TestProfileDayEndInstantIsTheNextMidnightInTheSITEsZone pins month_resets_at's value since
// profiles cover one day: the next midnight after the last visit, in the SITE's zone.
//
// The property asserted is DST-proof by construction: the instant, rendered back in the site's
// own zone, is exactly midnight of the day after the last visit's site-local day. Absolute UTC
// values are pinned beside it, so the test cannot pass by restating its own arithmetic, and the
// two DST days prove the end is computed on the civil date, never as +24h.
func TestProfileDayEndInstantIsTheNextMidnightInTheSITEsZone(t *testing.T) {
	cases := []struct {
		name     string
		lastSeen time.Time
		tz       string
		want     time.Time // the instant, pinned in UTC
	}{
		// 26 October 2026 07:19 in Brussels (CET, UTC+1) ends at 27 October 00:00 CET.
		{"an ordinary day", time.Date(2026, 10, 26, 6, 19, 0, 0, time.UTC), "Europe/Brussels", time.Date(2026, 10, 26, 23, 0, 0, 0, time.UTC)},
		// 25 October 2026 is a 25-hour day in Brussels: 00:00 CEST (UTC+2) to 00:00 CET (UTC+1).
		// +24h from its start would land at 23:00, an hour early.
		{"a 25-hour day", time.Date(2026, 10, 25, 21, 30, 0, 0, time.UTC), "Europe/Brussels", time.Date(2026, 10, 25, 23, 0, 0, 0, time.UTC)},
		// 29 March 2026 is a 23-hour day in Brussels: it ends at 00:00 CEST (UTC+2).
		{"a 23-hour day", time.Date(2026, 3, 29, 20, 0, 0, 0, time.UTC), "Europe/Brussels", time.Date(2026, 3, 29, 22, 0, 0, 0, time.UTC)},
		// A visit exactly at local midnight belongs to the day it opens, which ends a day later.
		{"a visit at local midnight", time.Date(2026, 10, 26, 23, 0, 0, 0, time.UTC), "Europe/Brussels", time.Date(2026, 10, 27, 23, 0, 0, 0, time.UTC)},
		// Auckland is ahead of UTC: 10:30 UTC on 26 October is 23:30 on 26 October there (NZDT, UTC+13).
		{"a site ahead of UTC", time.Date(2026, 10, 26, 10, 30, 0, 0, time.UTC), "Pacific/Auckland", time.Date(2026, 10, 26, 11, 0, 0, 0, time.UTC)},
		// Los Angeles is behind: 05:00 UTC on 27 October is 22:00 on 26 October there (PDT, UTC-7).
		{"a site behind UTC", time.Date(2026, 10, 27, 5, 0, 0, 0, time.UTC), "America/Los_Angeles", time.Date(2026, 10, 27, 7, 0, 0, 0, time.UTC)},
		{"the last day of the year", time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC), "UTC", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		got := ProfileDayEndInstant(tc.lastSeen, tc.tz)
		if !got.Equal(tc.want) {
			t.Errorf("%s: ProfileDayEndInstant(%s, %q) = %s, want %s", tc.name, tc.lastSeen.UTC(), tc.tz, got.UTC(), tc.want)
		}
		loc, err := time.LoadLocation(tc.tz)
		if err != nil {
			t.Fatalf("LoadLocation(%q): %v — the runtime image installs tzdata; a bare "+
				"scratch image would fail here and the fallback would silently be UTC", tc.tz, err)
		}
		if local := got.In(loc).Format("15:04:05"); local != "00:00:00" {
			t.Errorf("%s: the end in %s is %s, want midnight", tc.name, tc.tz, local)
		}
	}

	// 🔑 THE WHOLE POINT: the same last visit ends at a different INSTANT in a different zone.
	// If this ever passes with the two equal, the value has stopped being site-scoped and the
	// reader-zone bug is back in a new place.
	seen := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	if ProfileDayEndInstant(seen, "Europe/Brussels").Equal(ProfileDayEndInstant(seen, "Pacific/Auckland")) {
		t.Error("one last visit ends at the same instant in Brussels and Auckland: the end is no longer computed in the site's zone")
	}
}

// TestProfileDayEndInstantFallsBackToUTCNeverToTheReader pins the failure behaviour.
//
// An unloadable zone falls back to UTC — the value sites.timezone itself defaults to, and
// the substitution the rest of the read path makes. What it must NEVER fall back to is
// the machine's local zone, because on a client that is the reader's, which is the defect.
func TestProfileDayEndInstantFallsBackToUTCNeverToTheReader(t *testing.T) {
	got := ProfileDayEndInstant(time.Date(2026, 10, 26, 23, 30, 0, 0, time.UTC), "Not/AZone")
	if want := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("unloadable zone gave %s, want the UTC answer %s", got.UTC(), want)
	}
}
