// Package upload is the server half of an uploaded import (PULSE-107; design
// an internal note §3.12b): the wire contract (M2-r), the
// validation of a create request and of each batch, and the pipeline every batch row passes before
// it is written (M2-l).
//
// 🔑 THE BROWSER PARSES; THE SERVER RE-APPLIES EVERY RULE (ruling D9). The customer's browser
// reads the export and sends only per-day aggregates, already folded, windowed and mapped. None of
// that is trusted: every row is checked for shape, re-windowed against the site's history window and
// the day Pulse's own measurement starts, gated by the site's collection settings, cleaned, and
// normalised into the values native ingest stores. A dropped row is COUNTED by reason, never silent.
//
// 🔑 NO RAW ROW CAN REACH PULSE, BY CONSTRUCTION (M2-q). The batch types below have no field that
// could carry an event — no timestamp finer than a day, no session, visit or visitor id, no address,
// user agent or title — and the decoder refuses a field they do not declare
// (TestTheBatchCarriesNoFieldThatCouldHoldARawRow pins the allowlist).
package upload

// MaxImportBatchRows is the most rows one batch may carry across its tables (M2-e), checked
// before anything is read or written; the browser packs up to it. With the global 1 MiB body reader
// it bounds every batch's work.
const MaxImportBatchRows = 5000

// MaxCount is the largest count a row may carry (M2-k): 0 ≤ n ≤ 1,000,000,000.
const MaxCount = 1_000_000_000

// Error codes the batch and create routes answer with (§3.8 and §3.12b, the M2-r wire contract), in
// `code` beside the `error` sentence. Stable: the frontend maps each to words.
const (
	CodeInvalidBatch       = "invalid_batch"
	CodeInvalidPlan        = "invalid_plan"
	CodeNotFound           = "not_found"
	CodeImportExists       = "import_exists"
	CodeBatchOutOfOrder    = "batch_out_of_order"
	CodePlanMismatch       = "plan_mismatch"
	CodeImportNotActive    = "import_not_active"
	CodeNativeOverlap      = "native_overlap"
	CodeBatchTooLarge      = "batch_too_large"
	CodeRangeOutsideWindow = "range_outside_window"
	CodeRowOutsideStep     = "row_outside_step"
	CodeDuplicateRow       = "duplicate_row"
	CodePlanTooLarge       = "plan_too_large"
	CodeBadSourceTimezone  = "bad_source_timezone"
	CodeSourceNotEnabled   = "source_not_enabled"
	// CodeInvalidEventMap: a create's (or a Matomo confirm's) event_map fails §3.12m12b.2 (PULSE-120).
	CodeInvalidEventMap = "invalid_event_map"
	// CodeRowOutsidePlan: an events row names a source event the stored event_map has no entry for —
	// a client bug: the browser maps every source event before it creates the import.
	CodeRowOutsidePlan = "row_outside_plan"
	// CodeFirstVisitRequired: a request that would create or start a NEW import, for a site Pulse has not counted a
	// visit from yet, from a team with the setup flow's beta (409; api.importWaitsForFirstVisit). Every source answers
	// it on its create or start route, and GA4's callback lands the Google window with it as ?ga4=.
	CodeFirstVisitRequired = "first_visit_required"
)

// Skip reasons: why the server dropped a row. Counted in each batch's response and summed into
// data_imports.flags.skipped (the parser's own reasons are the browser's, in flags.upload.skipped).
const (
	SkipOutsideHistoryWindow = "outside_history_window"
	SkipPulseMeasured        = "pulse_measured"
	SkipCollectionOff        = "collection_off"
	SkipInvalidPath          = "invalid_path"
	SkipPageRuleExcluded     = "page_rule_excluded"
	SkipNeedsPlaceNames      = "needs_place_names"
	// SkipEventExcluded: the customer switched this source event off on the confirm step (its map
	// value is null), so its rows are dropped here (PULSE-120 M12-i).
	SkipEventExcluded = "event_excluded"
)

// The tables' names, as a batch's `rows` keys them and as an error's `table` names one.
const (
	TableDaily       = "daily"
	TableMonthly     = "monthly"
	TableDimensions  = "dimensions"
	TableAcquisition = "acquisition"
	TableEvents      = "events"
)

// CreateRequest is POST /sites/:id/data-imports. Every field is required; pointers tell a field
// that is absent from one that is zero.
type CreateRequest struct {
	Source         *string    `json:"source"`
	SourceTimezone *string    `json:"source_timezone"`
	RangeStart     *string    `json:"range_start"`
	RangeEnd       *string    `json:"range_end"`
	Plan           []PlanStep `json:"plan"`
	Fingerprint    *string    `json:"fingerprint"`
	Totals         *Totals    `json:"totals"`
	// Skipped is the browser parser's skip report: counts by reason, never content or line numbers.
	Skipped           map[string]int64 `json:"skipped"`
	VisitsAreVisitors *bool            `json:"visits_are_visitors"`
	// EventMap is the confirmed mapping of the file's source event names to Pulse names, null for "do
	// not import" (PULSE-120 M12-b, §3.12m12b.2). OPTIONAL: present — even {} — the import reads events
	// (flags.upload.events); absent or null, it is an events-less import, as every pre-M12 client's is.
	EventMap *map[string]*string `json:"event_map"`
}

