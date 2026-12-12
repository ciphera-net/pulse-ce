package ga4

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

func terminalCode(err error) string {
	var te *dataimport.TerminalError
	if errors.As(err, &te) {
		return te.Code
	}
	return ""
}

func TestAdapterRegistersAsTheOAuthSourceAndReallyRevokes(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	r := dataimport.NewRegistry(a) // panics if Kind() disagrees with sourceid.KindOf("ga4")
	if got, ok := r.Get(sourceid.GA4); !ok || got != a || a.Kind() != dataimport.KindOAuth {
		t.Fatal("GA4 did not register as the oauth source")
	}
	var adapter dataimport.Adapter = a
	if _, ok := adapter.(dataimport.Unrevocable); ok {
		t.Fatal("GA4 can revoke: it must not claim it cannot")
	}
	if _, ok := adapter.(dataimport.KeyConnector); ok {
		t.Fatal("GA4 connects through Google, never a pasted key")
	}
}

func TestRevoke(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	if err := a.Revoke(context.Background(), freshCredential()); err != nil {
		t.Fatal(err)
	}
	rv := f.calls("/oauth/revoke")
	if len(rv) != 1 || rv[0].Form["token"][0] != "1//refresh" {
		t.Fatalf("revoke sent %+v", rv)
	}
	// * Already dead at Google: success, so the queue row settles.
	f.revokeStatus, f.revokeBody = 400, `{"error":"invalid_token","error_description":"Token expired or revoked"}`
	if err := a.Revoke(context.Background(), freshCredential()); err != nil {
		t.Fatalf("an already-revoked grant: %v", err)
	}
	// * A blip is retried.
	f.revokeStatus, f.revokeBody = 503, `unavailable`
	if err := a.Revoke(context.Background(), freshCredential()); err == nil || terminalCode(err) != "" {
		t.Fatalf("a 503 must be retried: %v", err)
	}
	// * Bytes that are not a credential can never be revoked: given up, loudly.
	if err := a.Revoke(context.Background(), []byte("garbage")); terminalCode(err) == "" {
		t.Fatalf("an undecodable credential: %v", err)
	}
}

// 🔑 M5-c: every page of accountSummaries is read and each property's WEB streams listed (the
// resolver's input: there is no picker, ruling 29-09-2026).
func TestListPropertiesPagesAndReadsWebStreams(t *testing.T) {
	f := newFakeGoogle(t)
	props, err := f.adapter(allCollecting()).ListProperties(context.Background(), dataimport.Job{Credential: freshCredential()})
	if err != nil {
		t.Fatal(err)
	}
	want := []dataimport.Property{
		{ID: "properties/556606761", Name: "Ciphera Test", URL: "https://www.site.example",
			Streams: []dataimport.PropertyStream{{ID: "11223344", Name: "site.example web", URL: "https://www.site.example"}}},
		{ID: "properties/222000222", Name: "Ciphera App", Streams: nil},
		{ID: "properties/333000333", Name: "Blog", URL: "https://blog.other.example",
			Streams: []dataimport.PropertyStream{{ID: "44332211", Name: "Blog", URL: "https://blog.other.example"}}},
	}
	if !reflect.DeepEqual(props, want) {
		t.Fatalf("got  %+v\nwant %+v", props, want)
	}
	pages := f.calls("/admin/accountSummaries")
	if len(pages) != 2 || !strings.Contains(pages[0].Query, "pageSize=200") || !strings.Contains(pages[1].Query, "pageToken=AJbMfCx0-page-2") {
		t.Fatalf("accountSummaries paging: %+v", pages)
	}
	for _, c := range pages {
		if c.Auth != "Bearer ya29.fresh" || strings.Contains(c.Query, "ya29") {
			t.Fatalf("the token travelled wrongly: %+v", c)
		}
	}
}

