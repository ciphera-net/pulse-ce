package matomo

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
)

// stepReports is a step's eighteen reports, decoded.
type stepReports struct {
	summary               map[string]visitsSummaryDay
	actions               map[string]actionsDay
	pages, entries, exits map[string][]pageRow
	dims                  map[string]map[string][]dimensionRow // method → day → rows
	// events is Events.getName by day, read only for an import with an event map (events.go), and
	// eventMap that map; both nil otherwise.
	events        map[string][]eventRow
	eventMap      map[string]*string
	from, through string
}

// decodeStep decodes every report the step read. One report that does not decode fails the step: the
// numbers are the customer's history, and a report read partly is not a report.
func decodeStep(raw map[string]json.RawMessage, from, through string) (*stepReports, error) {
	out := &stepReports{dims: map[string]map[string][]dimensionRow{}, from: from, through: through}
	var err error
	if out.summary, err = decodeObjects[visitsSummaryDay](mVisitsSummary, raw[mVisitsSummary], from, through); err != nil {
		return nil, err
	}
	if out.actions, err = decodeObjects[actionsDay](mActions, raw[mActions], from, through); err != nil {
		return nil, err
	}
	for method, dst := range map[string]*map[string][]pageRow{mPages: &out.pages, mEntryPages: &out.entries, mExitPages: &out.exits} {
		if *dst, err = decodeRows[pageRow](method, raw[method], from, through); err != nil {
			return nil, err
		}
	}
	for _, method := range []string{mCountries, mRegions, mCities, mDevices, mBrowsers, mOSVersions, mLanguages,
		mResolutions, mReferrerTypes, mWebsites, mSearch, mSocials, mCampaigns} {
		rows, err := decodeRows[dimensionRow](method, raw[method], from, through)
		if err != nil {
			return nil, err
		}
		out.dims[method] = rows
	}
	if body, ok := raw[mEventNames]; ok {
		if out.events, err = decodeRows[eventRow](mEventNames, body, from, through); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// mappedStep is a step's rows in the upload pipeline's wire shape, one row per client key.
type mappedStep struct {
	rows       *upload.BatchRows
	skipped    map[string]int
	flags      map[string]bool
	sourceRows int
}

// The mapping's own skip reason (the pipeline's are upload.Skip*): bot_row, the parsers' existing name
// (design §3.12b "Skip reasons").
const (
	skipBotRow = "bot_row"
)

type dimKey struct{ date, dimension, parent, value string }

type dimAcc struct {
	visitors          int64
	visits, pageviews *int64
}

type acqKey struct{ date, referrer, source, medium, campaign string }

type acqAcc struct {
	utmCampaign                 *string
	visitors, visits, pageviews int64
}

// builder folds rows sharing a client key (the pipeline refuses a key twice in one batch): two flat
// page rows for one path, two OS versions of one OS, two pages of one referring host. Summing visitors
// over finer rows can count a visitor seen in both twice, the same within-day caveat every source's
// fold accepts (M2-o).
type builder struct {
	daily      map[string]upload.DailyRow
	dims       map[dimKey]*dimAcc
	acq        map[acqKey]*acqAcc
	skipped    map[string]int
	flags      map[string]bool
	sourceRows int
	events     []upload.EventRow
}

func (b *builder) visitors(uniq *matomoNumber, visits matomoNumber) int64 {
	if uniq != nil {
		return int64(*uniq)
	}
	if visits > 0 {
		// * The instance counts no day-level unique visitors: visits are the only honest upper bound.
		b.flags[FlagVisitorsAreVisits] = true
	}
	return int64(visits)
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

func (b *builder) acquisition(date, referrer, source, campaign string, utmCampaign *string, visitors, visits int64) {
	k := acqKey{date: date, referrer: referrer, source: source, campaign: campaign}
	a := b.acq[k]
	if a == nil {
		a = &acqAcc{utmCampaign: utmCampaign}
		b.acq[k] = a
	}
	a.visitors += visitors
	a.visits += visits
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

func ptr[T any](v T) *T { return &v }

// other is the (other) row an archive-cap summary row becomes (M2-k's convention), and the flag.
func (b *builder) other() string {
	b.flags[FlagOtherRow] = true
	return database.DataImportOtherValue
}

// mapStep maps a step's reports onto the pipeline's four tables (M10-f), applying only what is
// Matomo's own: which row is which, the "xx" language placeholder, the Bot OS rows, zero-visit
// device rows, the archive-cap summary rows. Everything Pulse applies to every source — cleaning,
// the site's collection settings and page rules, the vocabulary, the history window — is the
// pipeline's (processRows), so a pulled Matomo row and an uploaded row pass one set of rules.
func mapStep(d *stepReports) mappedStep {
	b := &builder{daily: map[string]upload.DailyRow{}, dims: map[dimKey]*dimAcc{}, acq: map[acqKey]*acqAcc{},
		skipped: map[string]int{}, flags: map[string]bool{}}

	// * Daily: visitors and visits from VisitsSummary.get, pageviews from Actions.get's nb_pageviews
	// * (never nb_actions); bounces and engagement stored, not shown (D2).
	for date, s := range d.summary {
		b.sourceRows++
		pageviews := int64(0)
		if a, ok := d.actions[date]; ok {
			pageviews = int64(a.NbPageviews)
		}
		b.daily[date] = upload.DailyRow{
			Date: ptr(date), Visitors: ptr(b.visitors(s.NbUniqVisitors, s.NbVisits)), Visits: ptr(int64(s.NbVisits)),
			Pageviews: ptr(pageviews), SrcBounces: numberPtr(s.BounceCount), SrcEngagementSeconds: numberPtr(s.SumVisitLength),
		}
	}
	b.sourceRows += len(d.actions)

	// * Pages: the path is the flat label ("/blog/"); a row with no url is the "… - Others" summary.
	for date, rows := range d.pages {
		for _, r := range rows {
			b.sourceRows++
			value := r.Label.str()
			if r.URL == nil {
				value = b.other()
			}
			b.dim(date, "page", "", value, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), ptr(int64(r.NbHits)))
		}
	}
	// * Entry and exit pages: each report's OWN rows (M10-e) and their entry_*/exit_* counts; no
	// * pageviews — entry_nb_actions is every action of those visits, not a pageview count of the page.
	// * A row of the entry (exit) report that carries no entry (exit) count was nobody's entry (exit)
	// * that day — flattening lists a folder's other pages beside the one that was — so it is not a
	// * row of this dimension (on the real capture: 11 of 60 entry rows and 16 of 64 exit rows, count-less
	// * in BOTH reports; every counted row agrees with getPageUrls', and each day's entries and exits
	// * add up to its visits). Reading the dedicated reports still matters: each is its own archive,
	// * capped at its own 500 rows, so a busy day keeps its top ENTRY pages there, not its top pages.
	for _, side := range []struct {
		dimension string
		days      map[string][]pageRow
		counts    func(pageRow) (*matomoNumber, *matomoNumber)
	}{
		{"entry_page", d.entries, func(r pageRow) (*matomoNumber, *matomoNumber) { return r.EntryNbVisits, r.EntryNbUniqVisitors }},
		{"exit_page", d.exits, func(r pageRow) (*matomoNumber, *matomoNumber) { return r.ExitNbVisits, r.ExitNbUniqVisitors }},
	} {
		for date, rows := range side.days {
			for _, r := range rows {
				b.sourceRows++
				visits, uniq := side.counts(r)
				if visits == nil || *visits == 0 {
					continue
				}
				value := r.Label.str()
				if r.URL == nil {
					value = b.other()
				}
				b.dim(date, side.dimension, "", value, b.visitors(uniq, *visits), ptr(visits.int64()), nil)
			}
		}
	}

	b.mapPlaces(d)
	b.mapTechnology(d)
	b.mapAcquisition(d)
	if d.eventMap != nil {
		b.mapEvents(d)
	}
	return b.result()
}

// mapPlaces: country by its code, region and city by the names Matomo's geo database gives, under
// their country.
func (b *builder) mapPlaces(d *stepReports) {
	for date, rows := range d.dims[mCountries] {
		for _, r := range rows {
			b.sourceRows++
			value := r.Code.str()
			if r.Code == nil && r.Segment == nil {
				value = b.other()
			}
			b.dim(date, "country", "", value, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), nil)
		}
	}
	for dimension, method := range map[string]string{"region": mRegions, "city": mCities} {
		for date, rows := range d.dims[method] {
			for _, r := range rows {
				b.sourceRows++
				value, parent, code := r.RegionName.str(), r.Country.str(), r.Region.str()
				if dimension == "city" {
					// * A city row's own code only: getCity writes region "xx" for ANY label with an
					// * empty region part — a city located without a region, which keeps its name —
					// * and city "xx" only for its own Unknown row (UserCountry API, 5.14.0).
					value, code = r.CityName.str(), r.City.str()
				}
				switch {
				case r.Segment == nil && r.Country == nil:
					// * The archive-cap summary row: no segment and no codes at all.
					value, parent = b.other(), ""
				case strings.EqualFold(code, "xx"):
					// * Matomo's own Unknown row: codes "xx", no segment, and a TRANSLATED name
					// * ("Unknown", "Unbekannt"), never stored as a place (measured live, 5.14.0).
					value = ""
				}
				b.dim(date, dimension, parent, value, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), nil)
			}
		}
	}
}

// summaryRowLabel is Matomo's label for an archive-cap summary row (General_Others) in English, the
// language every report call asks for (reportLanguage).
const summaryRowLabel = "Others"

// mapTechnology: device, browser, OS, language and screen, each by Matomo's language-independent key
// where the label is translated.
func (b *builder) mapTechnology(d *stepReports) {
	for date, rows := range d.dims[mDevices] {
		for _, r := range rows {
			b.sourceRows++
			if r.NbVisits == 0 {
				// * getType lists all fifteen device types every day, most at zero: not rows of data.
				continue
			}
			key, ok := segmentValue(r.Segment, "deviceType")
			if !ok {
				// * The one row with no segment is Matomo's own "Unknown" (a bot's device, measured).
				key = "unknown"
			}
			b.dim(date, "device", "", key, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), nil)
		}
	}
	for date, rows := range d.dims[mBrowsers] {
		for _, r := range rows {
			b.sourceRows++
			if r.NbVisits == 0 {
				continue
			}
			value := r.Label.str()
			switch code, ok := segmentValue(r.Segment, "browserCode"); {
			case ok && code == "UNK":
				value = ingestnorm.Unknown
			case ok: // a named browser: its own label
			case strings.EqualFold(value, summaryRowLabel):
				// * The archive-cap summary row. NOT every row with no segment: getBrowsers segments
				// * only a two-letter DeviceDetector code, and an in-app browser (Facebook, Instagram,
				// * TikTok, …) is stored under its app name, so its row has no segment either (Matomo's
				// * AddSegmentValue; measured live, 5.14.0, 28-09-2026). The label tells them apart:
				// * every report call asks for English (reportLanguage).
				value = b.other()
			case strings.EqualFold(value, ingestnorm.Unknown) || value == "":
				// * getBrowserName's Unknown for an empty stored code: no segment, label "Unknown".
				value = ingestnorm.Unknown
			}
			b.dim(date, "browser", "", value, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), nil)
		}
	}
	for date, rows := range d.dims[mOSVersions] {
		for _, r := range rows {
			b.sourceRows++
			if r.NbVisits == 0 {
				continue
			}
			code, ok := segmentValue(r.Segment, "operatingSystemCode")
			var value string
			switch {
			case !ok:
				value = b.other()
			case code == "BOT":
				// * A visit Matomo recognised as a bot: never imported under any OS, not even Unknown,
				// * which would say "we don't know" of a visit Matomo positively identified (M10-f).
				b.skipped[skipBotRow]++
				b.flags[FlagBotRow] = true
				continue
			case code == "UNK":
				value = ingestnorm.Unknown
			default:
				value = osName(r)
			}
			b.dim(date, "os", "", value, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), nil)
		}
	}
	for date, rows := range d.dims[mLanguages] {
		for _, r := range rows {
			b.sourceRows++
			value, ok := segmentValue(r.Segment, "languageCode")
			switch {
			case !ok:
				value = b.other()
			case strings.EqualFold(value, "xx"):
				// * Matomo's "no language sent" placeholder, its largest bucket every day: the same
				// * signal as a native visit with no Accept-Language, so the same row (M10-f).
				value = ingestnorm.Unknown
			}
			b.dim(date, "language", "", value, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), nil)
		}
	}
	for date, rows := range d.dims[mResolutions] {
		for _, r := range rows {
			b.sourceRows++
			value := r.Label.str()
			if r.Segment == nil {
				value = b.other()
			}
			b.dim(date, "screen_resolution", "", value, b.visitors(r.NbUniqVisitors, r.NbVisits), ptr(int64(r.NbVisits)), nil)
		}
	}
}

