package matomo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// firstWebsiteDay is the earliest date Matomo accepts at all (core/Date.php FIRST_WEBSITE_TIMESTAMP):
// the planner's floor when nothing narrower is known.
const firstWebsiteDay = "1991-08-06"

// creationSlack is how far before a site's ts_created the planner starts looking. Matomo's archiver
// skips any period that ends more than two days before the site's creation date (core/Archive.php,
// "archive is before the website was created"), so nothing earlier can ever be reported; three days
// keeps the probe clear of that rule's time-of-day edge.
const creationSlack = 3

// Plan implements dataimport.Adapter (M10-d): the range and its steps, one per calendar month.
//
//	range_start = the first day Matomo reports a visit, no earlier than the history floor (D3)
//	range_end   = min(yesterday in the site's timezone, the day before Pulse's first counted pageview)
//
// The first day is PROBED, never read from ts_created, which is the site's registration and can move
// (Matomo pulls it back to the earliest backdated visit): one period=range call rules out an empty
// range, one period=month call finds the first month with traffic, one period=day call the first day
// in it. ts_created only bounds how far back the probes look, by Matomo's own archiver rule.
//
// Each step is a calendar month, clipped to the range: one bulk call carries its eighteen reports, a
// month keeps that call well under the 32 MiB cap and bounds the archiving it can trigger on the
// customer's server, and a failed import still shows whole months (adapter.go's month-major rule).
func (a *Adapter) Plan(ctx context.Context, req dataimport.PlanRequest) (*dataimport.Plan, error) {
	in, err := a.instanceFor(req.Job)
	if err != nil {
		return nil, err
	}
	idSite := req.Job.PropertyID
	if _, err := strconv.ParseUint(idSite, 10, 32); err != nil {
		return nil, fmt.Errorf("matomo: the property id %q is not a site id", idSite)
	}
	site, err := in.siteFromID(ctx, idSite)
	if err != nil {
		return nil, classify(err, a.now())
	}
	tzName, loc, err := matomoLocation(site.Timezone.str())
	if err != nil {
		return nil, err
	}

	end := dayIn(a.now(), loc).AddDate(0, 0, -1)
	if req.NativeStartAt != nil {
		if beforeNative := dayIn(*req.NativeStartAt, loc).AddDate(0, 0, -1); beforeNative.Before(end) {
			end = beforeNative
		}
	}
	start := mustDay(firstWebsiteDay)
	if created, ok := parseCreated(site.TSCreated.str()); ok {
		start = later(start, created.AddDate(0, 0, -creationSlack))
	}
	if req.HistoryFloor != "" {
		floor, err := time.Parse(time.DateOnly, req.HistoryFloor)
		if err != nil {
			return nil, fmt.Errorf("matomo: history floor %q: %w", req.HistoryFloor, err)
		}
		start = later(start, floor)
	}
	noData := dataimport.Terminal(dataimport.CodeNoDataInRange, errors.New("matomo reports no visit in the importable range"))
	if start.After(end) {
		return nil, noData
	}

	// * 1. Anything at all? period=range, read for nb_visits only: it carries no unique visitors.
	body, err := in.post(ctx, visitsSummaryCall(idSite, "range", start, end), reportTimeout, reportHeaderTimeout, reportBodyCap)
	if err != nil {
		return nil, classify(err, a.now())
	}
	var total visitsSummaryTotal
	if isEmptyDay(body) {
		return nil, noData
	}
	if err := json.Unmarshal(body, &total); err != nil {
		return nil, fmt.Errorf("matomo: VisitsSummary.get over the range: %w", err)
	}
	if total.NbVisits == 0 {
		return nil, noData
	}

	// * 2. The first month with traffic, then 3. its first day with traffic.
	first, err := in.firstMonthWithVisits(ctx, idSite, start, end)
	if err != nil {
		return nil, classify(err, a.now())
	}
	if first.IsZero() {
		return nil, noData
	}
	monthFrom, monthThrough := later(first, start), earlier(first.AddDate(0, 1, -1), end)
	rangeStart, err := in.firstDayWithVisits(ctx, idSite, monthFrom, monthThrough)
	if err != nil {
		return nil, classify(err, a.now())
	}
	if rangeStart.IsZero() {
		// * The month counted visits its days do not: an archive out of step with itself. Import the
		// * whole month rather than guess which day it meant.
		rangeStart = monthFrom
	}

	var steps []dataimport.Step
	for m := time.Date(rangeStart.Year(), rangeStart.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(end); m = m.AddDate(0, 1, 0) {
		steps = append(steps, dataimport.Step{
			Report: Report,
			Start:  later(m, rangeStart).Format(time.DateOnly),
			End:    earlier(m.AddDate(0, 1, -1), end).Format(time.DateOnly),
		})
	}
	return &dataimport.Plan{
		SourceTimezone: tzName,
		RangeStart:     rangeStart.Format(time.DateOnly),
		RangeEnd:       end.Format(time.DateOnly),
		Steps:          steps,
	}, nil
}

// siteFromID is SitesManager.getSiteFromId: the site's timezone and creation instant, fresh.
func (in *instance) siteFromID(ctx context.Context, idSite string) (*siteRow, error) {
	body, err := in.post(ctx, url.Values{"method": {"SitesManager.getSiteFromId"}, "idSite": {idSite}},
		reportTimeout, reportHeaderTimeout, versionBodyCap)
	if err != nil {
		return nil, err
	}
	var site siteRow
	if err := json.Unmarshal(body, &site); err != nil {
		return nil, fmt.Errorf("matomo: SitesManager.getSiteFromId: %w", err)
	}
	return &site, nil
}

// visitsSummaryCall is a VisitsSummary.get call over [from, through].
func visitsSummaryCall(idSite, period string, from, through time.Time) url.Values {
	return url.Values{
		"method": {"VisitsSummary.get"}, "idSite": {idSite}, "period": {period},
		"date": {from.Format(time.DateOnly) + "," + through.Format(time.DateOnly)}, "format_metrics": {"0"},
	}
}

// firstMonthWithVisits is the first month in [from, through] Matomo counts a visit in, or zero.
func (in *instance) firstMonthWithVisits(ctx context.Context, idSite string, from, through time.Time) (time.Time, error) {
	body, err := in.post(ctx, visitsSummaryCall(idSite, "month", from, through), reportTimeout, reportHeaderTimeout, reportBodyCap)
	if err != nil {
		return time.Time{}, err
	}
	var months map[string]json.RawMessage
	if err := json.Unmarshal(body, &months); err != nil {
		return time.Time{}, fmt.Errorf("matomo: VisitsSummary.get by month: %w", err)
	}
	keys := make([]string, 0, len(months))
	for k := range months {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		m, err := time.Parse("2006-01", k)
		if err != nil {
			return time.Time{}, fmt.Errorf("matomo: VisitsSummary.get by month has the key %q", truncateForError([]byte(k)))
		}
		if isEmptyDay(months[k]) {
			continue
		}
		var v visitsSummaryDay
		if err := json.Unmarshal(months[k], &v); err != nil {
			return time.Time{}, fmt.Errorf("matomo: VisitsSummary.get %s: %w", k, err)
		}
		if v.NbVisits > 0 {
			return m, nil
		}
	}
	return time.Time{}, nil
}

// firstDayWithVisits is the first day in [from, through] Matomo counts a visit on, or zero.
func (in *instance) firstDayWithVisits(ctx context.Context, idSite string, from, through time.Time) (time.Time, error) {
	body, err := in.post(ctx, visitsSummaryCall(idSite, "day", from, through), reportTimeout, reportHeaderTimeout, reportBodyCap)
	if err != nil {
		return time.Time{}, err
	}
	days, err := decodeObjects[visitsSummaryDay]("VisitsSummary.get", body, from.Format(time.DateOnly), through.Format(time.DateOnly))
	if err != nil {
		return time.Time{}, err
	}
	keys := make([]string, 0, len(days))
	for k := range days {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if days[k].NbVisits > 0 {
			return mustDay(k), nil
		}
	}
	return time.Time{}, nil
}

// matomoLocation is a Matomo site's timezone as an IANA name Pulse can store and load. Matomo also
// lets an admin pick a manual offset ("UTC+10", "UTC-3.5"): a whole hour is the equivalent Etc/GMT
// zone (whose sign is inverted, POSIX's convention); any other offset has no IANA name, and is
// bad_source_timezone.
func matomoLocation(tz string) (string, *time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return "", nil, dataimport.Terminal(CodeBadSourceTimezone, errors.New("the Matomo site has no timezone"))
	}
	if strings.HasPrefix(tz, "UTC") && len(tz) > 3 && (tz[3] == '+' || tz[3] == '-') {
		hours, err := strconv.ParseFloat(tz[4:], 64)
		if err != nil || hours != float64(int(hours)) || hours > 14 {
			return "", nil, dataimport.Terminal(CodeBadSourceTimezone, fmt.Errorf("the Matomo site's timezone %q is not a whole-hour offset", tz))
		}
		h := int(hours)
		switch {
		case h == 0:
			tz = "UTC"
		case tz[3] == '+':
			tz = "Etc/GMT-" + strconv.Itoa(h)
		default:
			tz = "Etc/GMT+" + strconv.Itoa(h)
		}
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "Local" {
		return "", nil, dataimport.Terminal(CodeBadSourceTimezone, fmt.Errorf("the Matomo site's timezone %q is not one Pulse knows", tz))
	}
	return tz, loc, nil
}

// parseCreated reads ts_created ("2026-09-18 00:00:00", UTC) as its day.
func parseCreated(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 10 {
		return time.Time{}, false
	}
	t, err := time.Parse(time.DateOnly, s[:10])
	return t, err == nil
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
