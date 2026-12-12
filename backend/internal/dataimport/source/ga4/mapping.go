package ga4

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
)

// * The mapping (M5-g, design §3.4) is GA4's own part only: which report row becomes which Pulse row,
// * and the folds GA4's finer rows need. Everything Pulse applies to every source — cleaning, (not set)
// * to Unknown, the site's collection settings and page rules, the vocabulary (browser and OS names,
// * the in-app browser collapse, the referrer hostname table), the utm_medium normalisation, the
// * history window, the caps — is the pipeline's (processRows), so a GA4 row and an uploaded row pass
// * one set of rules.

// Skip reasons the mapping adds (the pipeline's are upload.Skip*).
const (
	// skipHousekeepingEvent: one of GA4's four bookkeeping events reached a step despite the filter.
	skipHousekeepingEvent = "event_housekeeping"
	// skipBadDate: a row dated outside the day format (never observed; counted, not guessed).
	skipBadDate = "invalid_date"
)

// autoMediums are the mediums GA4 assigns itself to untagged traffic: not a tag somebody set.
var autoMediums = map[string]bool{"organic": true, "referral": true}

type mapped struct {
	rows    *upload.BatchRows
	skipped map[string]int
}

type dimKey struct{ date, dimension, parent, value string }

type dimAcc struct {
	visitors          int64
	visits, pageviews *int64
}

type acqKey struct{ date, referrer, source, medium, campaign string }

type acqAcc struct {
	channel                           string
	utmSource, utmMedium, utmCampaign *string
	visitors, visits, pageviews       int64
}

type eventAcc struct {
	visitors *int64
	count    int64
	seen     bool
}

// builder folds rows sharing a client key: the pipeline refuses one key twice in a batch. Summing
// visitors over finer rows (a path over its hostnames, two channel groups of one source) can count a
// visitor seen in both twice — the within-day caveat every source's fold accepts (M2-o).
type builder struct {
	def     reportDef
	metric  map[string]int
	daily   map[string]*upload.DailyRow
	monthly map[string]*upload.MonthlyRow
	dims    map[dimKey]*dimAcc
	acq     map[acqKey]*acqAcc
	events  map[[2]string]*eventAcc
	skipped map[string]int
}

