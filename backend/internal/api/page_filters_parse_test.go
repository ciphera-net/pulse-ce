package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The event filter's wire (design: an internal note,
// section 4) and the two parsers (section 5): ParsePageFilters reads both kinds; ParseFilters, which every
// reader that does not honour event conditions calls, refuses a request that carries one, so no reader can
// answer with a condition left out.

func TestPageFilterStringReadsTheEventKinds(t *testing.T) {
	cases := []struct {
		raw  string
		want database.PageFilters
	}{
		{"v2:event|is|signup", database.PageFilters{
			Dimensions: []database.DimensionFilter{},
			Events:     []database.EventCondition{{Match: "is", Events: []string{"signup"}}},
		}},
		{"v2:event|is_not|Signup;PURCHASE", database.PageFilters{
			Dimensions: []database.DimensionFilter{},
			Events:     []database.EventCondition{{Negate: true, Match: "is", Events: []string{"signup", "purchase"}}},
		}},
		{"v2:event|contains|sign", database.PageFilters{
			Dimensions: []database.DimensionFilter{},
			Events:     []database.EventCondition{{Match: "contains", Events: []string{"sign"}}},
		}},
		{"v2:event_property:signup:plan|is|pro;team", database.PageFilters{
			Dimensions: []database.DimensionFilter{},
			Events:     []database.EventCondition{{Match: "is", Event: "signup", Key: "plan", Values: []string{"pro", "team"}}},
		}},
		{"v2:event_property:outbound_link:url|not_contains|github.com", database.PageFilters{
			Dimensions: []database.DimensionFilter{},
			Events:     []database.EventCondition{{Negate: true, Match: "contains", Event: "outbound_link", Key: "url", Values: []string{"github.com"}}},
		}},
		// A key is everything after the event's colon (a colon inside it needs nothing) and is unescaped like
		// a value; the values keep their own escaping.
		{"v2:event_property:Signup:a:b%2Cc%7Cd%3Be%25f|is|x%2Cy", database.PageFilters{
			Dimensions: []database.DimensionFilter{},
			Events:     []database.EventCondition{{Match: "is", Event: "signup", Key: "a:b,c|d;e%f", Values: []string{"x,y"}}},
		}},
		// Beside dimension filters, in any order; two conditions are the cap.
		{"v2:country|is|NO,event|is|signup,event_property:signup:plan|is|pro", database.PageFilters{
			Dimensions: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"NO"}}},
			Events: []database.EventCondition{
				{Match: "is", Events: []string{"signup"}},
				{Match: "is", Event: "signup", Key: "plan", Values: []string{"pro"}},
			},
		}},
		// A string with no event condition parses as it always did.
		{"v2:browser|is|Chrome;Firefox", database.PageFilters{
			Dimensions: []database.DimensionFilter{{Dimension: "browser", Operator: "is", Values: []string{"Chrome", "Firefox"}}},
		}},
	}
	for _, tc := range cases {
		got, msg := parsePageFilterString(tc.raw)
		if msg != "" {
			t.Errorf("%q: refused with %q", tc.raw, msg)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q:\n got %#v\nwant %#v", tc.raw, got, tc.want)
		}
	}
}

