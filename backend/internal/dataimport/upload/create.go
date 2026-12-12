package upload

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/eventname"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

// Refusal is a request the route refuses: the status, the stable code and a sentence. A row's refusal
// names its table and its index there (Row).
type Refusal struct {
	Status  int
	Code    string
	Message string
	Row     bool
	Table   string
	Index   int
}

func refuse(status int, code, format string, args ...any) *Refusal {
	return &Refusal{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

func refuseRow(status int, code, table string, index int, format string, args ...any) *Refusal {
	r := refuse(status, code, format, args...)
	r.Row, r.Table, r.Index = true, table, index
	return r
}

var (
	fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	skipReasonPattern  = regexp.MustCompile(`^[a-z_]{1,40}$`)
)

// maxSkipReasons is the most reasons a create request's skip report may name.
const maxSkipReasons = 32

// Create is a create request that passed its shape checks: what CreateUploadDataImport stores.
type Create struct {
	Source         string
	Kind           string
	SourceTimezone string
	RangeStart     string
	RangeEnd       string
	Steps          []database.UploadStep
	Fingerprint    string
	// Upload is flags.upload: {fingerprint, totals, skipped, visits_are_visitors}, plus {events,
	// event_map} for an import created with an event map (PULSE-120 M12).
	Upload json.RawMessage
	// Totals is the browser's preview, for the audit row.
	Totals Totals
}

// uploadFlags is flags.upload as stored.
//
// 🔑 Events and EventMap are omitted when the create carried no event_map, so an events-less import's
// flags.upload is BYTE FOR BYTE what a pre-M12 create stored (M12-c; TestValidateCreateEventMap).
type uploadFlags struct {
	Fingerprint       string           `json:"fingerprint"`
	Totals            Totals           `json:"totals"`
	Skipped           map[string]int64 `json:"skipped"`
	VisitsAreVisitors bool             `json:"visits_are_visitors"`
	// Events is the plan capability bit (M12-c): the import takes an `events` table.
	Events bool `json:"events,omitempty"`
	// EventMap is the validated, cleaned map (ValidateEventMap), present whenever Events is.
	EventMap *map[string]*string `json:"event_map,omitempty"`
}

// ValidateCreate checks a create request's shape and its source (design §3.12b M2-h(1), M2-r): every
// field present and typed, the source known, of an upload kind and enabled for upload, the range two
// dates in order, the fingerprint 64 lower-case hex, the skip report at most 32 reasons of
// `^[a-z_]{1,40}$` counted from zero. The source's timezone (CheckSourceTimezone), the window and the
// plan's tiling and caps (CreateUploadDataImport) are checked after, in M2-h's order.
func ValidateCreate(req *CreateRequest) (*Create, *Refusal) {
	if req.Source == nil || req.SourceTimezone == nil || req.RangeStart == nil || req.RangeEnd == nil ||
		req.Plan == nil || req.Fingerprint == nil || req.Totals == nil || req.Skipped == nil || req.VisitsAreVisitors == nil {
		return nil, refuse(http.StatusBadRequest, CodeInvalidPlan,
			"source, source_timezone, range_start, range_end, plan, fingerprint, totals, skipped and visits_are_visitors are all required")
	}
	kind, ok := sourceid.KindOf(*req.Source)
	if !ok || !sourceid.IsUploadKind(kind) || !sourceid.UploadEnabled(*req.Source) {
		return nil, refuse(http.StatusUnprocessableEntity, CodeSourceNotEnabled, "This source cannot be uploaded yet")
	}
	start, okStart := parseDay(req.RangeStart)
	end, okEnd := parseDay(req.RangeEnd)
	if !okStart || !okEnd || end.Before(start) {
		return nil, refuse(http.StatusBadRequest, CodeInvalidPlan, "range_start and range_end must be two days (YYYY-MM-DD) in order")
	}
	if !fingerprintPattern.MatchString(*req.Fingerprint) {
		return nil, refuse(http.StatusBadRequest, CodeInvalidPlan, "fingerprint must be 64 lower-case hexadecimal characters")
	}
	if len(req.Skipped) > maxSkipReasons {
		return nil, refuse(http.StatusBadRequest, CodeInvalidPlan, "skipped names more than %d reasons", maxSkipReasons)
	}
	for reason, n := range req.Skipped {
		if !skipReasonPattern.MatchString(reason) || n < 0 {
			return nil, refuse(http.StatusBadRequest, CodeInvalidPlan, "skipped must map reasons like bad_timestamp to counts from 0")
		}
	}
	t := req.Totals
	if t.Rows == nil || t.Visitors == nil || t.Pageviews == nil || t.Rows.Daily == nil || t.Rows.Monthly == nil ||
		t.Rows.Dimensions == nil || t.Rows.Acquisition == nil || *t.Visitors < 0 || *t.Pageviews < 0 ||
		*t.Rows.Daily < 0 || *t.Rows.Monthly < 0 || *t.Rows.Dimensions < 0 || *t.Rows.Acquisition < 0 ||
		(t.Rows.Events != nil && *t.Rows.Events < 0) {
		return nil, refuse(http.StatusBadRequest, CodeInvalidPlan,
			"totals must carry rows {daily, monthly, dimensions, acquisition[, events]}, visitors and pageviews, each from 0")
	}
	var eventMap *map[string]*string
	if req.EventMap != nil {
		m, r := ValidateEventMap(*req.EventMap)
		if r != nil {
			return nil, r
		}
		eventMap = &m
	}
	steps := make([]database.UploadStep, len(req.Plan))
	for i, s := range req.Plan {
		if s.Start == nil || s.End == nil || s.Parts == nil {
			return nil, refuse(http.StatusBadRequest, CodeInvalidPlan, "plan step %d must carry start, end and parts", i)
		}
		steps[i] = database.UploadStep{Start: *s.Start, End: *s.End, Parts: *s.Parts}
	}
	upload, err := json.Marshal(uploadFlags{Fingerprint: *req.Fingerprint, Totals: *req.Totals, Skipped: req.Skipped,
		VisitsAreVisitors: *req.VisitsAreVisitors, Events: eventMap != nil, EventMap: eventMap})
	if err != nil {
		return nil, refuse(http.StatusBadRequest, CodeInvalidPlan, "the request could not be stored")
	}
	return &Create{
		Source: *req.Source, Kind: kind, SourceTimezone: *req.SourceTimezone,
		RangeStart: *req.RangeStart, RangeEnd: *req.RangeEnd, Steps: steps, Fingerprint: *req.Fingerprint,
		Upload: upload, Totals: *req.Totals,
	}, nil
}

// CheckSourceTimezone resolves the zone an upload's days were counted in (M2-g): an IANA name
// time.LoadLocation knows ("" and "Local" are not names), and for an upload_raw source the site's own
// zone, because the browser buckets raw rows into the site's days itself.
func CheckSourceTimezone(tz, kind string, site *database.Site) (*time.Location, *Refusal) {
	loc, err := time.LoadLocation(tz)
	if tz == "" || tz == "Local" || err != nil {
		return nil, refuse(http.StatusUnprocessableEntity, CodeBadSourceTimezone, "source_timezone must be an IANA time zone such as Europe/Brussels")
	}
	if kind == sourceid.KindUploadRaw && tz != SiteTimezone(site) {
		return nil, refuse(http.StatusUnprocessableEntity, CodeBadSourceTimezone,
			"This source's days are counted in your site's time zone, %s", SiteTimezone(site))
	}
	return loc, nil
}

// SiteTimezone is the site's zone name, UTC when unset (database.SiteLocation's fallback).
func SiteTimezone(site *database.Site) string {
	if site == nil || site.Timezone == "" {
		return "UTC"
	}
	return database.SiteLocation(site).String()
}

// Window is the range of source days an upload may cover now (M2-g): From is the site's history
// window floor (database.RetentionFloorDay, the day the read seam clips imported history at — nil
// when the site keeps everything); Through is the day before the first day Pulse measured, on the
// source's calendar, else yesterday there. Both are nil when nothing is importable.
type Window struct {
	From    *string
	Through *string
}

// ComputeWindow is the window for a site, in the source's zone, at now. nativeAt is the site's first
// counted native pageview (database.FirstCountedPageviewAt), nil when it has none.
func ComputeWindow(site *database.Site, source *time.Location, now time.Time, nativeAt *time.Time) Window {
	through := dayOf(now.In(source)).AddDate(0, 0, -1)
	if nativeAt != nil {
		if n := dayOf(nativeAt.In(source)).AddDate(0, 0, -1); n.Before(through) {
			through = n
		}
	}
	t := through.Format(time.DateOnly)
	w := Window{Through: &t}
	if floor := database.RetentionFloorDay(site, now); floor != "" {
		w.From = &floor
		if floor > t {
			return Window{}
		}
	}
	return w
}

// Contains reports whether [start, end] lies inside the window.
func (w Window) Contains(start, end string) bool {
	if w.Through == nil || end > *w.Through {
		return false
	}
	return w.From == nil || start >= *w.From
}

// NativeDay is the first day, on the source's calendar, that Pulse measured: rows dated on or after
// it are dropped as pulse_measured. "" when the site has no counted pageview.
func NativeDay(nativeAt *time.Time, source *time.Location) string {
	if nativeAt == nil {
		return ""
	}
	return dayOf(nativeAt.In(source)).Format(time.DateOnly)
}

func dayOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// parseDay reads a strict YYYY-MM-DD.
func parseDay(s *string) (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.DateOnly, *s)
	if err != nil || t.Format(time.DateOnly) != *s {
		return time.Time{}, false
	}
	return t, true
}

// MaxEventMapEntries and MaxSourceNameChars bound an event map (§3.12m12b.2): at most this many source
// events, each named in at most this many characters once cleaned — imported_events.source_name's
// CHECK, so a stored key always fits the column.
const (
	MaxEventMapEntries = 10000
	MaxSourceNameChars = 200
)

// ValidateEventMap is §3.12m12b.2's server-side check of an event map (D9: the server re-applies every
// rule), shared by an upload's create and a Matomo confirm. Every key must be non-empty once cleaned
// (textclean.Clean, the rule every stored string passes) and at most 200 characters; at most 10,000
// entries; each value null ("do not import") or a name eventname.ImportTarget accepts — a valid Pulse
// name, none of pageview, the pulse_* autocapture names or the retired set. Two keys that clean to
// the same name are refused: the batch's cleaned source name must find exactly one entry. Returns the
// map keyed by the CLEANED names, which is what is stored, or 400 invalid_event_map.
func ValidateEventMap(in map[string]*string) (map[string]*string, *Refusal) {
	bad := func(format string, args ...any) (map[string]*string, *Refusal) {
		return nil, refuse(http.StatusBadRequest, CodeInvalidEventMap, format, args...)
	}
	if len(in) > MaxEventMapEntries {
		return bad("event_map names %d events, at most %d", len(in), MaxEventMapEntries)
	}
	out := make(map[string]*string, len(in))
	for raw, target := range in {
		key := textclean.Clean(raw)
		switch {
		case key == "":
			return bad("event_map has a source event with no name")
		case utf8.RuneCountInString(key) > MaxSourceNameChars:
			return bad("event_map names a source event longer than %d characters", MaxSourceNameChars)
		}
		if _, dup := out[key]; dup {
			return bad("event_map names the source event %q twice", key)
		}
		if target != nil {
			if why := eventname.ImportTarget(*target); why != "" {
				return bad("event_map maps %q to %q: %s", key, *target, why)
			}
			v := *target
			target = &v
		}
		out[key] = target
	}
	return out, nil
}
