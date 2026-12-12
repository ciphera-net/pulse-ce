package api

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// Unit tests of the growth report (PULSE-133/134): period resolution, comparison, labels, the
// schedule calendar, the token and the signed keys, log redaction, and the frozen payload over a
// fake store. No database.

// The growth report tests of code every build has (07-12-2026, Community Edition plan, D12): the period, the
// comparison and the label, the request log's redaction of token routes, and the payload over the fake store.

func TestResolveReportPeriodPresets(t *testing.T) {
	now, loc := reportNow(t)
	for _, tc := range []struct{ preset, from, to string }{
		// The mock's "last 90 days, 30 Jun – 27 Sep 2026": whole days ending yesterday.
		{reportPresetLast90Days, "2026-06-30", "2026-09-27"},
		{reportPresetLast30Days, "2026-08-29", "2026-09-27"},
		{reportPresetLastMonth, "2026-08-01", "2026-08-31"},
		{reportPresetLastQuarter, "2026-04-01", "2026-06-30"},
		{reportPresetYearToDate, "2026-01-01", "2026-09-27"},
	} {
		from, to, err := resolveReportPeriod(reportPeriodRequest{Preset: tc.preset}, loc, now)
		if err != nil {
			t.Fatalf("%s: %v", tc.preset, err)
		}
		if dayString(from) != tc.from || dayString(to) != tc.to {
			t.Errorf("%s = %s..%s, want %s..%s", tc.preset, dayString(from), dayString(to), tc.from, tc.to)
		}
	}

	// The site's day, not UTC's: 00:30 on 1 October in Brussels is still 30 September in UTC.
	early := time.Date(2026, 10, 1, 0, 30, 0, 0, loc)
	from, to, err := resolveReportPeriod(reportPeriodRequest{Preset: reportPresetLastMonth}, loc, early)
	if err != nil || dayString(from) != "2026-09-01" || dayString(to) != "2026-09-30" {
		t.Errorf("last_month at 00:30 on 1 Oct Brussels = %s..%s (%v), want September", dayString(from), dayString(to), err)
	}
	// January the first has no year to date yet.
	if _, _, err := resolveReportPeriod(reportPeriodRequest{Preset: reportPresetYearToDate}, loc, time.Date(2027, 1, 1, 9, 0, 0, 0, loc)); err == nil {
		t.Error("year_to_date on 1 January must be refused")
	}

	for _, bad := range []reportPeriodRequest{
		{},
		{Preset: "last_week"},
		{Preset: reportPresetLast30Days, From: "2026-09-01", To: "2026-09-02"},
		{From: "2026-09-01"},
		{From: "2026-9-1", To: "2026-09-02"},
		{From: "2026-09-10", To: "2026-09-01"},
		{From: "2026-09-01", To: "2026-09-29"}, // tomorrow, site-local
		{From: "2025-09-01", To: "2026-09-27"}, // 392 days
	} {
		if _, _, err := resolveReportPeriod(bad, loc, now); err == nil {
			t.Errorf("period %+v accepted, want a 400", bad)
		}
	}
	if from, to, err := resolveReportPeriod(reportPeriodRequest{From: "2026-09-01", To: "2026-09-28"}, loc, now); err != nil || dayString(from) != "2026-09-01" || dayString(to) != "2026-09-28" {
		t.Errorf("custom period up to today = %s..%s (%v)", dayString(from), dayString(to), err)
	}
}

