package database

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ─── Audience → Languages, grouped by primary language subtag (PULSE-173) ────
//
// Design: an internal note §5 (option C)
// and the picked mock, an internal note
//
// 🔑 GROUPING IS SERVER-SIDE, ON PURPOSE. Visitors are not additive across locales (the same
// person can appear under en-US in one session and en-GB in another) and bounce/duration cannot
// be averaged across rows without weighting by each row's own denominator — so a group's numbers
// are computed once, directly over the sessions beneath it, never by summing or averaging the
// already-aggregated LanguageStat rows GetLanguageStats returns for the flat view.

// LanguageGroupKeyExpr computes the GROUP a raw stored `language` value belongs to: the
// lowercased PRIMARY language subtag, after stripping any POSIX "@..." modifier. It is the SQL
// twin of LanguageGroupKey — TestLanguageGroupKeySQLMatchesGo proves the two agree over a real
// database rather than trusting them to be kept in sync by hand.
//
// NULL/empty, and a value with nothing left after stripping, both read 'Unknown' — the same
// fallback the flat per-locale queries give with COALESCE(language, 'Unknown').
const LanguageGroupKeyExpr = `CASE
			WHEN language IS NULL OR language = '' THEN 'Unknown'
			ELSE COALESCE(NULLIF(LOWER(SPLIT_PART(SPLIT_PART(language, '@', 1), '-', 1)), ''), 'Unknown')
		END`

// LanguageGroupKey is LanguageGroupKeyExpr's Go twin: same rule, same fallback, for use outside
// a query (tests, and any future non-SQL caller). raw is the RAW stored value — "" for NULL, not
// the already-COALESCEd 'Unknown' string.
func LanguageGroupKey(raw string) string {
	s := raw
	if i := strings.IndexByte(s, '@'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s = s[:i]
	}
	s = strings.ToLower(s)
	if s == "" {
		return "Unknown"
	}
	return s
}

// LanguageMemberRegion returns the region subtag of a raw stored language value, UPPERCASED, or
// "" when it has none. BCP47's grammar (RFC 5646 §2.2.4) allows an optional 4-letter script
// subtag between the primary language and the region, so "zh-Hans-CN" resolves to "CN" and a
// bare variant with no region ("en-GB-oxendict" reversed to just "en-oxendict") resolves to "".
// A POSIX "@..." modifier is stripped first, exactly as the group key strips it.
func LanguageMemberRegion(raw string) string {
	s := raw
	if i := strings.IndexByte(s, '@'); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, "-")
	if len(parts) < 2 {
		return ""
	}
	for _, p := range parts[1:] {
		switch {
		case isRegionSubtag(p):
			return strings.ToUpper(p)
		case isScriptSubtag(p):
			continue
		default:
			// A variant, extension or private-use subtag in this position means the
			// tag carries no region: BCP47 places region immediately after the
			// language (and its optional script), never later.
			return ""
		}
	}
	return ""
}

// isRegionSubtag reports whether p is a BCP47 region subtag: two ASCII letters (ISO 3166-1,
// e.g. "US") or three ASCII digits (UN M49, e.g. "419" for Latin America).
func isRegionSubtag(p string) bool {
	switch len(p) {
	case 2:
		return isAlphaASCII(p)
	case 3:
		return isDigitASCII(p)
	default:
		return false
	}
}

// isScriptSubtag reports whether p is a BCP47 script subtag: four ASCII letters (ISO 15924,
// e.g. "Hans").
func isScriptSubtag(p string) bool {
	return len(p) == 4 && isAlphaASCII(p)
}

func isAlphaASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

func isDigitASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// LanguageGroupStat is one row of the Audience → Languages card's GROUPED view (PULSE-173,
// option C): every stored locale sharing a primary language subtag, rolled into one row.
type LanguageGroupStat struct {
	// Language is the group KEY — the lowercased primary language subtag ("en"), or "Unknown"
	// (LanguageGroupKey / LanguageGroupKeyExpr). It is a key, not a display name: the frontend
	// renders one with Intl.DisplayNames, the same way it renders LanguageStat.Language today.
	Language  string `json:"language"`
	Pageviews int    `json:"pageviews"`
	// Visitors is DISTINCT SESSIONS across every locale in the group, deduplicated ONCE at
	// group level directly from the underlying visits — a visitor seen under both en-US and
	// en-GB in the range counts once here, which summing LanguageStat rows could never give
	// (the whole reason this is a fresh query and not a post-hoc combination of the flat one).
	Visitors int `json:"visitors"`
	// BounceRate and AvgDuration are computed by the EXACT same definitions GetLanguageStats
	// uses (dimension_rates.go: one definition per metric, F16), just over the group's coarser
	// key instead of the raw locale — see TestLanguageGroupStatsMatchesDirectGroupQuery, which
	// proves the two cannot drift apart because both compose the same CTEs.
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Members is every distinct raw stored tag behind this group, ordered by visitors desc —
	// tags only, no counts, so the list on its own cannot be used to size any one locale.
	// (Until 21-10-2026 the share floor omitted it on public reads; D8 removed the floor.)
	Members []string `json:"members,omitempty"`
	// LocaleCount is len(Members), carried alongside it so a client does not have to count the
	// array.
	LocaleCount int `json:"locale_count,omitempty"`
	// FlagRegion is the region subtag (uppercased) of the group's MOST-VISITED member that has
	// one — nil when no member does. "No region in this group" is itself the answer the
	// frontend's globe fallback needs, on every surface.
	FlagRegion *string `json:"flag_region"`
	// FlagRegionVisitors is the distinct-visitor count of the SPECIFIC member FlagRegion was
	// read from — never serialised. Only the share floor read it (to decide whether naming the
	// region disclosed a locale under five visitors); D8 removed that floor on 21-10-2026, so
	// nothing reads it now and it waits for the floor-plumbing cleanup.
	FlagRegionVisitors int `json:"-"`
}

// languageGroupMember is GetLanguageGroupStats' scratch shape for one raw tag inside a group,
// before it is reduced to the wire's bare Members list.
type languageGroupMember struct {
	tag       string
	pageviews int
	visitors  int
}

// languageGroupStatsQuery builds the query GetLanguageGroupStats runs, separated out so a test
// can EXPLAIN it (and, next to it, the single-level oracle query dimensionRatesQuery builds for
// the same LanguageGroupKeyExpr dimension) without a live *Client already holding this method's
// own connection pool. Returns the query text and the FILTER args only — the caller prepends
// siteID, startDate, endDate ($1-$3), matching every other dimension query's argument order.
//
// 🔴 NOT GROUPING SETS any more (PULSE-173 review, B3). The single `slice` CTE used to group by
// (language_group, language, session_id, visit_no) and feed BOTH grouping levels off one join to
// `visits`. That double-counts at the GROUP level: a visit whose pageviews carry two different
// raw tags in the SAME group (en-US then en, say) produced two `slice` rows for that one visit,
// and both joined the SAME `visits` row under the (language_group)-only grouping set — so the
// group's bounce_rate and avg_duration counted that one visit twice (inflating COUNT(*) and
// double-weighting its duration in the AVG), while its own visitor count stayed correct only
// because COUNT(DISTINCT vkey) happens to dedupe.
//
// The fix keeps the group-level and member-level slices SEPARATE, each grouped at the ONE
// granularity it reports at, so a visit can never join `visits` more than once per level:
// slice_group is one row per (group, visit) — every member tag's pageviews folded together
// BEFORE the join — and slice_member is one row per (group, tag, visit), exactly as `slice` was.
// Still ONE SCAN of events: ordered_events/visit_marks/visits are computed once (Postgres
// materialises a CTE referenced more than once by default since PG12) and both aggregations read
// from visit_marks, joined with UNION ALL rather than fanned out with a second query —
// TestLanguageGroupStatsQueryPlan's EXPLAIN is what proves that, not this comment.
func languageGroupStatsQuery(filters []DimensionFilter) (string, []interface{}) {
	filterClause, filterArgs := BuildFilterClause(filters, 4)
	query := fmt.Sprintf(`
		WITH ordered_events AS (
			SELECT id, session_id, visitor_id, timestamp, duration, visible_duration, engaged_duration,
				language, %s AS language_group,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%s
		),
		%s,
		%s,
		slice_group AS (
			-- One row per (group, visit): every member tag's pageviews in this group are
			-- folded together HERE, before the join to visits, so a visit straddling two
			-- raw tags of the same group contributes exactly one row to the group-level
			-- aggregate below.
			SELECT language_group, session_id, visit_no,
				COALESCE(MIN(visitor_id), session_id) as vkey, COUNT(*) as slice_pageviews
			FROM visit_marks
			GROUP BY language_group, session_id, visit_no
		),
		slice_member AS (
			-- One row per (group, raw tag, visit) — a member's own numbers are unaffected
			-- by a sibling tag in the same visit, because each tag keeps its own row here.
			SELECT language_group, language, session_id, visit_no,
				COALESCE(MIN(visitor_id), session_id) as vkey, COUNT(*) as slice_pageviews
			FROM visit_marks
			GROUP BY language_group, language, session_id, visit_no
		)
		SELECT sg.language_group, NULL::text AS language,
			SUM(sg.slice_pageviews)::bigint as pageviews,
			COUNT(DISTINCT sg.vkey) as visitors,
			(COUNT(*) FILTER (WHERE s.event_count = 1))::float / NULLIF(COUNT(*), 0) * 100 as bounce_rate,
			AVG(s.duration) FILTER (WHERE s.has_duration_signal) as avg_duration,
			1 as is_group_row
		FROM slice_group sg
		JOIN visits s USING (session_id, visit_no)
		GROUP BY sg.language_group

		UNION ALL

		SELECT sm.language_group, sm.language,
			SUM(sm.slice_pageviews)::bigint as pageviews,
			COUNT(DISTINCT sm.vkey) as visitors,
			(COUNT(*) FILTER (WHERE s.event_count = 1))::float / NULLIF(COUNT(*), 0) * 100 as bounce_rate,
			AVG(s.duration) FILTER (WHERE s.has_duration_signal) as avg_duration,
			0 as is_group_row
		FROM slice_member sm
		JOIN visits s USING (session_id, visit_no)
		GROUP BY sm.language_group, sm.language`,
		LanguageGroupKeyExpr, filterClause, VisitMarksCTE, VisitPropsCTE)
	return query, filterArgs
}