// 🔑 Ruling 29-09-2026 (replaces M5-c's picker): the SERVER chooses the property — the one whose
// web stream's defaultUri host is the site's domain or its www. variant, compared both ways, the port
// stripped. None is no_matching_property, several is several_matching_properties; each names the
// web-stream HOSTS found and nothing else.
func TestResolveProperty(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	props, err := a.ListProperties(context.Background(), dataimport.Job{Credential: freshCredential()})
	if err != nil {
		t.Fatal(err)
	}
	for domain, want := range map[string]string{
		"site.example": "properties/556606761", "www.site.example": "properties/556606761", "SITE.example.": "properties/556606761",
		"blog.other.example": "properties/333000333", "www.blog.other.example": "properties/333000333",
	} {
		got, err := a.ResolveProperty(props, domain)
		if err != nil || got.ID != want {
			t.Errorf("%s: %+v %v", domain, got, err)
		}
	}
	if got, _ := a.ResolveProperty(props, "site.example"); got == nil || StreamHost(got.URL) != "www.site.example" {
		t.Fatalf("the matching stream's host: %+v", got)
	}

	_, err = a.ResolveProperty(props, "nomatch.example")
	if terminalCode(err) != CodeNoMatchingProperty {
		t.Fatalf("no match: %v", err)
	}
	detail := dataimport.DetailOf(err)
	if !strings.Contains(detail, "www.site.example") || !strings.Contains(detail, "blog.other.example") ||
		strings.Contains(detail, "Ciphera") || strings.Contains(detail, "Blog") || strings.Contains(detail, "@") {
		t.Fatalf("detail %q", detail)
	}
	if _, err := a.ResolveProperty(nil, "site.example"); terminalCode(err) != CodeNoMatchingProperty {
		t.Fatalf("no property at all: %v", err)
	}

	f.setReport("accountSummaries", "account_summaries_two_matching.json")
	two, err := a.ListProperties(context.Background(), dataimport.Job{Credential: freshCredential()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.ResolveProperty(two, "site.example")
	if terminalCode(err) != CodeSeveralMatchingProperties {
		t.Fatalf("two matches (one with a :443 port): %v", err)
	}
	if detail := dataimport.DetailOf(err); !strings.Contains(detail, "site.example") || strings.Contains(detail, "Ciphera") {
		t.Fatalf("detail %q", detail)
	}
	// * A defaultUri without a scheme still names a host.
	bare := []dataimport.Property{{ID: "properties/1", Streams: []dataimport.PropertyStream{{ID: "1", URL: "site.example/"}}}}
	if got, err := a.ResolveProperty(bare, "www.site.example"); err != nil || got.ID != "properties/1" {
		t.Fatalf("bare defaultUri: %+v %v", got, err)
	}
}

func TestAnAccountWithNoPropertyResolvesToNoMatch(t *testing.T) {
	f := newFakeGoogle(t)
	f.setReport("accountSummaries", "account_summaries_empty.json")
	a := f.adapter(allCollecting())
	props, err := a.ListProperties(context.Background(), dataimport.Job{Credential: freshCredential()})
	if err != nil || len(props) != 0 {
		t.Fatalf("%v %v", props, err)
	}
	if _, err := a.ResolveProperty(props, "site.example"); terminalCode(err) != CodeNoMatchingProperty ||
		dataimport.DetailOf(err) != "No web data streams were found." {
		t.Fatalf("err = %v", err)
	}
}

func TestApplySelection(t *testing.T) {
	a := newFakeGoogle(t).adapter(allCollecting())
	prop := dataimport.Property{ID: "properties/556606761", Streams: []dataimport.PropertyStream{{ID: "11223344"}}}
	job := dataimport.Job{Options: json.RawMessage(`{"google_sub":"109","google_email":"owner@example.test"}`)}
	opts, err := a.ApplySelection(job, prop, "www.Site.Example", json.RawMessage(`{"stream_ids":["11223344","11223344"],"hostnames":["WWW.Site.Example.","site.example","www.site.example"]}`))
	if err != nil {
		t.Fatal(err)
	}
	got := DecodeOptions(opts)
	want := Options{GoogleSub: "109", GoogleEmail: "owner@example.test", StreamIDs: []string{"11223344"}, Hostnames: []string{"www.site.example", "site.example"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for body, code := range map[string]string{
		`{"stream_ids":["55667788"],"hostnames":["site.example"]}`: CodeStreamNotFound, // the Android stream
		`{"stream_ids":[],"hostnames":["site.example"]}`:           CodeInvalidSelection,
		`{"stream_ids":["11223344"],"hostnames":[]}`:               CodeInvalidSelection,
		`{"stream_ids":["11223344"],"hostnames":["a/b"]}`:          CodeInvalidSelection,
		`{"stream_ids":["11223344"],"hostnames":["a"],"x":1}`:      CodeInvalidSelection,
		// * Only the site's own domain and its www. variant (ruling 30-09-2026).
		`{"stream_ids":["11223344"],"hostnames":["mirror.example.org"]}`:                CodeInvalidSelection,
		`{"stream_ids":["11223344"],"hostnames":["site.example","mirror.example.org"]}`: CodeInvalidSelection,
		`{"stream_ids":["11223344"],"hostnames":["docs.site.example"]}`:                 CodeInvalidSelection,
		`{"stream_ids":["11223344"],"hostnames":["site.example.evil.test"]}`:            CodeInvalidSelection,
	} {
		if _, err := a.ApplySelection(job, prop, "site.example", json.RawMessage(body)); terminalCode(err) != code {
			t.Errorf("%s: %v, want %s", body, err, code)
		}
	}
}

// 🔑 M5-e: the property's timezone, the probe's first day, the range formula, and report × month steps,
// month-major.
func TestPlan(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	plan, err := a.Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob()})
	if err != nil {
		t.Fatal(err)
	}
	if plan.SourceTimezone != "Europe/Brussels" || plan.RangeStart != "2026-01-05" || plan.RangeEnd != "2026-03-09" {
		t.Fatalf("plan %s → %s in %s", plan.RangeStart, plan.RangeEnd, plan.SourceTimezone)
	}
	if len(plan.Steps) != 3*len(reports) {
		t.Fatalf("%d steps", len(plan.Steps))
	}
	for i, st := range plan.Steps {
		month := []string{"2026-01", "2026-02", "2026-03"}[i/len(reports)]
		if st.Report != reports[i%len(reports)].name || !strings.HasPrefix(st.Start, month) || !strings.HasPrefix(st.End, month) {
			t.Fatalf("step %d = %+v: not month-major", i, st)
		}
	}
	if plan.Steps[0].Start != "2026-01-05" || plan.Steps[len(plan.Steps)-1].End != "2026-03-09" {
		t.Fatalf("the steps do not cover the range: %+v … %+v", plan.Steps[0], plan.Steps[len(plan.Steps)-1])
	}
	// * checkCompatibility, once per report shape, each with the import's filter.
	compat := f.calls(":checkCompatibility")
	if len(compat) != len(reports) {
		t.Fatalf("%d compatibility checks for %d shapes", len(compat), len(reports))
	}
	for _, c := range compat {
		assertImportFilter(t, c.Body["dimensionFilter"], true)
		if c.Body["compatibilityFilter"] != "INCOMPATIBLE" {
			t.Fatalf("compatibility asked %v", c.Body["compatibilityFilter"])
		}
	}
	// * The probes: yearMonth from createTime (20 Dec 2025) less the Measurement Protocol's 72 h
	// * backdating window (17 Dec: data can predate a property, measured 30-09-2026) → yesterday,
	// * then date over January.
	probes := f.calls(":runReport")
	if len(probes) != 2 {
		t.Fatalf("%d probes", len(probes))
	}
	if dr := probes[0].Body["dateRanges"].([]any)[0].(map[string]any); dr["startDate"] != "2025-12-17" || dr["endDate"] != "2026-03-09" {
		t.Fatalf("the month probe covered %v", dr)
	}
	if dr := probes[1].Body["dateRanges"].([]any)[0].(map[string]any); dr["startDate"] != "2026-01-01" || dr["endDate"] != "2026-01-31" {
		t.Fatalf("the day probe covered %v", dr)
	}
}

func TestPlanRangeFormula(t *testing.T) {
	t.Run("the day before Pulse's first counted pageview ends it", func(t *testing.T) {
		a := newFakeGoogle(t).adapter(allCollecting())
		native := time.Date(2026, 2, 10, 0, 30, 0, 0, time.UTC) // 01:30 in Brussels, still 10 February
		plan, err := a.Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob(), NativeStartAt: &native})
		if err != nil || plan.RangeEnd != "2026-02-09" {
			t.Fatalf("%+v %v", plan, err)
		}
	})
	t.Run("the history floor starts it", func(t *testing.T) {
		a := newFakeGoogle(t).adapter(allCollecting())
		plan, err := a.Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob(), HistoryFloor: "2026-02-15"})
		if err != nil || plan.RangeStart != "2026-02-15" {
			t.Fatalf("%+v %v", plan, err)
		}
	})
	t.Run("no data is no_data_in_range", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.setReport("yearMonth|sessions,screenPageViews", "report_probe_empty.json")
		_, err := f.adapter(allCollecting()).Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob()})
		if terminalCode(err) != dataimport.CodeNoDataInRange {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a sampled probe never moves the start later", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.setReport("yearMonth|sessions,screenPageViews", "report_probe_sampled.json") // first row: February
		plan, err := f.adapter(allCollecting()).Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob()})
		if err != nil || plan.RangeStart != "2025-12-17" { // createTime less the backdating window
			t.Fatalf("%+v %v", plan, err)
		}
	})
}

