package api

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// ─── The export's notes: every file explains itself (design §4.3, W3/W4) ─────
//
// The same lines ship in every format: the Notes sheet (first in the workbook), README.txt in
// the CSV zip, and `notes` in the JSON. They say whose data it is, which days in which
// timezone, what was filtered and cut, what each column means, which numbers include history
// imported from another tool, and where the instrument changed inside the range — so a reader
// who was never on the dashboard can tell methodology from growth.

// The two instrument notes, VERBATIM (rulings: the restatement on 26-10-2026, R2 in the
// one-day identity copy plan; engaged time on 28-09-2026). The restatement rides on the days it
// is about: a range that includes any restated day carries it. The engaged-time note is added
// only when the range crosses its boundary, because the numbers on either side were measured
// differently and nothing else in the file would say so.
const (
	exportVisitorRestatementNote = "Visitor figures for 26 August to 26 October 2026 were restated on 27 October 2026. A figure that covers several days in that period now adds up each day’s unique visitors, as every other range Pulse measured does, so it reads higher than in an export made before that date."
	exportEngagedDurationNote    = "Visit duration counts the time a visitor was active on the page. Before 4 September 2026 it is an upper-bound estimate."
)

// reportVisitorsRuleNote is the one rule for visitors (R0), stated on every growth report's
// methodology slide: a report always carries visitors, and a report wholly after the restated
// days would otherwise say nothing about what its visitor number means.
const reportVisitorsRuleNote = "Visitors over a range add up each day’s unique visitors."

// The restated days, as site-local civil days in YYYY-MM-DD form: the days whose monthly
// visitor ids were nulled, so every figure covering several of them was recounted per day.
const (
	restatedVisitorDaysFirst = "2026-08-26"
	restatedVisitorDaysLast  = "2026-10-26"
)

// buildExportNotes renders the notes for a built export.
func buildExportNotes(e *siteExport) []string {
	notes := []string{
		"Pulse export for " + e.Domain + ".",
		fmt.Sprintf("Range: %s to %s, in the site's timezone (%s). Every date and time in this export is in that timezone.", e.From, e.To, e.Timezone),
		fmt.Sprintf("Generated: %s (%s).", e.GeneratedAt.Format("2006-01-02 15:04"), e.Timezone),
		exportFiltersLabel(e.Any) + describeExportFilters(e.Filters, e.Events),
	}
	if len(e.Events) > 0 {
		notes = append(notes, exportEventFilterNote)
	}

	// * The pageview tables read the filters WITHOUT event_name (StripEventNameFilter), as
	// * the dashboard's cards do; a reader must not take their numbers as filtered by it.
	hasPageviewTable := false
	for _, t := range e.Tables {
		if t.Spec.Series || t.Spec.ImportDimension != "" {
			hasPageviewTable = true
		}
	}
	if hasPageviewTable && hasEventNameFilter(e.Filters) {
		notes = append(notes, "The event_name filter applies to the Named events, Events and Event properties tables only. The other tables count pageviews, which carry no event name, and ignore it.")
	}

	if e.Grain != "" {
		notes = append(notes, exportGrainNote(e.Grain))
	}
	notes = append(notes, exportLimitNotes(e)...)
	notes = append(notes, exportColumnNotes(e)...)
	notes = append(notes, exportProvenanceNotes(e.Tables)...)
	notes = append(notes, exportInstrumentNotes(e.Start, e.End, e.Loc, exportHasColumn(e, "visitors"), exportHasColumn(e, "visit_duration"))...)
	return notes
}

// exportEventFilterNote says what an event filter keeps (design
// an internal note, section 4: the unit is the visitor's day).
const exportEventFilterNote = "An event filter keeps whole visitors: everything a visitor did on a day counts when that day holds the event (is), or when it does not (is not)."

// exportFiltersLabel opens the filters' note. Under "Match any" (database.PageFilters.Any) it says that a row counts
// when it fits any one filter; "Match all" keeps the label every export has carried.
func exportFiltersLabel(matchAny bool) string {
	if matchAny {
		return "Filters (match any: a row counts when it fits any one of them): "
	}
	return "Filters: "
}

