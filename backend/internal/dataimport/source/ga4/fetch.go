package ga4

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
	"github.com/ciphera/pulse-backend/internal/safelog"
)

// Quota floors (§3.3 pacing): under a quarter of the property's hourly tokens, or a fifth of this
// project's hourly share of them, and the import pauses to the top of the next hour, so the customer's
// own Google Analytics stays usable.
const (
	propertyHourFloor = 0.25
	projectHourFloor  = 0.20
)

// maxReadAhead bounds the pages one step reads past its first to finish a day that alone fills a page
// (a day of more than pageLimit rows: at 100,000 a page, far past GA4's own per-day (other) folding).
const maxReadAhead = 10

// FetchStep implements dataimport.Adapter (M5-f): one page of one report over the step's chunk.
//
//   - the access token is refreshed, before every request, when under 5 minutes of it are left; a
//     refreshed credential is handed back to be resealed (StepResult.Credential);
//   - the request is reportRequest's: the import's filter, orderBys on every dimension, limit and
//     offset, the property's quota asked for;
//   - 🔑 A PAGE ENDS AT A DAY BOUNDARY. The core upserts a page's rows on their keys, so a later page
//     carrying a key an earlier one wrote would REPLACE it (adapter.go). Every row's key leads with its
//     day and the rows are ordered by day, so the last day of a page that is not the report's last is
//     left for the next page (Returned stops before it); a day that alone fills a page is read ahead
//     until it ends;
//   - a SAMPLED first page splits the chunk — into weeks, a week into days — and a day that is still
//     sampled is kept and flagged; dataLossFromOtherRow and subjectToThresholding are flagged;
//   - a report whose every row the site's collection settings would drop is not fetched at all.
func (a *Adapter) FetchStep(ctx context.Context, job dataimport.Job, step dataimport.Step, offset int64) (*dataimport.StepResult, error) {
	def, ok := reportByName(step.Report)
	if !ok {
		return nil, fmt.Errorf("ga4: the plan names an unknown report %q", truncate(step.Report))
	}
	from, err := time.Parse(time.DateOnly, step.Start)
	if err != nil {
		return nil, fmt.Errorf("ga4: step start %q: %w", step.Start, err)
	}
	through, err := time.Parse(time.DateOnly, step.End)
	if err != nil || through.Before(from) {
		return nil, fmt.Errorf("ga4: step end %q", step.End)
	}
	if !propertyIDPattern.MatchString(job.PropertyID) {
		return nil, dataimport.Terminal(dataimport.CodeReconnectRequired, fmt.Errorf("ga4: %q is not a property id", truncate(job.PropertyID)))
	}
	if until, waiting := a.quotaWait(job.PropertyID); waiting {
		return nil, dataimport.Wait(until, dataimport.CodeQuotaWaiting)
	}
	scope, err := a.scope(ctx, job, step)
	if err != nil {
		return nil, err
	}
	if def.gate != "" && !upload.DimensionCollected(def.gate, scope.site) {
		return &dataimport.StepResult{Exhausted: true}, nil
	}
	if def.name == ReportEvents {
		if scope.eventMap, err = eventMapOf(job.Flags); err != nil {
			return nil, err
		}
		if scope.eventMap == nil {
			// * An import confirmed without an event map reads no events.
			return &dataimport.StepResult{Exhausted: true}, nil
		}
	}

	s, err := a.open(job)
	if err != nil {
		return nil, err
	}
	f, err := a.filterFor(ctx, s, job)
	if err != nil {
		return nil, classify(err, a.now())
	}
	pg, err := a.page(ctx, s, job.PropertyID, def, f, step, offset)
	if err != nil {
		return nil, classify(err, a.now())
	}
	a.noteQuota(job.PropertyID, pg.quota)

	flags := map[string]bool{}
	if pg.sampled {
		if offset == 0 && def.splittable && step.Start != step.End {
			return &dataimport.StepResult{Split: splitStep(step, from, through), Credential: s.refreshedCredential()}, nil
		}
		flags[FlagSampled] = true
	}
	if pg.otherRow {
		flags[FlagOtherRow] = true
	}
	if pg.thresholded {
		flags[FlagThresholded] = true
	}

	mapped, err := mapReport(def, pg.rows, scope)
	if err != nil {
		return nil, err
	}
	out, refusal := processRows(scope, mapped.rows)
	if refusal != nil {
		// * Data Google sent that no retry changes: retried anyway, so it ends as source_unavailable, loudly.
		return nil, fmt.Errorf("ga4: the pipeline refused a step's rows: %s", refusal.Message)
	}
	if def.name == ReportEvents {
		capped, folded := database.CapImportedEvents(out.Rows.Events)
		out.Rows.Events = capped
		if folded > 0 {
			flags[FlagOtherRow] = true
		}
	}
	if skipped := mergeSkips(mapped.skipped, out.Skipped); len(skipped) > 0 {
		// * Counted, never silent; only counts are logged, never a row's content.
		safelog.Printf("ga4: rows left out of a step import_id=%s report=%s from=%s through=%s skipped=%v",
			job.ImportID, def.name, step.Start, step.End, skipped)
	}
	return &dataimport.StepResult{
		Rows:       out.Rows,
		Returned:   pg.consumed,
		Exhausted:  pg.exhausted,
		Flags:      flags,
		Credential: s.refreshedCredential(),
	}, nil
}

