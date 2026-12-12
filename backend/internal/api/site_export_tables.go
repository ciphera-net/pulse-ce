package api

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The member export's tables (PULSE-132, design §9.2) ─────────────────────
//
// Every table the export can ship, in the order it ships them: one closed registry, so the
// `tables` allowlist, the CSV file names, the Excel sheets, the JSON keys and the notes all
// read one list and cannot disagree about what exists.
//
// 🔑 Each table calls the dashboard's own leaf read (Get*Stats) DIRECTLY, never RunBreakdown:
// the breakdown dispatcher's row is the public API's, and it drops bounce rate and visit
// duration. Calling the leaves also means every table inherits the imported-history merge and
// the conviction filter the dashboard already has, with nothing re-derived here.
//
// 🔴 AGGREGATES ONLY. No table may carry a visitor or a session (visitors.go:39-42), and no
// fetch may serialise a raw database.Event: its SessionID is not json:"-". The custom-event
// tables read GetGoalCounts and GetEventPropertyStats, which return counts and nothing else.

// exportRowCap is what `limit=all` means: at most this many rows per table. A table that
// reaches it says so in the notes rather than pretending to be complete.
const exportRowCap = 50_000

// exportMetrics is the `metrics` allowlist, in column order. A table carries a metric only
// where its query measures it: the dimension tables have no scroll depth, entry and exit
// pages count visits rather than pageviews, and so on.
var exportMetrics = []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration", "scroll_depth"}

// exportGrains is the daily table's own `grain` allowlist. Deliberately NOT
// AllowedStatsInterval: that list carries minute (a year of minutes is half a million rows)
// and not week or month, which the dashboard only picks for itself on "All time".
var exportGrains = []string{"hour", "day", "week", "month"}

// exportColumn is one column of a table. Metric names the `metrics` value that selects it;
// empty means the column always ships (the row's key, a named event's count, the instrument).
type exportColumn struct {
	Name   string
	Metric string
}

// exportInput is what every table's fetch reads: the resolved range and the parsed request,
// shared by the whole fan-out.
type exportInput struct {
	Site  *database.Site
	Start time.Time
	End   time.Time
	Loc   *time.Location
	Grain string
	// PageviewFilters are the dashboard filters without event_name (StripEventNameFilter):
	// every pageview table reads these, exactly as the dashboard's cards do.
	PageviewFilters []database.DimensionFilter
	// EventFilters are the filters unstripped: the custom-event tables read these, as the
	// dashboard's goals card does, so an event_name filter narrows them.
	EventFilters []database.DimensionFilter
	// Events are the request's event conditions (design
	// an internal note): EVERY table reads them,
	// as every card of the dashboard does. A table whose read ClickHouse cannot take with them
	// refuses (errEventFilterOnPostgres) and is named in the export's 422, never shipped without them.
	Events []database.EventCondition
	// Any is the request's "Match any" (database.PageFilters.Any): every table reads its filters joined with OR, as
	// every card of the dashboard does. Carried here because the two pages below are rebuilt from the flat lists,
	// which cannot hold it.
	Any bool
	// SeriesSpan is the imported span the daily table's buckets merged (nil when none did):
	// each bucket's instrument is decided from it, from the same scope as the numbers.
	SeriesSpan *database.ImportedSpan
	// Scope is buildSiteExport's own already-loaded *database.ImportScope (PULSE-344): the
	// daily table's ClickHouse routing (routedSeries) needs it for the SAME "no imported
	// history in this chunk's range" eligibility check every other routed surface applies, and
	// it is already loaded once per export (buildSiteExport's own db.LoadImportScope call) —
	// reused here rather than a second round trip, the same precedent chSeriesEligible's own
	// doc comment on scope reuse already establishes.
	Scope *database.ImportScope

	// customEvents memoises the one custom-event ranking the named_events and events tables both
	// derive from (customEventCounts), so asking for both costs one read, not two.
	customEvents struct {
		once       sync.Once
		counts     []*database.GoalCountStat
		incomplete bool
		err        error
	}
}

