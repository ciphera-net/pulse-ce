package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// * ErrFunnelStepOutOfRange is returned when the requested breakdown step
// * does not exist on the funnel — a user-input problem the handler maps to
// * a 400, not a 500 that pollutes error-rate alerting with typos.
var ErrFunnelStepOutOfRange = errors.New("funnel step out of range")

// * Every dimension value is a row, whatever its entrant count. From 26-08-2026
// * until 21-10-2026 a value with fewer than 5 entrants was withheld whole (the
// * house n>=5 floor); D8 removed that floor from every surface ("all data needs
// * to be accurate"), so the published entrants sum to the summary's step-1
// * count again, up to the top-20 limit.

// FunnelBreakdownEntry represents a single dimension value's funnel performance
type FunnelBreakdownEntry struct {
	Value string `json:"value"`
	// * Always set on returned rows since 26-08-2026; the pointers are kept so
	// * the wire shape stays stable and readers keep their null guards.
	Visitors   *int     `json:"visitors"` // sessions that reached the target step, chained through every prior step
	Entrants   int      `json:"entrants"` // sessions that entered the funnel (step 1) under this dimension value
	Conversion *float64 `json:"conversion"`
}

// FunnelBreakdown represents funnel stats broken down by a dimension at a specific step
type FunnelBreakdown struct {
	Step      int                    `json:"step"`
	Dimension string                 `json:"dimension"`
	Entries   []FunnelBreakdownEntry `json:"entries"`
}