// osName is DeviceDetector's OS name: the getOsVersions label without the version the segment names
// ("iOS 17.4" → "iOS", "Nintendo Switch" → "Nintendo", "GNU/Linux" → "GNU/Linux").
func osName(r dimensionRow) string {
	label := strings.TrimSpace(r.Label.str())
	if version, ok := segmentValue(r.Segment, "operatingSystemVersion"); ok && version != "" && version != "UNK" {
		label = strings.TrimSpace(strings.TrimSuffix(label, " "+version))
	}
	return label
}

// mapAcquisition: Direct from getReferrerType; websites by their host; search engines and social
// networks by their address, else their name; campaigns by name only, recorded as Direct — core
// Matomo exposes no host or medium for a campaign visit (M10-f's disclosed collapse). Pageviews are 0:
// Matomo counts no pageviews per referrer (nb_actions also counts downloads, outlinks and searches), and
// a column that cannot be NULL takes "not measured" as the 0 that adds nothing, as a dimension's NULL
// does.
func (b *builder) mapAcquisition(d *stepReports) {
	for date, rows := range d.dims[mReferrerTypes] {
		for _, r := range rows {
			b.sourceRows++
			if r.ReferrerType != nil && *r.ReferrerType == 1 {
				b.acquisition(date, "", "", "", nil, b.visitors(r.NbUniqVisitors, r.NbVisits), int64(r.NbVisits))
			}
		}
	}
	for date, rows := range d.dims[mWebsites] {
		for _, r := range rows {
			b.sourceRows++
			// * Referrers_Website is the host alone; the flat label is host + page.
			if r.Website == nil || r.Website.str() == "" {
				b.acquisition(date, b.other(), "", "", nil, b.visitors(r.NbUniqVisitors, r.NbVisits), int64(r.NbVisits))
				continue
			}
			host := r.Website.str()
			b.acquisition(date, host, host, "", nil, b.visitors(r.NbUniqVisitors, r.NbVisits), int64(r.NbVisits))
		}
	}
	for _, method := range []string{mSearch, mSocials} {
		for date, rows := range d.dims[method] {
			for _, r := range rows {
				b.sourceRows++
				if r.Segment == nil {
					b.acquisition(date, b.other(), "", "", nil, b.visitors(r.NbUniqVisitors, r.NbVisits), int64(r.NbVisits))
					continue
				}
				name := r.Label.str()
				referrer := name
				if u := strings.TrimSpace(r.URL.str()); u != "" {
					// * The row's own address first ("http://google.com"): the host native stores.
					referrer = u
				}
				b.acquisition(date, referrer, name, "", nil, b.visitors(r.NbUniqVisitors, r.NbVisits), int64(r.NbVisits))
			}
		}
	}
	for date, rows := range d.dims[mCampaigns] {
		for _, r := range rows {
			b.sourceRows++
			if r.Segment == nil {
				b.acquisition(date, b.other(), "", "", nil, b.visitors(r.NbUniqVisitors, r.NbVisits), int64(r.NbVisits))
				continue
			}
			name := r.Label.str()
			var tag *string
			if name != "" {
				tag = ptr(name)
			}
			b.acquisition(date, "", "", name, tag, b.visitors(r.NbUniqVisitors, r.NbVisits), int64(r.NbVisits))
		}
	}
}