// pageviewPage is the pageview tables' filters: the dimensions without event_name and the conditions.
func (in *exportInput) pageviewPage() database.PageFilters {
	return database.PageFilters{Dimensions: in.PageviewFilters, Events: in.Events, Any: in.Any}
}

// eventPage is the custom-event tables' filters: the dimensions unstripped and the conditions.
func (in *exportInput) eventPage() database.PageFilters {
	return database.PageFilters{Dimensions: in.EventFilters, Events: in.Events, Any: in.Any}
}

// exportFetch reads one table's rows, aligned to the spec's Columns. fetchLimit is the
// row limit plus one, so the caller can tell a table that fits from one that was cut;
// incomplete reports a cut the caller cannot see from the row count (a table filtered in
// Go after a capped read).
type exportFetch func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) (rows [][]any, incomplete bool, err error)

// exportTableSpec is one table of the registry.
type exportTableSpec struct {
	// Name is the wire name: the `tables` value, the CSV file name and the JSON key. A name
	// the registry gave a table before stays accepted in a request (exportTableAliases).
	Name string
	// Title is the human name: the Excel sheet and the notes (at most 31 characters, the
	// Excel sheet-name limit).
	Title string
	// Series marks the daily table: one row per bucket in the range, never cut by the row
	// limit, and allowed past a year (in chunks). Every other table is a ranking.
	Series bool
	// ImportDimension is the table's database.ImportableDimensions key, which its imported
	// provenance is computed for. Empty on the series (SeriesProvenance) and on the
	// custom-event tables, which imported history never holds.
	ImportDimension string
	// RowCap is the most rows the table's own read can return, when that is fewer than
	// exportRowCap: the custom-event tables read the dashboard's goals card, which is built at
	// chGoalsBuiltLimit rows. Zero means exportRowCap. The notes name it when a table stops there.
	RowCap  int
	Columns []exportColumn
	Fetch   exportFetch
}

// SiteExportStore is the slice of the database client the export reads: the imported-history
// scope and its provenance, and every leaf the tables call.
type SiteExportStore interface {
	DimensionProvenanceStore
	GetTimeSeriesStats(ctx context.Context, siteID string, startDate, endDate time.Time, interval string, filters []database.DimensionFilter, timezone ...string) ([]*database.DailyStat, error)
	GetTopPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)
	GetEntryPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)
	GetExitPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)
	GetTopReferrers(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopReferrer, error)
	GetChannelStats(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) ([]*database.ChannelStat, error)
	GetUTMDimensionStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter, dimension string) ([]*database.UTMStat, error)
	GetCountryStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter, hideUnknown bool) ([]*database.CountryStat, error)
	GetRegionStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter, hideUnknown bool) ([]*database.RegionStat, error)
	GetBrowserStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.BrowserStat, error)
	GetOSStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.OSStat, error)
	GetDeviceStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.DeviceStat, error)
	GetLanguageStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.LanguageStat, error)
	GetGoalCounts(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.GoalCountStat, error)
	GetEventPropertyStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.EventPropertyStat, error)
}

// exportRate is a nullable average as a cell: nil stays nil (not measured — never 0, F11),
// anything else is rounded to one decimal, the precision the exports have always published.
func exportRate(p *float64) any {
	if p == nil {
		return nil
	}
	return math.Round(*p*10) / 10
}

