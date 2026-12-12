package api

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── Imported history on the member dashboard (PULSE-83 M3, design §3.5) ─────
//
// The merge itself lives in the leaf database functions (internal/database/imported.go), so MCP,
// the public API and the exports get it without passing through here. What the handlers add is
// the PROVENANCE: an additive `imported` field — {included, from, through, source, reason} —
// saying whether the numbers beside it include imported days, and which.
//
// 🔑 One snapshot per request. importScope loads the site's scope once and returns the context the
// handler must hand every leaf read, so the provenance is computed from the SAME coverage and the
// SAME clip the merge used: the field cannot claim a day the numbers left out, or the reverse, even
// if the import is cancelled while the request runs. Loading it costs nothing for a site with no
// import (the loaded row's import_through is NULL).
//
// The public surfaces (PULSE-103, M4; design §3.5a) follow the same one-snapshot rule, below: the
// REST /stats and /breakdown (meta.imported), the MCP tools (a top-level `imported`) and the
// exports (X-Pulse-Imported-* headers) each load the scope once, hand it to every leaf read, and
// compute the provenance from it. Breakdown rows and series days carry `instrument` on top.

// ImportScopeLoader loads a site's imported-history scope; *database.Client has it.
type ImportScopeLoader interface {
	LoadImportScope(ctx context.Context, site *database.Site) (*database.ImportScope, error)
}

// importScope loads the request's imported-history snapshot and returns the context every leaf
// read must be given, and the scope the provenance is computed from. ok=false means the 500 is
// already written.
func importScope(c *gin.Context, db ImportScopeLoader, site *database.Site) (context.Context, *database.ImportScope, bool) {
	scope, err := db.LoadImportScope(c.Request.Context(), site)
	if err != nil {
		slog.Error("failed to load imported history", "error", err, "siteID", site.ID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load imported history"})
		return nil, nil, false
	}
	return database.WithImportScope(c.Request.Context(), scope), scope, true
}

// cardImported is one breakdown card's `imported`: database.DimensionProvenance, which says
// `included` only when the import holds the card's rows in the range and "surface_unsupported"
// when it holds none. ok=false means the 500 is already written.
func cardImported(c *gin.Context, ctx context.Context, db *database.Client, scope *database.ImportScope, dimension string, start, end time.Time, filtered bool) (database.ImportedProvenance, bool) {
	p, err := db.DimensionProvenance(ctx, scope, dimension, start, end, filtered)
	if err != nil {
		slog.Error("failed to load imported history", "error", err, "siteID", scope.SiteID, "dimension", dimension)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load imported history"})
		return database.ImportedProvenance{}, false
	}
	return p, true
}

// importedCards is a combined dashboard response's `imported_cards`: for each importable card the
// response carries, keyed by the card's dimension (database.ImportableDimensions: "page",
// "entry_page", "exit_page", "referrer", "channel", "campaign", "country", "region", "city",
// "browser", "os", "device", "language", "screen_resolution"), exactly the provenance that card's
// own endpoint returns as `imported`. filtered says, per card, whether ITS read carries a filter
// (the campaigns card reads the unstripped filters, every other card the pageview ones).
//
// Computed BEFORE the fan-out: the first card warms the scope's one supplied-dimensions read, so
// every leaf read after it answers from memory, and the field describes the numbers it ships with.
func importedCards(ctx context.Context, db *database.Client, scope *database.ImportScope, start, end time.Time, filtered map[string]bool) (map[string]database.ImportedProvenance, error) {
	out := make(map[string]database.ImportedProvenance, len(filtered))
	for dim, f := range filtered {
		p, err := db.DimensionProvenance(ctx, scope, dim, start, end, f)
		if err != nil {
			return nil, err
		}
		out[dim] = p
	}
	return out, nil
}

// cardsFiltered maps each of dims to the same filtered flag: importedCards' input for a response
// whose cards all read the same filters.
func cardsFiltered(filtered bool, dims ...string) map[string]bool {
	out := make(map[string]bool, len(dims))
	for _, d := range dims {
		out[d] = filtered
	}
	return out
}

// statsResponse is the /stats body: the Stats fields, flat as they always were, plus the
// provenance of the imported days they include.
type statsResponse struct {
	*database.Stats
	Imported database.ImportedProvenance `json:"imported"`
}

// ─── The public surfaces (PULSE-103, M4, design §3.5a) ───────────────────────

// PublicImportedStats is the aggregate the public surfaces serve (REST /stats, MCP get_stats) and
// the provenance of the imported days it includes, from ONE scope. Filtered, it never merges
// (rule 1) and the provenance says "filtered", naming the days it left out.
func PublicImportedStats(ctx context.Context, db PublicStatsStore, site *database.Site, start, end time.Time, filters []database.DimensionFilter) (*database.Stats, database.ImportedProvenance, error) {
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return nil, database.ImportedProvenance{}, err
	}
	ctx = database.WithImportScope(ctx, scope)
	// Routed through the consumer's surface flag when the caller marked one (PULSE-298, Track G:
	// CH_READ_PUBLIC_API for /stats, CH_READ_MCP for get_stats); unmarked callers run the leaf.
	stats, err := routedStats(ctx, site, start, end, filters, scope, func(ctx context.Context) (*database.Stats, error) {
		if len(filters) > 0 {
			return db.GetFilteredStatsForDateRange(ctx, site.ID, start, end, filters)
		}
		return db.GetStatsForDateRange(ctx, site.ID, start, end, EffectiveSiteTimezone(site))
	})
	if err != nil {
		return nil, database.ImportedProvenance{}, err
	}
	return stats, scope.Provenance(start, end, len(filters) > 0), nil
}

