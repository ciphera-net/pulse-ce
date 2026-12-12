package matomo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

// * Matomo's events (PULSE-120 M12; design §3.12m12 M12-h, the build contract §3.12m12b.5).
// *
// * A Matomo event is (category, action, name). Pulse imports it by NAME: Events.getName's top-level
// * rows, one per event name a day, with nb_events (how many times it fired) and nb_uniq_visitors
// * (how many people fired it that day). Goals are not read — the events already carry the counts,
// * and Goals.get's conversions would count them twice (M12-h).
// *
// * The names are not in the browser, so the confirm step fetches them first (ListEventNames, the
// * events preview) and the customer maps each to a Pulse name; confirm stores the map as
// * flags.event_map, and each step then reads Events.getName beside its eighteen reports and names
// * every row from that map, through the pipeline an upload's events pass.

// mEventNames is the events report: read by a step only when the import has an event map.
const mEventNames = "Events.getName"

var _ dataimport.EventLister = (*Adapter)(nil)

// eventRow is one row of Events.getName (not flattened: one row per event name). A row with no
// segment labelled "Others" is the archive-cap summary row, as in every other report.
type eventRow struct {
	Label          matomoString  `json:"label"`
	Segment        *string       `json:"segment"`
	NbEvents       matomoNumber  `json:"nb_events"`
	NbUniqVisitors *matomoNumber `json:"nb_uniq_visitors"`
}

func (r eventRow) isSummary() bool { return r.Segment == nil && r.Label.str() == summaryRowLabel }

// eventKey is the name an event is keyed by everywhere Pulse holds it: the preview's source_name,
// the event map's key and imported_events.source_name — the label cleaned as every stored string is
// (textclean.Clean), then cut to upload.MaxSourceNameChars characters so it always fits the map's key
// rule and the column. The preview and the step both key through here, so they cannot disagree. ""
// for a label with nothing visible in it, which no map can name.
func eventKey(label string) string {
	key := textclean.Clean(label)
	if r := []rune(key); len(r) > upload.MaxSourceNameChars {
		key = string(r[:upload.MaxSourceNameChars])
	}
	return key
}

// ListEventNames implements dataimport.EventLister (§3.12m12b.5): Events.getName ONCE over [from,
// through] as a single range — one flat table, the preview's shape — each name keyed by eventKey
// with its nb_events added up. The summary row is left out: it is not an event a customer can name,
// and a step folds it into (other) whatever the map says.
func (a *Adapter) ListEventNames(ctx context.Context, job dataimport.Job, from, through string) ([]dataimport.EventCount, error) {
	in, err := a.instanceFor(job)
	if err != nil {
		return nil, err
	}
	if _, err := strconv.ParseUint(job.PropertyID, 10, 32); err != nil {
		return nil, fmt.Errorf("matomo: the property id %q is not a site id", job.PropertyID)
	}
	body, err := in.post(ctx, url.Values{
		"method": {mEventNames}, "idSite": {job.PropertyID}, "period": {"range"}, "date": {from + "," + through},
		"filter_limit": {"-1"}, "format_metrics": {"0"}, "language": {reportLanguage},
	}, reportTimeout, reportHeaderTimeout, reportBodyCap)
	if err != nil {
		return nil, classify(err, a.now())
	}
	var rows []eventRow
	if !jsonArray(body) {
		return nil, fmt.Errorf("matomo: %s over a range is not a table", mEventNames)
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("matomo: %s: %w", mEventNames, err)
	}
	at := map[string]int{}
	var out []dataimport.EventCount
	for _, r := range rows {
		key := eventKey(r.Label.str())
		if r.isSummary() || key == "" {
			continue
		}
		if i, ok := at[key]; ok {
			out[i].Count += int64(r.NbEvents)
			continue
		}
		at[key] = len(out)
		out = append(out, dataimport.EventCount{SourceName: key, Count: int64(r.NbEvents)})
	}
	return out, nil
}

// errNoEventMap: the import's flags carry an event map that does not decode — flags Pulse wrote,
// so a bug, never the customer's.
var errNoEventMap = errors.New("matomo: the import's flags.event_map does not decode")

// eventMapOf is the import's stored event map (flags.event_map), nil when it has none: an import
// confirmed before M12, or without a map, reads no events.
func eventMapOf(flags json.RawMessage) (map[string]*string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	var f struct {
		EventMap *map[string]*string `json:"event_map"`
	}
	if err := json.Unmarshal(flags, &f); err != nil {
		return nil, fmt.Errorf("%w: %v", errNoEventMap, err)
	}
	if f.EventMap == nil {
		return nil, nil
	}
	if *f.EventMap == nil {
		return map[string]*string{}, nil
	}
	return *f.EventMap, nil
}

// mapEvents maps a step's Events.getName rows onto the pipeline's events table: count = nb_events,
// visitors = nb_uniq_visitors (null where Matomo sends none). A name the map does not hold — the
// preview listed at most 10,000, and a name can first fire after the customer confirmed — joins the
// day's (other) row with Matomo's own summary row: counted, never lost, and never refused, because
// the customer cannot fix a name that did not exist when they mapped. Everything else (the null
// "leave it out", the window, the cap) is the pipeline's, as for an upload.
func (b *builder) mapEvents(d *stepReports) {
	type acc struct {
		visitors *int64
		count    int64
		seen     bool
	}
	days := map[string]map[string]*acc{}
	for date, rows := range d.events {
		for _, r := range rows {
			b.sourceRows++
			key := eventKey(r.Label.str())
			if _, mapped := d.eventMap[key]; r.isSummary() || key == "" || !mapped {
				key = b.other()
			}
			if days[date] == nil {
				days[date] = map[string]*acc{}
			}
			a := days[date][key]
			if a == nil {
				a = &acc{}
				days[date][key] = a
			}
			var visitors *int64
			if r.NbUniqVisitors != nil {
				v := int64(*r.NbUniqVisitors)
				visitors = &v
			}
			if !a.seen {
				a.visitors, a.seen = visitors, true
			} else {
				a.visitors = addBothOrNull(a.visitors, visitors)
			}
			a.count += int64(r.NbEvents)
		}
	}
	for date, names := range days {
		for key, a := range names {
			b.events = append(b.events, upload.EventRow{Date: ptr(date), SourceName: ptr(key), Visitors: a.visitors, Count: ptr(a.count)})
		}
	}
}

// addBothOrNull adds two unique counts, NULL once either lacks one (a partial sum presented as a count
// would be an undercount nobody could see).
func addBothOrNull(a, b *int64) *int64 {
	if a == nil || b == nil {
		return nil
	}
	v := *a + *b
	return &v
}

// capEvents is the pulled step's per-day cap (§3.12m12b.3): a Matomo step holds its days whole, so the
// in-memory cap is exact.
func capEvents(rows database.ImportedRows) (database.ImportedRows, bool) {
	capped, folded := database.CapImportedEvents(rows.Events)
	rows.Events = capped
	return rows, folded > 0
}
