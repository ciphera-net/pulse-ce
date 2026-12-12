package ga4

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// earliestDataDay is the first date the Data API accepts at all: the planner's floor when nothing
// narrower is known.
const earliestDataDay = "2015-08-14"

// mpBackdateWindow is how far in the past the Measurement Protocol accepts an event
// (timestamp_micros): data can predate a property's createTime by this much.
const mpBackdateWindow = 72 * time.Hour

// property is properties.get's answer, the part the planner reads.
type property struct {
	TimeZone     string `json:"timeZone"`
	CreateTime   string `json:"createTime"`
	ServiceLevel string `json:"serviceLevel"`
}

type compatibility struct {
	DimensionCompatibilities []struct {
		DimensionMetadata struct {
			APIName string `json:"apiName"`
		} `json:"dimensionMetadata"`
		Compatibility string `json:"compatibility"`
	} `json:"dimensionCompatibilities"`
	MetricCompatibilities []struct {
		MetricMetadata struct {
			APIName string `json:"apiName"`
		} `json:"metricMetadata"`
		Compatibility string `json:"compatibility"`
	} `json:"metricCompatibilities"`
}

// Plan implements dataimport.Adapter (M5-e), one transaction as built:
//
//  1. properties.get: the reporting timezone, and createTime — a LOWER bound only, less the
//     Measurement Protocol's backdating window (no data exists before that), limiting how far back
//     the probe looks and where a sampled probe may start;
//  2. checkCompatibility for every report shape with the import's filter, so an INVALID_ARGUMENT is
//     refused on the confirm screen (report_incompatible), never mid-import;
//  3. the first day with data: yearMonth over the whole span, then date within the first month. A
//     SAMPLED probe never moves the start later — a sampled zero is not evidence of no data;
//  4. the range (§3.3): start = max(that day, the history floor); end = min(yesterday in the
//     property's timezone, the day before Pulse's first counted pageview);
//  5. steps are report × calendar month, MONTH-MAJOR (every report of January, then February), so a
//     failed import still shows whole months (adapter.go's rule).
func (a *Adapter) Plan(ctx context.Context, req dataimport.PlanRequest) (*dataimport.Plan, error) {
	job := req.Job
	if !propertyIDPattern.MatchString(job.PropertyID) {
		return nil, fmt.Errorf("ga4: %q is not a property id", truncate(job.PropertyID))
	}
	s, err := a.open(job)
	if err != nil {
		return nil, err
	}
	var prop property
	if err := s.call(ctx, http.MethodGet, a.ep.Admin+"/"+job.PropertyID, nil, &prop, adminTimeout); err != nil {
		return nil, classify(err, a.now())
	}
	loc, err := time.LoadLocation(strings.TrimSpace(prop.TimeZone))
	if err != nil || strings.TrimSpace(prop.TimeZone) == "" || prop.TimeZone == "Local" {
		return nil, dataimport.Terminal(CodeBadSourceTimezone, fmt.Errorf("ga4: the property's timezone %q is not one Pulse knows", truncate(prop.TimeZone)))
	}
	f, err := a.filterFor(ctx, s, job)
	if err != nil {
		return nil, classify(err, a.now())
	}

	end := dayIn(a.now(), loc).AddDate(0, 0, -1)
	if req.NativeStartAt != nil {
		if beforeNative := dayIn(*req.NativeStartAt, loc).AddDate(0, 0, -1); beforeNative.Before(end) {
			end = beforeNative
		}
	}
	// * lower is how far back data can exist at all; start is how far back the import may go.
	lower := mustDay(earliestDataDay)
	if created, err := time.Parse(time.RFC3339Nano, prop.CreateTime); err == nil {
		// * Not the creation day itself: the Measurement Protocol accepts events up to 72 h in the
		// * past, so a property holds data from days before it existed (measured on our own
		// * property, 30-09-2026: created 29-09, data on 26-09, 27-09 and 28-09).
		lower = later(lower, dayIn(created.Add(-mpBackdateWindow), loc))
	}
	start := lower
	if req.HistoryFloor != "" {
		floor, err := time.Parse(time.DateOnly, req.HistoryFloor)
		if err != nil {
			return nil, fmt.Errorf("ga4: history floor %q: %w", req.HistoryFloor, err)
		}
		start = later(start, floor)
	}
	noData := dataimport.Terminal(dataimport.CodeNoDataInRange, errors.New("ga4: the property has no data in the importable range"))
	if start.After(end) {
		return nil, noData
	}

	if err := a.checkCompatibility(ctx, s, job.PropertyID, f); err != nil {
		return nil, classify(err, a.now())
	}

	rangeStart, clipped, err := a.firstDay(ctx, s, job.PropertyID, f, lower, start, end)
	if err != nil {
		return nil, classify(err, a.now())
	}
	if rangeStart.IsZero() {
		return nil, noData
	}

	var steps []dataimport.Step
	for m := time.Date(rangeStart.Year(), rangeStart.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(end); m = m.AddDate(0, 1, 0) {
		from, through := later(m, rangeStart).Format(time.DateOnly), earlier(m.AddDate(0, 1, -1), end).Format(time.DateOnly)
		for _, r := range reports {
			steps = append(steps, dataimport.Step{Report: r.name, Start: from, End: through})
		}
	}
	return &dataimport.Plan{
		SourceTimezone: prop.TimeZone,
		RangeStart:     rangeStart.Format(time.DateOnly),
		RangeEnd:       end.Format(time.DateOnly),
		Steps:          steps,
		HistoryClipped: clipped,
	}, nil
}

// checkCompatibility asks Google whether every report shape, with the import's filter, can be run
// against this property; a field the shape uses that Google marks incompatible is
// report_incompatible, naming it.
//
//   - Google's answer is not a verdict on the request: it lists every field of the property's schema
//     and whether it could be ADDED to the request. A compatible request therefore still comes back
//     with a hundred-odd INCOMPATIBLE entries (defaultChannelGroup beside sessionSource, the cm360*,
//     dv360*, item* and cohort* families, …) — measured on our own property, 30-09-2026. Only an
//     entry naming a field the shape itself uses (a dimension, a metric, or a filter field) refuses.
func (a *Adapter) checkCompatibility(ctx context.Context, s *session, propertyID string, f importFilter) error {
	var bad []string
	for _, r := range reports {
		var extra *filterExpression
		if r.extra != nil {
			extra = r.extra()
		}
		filter := f.expression(extra)
		used := map[string]bool{}
		for _, n := range r.dims {
			used[n] = true
		}
		for _, n := range r.metrics {
			used[n] = true
		}
		filter.fieldNames(used)
		body := map[string]any{
			"dimensions": namesOf(r.dims), "metrics": namesOf(r.metrics),
			"dimensionFilter": filter, "compatibilityFilter": "INCOMPATIBLE",
		}
		var out compatibility
		if err := s.call(ctx, http.MethodPost, a.ep.Data+"/"+propertyID+":checkCompatibility", body, &out, adminTimeout); err != nil {
			return err
		}
		for _, d := range out.DimensionCompatibilities {
			if d.Compatibility == "INCOMPATIBLE" && used[d.DimensionMetadata.APIName] {
				bad = append(bad, d.DimensionMetadata.APIName)
			}
		}
		for _, m := range out.MetricCompatibilities {
			if m.Compatibility == "INCOMPATIBLE" && used[m.MetricMetadata.APIName] {
				bad = append(bad, m.MetricMetadata.APIName)
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	names := strings.Join(dedupe(bad), ", ")
	// * The API names are Google's schema words (landingPage, totalUsers): safe to show as the detail.
	return dataimport.Terminal(CodeReportIncompatible, &dataimport.SourceDetail{Text: "Incompatible with this property: " + names})
}

// firstDay is the first day in [start, end] the property counts a session or a pageview (zero when
// none), and whether the property has data BEFORE start (the history window's floor clipped the range).
// The probes look back to lower — the property's creation, less the backdating window — so that the
// second answer costs no call.
func (a *Adapter) firstDay(ctx context.Context, s *session, propertyID string, f importFilter, lower, start, end time.Time) (time.Time, bool, error) {
	months, sampled, err := a.probe(ctx, s, propertyID, f, "yearMonth", lower, end)
	if err != nil {
		return time.Time{}, false, err
	}
	startMonth := start.Format("200601")
	clipped := false
	var candidates []string
	for _, m := range months {
		if m < startMonth {
			clipped = true
		} else {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 0 {
		if sampled {
			return start, clipped, nil
		}
		return time.Time{}, clipped, nil
	}
	first, ok := gaMonth(candidates[0])
	if !ok {
		return time.Time{}, false, fmt.Errorf("ga4: the probe answered the month %q", truncate(candidates[0]))
	}
	month := mustDay(first)
	startOfStartMonth := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC)
	if sampled && month.After(startOfStartMonth) {
		// * A sampled probe's empty months are estimates: never trust one to move the start later.
		month = startOfStartMonth
	}
	from, through := later(month, lower), earlier(month.AddDate(0, 1, -1), end)
	days, daySampled, err := a.probe(ctx, s, propertyID, f, "date", from, through)
	if err != nil {
		return time.Time{}, false, err
	}
	if daySampled {
		return later(month, start), clipped, nil
	}
	for _, v := range days {
		d, ok := gaDay(v)
		if !ok {
			return time.Time{}, false, fmt.Errorf("ga4: the probe answered the day %q", truncate(v))
		}
		day := mustDay(d)
		if day.Before(start) {
			clipped = true
			continue
		}
		return day, clipped, nil
	}
	return later(month, start), clipped, nil
}

// probe is dimension × (sessions, screenPageViews) over [from, through]: the values with any, in
// order, and whether Google sampled the answer.
func (a *Adapter) probe(ctx context.Context, s *session, propertyID string, f importFilter, dimension string, from, through time.Time) ([]string, bool, error) {
	req := reportRequest(from.Format(time.DateOnly), through.Format(time.DateOnly), []string{dimension},
		[]string{"sessions", "screenPageViews"}, f.expression(nil), 0, 10_000)
	var out runReportResponse
	if err := s.call(ctx, http.MethodPost, a.ep.Data+"/"+propertyID+":runReport", req, &out, reportTimeout); err != nil {
		return nil, false, err
	}
	var vals []string
	lo, hi := from.Format("20060102"), through.Format("20060102")
	if dimension == "yearMonth" {
		lo, hi = from.Format("200601"), through.Format("200601")
	}
	for _, r := range out.Rows {
		if len(r.DimensionValues) < 1 || len(r.MetricValues) < 2 {
			continue
		}
		v := r.DimensionValues[0].Value
		if v < lo || v > hi {
			continue
		}
		if metricInt(r.MetricValues[0].Value) > 0 || metricInt(r.MetricValues[1].Value) > 0 {
			vals = append(vals, v)
		}
	}
	sort.Strings(vals)
	return vals, len(out.Metadata.SamplingMetadatas) > 0, nil
}

func namesOf(ss []string) []named {
	out := make([]named, len(ss))
	for i, s := range ss {
		out[i] = named{Name: s}
	}
	return out
}

func dedupe(ss []string) []string {
	var out []string
	for i, s := range ss {
		if i == 0 || s != ss[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// dayIn is t's calendar day in loc, as a UTC midnight.
func dayIn(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func mustDay(s string) time.Time {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return t
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
