package database

import (
	"fmt"
	"strings"
)

// * DimensionFilter represents a filter on a specific dimension (e.g. browser, country).
// * Used to build parameterized WHERE clauses for stat queries.
type DimensionFilter struct {
	Dimension string   // * Logical dimension name (e.g. "browser", "country", "page")
	Operator  string   // * Operator: "is", "is_not", "contains", "not_contains"
	Values    []string // * One or more values to match against
}

// * dimensionToColumn maps logical dimension names to actual database column names.
var dimensionToColumn = map[string]string{
	"page":              "path",
	"referrer":          "referrer",
	"country":           "country",
	"city":              "city",
	"region":            "region",
	"browser":           "browser",
	"os":                "os",
	"device":            "device_type",
	"screen_resolution": "screen_resolution",
	"utm_source":        "utm_source",
	"utm_medium":        "utm_medium",
	"utm_campaign":      "utm_campaign",
	"utm_term":          "utm_term",
	"utm_content":       "utm_content",
	"language":          "language",
	"timezone":          "timezone",
	"event_name":        "event_name",
}

// channelCaseExpr is the SQL CASE expression used to classify events into marketing channels.
// Shared between GetChannelStats and channel-based filtering.
//
// 🔴 Every referrer comparison goes through LOWER(). The column holds SIX
// provenances' spellings (observed hostnames, display tokens, and — historically —
// capitalised hostnames the old utm default branch invented, e.g. `Chatgpt.com`),
// and Postgres LIKE is case-sensitive: before this, `Chatgpt.com` matched neither
// the IN list nor `LIKE '%chatgpt.%'` and 67% of ChatGPT traffic filed as
// "Referral", which (while shared dashboards still had the n>=5 floor) pushed the AI row under it.
// History is not rewritten; the classifier accepts every case variant instead.
const channelCaseExpr = `CASE
	WHEN LOWER(COALESCE(utm_medium, '')) LIKE '%%email%%' THEN 'Email'
	WHEN LOWER(COALESCE(utm_medium, '')) IN ('cpc', 'ppc', 'paid', 'paidsearch') THEN 'Paid Search'
	WHEN LOWER(COALESCE(utm_medium, '')) IN ('paid_social', 'paidsocial', 'paid-social') THEN 'Paid Social'
	WHEN LOWER(COALESCE(utm_medium, '')) IN ('display', 'banner', 'cpm') THEN 'Display'
	WHEN LOWER(COALESCE(utm_medium, '')) = 'affiliate' THEN 'Affiliate'
	WHEN LOWER(COALESCE(utm_medium, '')) = 'sms' THEN 'SMS'
	WHEN LOWER(referrer) IN ('google', 'bing', 'duckduckgo', 'yahoo', 'baidu', 'yandex', 'ecosia', 'brave', 'startpage')
	     OR LOWER(referrer) LIKE '%%google.%%' OR LOWER(referrer) LIKE '%%bing.%%' OR LOWER(referrer) LIKE '%%duckduckgo.%%'
	     OR LOWER(referrer) LIKE '%%yahoo.%%' OR LOWER(referrer) LIKE '%%baidu.%%' OR LOWER(referrer) LIKE '%%yandex.%%'
	     OR LOWER(referrer) LIKE '%%ecosia.%%' OR LOWER(referrer) LIKE '%%brave.%%' OR LOWER(referrer) LIKE '%%startpage.%%'
	     THEN 'Organic Search'
	WHEN LOWER(referrer) IN ('facebook', 'instagram', 'twitter', 'linkedin', 'reddit', 'tiktok', 'pinterest', 'snapchat', 'threads', 'whatsapp', 'telegram', 'mastodon')
	     OR LOWER(referrer) LIKE '%%facebook.%%' OR LOWER(referrer) LIKE '%%instagram.%%' OR LOWER(referrer) LIKE '%%twitter.%%'
	     OR LOWER(referrer) LIKE '%%linkedin.%%' OR LOWER(referrer) LIKE '%%reddit.%%' OR LOWER(referrer) LIKE '%%tiktok.%%'
	     OR LOWER(referrer) LIKE '%%pinterest.%%' OR LOWER(referrer) LIKE '%%snapchat.%%' OR LOWER(referrer) LIKE '%%t.co'
	     THEN 'Organic Social'
	WHEN LOWER(referrer) IN ('chatgpt', 'perplexity', 'claude', 'gemini', 'copilot', 'deepseek', 'grok', 'you.com', 'phind', 'meta ai')
	     OR LOWER(referrer) LIKE '%%chatgpt.%%' OR LOWER(referrer) LIKE '%%perplexity.%%' OR LOWER(referrer) LIKE '%%claude.%%'
	     OR LOWER(referrer) LIKE '%%gemini.%%' OR LOWER(referrer) LIKE '%%deepseek.%%' OR LOWER(referrer) LIKE '%%openai.%%'
	     THEN 'AI'
	WHEN LOWER(referrer) IN ('youtube', 'vimeo') OR LOWER(referrer) LIKE '%%youtube.%%' OR LOWER(referrer) LIKE '%%vimeo.%%'
	     THEN 'Organic Video'
	WHEN LOWER(referrer) IN ('direct', 'shared link') THEN 'Direct'
	WHEN referrer IS NOT NULL AND referrer != '' THEN 'Referral'
	ELSE 'Unknown'
END`