// exportCount is a nullable count as a cell. Visits is the one: NULL on a daily_stats row
// frozen before migration 164, and an empty cell there, never a zero nobody counted.
func exportCount(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// rateColumns is the shape of every rates-bearing dimension: the key column(s), then the
// people, the views and the two session rates, as the leaf reads return them.
func rateColumns(keys ...string) []exportColumn {
	cols := make([]exportColumn, 0, len(keys)+4)
	for _, k := range keys {
		cols = append(cols, exportColumn{Name: k})
	}
	return append(cols,
		exportColumn{Name: "visitors", Metric: "visitors"},
		exportColumn{Name: "pageviews", Metric: "pageviews"},
		exportColumn{Name: "bounce_rate", Metric: "bounce_rate"},
		exportColumn{Name: "visit_duration", Metric: "visit_duration"},
	)
}

// rateRow is one rates-bearing dimension row, aligned to rateColumns.
func rateRow(visitors, pageviews int, bounce, duration *float64, keys ...any) []any {
	return append(keys, visitors, pageviews, exportRate(bounce), exportRate(duration))
}

// visitsColumns is the entry and exit pages' shape. Their leaf's Pageviews field holds
// VISITS — the visits that started (ended) on the page, stats_extra.go — and the read
// measures no rates, so the table says visits and carries nothing it did not measure.
func visitsColumns(key string) []exportColumn {
	return []exportColumn{
		{Name: key},
		{Name: "visitors", Metric: "visitors"},
		{Name: "visits", Metric: "visits"},
	}
}

// pagesLeaf is one of the three page reads, as a method expression on the store
// (SiteExportStore.GetTopPages, …): all three return TopPage rows.
type pagesLeaf func(db SiteExportStore, ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)

// pagesFetch adapts a page read. visits selects the entry/exit shape (visitsColumns).
func pagesFetch(read pagesLeaf, card func(*database.TodayDashboard) []*database.TopPage, visits bool) exportFetch {
	return func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
		pages, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.TopPage, error) {
			return read(db, ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters)
		}, card)
		if err != nil {
			return nil, false, err
		}
		rows := make([][]any, 0, len(pages))
		for _, p := range pages {
			if visits {
				rows = append(rows, []any{p.Path, p.Visitors, p.Pageviews})
				continue
			}
			rows = append(rows, rateRow(p.Visitors, p.Pageviews, p.BounceRate, p.AvgDuration, p.Path))
		}
		return rows, false, nil
	}
}

// utmFetch is one UTM parameter's ranking.
func utmFetch(dimension string) exportFetch {
	return func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
		stats, err := routedUTMDimensionStats(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, dimension, func(ctx context.Context) ([]*database.UTMStat, error) {
			return db.GetUTMDimensionStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters, dimension)
		})
		if err != nil {
			return nil, false, err
		}
		rows := make([][]any, 0, len(stats))
		for _, s := range stats {
			rows = append(rows, rateRow(s.Visitors, s.Pageviews, s.BounceRate, s.AvgDuration, s.Value))
		}
		return rows, false, nil
	}
}