func TestPlanRefusals(t *testing.T) {
	t.Run("an incompatible report shape is refused on the confirm screen, named", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.compat = "compat_incompatible.json"
		_, err := f.adapter(allCollecting()).Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob()})
		// * The fixture also carries the fields Google lists as merely not addable (defaultChannelGroup,
		// * the cm360* family, …): the detail names only the field a shape uses.
		if terminalCode(err) != CodeReportIncompatible || dataimport.DetailOf(err) != "Incompatible with this property: landingPage" {
			t.Fatalf("err = %v (detail %q)", err, dataimport.DetailOf(err))
		}
	})
	t.Run("an incompatible filter field is refused, named", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.compat = "compat_filter_incompatible.json"
		_, err := f.adapter(allCollecting()).Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob()})
		if terminalCode(err) != CodeReportIncompatible || dataimport.DetailOf(err) != "Incompatible with this property: hostName" {
			t.Fatalf("err = %v (detail %q)", err, dataimport.DetailOf(err))
		}
	})
	t.Run("fields Google lists as not addable do not refuse a compatible request", func(t *testing.T) {
		// * compat_ok.json is our own property's real answer (30-09-2026): 123 INCOMPATIBLE entries,
		// * none of them a field Pulse asks for. Before this was understood, every property was refused.
		f := newFakeGoogle(t)
		if _, err := f.adapter(allCollecting()).Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob()}); err != nil {
			t.Fatalf("err = %v (detail %q)", err, dataimport.DetailOf(err))
		}
	})
	t.Run("a property with no web stream is no_web_stream", func(t *testing.T) {
		f := newFakeGoogle(t)
		job := selectedJob()
		job.PropertyID, job.Options = "properties/222000222", nil
		a := f.adapter(allCollecting())
		_, err := a.ListHostnames(context.Background(), job, "2026-01-01", "2026-01-31")
		if terminalCode(err) != dataimport.CodeNoWebStream {
			t.Fatalf("err = %v", err)
		}
	})
}

// assertImportFilter checks a request's dimensionFilter is the import's: platform == web AND streamId IN
// the chosen streams AND (once chosen) hostName IN the chosen hostnames.
func assertImportFilter(t *testing.T, raw any, withHosts bool) {
	t.Helper()
	b, _ := json.Marshal(raw)
	s := string(b)
	for _, want := range []string{
		`{"filter":{"fieldName":"platform","stringFilter":{"caseSensitive":true,"matchType":"EXACT","value":"web"}}}`,
		`{"filter":{"fieldName":"streamId","inListFilter":{"values":["11223344"]}}}`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("the filter %s lacks %s", s, want)
		}
	}
	hosts := `{"filter":{"fieldName":"hostName","inListFilter":{"values":["site.example","www.site.example"]}}}`
	if withHosts != strings.Contains(s, hosts) {
		t.Fatalf("the filter %s: hostname condition present = %v, want %v", s, !withHosts, withHosts)
	}
	if !strings.HasPrefix(s, `{"andGroup":`) {
		t.Fatalf("the filter is not an AND: %s", s)
	}
}

