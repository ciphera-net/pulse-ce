package api

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * Breakdown limits: a flat top-N, no cursor (MCP design §5, S6). Rows are
// * grouped strings with no stable order beyond their counts, so a cursor
// * would promise a paging guarantee the query cannot keep; one can be added
// * later as an optional parameter without breaking anyone.
const (
	breakdownDefaultLimit = 20
	breakdownMaxLimit     = 100
)

// * publicBreakdownDimensions is built from the wire-types module, so the
// * server's allowlist and the published list are one list, not two copies
// * kept in step by hand. It is deliberately NOT publicFilterDimensions: a
// * dimension can be filterable without being groupable (city, timezone,
// * screen_resolution, utm_term, utm_content), and entry/exit pages are
// * groupable without being filterable.
var publicBreakdownDimensions = func() map[string]bool {
	m := map[string]bool{}
	for _, d := range publicv1.BreakdownDimensions() {
		m[d] = true
	}
	return m
}()

// * PublicBreakdownStore is the slice of the database client /breakdown reads.
// * Every method already serves a dashboard panel; the route adds no new query
// * except the single-column UTM one. DimensionProvenanceStore is the
// * imported-history scope the reads merge against and the provenance of it (M4).
type PublicBreakdownStore interface {
	SiteAccessStore
	DimensionProvenanceStore
	GetTopPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)
	GetEntryPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)
	GetExitPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error)
	GetTopReferrers(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopReferrer, error)
	GetChannelStats(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) ([]*database.ChannelStat, error)
	GetCountryStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter, hideUnknown bool) ([]*database.CountryStat, error)
	GetRegionStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter, hideUnknown bool) ([]*database.RegionStat, error)
	GetBrowserStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.BrowserStat, error)
	GetOSStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.OSStat, error)
	GetDeviceStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.DeviceStat, error)
	GetLanguageStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.LanguageStat, error)
	GetUTMDimensionStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter, dimension string) ([]*database.UTMStat, error)
}

// * BreakdownQuery is a validated breakdown request. It is shared with the MCP
// * get_breakdown tool, which arrives as JSON rather than a query string but
// * must answer exactly as this route does.
type BreakdownQuery struct {
	Dimension string
	Start     time.Time
	End       time.Time
	Limit     int
	Filters   []database.DimensionFilter
}

// * RunImportedBreakdown is RunBreakdown with its imported-history provenance,
// * both from ONE scope (M4): the scope is loaded once, handed to the leaf read,
// * and the provenance computed from it before the read — so the read answers the
// * supplied-dimension question from the memo the provenance just filled, and the
// * two cannot disagree even if the import is cancelled mid-request. REST
// * /breakdown and MCP get_breakdown both answer through here.
func RunImportedBreakdown(ctx context.Context, db PublicBreakdownStore, site *database.Site, q BreakdownQuery) ([]publicv1.BreakdownRow, database.ImportedProvenance, error) {
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return nil, database.ImportedProvenance{}, err
	}
	ctx = database.WithImportScope(ctx, scope)
	imported, err := db.DimensionProvenance(ctx, scope, q.Dimension, q.Start, q.End, len(q.Filters) > 0)
	if err != nil {
		return nil, database.ImportedProvenance{}, err
	}
	rows, err := RunBreakdown(ctx, db, site, q)
	if err != nil {
		return nil, database.ImportedProvenance{}, err
	}
	return rows, imported, nil
}