// exportTableRegistry is every table, in shipping order.
var exportTableRegistry = []*exportTableSpec{
	{
		Name:   "daily",
		Title:  "Daily",
		Series: true,
		Columns: []exportColumn{
			{Name: "date"},
			{Name: "visitors", Metric: "visitors"},
			{Name: "visits", Metric: "visits"},
			{Name: "pageviews", Metric: "pageviews"},
			{Name: "bounce_rate", Metric: "bounce_rate"},
			{Name: "visit_duration", Metric: "visit_duration"},
			{Name: "scroll_depth", Metric: "scroll_depth"},
			{Name: "instrument"},
		},
		Fetch: fetchExportSeries,
	},
	{
		Name: "pages", Title: "Pages", ImportDimension: "page",
		Columns: rateColumns("page"),
		Fetch:   pagesFetch(SiteExportStore.GetTopPages, func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages }, false),
	},
	{
		Name: "entry_pages", Title: "Entry pages", ImportDimension: "entry_page",
		Columns: visitsColumns("entry_page"),
		Fetch:   pagesFetch(SiteExportStore.GetEntryPages, func(d *database.TodayDashboard) []*database.TopPage { return d.EntryPages }, true),
	},
	{
		Name: "exit_pages", Title: "Exit pages", ImportDimension: "exit_page",
		Columns: visitsColumns("exit_page"),
		Fetch:   pagesFetch(SiteExportStore.GetExitPages, func(d *database.TodayDashboard) []*database.TopPage { return d.ExitPages }, true),
	},
	{
		Name: "referrers", Title: "Referrers", ImportDimension: "referrer",
		Columns: rateColumns("referrer"),
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			refs, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.TopReferrer, error) {
				return db.GetTopReferrers(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters)
			}, func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(refs))
			for _, r := range refs {
				rows = append(rows, rateRow(r.Visitors, r.Pageviews, r.BounceRate, r.AvgDuration, r.Referrer))
			}
			return rows, false, nil
		},
	},
	{
		Name: "channels", Title: "Channels", ImportDimension: "channel",
		Columns: rateColumns("channel"),
		// * The channel taxonomy is a fixed handful of classes, so its read takes no
		// * LIMIT; the row limit is applied by the caller like any other table's.
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, _ int) ([][]any, bool, error) {
			chans, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), chChannelsLimit, func(ctx context.Context) ([]*database.ChannelStat, error) {
				return db.GetChannelStats(ctx, in.Site.ID, in.Start, in.End, in.PageviewFilters)
			}, func(d *database.TodayDashboard) []*database.ChannelStat { return d.Channels })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(chans))
			for _, ch := range chans {
				rows = append(rows, rateRow(ch.Visitors, ch.Pageviews, ch.BounceRate, ch.AvgDuration, ch.Channel))
			}
			return rows, false, nil
		},
	},
	{Name: "utm_source", Title: "UTM sources", ImportDimension: "utm_source", Columns: rateColumns("utm_source"), Fetch: utmFetch("utm_source")},
	{Name: "utm_medium", Title: "UTM mediums", ImportDimension: "utm_medium", Columns: rateColumns("utm_medium"), Fetch: utmFetch("utm_medium")},
	{Name: "utm_campaign", Title: "UTM campaigns", ImportDimension: "utm_campaign", Columns: rateColumns("utm_campaign"), Fetch: utmFetch("utm_campaign")},
	{
		Name: "countries", Title: "Countries", ImportDimension: "country",
		Columns: rateColumns("country"),
		// * HideUnknownLocations applies exactly as on the dashboard: the site owner chose
		// * not to see the "Unknown" bucket, and the export is the same data in a file.
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			cs, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.CountryStat, error) {
				return db.GetCountryStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters, in.Site.HideUnknownLocations)
			}, func(d *database.TodayDashboard) []*database.CountryStat { return d.Countries })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(cs))
			for _, s := range cs {
				rows = append(rows, rateRow(s.Visitors, s.Pageviews, s.BounceRate, s.AvgDuration, s.Country))
			}
			return rows, false, nil
		},
	},
	{
		Name: "regions", Title: "Regions", ImportDimension: "region",
		Columns: rateColumns("region", "country"),
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			rs, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.RegionStat, error) {
				return db.GetRegionStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters, in.Site.HideUnknownLocations)
			}, func(d *database.TodayDashboard) []*database.RegionStat { return d.Regions })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(rs))
			for _, s := range rs {
				rows = append(rows, rateRow(s.Visitors, s.Pageviews, s.BounceRate, s.AvgDuration, s.Region, s.Country))
			}
			return rows, false, nil
		},
	},
	{
		Name: "browsers", Title: "Browsers", ImportDimension: "browser",
		Columns: rateColumns("browser"),
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			bs, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.BrowserStat, error) {
				return db.GetBrowserStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters)
			}, func(d *database.TodayDashboard) []*database.BrowserStat { return d.Browsers })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(bs))
			for _, s := range bs {
				rows = append(rows, rateRow(s.Visitors, s.Pageviews, s.BounceRate, s.AvgDuration, s.Browser))
			}
			return rows, false, nil
		},
	},
	{
		Name: "operating_systems", Title: "Operating systems", ImportDimension: "os",
		Columns: rateColumns("operating_system"),
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			oses, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.OSStat, error) {
				return db.GetOSStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters)
			}, func(d *database.TodayDashboard) []*database.OSStat { return d.OS })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(oses))
			for _, s := range oses {
				rows = append(rows, rateRow(s.Visitors, s.Pageviews, s.BounceRate, s.AvgDuration, s.OS))
			}
			return rows, false, nil
		},
	},
	{
		Name: "devices", Title: "Devices", ImportDimension: "device",
		Columns: rateColumns("device"),
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			ds, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.DeviceStat, error) {
				return db.GetDeviceStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters)
			}, func(d *database.TodayDashboard) []*database.DeviceStat { return d.Devices })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(ds))
			for _, s := range ds {
				rows = append(rows, rateRow(s.Visitors, s.Pageviews, s.BounceRate, s.AvgDuration, s.Device))
			}
			return rows, false, nil
		},
	},
	{
		Name: "languages", Title: "Languages", ImportDimension: "language",
		Columns: rateColumns("language"),
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			ls, err := routedListPage(ctx, db, in.Site, in.Start, in.End, in.pageviewPage(), fetchLimit, func(ctx context.Context) ([]*database.LanguageStat, error) {
				return db.GetLanguageStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.PageviewFilters)
			}, func(d *database.TodayDashboard) []*database.LanguageStat { return d.Languages })
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(ls))
			for _, s := range ls {
				rows = append(rows, rateRow(s.Visitors, s.Pageviews, s.BounceRate, s.AvgDuration, s.Language))
			}
			return rows, false, nil
		},
	},
	{
		// The events a team gave a name of its own. The product called them goals until 17-11-2026,
		// and so did this table (`goals`, with a `goal_name` column). Every download now names it
		// as the product does; a request that still asks for `goals` gets it (exportTableAliases).
		Name: "named_events", Title: "Named events", RowCap: chGoalsBuiltLimit,
		Columns: []exportColumn{
			{Name: "event_name"},
			{Name: "name"},
			{Name: "count"},
			{Name: "visitors", Metric: "visitors"},
		},
		Fetch: fetchExportGoals,
	},
	{
		Name: "events", Title: "Events", RowCap: chGoalsBuiltLimit,
		Columns: []exportColumn{
			{Name: "event_name"},
			{Name: "count"},
			{Name: "visitors", Metric: "visitors"},
		},
		Fetch: fetchExportEvents,
	},
	{
		Name: "event_properties", Title: "Event properties",
		Columns: []exportColumn{
			{Name: "event_name"},
			{Name: "property"},
			{Name: "value"},
			{Name: "count"},
			{Name: "visitors", Metric: "visitors"},
		},
		Fetch: func(ctx context.Context, db SiteExportStore, in *exportInput, fetchLimit int) ([][]any, bool, error) {
			// CH_READ_EXPORT (PULSE-344): routed through the export surface's own ClickHouse arm
			// (chEventPropertyStatsArm) when eligible, else the unchanged Postgres leaf — see
			// routedEventPropertyStats' own doc comment (chread_export_event_properties.go) for
			// why this leaf is wired directly onto the consumer surface rather than through
			// routedList's SharedBuild-card shape.
			props, err := routedEventPropertyStats(ctx, db, in.Site, in.Start, in.End, in.eventPage(), fetchLimit, in.Scope, func(ctx context.Context) ([]*database.EventPropertyStat, error) {
				return db.GetEventPropertyStats(ctx, in.Site.ID, in.Start, in.End, fetchLimit, in.EventFilters)
			})
			if err != nil {
				return nil, false, err
			}
			rows := make([][]any, 0, len(props))
			for _, p := range props {
				var value any
				if p.Value != nil {
					value = *p.Value
				}
				rows = append(rows, []any{p.EventName, p.Property, value, p.Count, p.Visitors})
			}
			return rows, false, nil
		},
	},
}