// result is the folded rows in a stable order.
func (b *builder) result() mappedStep {
	rows := &upload.BatchRows{}
	dates := make([]string, 0, len(b.daily))
	for d := range b.daily {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	for _, d := range dates {
		rows.Daily = append(rows.Daily, b.daily[d])
	}

	dk := make([]dimKey, 0, len(b.dims))
	for k := range b.dims {
		dk = append(dk, k)
	}
	sort.Slice(dk, func(i, j int) bool {
		a, c := dk[i], dk[j]
		return fmt.Sprint(a.date, "\x00", a.dimension, "\x00", a.parent, "\x00", a.value) <
			fmt.Sprint(c.date, "\x00", c.dimension, "\x00", c.parent, "\x00", c.value)
	})
	for _, k := range dk {
		a := b.dims[k]
		rows.Dimensions = append(rows.Dimensions, upload.DimensionRow{
			Date: ptr(k.date), Dimension: ptr(k.dimension), Parent: ptr(k.parent), Value: ptr(k.value),
			Visitors: ptr(a.visitors), Visits: a.visits, Pageviews: a.pageviews,
		})
	}

	ak := make([]acqKey, 0, len(b.acq))
	for k := range b.acq {
		ak = append(ak, k)
	}
	sort.Slice(ak, func(i, j int) bool {
		a, c := ak[i], ak[j]
		return fmt.Sprint(a.date, "\x00", a.referrer, "\x00", a.source, "\x00", a.campaign) <
			fmt.Sprint(c.date, "\x00", c.referrer, "\x00", c.source, "\x00", c.campaign)
	})
	for _, k := range ak {
		a := b.acq[k]
		rows.Acquisition = append(rows.Acquisition, upload.AcquisitionRow{
			Date: ptr(k.date), Referrer: ptr(k.referrer), UTMCampaign: a.utmCampaign,
			SrcSource: ptr(k.source), SrcMedium: ptr(""), SrcCampaign: ptr(k.campaign), SrcChannelGroup: ptr(""),
			Visitors: ptr(a.visitors), Visits: ptr(a.visits), Pageviews: ptr(a.pageviews),
		})
	}
	sort.Slice(b.events, func(i, j int) bool {
		if *b.events[i].Date != *b.events[j].Date {
			return *b.events[i].Date < *b.events[j].Date
		}
		return *b.events[i].SourceName < *b.events[j].SourceName
	})
	rows.Events = b.events
	return mappedStep{rows: rows, skipped: b.skipped, flags: b.flags, sourceRows: b.sourceRows}
}

func numberPtr(n *matomoNumber) *int64 {
	if n == nil {
		return nil
	}
	v := int64(*n)
	return &v
}

// processRows runs a step's rows through the server pipeline every uploaded batch passes (design
// §3.12b M2-l): cleaned, windowed against the site's history floor and the first day Pulse measured,
// gated by the site's collection settings, normalised through Matomo's vocabulary and native's rules
// (page rules included), capped.
func processRows(s *stepScope, rows *upload.BatchRows) (*upload.Outcome, *upload.Refusal) {
	return upload.Process(upload.Scope{
		Site: s.site, Vocab: vocab.For(sourceid.Matomo),
		RangeStart: s.from, RangeEnd: s.through, StepStart: s.from, StepEnd: s.through,
		HistoryFloor: database.RetentionFloorDay(s.site, s.now),
		NativeDay:    upload.NativeDay(s.nativeAt, s.loc),
		Events:       s.eventMap != nil,
		EventMap:     s.eventMap,
	}, rows)
}
