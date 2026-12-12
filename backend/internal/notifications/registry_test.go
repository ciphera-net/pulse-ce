package notifications

import (
	"encoding/json"
	"testing"
)

func TestValidatePayload_Accept(t *testing.T) {
	p := json.RawMessage(`{"invoice_id":"abc-123","amount":4700,"currency":"EUR","error_code":"insufficient_funds","retry_at":"2026-04-19T00:00:00Z"}`)
	if err := ValidatePayload(BillingPaymentFailed, p); err != nil {
		t.Errorf("valid payload rejected: %v", err)
	}
}

func TestValidatePayload_RejectEmailField(t *testing.T) {
	p := json.RawMessage(`{"invoice_id":"abc","amount":100,"currency":"EUR","error_code":"x","retry_at":"2026-04-19T00:00:00Z","email":"alice@example.com"}`)
	if err := ValidatePayload(BillingPaymentFailed, p); err == nil {
		t.Error("expected validation error for unknown field 'email'")
	}
}

func TestValidatePayload_RejectUnknownType(t *testing.T) {
	p := json.RawMessage(`{}`)
	if err := ValidatePayload(NotificationType("bogus_type"), p); err == nil {
		t.Error("expected error for unknown type")
	}
}

func TestValidatePayload_RejectMissingRequired(t *testing.T) {
	p := json.RawMessage(`{"amount":100}`)
	if err := ValidatePayload(BillingPaymentFailed, p); err == nil {
		t.Error("expected error for missing required fields")
	}
}

// TestValidatePayload_SiteMoments: the best-day and milestone payloads are closed objects, so a key Iris does not know
// fails here before it reaches it, and the best day's optional top source is accepted present and absent.
func TestValidatePayload_SiteMoments(t *testing.T) {
	best := `"site_id":"s1","domain":"a.example","day":"2026-11-26","visitors":412,"previous_record":380,` +
		`"previous_record_day":"2026-09-03","first_day":"2026-09-01"`
	for name, payload := range map[string]string{
		"no top source":  `{` + best + `}`,
		"its top source": `{` + best + `,"top_source":"Hacker News","top_source_visitors":260}`,
	} {
		if err := ValidatePayload(SiteBestDay, json.RawMessage(payload)); err != nil {
			t.Errorf("%s: a valid best-day payload was rejected: %v", name, err)
		}
	}
	if err := ValidatePayload(SiteBestDay, json.RawMessage(`{`+best+`,"share":0.6}`)); err == nil {
		t.Error("a best day with an unknown key was accepted")
	}
	mile := `"site_id":"s1","domain":"a.example","mark":1000,"reached_on":"2026-11-25","first_day":"2026-09-01"`
	if err := ValidatePayload(SiteVisitMilestone, json.RawMessage(`{`+mile+`}`)); err != nil {
		t.Errorf("a valid milestone payload was rejected: %v", err)
	}
	if err := ValidatePayload(SiteVisitMilestone, json.RawMessage(`{`+mile+`,"event":"sign-up"}`)); err == nil {
		t.Error("a milestone with an event (visitors only) was accepted")
	}
}