// num is metric name's value in a row, strictly: a value that does not parse fails the step (the
// numbers are the customer's history, never silently a 0).
func (b *builder) num(r reportRow, name string) (int64, error) {
	i, ok := b.metric[name]
	if !ok {
		return 0, fmt.Errorf("ga4: %s has no metric %s", b.def.name, name)
	}
	s := strings.TrimSpace(r.MetricValues[i].Value)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n >= 0 {
		return n, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f >= 0 && f < 1e15 {
		return int64(f + 0.5), nil
	}
	return 0, fmt.Errorf("ga4: %s answered %s = %q, not a count", b.def.name, name, truncate(s))
}

func (b *builder) dim(date, dimension, parent, value string, visitors int64, visits, pageviews *int64) {
	k := dimKey{date, dimension, parent, value}
	a := b.dims[k]
	if a == nil {
		a = &dimAcc{}
		b.dims[k] = a
	}
	a.visitors += visitors
	a.visits = addNullable(a.visits, visits)
	a.pageviews = addNullable(a.pageviews, pageviews)
}

// mapReport maps one page of one report onto the pipeline's wire shape.
func mapReport(def reportDef, rows []reportRow, sc *stepScope) (*mapped, error) {
	b := &builder{def: def, metric: map[string]int{}, daily: map[string]*upload.DailyRow{}, monthly: map[string]*upload.MonthlyRow{},
		dims: map[dimKey]*dimAcc{}, acq: map[acqKey]*acqAcc{}, events: map[[2]string]*eventAcc{}, skipped: map[string]int{}}
	for i, m := range def.metrics {
		b.metric[m] = i
	}
	for _, r := range rows {
		if err := b.row(r, sc); err != nil {
			return nil, err
		}
	}
	return b.result(), nil
}

func (b *builder) row(r reportRow, sc *stepScope) error {
	dims := make([]string, len(r.DimensionValues))
	for i, v := range r.DimensionValues {
		dims[i] = v.Value
	}
	if b.def.name == ReportMonthly {
		month, ok := gaMonth(dims[0])
		if !ok {
			b.skipped[skipBadDate]++
			return nil
		}
		users, err := b.num(r, "totalUsers")
		if err != nil {
			return err
		}
		first, last := monthBounds(month)
		// * A genuine month-level unique count, but a month only the step's whole calendar month may
		// * claim: a clipped first or last month of the range is a partial count (§3.6).
		full := sc.from == first && sc.through == last
		b.monthly[month] = &upload.MonthlyRow{Month: ptr(month), Visitors: ptr(users), FullMonth: ptr(full)}
		return nil
	}
	date, ok := gaDay(dims[0])
	if !ok {
		b.skipped[skipBadDate]++
		return nil
	}
	switch b.def.name {
	case ReportDaily:
		users, err1 := b.num(r, "totalUsers")
		sessions, err2 := b.num(r, "sessions")
		views, err3 := b.num(r, "screenPageViews")
		engaged, err4 := b.num(r, "engagedSessions")
		seconds, err5 := b.num(r, "userEngagementDuration")
		if err := firstErr(err1, err2, err3, err4, err5); err != nil {
			return err
		}
		// * Stored, never shown (D2): GA4's bounce is a session that was not engaged, which is not
		// * Pulse's bounce (a visit with one pageview).
		bounces := max(sessions-engaged, 0)
		b.daily[date] = &upload.DailyRow{Date: ptr(date), Visitors: ptr(users), Visits: ptr(sessions), Pageviews: ptr(views),
			SrcBounces: ptr(bounces), SrcEngagementSeconds: ptr(seconds)}
	case ReportPages:
		// * Summed over the kept hostnames (§3.4): Pulse keys a page by its path alone.
		views, err1 := b.num(r, "screenPageViews")
		users, err2 := b.num(r, "totalUsers")
		if err := firstErr(err1, err2); err != nil {
			return err
		}
		b.dim(date, "page", "", dims[2], users, nil, ptr(views))
	case ReportEntryPages:
		// * An entry row's visits are its sessions; it carries no pageviews figure (Pulse's entry-page
		// * pageviews field holds visits at read time, §3.4).
		sessions, err1 := b.num(r, "sessions")
		users, err2 := b.num(r, "totalUsers")
		if err := firstErr(err1, err2); err != nil {
			return err
		}
		b.dim(date, "entry_page", "", dims[1], users, ptr(sessions), nil)
	case ReportAcquisition:
		source, medium, campaign, channel := dims[1], dims[2], dims[3], dims[4]
		if source == "(direct)" {
			// * Direct traffic is the direct report's, split Direct / Shared Link by landing page.
			return nil
		}
		users, sessions, views, err := b.traffic(r)
		if err != nil {
			return err
		}
		k := acqKey{date: date, referrer: source, source: source, medium: medium, campaign: campaign}
		a := b.acq[k]
		if a == nil {
			a = &acqAcc{channel: channel}
			a.utmSource, a.utmMedium, a.utmCampaign = tags(source, medium, campaign)
			b.acq[k] = a
		}
		a.visitors += users
		a.visits += sessions
		a.pageviews += views
	case ReportDirect:
		users, sessions, views, err := b.traffic(r)
		if err != nil {
			return err
		}
		// * Native's rule (events.go): a no-referrer visit is Direct only when it lands on "/", and a
		// * Shared Link otherwise. A landing page GA4 does not know is Direct: no path, no link.
		label := ingestnorm.Direct
		if lp := dims[1]; !ingestnorm.IsNotSet(lp) {
			if path, ok := ingestnorm.ImportPath(lp); ok {
				label = ingestnorm.NoReferrerLabel(path)
			} else {
				label = ingestnorm.SharedLink
			}
		}
		k := acqKey{date: date, referrer: label, source: "(direct)", medium: "(none)", campaign: "(direct)"}
		a := b.acq[k]
		if a == nil {
			a = &acqAcc{channel: "Direct"}
			b.acq[k] = a
		}
		a.visitors += users
		a.visits += sessions
		a.pageviews += views
	case ReportCountries:
		users, sessions, views, err := b.traffic(r)
		if err != nil {
			return err
		}
		b.dim(date, "country", "", dims[1], users, ptr(sessions), ptr(views))
	case ReportRegions, ReportCities:
		users, sessions, views, err := b.traffic(r)
		if err != nil {
			return err
		}
		dimension := "region"
		if b.def.name == ReportCities {
			dimension = "city"
		}
		b.dim(date, dimension, dims[1], dims[2], users, ptr(sessions), ptr(views))
	case ReportDevices, ReportBrowsers, ReportOS, ReportLanguages, ReportScreens:
		users, sessions, views, err := b.traffic(r)
		if err != nil {
			return err
		}
		b.dim(date, simpleDimension[b.def.name], "", dims[1], users, ptr(sessions), ptr(views))
	case ReportEvents:
		return b.event(date, dims[1], r, sc)
	default:
		return fmt.Errorf("ga4: no mapping for report %q", b.def.name)
	}
	return nil
}

var simpleDimension = map[string]string{
	ReportDevices: "device", ReportBrowsers: "browser", ReportOS: "os", ReportLanguages: "language", ReportScreens: "screen_resolution",
}

func (b *builder) traffic(r reportRow) (int64, int64, int64, error) {
	users, err1 := b.num(r, "totalUsers")
	sessions, err2 := b.num(r, "sessions")
	views, err3 := b.num(r, "screenPageViews")
	return users, sessions, views, firstErr(err1, err2, err3)
}

// tags are a GA4 row's utm_* values (§3.4): set only for traffic somebody TAGGED — a real campaign,
// or a medium GA4 did not assign itself (organic, referral, (none)) — so an untagged Google click is
// the referrer google.com with no tags, as native stores it. The pipeline cleans them, refuses
// placeholders again and normalises the medium (vocab.NormaliseUTMMedium) before channelCaseExpr reads it.
func tags(source, medium, campaign string) (*string, *string, *string) {
	realCampaign := vocab.IsRealTag(campaign)
	realMedium := vocab.IsRealTag(medium) && !autoMediums[strings.ToLower(strings.TrimSpace(medium))]
	if !realCampaign && !realMedium {
		return nil, nil, nil
	}
	var s, m, c *string
	if vocab.IsRealTag(source) {
		s = ptr(source)
	}
	if realMedium {
		m = ptr(medium)
	}
	if realCampaign {
		c = ptr(campaign)
	}
	return s, m, c
}

// event maps one events row (M5-h): named from the import's event map; a housekeeping event is left
// out; a name the map does not hold (it first fired after the customer confirmed, or the preview's cap
// left it out) and GA4's own (other) join the day's (other) row — counted, never refused.
func (b *builder) event(date, name string, r reportRow, sc *stepScope) error {
	count, err1 := b.num(r, "eventCount")
	users, err2 := b.num(r, "totalUsers")
	if err := firstErr(err1, err2); err != nil {
		return err
	}
	if isHousekeeping(name) {
		b.skipped[skipHousekeepingEvent]++
		return nil
	}
	key := eventKey(name)
	if _, known := sc.eventMap[key]; key == "" || !known || key == database.DataImportOtherValue {
		key = database.DataImportOtherValue
	}
	k := [2]string{date, key}
	a := b.events[k]
	if a == nil {
		a = &eventAcc{}
		b.events[k] = a
	}
	if !a.seen {
		a.visitors, a.seen = ptr(users), true
	} else if a.visitors != nil {
		a.visitors = ptr(*a.visitors + users)
	}
	a.count += count
	return nil
}

func isHousekeeping(name string) bool {
	for _, h := range housekeepingEvents {
		if name == h {
			return true
		}
	}
	return false
}

// result is the folded rows in a stable order.
func (b *builder) result() *mapped {
	rows := &upload.BatchRows{}
	for _, k := range sortedKeys(b.daily) {
		rows.Daily = append(rows.Daily, *b.daily[k])
	}
	for _, k := range sortedKeys(b.monthly) {
		rows.Monthly = append(rows.Monthly, *b.monthly[k])
	}
	dk := make([]dimKey, 0, len(b.dims))
	for k := range b.dims {
		dk = append(dk, k)
	}
	sort.Slice(dk, func(i, j int) bool {
		return fmt.Sprint(dk[i].date, "\x00", dk[i].dimension, "\x00", dk[i].parent, "\x00", dk[i].value) <
			fmt.Sprint(dk[j].date, "\x00", dk[j].dimension, "\x00", dk[j].parent, "\x00", dk[j].value)
	})
	for _, k := range dk {
		a := b.dims[k]
		rows.Dimensions = append(rows.Dimensions, upload.DimensionRow{Date: ptr(k.date), Dimension: ptr(k.dimension),
			Parent: ptr(k.parent), Value: ptr(k.value), Visitors: ptr(a.visitors), Visits: a.visits, Pageviews: a.pageviews})
	}
	ak := make([]acqKey, 0, len(b.acq))
	for k := range b.acq {
		ak = append(ak, k)
	}
	sort.Slice(ak, func(i, j int) bool {
		return fmt.Sprint(ak[i].date, "\x00", ak[i].referrer, "\x00", ak[i].source, "\x00", ak[i].medium, "\x00", ak[i].campaign) <
			fmt.Sprint(ak[j].date, "\x00", ak[j].referrer, "\x00", ak[j].source, "\x00", ak[j].medium, "\x00", ak[j].campaign)
	})
	for _, k := range ak {
		a := b.acq[k]
		rows.Acquisition = append(rows.Acquisition, upload.AcquisitionRow{Date: ptr(k.date), Referrer: ptr(k.referrer),
			UTMSource: a.utmSource, UTMMedium: a.utmMedium, UTMCampaign: a.utmCampaign,
			SrcSource: ptr(k.source), SrcMedium: ptr(k.medium), SrcCampaign: ptr(k.campaign), SrcChannelGroup: ptr(a.channel),
			Visitors: ptr(a.visitors), Visits: ptr(a.visits), Pageviews: ptr(a.pageviews)})
	}
	ek := make([][2]string, 0, len(b.events))
	for k := range b.events {
		ek = append(ek, k)
	}
	sort.Slice(ek, func(i, j int) bool { return ek[i][0]+"\x00"+ek[i][1] < ek[j][0]+"\x00"+ek[j][1] })
	for _, k := range ek {
		a := b.events[k]
		rows.Events = append(rows.Events, upload.EventRow{Date: ptr(k[0]), SourceName: ptr(k[1]), Visitors: a.visitors, Count: ptr(a.count)})
	}
	return &mapped{rows: rows, skipped: b.skipped}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func monthBounds(first string) (string, string) {
	t, _ := time.Parse(time.DateOnly, first)
	return first, t.AddDate(0, 1, -1).Format(time.DateOnly)
}

func addNullable(a, b *int64) *int64 {
	if b == nil {
		return a
	}
	v := *b
	if a != nil {
		v += *a
	}
	return &v
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func ptr[T any](v T) *T { return &v }