// exportTableByName indexes the registry for the `tables` allowlist.
var exportTableByName = func() map[string]*exportTableSpec {
	m := make(map[string]*exportTableSpec, len(exportTableRegistry))
	for _, t := range exportTableRegistry {
		m[t.Name] = t
	}
	return m
}()

// exportTableAliases are the names a table had before, still taken in a request's `tables`, so
// whatever asks by the old name keeps getting the table: the app as it was deployed before a
// rename, a bookmarked download. A download never says an alias: the CSV file, the JSON key,
// the audit row and the 400 that lists the tables all use the table's Name.
var exportTableAliases = map[string]string{
	"goals": "named_events", // the table's name until 17-11-2026
}

// exportTableFor resolves a `tables` value to its table: a current name, or an alias.
func exportTableFor(name string) (*exportTableSpec, bool) {
	if current, ok := exportTableAliases[name]; ok {
		name = current
	}
	t, ok := exportTableByName[name]
	return t, ok
}

// customEventCounts reads every custom event's counts once: the named_events and events tables both
// derive from it. It is the dashboard's own goals read through the read router (routedGoals:
// the goals card of the ClickHouse build, made at chGoalsBuiltLimit rows), so the export ranks
// custom events exactly as the dashboard does. It called GetGoalCounts' Postgres statement
// directly until 16-11-2026, outside the router, and Postgres `events` was dropped on
// 12-10-2026: from then on any export with either table failed.
//
// GetGoalCounts ranks EVENTS and joins goal names on, so a goal's row can sit below any row
// limit's worth of busier events — the named_events table therefore reads the whole ranking and cuts
// after filtering, never before. incomplete says the ranking reached the build's
// chGoalsBuiltLimit rows, so what was filtered from it may be missing rows (a site with that
// many custom event names).
//
// Read once per export (in.customEvents): the first table to ask reads, the other waits for
// that read and shares it — including its error, so the two tables cannot disagree.
func customEventCounts(ctx context.Context, db SiteExportStore, in *exportInput) ([]*database.GoalCountStat, bool, error) {
	m := &in.customEvents
	m.once.Do(func() {
		m.counts, m.err = routedGoalsPage(ctx, db, in.Site, in.Start, in.End, in.eventPage(), chGoalsBuiltLimit, func(ctx context.Context) ([]*database.GoalCountStat, error) {
			return db.GetGoalCounts(ctx, in.Site.ID, in.Start, in.End, chGoalsBuiltLimit, in.EventFilters)
		})
		m.incomplete = len(m.counts) >= chGoalsBuiltLimit
	})
	return m.counts, m.incomplete, m.err
}