// PublicDailySeries is the unfiltered day series the public surfaces serve (MCP get_daily_series,
// both daily exports), its provenance, and the span it merged — each day's instrument is
// span.Instrument(day, day) — all from ONE scope.
func PublicDailySeries(ctx context.Context, db PublicSeriesStore, site *database.Site, start, end time.Time) ([]*database.DailyStat, database.ImportedProvenance, *database.ImportedSpan, error) {
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return nil, database.ImportedProvenance{}, nil, err
	}
	// Routed like PublicImportedStats (PULSE-298): MCP get_daily_series and both daily exports.
	rows, err := routedSeries(database.WithImportScope(ctx, scope), db, site, start, end, "day", nil, scope,
		func(ctx context.Context) ([]*database.DailyStat, error) {
			return db.GetTimeSeriesStats(ctx, site.ID, start, end, "day", nil, EffectiveSiteTimezone(site))
		})
	if err != nil {
		return nil, database.ImportedProvenance{}, nil, err
	}
	return rows, scope.SeriesProvenance(start, end, "day", false), scope.SeriesSpan(start, end, "day", false), nil
}

// PublicSeriesStore is the slice of the database client a public day series reads.
type PublicSeriesStore interface {
	ImportScopeLoader
	GetTimeSeriesStats(ctx context.Context, siteID string, startDate, endDate time.Time, interval string, filters []database.DimensionFilter, timezone ...string) ([]*database.DailyStat, error)
}

// DimensionProvenanceStore computes one breakdown's provenance from a loaded scope; *database.Client
// has it.
type DimensionProvenanceStore interface {
	ImportScopeLoader
	DimensionProvenance(ctx context.Context, scope *database.ImportScope, dimension string, start, end time.Time, filtered bool) (database.ImportedProvenance, error)
}

// dayInstrument is a series day's `instrument` (YYYY-MM-DD): imported inside the span the series
// merged, measured anywhere else — including a day the source reported no row for (M4-c).
func dayInstrument(span *database.ImportedSpan, day string) string {
	return span.Instrument(day, day)
}

// setImportedHeaders writes an export's provenance as headers — CSV has nowhere to put a meta
// object, so the exports mirror meta.imported here (M4-e). X-Pulse-Imported-Included is on EVERY
// export response, false included, like X-Pulse-Min-Cell-Size is on every key-path export that has
// always carried it: a client reads it rather than inferring "nothing imported" from an absent header. The other
// four appear only when they have a value (a null has no header spelling).
func setImportedHeaders(c *gin.Context, p database.ImportedProvenance) {
	c.Header("X-Pulse-Imported-Included", strconv.FormatBool(p.Included))
	for name, v := range map[string]*string{
		"X-Pulse-Imported-From":    p.From,
		"X-Pulse-Imported-Through": p.Through,
		"X-Pulse-Imported-Source":  p.Source,
		"X-Pulse-Imported-Reason":  p.Reason,
	} {
		if v != nil {
			c.Header(name, *v)
		}
	}
}
