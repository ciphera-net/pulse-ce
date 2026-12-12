package matomo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// The Reporting API's response shapes, declared for exactly the fields the adapter reads: Go's decoder
// ignores every other field, which is how no `showColumns` is needed (M10-e). Every count is a
// matomoNumber; every label a matomoString.

// matomoString is a label as Matomo writes it: a JSON string, or — for a label PHP kept as an integer
// array key, a campaign named "2024" — a bare JSON number. Anything else is a decode error.
type matomoString string

// UnmarshalJSON accepts "x" or 12.
func (s *matomoString) UnmarshalJSON(b []byte) error {
	raw := bytes.TrimSpace(b)
	if len(raw) > 0 && raw[0] == '"' {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		*s = matomoString(v)
		return nil
	}
	if bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("matomo: a label is null")
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		return fmt.Errorf("matomo: a label is neither a string nor a number: %q", truncateForError(raw))
	}
	*s = matomoString(n.String())
	return nil
}

func (s *matomoString) str() string {
	if s == nil {
		return ""
	}
	return string(*s)
}

// errorEnvelope is how Matomo answers a call it refused, with any status:
// {"result":"error","message":"…"}.
type errorEnvelope struct {
	Result  string `json:"result"`
	Message string `json:"message"`
}

// asErrorEnvelope reports whether body is Matomo's error shape, and its message.
func asErrorEnvelope(body []byte) (string, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	var e errorEnvelope
	if err := json.Unmarshal(trimmed, &e); err != nil || e.Result != "error" {
		return "", false
	}
	return e.Message, true
}

// versionAnswer is API.getMatomoVersion's answer: {"value":"5.14.0"}.
type versionAnswer struct {
	Value *string `json:"value"`
}

// siteRow is one site of SitesManager.getSitesWithAtLeastViewAccess or getSiteFromId: everything the
// picker and the planner read (M10-c), in one call.
type siteRow struct {
	IDSite    matomoNumber `json:"idsite"`
	Name      matomoString `json:"name"`
	MainURL   matomoString `json:"main_url"`
	Timezone  matomoString `json:"timezone"`
	TSCreated matomoString `json:"ts_created"`
}

// visitsSummaryDay is one day of VisitsSummary.get (period=day). nb_uniq_visitors is a pointer: an
// instance that disabled day-level unique visitors (enable_processing_unique_visitors_day = 0) omits
// it, which the mapping must see rather than read as zero.
type visitsSummaryDay struct {
	NbUniqVisitors *matomoNumber `json:"nb_uniq_visitors"`
	NbVisits       matomoNumber  `json:"nb_visits"`
	BounceCount    *matomoNumber `json:"bounce_count"`
	SumVisitLength *matomoNumber `json:"sum_visit_length"`
}

// visitsSummaryTotal is VisitsSummary.get over period=range: one object, no unique visitors (Matomo
// drops them for a range), read for nb_visits only and never stored (M10-d).
type visitsSummaryTotal struct {
	NbVisits matomoNumber `json:"nb_visits"`
}

// actionsDay is one day of Actions.get: nb_pageviews, never nb_actions, which also counts downloads,
// outlinks and site searches (M10-f).
type actionsDay struct {
	NbPageviews matomoNumber `json:"nb_pageviews"`
}

// pageRow is one row of Actions.getPageUrls, getEntryPageUrls or getExitPageUrls (flat=1). Every row of
// all three carries the same field set; entry_* and exit_* are ABSENT on a row that was not that kind
// of page that day, never zero. A row with no `url` is Matomo's archive-cap summary row ("/blog/ -
// Others"), whose counts are every page past the cap.
type pageRow struct {
	Label               matomoString  `json:"label"`
	URL                 *matomoString `json:"url"`
	NbVisits            matomoNumber  `json:"nb_visits"`
	NbUniqVisitors      *matomoNumber `json:"nb_uniq_visitors"`
	NbHits              matomoNumber  `json:"nb_hits"`
	EntryNbVisits       *matomoNumber `json:"entry_nb_visits"`
	EntryNbUniqVisitors *matomoNumber `json:"entry_nb_uniq_visitors"`
	ExitNbVisits        *matomoNumber `json:"exit_nb_visits"`
	ExitNbUniqVisitors  *matomoNumber `json:"exit_nb_uniq_visitors"`
}