func TestPageFilterStringRefusals(t *testing.T) {
	cases := []struct{ raw, want string }{
		// A legacy string never carries the kinds: they are unknown dimensions there, as before they existed.
		{"event|is|signup", "Unknown filter dimension: event"},
		{"event_property:signup:plan|is|pro", "Unknown filter dimension: event_property:signup:plan"},
		{"v2:event|is|pageview", "pageview cannot be used as an event filter"},
		{"v2:event|is|signup;PageView", "pageview cannot be used as an event filter"},
		{"v2:event_property:pageview:path|is|/", "pageview cannot be used as an event filter"},
		{"v2:event|is|sign up", "Invalid event name in filter"},
		{"v2:event|is|" + strings.Repeat("a", 65), "Invalid event name in filter"},
		{"v2:event|is|signup;", "An event filter needs an event name"},
		{"v2:event_property::plan|is|pro", "An event filter needs an event name"},
		{"v2:event_property:signup|is|pro", "Invalid event property filter"},
		{"v2:event_property:signup:|is|pro", "An event property filter needs a property key"},
		{"v2:event_property:signup:" + strings.Repeat("k", 201) + "|is|pro", "Property key too long"},
		{"v2:event|equals|signup", "Invalid filter operator"},
		{"v2:event|is|", "Filter value cannot be empty"},
		{"v2:event_name|is|signup,event|is|purchase", "An event filter cannot be combined with an event_name filter"},
		{"v2:event|is|a,event|is|b,event|is|c", "At most 2 event filters can be applied at once"},
	}
	for _, tc := range cases {
		got, msg := parsePageFilterString(tc.raw)
		if !strings.Contains(msg, tc.want) {
			t.Errorf("%q: message %q, want one holding %q", tc.raw, msg, tc.want)
		}
		if !reflect.DeepEqual(got, database.PageFilters{}) {
			t.Errorf("%q: a refusal returned filters %#v", tc.raw, got)
		}
	}
	// The longest key ingest can store is accepted.
	if _, msg := parsePageFilterString("v2:event_property:signup:" + strings.Repeat("k", 200) + "|is|pro"); msg != "" {
		t.Errorf("a 200-byte key was refused: %q", msg)
	}
}

func parseRequest(t *testing.T, raw string, member bool) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/?filters="+url.QueryEscape(raw), nil)
	markSiteMember(c, member)
	return c, w
}

func errorMessage(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("400 body is not JSON: %q", w.Body.String())
	}
	msg, _ := body["error"].(string)
	return msg
}

// Every reader still on ParseFilters answers 400 to an event condition, never with it left out.
func TestParseFiltersRefusesAnEventCondition(t *testing.T) {
	for _, raw := range []string{
		"v2:event|is|signup",
		"v2:country|is|NO,event_property:outbound_link:url|contains|github.com",
	} {
		c, w := parseRequest(t, raw, true)
		filters, ok := ParseFilters(c)
		if ok || filters != nil {
			t.Errorf("%q: ParseFilters = (%v, %v), want (nil, false)", raw, filters, ok)
		}
		if w.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", raw, w.Code)
		}
		if msg := errorMessage(t, w); msg != errFilterEventNotHere {
			t.Errorf("%q: message %q, want %q", raw, msg, errFilterEventNotHere)
		}
	}
	// A string with no event condition reads as it always did.
	c, w := parseRequest(t, "v2:country|is|NO", true)
	filters, ok := ParseFilters(c)
	if !ok || len(filters) != 1 || filters[0].Dimension != "country" || w.Code != http.StatusOK {
		t.Errorf("a dimension filter: (%v, %v, %d)", filters, ok, w.Code)
	}
}

func TestParsePageFiltersReadsBothKinds(t *testing.T) {
	c, w := parseRequest(t, "v2:device|is|desktop,event|is_not|signup", true)
	pf, ok := ParsePageFilters(c)
	if !ok || w.Code != http.StatusOK {
		t.Fatalf("ParsePageFilters = (%v, %v), status %d", pf, ok, w.Code)
	}
	want := database.PageFilters{
		Dimensions: []database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"desktop"}}},
		Events:     []database.EventCondition{{Negate: true, Match: "is", Events: []string{"signup"}}},
	}
	if !reflect.DeepEqual(pf, want) {
		t.Errorf("got %#v\nwant %#v", pf, want)
	}

	c, w = parseRequest(t, "", true)
	if pf, ok := ParsePageFilters(c); !ok || !pf.Empty() || w.Code != http.StatusOK {
		t.Errorf("no filter: (%#v, %v, %d)", pf, ok, w.Code)
	}

	c, w = parseRequest(t, "v2:event|is|pageview", true)
	if _, ok := ParsePageFilters(c); ok || w.Code != http.StatusBadRequest {
		t.Errorf("a malformed condition: ok %v, status %d", ok, w.Code)
	}
}

