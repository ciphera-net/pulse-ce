package database

// AssembleLanguageGroups/LanguageGroupHeadlineRow/LanguageGroupMemberRow (PULSE-260) re-export
// assembleLanguageGroups (language_groups.go) for internal/analytics/chdash's daystate read path
// — the SAME grouping/ordering/limit logic the live single-pass engine already uses to turn a
// per-group headline plus per-locale member rows into the wire's []*LanguageGroupStat (Members,
// LocaleCount, FlagRegion included), so daystate's own LanguageGroups card cannot drift from it
// by carrying a second, hand-written copy. Pure, additive re-export — same convention as
// daystate_dims_export.go: no new grouping logic, no change to any existing symbol.
//
// Why a read path needs this at all: ds_dim stores TWO relevant rows per day for this card —
// dim='language_group' (the real, server-side-deduplicated group headline: a visitor seen under
// both en-US and en-GB counts once, never twice) and dim='language' (the per-locale rows, reused
// here exactly as today_single_pass.go's own "language_all" row tag reuses the SAME underlying
// per-locale data for the SAME purpose: Members/FlagRegion, never the headline numbers). A caller
// merges both dims across the requested days (daystate.MergeDimSQL("language_group", false) and
// daystate.MergeDimSQL("language", false)) and hands the scanned rows here.

// LanguageGroupHeadlineRow is one merged dim='language_group' row.
type LanguageGroupHeadlineRow struct {
	Key                     string
	Pageviews, Visitors     int
	BounceRate, AvgDuration *float64
}

// LanguageGroupMemberRow is one merged dim='language' row, reused to assemble each group's
// Members/FlagRegion exactly as today_single_pass.go's own case "language_all" does, since a
// per-day-merged "language" row carries the identical (tag, pageviews, visitors) shape that row
// tag's per-locale rows do.
type LanguageGroupMemberRow struct {
	Tag                 string
	Pageviews, Visitors int
}

// AssembleLanguageGroups builds the Audience -> Languages card's grouped view from headline (one
// row per group, server-side deduplicated) and members (one row per raw locale, reused for
// Members/FlagRegion only — never for a group's own numbers) exactly as scanTodaySinglePass's own
// "language_group"/"language_all" handling does, then calls the SAME assembleLanguageGroups this
// package's Postgres and ClickHouse single-pass paths both already use. limit is in.Limit, the
// language_group card's own cap (todaySinglePassDims' "language_group" entry carries no
// limitParam of its own — assembleLanguageGroups applies this limit itself, exactly as the single
// pass's own call site does).
func AssembleLanguageGroups(headline []LanguageGroupHeadlineRow, members []LanguageGroupMemberRow, limit int) []*LanguageGroupStat {
	groups := make(map[string]*LanguageGroupStat, len(headline))
	order := make([]string, 0, len(headline))
	for _, h := range headline {
		groups[h.Key] = &LanguageGroupStat{
			Language: h.Key, Pageviews: h.Pageviews, Visitors: h.Visitors,
			BounceRate: h.BounceRate, AvgDuration: h.AvgDuration,
		}
		order = append(order, h.Key)
	}
	byGroup := make(map[string][]languageGroupMember, len(headline))
	for _, m := range members {
		key := LanguageGroupKey(m.Tag)
		if _, ok := groups[key]; !ok {
			// A member tag whose group has no headline row — should not happen when both merges
			// run over the identical day list, but never silently drop a locale's data rather
			// than risk it (the same "no silent failures" discipline every other read-path
			// branch in this codebase follows): give it an empty headline rather than discard it.
			groups[key] = &LanguageGroupStat{Language: key}
			order = append(order, key)
		}
		byGroup[key] = append(byGroup[key], languageGroupMember{tag: m.Tag, pageviews: m.Pageviews, visitors: m.Visitors})
	}
	return assembleLanguageGroups(groups, byGroup, order, limit)
}
