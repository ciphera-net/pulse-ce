package ga4

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// The report shapes a plan steps through, one step per shape per month (§3.4's table; names are the
// Data API's own, verified against the live schema 26-09-2026). Region and city are two reports, not
// one: a region's visitors summed over its cities would count a visitor seen in two of them twice.
const (
	ReportDaily       = "daily"
	ReportMonthly     = "monthly"
	ReportPages       = "pages"
	ReportEntryPages  = "entry_pages"
	ReportAcquisition = "acquisition"
	ReportDirect      = "direct"
	ReportCountries   = "countries"
	ReportRegions     = "regions"
	ReportCities      = "cities"
	ReportDevices     = "devices"
	ReportBrowsers    = "browsers"
	ReportOS          = "os"
	ReportLanguages   = "languages"
	ReportScreens     = "screens"
	ReportEvents      = "events"
)

// reportDef is one report shape: its dimensions (the FIRST is the day — or month — a row belongs to,
// which paging trims on), its metrics, the collection setting that gates it ("" for none), an extra
// filter beside the import's own, and whether a sampled chunk of it may be split.
type reportDef struct {
	name       string
	dims       []string
	metrics    []string
	gate       string
	extra      func() *filterExpression
	splittable bool
}

var trafficMetrics = []string{"totalUsers", "sessions", "screenPageViews"}

// housekeepingEvents are GA4's automatically collected bookkeeping events (M5-h): a pageview is Pulse's
// pageview count already, and the other three are session and user bookkeeping, not a customer's
// event. Never listed, never imported.
var housekeepingEvents = []string{"page_view", "session_start", "first_visit", "user_engagement"}

// reports is every shape, in the order a month's steps run.
var reports = []reportDef{
	{name: ReportDaily, dims: []string{"date"}, metrics: []string{"totalUsers", "sessions", "screenPageViews", "engagedSessions", "userEngagementDuration"}, splittable: true},
	{name: ReportMonthly, dims: []string{"yearMonth"}, metrics: []string{"totalUsers"}},
	{name: ReportPages, dims: []string{"date", "hostName", "pagePath"}, metrics: []string{"screenPageViews", "totalUsers"}, gate: "page", splittable: true},
	{name: ReportEntryPages, dims: []string{"date", "landingPage"}, metrics: []string{"sessions", "totalUsers"}, gate: "entry_page", splittable: true},
	{name: ReportAcquisition, dims: []string{"date", "sessionSource", "sessionMedium", "sessionCampaignName", "sessionDefaultChannelGroup"}, metrics: trafficMetrics, gate: "referrer", splittable: true},
	// * Direct vs Shared Link (§3.4): native labels a no-referrer visit Direct only when it lands on
	// * "/", so the (direct) sessions are read again by landing page.
	{name: ReportDirect, dims: []string{"date", "landingPage"}, metrics: trafficMetrics, gate: "referrer", splittable: true,
		extra: func() *filterExpression { return stringEquals("sessionSource", "(direct)") }},
	{name: ReportCountries, dims: []string{"date", "countryId"}, metrics: trafficMetrics, gate: "country", splittable: true},
	{name: ReportRegions, dims: []string{"date", "countryId", "region"}, metrics: trafficMetrics, gate: "region", splittable: true},
	{name: ReportCities, dims: []string{"date", "countryId", "city"}, metrics: trafficMetrics, gate: "city", splittable: true},
	{name: ReportDevices, dims: []string{"date", "deviceCategory"}, metrics: trafficMetrics, gate: "device", splittable: true},
	{name: ReportBrowsers, dims: []string{"date", "browser"}, metrics: trafficMetrics, gate: "browser", splittable: true},
	{name: ReportOS, dims: []string{"date", "operatingSystem"}, metrics: trafficMetrics, gate: "os", splittable: true},
	{name: ReportLanguages, dims: []string{"date", "languageCode"}, metrics: trafficMetrics, gate: "language", splittable: true},
	{name: ReportScreens, dims: []string{"date", "screenResolution"}, metrics: trafficMetrics, gate: "screen_resolution", splittable: true},
	{name: ReportEvents, dims: []string{"date", "eventName"}, metrics: []string{"eventCount", "totalUsers"}, splittable: true,
		extra: func() *filterExpression { return notIn("eventName", housekeepingEvents) }},
}