// 🔴 M5-f: EVERY runReport a step makes carries the import's filter, orderBys on every dimension, the
// limit, the offset and returnPropertyQuota.
func TestEveryStepRequestIsFilteredOrderedPagedAndAsksForQuota(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	job := selectedJob()
	job.Flags = json.RawMessage(`{"event_map":{"click":"outbound_link"}}`)
	for _, r := range reports {
		f.reset()
		step := dataimport.Step{Report: r.name, Start: "2026-01-05", End: "2026-01-31"}
		if r.name == ReportMonthly {
			step = dataimport.Step{Report: r.name, Start: "2026-01-01", End: "2026-01-31"}
		}
		if _, err := a.FetchStep(context.Background(), job, step, 0); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		calls := f.calls(":runReport")
		if len(calls) == 0 {
			t.Fatalf("%s made no request", r.name)
		}
		for _, c := range calls {
			assertImportFilter(t, c.Body["dimensionFilter"], true)
			var ordered []string
			for _, o := range c.Body["orderBys"].([]any) {
				ordered = append(ordered, o.(map[string]any)["dimension"].(map[string]any)["dimensionName"].(string))
			}
			if !reflect.DeepEqual(ordered, r.dims) {
				t.Fatalf("%s orders by %v, dimensions %v", r.name, ordered, r.dims)
			}
			if c.Body["limit"] != "100000" || c.Body["offset"] != "0" || c.Body["returnPropertyQuota"] != true {
				t.Fatalf("%s: limit %v offset %v quota %v", r.name, c.Body["limit"], c.Body["offset"], c.Body["returnPropertyQuota"])
			}
		}
	}
}

func fetch(t *testing.T, a *Adapter, report string, offset int64) *dataimport.StepResult {
	t.Helper()
	res, err := a.FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: report, Start: "2026-01-05", End: "2026-01-31"}, offset)
	if err != nil {
		t.Fatalf("%s: %v", report, err)
	}
	return res
}

// dimRows is a step's rows of one dimension by key, rows sharing a key summed as the write does
// (foldImportedRows): two source values the vocabulary maps to one Pulse value are one row.
func dimRows(res *dataimport.StepResult, dimension string) map[string]database.ImportedDimension {
	out := map[string]database.ImportedDimension{}
	for _, d := range res.Rows.Dimensions {
		if d.Dimension != dimension {
			continue
		}
		k := d.Date + " " + d.Parent + " " + d.Value
		if prev, ok := out[k]; ok {
			d.Visitors += prev.Visitors
		}
		out[k] = d
	}
	return out
}

func intp(v int) *int { return &v }