// The share surface filters nothing, event conditions included: a read granted by the is_public fall-through
// is refused by both parsers with the same 400.
func TestBothParsersRefuseAFilterOnAPublicScopedRead(t *testing.T) {
	for _, raw := range []string{"v2:event|is|signup", "v2:country|is|NO"} {
		c, w := parseRequest(t, raw, false)
		if _, ok := ParsePageFilters(c); ok || w.Code != http.StatusBadRequest {
			t.Errorf("ParsePageFilters %q on a public-scoped read: ok %v, status %d", raw, ok, w.Code)
		}
		c2, w2 := parseRequest(t, raw, false)
		if _, ok := ParseFilters(c2); ok || w2.Code != http.StatusBadRequest {
			t.Errorf("ParseFilters %q on a public-scoped read: ok %v, status %d", raw, ok, w2.Code)
		}
		if w.Body.String() != w2.Body.String() {
			t.Errorf("%q: the two parsers refuse with different bodies:\n%s\n%s", raw, w.Body.String(), w2.Body.String())
		}
	}
}

// Saved filters validate through the dashboard's grammar (ParsePageFilters): what the dashboard's routes accept is
// exactly what can be saved, event conditions included.
func TestSavedFiltersAcceptWhatTheDashboardReads(t *testing.T) {
	for _, raw := range []string{
		"v2:event|is|signup", "v2:country|is|NO", "v2:event_property:outbound_link:url|contains|github.com,device|is|mobile",
		"v2:event|is|pageview", "v2:event|is|a,event|is|b,event|is|c", "v2:", "v2:x|is|y", "country|is|NO", "event|is|signup",
	} {
		c, _ := parseRequest(t, raw, true)
		pf, ok := ParsePageFilters(c)
		if want := ok && !pf.Empty(); validSavedFilters(raw) != want {
			t.Errorf("%q: validSavedFilters = %v, but the dashboard's parser says ok %v with %d filters", raw, !want, ok, len(pf.Dimensions)+len(pf.Events))
		}
	}
}

// ParseJourneyFilters' callers stop on c.IsAborted(): a refused filter must abort, or the journeys handlers
// carry on, read unfiltered and write a second body after the 400 (found by the event filter's end-to-end test).
// The journeys dimensions and event conditions pass; any other dimension is refused.
func TestParseJourneyFiltersAbortsOnARefusedFilter(t *testing.T) {
	for _, raw := range []string{"v2:x|is|y", "v2:city|is|Oslo", "v2:event|is|pageview"} {
		c, w := parseRequest(t, raw, true)
		if got := ParseJourneyFilters(c); !got.Empty() {
			t.Errorf("%q: filters %v, want nil", raw, got)
		}
		if !c.IsAborted() {
			t.Errorf("%q: the context was not aborted, so a journeys handler would carry on", raw)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusBadRequest {
			t.Errorf("%q: %d %q, want one 400 JSON body", raw, w.Code, w.Body.String())
		}
	}
	c, w := parseRequest(t, "v2:country|is|NO,event|is_not|signup", true)
	if got := ParseJourneyFilters(c); len(got.Dimensions) != 1 || len(got.Events) != 1 || c.IsAborted() || w.Code != http.StatusOK {
		t.Errorf("a journeys dimension and a condition: %+v, aborted %v, status %d", got, c.IsAborted(), w.Code)
	}
}

// A set saved on the Search page is a set too (beta new-search): keywords, with pages, countries and devices beside
// them in the page's own values. A keyword beside a kind only the dashboard reads fits neither page.
func TestSavedFiltersAcceptASetOfTheSearchPage(t *testing.T) {
	for raw, want := range map[string]bool{
		"v2:keyword|is|pulse analytics":                            true,
		"v2:keyword|contains|a%2Cb,country|is|NO":                  true,
		"v2:keyword|is_not|x,page|contains|/blog,device|is|mobile": true,
		"v2:keyword|is|a,browser|is|Chrome":                        false,
		"v2:keyword|is|a,event|is|signup":                          false,
		"v2:keyword|is|":                                           false,
		"v2:keyword|matches|a":                                     false,
		"any:v2:keyword|is|a,country|is|NO":                        false,
		"keyword|is|a":                                             false,
		"v2:country|is|NO":                                         true, // a dashboard set, as before
	} {
		if got := validSavedFilters(raw); got != want {
			t.Errorf("%q: validSavedFilters = %v; want %v", raw, got, want)
		}
	}
}