func TestReportCompareRange(t *testing.T) {
	for _, tc := range []struct {
		mode, from, to         string
		wantFrom, wantTo, want string
	}{
		{reportComparePrevious, "2026-06-30", "2026-09-27", "2026-04-01", "2026-06-29", "the 90 days before"},
		{reportComparePrevious, "2026-09-27", "2026-09-27", "2026-09-26", "2026-09-26", "the day before"},
		{reportComparePrevious, "2026-03-01", "2026-03-31", "2026-02-01", "2026-02-28", "the month before"},
		{reportComparePrevious, "2026-07-01", "2026-09-30", "2026-04-01", "2026-06-30", "the quarter before"},
		{reportCompareYear, "2026-06-30", "2026-09-27", "2025-06-30", "2025-09-27", "the same period a year earlier"},
		{reportCompareYear, "2028-02-01", "2028-02-29", "2027-02-01", "2027-02-28", "the same period a year earlier"},
		{reportCompareYear, "2028-02-29", "2028-03-10", "2027-02-28", "2027-03-10", "the same period a year earlier"},
	} {
		f, to, label, ok := reportCompareRange(tc.mode, day(t, tc.from), day(t, tc.to))
		if !ok || dayString(f) != tc.wantFrom || dayString(to) != tc.wantTo || label != tc.want {
			t.Errorf("%s %s..%s = %s..%s %q (%v), want %s..%s %q", tc.mode, tc.from, tc.to, dayString(f), dayString(to), label, ok, tc.wantFrom, tc.wantTo, tc.want)
		}
	}
	if _, _, _, ok := reportCompareRange(reportCompareNone, day(t, "2026-09-01"), day(t, "2026-09-30")); ok {
		t.Error("compare none must have no range")
	}
}

func TestReportPeriodLabel(t *testing.T) {
	for _, tc := range []struct{ from, to, want string }{
		{"2026-06-30", "2026-09-27", "30 Jun – 27 Sep 2026"},
		{"2026-09-01", "2026-09-30", "September 2026"},
		{"2026-07-01", "2026-09-30", "July to September 2026"},
		{"2025-12-15", "2026-01-14", "15 Dec 2025 – 14 Jan 2026"},
		{"2026-09-27", "2026-09-27", "27 Sep 2026"},
	} {
		if got := reportPeriodLabel(day(t, tc.from), day(t, tc.to)); got != tc.want {
			t.Errorf("label %s..%s = %q, want %q", tc.from, tc.to, got, tc.want)
		}
	}
}