// GetLanguageGroupStats gets the primary-language-subtag GROUPING of language statistics
// (PULSE-173): pageviews, visitors, bounce_rate and avg_duration computed once per group
// directly over the events beneath it, plus each group's member locales and flag region.
//
// ONE SCAN, not two. A single query walks events into the shared ordered_events / visit_marks /
// visits CTEs (dimension_rates.go — the exact definitions GetLanguageStats composes, so the flat
// and grouped views cannot disagree about what a visit, its bounce or its duration means) and
// aggregates the result at TWO grouping levels — one row per group, one row per (group, raw tag)
// — unioned together, rather than running the group-level query and a second per-locale query
// back to back. visit_marks is read once for both (Postgres materialises a CTE referenced more
// than once by default since PG12; TestLanguageGroupStatsQueryPlan's EXPLAIN is the proof, not
// this comment). The dashboard is already the bottleneck at scale (PULSE-162), so a card that
// doubled its own query count would make that worse.
//
// NOT imported-history-aware yet, and it says so instead of hiding it. The flat "languages" card
// merges imported rows (GetLanguageStats via importedSingleDimension); this query reads native
// events only. Serving native-only groups for a range the import also covers would drop that
// history from the card while imported_cards["language"] still says it is included. So when the
// range holds imported language rows (importedSpan returns a span, the same test the flat card
// merges on), this returns a nil slice: "grouping is not available for this range". The
// dashboard then serves no language_groups and the frontend shows the per-locale card, which
// does merge the import. Every other range returns a non-nil slice, empty when there is nothing
// to group, so nil and empty never mean the same thing. (GA4 imports languageCode and Matomo
// getLanguageCode, both language tags, so a later change can group imported values by the same
// key; that needs this query rebuilt on the import seam's machinery.)
func (c *Client) GetLanguageGroupStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*LanguageGroupStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "language")
	if err != nil {
		return nil, fmt.Errorf("get language group stats: %w", err)
	}
	if span != nil {
		return nil, nil // imported language history in range; see the doc comment
	}

	groups := map[string]*LanguageGroupStat{}
	members := map[string][]languageGroupMember{}
	var order []string

	query, args := languageGroupStatsQuery(filters)
	args = append([]interface{}{siteID, startDate, endDate}, args...)
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get language group stats: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var groupKey string
		var lang sql.NullString
		var pageviews int
		var visitors int
		var bounce, dur sql.NullFloat64
		var isGroupRow int
		if err := rows.Scan(&groupKey, &lang, &pageviews, &visitors, &bounce, &dur, &isGroupRow); err != nil {
			return nil, fmt.Errorf("get language group stats: %w", err)
		}
		if isGroupRow == 1 {
			g, ok := groups[groupKey]
			if !ok {
				g = &LanguageGroupStat{Language: groupKey}
				groups[groupKey] = g
				order = append(order, groupKey)
			}
			g.Pageviews = pageviews
			g.Visitors = visitors
			g.BounceRate = nullFloatPtr(bounce)
			g.AvgDuration = nullFloatPtr(dur)
			continue
		}
		// lang can be SQL NULL here and still be a REAL member row: a pageview whose stored
		// `language` column is itself NULL falls in the "Unknown" group (LanguageGroupKeyExpr's
		// own fallback) and its member-level row carries that NULL straight through — it is not
		// a row to discard, it is the Unknown group's only member. Label it exactly the way the
		// flat GetLanguageStats does (`COALESCE(language, 'Unknown')`, stats.go) so the grouped
		// and flat views cannot disagree about what a NULL language is called; any other value,
		// including an empty string, is carried verbatim.
		tag := "Unknown"
		if lang.Valid {
			tag = lang.String
		}
		members[groupKey] = append(members[groupKey], languageGroupMember{tag: tag, pageviews: pageviews, visitors: visitors})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get language group stats: %w", err)
	}

	return assembleLanguageGroups(groups, members, order, limit), nil
}