// 🔑 M5-g: §3.4's table, row by row, after the pipeline (vocabulary, (not set) → Unknown, the in-app
// collapse, the Direct / Shared Link split).
func TestMapping(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())

	daily := fetch(t, a, ReportDaily, 0).Rows.Daily
	if len(daily) != 3 || !reflect.DeepEqual(daily[0], database.ImportedDaily{Date: "2026-01-05", Visitors: 3, Visits: 3, Pageviews: 7,
		SrcBounces: intp(2), SrcEngagementSeconds: ptr(int64(96))}) {
		t.Fatalf("daily %+v (bounces %v, seconds %v)", daily, *daily[0].SrcBounces, *daily[0].SrcEngagementSeconds)
	}

	pages := dimRows(fetch(t, a, ReportPages, 0), "page")
	// * "/" on two hostnames the same day is ONE row, summed; "(not set)" is no path.
	if p := pages["2026-01-05  /"]; p.Visitors != 3 || p.Pageviews == nil || *p.Pageviews != 5 || p.Visits != nil {
		t.Fatalf("page / %+v", p)
	}
	if _, ok := pages["2026-01-06  /blog"]; !ok || len(pages) != 4 {
		t.Fatalf("pages %v", pages)
	}

	entries := dimRows(fetch(t, a, ReportEntryPages, 0), "entry_page")
	if e := entries["2026-01-06  /blog"]; e.Visitors != 4 || e.Visits == nil || *e.Visits != 5 || e.Pageviews != nil {
		t.Fatalf("entry %+v", e)
	}

	acq := map[string]database.ImportedAcquisition{}
	for _, r := range fetch(t, a, ReportAcquisition, 0).Rows.Acquisition {
		acq[r.Date+" "+r.Referrer+" "+r.SrcMedium] = r
	}
	if _, ok := acq["2026-01-05 Direct (none)"]; ok {
		t.Fatal("the acquisition report's (direct) rows must be the direct report's")
	}
	if g := acq["2026-01-05 google.com organic"]; g.UTMSource != nil || g.UTMMedium != nil || g.SrcChannelGroup != "Organic Search" {
		t.Fatalf("organic google %+v", g)
	}
	if c := acq["2026-01-06 google.com cpc"]; c.UTMMedium == nil || *c.UTMMedium != "cpc" || c.UTMCampaign == nil || *c.UTMCampaign != "brand" {
		t.Fatalf("paid google %+v", c)
	}
	// * A hand-made medium is normalised before the channel classifier reads it.
	if n := acq["2026-01-06 Newsletter e-mail"]; n.UTMMedium == nil || *n.UTMMedium != "email" || n.UTMSource == nil || *n.UTMSource != "newsletter" {
		t.Fatalf("newsletter %+v", n)
	}
	// * Two channel groups of one source/medium/campaign fold into one row.
	if hn := acq["2026-01-06 news.ycombinator.com referral"]; hn.Visits != 2 || hn.Pageviews != 7 {
		t.Fatalf("hn %+v", hn)
	}
	if _, ok := acq["2026-01-07 chatgpt.com referral"]; !ok {
		t.Fatalf("chatgpt missing: %v", acq)
	}
	// * A self-referral is Direct, as native discards one.
	if self := acq["2026-01-07 Direct referral"]; self.Visits != 1 {
		t.Fatalf("self-referral %+v", self)
	}

	direct := map[string]int{}
	for _, r := range fetch(t, a, ReportDirect, 0).Rows.Acquisition {
		direct[r.Date+" "+r.Referrer] += r.Visits
	}
	want := map[string]int{"2026-01-05 Direct": 1, "2026-01-05 Shared Link": 1, "2026-01-06 Shared Link": 1, "2026-01-06 Direct": 1}
	if !reflect.DeepEqual(direct, want) {
		t.Fatalf("direct %v, want %v", direct, want)
	}

	countries := dimRows(fetch(t, a, ReportCountries, 0), "country")
	if _, ok := countries["2026-01-06  Unknown"]; !ok || countries["2026-01-05  US"].Visitors != 2 {
		t.Fatalf("countries %v", countries)
	}
	regions := dimRows(fetch(t, a, ReportRegions, 0), "region")
	if _, ok := regions["2026-01-05 US California"]; !ok {
		t.Fatalf("regions %v", regions)
	}
	if _, ok := regions["2026-01-06 BE Unknown"]; !ok {
		t.Fatalf("regions %v", regions)
	}
	cities := dimRows(fetch(t, a, ReportCities, 0), "city")
	if _, ok := cities["2026-01-06 MV Malé"]; !ok {
		t.Fatalf("cities %v", cities)
	}
	devices := dimRows(fetch(t, a, ReportDevices, 0), "device")
	if d := devices["2026-01-06  desktop"]; d.Visitors != 1 {
		t.Fatalf("devices %v", devices)
	}
	browsers := dimRows(fetch(t, a, ReportBrowsers, 0), "browser")
	// * The named collapse: an in-app WebView lands in its engine's row.
	if browsers["2026-01-05  Safari"].Visitors != 1 || browsers["2026-01-06  Chrome"].Visitors != 2 || browsers["2026-01-06  Unknown"].Visitors != 1 {
		t.Fatalf("browsers %v", browsers)
	}
	oses := dimRows(fetch(t, a, ReportOS, 0), "os")
	if _, ok := oses["2026-01-05  macOS"]; !ok {
		t.Fatalf("os %v", oses)
	}
	langs := dimRows(fetch(t, a, ReportLanguages, 0), "language")
	if _, ok := langs["2026-01-05  en-US"]; !ok {
		t.Fatalf("languages %v", langs)
	}
	screens := dimRows(fetch(t, a, ReportScreens, 0), "screen_resolution")
	if _, ok := screens["2026-01-05  1920x1080"]; !ok {
		t.Fatalf("screens %v", screens)
	}
}

func TestMonthlyIsAFullMonthOnlyForAWholeCalendarMonth(t *testing.T) {
	a := newFakeGoogle(t).adapter(allCollecting())
	for _, c := range []struct {
		start string
		full  bool
	}{{"2026-01-01", true}, {"2026-01-05", false}} {
		res, err := a.FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: ReportMonthly, Start: c.start, End: "2026-01-31"}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Rows.Monthly) != 1 || res.Rows.Monthly[0].Visitors != 11 || res.Rows.Monthly[0].FullMonth != c.full {
			t.Fatalf("%s: %+v", c.start, res.Rows.Monthly)
		}
	}
}

// 🔑 A page ends at a day boundary: the core REPLACES a key a later page repeats, so no day's rows may
// straddle two pages.
func TestPagingEndsEachPageAtADayBoundary(t *testing.T) {
	f := newFakeGoogle(t)
	f.setReport(key(ReportPages), "report_pages_paged.json") // 3 days × 3 paths
	a := f.adapter(allCollecting())
	a.pageLimit = 4
	var days []string
	offset := int64(0)
	for i := 0; ; i++ {
		res := fetch(t, a, ReportPages, offset)
		seen := map[string]bool{}
		for _, d := range res.Rows.Dimensions {
			seen[d.Date] = true
		}
		if len(seen) != 1 || res.Returned != 3 {
			t.Fatalf("page %d holds days %v, returned %d", i, seen, res.Returned)
		}
		for d := range seen {
			days = append(days, d)
		}
		offset += res.Returned
		if res.Exhausted {
			break
		}
		if i > 5 {
			t.Fatal("the pages never ended")
		}
	}
	if !reflect.DeepEqual(days, []string{"2026-01-05", "2026-01-06", "2026-01-07"}) {
		t.Fatalf("days %v", days)
	}
	for i, c := range f.calls(":runReport") {
		if c.Body["offset"] != []string{"0", "3", "6"}[i] || c.Body["limit"] != "4" {
			t.Fatalf("call %d: offset %v limit %v", i, c.Body["offset"], c.Body["limit"])
		}
	}
}