// PlanStep is one step of the plan the browser computed: a contiguous day range whose rows arrive
// in `parts` batches.
type PlanStep struct {
	Start *string `json:"start"`
	End   *string `json:"end"`
	Parts *int    `json:"parts"`
}

// Totals is the browser's preview of what the file holds, shown on the confirm screen. Stored for
// display and audit only, never trusted for anything else.
type Totals struct {
	Rows      *TotalRows `json:"rows"`
	Visitors  *int64     `json:"visitors"`
	Pageviews *int64     `json:"pageviews"`
}

// TotalRows counts the rows the plan will send, per table.
type TotalRows struct {
	Daily       *int64 `json:"daily"`
	Monthly     *int64 `json:"monthly"`
	Dimensions  *int64 `json:"dimensions"`
	Acquisition *int64 `json:"acquisition"`
	// Events is the events rows the plan will send (PULSE-120 M12); optional, absent before M12.
	Events *int64 `json:"events,omitempty"`
}

// BatchRequest is POST /sites/:id/data-imports/:importId/batches: the rows of one (step, part).
type BatchRequest struct {
	Step        *int    `json:"step"`
	Part        *int    `json:"part"`
	Fingerprint *string `json:"fingerprint"`
	// Rows may be absent or hold no table: an empty batch is valid and advances the cursor.
	Rows *BatchRows `json:"rows"`
}

// BatchRows is a batch's rows, per table. Each table is optional (absent = empty).
type BatchRows struct {
	Daily       []DailyRow       `json:"daily"`
	Monthly     []MonthlyRow     `json:"monthly"`
	Dimensions  []DimensionRow   `json:"dimensions"`
	Acquisition []AcquisitionRow `json:"acquisition"`
	// Events is the per-day events table (PULSE-120 M12, §3.12m12b.3). Allowed only on an import created
	// with an event_map (flags.upload.events).
	Events []EventRow `json:"events"`
}

// DailyRow is one day's totals. src_bounces and src_engagement_seconds are the source's own figures,
// stored and never displayed (D2); null when the source has none.
type DailyRow struct {
	Date                 *string `json:"date"`
	Visitors             *int64  `json:"visitors"`
	Visits               *int64  `json:"visits"`
	Pageviews            *int64  `json:"pageviews"`
	SrcBounces           *int64  `json:"src_bounces"`
	SrcEngagementSeconds *int64  `json:"src_engagement_seconds"`
}

// MonthlyRow is a month's unique visitors, only where the source counted a genuine month-level
// figure. month is the month's first day.
type MonthlyRow struct {
	Month     *string `json:"month"`
	Visitors  *int64  `json:"visitors"`
	FullMonth *bool   `json:"full_month"`
}

// DimensionRow is one value of one dimension on one day. parent is the country code of a region or
// a city ("" otherwise, the default). visits and pageviews are null where the source does not
// measure them for this dimension. For entry and exit pages, visits carries the source's entrances or
// exits and pageviews its pageviews, never swapped (M2-k).
type DimensionRow struct {
	Date      *string `json:"date"`
	Dimension *string `json:"dimension"`
	Parent    *string `json:"parent"`
	Value     *string `json:"value"`
	Visitors  *int64  `json:"visitors"`
	Visits    *int64  `json:"visits"`
	Pageviews *int64  `json:"pageviews"`
}

// AcquisitionRow is one traffic source on one day. referrer is the source's own origin value as its
// file has it (a label such as "Google" or "Direct / None", or a hostname; "" = none): only the
// server maps it onto Pulse's convention. src_* are the source's labels verbatim ("" when none);
// utm_* are the file's tags, or null.
type AcquisitionRow struct {
	Date            *string `json:"date"`
	Referrer        *string `json:"referrer"`
	UTMSource       *string `json:"utm_source"`
	UTMMedium       *string `json:"utm_medium"`
	UTMCampaign     *string `json:"utm_campaign"`
	SrcSource       *string `json:"src_source"`
	SrcMedium       *string `json:"src_medium"`
	SrcCampaign     *string `json:"src_campaign"`
	SrcChannelGroup *string `json:"src_channel_group"`
	Visitors        *int64  `json:"visitors"`
	Visits          *int64  `json:"visits"`
	Pageviews       *int64  `json:"pageviews"`
}

// EventRow is one of the source's events on one day: how many times it fired (count) and, where the
// source counts them, how many people fired it (visitors, null otherwise). source_name is the SOURCE's
// label as its file has it; the client never sends a Pulse name — the server names the row from the
// import's stored event_map (M12-b), so a batch cannot store an event under a name nobody confirmed.
type EventRow struct {
	Date       *string `json:"date"`
	SourceName *string `json:"source_name"`
	Visitors   *int64  `json:"visitors"`
	Count      *int64  `json:"count"`
}

// Count is the number of rows across the tables.
func (r *BatchRows) Count() int {
	if r == nil {
		return 0
	}
	return len(r.Daily) + len(r.Monthly) + len(r.Dimensions) + len(r.Acquisition) + len(r.Events)
}
