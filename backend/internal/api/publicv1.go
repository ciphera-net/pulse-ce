package api

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// * PublicV1Middleware returns the public read surface's middleware chain, in
// * the order it has to run.
// *
// * It is a function rather than five Use() calls in main.go because the order
// * is load-bearing and was previously only a comment. Middleware that aborts
// * stops the chain, so anything mounted after the authenticator does not run
// * on a rejected request — which is how the CORS strip came to apply only to
// * successful responses while a 401 carried every header it was supposed to
// * remove. Defining the chain once, here, is what lets a test assert the
// * property instead of re-transcribing the order and asserting its own copy.
// *
// * The order:
// *
// *  1. APINoCORSMiddleware   — first, because it must run on EVERY response,
// *                             including the ones later middleware refuses.
// *                             It needs no credential, so refusing a browser
// *                             request here also avoids a pointless lookup.
// *  2. APIKeyAuthMiddleware  — establishes the principal. Everything after it
// *                             assumes one exists.
// *  3. APIKeyQuotaMiddleware — meters. After auth, because metering an
// *                             unauthenticated request lets anyone spend
// *                             someone else's budget.
// *  4. APIKeyConcurrency     — bounds in-flight database work.
// *  5. APIKeyUsageMiddleware — records what was read, after the response.
func PublicV1Middleware(store APIKeyStore, rdb *redis.Client, quota QuotaStore, usage UsageStore) []gin.HandlerFunc {
	return []gin.HandlerFunc{
		APINoCORSMiddleware(),
		APIKeyAuthMiddleware(store),
		APIKeyQuotaMiddleware(rdb, quota, PublicV1QuotaCost),
		APIKeyConcurrencyMiddleware(),
		APIKeyUsageMiddleware(usage),
	}
}

// * publicV1Error writes the one error shape this surface promises.
// *
// * A typed helper rather than a gin.H literal per call site: the shape is a
// * documented contract the CLI maps to process exit codes, and the way it
// * drifts is one handler spelling a field differently under pressure.
func publicV1Error(c *gin.Context, status int, errType, code, message string) {
	c.AbortWithStatusJSON(status, publicv1.Error{
		Error: publicv1.ErrorBody{Type: errType, Code: code, Message: message},
	})
}

func publicV1BadRequest(c *gin.Context, code, message string) {
	publicV1Error(c, http.StatusBadRequest, publicv1.ErrorTypeInvalidRequest, code, message)
}

func publicV1ServerError(c *gin.Context, code, message string) {
	publicV1Error(c, http.StatusInternalServerError, publicv1.ErrorTypeServerError, code, message)
}

// * publicFilterDimensions is the API's OWN allowlist, deliberately not
// * database.ValidDimension.
// *
// * Deferring to the internal validator would mean every dimension ever added
// * for the dashboard becomes public API the moment it is added — an
// * open-ended contract under a 24-month additive-only promise, growing without
// * anyone deciding to grow it. This list is changed on purpose or not at all.
// *
// * event_name is excluded although the internal DSL accepts it: /stats
// * aggregates pageviews, and the pageview handlers strip event_name filters
// * before querying. Accepting one would silently do nothing, which is worse
// * than refusing it.
var publicFilterDimensions = map[string]bool{
	"page":              true,
	"referrer":          true,
	"channel":           true,
	"country":           true,
	"region":            true,
	"city":              true,
	"browser":           true,
	"os":                true,
	"device":            true,
	"screen_resolution": true,
	"language":          true,
	"timezone":          true,
	"utm_source":        true,
	"utm_medium":        true,
	"utm_campaign":      true,
	"utm_term":          true,
	"utm_content":       true,
}