// A token in a path never reaches the request log or a span: a report link's and an install link's, under every
// root on tokenPathRoots.
func TestRedactTokenPath(t *testing.T) {
	tok, other := strings.Repeat("A", 43), strings.Repeat("B", 43)
	for in, want := range map[string]string{
		"/api/v1/public/reports/" + tok:             "/api/v1/public/reports/[REDACTED]",
		"/api/v1/public/reports/" + tok + "/pdf":    "/api/v1/public/reports/[REDACTED]/pdf",
		"/api/v1/public/reports/" + tok + "/unlock": "/api/v1/public/reports/[REDACTED]/unlock",
		"/api/v1/public/install/" + tok:             "/api/v1/public/install/[REDACTED]",
		"/api/v1/public/install/" + tok + "/check":  "/api/v1/public/install/[REDACTED]/check",
		// A "?" in a path is part of the path (sent percent-encoded): what stands after it goes with the segment.
		"/api/v1/public/install/" + tok + "?x=1":  "/api/v1/public/install/[REDACTED]",
		"/api/v1/public/install/?" + tok:          "/api/v1/public/install/[REDACTED]",
		"/api/v1/public/reports/?" + tok + "/pdf": "/api/v1/public/reports/[REDACTED]/pdf",
		"/api/v1/sites/abc/reports":               "/api/v1/sites/abc/reports",
		"/api/v1/sites/abc/install-link":          "/api/v1/sites/abc/install-link",
		"/api/v1/public/sites/x/stats":            "/api/v1/public/sites/x/stats",
		// Every root, wherever it stands and however often: a request for a route that does not exist is logged too.
		"/api/v1/public/install/" + tok + "/api/v1/public/reports/" + other:        "/api/v1/public/install/[REDACTED]/api/v1/public/reports/[REDACTED]",
		"/api/v1/public/reports/" + tok + "/api/v1/public/install/" + other + "/x": "/api/v1/public/reports/[REDACTED]/api/v1/public/install/[REDACTED]/[REDACTED]",
		"/api/v1/public/install/" + tok + "/api/v1/public/install/" + other:        "/api/v1/public/install/[REDACTED]/api/v1/public/install/[REDACTED]",
		"/x/api/v1/public/install/" + tok + "?a=" + other:                          "/x/api/v1/public/install/[REDACTED]",
		"/api/v1/public/install/": "/api/v1/public/install/[REDACTED]",
		// Every segment after a root goes but the route words (the second read of 06-12-2026, finding 3): a token
		// swapped with a route word, or after a doubled slash, stands in a later segment.
		"/api/v1/public/install/" + tok + "/picture":      "/api/v1/public/install/[REDACTED]/picture",
		"/api/v1/public/install/picture/" + tok:           "/api/v1/public/install/[REDACTED]/[REDACTED]",
		"/api/v1/public/install//" + tok + "/picture":     "/api/v1/public/install/[REDACTED]/[REDACTED]/picture",
		"/api/v1/public/install/check/" + tok:             "/api/v1/public/install/[REDACTED]/[REDACTED]",
		"/api/v1/public/reports/" + tok + "/pdf/" + other: "/api/v1/public/reports/[REDACTED]/pdf/[REDACTED]",
		// A WordPress connect request's id opens its preview, its cancel and its approval (S4, S22).
		"/api/v1/connect/wordpress/requests/" + tok:              "/api/v1/connect/wordpress/requests/[REDACTED]",
		"/api/v1/connect/wordpress/requests/" + tok + "/preview": "/api/v1/connect/wordpress/requests/[REDACTED]/preview",
		"/api/v1/connect/wordpress/requests/" + tok + "/cancel":  "/api/v1/connect/wordpress/requests/[REDACTED]/cancel",
		"/api/v1/connect/wordpress/requests/" + tok + "/approve": "/api/v1/connect/wordpress/requests/[REDACTED]/approve",
		"/api/v1/connect/wordpress/requests/approve/" + tok:      "/api/v1/connect/wordpress/requests/[REDACTED]/[REDACTED]",
	} {
		got := redactTokenPath(in)
		if got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(got, tok) || strings.Contains(got, other) {
			t.Errorf("redact(%q) = %q: a token is left in the path", in, got)
		}
	}
	// Every surface is on the list, by name: a list that lost one would still pass a loop over itself.
	for _, root := range []string{"/api/v1/public/reports/", "/api/v1/public/install/", "/api/v1/connect/wordpress/requests/"} {
		found := false
		for _, r := range tokenPathRoots {
			found = found || r == root
		}
		if !found {
			t.Errorf("tokenPathRoots no longer names %s", root)
		}
	}
	for _, root := range tokenPathRoots {
		if got := redactTokenPath(root + tok); got != root+"[REDACTED]" || strings.Contains(got, tok) {
			t.Errorf("redact(%s<token>) = %q, want the token replaced", root, got)
		}
		if !IsTokenPublicPath(root+tok) || !IsTokenPublicPath(root+tok+"/anything") {
			t.Errorf("IsTokenPublicPath does not match %s<token>: the tracer would make a span with the token in it", root)
		}
		if got := logQueryFor(root+tok, "a=1&"+tok); got != "?[REDACTED]" {
			t.Errorf("a query on %s<token> is logged as %q; want none of it", root, got)
		}
		// The three readers of the list match alike: a root that does not open the path is still a root.
		if got := logQueryFor("/x"+root+tok, "a=1&"+tok); !IsTokenPublicPath("/x"+root+tok) || got != "?[REDACTED]" {
			t.Errorf("a path that holds %s<token> after something else is redacted by the path's reader and missed by the tracer's or the query's (%q)", root, got)
		}
	}
	if IsTokenPublicPath("/api/v1/sites/x/reports") || IsTokenPublicPath("/api/v1/sites/x/install-link") {
		t.Error("IsTokenPublicPath must match the anonymous token routes only")
	}
}

