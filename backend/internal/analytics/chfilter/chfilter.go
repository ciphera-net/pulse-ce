// Package chfilter compiles the SAME parsed dashboard filter structure the Postgres path uses
// (database.DimensionFilter, produced by api.ParseFilters from the "filters" v2 query parameter)
// into ClickHouse SQL. It is the ClickHouse mirror of internal/database/filters.go
// (BuildFilterClause / BuildFilterPredicate): same dimensions, same operators, same NULL
// handling, same "contains" wildcard behaviour — reproduced on purpose, not independently
// redesigned, because the dashboard's engine switch (PULSE-236) requires the two paths to return
// byte-identical results for the same filter and the same snapshot of data.
//
// This package does not run a query itself and does not know a site id, a date range, or which
// card is asking — see Compile's doc comment for why, and for what "sessionScope" is for. Wiring
// it into the dashboard's ClickHouse read path is the integrator's job (PULSE-236), not this
// package's.
package chfilter

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
)

// dimensionColumn mirrors internal/database/filters.go's (unexported) dimensionToColumn table.
// The column names are identical on purpose: the ClickHouse events table is a column-for-column
// copy of Postgres's events table (PULSE-236 CDC), so every dimension here resolves to the SAME
// name it does in Postgres.
//
// Kept in sync BY HAND — dimensionToColumn is unexported, so there is no automated guard in the
// direction "Postgres gained a dimension chfilter does not know about yet"; TestDimensionsAreValidPostgresDimensions
// guards the other direction (everything chfilter claims to support really is a valid Postgres
// filter dimension). See that test's doc comment for the exact gap.
var dimensionColumn = map[string]string{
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

// channelCaseExprCH is the ClickHouse port of internal/database/filters.go's channelCaseExpr.
//
// A direct semantic port, not a rewrite: same branches, same order (CASE evaluates top to
// bottom and stops at the first match, so order is part of the semantics, not cosmetic), same
// fallback. Two syntactic differences from the Postgres source, neither changing behaviour:
//
//   - lower()/coalesce() instead of LOWER()/COALESCE() — ClickHouse's identifiers for the same
//     functions; SQL function names are case-insensitive in both engines.
//   - a single '%' per LIKE wildcard instead of Postgres's '%%'. The Postgres source doubles
//     them because channelCaseExpr is, at some call sites, spliced into a larger template that
//     is itself later passed through fmt.Sprintf as a FORMAT string (today_single_pass_sql.go,
//     funnels_breakdown.go) — %% there is Go's escape for a literal '%', not a SQL construct.
//     This package never does that: channelCaseExprCH is only ever substituted as a %s ARGUMENT
//     (never as a format string), so it needs no escaping. A single '%' and a doubled '%%' are
//     in any case the same LIKE pattern — '%' matches zero-or-more characters, so two in a row
//     match exactly what one does — so this difference could not change a result either way.
const channelCaseExprCH = `CASE
		WHEN lower(coalesce(utm_medium, '')) LIKE '%email%' THEN 'Email'
		WHEN lower(coalesce(utm_medium, '')) IN ('cpc', 'ppc', 'paid', 'paidsearch') THEN 'Paid Search'
		WHEN lower(coalesce(utm_medium, '')) IN ('paid_social', 'paidsocial', 'paid-social') THEN 'Paid Social'
		WHEN lower(coalesce(utm_medium, '')) IN ('display', 'banner', 'cpm') THEN 'Display'
		WHEN lower(coalesce(utm_medium, '')) = 'affiliate' THEN 'Affiliate'
		WHEN lower(coalesce(utm_medium, '')) = 'sms' THEN 'SMS'
		WHEN lower(referrer) IN ('google', 'bing', 'duckduckgo', 'yahoo', 'baidu', 'yandex', 'ecosia', 'brave', 'startpage')
		     OR lower(referrer) LIKE '%google.%' OR lower(referrer) LIKE '%bing.%' OR lower(referrer) LIKE '%duckduckgo.%'
		     OR lower(referrer) LIKE '%yahoo.%' OR lower(referrer) LIKE '%baidu.%' OR lower(referrer) LIKE '%yandex.%'
		     OR lower(referrer) LIKE '%ecosia.%' OR lower(referrer) LIKE '%brave.%' OR lower(referrer) LIKE '%startpage.%'
		     THEN 'Organic Search'
		WHEN lower(referrer) IN ('facebook', 'instagram', 'twitter', 'linkedin', 'reddit', 'tiktok', 'pinterest', 'snapchat', 'threads', 'whatsapp', 'telegram', 'mastodon')
		     OR lower(referrer) LIKE '%facebook.%' OR lower(referrer) LIKE '%instagram.%' OR lower(referrer) LIKE '%twitter.%'
		     OR lower(referrer) LIKE '%linkedin.%' OR lower(referrer) LIKE '%reddit.%' OR lower(referrer) LIKE '%tiktok.%'
		     OR lower(referrer) LIKE '%pinterest.%' OR lower(referrer) LIKE '%snapchat.%' OR lower(referrer) LIKE '%t.co'
		     THEN 'Organic Social'
		WHEN lower(referrer) IN ('chatgpt', 'perplexity', 'claude', 'gemini', 'copilot', 'deepseek', 'grok', 'you.com', 'phind', 'meta ai')
		     OR lower(referrer) LIKE '%chatgpt.%' OR lower(referrer) LIKE '%perplexity.%' OR lower(referrer) LIKE '%claude.%'
		     OR lower(referrer) LIKE '%gemini.%' OR lower(referrer) LIKE '%deepseek.%' OR lower(referrer) LIKE '%openai.%'
		     THEN 'AI'
		WHEN lower(referrer) IN ('youtube', 'vimeo') OR lower(referrer) LIKE '%youtube.%' OR lower(referrer) LIKE '%vimeo.%'
		     THEN 'Organic Video'
		WHEN lower(referrer) IN ('direct', 'shared link') THEN 'Direct'
		WHEN referrer IS NOT NULL AND referrer != '' THEN 'Referral'
		ELSE 'Unknown'
	END`

// resolveColumn returns the ClickHouse SQL text standing in for a filter's Dimension: either a
// bare (possibly Nullable) column name, or, for "channel", the parenthesized classifier
// expression — exactly as database.filterRowClauses resolves "channel" to
// "(" + channelCaseExpr + ")" rather than a column lookup.
func resolveColumn(dimension string) (string, bool) {
	if dimension == "channel" {
		return "(" + channelCaseExprCH + ")", true
	}
	col, ok := dimensionColumn[dimension]
	return col, ok
}

// pgCompatibleLikePattern builds the ClickHouse ILIKE pattern that matches EXACTLY the strings
// Postgres's "%"+value+"%" pattern matches, under Postgres's LIKE/ILIKE default escape character
// (backslash — there is no way to turn this off per-query, and filterRowClauses never tries to).
// Needed because, for a value containing a literal backslash, the two engines' LIKE engines
// disagree about what a backslash followed by an ORDINARY character (not %, _, or another
// backslash) means — measured directly against both engines (not assumed from documentation),
// recorded in the "Filters" section of an internal note:
//
//   - Postgres drops the backslash and treats the following character as a forced literal,
//     wildcard meaning and all: `'back\slash' LIKE '%back\slash%'` is FALSE (the pattern's `\s`
//     becomes a literal "s", so the effective pattern has no backslash in it at all and does not
//     match the stored value, which does).
//   - ClickHouse has no such case and keeps BOTH characters literally: the same pattern text
//     against ClickHouse requires the stored value to contain that literal backslash too.
//
// Both engines agree, and this function preserves unchanged, on the other three cases a backslash
// can introduce: `\%` and `\_` escape a literal percent/underscore (never a wildcard), and `\\`
// escapes a literal backslash — and on a BARE (non-backslash-preceded) '%' or '_' acting as a real
// wildcard, which is the half of Postgres's missing value-escaping this package deliberately keeps
// (see the "contains" case's comment at the call site).
//
// A second, easy-to-miss consequence of operating on the WHOLE pattern (leading/trailing '%'
// included, not just the raw value) rather than the value in isolation: a value ending in an
// UNPAIRED backslash consumes the WRAPPING trailing '%' Postgres's own code appends right after
// it, turning it from a wildcard into a required literal '%' — measured directly
// (`'foo%' LIKE '%foo\%'` is TRUE; `'fooX' LIKE '%foo\%'` is FALSE). Operating on "%"+value+"%" as
// one string, as this function does, reproduces that boundary interaction instead of missing it.
func pgCompatibleLikePattern(value string) string {
	full := []rune("%" + value + "%")
	var out strings.Builder
	for i := 0; i < len(full); i++ {
		c := full[i]
		if c == '\\' && i+1 < len(full) {
			// Postgres's escape character: unconditionally forces the NEXT rune literal and
			// drops itself, whatever that rune is — this is the one rule that differs from
			// ClickHouse's own LIKE escaping for an "ordinary" following character.
			i++
			writeCHLikeLiteral(&out, full[i])
			continue
		}
		// Not escaped: '%'/'_' are real wildcards in both engines when not backslash-preceded,
		// and nothing else is special to Postgres's LIKE at this position.
		out.WriteRune(c)
	}
	return out.String()
}

// writeCHLikeLiteral writes c to a ClickHouse LIKE pattern so it is matched as a literal
// character, never as a wildcard: '%', '_' and '\\' are ClickHouse's own three special pattern
// characters (the same three Postgres's escape mechanism recognises) and must be backslash-
// escaped to lose their meaning there; anything else has no special meaning to ClickHouse's LIKE
// and is written through unchanged.
func writeCHLikeLiteral(out *strings.Builder, c rune) {
	switch c {
	case '%', '_', '\\':
		out.WriteByte('\\')
	}
	out.WriteRune(c)
}

// rowClauses renders one ClickHouse boolean SQL expression per filter — the same shape
// database.filterRowClauses renders for Postgres, column for column and operator for operator.
// Each clause is true of a single `events` row; clauses are not ANDed together here (the two
// callers below combine them differently, exactly as BuildFilterClause and BuildFilterPredicate
// do from the same Postgres helper).
//
// Placeholders are "?", database/sql's positional convention — unlike Postgres's numbered $N,
// "?" carries no index, so args must be consumed by the caller in the exact left-to-right order
// the returned clause text is concatenated into the final query (see Compile's doc comment).
//
// UNLIKE filterRowClauses, an unknown dimension or operator is an ERROR here, not a silent skip.
// This cannot change behaviour today: api.ParseFilters already rejects anything outside
// database.ValidDimension/database.ValidOperator before a filter ever reaches either compiler, so
// neither this function nor filterRowClauses' silent "continue" is ever reached by a real
// request. Erroring is strictly safer for this new code path if that upstream invariant is ever
// violated by a future caller that skips ParseFilters — see the package doc comment's "Deviations
// from Postgres" note in Compile.
func rowClauses(filters []database.DimensionFilter) ([]string, []any, error) {
	clauses := make([]string, 0, len(filters))
	var args []any

	for _, f := range filters {
		col, ok := resolveColumn(f.Dimension)
		if !ok {
			return nil, nil, fmt.Errorf("chfilter: unknown dimension %q", f.Dimension)
		}

		switch f.Operator {
		case "is":
			if len(f.Values) == 1 {
				clauses = append(clauses, fmt.Sprintf("%s = ?", col))
				args = append(args, f.Values[0])
			} else {
				placeholders := make([]string, len(f.Values))
				for i, v := range f.Values {
					placeholders[i] = "?"
					args = append(args, v)
				}
				clauses = append(clauses, fmt.Sprintf("%s IN (%s)", col, strings.Join(placeholders, ", ")))
			}

		case "is_not":
			if len(f.Values) == 1 {
				// NULL-safe, exactly as Postgres's filterRowClauses: a NULL column never equals
				// the excluded value, so it must be let THROUGH an "is not X" filter rather than
				// dropped by a bare "col != ?" (which evaluates NULL, not true, on a NULL column,
				// and WHERE discards a NULL the same way it discards false).
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR %s != ?)", col, col))
				args = append(args, f.Values[0])
			} else {
				placeholders := make([]string, len(f.Values))
				for i, v := range f.Values {
					placeholders[i] = "?"
					args = append(args, v)
				}
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR %s NOT IN (%s))", col, col, strings.Join(placeholders, ", ")))
			}

		case "contains":
			// Case-INsensitive, like Postgres's ILIKE. The value is wrapped in '%' wildcards and
			// bound as ONE parameter — never concatenated into the SQL text. A bare '%' or '_'
			// typed by the user acts as a wildcard in both engines, byte for byte — that half of
			// Postgres's lack of value-escaping is a real quirk this package reproduces rather
			// than corrects. A value containing a literal BACKSLASH is a second, sharper version
			// of the same quirk the two engines do NOT agree on by default — see
			// pgCompatibleLikePattern's doc comment — so the value is translated through it
			// instead of wrapped directly.
			if len(f.Values) == 1 {
				clauses = append(clauses, fmt.Sprintf("%s ILIKE ?", col))
				args = append(args, pgCompatibleLikePattern(f.Values[0]))
			} else {
				likeClauses := make([]string, len(f.Values))
				for i, v := range f.Values {
					likeClauses[i] = fmt.Sprintf("%s ILIKE ?", col)
					args = append(args, pgCompatibleLikePattern(v))
				}
				clauses = append(clauses, "("+strings.Join(likeClauses, " OR ")+")")
			}

		case "not_contains":
			if len(f.Values) == 1 {
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR %s NOT ILIKE ?)", col, col))
				args = append(args, pgCompatibleLikePattern(f.Values[0]))
			} else {
				likeClauses := make([]string, len(f.Values))
				for i, v := range f.Values {
					likeClauses[i] = fmt.Sprintf("%s NOT ILIKE ?", col)
					args = append(args, pgCompatibleLikePattern(v))
				}
				clauses = append(clauses, fmt.Sprintf("(%s IS NULL OR (%s))", col, strings.Join(likeClauses, " AND ")))
			}

		default:
			return nil, nil, fmt.Errorf("chfilter: unknown operator %q", f.Operator)
		}
	}

	return clauses, args, nil
}