func TestADayLargerThanAPageIsReadWhole(t *testing.T) {
	f := newFakeGoogle(t)
	f.setReport(key(ReportPages), "report_pages_bigday.json") // 7 rows of one day, then one of the next
	a := f.adapter(allCollecting())
	a.pageLimit = 4
	res := fetch(t, a, ReportPages, 0)
	if res.Returned != 7 || res.Exhausted || len(res.Rows.Dimensions) != 7 {
		t.Fatalf("returned %d exhausted %v rows %d", res.Returned, res.Exhausted, len(res.Rows.Dimensions))
	}
	res = fetch(t, a, ReportPages, 7)
	if res.Returned != 1 || !res.Exhausted || res.Rows.Dimensions[0].Date != "2026-01-06" {
		t.Fatalf("%+v", res)
	}
}

// 🔑 A sampled chunk splits into weeks, a week into days; a day still sampled is kept and flagged.
func TestSampledChunksSplit(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	f.answer(ReportDaily, 200, "report_sampled.json")
	res := fetch(t, a, ReportDaily, 0)
	var weeks []string
	for _, s := range res.Split {
		weeks = append(weeks, s.Start+"/"+s.End)
		if s.Report != ReportDaily {
			t.Fatalf("split into %s", s.Report)
		}
	}
	if !reflect.DeepEqual(weeks, []string{"2026-01-05/2026-01-11", "2026-01-12/2026-01-18", "2026-01-19/2026-01-25", "2026-01-26/2026-01-31"}) {
		t.Fatalf("weeks %v", weeks)
	}
	f.answer(ReportDaily, 200, "report_sampled.json")
	res, err := a.FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: ReportDaily, Start: "2026-01-05", End: "2026-01-11"}, 0)
	if err != nil || len(res.Split) != 7 || res.Split[6].Start != "2026-01-11" || res.Split[6].End != "2026-01-11" {
		t.Fatalf("a week: %+v %v", res, err)
	}
	f.answer(ReportDaily, 200, "report_sampled.json")
	res, err = a.FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: ReportDaily, Start: "2026-01-05", End: "2026-01-05"}, 0)
	if err != nil || len(res.Split) != 0 || !res.Flags[FlagSampled] || len(res.Rows.Daily) != 1 {
		t.Fatalf("a day: %+v %v", res, err)
	}
}

// 🔑 M5-f: thresholding is NEW here and is recorded, never summed around; (other) folding too.
func TestThresholdingAndOtherRowAreRecorded(t *testing.T) {
	f := newFakeGoogle(t)
	f.answer(ReportCountries, 200, "report_flagged.json")
	res := fetch(t, f.adapter(allCollecting()), ReportCountries, 0)
	if !res.Flags[FlagThresholded] || !res.Flags[FlagOtherRow] {
		t.Fatalf("flags %v", res.Flags)
	}
	if _, ok := dimRows(res, "country")["2026-01-05  (other)"]; !ok {
		t.Fatalf("(other) is kept as its own row: %v", res.Rows.Dimensions)
	}
	clean := fetch(t, f.adapter(allCollecting()), ReportCountries, 0)
	if len(clean.Flags) != 0 {
		t.Fatalf("an unflagged answer raised %v", clean.Flags)
	}
}

func TestQuota(t *testing.T) {
	pacific, _ := time.LoadLocation("America/Los_Angeles")
	t.Run("a 429 on the hourly quota waits to the top of the next hour", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.answer(ReportDaily, 429, "error_quota_hour.json")
		_, err := f.adapter(allCollecting()).FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: ReportDaily, Start: "2026-01-05", End: "2026-01-31"}, 0)
		var we *dataimport.WaitError
		if !errors.As(err, &we) || !we.Until.Equal(time.Date(2026, 3, 10, 11, 0, 0, 0, time.UTC)) || we.Reason != dataimport.CodeQuotaWaiting {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the daily quota waits to the next Pacific midnight", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.answer(ReportDaily, 429, "error_quota_day.json")
		_, err := f.adapter(allCollecting()).FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: ReportDaily, Start: "2026-01-05", End: "2026-01-31"}, 0)
		var we *dataimport.WaitError
		if !errors.As(err, &we) || !we.Until.Equal(time.Date(2026, 3, 11, 0, 0, 0, 0, pacific)) {
			t.Fatalf("err = %v", err)
		}
	})
	for name, fixture := range map[string]string{"the property's hourly quota": "report_quota_low.json", "the project's share": "report_quota_project_low.json"} {
		t.Run(name+" under its floor keeps the page, then pauses", func(t *testing.T) {
			f := newFakeGoogle(t)
			a := f.adapter(allCollecting())
			f.answer(ReportDaily, 200, fixture)
			if res := fetch(t, a, ReportDaily, 0); len(res.Rows.Daily) != 1 {
				t.Fatalf("the page before the pause was lost: %+v", res)
			}
			f.reset()
			_, err := a.FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: ReportPages, Start: "2026-01-05", End: "2026-01-31"}, 0)
			var we *dataimport.WaitError
			if !errors.As(err, &we) || !we.Until.Equal(time.Date(2026, 3, 10, 11, 0, 0, 0, time.UTC)) {
				t.Fatalf("err = %v", err)
			}
			if n := len(f.calls(":runReport")); n != 0 {
				t.Fatalf("a paused property was asked %d more times", n)
			}
			a.now = func() time.Time { return testNow.Add(time.Hour) }
			if _, err := a.FetchStep(context.Background(), selectedJob(), dataimport.Step{Report: ReportPages, Start: "2026-01-05", End: "2026-01-31"}, 0); err != nil {
				t.Fatalf("after the hour: %v", err)
			}
		})
	}
}