func reportByName(name string) (reportDef, bool) {
	for _, r := range reports {
		if r.name == name {
			return r, true
		}
	}
	return reportDef{}, false
}

// ---- The Data API's request and response shapes (v1beta, proto3 JSON). ----

type dateRange struct {
	StartDate string `json:"startDate"`
	EndDate   string `json:"endDate"`
}

type named struct {
	Name string `json:"name"`
}

type stringFilter struct {
	MatchType     string `json:"matchType"`
	Value         string `json:"value"`
	CaseSensitive bool   `json:"caseSensitive,omitempty"`
}

type inListFilter struct {
	Values        []string `json:"values"`
	CaseSensitive bool     `json:"caseSensitive,omitempty"`
}

type fieldFilter struct {
	FieldName    string        `json:"fieldName"`
	StringFilter *stringFilter `json:"stringFilter,omitempty"`
	InListFilter *inListFilter `json:"inListFilter,omitempty"`
}

type filterExpressionList struct {
	Expressions []*filterExpression `json:"expressions"`
}

type filterExpression struct {
	AndGroup      *filterExpressionList `json:"andGroup,omitempty"`
	NotExpression *filterExpression     `json:"notExpression,omitempty"`
	Filter        *fieldFilter          `json:"filter,omitempty"`
}

type dimensionOrder struct {
	DimensionName string `json:"dimensionName"`
}

type metricOrder struct {
	MetricName string `json:"metricName"`
}

type orderBy struct {
	Dimension *dimensionOrder `json:"dimension,omitempty"`
	Metric    *metricOrder    `json:"metric,omitempty"`
	Desc      bool            `json:"desc,omitempty"`
}

type runReportRequest struct {
	DateRanges          []dateRange       `json:"dateRanges"`
	Dimensions          []named           `json:"dimensions"`
	Metrics             []named           `json:"metrics"`
	DimensionFilter     *filterExpression `json:"dimensionFilter,omitempty"`
	OrderBys            []orderBy         `json:"orderBys"`
	Limit               string            `json:"limit"`
	Offset              string            `json:"offset"`
	MetricAggregations  []string          `json:"metricAggregations,omitempty"`
	ReturnPropertyQuota bool              `json:"returnPropertyQuota"`
}

type value struct {
	Value string `json:"value"`
}

type reportRow struct {
	DimensionValues []value `json:"dimensionValues"`
	MetricValues    []value `json:"metricValues"`
}

type quotaStatus struct {
	Consumed  int64 `json:"consumed"`
	Remaining int64 `json:"remaining"`
}

type propertyQuota struct {
	TokensPerDay            *quotaStatus `json:"tokensPerDay"`
	TokensPerHour           *quotaStatus `json:"tokensPerHour"`
	TokensPerProjectPerHour *quotaStatus `json:"tokensPerProjectPerHour"`
}

type runReportResponse struct {
	DimensionHeaders []named     `json:"dimensionHeaders"`
	MetricHeaders    []named     `json:"metricHeaders"`
	Rows             []reportRow `json:"rows"`
	Totals           []reportRow `json:"totals"`
	RowCount         int64       `json:"rowCount"`
	Metadata         struct {
		SamplingMetadatas     []map[string]any `json:"samplingMetadatas"`
		DataLossFromOtherRow  bool             `json:"dataLossFromOtherRow"`
		SubjectToThresholding bool             `json:"subjectToThresholding"`
		TimeZone              string           `json:"timeZone"`
	} `json:"metadata"`
	PropertyQuota *propertyQuota `json:"propertyQuota"`
}

// reportRequest is the ONE place a runReport body is built: every dimension ordered (so offset paging
// never rests on an unstated default order), the limit and offset explicit, the property's quota asked
// for (§3.3 step 2).
func reportRequest(from, through string, dims, metrics []string, filter *filterExpression, offset, limit int64) runReportRequest {
	req := runReportRequest{
		DateRanges:          []dateRange{{StartDate: from, EndDate: through}},
		DimensionFilter:     filter,
		Limit:               strconv.FormatInt(limit, 10),
		Offset:              strconv.FormatInt(offset, 10),
		ReturnPropertyQuota: true,
	}
	for _, d := range dims {
		req.Dimensions = append(req.Dimensions, named{Name: d})
		req.OrderBys = append(req.OrderBys, orderBy{Dimension: &dimensionOrder{DimensionName: d}})
	}
	for _, m := range metrics {
		req.Metrics = append(req.Metrics, named{Name: m})
	}
	return req
}