// Compile turns a parsed filter list into ClickHouse SQL. filters is the SAME
// []database.DimensionFilter api.ParseFilters produces from the "filters" v2 query parameter and
// database.BuildFilterClause/BuildFilterPredicate already consume for Postgres — this function is
// not a second parser, it is a second renderer of the same parsed structure.
//
// siteTZ is the site's IANA timezone, accepted for parity with the rest of the dashboard engine's
// per-request site context. No dimension or operator compiled here is timezone-sensitive today
// (every one is a categorical string match — see dimensionColumn), so Compile does not currently
// read it. It is part of the signature, not dropped, because a future filter dimension defined in
// site-local time (e.g. an hour-of-day or day-of-week filter) would need it, and changing this
// function's signature to add it later would be a breaking change for every caller the
// integrator wires up. This is stated here rather than left to be discovered: nothing in this
// package silently ignores a case it should handle — siteTZ has no case to handle yet.
//
// Returns:
//
//   - where: a WHERE-appendable fragment, the ClickHouse mirror of database.BuildFilterClause.
//     Empty when filters is empty. Non-empty, it already carries its own leading " AND " and
//     ANDs every filter together, so a caller appends it directly after an existing WHERE
//     clause's final predicate: `"...WHERE site_id = ? AND timestamp >= ?" + where`.
//
//   - sessionScope: a bare boolean SQL expression, the ClickHouse mirror of
//     database.BuildFilterPredicate. "1" when filters is empty (ClickHouse's literal true,
//     playing the role Postgres's "TRUE" plays in BuildFilterPredicate), otherwise every
//     filter's clause ANDed together with no surrounding "WHERE" or leading "AND" — safe to
//     drop directly into a boolean-valued position such as a window aggregate's argument.
//     This exists because of PULSE-229: an entry/exit-page (or any other visit-level) card does
//     NOT want "only the rows matching the filter" — it wants "every row of every SESSION that
//     has at least one row matching the filter", because the filter decides which sessions
//     qualify while the card still reports that session's true (unfiltered) entry/exit page.
//     Postgres answers this with `bool_or(<predicate>) OVER (PARTITION BY session_id)`;
//     ClickHouse's equivalent is a window aggregate over the same boolean, e.g.
//     `max(toUInt8(<sessionScope>)) OVER (PARTITION BY session_id)` or, outside a window,
//     `session_id IN (SELECT session_id FROM events WHERE <site/date/excluded/convicted
//     predicates> AND (<sessionScope>) GROUP BY session_id)`. Compile cannot emit either form
//     itself — it is given no site id and no date range, the same way BuildFilterPredicate
//     commits to nothing beyond the bare predicate and leaves the WHERE/window it lives inside
//     to its caller. Composing that qualifying query is the dashboard integrator's job.
//
//   - args: the bound parameter values, in the exact order their "?" placeholders appear when
//     `where` and `sessionScope` are read left to right. where and sessionScope render the SAME
//     underlying per-filter clauses (sessionScope bare, where wrapped for a WHERE clause), so
//     they consume args identically — a caller using ONLY where, or ONLY sessionScope, binds
//     args in the order given either way. A caller that embeds BOTH where and sessionScope in
//     ONE query (nothing in this package needs to, but nothing stops it either) must bind args
//     TWICE, once per occurrence, in the textual order the two fragments appear.
//
//   - err: non-nil if filters contains a dimension or operator this package does not recognise.
//     See rowClauses' doc comment for why that is an error here rather than Postgres's silent
//     skip — ParseFilters already makes this unreachable from a real request.
func Compile(filters []database.DimensionFilter, siteTZ string) (where string, args []any, sessionScope string, err error) {
	return CompileMatch(filters, siteTZ, false)
}