// GetFunnelBreakdown returns visitor counts and conversion rates for a specific funnel step,
// broken down by a dimension (e.g. browser, country, device).
func (c *Client) GetFunnelBreakdown(ctx context.Context, funnelID, siteID string, stepNum int, dimension string, from, to time.Time, pf PageFilters) (*FunnelBreakdown, error) {
	// * The site's funnel query slots, like every other saved-funnel read (funnels_request_bounds.go).
	ctx = withFunnelQuerySlots(ctx, siteID)
	// 1. Load funnel definition
	funnel, err := c.GetFunnelByID(ctx, funnelID, siteID)
	if err != nil {
		return nil, fmt.Errorf("get funnel breakdown: %w", err)
	}

	if len(funnel.Steps) == 0 {
		return &FunnelBreakdown{Step: stepNum, Dimension: dimension, Entries: []FunnelBreakdownEntry{}}, nil
	}
	// The funnel's own visits (migration 291) hold for its breakdown too, on top of the page's filters.
	pf.FunnelVisits = funnel.VisitFilters()

	// 2. Validate step number
	if stepNum < 0 || stepNum >= len(funnel.Steps) {
		return nil, fmt.Errorf("%w: step %d (funnel has %d steps)", ErrFunnelStepOutOfRange, stepNum, len(funnel.Steps))
	}

	// 3. Resolve the dimension: a column, or the computed channel expression.
	// * 'channel' passes ValidDimension and works in every filter bar, but had
	// * no entry in dimensionToColumn — selecting it here 500'd. Same
	// * single-Sprintf %% convention as stats.go's use of channelCaseExpr.
	var dimCol string
	if dimension == "channel" {
		dimCol = "(" + channelCaseExpr + ")"
	} else {
		var ok bool
		dimCol, ok = dimensionToColumn[dimension]
		if !ok {
			return nil, fmt.Errorf("unknown dimension: %s", dimension)
		}
	}

	// 4. ReDoS mitigation: validate regex steps
	compileCtx, cancel := context.WithTimeout(ctx, regexCompileTimeout)
	defer cancel()
	for _, step := range funnel.Steps {
		if step.GetCategory() == "page" && step.Type == "regex" {
			if err := compileRegexWithTimeout(compileCtx, step.Value); err != nil {
				return nil, fmt.Errorf("invalid or unsafe regex in funnel step: %w", err)
			}
		}
	}

	// 6. Build step conditions
	stepBoolCols, allStepConditions, args, argOffset := buildFunnelStepParts(siteID, funnel.Steps, from, to)

	// 7. Build dimension filter clause
	filterClause, filterArgs := BuildFilterClause(pf.Dimensions, argOffset+1)
	args = append(args, filterArgs...)

	targetStep := stepNum + 1 // 1-based in the query

	// * The chain CTEs are the SAME ones the summary query uses
	// * (buildChainedStepCTEs), so "reached step N" means the same thing on
	// * both surfaces: every prior step completed, in order, within the
	// * same visit. This query used to keep its own unchained copy and
	// * counted step-skippers — prod showed step 3 = 0 on the summary and 9
	// * here for the same funnel and window.
	chainCTEs := ""
	if ctes := buildChainedStepCTEs(len(funnel.Steps)); len(ctes) > 0 {
		chainCTEs = "," + strings.Join(ctes, ",")
	}

	// * Each session is attributed to ONE dimension value — that of its step-1
	// * entry event (DISTINCT ON picks the earliest step-1 match, the same
	// * step_time as the summary's MIN). A dimension whose entrants never
	// * complete the target step is still reported, with zero visitors —
	// * absence would read as "no such traffic" when the truth is "they all
	// * dropped". (Published entrants sum to the summary's step-1 count, up to
	// * the top-20 limit.)
	query := fmt.Sprintf(`
		WITH matching_events AS (
			SELECT
				session_id,
				timestamp,
				%s AS dim_value,
				%s
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
			  AND timestamp >= $2 AND timestamp <= $3::timestamptz + INTERVAL %s
			  AND (%s)
			  %s
		),
		step1_completed AS (
			-- * Entries restricted to [from, $3]; the scan above runs one day
			-- * past $3 so a later step completed just after the range — within
			-- * the same visit — is still counted. Matches GetFunnelStats.
			SELECT DISTINCT ON (session_id) session_id, timestamp as step_time, dim_value
			FROM matching_events
			WHERE m1 AND timestamp <= $3
			ORDER BY session_id, timestamp
		)%s,
		per_dim AS (
			SELECT COALESCE(s1.dim_value::text, '(unknown)') as dim_value,
			       COUNT(sn.session_id) as visitors,
			       COUNT(*) as entrants,
			       (COUNT(sn.session_id)::float / COUNT(*)) * 100.0 as conversion
			FROM step1_completed s1
			LEFT JOIN step%d_completed sn ON sn.session_id = s1.session_id
			GROUP BY s1.dim_value
		)
		SELECT dim_value, visitors, entrants, conversion
		FROM per_dim
		ORDER BY visitors DESC, entrants DESC, dim_value ASC
		LIMIT 20
	`,
		dimCol,
		strings.Join(stepBoolCols, ", "),
		funnelScanLookahead,
		strings.Join(allStepConditions, " OR "),
		funnelVisitFilterPG(filterClause, funnelRangeWindowPG),
		chainCTEs,
		targetStep,
	)

	// * Routed (PULSE-236 Track D): this Postgres statement is the leaf; under CH_READ_FUNNELS the
	// * ClickHouse twin (FunnelBreakdownCHSQL) answers instead, falling back here on any error.
	pgLeaf := func(ctx context.Context) ([]FunnelBreakdownEntry, error) {
		queryCtx, cancel2 := context.WithTimeout(ctx, funnelStatsQueryTimeout)
		defer cancel2()

		rows, err := c.getDB().QueryContext(queryCtx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("funnel breakdown query failed: %w", err)
		}
		defer rows.Close()

		var entries []FunnelBreakdownEntry
		for rows.Next() {
			var entry FunnelBreakdownEntry
			var visitors sql.NullInt64
			var conversion sql.NullFloat64
			if err := rows.Scan(&entry.Value, &visitors, &entry.Entrants, &conversion); err != nil {
				return nil, fmt.Errorf("funnel breakdown scan failed: %w", err)
			}
			if visitors.Valid {
				v := int(visitors.Int64)
				entry.Visitors = &v
			}
			if conversion.Valid {
				cv := conversion.Float64
				entry.Conversion = &cv
			}
			entries = append(entries, entry)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("funnel breakdown rows error: %w", err)
		}
		return entries, nil
	}
	entries, err := funnelBreakdownRouted(ctx, siteID, funnel.Steps, targetStep, dimension, from, to, pf, pgLeaf)
	if err != nil {
		return nil, err
	}

	if entries == nil {
		entries = []FunnelBreakdownEntry{}
	}

	return &FunnelBreakdown{
		Step:      stepNum,
		Dimension: dimension,
		Entries:   entries,
	}, nil
}