// importFilter is the import's own filter (§3.3 step 2): web only, its streams, and — once the customer
// has chosen them — its hostnames.
type importFilter struct {
	streamIDs []string
	hostnames []string
}

// expression is the filter with a report's own extra condition ANDed on.
func (f importFilter) expression(extra *filterExpression) *filterExpression {
	exprs := []*filterExpression{
		stringEquals("platform", "web"),
		{Filter: &fieldFilter{FieldName: "streamId", InListFilter: &inListFilter{Values: f.streamIDs}}},
	}
	if len(f.hostnames) > 0 {
		exprs = append(exprs, &filterExpression{Filter: &fieldFilter{FieldName: "hostName", InListFilter: &inListFilter{Values: f.hostnames}}})
	}
	if extra != nil {
		exprs = append(exprs, extra)
	}
	return &filterExpression{AndGroup: &filterExpressionList{Expressions: exprs}}
}

// filterFor is the filter an import's options name: its chosen streams and hostnames, or — before the
// customer has chosen (the hostnames and events previews) — every web stream of the property and no
// hostname condition. A property with no web stream is no_web_stream.
func (a *Adapter) filterFor(ctx context.Context, s *session, job dataimport.Job) (importFilter, error) {
	if !propertyIDPattern.MatchString(job.PropertyID) {
		return importFilter{}, errors.New("ga4: the property id is not a property")
	}
	opts := DecodeOptions(job.Options)
	f := importFilter{streamIDs: opts.StreamIDs, hostnames: opts.Hostnames}
	if len(f.streamIDs) == 0 {
		streams, err := a.webStreams(ctx, s, job.PropertyID)
		if err != nil {
			return importFilter{}, err
		}
		for _, st := range streams {
			f.streamIDs = append(f.streamIDs, st.ID)
		}
	}
	if len(f.streamIDs) == 0 {
		return importFilter{}, dataimport.Terminal(dataimport.CodeNoWebStream, errors.New("ga4: the property has no web stream"))
	}
	return f, nil
}

// fieldNames adds every field the expression filters on to into.
func (e *filterExpression) fieldNames(into map[string]bool) {
	if e == nil {
		return
	}
	if e.Filter != nil {
		into[e.Filter.FieldName] = true
	}
	e.NotExpression.fieldNames(into)
	if e.AndGroup != nil {
		for _, x := range e.AndGroup.Expressions {
			x.fieldNames(into)
		}
	}
}

func stringEquals(field, v string) *filterExpression {
	return &filterExpression{Filter: &fieldFilter{FieldName: field, StringFilter: &stringFilter{MatchType: "EXACT", Value: v, CaseSensitive: true}}}
}

func notIn(field string, values []string) *filterExpression {
	return &filterExpression{NotExpression: &filterExpression{Filter: &fieldFilter{FieldName: field,
		InListFilter: &inListFilter{Values: values, CaseSensitive: true}}}}
}

// metricInt reads a metric value (a decimal string; a duration may carry a fraction) as a whole number.
func metricInt(s string) int64 {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return max(n, 0)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || f < 0 {
		return 0
	}
	return int64(math.Round(f))
}

// gaDay is a GA4 date ("20260105") as a day ("2026-01-05"), ok false when it is not one.
func gaDay(s string) (string, bool) {
	if len(s) != 8 || !isDigits(s) {
		return "", false
	}
	return s[:4] + "-" + s[4:6] + "-" + s[6:], true
}

// gaMonth is a GA4 yearMonth ("202601") as its first day ("2026-01-01").
func gaMonth(s string) (string, bool) {
	if len(s) != 6 || !isDigits(s) {
		return "", false
	}
	return s[:4] + "-" + s[4:] + "-01", true
}