// * RunBreakdown answers a validated breakdown for an already-authorized site.
// *
// * There is NO privacy floor here (ruling D3, 24-09-2026): every row is
// * returned with its real counts, filtered or not. /stats and the exports lost
// * theirs on 21-10-2026 (D8). Rows are always a non-nil slice.
// *
// * Each row's Instrument is its leaf row's RowSources: measured, imported or
// * mixed. A read that merged nothing leaves them zero, which is measured.
// *
// * Every standard dimension reads through routedList: when the caller marked a
// * Track G consumer (PULSE-298) and the request is eligible, the SAME card the
// * dashboard build computes answers it from ClickHouse. The three UTM
// * dimensions read through routedUTMDimensionStats instead (chread_utm.go) —
// * their population differs from the Campaigns card's, so they have no card
// * of the shared build to extract and are routed to their own ClickHouse
// * statement. Either way, a routed read never covers imported history (both
// * gates refuse any range overlapping it), so its zero RowSources mean
// * exactly what the Postgres leaf's would.
func RunBreakdown(ctx context.Context, db PublicBreakdownStore, site *database.Site, q BreakdownQuery) ([]publicv1.BreakdownRow, error) {
	rows := []publicv1.BreakdownRow{}
	add := func(value string, visitors, pageviews int, src database.RowSources) {
		rows = append(rows, publicv1.BreakdownRow{Value: value, Visitors: visitors, Pageviews: pageviews, Instrument: src.Instrument()})
	}

	switch q.Dimension {
	case publicv1.DimensionPage, publicv1.DimensionEntryPage, publicv1.DimensionExitPage:
		fetch := db.GetTopPages
		card := func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages }
		if q.Dimension == publicv1.DimensionEntryPage {
			fetch = db.GetEntryPages
			card = func(d *database.TodayDashboard) []*database.TopPage { return d.EntryPages }
		} else if q.Dimension == publicv1.DimensionExitPage {
			fetch = db.GetExitPages
			card = func(d *database.TodayDashboard) []*database.TopPage { return d.ExitPages }
		}
		pages, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.TopPage, error) {
			return fetch(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters)
		}, card)
		if err != nil {
			return nil, err
		}
		// * For entry and exit pages the query's Pageviews is the number of
		// * visits that started (ended) on the page — one entry (exit)
		// * pageview each — which is what BreakdownRow.Pageviews documents.
		for _, p := range pages {
			add(p.Path, p.Visitors, p.Pageviews, p.Sources)
		}

	case publicv1.DimensionReferrer:
		refs, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.TopReferrer, error) {
			return db.GetTopReferrers(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters)
		}, func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers })
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			add(r.Referrer, r.Visitors, r.Pageviews, r.Sources)
		}

	case publicv1.DimensionChannel:
		// * The channel taxonomy is a fixed handful of classes, so the query
		// * takes no LIMIT; the caller's limit is applied here instead.
		chans, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, chChannelsLimit, func(ctx context.Context) ([]*database.ChannelStat, error) {
			return db.GetChannelStats(ctx, site.ID, q.Start, q.End, q.Filters)
		}, func(d *database.TodayDashboard) []*database.ChannelStat { return d.Channels })
		if err != nil {
			return nil, err
		}
		for _, ch := range chans {
			if len(rows) == q.Limit {
				break
			}
			add(ch.Channel, ch.Visitors, ch.Pageviews, ch.Sources)
		}

	case publicv1.DimensionCountry:
		// * HideUnknownLocations applies exactly as on the dashboard: the site
		// * owner chose not to see the "Unknown" bucket, and the API is the
		// * same data through another door.
		cs, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.CountryStat, error) {
			return db.GetCountryStats(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters, site.HideUnknownLocations)
		}, func(d *database.TodayDashboard) []*database.CountryStat { return d.Countries })
		if err != nil {
			return nil, err
		}
		for _, s := range cs {
			add(s.Country, s.Visitors, s.Pageviews, s.Sources)
		}

	case publicv1.DimensionRegion:
		rs, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.RegionStat, error) {
			return db.GetRegionStats(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters, site.HideUnknownLocations)
		}, func(d *database.TodayDashboard) []*database.RegionStat { return d.Regions })
		if err != nil {
			return nil, err
		}
		for _, s := range rs {
			country := s.Country
			rows = append(rows, publicv1.BreakdownRow{Value: s.Region, Country: &country, Visitors: s.Visitors, Pageviews: s.Pageviews, Instrument: s.Sources.Instrument()})
		}

	case publicv1.DimensionBrowser:
		bs, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.BrowserStat, error) {
			return db.GetBrowserStats(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters)
		}, func(d *database.TodayDashboard) []*database.BrowserStat { return d.Browsers })
		if err != nil {
			return nil, err
		}
		for _, s := range bs {
			add(s.Browser, s.Visitors, s.Pageviews, s.Sources)
		}

	case publicv1.DimensionOS:
		oses, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.OSStat, error) {
			return db.GetOSStats(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters)
		}, func(d *database.TodayDashboard) []*database.OSStat { return d.OS })
		if err != nil {
			return nil, err
		}
		for _, s := range oses {
			add(s.OS, s.Visitors, s.Pageviews, s.Sources)
		}

	case publicv1.DimensionDevice:
		ds, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.DeviceStat, error) {
			return db.GetDeviceStats(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters)
		}, func(d *database.TodayDashboard) []*database.DeviceStat { return d.Devices })
		if err != nil {
			return nil, err
		}
		for _, s := range ds {
			add(s.Device, s.Visitors, s.Pageviews, s.Sources)
		}

	case publicv1.DimensionLanguage:
		ls, err := routedList(ctx, db, site, q.Start, q.End, q.Filters, q.Limit, func(ctx context.Context) ([]*database.LanguageStat, error) {
			return db.GetLanguageStats(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters)
		}, func(d *database.TodayDashboard) []*database.LanguageStat { return d.Languages })
		if err != nil {
			return nil, err
		}
		for _, s := range ls {
			add(s.Language, s.Visitors, s.Pageviews, s.Sources)
		}

	case publicv1.DimensionUTMSource, publicv1.DimensionUTMMedium, publicv1.DimensionUTMCampaign:
		us, err := routedUTMDimensionStats(ctx, db, site, q.Start, q.End, database.PageFilters{Dimensions: q.Filters}, q.Limit, q.Dimension, func(ctx context.Context) ([]*database.UTMStat, error) {
			return db.GetUTMDimensionStats(ctx, site.ID, q.Start, q.End, q.Limit, q.Filters, q.Dimension)
		})
		if err != nil {
			return nil, err
		}
		for _, s := range us {
			add(s.Value, s.Visitors, s.Pageviews, s.Sources)
		}

	default:
		// * Unreachable while the allowlist and this switch agree, which
		// * TestEveryBreakdownDimensionIsServed pins.
		return nil, errUnservedDimension
	}
	return rows, nil
}