// What the request log carries of a query (logQueryFor): none of it for a request that names a token root, in its
// path or in its query, whatever shape the query has; the names without the values on the redacted surfaces; and
// the query as it was sent everywhere else.
//
// FAULTS IT IS WRITTEN TO CATCH: keep the parameters' names on a token route (a token sent as a parameter with no
// value, or as a name, is logged); look for a root in the path only (a token route's address in another route's
// query is logged with its token); do not percent-decode the query before looking; redact every route's query (the
// control below no longer reads its page number).
func TestLogQueryFor(t *testing.T) {
	tok := strings.Repeat("A", 43)
	const none = "?[REDACTED]"
	for _, tc := range []struct{ name, path, query, want string }{
		{"no query, nothing added", "/api/v1/sites", "", ""},
		{"a control: another route keeps its query", "/api/v1/sites", "page=2", "?page=2"},
		{"a redacted surface keeps the names", "/oauth/authorize", "state=S3CRET&code=C0DE", "?state=[REDACTED]&code=[REDACTED]"},
		{"the token as a value", installPublicPathRoot + tok, "token=" + tok, none},
		{"the token as a parameter with no value", installPublicPathRoot + tok, tok, none},
		{"the token as a parameter's name", installPublicPathRoot + tok, tok + "=1", none},
		{"the token route's check, with a flag", installPublicPathRoot + tok + "/check", "debug", none},
		{"a report's print key", reportPublicPathRoot + tok, "pk=v1.99.KEY", none},
		{"a root after something else in the path", "/x" + installPublicPathRoot + tok, "a=1", none},
		{"another route, a token route's address in its query", "/api/v1/sites", "next=" + installPublicPathRoot + tok, none},
		{"the same, percent-encoded", "/api/v1/sites", "next=" + url.QueryEscape(installPublicPathRoot+tok) + "&x=1", none},
		{"the same for a report's address", "/api/v1/sites", "next=" + url.QueryEscape(reportPublicPathRoot+tok), none},
		{"the address as it was sent, beside a parameter that cannot be decoded", "/api/v1/sites", "next=" + installPublicPathRoot + tok + "&bad=%zz", none},
	} {
		got := logQueryFor(tc.path, tc.query)
		if got != tc.want {
			t.Errorf("%s: logQueryFor(%q, %q) = %q; want %q", tc.name, tc.path, tc.query, got, tc.want)
		}
		if strings.Contains(got, tok) || strings.Contains(got, "S3CRET") || strings.Contains(got, "KEY") {
			t.Errorf("%s: the logged query %q holds a secret", tc.name, got)
		}
	}
	// PrivacyLogger is handed the path and the query in one string, and prints by the same rules.
	for in, want := range map[string]string{
		installPublicPathRoot + tok + "?" + tok:                 installPublicPathRoot + "[REDACTED]" + none,
		installPublicPathRoot + tok + "/check?token=" + tok:     installPublicPathRoot + "[REDACTED]/check" + none,
		installPublicPathRoot + tok:                             installPublicPathRoot + "[REDACTED]",
		"/api/v1/sites?next=" + installPublicPathRoot + tok:     "/api/v1/sites" + none,
		"/api/v1/public/sites/abc/dashboard?password=hunter2&x": "/api/v1/public/sites/abc/dashboard?password=[REDACTED]&x",
		"/api/v1/sites/abc/dashboard":                           "/api/v1/sites/abc/dashboard",
	} {
		if got := privacyLogPath(in); got != want || strings.Contains(got, tok) || strings.Contains(got, "hunter2") {
			t.Errorf("privacyLogPath(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestBuildReportPayloadFreezesEverySection(t *testing.T) {
	now, loc := reportNow(t)
	from, to, _ := resolveReportPeriod(reportPeriodRequest{Preset: reportPresetLast90Days}, loc, now)
	store := newFakeReportStore(t, loc, from)
	site := &database.Site{ID: "site-1", Domain: "ciphera.net", Name: "Ciphera", Timezone: "Europe/Brussels"}
	spec := &reportSpec{Name: "Investor update, September 2026", From: from, To: to, Compare: reportComparePrevious, Sections: reportSections, PDFTheme: "light"}

	p, err := buildReportPayload(context.Background(), store, site, spec, now)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if p.Version != 1 || p.Site.Domain != "ciphera.net" || p.Timezone != "Europe/Brussels" || p.FrozenAt != "2026-09-28T12:02:00Z" {
		t.Errorf("header = %+v", p)
	}
	if p.Period.Label != "30 Jun – 27 Sep 2026" || p.Compare == nil || p.Compare.Label != "the 90 days before" || p.Compare.From != "2026-04-01" {
		t.Errorf("period %+v compare %+v", p.Period, p.Compare)
	}

	h := p.Headline
	chg := func(m reportMetric) string {
		if m.Change == nil {
			return "nil"
		}
		return strconv.FormatFloat(m.Change.Value, 'f', -1, 64) + m.Change.Unit
	}
	if *h.Visitors.Value != 17240 || *h.Visitors.Previous != 12493 || chg(h.Visitors) != "38%" {
		t.Errorf("visitors = %v / %v / %s", *h.Visitors.Value, *h.Visitors.Previous, chg(h.Visitors))
	}
	if chg(h.Pageviews) != "41%" {
		t.Errorf("pageviews change = %s, want 41%%", chg(h.Pageviews))
	}
	// A rate changes in percentage points.
	if *h.BounceRate.Value != 41.2 || chg(h.BounceRate) != "-3.8pp" {
		t.Errorf("bounce = %v %s, want 41.2 and -3.8pp", *h.BounceRate.Value, chg(h.BounceRate))
	}
	// Unmeasured before: no previous, no change — never a change from zero.
	if *h.VisitDuration.Value != 65.4 || h.VisitDuration.Previous != nil || h.VisitDuration.Change != nil {
		t.Errorf("duration = %+v", h.VisitDuration)
	}
	// The top goal is the configured goal converted most, not the busiest event.
	if h.TopGoal == nil || h.TopGoal.Label != "Signups" || h.TopGoal.Value != 486 || *h.TopGoal.Previous != 320 || h.TopGoal.Change.Value != 51.9 {
		t.Errorf("top goal = %+v", h.TopGoal)
	}

	g := p.Growth
	if len(g.Months) != 12 || g.Months[0].Month != "2025-10" || g.Months[11].Month != "2026-09" {
		t.Fatalf("growth months = %+v", g.Months)
	}
	if g.Months[0].Visitors != nil {
		t.Errorf("October 2025 precedes the site's data and must be null, got %d", *g.Months[0].Visitors)
	}
	if g.Months[1].Visitors == nil || *g.Months[1].Visitors != 1100 || g.Months[1].Instrument != "imported" || g.Months[4].Instrument != "imported" {
		t.Errorf("imported months = %+v %+v", g.Months[1], g.Months[4])
	}
	if g.Months[5].Instrument != "measured" || g.Months[5].Partial || !g.Months[11].Partial {
		t.Errorf("March measured and September partial: %+v %+v", g.Months[5], g.Months[11])
	}
	if g.MonthChange == nil || g.MonthChange.Value != 5 || g.MonthChange.Unit != "%" {
		t.Errorf("month change = %+v, want +5%% (2100 on 2000)", g.MonthChange)
	}

	if n := len(p.Sources.Channels); n != 5 {
		t.Errorf("channels = %d rows, want the top 5", n)
	}
	if c := p.Sources.Channels[0]; c.Name != "Organic Search" || *c.Share != 41 {
		t.Errorf("first channel = %+v, want 41%% of 17,240", c)
	}
	if c := p.Content.Countries; c[0].Name != "Germany" || c[1].Name != "United States" || c[2].Name != "Unknown" || *c[0].Share != 17.3 {
		t.Errorf("countries = %+v", c)
	}
	if len(p.Devices) != 2 || *p.Devices[0].Share != 70 {
		t.Errorf("devices = %+v", p.Devices)
	}
	if len(p.Goals) != 2 || p.Goals[0].Name != "Signups" || p.Goals[0].Conversions != 486 || *p.Goals[0].Rate != 2.3 {
		t.Errorf("goals = %+v (configured goals only)", p.Goals)
	}

	notes := strings.Join(p.Notes, "\n")
	for _, want := range []string{
		"Days from 1 November 2025 to 28 February 2026 were imported from Matomo.",
		reportVisitorsRuleNote,
		exportVisitorRestatementNote,
		exportEngagedDurationNote,
		"Days follow Europe/Brussels. The numbers were fixed on 28 September 2026 at 14:02.",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}

	// The wire shape the frontend renders.
	raw, _ := json.Marshal(p)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	for _, k := range []string{"version", "name", "site", "timezone", "frozen_at", "period", "compare", "sections", "headline", "growth", "sources", "content", "devices", "goals", "notes"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("payload lacks %q", k)
		}
	}
	head := doc["headline"].(map[string]any)
	for _, k := range []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration", "top_goal"} {
		if _, ok := head[k]; !ok {
			t.Errorf("headline lacks %q", k)
		}
	}
	if m := head["visitors"].(map[string]any); m["change"].(map[string]any)["unit"] != "%" {
		t.Errorf("visitors change = %v", m["change"])
	}
}

// A section the member left out is neither read nor stored: the anonymous route serves the
// payload, so what was not chosen must not be in it.
func TestBuildReportPayloadLeavesOutWhatWasNotChosen(t *testing.T) {
	now, loc := reportNow(t)
	from, to, _ := resolveReportPeriod(reportPeriodRequest{Preset: reportPresetLastMonth}, loc, now)
	store := newFakeReportStore(t, loc, from)
	site := &database.Site{ID: "site-1", Domain: "ciphera.net", Timezone: "Europe/Brussels"}
	spec := &reportSpec{Name: "R", From: from, To: to, Compare: reportCompareNone, Sections: []string{"headline"}, PDFTheme: "dark"}
	p, err := buildReportPayload(context.Background(), store, site, spec, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"prev stats", "prev goals", "series:month", "windows", "channels", "referrers", "pages", "countries", "devices"} {
		if store.calls[name] != 0 {
			t.Errorf("%s was read for a report without it", name)
		}
	}
	if p.Compare != nil || p.Headline.Visitors.Previous != nil || p.Headline.Visitors.Change != nil || p.Headline.TopGoal.Previous != nil {
		t.Errorf("compare none still carries a comparison: %+v", p.Headline)
	}
	raw, _ := json.Marshal(p)
	for _, k := range []string{`"growth":null`, `"sources":null`, `"content":null`, `"devices":null`, `"goals":null`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("payload lacks %s:\n%s", k, raw)
		}
	}
	if strings.Contains(string(raw), "Organic Search") || strings.Contains(string(raw), "Germany") {
		t.Error("a left-out section's rows reached the payload")
	}
	// August alone includes restated days: the rule and the restatement stay; engaged time
	// (4 September) is out.
	notes := strings.Join(p.Notes, "\n")
	if !strings.Contains(notes, reportVisitorsRuleNote) || !strings.Contains(notes, exportVisitorRestatementNote) || strings.Contains(notes, exportEngagedDurationNote) {
		t.Errorf("notes for August = %q", notes)
	}
}