// * ChannelCaseExpr exports channelCaseExpr for callers outside this package (internal/aggregator's
// * dashboard rollups writer, PULSE-182) that need the IDENTICAL channel classification a live read
// * uses, rather than a second copy that could drift from it. Same constant, just visible.
const ChannelCaseExpr = channelCaseExpr

// * ValidDimension returns true if the dimension name maps to a known column or computed expression.
func ValidDimension(dim string) bool {
	if dim == "channel" {
		return true
	}
	_, ok := dimensionToColumn[dim]
	return ok
}

// * JourneyFilterDimensions are the dimensions supported by the journeys endpoints:
// * the columns the Journeys store keeps per flow (journey_flows' referrer, country,
// * device_type; internal/analytics/chjourneys/schema.sql). Ordered for a stable
// * supported_dimensions hint in 400 responses.
var JourneyFilterDimensions = []string{"country", "device", "referrer"}

// * ValidJourneyDimension reports whether a dimension can filter journey queries.
func ValidJourneyDimension(dim string) bool {
	for _, d := range JourneyFilterDimensions {
		if d == dim {
			return true
		}
	}
	return false
}

// * ValidOperator returns true if the operator is one of the supported filter operators.
func ValidOperator(op string) bool {
	switch op {
	case "is", "is_not", "contains", "not_contains":
		return true
	}
	return false
}

// * filterRowClauses is the shared core of BuildFilterClause and BuildFilterPredicate: for each
// * filter it renders ONE boolean SQL expression true of a single `events` row (no "AND" glue,
// * no leading/trailing parens), or skips the filter silently (an unknown dimension, or an
// * operator that matched no case — ValidDimension/ValidOperator are expected to have refused
// * both upstream, but this mirrors the old switch's silent-skip exactly rather than guessing).
// * paramIdx is advanced past every placeholder it consumes, so a caller can keep numbering
// * filters consistently across repeated calls (there are none today, but nothing here assumes
// * it is called at most once).
// *
// * Pulled out so BuildFilterClause's WHERE-clause restriction and BuildFilterPredicate's bare
// * boolean (used outside a WHERE, e.g. inside a window function's bool_or()) can never drift on
// * what "the filter" means — two copies of this switch is exactly the kind of divergence this
// * file's own channel-matching comment warns about elsewhere in the codebase.
func filterRowClauses(filters []DimensionFilter, startParam int) ([]string, []interface{}) {
	var clauses []string
	var args []interface{}
	paramIdx := startParam

	for _, f := range filters {
		var col string
		if f.Dimension == "channel" {
			col = "(" + channelCaseExpr + ")"
		} else {
			var ok bool
			col, ok = dimensionToColumn[f.Dimension]
			if !ok {
				continue
			}
		}

		switch f.Operator {
		case "is":
			if len(f.Values) == 1 {
				clauses = append(clauses, fmt.Sprintf("%s = $%d", col, paramIdx))
				args = append(args, f.Values[0])
				paramIdx++
			} else {
				// * IN clause with multiple values
				placeholders := make([]string, len(f.Values))
				for i, v := range f.Values {
					placeholders[i] = fmt.Sprintf("$%d", paramIdx)
					args = append(args, v)
					paramIdx++
				}
				clauses = append(clauses, fmt.Sprintf("%s IN (%s)", col, strings.Join(placeholders, ", ")))
			}

		case "is_not":
			if len(f.Values) == 1 {
				// * NULL-safe: exclude rows where column equals the value OR column is NULL
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR %s != $%d)", col, col, paramIdx))
				args = append(args, f.Values[0])
				paramIdx++
			} else {
				// * NOT IN clause, NULL-safe
				placeholders := make([]string, len(f.Values))
				for i, v := range f.Values {
					placeholders[i] = fmt.Sprintf("$%d", paramIdx)
					args = append(args, v)
					paramIdx++
				}
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR %s NOT IN (%s))", col, col, strings.Join(placeholders, ", ")))
			}

		case "contains":
			// * ILIKE with wildcard wrapping for each value, OR-combined
			if len(f.Values) == 1 {
				clauses = append(clauses, fmt.Sprintf("%s ILIKE $%d", col, paramIdx))
				args = append(args, "%"+f.Values[0]+"%")
				paramIdx++
			} else {
				likeClauses := make([]string, len(f.Values))
				for i, v := range f.Values {
					likeClauses[i] = fmt.Sprintf("%s ILIKE $%d", col, paramIdx)
					args = append(args, "%"+v+"%")
					paramIdx++
				}
				clauses = append(clauses, "("+strings.Join(likeClauses, " OR ")+")")
			}

		case "not_contains":
			// * NOT ILIKE, NULL-safe, AND-combined (exclude all values)
			if len(f.Values) == 1 {
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR %s NOT ILIKE $%d)", col, col, paramIdx))
				args = append(args, "%"+f.Values[0]+"%")
				paramIdx++
			} else {
				likeClauses := make([]string, len(f.Values))
				for i, v := range f.Values {
					likeClauses[i] = fmt.Sprintf("%s NOT ILIKE $%d", col, paramIdx)
					args = append(args, "%"+v+"%")
					paramIdx++
				}
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR (%s))", col, strings.Join(likeClauses, " AND ")))
			}
		}
	}

	return clauses, args
}