// assembleLanguageGroups is the Go-side assembly GetLanguageGroupStats' two SQL branches (live
// and rollup) both feed into — and, since PULSE-224, the SAME assembly the Today single-pass
// statement's language_group/language_all rows feed into too (spec §3.4 row 10: "Move the Go
// assembly out of GetLanguageGroupStats into one helper that both paths call"). It is pure:
// members, FlagRegion, both orderings and the limit are all decided here, so the final shape is
// identical regardless of which SQL produced groups/members/order.
//
// groups is keyed by group (LanguageGroupKey); members holds that group's raw per-tag rows
// (tag/pageviews/visitors), in no particular order; order is the group keys in INSERTION order
// (the sort below re-orders them — insertion order only has to be stable, not meaningful).
// Returns an empty, non-nil slice when there is nothing to group (never nil — see the struct's
// own doc comment on why "available and empty" must differ from "unavailable").
func assembleLanguageGroups(groups map[string]*LanguageGroupStat, members map[string][]languageGroupMember, order []string, limit int) []*LanguageGroupStat {
	for key, g := range groups {
		ms := members[key]
		sort.Slice(ms, func(i, j int) bool {
			if ms[i].visitors != ms[j].visitors {
				return ms[i].visitors > ms[j].visitors
			}
			if ms[i].pageviews != ms[j].pageviews {
				return ms[i].pageviews > ms[j].pageviews
			}
			return ms[i].tag < ms[j].tag
		})
		tags := make([]string, len(ms))
		for i, m := range ms {
			tags[i] = m.tag
		}
		g.Members = tags
		g.LocaleCount = len(tags)
		for _, m := range ms {
			if region := LanguageMemberRegion(m.tag); region != "" {
				r := region
				g.FlagRegion = &r
				g.FlagRegionVisitors = m.visitors
				break
			}
		}
	}

	sort.Slice(order, func(i, j int) bool {
		a, b := groups[order[i]], groups[order[j]]
		if a.Visitors != b.Visitors {
			return a.Visitors > b.Visitors
		}
		if a.Pageviews != b.Pageviews {
			return a.Pageviews > b.Pageviews
		}
		return a.Language < b.Language
	})

	if limit > 0 && len(order) > limit {
		order = order[:limit]
	}
	if len(order) == 0 {
		return []*LanguageGroupStat{} // available and empty, never nil (see the doc comment)
	}
	out := make([]*LanguageGroupStat, 0, len(order))
	for _, key := range order {
		out = append(out, groups[key])
	}
	return out
}

// languageTagGroupKey maps a 'language' value already COALESCEd to 'Unknown' (the single-pass
// build's per-language rows) to its group: 'Unknown' stays 'Unknown', every tag goes through
// LanguageGroupKey.
func languageTagGroupKey(tag string) string {
	if tag == "Unknown" {
		return "Unknown"
	}
	return LanguageGroupKey(tag)
}