// describeExportFilters names each filter in words, with its values quoted as given: the dimension filters,
// then the event conditions.
func describeExportFilters(filters []database.DimensionFilter, events []database.EventCondition) string {
	if len(filters) == 0 && len(events) == 0 {
		return "none."
	}
	parts := make([]string, 0, len(filters)+len(events))
	for _, f := range filters {
		quoted := make([]string, len(f.Values))
		for i, v := range f.Values {
			quoted[i] = strconv.Quote(v)
		}
		values := strings.Join(quoted, ", ")
		var op string
		switch f.Operator {
		case "is":
			op = "is"
			if len(f.Values) > 1 {
				op = "is one of"
			}
		case "is_not":
			op = "is not"
			if len(f.Values) > 1 {
				op = "is none of"
			}
		case "contains":
			op = "contains"
			if len(f.Values) > 1 {
				op = "contains any of"
			}
		case "not_contains":
			op = "does not contain"
			if len(f.Values) > 1 {
				op = "contains none of"
			}
		default:
			op = f.Operator
		}
		parts = append(parts, f.Dimension+" "+op+" "+values)
	}
	for _, c := range events {
		parts = append(parts, describeExportEvent(c))
	}
	return strings.Join(parts, "; ") + "."
}

// describeExportEvent names one event condition: `event is "signup"`, or in the property form
// `event "signup" with plan is "pro"`, its values quoted as given.
func describeExportEvent(c database.EventCondition) string {
	values := c.Events
	subject := "event"
	if c.IsProperty() {
		values = c.Values
		subject = "event " + strconv.Quote(c.Event) + " with " + c.Key
	}
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = strconv.Quote(v)
	}
	many := len(values) > 1
	var op string
	switch {
	case c.Match == database.EventMatchContains && c.Negate && many:
		op = "contains none of"
	case c.Match == database.EventMatchContains && c.Negate:
		op = "does not contain"
	case c.Match == database.EventMatchContains && many:
		op = "contains any of"
	case c.Match == database.EventMatchContains:
		op = "contains"
	case c.Negate && many:
		op = "is none of"
	case c.Negate:
		op = "is not"
	case many:
		op = "is one of"
	default:
		op = "is"
	}
	return subject + " " + op + " " + strings.Join(quoted, ", ")
}

func hasEventNameFilter(filters []database.DimensionFilter) bool {
	for _, f := range filters {
		if f.Dimension == "event_name" {
			return true
		}
	}
	return false
}

// exportGrainNote says what one row of the daily table is.
func exportGrainNote(grain string) string {
	switch grain {
	case "hour":
		return "Daily table: one row per hour, labelled with the hour's start time. Every hour in the range has a row."
	case "week":
		return "Daily table: one row per week, Monday to Sunday, dated by its first day. The first and last weeks may be partial."
	case "month":
		return "Daily table: one row per month, dated by its first day. The first and last months may be partial."
	}
	return "Daily table: one row per day. Every day in the range has a row."
}

// exportLimitNotes states the row limit and names every table it cut. The daily table is a
// series, never a ranking, so the limit does not apply to it.
func exportLimitNotes(e *siteExport) []string {
	var notes []string
	ranked := false
	for _, t := range e.Tables {
		if !t.Spec.Series {
			ranked = true
		}
	}
	if !ranked {
		return nil
	}
	if e.LimitAll {
		notes = append(notes, fmt.Sprintf("Rows per table: all, up to %s per table.", formatThousands(exportRowCap)))
	} else {
		notes = append(notes, fmt.Sprintf("Rows per table: the top %s of each table.", formatThousands(e.Limit)))
	}
	for _, t := range e.Tables {
		if !t.Truncated {
			continue
		}
		if e.LimitAll {
			rowCap := exportRowCap
			if t.Spec.RowCap > 0 {
				rowCap = t.Spec.RowCap
			}
			notes = append(notes, fmt.Sprintf("%s: stopped at the %s-row cap. More rows exist.", t.Spec.Title, formatThousands(rowCap)))
		} else {
			notes = append(notes, fmt.Sprintf("%s: more rows exist than the %s shown.", t.Spec.Title, formatThousands(e.Limit)))
		}
	}
	return notes
}

// formatThousands writes 50000 as 50,000.
func formatThousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// exportHasColumn reports whether any shipped table carries the column.
func exportHasColumn(e *siteExport, name string) bool {
	for _, t := range e.Tables {
		for _, c := range t.Columns {
			if c == name {
				return true
			}
		}
	}
	return false
}