// dimensionRow is one row of every other table report, with the report-specific fields the mapping
// reads. `segment` is how a row is identified: its values are Matomo's language-independent keys
// ("deviceType==car+browser", "browserCode==CH", "operatingSystemCode==IOS;operatingSystemVersion==17.4",
// "languageCode==nl-be"), where the label is translated into the token owner's language. A row with no
// segment in a report whose rows all carry one is the archive-cap summary row ("Others").
type dimensionRow struct {
	Label          matomoString  `json:"label"`
	Segment        *string       `json:"segment"`
	NbVisits       matomoNumber  `json:"nb_visits"`
	NbUniqVisitors *matomoNumber `json:"nb_uniq_visitors"`
	// UserCountry.getCountry: the lower-case ISO alpha-2 code ("xx" for unknown).
	Code *matomoString `json:"code"`
	// UserCountry.getRegion and getCity: the codes ("xx" for unknown: Matomo's Unknown row carries
	// no segment, and its names are translated), and the names.
	Country    *matomoString `json:"country"`
	Region     *matomoString `json:"region"`
	City       *matomoString `json:"city"`
	RegionName *matomoString `json:"region_name"`
	CityName   *matomoString `json:"city_name"`
	// Referrers.getReferrerType: 1 direct, 2 search, 3 website, 6 campaign, 7 social.
	ReferrerType *matomoNumber `json:"referrer_type"`
	// Referrers.getSearchEngines and getSocials: the platform's address ("http://google.com").
	URL *matomoString `json:"url"`
	// Referrers.getWebsites (flat=1): the referring host alone; `label` is host + page.
	Website *matomoString `json:"Referrers_Website"`
}

// segmentValue is the decoded value of key in a row's segment ("k1==v1;k2==v2"), and whether the key
// is there with the == operator. A summary row's prefix segment ("pageUrl=^…") never matches.
func segmentValue(segment *string, key string) (string, bool) {
	if segment == nil {
		return "", false
	}
	for _, part := range strings.Split(*segment, ";") {
		k, v, ok := strings.Cut(part, "==")
		if !ok || k != key {
			continue
		}
		decoded, err := url.QueryUnescape(v)
		if err != nil {
			return "", false
		}
		return decoded, true
	}
	return "", false
}

// isEmptyDay reports Matomo's "no data that day", which it writes as an empty array for EVERY report
// shape — `"2026-09-17": []` even where a day with data is an object (measured live, 5.14.0).
func isEmptyDay(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) < 2 || t[0] != '[' {
		return false
	}
	return len(bytes.TrimSpace(t[1:len(t)-1])) == 0
}

// byDay splits a period=day report over [from, through] into its days. Every key must be a real day
// inside the window: anything else is not the report that was asked for. A day with no data is
// dropped.
func byDay(raw json.RawMessage, from, through string) (map[string]json.RawMessage, error) {
	var days map[string]json.RawMessage
	if err := json.Unmarshal(raw, &days); err != nil {
		return nil, fmt.Errorf("not a per-day report: %w", err)
	}
	out := make(map[string]json.RawMessage, len(days))
	for d, v := range days {
		t, err := time.Parse(time.DateOnly, d)
		if err != nil || t.Format(time.DateOnly) != d {
			return nil, fmt.Errorf("a per-day report has the key %q, not a day", truncateForError([]byte(d)))
		}
		if d < from || d > through {
			return nil, fmt.Errorf("a per-day report has the day %s, outside %s..%s", d, from, through)
		}
		if isEmptyDay(v) {
			continue
		}
		out[d] = v
	}
	return out, nil
}

// decodeObjects decodes an object-per-day report (VisitsSummary.get, Actions.get).
func decodeObjects[T any](method string, raw json.RawMessage, from, through string) (map[string]T, error) {
	days, err := byDay(raw, from, through)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	out := make(map[string]T, len(days))
	for d, v := range days {
		var obj T
		if err := json.Unmarshal(v, &obj); err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, d, err)
		}
		out[d] = obj
	}
	return out, nil
}

// decodeRows decodes a table-per-day report.
func decodeRows[T any](method string, raw json.RawMessage, from, through string) (map[string][]T, error) {
	days, err := byDay(raw, from, through)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	out := make(map[string][]T, len(days))
	for d, v := range days {
		var rows []T
		if err := json.Unmarshal(v, &rows); err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, d, err)
		}
		out[d] = rows
	}
	return out, nil
}
