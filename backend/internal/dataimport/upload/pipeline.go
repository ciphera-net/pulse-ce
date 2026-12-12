package upload

import (
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

// Per-field length caps (M2-l(6)), in bytes, applied AFTER normalisation and cut at a rune boundary.
const (
	maxPathBytes         = 2048
	maxReferrerHostBytes = 253
	maxUTMBytes          = 200
	maxValueBytes        = 200
)

// Scope is what a batch is checked against: the site (its collection settings, page rules and
// domain), the source's vocabulary (nil = labels kept as they are), the import's range and this
// step's window, and — read fresh for every batch — the history window floor and the first day Pulse
// measured, both as source-calendar days ("" = none).
type Scope struct {
	Site         *database.Site
	Vocab        *vocab.Table
	RangeStart   string
	RangeEnd     string
	StepStart    string
	StepEnd      string
	HistoryFloor string
	NativeDay    string
	// Events is whether the import takes an `events` table (flags.upload.events, M12-c), and EventMap
	// its stored, cleaned map (ValidateEventMap's): the Pulse name of each source event, nil for one
	// the customer left out. A batch's events rows are named from here, never by the client.
	Events   bool
	EventMap map[string]*string
}

// TableCounts counts rows per table, as a batch response's `applied` reports them.
type TableCounts struct {
	Daily       int `json:"daily"`
	Monthly     int `json:"monthly"`
	Dimensions  int `json:"dimensions"`
	Acquisition int `json:"acquisition"`
	// Events is omitted at zero, so an events-less import's response is what it was before M12.
	Events int `json:"events,omitempty"`
}

// Outcome is a batch the pipeline accepted: the rows to write, how many it kept per table, how many
// it dropped by reason, and how many region and city rows the place-name index could not name, by
// dimension (PULSE-113, M6-d) — tallied here and counted by RecordPlaceNameMisses once the batch is
// written, never by the pipeline itself.
type Outcome struct {
	Rows            database.ImportedRows
	Kept            TableCounts
	Skipped         map[string]int
	PlaceNameMisses map[string]int
}

// RecordPlaceNameMisses adds the batch's place-name misses to pulse_data_import_place_name_miss_total.
// The route calls it only after the batch's write has committed: the pipeline runs before the write
// and may run for a batch that is never stored — refused at the write (a count past its column),
// lost to a concurrent copy of itself (two tabs, a retried request: one wins the cursor, the others
// answer already_applied), or overtaken by a delete — and a miss counted there would count the same
// source row once per attempt, a fact about the requests rather than about the geo database.
func (o *Outcome) RecordPlaceNameMisses() {
	for dimension, n := range o.PlaceNameMisses {
		if n > 0 {
			metrics.DataImportPlaceNameMiss.WithLabelValues(dimension).Add(float64(n))
		}
	}
}

// Process runs a batch's rows through the server pipeline (design §3.12b M2-l), in its order:
//
//  2. shape — every row is checked before any is written: fields present and typed, integers
//     0…1,000,000,000, a `dimension` in the enum, dates real days inside THIS step's window (else
//     422 row_outside_step: a client bug), no client key twice (422 duplicate_row). One bad row
//     refuses the batch, and the refusal names it;
//  3. window — a day before the history window floor is dropped outside_history_window; a day on or
//     after the first day Pulse measured is dropped pulse_measured;
//  4. collection gates — a dimension the site does not collect is dropped collection_off;
//  5. sanitise — textclean.Clean on every string; empty or "(not set)" is the dimension's Unknown;
//  6. normalise per dimension into the values native ingest stores, THEN cap each field's length.
//
// (Stage 1, the import's state and cursor, is the route's; stage 7, the write, is
// database.ApplyDataImportBatch's.) Every drop is counted in Skipped.
func Process(s Scope, rows *BatchRows) (*Outcome, *Refusal) {
	if rows == nil {
		rows = &BatchRows{}
	}
	if r := checkShape(s, rows); r != nil {
		return nil, r
	}
	out := &Outcome{Skipped: map[string]int{}, PlaceNameMisses: map[string]int{}}
	drop := func(reason string) { out.Skipped[reason]++ }

	for _, r := range rows.Daily {
		if reason := s.windowDrop(*r.Date, *r.Date); reason != "" {
			drop(reason)
			continue
		}
		out.Rows.Daily = append(out.Rows.Daily, database.ImportedDaily{
			Date: *r.Date, Visitors: int(*r.Visitors), Visits: int(*r.Visits), Pageviews: int(*r.Pageviews),
			SrcBounces: intPtr(r.SrcBounces), SrcEngagementSeconds: r.SrcEngagementSeconds,
		})
		out.Kept.Daily++
	}

	for _, r := range rows.Monthly {
		// * A month is kept only while every day of it the import covers is still importable: a
		// * unique count over a month the server now clips cannot be split, so the seam sums days.
		first, last := monthSpan(*r.Month)
		first, last = later(first, s.RangeStart), earlier(last, s.RangeEnd)
		if reason := s.windowDrop(first, last); reason != "" {
			drop(reason)
			continue
		}
		out.Rows.Monthly = append(out.Rows.Monthly, database.ImportedMonthly{
			Month: *r.Month, Visitors: int(*r.Visitors), FullMonth: *r.FullMonth})
		out.Kept.Monthly++
	}

	for _, r := range rows.Dimensions {
		if reason := s.windowDrop(*r.Date, *r.Date); reason != "" {
			drop(reason)
			continue
		}
		if !dimensionCollected[*r.Dimension](s.Site) {
			drop(SkipCollectionOff)
			continue
		}
		value, parent, reason, miss := s.normaliseDimension(*r.Dimension, textclean.Clean(*r.Value), cleanOr(r.Parent))
		if reason != "" {
			drop(reason)
			continue
		}
		if miss {
			out.PlaceNameMisses[*r.Dimension]++
		}
		out.Rows.Dimensions = append(out.Rows.Dimensions, database.ImportedDimension{
			Date: *r.Date, Dimension: *r.Dimension, Parent: parent, Value: value,
			Visitors: int(*r.Visitors), Visits: intPtr(r.Visits), Pageviews: intPtr(r.Pageviews),
		})
		out.Kept.Dimensions++
	}

	for _, r := range rows.Acquisition {
		if reason := s.windowDrop(*r.Date, *r.Date); reason != "" {
			drop(reason)
			continue
		}
		if !dimensionCollected["referrer"](s.Site) {
			drop(SkipCollectionOff)
			continue
		}
		medium := utmTag(r.UTMMedium)
		if medium != nil {
			m := textclean.TruncateBytes(vocab.NormaliseUTMMedium(*medium), maxUTMBytes)
			medium = &m
		}
		out.Rows.Acquisition = append(out.Rows.Acquisition, database.ImportedAcquisition{
			Date:            *r.Date,
			Referrer:        s.normaliseReferrer(textclean.Clean(*r.Referrer)),
			UTMSource:       utmTag(r.UTMSource),
			UTMMedium:       medium,
			UTMCampaign:     utmTag(r.UTMCampaign),
			SrcSource:       textclean.TruncateBytes(textclean.Clean(*r.SrcSource), maxValueBytes),
			SrcMedium:       textclean.TruncateBytes(textclean.Clean(*r.SrcMedium), maxValueBytes),
			SrcCampaign:     textclean.TruncateBytes(textclean.Clean(*r.SrcCampaign), maxValueBytes),
			SrcChannelGroup: textclean.TruncateBytes(textclean.Clean(*r.SrcChannelGroup), maxValueBytes),
			Visitors:        int(*r.Visitors), Visits: int(*r.Visits), Pageviews: int(*r.Pageviews),
		})
		out.Kept.Acquisition++
	}

	// * Events (PULSE-120 M12, §3.12m12b.3): named from the stored map, never by the client. No
	// * collection setting gates them, as none gates native custom events.
	for _, r := range rows.Events {
		if reason := s.windowDrop(*r.Date, *r.Date); reason != "" {
			drop(reason)
			continue
		}
		source := textclean.Clean(*r.SourceName)
		name := database.DataImportOtherValue
		if source != database.DataImportOtherValue {
			// * checkShape has refused a source name the map does not hold.
			target := s.EventMap[source]
			if target == nil {
				drop(SkipEventExcluded)
				continue
			}
			name = *target
		}
		out.Rows.Events = append(out.Rows.Events, database.ImportedEvent{
			Date: *r.Date, Name: name, SourceName: source, Visitors: intPtr(r.Visitors), Count: int(*r.Count)})
		out.Kept.Events++
	}
	return out, nil
}

// windowDrop is stage 3 for a row covering the days [first, last]: outside_history_window when it
// starts before the floor, pulse_measured when it reaches the first day Pulse measured, else "".
func (s Scope) windowDrop(first, last string) string {
	if s.HistoryFloor != "" && first < s.HistoryFloor {
		return SkipOutsideHistoryWindow
	}
	if s.NativeDay != "" && last >= s.NativeDay {
		return SkipPulseMeasured
	}
	return ""
}

// dimensionCollected is stage 4: whether the site collects a dimension, by the setting native ingest
// reads for it (M2-l(4)). "referrer" gates the acquisition table.
var dimensionCollected = map[string]func(*database.Site) bool{
	"page":       func(s *database.Site) bool { return s.CollectPagePaths },
	"entry_page": func(s *database.Site) bool { return s.CollectPagePaths },
	"exit_page":  func(s *database.Site) bool { return s.CollectPagePaths },
	"referrer":   func(s *database.Site) bool { return s.CollectReferrers },
	// * collect_geo_data ≠ none, read as native reads it: "full" and "country" collect a country.
	"country":           func(s *database.Site) bool { return s.CollectGeoData == "full" || s.CollectGeoData == "country" },
	"region":            func(s *database.Site) bool { return s.CollectGeoData == "full" },
	"city":              func(s *database.Site) bool { return s.CollectGeoData == "full" },
	"device":            func(s *database.Site) bool { return s.CollectDeviceInfo },
	"browser":           func(s *database.Site) bool { return s.CollectDeviceInfo },
	"os":                func(s *database.Site) bool { return s.CollectDeviceInfo },
	"language":          func(s *database.Site) bool { return s.CollectAudienceData },
	"screen_resolution": func(s *database.Site) bool { return s.CollectScreenResolution },
}

// DimensionCollected reports whether the site collects a dimension (stage 4's gate): one of the
// dimension enum, or "referrer" for the acquisition table. A pulled source reads it to skip fetching a
// report whose every row the pipeline would drop as collection_off (GA4, M5-f). Unknown is false.
func DimensionCollected(dimension string, site *database.Site) bool {
	f, ok := dimensionCollected[dimension]
	return ok && site != nil && f(site)
}

// importedDimension is migration 195's CHECK on imported_dimensions.dimension: the enum a dimension
// row's `dimension` must be in (stage 2).
var importedDimension = func() map[string]bool {
	m := map[string]bool{}
	for _, d := range database.ImportedDimensionNames {
		m[d] = true
	}
	return m
}()

// normaliseDimension is stage 6 for a dimension row: the value (and a region's or city's country) as
// native ingest would store it, or the reason the row is dropped; and whether it is a place-name
// miss (normalisePlace).
func (s Scope) normaliseDimension(dimension, value, parent string) (string, string, string, bool) {
	// 🔴 (other) is the cardinality cap's bucket (M2-k), not a value of its dimension: it holds the
	// visitors of every value past the cap, so no normaliser, page rule or resolver may read it — for
	// EVERY dimension, whatever the source's vocabulary. Through the page normaliser it was dropped as
	// invalid_path, losing those visitors; through country, language or screen it merged into Unknown
	// (the live contract run of 27-09-2026). Region and city were excluded here while they could only
	// be skipped, which also dropped their bucket as needs_place_names; once a place-name resolver
	// reads them, "(other)" would resolve to nothing and merge into Unknown (PULSE-113, M6-i). The
	// browser folds by (date, dimension) and sends the bucket with no parent, so it is stored as the
	// fold's own row, with none.
	if value == database.DataImportOtherValue {
		return value, "", "", false
	}
	switch dimension {
	case "page", "entry_page", "exit_page":
		path, ok := ingestnorm.ImportPath(value)
		if !ok {
			return "", "", SkipInvalidPath, false
		}
		stored, _, excluded := ingestnorm.ApplyPageRules(s.Site.ParsedPageRules(), s.Site.AutoGroupDynamicPaths, s.Site.ParsedLearnedDynamicParents(), path)
		if excluded {
			return "", "", SkipPageRuleExcluded, false
		}
		return textclean.TruncateBytes(stored, maxPathBytes), "", "", false
	case "country":
		return ingestnorm.ImportCountry(value), "", "", false
	case "region", "city":
		return s.normalisePlace(dimension, value, parent)
	case "device":
		return unknownOr(value, func(v string) string { return capped(s.Vocab.Device(v)) }), "", "", false
	case "browser":
		return unknownOr(value, func(v string) string { return capped(s.Vocab.Browser(v)) }), "", "", false
	case "os":
		return unknownOr(value, func(v string) string { return capped(s.Vocab.OS(v)) }), "", "", false
	case "language":
		return unknownOr(value, ingestnorm.ImportLanguage), "", "", false
	case "screen_resolution":
		return unknownOr(value, ingestnorm.ImportScreenResolution), "", "", false
	}
	// * Unreachable: checkShape refuses a dimension outside the enum, and every one of the enum is a
	// * case above (TestEveryDimensionHasAGateAndANormaliser).
	panic("upload: no normaliser for dimension " + dimension)
}

// normalisePlace is stage 6 for a region or city row (PULSE-113, M6-d): the source's value through
// its vocabulary's place-name resolver — Plausible's ISO 3166-2 code or GeoNames id to the name the
// geo database gives, as native ingest stores it — and the row's country. A source with no way to
// name places has the row skipped (needs_place_names). A source's own "no value" is Unknown; a real
// code or id the resolver cannot name is Unknown too, and reported as a miss (the fourth result):
// never a skip, because the row's visitors are real. The miss is counted by the route once the
// batch is written (Outcome.RecordPlaceNameMisses), never here.
func (s Scope) normalisePlace(dimension, value, parent string) (string, string, string, bool) {
	if s.Vocab == nil || !s.Vocab.PlaceNames {
		return "", "", SkipNeedsPlaceNames, false
	}
	country := ingestnorm.ImportCountry(parent)
	// * Plausible writes city "0" for a visit its geo database placed in no city — routine, often
	// * most of its rows. IsNotSet knows only "" and "(not set)", so without this every such row
	// * would count as a miss and drown the metric's one signal: the database has drifted. No
	// * GeoNames id is 0, so no source's real city can be lost to it.
	if ingestnorm.IsNotSet(value) || dimension == "city" && value == "0" {
		return ingestnorm.Unknown, country, "", false
	}
	resolve := s.Vocab.Region
	if dimension == "city" {
		resolve = s.Vocab.City
	}
	// * The resolved name is cleaned like every other string this pipeline stores (capped: stage 5's
	// * textclean.Clean, then the cap): it is the geo database's text, not the file's, and not the
	// * pipeline's to trust. An invalid UTF-8 byte in it would make Postgres refuse the whole batch.
	// * Parity with native ingest, which stores Lookup's name as it is, holds: Clean changes none of
	// * the production database's 78,604 city and 3,157 region names (measured 27-09-2026). A name
	// * that cleans to nothing is a miss, never an empty or invisible value.
	if name, ok := resolve(value); ok {
		if stored := capped(name); stored != "" {
			return stored, country, "", false
		}
	}
	return ingestnorm.Unknown, country, "", true
}

// normaliseReferrer is stage 6 for an acquisition row's referrer: the source's label through its
// vocabulary, then Pulse's convention (ingestnorm.ImportReferrer), then the cap — a host is at most
// 253 bytes by construction, a label is cut to 200.
func (s Scope) normaliseReferrer(value string) string {
	// * The acquisition cap's (other) tuple is a bucket, not a referrer: kept as it is, not left to
	// * the label rules happening to spell it the same.
	if value == database.DataImportOtherValue {
		return value
	}
	ref := ingestnorm.ImportReferrer(s.Vocab.Referrer(value), s.Site.Domain)
	if host, ok := ingestnorm.ImportReferrerHost(ref); ok && host == ref {
		return textclean.TruncateBytes(ref, maxReferrerHostBytes)
	}
	return textclean.TruncateBytes(ref, maxValueBytes)
}

// unknownOr is the dimension's Unknown for the source's "no value" (empty or "(not set)"), else f.
func unknownOr(value string, f func(string) string) string {
	if ingestnorm.IsNotSet(value) {
		return ingestnorm.Unknown
	}
	return f(value)
}

// capped cleans a vocabulary's output (a verbatim label is the file's) and cuts it to the value cap.
func capped(v string) string { return textclean.TruncateBytes(textclean.Clean(v), maxValueBytes) }

// utmTag is a utm_* column's value: the file's tag cleaned and capped, or nil when there is none — a
// source's placeholder ("(not set)", "(organic)", …) is no tag (§3.4).
func utmTag(p *string) *string {
	if p == nil {
		return nil
	}
	v := textclean.Clean(*p)
	if !vocab.IsRealTag(v) {
		return nil
	}
	v = textclean.TruncateBytes(v, maxUTMBytes)
	return &v
}

func cleanOr(p *string) string {
	if p == nil {
		return ""
	}
	return textclean.Clean(*p)
}

func intPtr(p *int64) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

// monthSpan is a month's first and last day, for a month given by its first day.
func monthSpan(month string) (string, string) {
	t, _ := time.Parse(time.DateOnly, month)
	return month, t.AddDate(0, 1, -1).Format(time.DateOnly)
}

func later(a, b string) string {
	if b > a {
		return b
	}
	return a
}

func earlier(a, b string) string {
	if b < a {
		return b
	}
	return a
}

// checkShape is stage 2. See Process.
func checkShape(s Scope, rows *BatchRows) *Refusal {
	bad := func(table string, i int, what string) *Refusal {
		return refuseRow(http.StatusBadRequest, CodeInvalidBatch, table, i, "%s row %d: %s", table, i, what)
	}
	outside := func(table string, i int) *Refusal {
		return refuseRow(http.StatusUnprocessableEntity, CodeRowOutsideStep, table, i,
			"%s row %d is dated outside this step (%s to %s)", table, i, s.StepStart, s.StepEnd)
	}
	dup := func(table string, i int) *Refusal {
		return refuseRow(http.StatusUnprocessableEntity, CodeDuplicateRow, table, i,
			"%s row %d repeats an earlier row's key: fold rows before sending", table, i)
	}
	inStep := func(day string) bool { return day >= s.StepStart && day <= s.StepEnd }

	seenDaily := map[string]bool{}
	for i, r := range rows.Daily {
		if _, ok := parseDay(r.Date); !ok {
			return bad(TableDaily, i, "date must be a day, YYYY-MM-DD")
		}
		if !counts(r.Visitors, r.Visits, r.Pageviews) || !nullableCounts(r.SrcBounces, r.SrcEngagementSeconds) {
			return bad(TableDaily, i, "visitors, visits and pageviews must be integers from 0 to 1,000,000,000")
		}
		if !inStep(*r.Date) {
			return outside(TableDaily, i)
		}
		if seenDaily[*r.Date] {
			return dup(TableDaily, i)
		}
		seenDaily[*r.Date] = true
	}

	seenMonthly := map[string]bool{}
	for i, r := range rows.Monthly {
		m, ok := parseDay(r.Month)
		if !ok || m.Day() != 1 {
			return bad(TableMonthly, i, "month must be the month's first day, YYYY-MM-01")
		}
		if r.FullMonth == nil || !counts(r.Visitors) {
			return bad(TableMonthly, i, "visitors (0 to 1,000,000,000) and full_month are required")
		}
		first, last := monthSpan(*r.Month)
		if *r.FullMonth && (first < s.RangeStart || last > s.RangeEnd) {
			return bad(TableMonthly, i, "a full_month row's month must lie wholly inside the import's range")
		}
		if last < s.StepStart || first > s.StepEnd {
			return outside(TableMonthly, i)
		}
		if seenMonthly[*r.Month] {
			return dup(TableMonthly, i)
		}
		seenMonthly[*r.Month] = true
	}

	type dimKey struct{ date, dimension, parent, value string }
	seenDims := map[dimKey]bool{}
	for i, r := range rows.Dimensions {
		if _, ok := parseDay(r.Date); !ok {
			return bad(TableDimensions, i, "date must be a day, YYYY-MM-DD")
		}
		if r.Dimension == nil || !importedDimension[*r.Dimension] {
			return bad(TableDimensions, i, "dimension must be one of page, entry_page, exit_page, country, region, city, device, browser, os, language, screen_resolution")
		}
		if r.Value == nil {
			return bad(TableDimensions, i, "value is required")
		}
		if r.Parent != nil && *r.Parent != "" && *r.Dimension != "region" && *r.Dimension != "city" {
			return bad(TableDimensions, i, "only a region or a city has a parent")
		}
		if !counts(r.Visitors) || !nullableCounts(r.Visits, r.Pageviews) {
			return bad(TableDimensions, i, "visitors, visits and pageviews must be integers from 0 to 1,000,000,000")
		}
		if !inStep(*r.Date) {
			return outside(TableDimensions, i)
		}
		k := dimKey{*r.Date, *r.Dimension, derefOr(r.Parent), *r.Value}
		if seenDims[k] {
			return dup(TableDimensions, i)
		}
		seenDims[k] = true
	}

	type acqKey struct{ date, referrer, source, medium, campaign string }
	seenAcq := map[acqKey]bool{}
	for i, r := range rows.Acquisition {
		if _, ok := parseDay(r.Date); !ok {
			return bad(TableAcquisition, i, "date must be a day, YYYY-MM-DD")
		}
		if r.Referrer == nil || r.SrcSource == nil || r.SrcMedium == nil || r.SrcCampaign == nil || r.SrcChannelGroup == nil {
			return bad(TableAcquisition, i, "referrer, src_source, src_medium, src_campaign and src_channel_group are required")
		}
		if !counts(r.Visitors, r.Visits, r.Pageviews) {
			return bad(TableAcquisition, i, "visitors, visits and pageviews must be integers from 0 to 1,000,000,000")
		}
		if !inStep(*r.Date) {
			return outside(TableAcquisition, i)
		}
		k := acqKey{*r.Date, *r.Referrer, *r.SrcSource, *r.SrcMedium, *r.SrcCampaign}
		if seenAcq[k] {
			return dup(TableAcquisition, i)
		}
		seenAcq[k] = true
	}

	// * Events: only on an import created with an event map, and only source events the map names —
	// * the browser maps every one before it creates the import, so an unmapped one is a client bug.
	// * (other), the cap's bucket, needs no entry (M2's bypass, M12-g).
	if len(rows.Events) > 0 && !s.Events {
		return refuseRow(http.StatusBadRequest, CodeInvalidBatch, TableEvents, 0,
			"this import was started without events: its batches carry no events table")
	}
	type eventKey struct{ date, source string }
	seenEvents := map[eventKey]bool{}
	for i, r := range rows.Events {
		if _, ok := parseDay(r.Date); !ok {
			return bad(TableEvents, i, "date must be a day, YYYY-MM-DD")
		}
		if r.SourceName == nil || textclean.Clean(*r.SourceName) == "" {
			return bad(TableEvents, i, "source_name is required")
		}
		if !counts(r.Count) || !nullableCounts(r.Visitors) {
			return bad(TableEvents, i, "count (0 to 1,000,000,000) is required; visitors is null or 0 to 1,000,000,000")
		}
		if !inStep(*r.Date) {
			return outside(TableEvents, i)
		}
		source := textclean.Clean(*r.SourceName)
		if _, mapped := s.EventMap[source]; !mapped && source != database.DataImportOtherValue {
			return refuseRow(http.StatusBadRequest, CodeRowOutsidePlan, TableEvents, i,
				"events row %d names a source event the import's event map does not", i)
		}
		k := eventKey{*r.Date, source}
		if seenEvents[k] {
			return dup(TableEvents, i)
		}
		seenEvents[k] = true
	}
	return nil
}

// counts reports whether every count is present and inside 0…MaxCount.
func counts(ps ...*int64) bool {
	for _, p := range ps {
		if p == nil || *p < 0 || *p > MaxCount {
			return false
		}
	}
	return true
}

// nullableCounts reports whether every count is null or inside 0…MaxCount.
func nullableCounts(ps ...*int64) bool {
	for _, p := range ps {
		if p != nil && (*p < 0 || *p > MaxCount) {
			return false
		}
	}
	return true
}

func derefOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