// fetchExportGoals is the configured goals: GetGoalCounts' rows that carry a goal name (the
// goal joined on by event name; goals are UNIQUE (site_id, event_name), migration 022). Like
// the dashboard's card, a goal whose event never fired in the range has no row.
func fetchExportGoals(ctx context.Context, db SiteExportStore, in *exportInput, _ int) ([][]any, bool, error) {
	counts, incomplete, err := customEventCounts(ctx, db, in)
	if err != nil {
		return nil, false, err
	}
	rows := [][]any{}
	for _, g := range counts {
		if g.DisplayName == nil {
			continue
		}
		rows = append(rows, []any{g.EventName, *g.DisplayName, g.Count, g.Visitors})
	}
	return rows, incomplete, nil
}

// fetchExportEvents is every custom event once, in the ranking's order. GetGoalCounts groups
// by (event, goal name), so an event is one row only because goals are unique per event name
// (migration 022); the table keys on the event itself rather than lean on that constraint
// from two packages away.
func fetchExportEvents(ctx context.Context, db SiteExportStore, in *exportInput, _ int) ([][]any, bool, error) {
	counts, incomplete, err := customEventCounts(ctx, db, in)
	if err != nil {
		return nil, false, err
	}
	seen := make(map[string]bool, len(counts))
	rows := [][]any{}
	for _, e := range counts {
		if seen[e.EventName] {
			continue
		}
		seen[e.EventName] = true
		rows = append(rows, []any{e.EventName, e.Count, e.Visitors})
	}
	return rows, incomplete, nil
}
