package matomo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// Every report a step reads (M10-e), in the order the bulk call carries them. EIGHTEEN, not the
// sixteen the draft counted: entry and exit pages are their own reports, because Actions.getPageUrls'
// entry_*/exit_* fields miss 18–25% of the entry and exit rows Matomo's own entry and exit reports
// hold (11 of 60 and 16 of 64 on the real capture). And the OS report is getOsVersions, not
// getOsFamilies: a FAMILY folds FreeBSD, OpenBSD and NetBSD into "Unix", PlayStation and Nintendo into
// "Console", Tizen and webOS into "Other Mobile", KaiOS into "Firefox OS" and HarmonyOS into
// "Android" (measured live, 27-09-2026), where getOsVersions names each OS and carries its code.
const (
	mVisitsSummary = "VisitsSummary.get"
	mActions       = "Actions.get"
	mPages         = "Actions.getPageUrls"
	mEntryPages    = "Actions.getEntryPageUrls"
	mExitPages     = "Actions.getExitPageUrls"
	mCountries     = "UserCountry.getCountry"
	mRegions       = "UserCountry.getRegion"
	mCities        = "UserCountry.getCity"
	mDevices       = "DevicesDetection.getType"
	mBrowsers      = "DevicesDetection.getBrowsers"
	mOSVersions    = "DevicesDetection.getOsVersions"
	mLanguages     = "UserLanguage.getLanguageCode"
	mResolutions   = "Resolution.getResolution"
	mReferrerTypes = "Referrers.getReferrerType"
	mWebsites      = "Referrers.getWebsites"
	mSearch        = "Referrers.getSearchEngines"
	mSocials       = "Referrers.getSocials"
	mCampaigns     = "Referrers.getCampaigns"
)

// report is one of the eighteen calls: its method and whether it is flattened (flat=1 on the
// hierarchical reports only; the others are one level already).
type report struct {
	method string
	flat   bool
}

var reports = []report{
	{mVisitsSummary, false}, {mActions, false},
	{mPages, true}, {mEntryPages, true}, {mExitPages, true},
	{mCountries, false}, {mRegions, false}, {mCities, false},
	{mDevices, false}, {mBrowsers, false}, {mOSVersions, false},
	{mLanguages, false}, {mResolutions, false},
	{mReferrerTypes, false}, {mWebsites, true}, {mSearch, false}, {mSocials, false}, {mCampaigns, false},
}

// reportLanguage is the language every report call asks Matomo to label its rows in. Matomo
// translates a label into the token owner's language ("Others" is "Andere", "Autres"), and the one
// row no segment identifies — getBrowsers' archive-cap summary row, beside the in-app browsers that
// carry no segment either — is told apart by that label (mapTechnology). A request's `language` wins
// over the owner's preference (LanguagesManager::initLanguage), and the root request's covers a bulk
// call's nested reports (measured on 5.14.0, 28-09-2026).
const reportLanguage = "en"

// params is one report's call over [from, through]: period=day, every row (filter_limit=-1 defeats
// query-time truncation; archive-time truncation leaves Matomo's own "Others" row, which is imported
// as (other)), raw metrics, labels in English.
func (r report) params(idSite, from, through string) url.Values {
	v := url.Values{
		"method": {r.method}, "idSite": {idSite}, "period": {"day"}, "date": {from + "," + through},
		"filter_limit": {"-1"}, "format_metrics": {"0"}, "language": {reportLanguage},
	}
	if r.flat {
		v.Set("flat", "1")
	}
	return v
}

// errBulkRefused: the bulk call was answered, but not with one answer per report — a lowered
// API_bulk_request_limit (General_MaximumNumberOfBulkRequestUrlsIs, a 400), or a report that failed
// inside it. The step is read again one report at a time, where each call's own status classifies it.
var errBulkRefused = errors.New("matomo refused the bulk call")

// eventsReport is the nineteenth report, read only by an import confirmed with an event map (PULSE-120
// M12, events.go): Events.getName's top-level rows, one per event name.
var eventsReport = report{mEventNames, false}

// stepReports is the reports a step reads: the eighteen, and Events.getName after them when the
// import imports events.
func stepReportsFor(withEvents bool) []report {
	if !withEvents {
		return reports
	}
	return append(append([]report(nil), reports...), eventsReport)
}