func TestErrorsAreSortedForTheWorker(t *testing.T) {
	step := dataimport.Step{Report: ReportDaily, Start: "2026-01-05", End: "2026-01-31"}
	t.Run("the user-metrics 403", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.answer(ReportDaily, 403, "error_user_metrics.json")
		_, err := f.adapter(allCollecting()).FetchStep(context.Background(), selectedJob(), step, 0)
		if terminalCode(err) != dataimport.CodeUserMetricsDisabled {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a permission 403 needs a reconnect", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.answer(ReportDaily, 403, "error_permission.json")
		_, err := f.adapter(allCollecting()).FetchStep(context.Background(), selectedJob(), step, 0)
		if terminalCode(err) != dataimport.CodeReconnectRequired {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a 5xx is transient", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.answer(ReportDaily, 500, "error_internal.json")
		_, err := f.adapter(allCollecting()).FetchStep(context.Background(), selectedJob(), step, 0)
		var we *dataimport.WaitError
		if err == nil || terminalCode(err) != "" || errors.As(err, &we) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("invalid_grant on the refresh is reconnect_required, never retried", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.refresh, f.refreshStatus = "invalid_grant.json", 400
		job := selectedJob()
		job.Credential, _ = json.Marshal(credential{RefreshToken: "1//dead", AccessToken: "ya29.old", Expiry: testNow.Add(time.Minute)})
		_, err := f.adapter(allCollecting()).FetchStep(context.Background(), job, step, 0)
		if terminalCode(err) != dataimport.CodeReconnectRequired {
			t.Fatalf("err = %v", err)
		}
		if n := len(f.calls(":runReport")); n != 0 {
			t.Fatalf("%d reports were run with a dead grant", n)
		}
	})
	t.Run("a 401 refreshes once and retries", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.answer(ReportDaily, 401, "error_unauthenticated.json")
		res, err := f.adapter(allCollecting()).FetchStep(context.Background(), selectedJob(), step, 0)
		if err != nil || len(res.Rows.Daily) != 3 || res.Credential == nil {
			t.Fatalf("%+v %v", res, err)
		}
		calls := f.calls(":runReport")
		if len(calls) != 2 || calls[0].Auth != "Bearer ya29.fresh" || calls[1].Auth != "Bearer ya29.refreshed-in-adapter" {
			t.Fatalf("calls %+v", calls)
		}
	})
	t.Run("a second 401 is reconnect_required", func(t *testing.T) {
		f := newFakeGoogle(t)
		f.answer(ReportDaily, 401, "error_unauthenticated.json")
		f.answer(ReportDaily, 401, "error_unauthenticated.json")
		_, err := f.adapter(allCollecting()).FetchStep(context.Background(), selectedJob(), step, 0)
		if terminalCode(err) != dataimport.CodeReconnectRequired {
			t.Fatalf("err = %v", err)
		}
	})
}

// 🔑 M5-f: the access token is refreshed when under 5 minutes are left, before the request, and the
// refreshed credential is handed back to be resealed; a fresh one is not refreshed.
func TestTheAccessTokenIsRefreshedNearExpiry(t *testing.T) {
	step := dataimport.Step{Report: ReportDaily, Start: "2026-01-05", End: "2026-01-31"}
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	job := selectedJob()
	job.Credential, _ = json.Marshal(credential{RefreshToken: "1//refresh", AccessToken: "ya29.old", Expiry: testNow.Add(4 * time.Minute)})
	res, err := a.FetchStep(context.Background(), job, step, 0)
	if err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(":runReport"); len(calls) != 1 || calls[0].Auth != "Bearer ya29.refreshed-in-adapter" {
		t.Fatalf("calls %+v", calls)
	}
	var c credential
	if err := json.Unmarshal(res.Credential, &c); err != nil || c.RefreshToken != "1//refresh" || c.AccessToken != "ya29.refreshed-in-adapter" {
		t.Fatalf("resealed %+v %v", c, err)
	}
	f.reset()
	res, err = a.FetchStep(context.Background(), selectedJob(), step, 0) // an hour left
	if err != nil || res.Credential != nil || len(f.calls("/oauth/token")) != 0 {
		t.Fatalf("a fresh token was refreshed: %+v %v", res, err)
	}
}

func TestAReportTheSiteDoesNotCollectIsNotFetched(t *testing.T) {
	f := newFakeGoogle(t)
	sites := allCollecting()
	sites.site.CollectGeoData = "country"
	res := fetch(t, f.adapter(sites), ReportRegions, 0)
	if !res.Exhausted || len(f.calls(":runReport")) != 0 {
		t.Fatalf("regions fetched for a site that keeps countries only: %+v", res)
	}
	if res = fetch(t, f.adapter(sites), ReportCountries, 0); len(res.Rows.Dimensions) == 0 {
		t.Fatal("countries were not fetched")
	}
}

// 🔑 M5-h: the four housekeeping events are never listed and never imported; the map names the rest.
func TestEvents(t *testing.T) {
	f := newFakeGoogle(t)
	a := f.adapter(allCollecting())
	events, err := a.ListEventNames(context.Background(), selectedJob(), "2026-01-05", "2026-03-09")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range events {
		names = append(names, e.SourceName)
	}
	if !reflect.DeepEqual(names, []string{"click", "file_download", "sign_up", "Sign_Up"}) {
		t.Fatalf("listed %v", names)
	}
	preview := f.calls(":runReport")[0].Body
	b, _ := json.Marshal(preview["dimensionFilter"])
	if !strings.Contains(string(b), `{"notExpression":{"filter":{"fieldName":"eventName","inListFilter":{"caseSensitive":true,"values":["page_view","session_start","first_visit","user_engagement"]}}}}`) {
		t.Fatalf("the preview does not exclude housekeeping: %s", b)
	}

	job := selectedJob()
	job.Flags = json.RawMessage(`{"event_map":{"click":"outbound_link","file_download":"file_download","sign_up":"sign_up","Sign_Up":"sign_up"}}`)
	res, err := a.FetchStep(context.Background(), job, dataimport.Step{Report: ReportEvents, Start: "2026-01-05", End: "2026-01-31"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]database.ImportedEvent{}
	for _, e := range res.Rows.Events {
		got[e.Date+" "+e.SourceName] = e
	}
	if e := got["2026-01-05 click"]; e.Name != "outbound_link" || e.Count != 4 || e.Visitors == nil || *e.Visitors != 2 {
		t.Fatalf("click %+v", e)
	}
	if got["2026-01-05 Sign_Up"].Name != "sign_up" || got["2026-01-05 sign_up"].Name != "sign_up" {
		t.Fatalf("case-sensitive names: %+v", got)
	}
	if _, ok := got["2026-01-05 page_view"]; ok {
		t.Fatal("page_view was imported")
	}
	// * Every other name of 5 January is mapped: a housekeeping event must not reach (other) either.
	if o, ok := got["2026-01-05 (other)"]; ok {
		t.Fatalf("a housekeeping event was folded into (other): %+v", o)
	}
	// * A name first seen after the confirm, and GA4's own (other), join the day's (other).
	if o := got["2026-01-06 (other)"]; o.Name != "(other)" || o.Count != 12 {
		t.Fatalf("(other) %+v", o)
	}
	b, _ = json.Marshal(f.calls(":runReport")[1].Body["dimensionFilter"])
	if !strings.Contains(string(b), `"notExpression"`) {
		t.Fatalf("the events step does not exclude housekeeping: %s", b)
	}

	f.reset()
	if res := fetch(t, a, ReportEvents, 0); !res.Exhausted || len(f.calls(":runReport")) != 0 {
		t.Fatal("an import with no event map read events")
	}
}

func TestListHostnames(t *testing.T) {
	f := newFakeGoogle(t)
	job := selectedJob()
	job.Options = json.RawMessage(`{"google_sub":"1"}`) // before the customer chose: every web stream, no hostname condition
	rep, err := f.adapter(allCollecting()).ListHostnames(context.Background(), job, "2026-01-05", "2026-03-09")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 1000 || len(rep.Hosts) != 4 || rep.Hosts[0] != (dataimport.HostnameShare{Host: "www.site.example", Pageviews: 800}) {
		t.Fatalf("%+v", rep)
	}
	body := f.calls(":runReport")[0].Body
	assertImportFilter(t, body["dimensionFilter"], false)
	if aggs, _ := body["metricAggregations"].([]any); len(aggs) != 1 || aggs[0] != "TOTAL" {
		t.Fatalf("metricAggregations %v", body["metricAggregations"])
	}
}

func TestEncodeCredentialNeedsARefreshToken(t *testing.T) {
	if _, err := EncodeCredential(nil, "sub"); err == nil {
		t.Fatal("nil")
	}
}

// 🔑 The confirm screen's "In the property" totals (state 5A): ONE runReport over the range with the
// import's filter — visitors, visits and pageviews from Google's own totals row (deduplicated), events
// summed over the non-housekeeping names, so the figure is what the import can bring.
func TestPreviewTotals(t *testing.T) {
	f := newFakeGoogle(t)
	f.setReport("eventName|totalUsers,sessions,screenPageViews,eventCount", "report_plan_totals.json")
	got, err := f.adapter(allCollecting()).PreviewTotals(context.Background(), selectedJob(), "2026-01-05", "2026-03-09")
	if err != nil {
		t.Fatal(err)
	}
	if *got != (dataimport.PreviewTotals{Visitors: 250, Visits: 300, Pageviews: 700, Events: 52}) {
		t.Fatalf("totals %+v", got)
	}
	calls := f.calls(":runReport")
	if len(calls) != 1 {
		t.Fatalf("%d requests, want ONE", len(calls))
	}
	body := calls[0].Body
	assertImportFilter(t, body["dimensionFilter"], true)
	if dr := body["dateRanges"].([]any)[0].(map[string]any); dr["startDate"] != "2026-01-05" || dr["endDate"] != "2026-03-09" {
		t.Fatalf("range %v", dr)
	}
	if aggs, _ := body["metricAggregations"].([]any); len(aggs) != 1 || aggs[0] != "TOTAL" {
		t.Fatalf("metricAggregations %v", body["metricAggregations"])
	}
}

// Plan says when the history window's floor CUT the range short (the confirm screen's history-window
// sentence): data exists before the floor.
func TestPlanRecordsWhetherTheHistoryFloorClippedIt(t *testing.T) {
	for _, c := range []struct {
		floor   string
		start   string
		clipped bool
	}{{"", "2026-01-05", false}, {"2026-02-15", "2026-02-15", true}, {"2025-06-01", "2026-01-05", false}, {"2026-01-05", "2026-01-05", false}, {"2026-01-06", "2026-01-06", true}} {
		a := newFakeGoogle(t).adapter(allCollecting())
		plan, err := a.Plan(context.Background(), dataimport.PlanRequest{Job: selectedJob(), HistoryFloor: c.floor})
		if err != nil || plan.RangeStart != c.start || plan.HistoryClipped != c.clipped {
			t.Errorf("floor %q: %+v %v, want start %s clipped %v", c.floor, plan, err, c.start, c.clipped)
		}
	}
}