// * publicFilterDimensionList renders the allowlist for an error message, in a
// * stable order so the message does not shuffle between requests.
func publicFilterDimensionList() string {
	names := make([]string, 0, len(publicFilterDimensions))
	for name := range publicFilterDimensions {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// * refuseLegacyFilterParam writes a 400 when the request carries the internal
// * `filters=` DSL and returns true; callers MUST return on true.
// *
// * The DSL is refused rather than translated. Publishing it would mean being
// * bug-compatible with its escaping rules forever, and it is the parameter
// * through which every dimension was reachable uncapped. Refused loudly:
// * silently ignoring it would run an UNFILTERED query and return the whole
// * site's numbers to a caller who asked for a slice of it.
func refuseLegacyFilterParam(c *gin.Context) bool {
	if _, present := c.GetQuery("filters"); !present {
		return false
	}
	publicV1BadRequest(c, "legacy_filter_syntax",
		"Use repeated filter= parameters instead of filters=, for example filter=country==BE&filter=browser!=Firefox. See "+publicFilterDimensionList()+" for the supported dimensions.")
	return true
}

// * ParsePublicFilters reads the public filter syntax: repeated filter=
// * parameters of the form dimension==value or dimension!=value.
// *
// * Repeated parameters rather than one comma-joined value, because the moment
// * a list shares a string with its values it needs an escaping scheme — and
// * these values are real page paths and referrers, which contain commas,
// * pipes and percent signs routinely. That is exactly the problem that forced
// * the internal DSL to grow a "v2:" prefix and four escape sequences, and it
// * is a problem the URL layer already solves. Repeating the parameter has no
// * in-band delimiter to get wrong.
// *
// * Repeating one dimension ORs its values (country==BE, country==NL means
// * either); distinct dimensions AND. That matches the internal multi-value
// * semantics, so the mapping is a regrouping rather than a translation.
// *
// * Returns (filters, true) on success including when none are present, or
// * (nil, false) after writing a 400. Callers MUST return on false: the
// * response is already written.
func ParsePublicFilters(c *gin.Context) ([]database.DimensionFilter, bool) {
	filters, perr := ParsePublicFilterExprs(c.QueryArray("filter"))
	if perr != nil {
		publicV1BadRequest(c, perr.Code, perr.Message)
		return nil, false
	}
	return filters, true
}

// * ParsePublicFilterExprs is ParsePublicFilters over plain expressions — the
// * same syntax, allowlist, grouping and dimension cap for a caller whose
// * filters arrive as a JSON array. Returns (nil, nil) when there are none.
func ParsePublicFilterExprs(raw []string) ([]database.DimensionFilter, *PublicError) {
	if len(raw) == 0 {
		return nil, nil
	}

	// * Grouped by dimension+operator, with insertion order preserved so the
	// * generated SQL — and therefore the query plan — is deterministic for a
	// * given request rather than dependent on map iteration.
	type group struct {
		dimension string
		operator  string
		values    []string
	}
	var groups []*group
	index := map[string]*group{}

	for _, expr := range raw {
		dimension, operator, value, ok := splitFilterExpr(expr)
		if !ok {
			return nil, badRequest("invalid_filter",
				"Filter must be dimension==value or dimension!=value, for example filter=country==BE. Got: "+expr)
		}
		if !publicFilterDimensions[dimension] {
			return nil, badRequest("unknown_filter_dimension",
				"Unknown filter dimension "+dimension+". Supported: "+publicFilterDimensionList())
		}
		if value == "" {
			return nil, badRequest("empty_filter_value",
				"Filter value cannot be empty: "+expr)
		}

		key := dimension + "\x00" + operator
		g, seen := index[key]
		if !seen {
			g = &group{dimension: dimension, operator: operator}
			index[key] = g
			groups = append(groups, g)
		}
		g.values = append(g.values, value)
	}

	// * The cap counts DIMENSIONS, not parameters. Ten values on one dimension
	// * is a broad query; one value on each of three dimensions is a narrowing
	// * one, and narrowing is what singles out.
	dimensions := map[string]bool{}
	for _, g := range groups {
		dimensions[g.dimension] = true
	}
	if len(dimensions) > publicv1.MaxFilterDimensions {
		return nil, badRequest("too_many_filter_dimensions",
			"An API key may combine at most "+strconv.Itoa(publicv1.MaxFilterDimensions)+
				" filter dimensions; this request used "+strconv.Itoa(len(dimensions))+
				". Combining more narrows a query far enough to describe individuals rather than populations.")
	}

	filters := make([]database.DimensionFilter, 0, len(groups))
	for _, g := range groups {
		filters = append(filters, database.DimensionFilter{
			Dimension: g.dimension,
			Operator:  g.operator,
			Values:    g.values,
		})
	}
	return filters, nil
}

// splitFilterExpr splits "dimension==value" / "dimension!=value" into its
// parts. Checks != before == so that a value legitimately containing "==" is
// not mistaken for the operator.
func splitFilterExpr(expr string) (dimension, operator, value string, ok bool) {
	for _, candidate := range []struct{ token, op string }{
		{"!=", "is_not"},
		{"==", "is"},
	} {
		if i := strings.Index(expr, candidate.token); i > 0 {
			return strings.TrimSpace(expr[:i]), candidate.op, expr[i+len(candidate.token):], true
		}
	}
	return "", "", "", false
}

// * MapPublicStats converts an internal aggregate into the public DTO.
// *
// * Every number is published, filtered or not, at any size: the five-visitor
// * floor that withheld a filtered slice under five visitors (every metric, a
// * true zero too) was removed from every surface on 21-10-2026 (D8, "all data
// * needs to be accurate"). `meta.suppressed` stays on the wire, always false,
// * because the contract is additive-only.
// *
// * It takes the aggregate by value, so a missing result cannot reach it: a
// * store that returns no stats and no error has broken its contract, and the
// * handler answers that with a 500 rather than a body of nulls.
func MapPublicStats(stats database.Stats) publicv1.Stats {
	visitors := stats.Visitors
	pageviews := stats.Pageviews
	// The internal averages are nullable (nil = not measured, F11). This surface
	// has ALWAYS published 0 for those cases, and its wire shape is a 24-month
	// additive-only contract — a value that changes from 0 to null is a breaking
	// change for typed clients. So nil is converted back to 0 HERE and only here,
	// deliberately: the wart is frozen into the contract, not into the codebase.
	zeroWhenUnmeasured := func(p *float64) *float64 {
		if p == nil {
			z := 0.0
			return &z
		}
		v := *p
		return &v
	}

	return publicv1.Stats{
		Visitors:           &visitors,
		Pageviews:          &pageviews,
		BounceRate:         zeroWhenUnmeasured(stats.BounceRate),
		AvgDuration:        zeroWhenUnmeasured(stats.AvgDuration),
		AvgScrollDepth:     zeroWhenUnmeasured(stats.AvgScrollDepth),
		AvgVisibleDuration: zeroWhenUnmeasured(stats.AvgVisibleDuration),
	}
}

// * PublicV1QuotaCost prices a request by its route template.
// *
// * The quota middleware takes ONE cost function for the whole group and binds
// * it at group construction, so the per-route price has to be dispatched here
// * rather than declared alongside each handler. c.FullPath() is populated
// * before group middleware runs — gin matches the route first — so the
// * template is available at pricing time.
// *
// * The default is the most expensive shape on the surface, on purpose. A route
// * added without a price should be over-charged and noticed, not served free:
// * an unmetered endpoint on a credential-based bulk-read API is precisely the
// * failure the budget exists to prevent, and it would be invisible until a
// * bill or an outage.
func PublicV1QuotaCost(c *gin.Context) QuotaCost {
	switch c.FullPath() {
	case "/api/public/v1/me", "/api/public/v1/sites":
		// * Neither touches the events table. /me is served from the record the
		// * auth middleware already loaded; /sites is one indexed read of a
		// * table with tens of rows per organization.
		return QuotaCost{Days: 1, Dimensions: 0, ShapeWeight: shapeWeightAggregate}

	case "/api/public/v1/sites/:id/realtime":
		// * Redis sorted-set reads over a five-minute window, with no date
		// * range to scale by.
		return QuotaCost{Days: 1, Dimensions: 0, ShapeWeight: shapeWeightAggregate}

	case "/api/public/v1/sites/:id/stats":
		return StatsQuotaCost(c)

	case "/api/public/v1/sites/:id/breakdown":
		return BreakdownQuotaCost(c)

	default:
		return ExportQuotaCost(c)
	}
}

// * StatsQuotaCost prices an aggregate query from its range and filters.
// *
// * Priced before the handler validates anything, so it works from the raw
// * parameters and errs upward: an unparseable range is charged as the maximum
// * rather than the minimum, because a caller who can make pricing fail should
// * not be able to make it cheap.
func StatsQuotaCost(c *gin.Context) QuotaCost {
	dimensions, filtered := publicFilterShape(c)
	return QuotaCost{
		Days:        publicStatsDays(c),
		Dimensions:  dimensions,
		ShapeWeight: shapeWeightAggregate,
		Filtered:    filtered,
	}
}

// publicStatsDays estimates the span of a /stats request for pricing.
// Approximate by design — it prices the request, it does not answer it, and the
// handler resolves the real range in the site's timezone afterwards.
func publicStatsDays(c *gin.Context) int {
	return PublicRangeDays(c.Query("period"), c.Query("from"), c.Query("to"))
}

// * PublicRangeDays is publicStatsDays over plain values, so a caller whose
// * range arrives as JSON (an MCP tool) prices it by exactly the same rules.
func PublicRangeDays(period, from, to string) int {
	const maxDays = 366

	if period != "" {
		switch period {
		case "7d":
			return 7
		case "30d":
			return 30
		case "month":
			return 31
		case "year":
			return maxDays
		default:
			// * Unknown period: the handler will reject it, but pricing runs
			// * first and must not reward the unknown case.
			return maxDays
		}
	}

	if from == "" && to == "" {
		// * No range at all is not a malformed request — it is the documented
		// * default, which the handler resolves to defaultPublicPeriod. Pricing
		// * it as a year would over-charge the most ordinary call on the
		// * surface. A HALF-specified range is a different matter and falls
		// * through to the maximum below: the handler will reject it, and
		// * pricing must not make being wrong the cheap option.
		return 7
	}
	if from == "" || to == "" {
		return maxDays
	}
	start, err1 := time.Parse("2006-01-02", from)
	end, err2 := time.Parse("2006-01-02", to)
	if err1 != nil || err2 != nil {
		return maxDays
	}
	days := int(end.Sub(start).Hours()/24) + 1
	if days < 1 || days > maxDays {
		return maxDays
	}
	return days
}

// * EffectiveSiteTimezone is the timezone a query will actually be resolved in.
// *
// * sites.timezone is allowed to be EMPTY, and empty means unset — the site
// * settings form accepts it and internal/api/sites.go validates the value only
// * when one is present. Every read path already treats that as UTC:
// * time.LoadLocation("") returns UTC, and GetTimeSeriesStats substitutes "UTC"
// * before the value reaches Postgres.
// *
// * What did NOT handle it is the public contract. /sites reported
// * "timezone": "" and /stats echoed meta.range.timezone: "" — measured against
// * production on 07-08-2026, where two of eleven live sites have an empty
// * value. An empty string is not an IANA name, so a caller could not reproduce
// * the range it had just been given, and a client mapping the field to a
// * timezone type gets an error rather than a value.
// *
// * Reporting UTC is not a guess dressed as a fact: it is precisely what the
// * server used. The alternative — publishing the empty string — describes our
// * storage rather than our behaviour, and the caller cannot act on it.
// *
// * The underlying data would be better stored as UTC than as "", but that is a
// * write-path change: empty is the established "unset" value that the settings
// * form submits, so a NOT-EMPTY constraint would have to land together with a
// * UI that stops sending it.
func EffectiveSiteTimezone(site *database.Site) string {
	if site == nil || site.Timezone == "" {
		return "UTC"
	}
	return site.Timezone
}
