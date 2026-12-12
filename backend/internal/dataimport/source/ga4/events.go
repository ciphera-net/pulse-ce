package ga4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

// * GA4's events (M5-h, M12-h's deferred half; §3.12m12b.5). The confirm step's mapping lists them
// * through the existing events-preview route (ListEventNames), and each month's events step reads
// * date × eventName with eventCount and totalUsers, named from the stored map through the pipeline an
// * upload's events pass. GA4's names are case-sensitive: "Sign_Up" and "sign_up" are two source names,
// * two rows, and may map to one Pulse name, which the read sums (M12-b).
// *
// * GA4's four housekeeping events (page_view, session_start, first_visit, user_engagement) are never
// * listed and never imported: filtered out of every events request, and skipped again if one arrives.
// * The frontend's built-in suggestions (click → outbound_link, file_download → file_download) need
// * nothing here: the map the customer confirms is what names a row.

var _ dataimport.EventLister = (*Adapter)(nil)

// ListEventNames implements dataimport.EventLister: eventName × eventCount over [from, through] with the
// import's filter and the housekeeping events excluded, most counted first, keyed by eventKey.
func (a *Adapter) ListEventNames(ctx context.Context, job dataimport.Job, from, through string) ([]dataimport.EventCount, error) {
	s, err := a.open(job)
	if err != nil {
		return nil, err
	}
	f, err := a.filterFor(ctx, s, job)
	if err != nil {
		return nil, classify(err, a.now())
	}
	req := reportRequest(from, through, []string{"eventName"}, []string{"eventCount"},
		f.expression(notIn("eventName", housekeepingEvents)), 0, dataimport.MaxPreviewEvents)
	req.OrderBys = []orderBy{{Metric: &metricOrder{MetricName: "eventCount"}, Desc: true}, {Dimension: &dimensionOrder{DimensionName: "eventName"}}}
	var out runReportResponse
	if err := s.call(ctx, http.MethodPost, a.ep.Data+"/"+job.PropertyID+":runReport", req, &out, reportTimeout); err != nil {
		return nil, classify(err, a.now())
	}
	at := map[string]int{}
	var events []dataimport.EventCount
	for _, r := range out.Rows {
		if len(r.DimensionValues) < 1 || len(r.MetricValues) < 1 {
			continue
		}
		name := r.DimensionValues[0].Value
		key := eventKey(name)
		if isHousekeeping(name) || key == "" || key == "(other)" {
			continue
		}
		n := metricInt(r.MetricValues[0].Value)
		if i, ok := at[key]; ok {
			events[i].Count += n
			continue
		}
		at[key] = len(events)
		events = append(events, dataimport.EventCount{SourceName: key, Count: n})
	}
	return events, nil
}

// eventKey is the name an event is keyed by everywhere Pulse holds it (the preview's source_name, the
// map's key, imported_events.source_name): GA4's name cleaned, cut to upload.MaxSourceNameChars.
func eventKey(name string) string {
	key := textclean.Clean(name)
	if r := []rune(key); len(r) > upload.MaxSourceNameChars {
		key = string(r[:upload.MaxSourceNameChars])
	}
	return key
}

var errNoEventMap = errors.New("ga4: the import's flags.event_map does not decode")

// eventMapOf is the import's stored event map (flags.event_map), nil when it has none.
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