type breakdownError string

func (e breakdownError) Error() string { return string(e) }

const errUnservedDimension = breakdownError("breakdown dimension has no query")

// * BreakdownDimensionMessage is the one sentence a caller (or an assistant)
// * needs after asking for a dimension that is not accepted.
func BreakdownDimensionMessage() string {
	return "dimension must be one of " + strings.Join(publicv1.BreakdownDimensions(), ", ") +
		". city, timezone, screen_resolution, utm_term and utm_content can be filtered on but not broken down by."
}

// * APIKeyBreakdownHandler ranks a site's traffic by one dimension.
func APIKeyBreakdownHandler(db PublicBreakdownStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifyAPIKeySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		// * Measured on staging before release: without this, filters= was
		// * ignored and the caller got the whole site's ranking as if filtered.
		if refuseLegacyFilterParam(c) {
			return
		}

		dimension := c.Query("dimension")
		if dimension == "" {
			publicV1BadRequest(c, "missing_dimension", BreakdownDimensionMessage())
			return
		}
		if !publicBreakdownDimensions[dimension] {
			publicV1BadRequest(c, "unknown_dimension", BreakdownDimensionMessage())
			return
		}

		start, end, rng, ok := resolvePublicRange(c, EffectiveSiteTimezone(site))
		if !ok {
			return
		}

		limit, ok := parsePublicLimit(c, breakdownDefaultLimit, breakdownMaxLimit)
		if !ok {
			return
		}

		filters, ok := ParsePublicFilters(c)
		if !ok {
			return
		}

		rows, imported, err := RunImportedBreakdown(WithCHConsumer(c.Request.Context(), CHPublicAPISurface), db, site, BreakdownQuery{
			Dimension: dimension, Start: start, End: end, Limit: limit, Filters: filters,
		})
		if err != nil {
			slog.Error("public api: breakdown query failed", "error", err, "site_id", site.ID, "dimension", dimension)
			publicV1ServerError(c, "breakdown_query_failed", "Failed to load the breakdown")
			return
		}

		// * meta.suppressed is false by construction: this route has no floor.
		// * It is still emitted (Meta is a value) so a client that reads it
		// * everywhere reads it here too. meta.imported is this dimension's own
		// * provenance: "surface_unsupported" when the import holds no rows of it.
		c.JSON(http.StatusOK, publicv1.BreakdownEnvelope{
			Data: publicv1.Breakdown{Dimension: dimension, Rows: rows},
			Meta: publicv1.Meta{Range: &rng, Imported: imported},
		})
	}
}

// * parsePublicLimit reads `limit` with the public API's error envelope. (The
// * pages export still uses the dashboard's ParseLimit and its older error
// * shape; that is left alone rather than changed under existing callers.)
func parsePublicLimit(c *gin.Context, def, max int) (int, bool) {
	raw, present := c.GetQuery("limit")
	if !present {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		publicV1BadRequest(c, "invalid_limit", "limit must be a whole number from 1 to "+strconv.Itoa(max)+".")
		return 0, false
	}
	return n, true
}

// * BreakdownQuotaCost prices a breakdown: the aggregate's pricing (range and
// * DISTINCT filter dimensions from `filter=`, erring upward on an unparseable
// * range) at the breakdown shape weight. The breakdown dimension itself is the
// * SHAPE, not an extra dimension (MCP design §5): a 30-day unfiltered
// * breakdown costs ceil(30/7) × 1 × 3 = 15 units.
func BreakdownQuotaCost(c *gin.Context) QuotaCost {
	dimensions, filtered := publicFilterShape(c)
	return QuotaCost{
		Days:        publicStatsDays(c),
		Dimensions:  dimensions,
		ShapeWeight: shapeWeightBreakdown,
		Filtered:    filtered,
	}
}