// exportColumnNotes explains the columns the export actually carries, and what an empty
// cell means.
func exportColumnNotes(e *siteExport) []string {
	var notes []string
	explain := func(column, text string) {
		if exportHasColumn(e, column) {
			notes = append(notes, text)
		}
	}
	explain("visitors", "visitors: unique visitors. A row that covers several days adds up each day’s unique visitors, so a visitor who comes on three days counts three times.")
	explain("visits", "visits: the number of visits. A visit ends after 30 minutes without activity. In Entry pages and Exit pages, the visits that started or ended on the page.")
	explain("bounce_rate", "bounce_rate: the percentage of visits that viewed a single page.")
	explain("visit_duration", "visit_duration: the average time a visit was active, in seconds.")
	explain("scroll_depth", "scroll_depth: how far down the page visitors scrolled, on average, as a percentage.")
	explain("count", "count: how many times the event fired.")
	explain("instrument", "instrument: measured (by Pulse), imported (from another analytics tool) or mixed (both).")
	notes = append(notes, "An empty cell means the value was not measured. It is never a zero.")
	return notes
}

// exportProvenanceNotes is each table's imported-history provenance, in words. They were all
// computed from ONE scope (buildSiteExport), so they agree with the numbers and each other.
func exportProvenanceNotes(tables []*exportTable) []string {
	touched := false
	for _, t := range tables {
		if t.Imported != nil && t.Imported.From != nil {
			touched = true
		}
	}
	if !touched {
		return []string{"Imported history: none in this range. Every number was measured by Pulse."}
	}
	var notes []string
	for _, t := range tables {
		p := t.Imported
		switch {
		case p == nil:
			notes = append(notes, t.Spec.Title+": Pulse-measured only. Imported history holds no custom events.")
		case p.From == nil || p.Through == nil:
			notes = append(notes, t.Spec.Title+": Pulse-measured only. No imported day falls in this range.")
		case p.Included:
			line := fmt.Sprintf("%s: includes history imported from %s for %s to %s.", t.Spec.Title, exportSourceName(p.Source), *p.From, *p.Through)
			if t.Spec.Series {
				line += " The instrument column marks each row."
			}
			notes = append(notes, line)
		default:
			notes = append(notes, fmt.Sprintf("%s: history imported from %s for %s to %s is not included, because %s.",
				t.Spec.Title, exportSourceName(p.Source), *p.From, *p.Through, exportProvenanceReason(p)))
		}
	}
	return notes
}

func exportSourceName(source *string) string {
	if source == nil {
		return "another analytics tool"
	}
	return sourceid.DisplayName(*source)
}

// exportProvenanceReason is why a table left imported days out, in words.
func exportProvenanceReason(p *database.ImportedProvenance) string {
	if p.Reason == nil {
		return "they could not be merged"
	}
	switch *p.Reason {
	case database.ImportedReasonFiltered:
		return "a filter is applied and imported days hold totals, not the visits a filter selects from"
	case database.ImportedReasonGranularity:
		return "hourly rows are finer than the imported days"
	case database.ImportedReasonSurfaceUnsupported:
		return exportSourceName(p.Source) + " did not provide this breakdown"
	case database.ImportedReasonSurfaceExcluded:
		return "this export does not serve history imported from " + exportSourceName(p.Source)
	}
	return "of reason " + strconv.Quote(*p.Reason)
}

// exportInstrumentNotes says where the numbers in the range were counted differently from a
// reader's earlier copy or from the days beside them. The visitor restatement is added when the
// range includes any restated day; the engaged-time note when the range CROSSES its boundary
// (part of it before the change and part after), so a step there would otherwise read as a
// change in traffic. Each note is added only when the export carries the column it is about.
//
// start and end are the range's first and last instants (end inclusive), and loc is the site's
// timezone: the restated days are SITE-LOCAL civil days, so the range's days are read in it.
func exportInstrumentNotes(start, end time.Time, loc *time.Location, hasVisitors, hasDuration bool) []string {
	crosses := func(epoch time.Time) bool { return start.Before(epoch) && !end.Before(epoch) }
	var notes []string
	if hasVisitors && includesRestatedVisitorDays(start, end, loc) {
		notes = append(notes, exportVisitorRestatementNote)
	}
	if hasDuration && crosses(database.EngagedDurationEpoch) {
		notes = append(notes, exportEngagedDurationNote)
	}
	return notes
}

// includesRestatedVisitorDays reports whether the range's site-local civil days include any
// restated day (restatedVisitorDaysFirst..restatedVisitorDaysLast). YYYY-MM-DD strings compare
// in calendar order. A nil location reads as UTC, the server's own default.
func includesRestatedVisitorDays(start, end time.Time, loc *time.Location) bool {
	if loc == nil {
		loc = time.UTC
	}
	first := start.In(loc).Format("2006-01-02")
	last := end.In(loc).Format("2006-01-02")
	return first <= restatedVisitorDaysLast && last >= restatedVisitorDaysFirst
}