// page is one page of a report, trimmed to whole days.
type page struct {
	rows                           []reportRow
	consumed                       int64
	exhausted                      bool
	sampled, otherRow, thresholded bool
	quota                          *propertyQuota
}

func (a *Adapter) runReport(ctx context.Context, s *session, propertyID string, def reportDef, f importFilter, step dataimport.Step, offset int64) (*runReportResponse, error) {
	var extra *filterExpression
	if def.extra != nil {
		extra = def.extra()
	}
	req := reportRequest(step.Start, step.End, def.dims, def.metrics, f.expression(extra), offset, a.pageLimit)
	var out runReportResponse
	if err := s.call(ctx, http.MethodPost, a.ep.Data+"/"+propertyID+":runReport", req, &out, reportTimeout); err != nil {
		return nil, err
	}
	for _, r := range out.Rows {
		if len(r.DimensionValues) != len(def.dims) || len(r.MetricValues) != len(def.metrics) {
			return nil, fmt.Errorf("ga4: %s answered a row of %d dimensions and %d metrics", def.name, len(r.DimensionValues), len(r.MetricValues))
		}
	}
	return &out, nil
}

func (a *Adapter) page(ctx context.Context, s *session, propertyID string, def reportDef, f importFilter, step dataimport.Step, offset int64) (*page, error) {
	resp, err := a.runReport(ctx, s, propertyID, def, f, step, offset)
	if err != nil {
		return nil, err
	}
	pg := &page{rows: resp.Rows, consumed: int64(len(resp.Rows)), quota: resp.PropertyQuota}
	pg.note(resp)
	total := resp.RowCount
	if pg.consumed > 0 && offset+pg.consumed < total {
		last := resp.Rows[len(resp.Rows)-1].DimensionValues[0].Value
		cut := len(resp.Rows) - 1
		for cut > 0 && resp.Rows[cut-1].DimensionValues[0].Value == last {
			cut--
		}
		if cut > 0 {
			pg.rows, pg.consumed = resp.Rows[:cut], int64(cut)
		} else {
			// * One day fills the page: read on until it ends, so no key of it is split across pages.
			for extra := 0; offset+pg.consumed < total; extra++ {
				if extra == maxReadAhead {
					return nil, fmt.Errorf("ga4: one day of %s runs past %d pages", def.name, maxReadAhead+1)
				}
				next, err := a.runReport(ctx, s, propertyID, def, f, step, offset+pg.consumed)
				if err != nil {
					return nil, err
				}
				pg.note(next)
				pg.quota = next.PropertyQuota
				i := 0
				for i < len(next.Rows) && next.Rows[i].DimensionValues[0].Value == last {
					i++
				}
				pg.rows = append(pg.rows, next.Rows[:i]...)
				pg.consumed += int64(i)
				if i < len(next.Rows) || len(next.Rows) == 0 {
					break
				}
			}
		}
	}
	pg.exhausted = offset+pg.consumed >= total
	if pg.consumed == 0 && !pg.exhausted {
		return nil, fmt.Errorf("ga4: %s answered an empty page at offset %d of %d rows", def.name, offset, total)
	}
	return pg, nil
}