// fetchReports reads the step's reports: ONE bulk POST (M10-e's pacing: one round trip, not
// eighteen), else one report at a time.
func (in *instance) fetchReports(ctx context.Context, idSite, from, through string, withEvents bool) (map[string]json.RawMessage, error) {
	reports := stepReportsFor(withEvents)
	out, err := in.fetchBulk(ctx, idSite, from, through, reports)
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, errBulkRefused) && !errors.Is(err, errTooLarge) {
		return nil, err
	}
	slog.Info("matomo: reading a step one report at a time", "component", "dataimport", "source", "matomo",
		"from", from, "through", through, "reason", err.Error())
	return in.fetchSequential(ctx, idSite, from, through, reports)
}

func (in *instance) fetchBulk(ctx context.Context, idSite, from, through string, reports []report) (map[string]json.RawMessage, error) {
	nested := make([]string, len(reports))
	for i, r := range reports {
		// * The nested calls carry no token: Matomo refuses one that differs from the root's
		// * (checkNestedRequestAuthMatchesRoot), and the root's is the only one sent.
		nested[i] = r.params(idSite, from, through).Encode()
	}
	body, err := in.postOrdered(ctx, url.Values{"method": {"API.getBulkRequest"}, "language": {reportLanguage}}, nested, reportTimeout, reportHeaderTimeout, reportBodyCap)
	if err != nil {
		var se *statusError
		if errors.As(err, &se) && se.status == 400 {
			return nil, fmt.Errorf("%w: %v", errBulkRefused, err)
		}
		if errors.As(err, &se) && se.status == 200 {
			// * A 200 with Matomo's error shape: the bulk call itself was refused.
			return nil, fmt.Errorf("%w: %v", errBulkRefused, err)
		}
		return nil, err
	}
	if !jsonArray(body) {
		return nil, fmt.Errorf("%w: not an array", errBulkRefused)
	}
	var answers []json.RawMessage
	if err := json.Unmarshal(body, &answers); err != nil {
		return nil, fmt.Errorf("matomo: the bulk answer does not decode: %w", err)
	}
	if len(answers) != len(reports) {
		return nil, fmt.Errorf("%w: %d answers to %d reports", errBulkRefused, len(answers), len(reports))
	}
	out := make(map[string]json.RawMessage, len(reports))
	for i, r := range reports {
		if _, isErr := asErrorEnvelope(answers[i]); isErr {
			return nil, fmt.Errorf("%w: %s failed inside it", errBulkRefused, r.method)
		}
		out[r.method] = answers[i]
	}
	return out, nil
}

func (in *instance) fetchSequential(ctx context.Context, idSite, from, through string, reports []report) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(reports))
	for _, r := range reports {
		body, err := in.post(ctx, r.params(idSite, from, through), reportTimeout, reportHeaderTimeout, reportBodyCap)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.method, err)
		}
		out[r.method] = body
	}
	return out, nil
}