// CompileMatch is Compile with the page's match mode (database.PageFilters.Any; design
// an internal note §5). matchAny false is Compile exactly. matchAny true joins
// the SAME per-filter clauses with OR:
//
//	where        = " AND ((<c1>) OR (<c2>) ...)"
//	sessionScope = "(<c1>) OR (<c2>) ..."
//
// so a row counts when it fits any filter, and a session qualifies when any of its rows fits any filter. Under OR
// those two forms agree ("some row fits A or B" is "some row fits A, or some row fits B"), which they do not under
// AND, where sessionScope needs every clause on the SAME row. The clauses keep their order, so args are the same
// values in the same order as Compile's.
func CompileMatch(filters []database.DimensionFilter, siteTZ string, matchAny bool) (where string, args []any, sessionScope string, err error) {
	clauses, args, err := rowClauses(filters)
	if err != nil {
		return "", nil, "", err
	}

	if len(clauses) == 0 {
		return "", nil, "1", nil
	}

	if matchAny {
		sessionScope = "(" + strings.Join(clauses, ") OR (") + ")"
		return " AND (" + sessionScope + ")", args, sessionScope, nil
	}
	where = " AND " + strings.Join(clauses, " AND ")
	sessionScope = "(" + strings.Join(clauses, ") AND (") + ")"
	return where, args, sessionScope, nil
}