func (pg *page) note(resp *runReportResponse) {
	pg.sampled = pg.sampled || len(resp.Metadata.SamplingMetadatas) > 0
	pg.otherRow = pg.otherRow || resp.Metadata.DataLossFromOtherRow
	pg.thresholded = pg.thresholded || resp.Metadata.SubjectToThresholding
}

// splitStep is a sampled chunk's replacement: weeks for a chunk longer than a week, else days, in
// calendar order, inside the chunk.
func splitStep(step dataimport.Step, from, through time.Time) []dataimport.Step {
	span := 7
	if int(through.Sub(from).Hours()/24)+1 <= 7 {
		span = 1
	}
	var out []dataimport.Step
	for d := from; !d.After(through); d = d.AddDate(0, 0, span) {
		end := earlier(d.AddDate(0, 0, span-1), through)
		out = append(out, dataimport.Step{Report: step.Report, Start: d.Format(time.DateOnly), End: end.Format(time.DateOnly), Params: step.Params})
	}
	return out
}

// noteQuota pauses the property when an answer's quota fell under its floor.
func (a *Adapter) noteQuota(propertyID string, q *propertyQuota) {
	if q == nil {
		return
	}
	if below(q.TokensPerHour, propertyHourFloor) || below(q.TokensPerProjectPerHour, projectHourFloor) {
		a.quotaMu.Lock()
		a.quotaUntil[propertyID] = nextHour(a.now())
		a.quotaMu.Unlock()
	}
}

// quotaWait is the instant a paused property resumes, and whether it is still paused.
func (a *Adapter) quotaWait(propertyID string) (time.Time, bool) {
	a.quotaMu.Lock()
	defer a.quotaMu.Unlock()
	until, ok := a.quotaUntil[propertyID]
	if !ok {
		return time.Time{}, false
	}
	if !a.now().Before(until) {
		delete(a.quotaUntil, propertyID)
		return time.Time{}, false
	}
	return until, true
}

func below(q *quotaStatus, floor float64) bool {
	if q == nil || q.Consumed+q.Remaining <= 0 {
		return false
	}
	return float64(q.Remaining) < floor*float64(q.Consumed+q.Remaining)
}

// stepScope is what the pipeline checks a step's rows against, read fresh for every step as the upload
// path does for every batch.
type stepScope struct {
	site          *database.Site
	nativeAt      *time.Time
	loc           *time.Location
	from, through string
	now           time.Time
	// eventMap is the import's confirmed event map (flags.event_map), nil when it reads no events.
	eventMap map[string]*string
}

func (a *Adapter) scope(ctx context.Context, job dataimport.Job, step dataimport.Step) (*stepScope, error) {
	site, err := a.sites.GetSiteByID(ctx, job.SiteID)
	if err != nil {
		return nil, fmt.Errorf("ga4: load the site: %w", err)
	}
	if site == nil {
		return nil, errors.New("ga4: the site is gone")
	}
	nativeAt, err := a.sites.FirstCountedPageviewAt(ctx, job.SiteID)
	if err != nil {
		return nil, fmt.Errorf("ga4: read the first counted pageview: %w", err)
	}
	loc := time.UTC
	if job.SourceTimezone != "" {
		l, err := time.LoadLocation(job.SourceTimezone)
		if err != nil {
			return nil, fmt.Errorf("ga4: the import's timezone %q: %w", job.SourceTimezone, err)
		}
		loc = l
	}
	return &stepScope{site: site, nativeAt: nativeAt, loc: loc, from: step.Start, through: step.End, now: a.now()}, nil
}

// processRows runs a step's rows through the server pipeline every uploaded batch passes (design §3.12b
// M2-l): cleaned, windowed against the site's history floor and the first day Pulse measured, gated by
// the site's collection settings, normalised through GA4's vocabulary and native's rules (page rules
// included), capped — exactly as Matomo's rows are.
func processRows(s *stepScope, rows *upload.BatchRows) (*upload.Outcome, *upload.Refusal) {
	return upload.Process(upload.Scope{
		Site: s.site, Vocab: vocab.For(sourceid.GA4),
		RangeStart: s.from, RangeEnd: s.through, StepStart: s.from, StepEnd: s.through,
		HistoryFloor: database.RetentionFloorDay(s.site, s.now),
		NativeDay:    upload.NativeDay(s.nativeAt, s.loc),
		Events:       s.eventMap != nil,
		EventMap:     s.eventMap,
	}, rows)
}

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