// FetchStep implements dataimport.Adapter: one month's eighteen reports, mapped. Always one page:
// Matomo has no pagination across report shapes, so the step is Exhausted and a replay rewrites the
// same keys. A month whose reports do not fit in 32 MiB even one report at a time is split into its
// days (StepResult.Split), each read on its own.
func (a *Adapter) FetchStep(ctx context.Context, job dataimport.Job, step dataimport.Step, offset int64) (*dataimport.StepResult, error) {
	if offset != 0 {
		// * Unreachable: every page this adapter returns is Exhausted, so the cursor never carries
		// * an offset into a Matomo step.
		return &dataimport.StepResult{Exhausted: true}, nil
	}
	if _, err := time.Parse(time.DateOnly, step.Start); err != nil {
		return nil, fmt.Errorf("matomo: step start %q: %w", step.Start, err)
	}
	if _, err := time.Parse(time.DateOnly, step.End); err != nil || step.End < step.Start {
		return nil, fmt.Errorf("matomo: step end %q", step.End)
	}
	in, err := a.instanceFor(job)
	if err != nil {
		return nil, err
	}
	if _, err := strconv.ParseUint(job.PropertyID, 10, 32); err != nil {
		return nil, dataimport.Terminal(dataimport.CodeReconnectRequired, fmt.Errorf("matomo: the property id %q is not a site id", job.PropertyID))
	}
	scope, err := a.scope(ctx, job, step)
	if err != nil {
		return nil, err
	}
	// * The event map the customer confirmed (PULSE-120 M12): nil reads no events, as every import
	// * confirmed before M12 does.
	if scope.eventMap, err = eventMapOf(job.Flags); err != nil {
		return nil, err
	}

	raw, err := in.fetchReports(ctx, job.PropertyID, step.Start, step.End, scope.eventMap != nil)
	if errors.Is(err, errTooLarge) && step.Start != step.End {
		return &dataimport.StepResult{Split: splitIntoDays(step)}, nil
	}
	if err != nil {
		return nil, classify(err, a.now())
	}
	decoded, err := decodeStep(raw, step.Start, step.End)
	if err != nil {
		return nil, err
	}
	decoded.eventMap = scope.eventMap
	mapped := mapStep(decoded)
	out, refusal := processRows(scope, mapped.rows)
	if refusal != nil {
		// * A shape the pipeline refuses is data Matomo sent that no retry changes. Retried anyway,
		// * like any failure the customer cannot fix, so it ends as source_unavailable, loudly.
		return nil, fmt.Errorf("matomo: the pipeline refused a step's rows: %s", refusal.Message)
	}
	// * The events cap (1,000 names a day besides (other)): exact in memory, because a step holds its
	// * days whole — an upload's is re-checked against what earlier batches stored instead.
	var folded bool
	if out.Rows, folded = capEvents(out.Rows); folded {
		mapped.flags[FlagOtherRow] = true
	}
	if skipped := mergeSkips(mapped.skipped, out.Skipped); len(skipped) > 0 {
		// * Counted, never silent. The core has no per-reason count for a pulled step yet (M10 "out of
		// * scope": StepResult has only sticky flags), so the counts are logged; no row content is.
		slog.Info("matomo: rows left out of a step", "component", "dataimport", "source", "matomo",
			"import_id", job.ImportID, "from", step.Start, "through", step.End, "skipped", skipped)
	}
	return &dataimport.StepResult{
		Rows:      out.Rows,
		Returned:  int64(mapped.sourceRows),
		Exhausted: true,
		Flags:     mapped.flags,
	}, nil
}

// splitIntoDays is a step's days, each its own step, in calendar order.
func splitIntoDays(step dataimport.Step) []dataimport.Step {
	from, _ := time.Parse(time.DateOnly, step.Start)
	through, _ := time.Parse(time.DateOnly, step.End)
	var out []dataimport.Step
	for d := from; !d.After(through); d = d.AddDate(0, 0, 1) {
		day := d.Format(time.DateOnly)
		out = append(out, dataimport.Step{Report: step.Report, Start: day, End: day, Params: step.Params})
	}
	return out
}

// scope reads what the pipeline checks a step's rows against, fresh for every step as the upload
// path does for every batch: the site's collection settings, page rules and history window, and the
// first day Pulse measured, in the source's calendar.
func (a *Adapter) scope(ctx context.Context, job dataimport.Job, step dataimport.Step) (*stepScope, error) {
	site, err := a.sites.GetSiteByID(ctx, job.SiteID)
	if err != nil {
		return nil, fmt.Errorf("matomo: load the site: %w", err)
	}
	if site == nil {
		return nil, fmt.Errorf("matomo: the site %s is gone", job.SiteID)
	}
	nativeAt, err := a.sites.FirstCountedPageviewAt(ctx, job.SiteID)
	if err != nil {
		return nil, fmt.Errorf("matomo: read the first counted pageview: %w", err)
	}
	loc := time.UTC
	if job.SourceTimezone != "" {
		l, err := time.LoadLocation(job.SourceTimezone)
		if err != nil {
			return nil, fmt.Errorf("matomo: the import's timezone %q: %w", job.SourceTimezone, err)
		}
		loc = l
	}
	return &stepScope{site: site, nativeAt: nativeAt, loc: loc, from: step.Start, through: step.End, now: a.now()}, nil
}

// stepScope is scope's answer.
type stepScope struct {
	site          *database.Site
	nativeAt      *time.Time
	loc           *time.Location
	from, through string
	now           time.Time
	// eventMap is the import's confirmed event map (flags.event_map), nil when it reads no events.
	eventMap map[string]*string
}

// mergeSkips adds the mapping's own skips to the pipeline's.
func mergeSkips(a, b map[string]int) map[string]int {
	out := map[string]int{}
	for k, v := range a {
		out[k] += v
	}
	for k, v := range b {
		out[k] += v
	}
	return out
}