// TestValidatePayload_SummaryDaily: the daily summary's payload carries its day and the weekly's site items, and Iris's
// schema is a closed object, so the weekly's keys, a line key the day does not carry and a missing key fail here
// before they reach it.
func TestValidatePayload_SummaryDaily(t *testing.T) {
	site := `"site_id":"s1","domain":"a.example","url":"https://pulse.example/sites/s1","visitors":10,"visitors_previous":8,` +
		`"pageviews":20,"pageviews_previous":21,"top_pages":["/"],"top_sources":[{"label":"Direct","kind":"direct","domain":"","visitors":4}]`
	wrap := func(top, site string) string {
		return `{` + top + `,"sites":[{` + site + `}],"more_sites":0,"dashboard_url":"https://pulse.example/sites"}`
	}
	if err := ValidatePayload(SummaryDaily, json.RawMessage(wrap(`"day":"2026-11-25"`, site))); err != nil {
		t.Errorf("a valid daily payload was rejected: %v", err)
	}
	for name, payload := range map[string]string{
		"the weekly's keys":      wrap(`"week_start":"2026-11-23","week_end":"2026-11-29"`, site),
		"a weekly line":          wrap(`"day":"2026-11-25"`, site+`,"automated_kept_out":3`),
		"no day":                 `{"sites":[],"more_sites":0,"dashboard_url":"x"}`,
		"an extra top-level key": `{"day":"2026-11-25","sites":[],"more_sites":0,"dashboard_url":"x","workspace":"Acme"}`,
	} {
		if err := ValidatePayload(SummaryDaily, json.RawMessage(payload)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestValidatePayload_SummaryYearly: the yearly summary's payload carries the year's first and last day and no
// comparison keys, and Iris's schema is a closed object, so the monthly's keys, a *_previous key and a missing key
// fail here before they reach it. The two optional site facts are accepted when present and when absent.
func TestValidatePayload_SummaryYearly(t *testing.T) {
	base := `"site_id":"s1","domain":"a.example","url":"https://pulse.example/sites/s1","visitors":10,"pageviews":20,` +
		`"top_pages":["/"],"top_sources":[{"label":"Direct","kind":"direct","domain":"","visitors":4}]`
	wrap := func(site string) string {
		return `{"year_start":"2026-01-01","year_end":"2026-12-31","sites":[{` + site + `}],"more_sites":0,"dashboard_url":"https://pulse.example/sites"}`
	}
	for name, site := range map[string]string{
		"no optional facts": base,
		"both facts":        base + `,"first_day":"2026-11-04","busiest_month":{"month":"2026-12-01","visitors":7}`,
	} {
		if err := ValidatePayload(SummaryYearly, json.RawMessage(wrap(site))); err != nil {
			t.Errorf("%s: a valid yearly payload was rejected: %v", name, err)
		}
	}
	monthly := `{"month_start":"2026-10-01","month_end":"2026-10-31","sites":[],"more_sites":0,"dashboard_url":"x"}`
	for name, payload := range map[string]string{
		"the monthly's keys":     monthly,
		"a previous-year key":    wrap(base + `,"visitors_previous":3`),
		"an extra top-level key": `{"year_start":"2026-01-01","year_end":"2026-12-31","sites":[],"more_sites":0,"dashboard_url":"x","workspace":"Acme"}`,
		"no year_end":            `{"year_start":"2026-01-01","sites":[],"more_sites":0,"dashboard_url":"x"}`,
	} {
		if err := ValidatePayload(SummaryYearly, json.RawMessage(payload)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidatePayload(SummaryMonthly, json.RawMessage(wrap(base))); err == nil {
		t.Error("the monthly summary accepted a yearly payload")
	}
}

// TestValidatePayload_SummaryMonthly: the monthly summary's payload is the weekly's with the month's first and last
// day, and Iris's schema is a closed object, so the weekly's week keys, a missing key and an extra one all fail here
// before they reach it.
func TestValidatePayload_SummaryMonthly(t *testing.T) {
	site := `{"site_id":"s1","domain":"a.example","url":"https://pulse.example/sites/s1","visitors":10,"visitors_previous":8,` +
		`"pageviews":20,"pageviews_previous":16,"top_pages":["/"],"top_sources":[{"label":"Direct","kind":"direct","domain":"","visitors":4}]}`
	good := `{"month_start":"2026-10-01","month_end":"2026-10-31","sites":[` + site + `],"more_sites":0,"dashboard_url":"https://pulse.example/sites"}`
	if err := ValidatePayload(SummaryMonthly, json.RawMessage(good)); err != nil {
		t.Fatalf("a valid monthly payload was rejected: %v", err)
	}
	weekly := `{"week_start":"2026-10-26","week_end":"2026-11-01","sites":[` + site + `],"more_sites":0,"dashboard_url":"https://pulse.example/sites"}`
	for name, payload := range map[string]string{
		"the weekly's keys": weekly,
		"an extra key":      `{"month_start":"2026-10-01","month_end":"2026-10-31","sites":[],"more_sites":0,"dashboard_url":"x","workspace":"Acme"}`,
		"no month_end":      `{"month_start":"2026-10-01","sites":[],"more_sites":0,"dashboard_url":"x"}`,
	} {
		if err := ValidatePayload(SummaryMonthly, json.RawMessage(payload)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidatePayload(SummaryWeekly, json.RawMessage(good)); err == nil {
		t.Error("the weekly summary accepted a monthly payload")
	}
}

// TestValidatePayload_PerformanceReport: both report types take pulse.performance_report.v1, a closed object whose every
// key is always present. A first report's previous_checked_on and previous_scores are null, a later report's are set,
// an unmeasured score or timing is null, and a fix carries one estimate with the other null. A key Iris does not know
// (at the top, inside a device or inside a fix) and a missing top-level key fail here before they reach Iris. (A
// missing NESTED key is Iris's schema to refuse: ValidatePayload counts the top level only. The producer's structs
// carry no omitempty, so it always sends every key.)
//
// MUTATION CHECK: give previous_scores `omitempty` and the first report (its null) is refused while a payload without
// the key is accepted.
func TestValidatePayload_PerformanceReport(t *testing.T) {
	scores := `{"phone":{"performance":72,"accessibility":88,"best_practices":96,"seo":null},` +
		`"computer":{"performance":91,"accessibility":88,"best_practices":96,"seo":92}}`
	timings := `{"phone":{"fcp_ms":1600,"lcp_ms":3100,"tbt_ms":240,"cls":0.04,"si_ms":3000},` +
		`"computer":{"fcp_ms":500,"lcp_ms":null,"tbt_ms":30,"cls":0.02,"si_ms":900}}`
	fixes := `[{"title":"Avoid multiple page redirects","savings_ms":800,"savings_bytes":null},` +
		`{"title":"Improve image delivery","savings_ms":null,"savings_bytes":872448}]`
	head := `"site_id":"s1","domain":"a.example","frequency":"weekly","checked_on":"2026-12-09"`
	first := `{` + head + `,"previous_checked_on":null,"scores":` + scores + `,"previous_scores":null,"timings":` + timings +
		`,"fixes":` + fixes + `}`
	later := `{` + head + `,"previous_checked_on":"2026-12-02","scores":` + scores + `,"previous_scores":` + scores +
		`,"timings":` + timings + `,"fixes":[]}`
	for _, typ := range []NotificationType{SitePerformanceFirstReport, SitePerformanceReport} {
		for name, payload := range map[string]string{"first": first, "later": later} {
			if err := ValidatePayload(typ, json.RawMessage(payload)); err != nil {
				t.Errorf("%s, %s: a valid payload was rejected: %v", typ, name, err)
			}
		}
	}
	for name, payload := range map[string]string{
		"a workspace name": `{` + head + `,"previous_checked_on":null,"scores":` + scores + `,"previous_scores":null,"timings":` +
			timings + `,"fixes":[],"workspace":"Acme"}`,
		"no previous_scores key": `{` + head + `,"previous_checked_on":null,"scores":` + scores + `,"timings":` + timings +
			`,"fixes":[]}`,
		"a device key Iris does not know": `{` + head + `,"previous_checked_on":null,"scores":{"phone":{"performance":72,` +
			`"accessibility":88,"best_practices":96,"seo":92,"pwa":50},"computer":{"performance":91,"accessibility":88,` +
			`"best_practices":96,"seo":92}},"previous_scores":null,"timings":` + timings + `,"fixes":[]}`,
		"a fix with a description": `{` + head + `,"previous_checked_on":null,"scores":` + scores +
			`,"previous_scores":null,"timings":` + timings + `,"fixes":[{"title":"x","savings_ms":1,"savings_bytes":null,` +
			`"description":"y"}]}`,
	} {
		if err := ValidatePayload(SitePerformanceReport, json.RawMessage(payload)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if SitePerformanceFirstReport.Category() != CategorySite || SitePerformanceReport.Category() != CategorySite {
		t.Error("the report emails are Site activity: a member who switched that off gets neither")
	}
}