// * BuildFilterClause generates a parameterized WHERE fragment from a slice of DimensionFilters.
// * startParam is the next available $N placeholder index (1-based).
// * Returns the SQL fragment (prefixed with " AND " for each filter) and the corresponding args slice.
// * If filters is empty, returns ("", nil).
func BuildFilterClause(filters []DimensionFilter, startParam int) (string, []interface{}) {
	clauses, args := filterRowClauses(filters, startParam)
	if len(clauses) == 0 {
		return "", nil
	}

	// * Prefix each clause with " AND " so it can be appended directly to an existing WHERE
	sql := ""
	for _, clause := range clauses {
		sql += " AND " + clause
	}

	return sql, args
}

// * BuildFilterPredicate renders the same filters as ONE boolean SQL expression evaluable on a
// * single `events` row OUTSIDE a WHERE clause — e.g. as the argument to bool_or() in a window
// * function, where a qualifying session is any session with at least one row making every active
// * filter true on that SAME row simultaneously (multiple filters AND together exactly as
// * BuildFilterClause's single WHERE does; this is not "filter 1 matches some row and filter 2
// * matches some other row").
// *
// * With no filters it returns the literal "TRUE" — every row (and so every session) qualifies,
// * the predicate-world mirror of BuildFilterClause's "" leaving a WHERE clause unrestricted.
// * Parameters are numbered identically to BuildFilterClause given the same startParam, so a
// * caller building both from the SAME filters slice (there is no query that does today, but
// * nothing here assumes otherwise) could use either against the same arg offset.
// *
// * NULL handling is automatic, not special-cased: a per-row clause that evaluates to SQL NULL
// * (e.g. `col = $n` against a NULL column) is neither TRUE nor FALSE, and bool_or() ignores NULL
// * inputs the same way COUNT/SUM do — it returns NULL only when EVERY row in the partition was
// * NULL, never promoting a NULL to TRUE. A caller testing `WHERE session_qualifies` therefore
// * drops that session exactly as the old WHERE-clause form did (`WHERE NULL` is "no row"), with
// * no separate NULL branch required.
func BuildFilterPredicate(filters []DimensionFilter, startParam int) (string, []interface{}) {
	clauses, args := filterRowClauses(filters, startParam)
	if len(clauses) == 0 {
		return "TRUE", nil
	}
	return "(" + strings.Join(clauses, ") AND (") + ")", args
}

// * StripEventNameFilter removes any event_name filters from the slice.
// * Used by pageview-only stat handlers to prevent silently returning zero results
// * when the user has an event_name filter active (those handlers hardcode event_name = 'pageview').
func StripEventNameFilter(filters []DimensionFilter) []DimensionFilter {
	result := make([]DimensionFilter, 0, len(filters))
	for _, f := range filters {
		if f.Dimension != "event_name" {
			result = append(result, f)
		}
	}
	return result
}
