package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// The rebuilt Search page's reads (an internal note, "The server design"): one
// shape of question for every block, the kind of result, the dates and up to four filters, answered from the finer
// tables (migration 294) so the page shows one count:
//
//   - with a keyword or a page filter, everything reads gsc_rows (the named keywords), so the figures at the top are the
//     sum of what the lists show;
//   - without one, the figures, the countries and the devices read gsc_totals (exact, nothing anonymized left out), and
//     the keyword and page lists read gsc_rows, which hold less by Google's anonymized keywords, as today's page.
//
// Every read also answers the period before: the same number of days, ending the day before the first.

// SearchKinds are the filter kinds the Search reads take: a keyword, a page (its path and query string), a country
// (Google's ISO 3166-1 alpha-3, lowercase) and a device (DESKTOP, MOBILE, TABLET; any case).
var SearchKinds = map[string]string{"keyword": "query", "page": "path", "country": "country", "device": "device"}

// SearchQuery is one read of the Search page.
type SearchQuery struct {
	SiteID  string
	Type    string // web, image, video, news, discover
	Start   time.Time
	End     time.Time // inclusive
	Filters []DimensionFilter
}

// Before is the period before: as many days, ending the day before Start.
func (q SearchQuery) Before() (time.Time, time.Time) {
	days := int(q.End.Sub(q.Start).Hours()/24) + 1
	return q.Start.AddDate(0, 0, -days), q.Start.AddDate(0, 0, -1)
}

// NeedsRows says whether a keyword or a page filter is on: then every figure comes from gsc_rows.
func (q SearchQuery) NeedsRows() bool {
	for _, f := range q.Filters {
		if f.Dimension == "keyword" || f.Dimension == "page" {
			return true
		}
	}
	return false
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// where is the shared WHERE of a read over [from, to]: the site, the kind, the days and each filter (AND), its
// arguments appended to args. totals: the read is over gsc_totals, which takes only the country and the device.
func (q SearchQuery) where(args *[]any, from, to time.Time, totals bool) (string, error) {
	add := func(v any) string { *args = append(*args, v); return fmt.Sprintf("$%d", len(*args)) }
	parts := []string{
		"site_id = " + add(q.SiteID),
		"search_type = " + add(q.Type),
		"date >= " + add(from.Format("2006-01-02")) + "::date",
		"date <= " + add(to.Format("2006-01-02")) + "::date",
	}
	for _, f := range q.Filters {
		col, ok := SearchKinds[f.Dimension]
		if !ok {
			return "", fmt.Errorf("search read: unknown filter kind %q", f.Dimension)
		}
		if totals && (f.Dimension == "keyword" || f.Dimension == "page") {
			return "", fmt.Errorf("search read: a %s filter cannot read the totals", f.Dimension)
		}
		values := make([]string, len(f.Values))
		for i, v := range f.Values {
			switch f.Dimension {
			case "country":
				v = strings.ToLower(v)
			case "device":
				v = strings.ToUpper(v)
			}
			values[i] = v
		}
		var cond string
		switch f.Operator {
		case "is", "is_not":
			cond = col + " = ANY(" + add(pq.Array(values)) + "::text[])"
		case "contains", "not_contains":
			if f.Dimension != "keyword" && f.Dimension != "page" {
				return "", fmt.Errorf("search read: %q takes no %s", f.Dimension, f.Operator)
			}
			patterns := make([]string, len(values))
			for i, v := range values {
				patterns[i] = "%" + likeEscaper.Replace(v) + "%"
			}
			cond = col + " ILIKE ANY(" + add(pq.Array(patterns)) + "::text[])"
		default:
			return "", fmt.Errorf("search read: unknown operator %q", f.Operator)
		}
		if f.Operator == "is_not" || f.Operator == "not_contains" {
			cond = "NOT (" + cond + ")"
		}
		parts = append(parts, cond)
	}
	return strings.Join(parts, " AND "), nil
}

// SearchFigures are a period's figures. Position is weighted by impressions; nil where nothing was shown or the kind
// has none (Discover).
type SearchFigures struct {
	Clicks      int64    `json:"clicks"`
	Impressions int64    `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    *float64 `json:"position"`
}

func figures(clicks, impressions int64, posWeighted sql.NullFloat64, kind string) SearchFigures {
	f := SearchFigures{Clicks: clicks, Impressions: impressions}
	if impressions > 0 {
		f.CTR = float64(clicks) / float64(impressions)
		if posWeighted.Valid && kind != "discover" {
			p := posWeighted.Float64 / float64(impressions)
			f.Position = &p
		}
	}
	return f
}

// table is the read's source for its figures: gsc_rows under a keyword or page filter, else gsc_totals.
func (q SearchQuery) table() string {
	if q.NeedsRows() {
		return "gsc_rows"
	}
	return "gsc_totals"
}

// SearchThrough is the last day the site's finer tables hold for the kind (nil: none yet), and the oldest day from
// which they are complete (gsc_connections.gsc_fine_filled_from).
func (c *Client) SearchThrough(ctx context.Context, siteID, kind string) (through, filledFrom *time.Time, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	err = c.getDB().QueryRowContext(ctx, `
		SELECT (SELECT max(date) FROM gsc_totals WHERE site_id = $1 AND search_type = $2),
		       (SELECT gsc_fine_filled_from FROM gsc_connections WHERE site_id = $1)`, siteID, kind,
	).Scan(&through, &filledFrom)
	if err != nil {
		return nil, nil, fmt.Errorf("search through: %w", err)
	}
	return through, filledFrom, nil
}

// SearchOverview is the period's figures and the period before's.
func (c *Client) SearchOverview(ctx context.Context, q SearchQuery) (now, before SearchFigures, err error) {
	bStart, _ := q.Before()
	args := []any{}
	where, err := q.where(&args, bStart, q.End, !q.NeedsRows())
	if err != nil {
		return now, before, err
	}
	start := len(args) + 1
	args = append(args, q.Start.Format("2006-01-02"))
	stmt := fmt.Sprintf(`
		SELECT COALESCE(sum(clicks) FILTER (WHERE date >= $%[1]d::date), 0),
		       COALESCE(sum(impressions) FILTER (WHERE date >= $%[1]d::date), 0),
		       sum(position * impressions) FILTER (WHERE date >= $%[1]d::date),
		       COALESCE(sum(clicks) FILTER (WHERE date < $%[1]d::date), 0),
		       COALESCE(sum(impressions) FILTER (WHERE date < $%[1]d::date), 0),
		       sum(position * impressions) FILTER (WHERE date < $%[1]d::date)
		  FROM %[2]s WHERE %[3]s`, start, q.table(), where)
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var nc, ni, bc, bi int64
	var np, bp sql.NullFloat64
	if err := c.getDB().QueryRowContext(ctx, stmt, args...).Scan(&nc, &ni, &np, &bc, &bi, &bp); err != nil {
		return now, before, fmt.Errorf("search overview: %w", err)
	}
	return figures(nc, ni, np, q.Type), figures(bc, bi, bp, q.Type), nil
}

// SearchDay is one day's figures.
type SearchDay struct {
	Date string `json:"date"`
	SearchFigures
}

// SearchDaily is the period's days and the period before's, each day that has a row (the page zero-fills the rest).
func (c *Client) SearchDaily(ctx context.Context, q SearchQuery) (days, before []SearchDay, err error) {
	bStart, _ := q.Before()
	args := []any{}
	where, err := q.where(&args, bStart, q.End, !q.NeedsRows())
	if err != nil {
		return nil, nil, err
	}
	stmt := fmt.Sprintf(`
		SELECT date, sum(clicks), sum(impressions), sum(position * impressions)
		  FROM %s WHERE %s GROUP BY date ORDER BY date`, q.table(), where)
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("search daily: %w", err)
	}
	defer rows.Close()
	days, before = []SearchDay{}, []SearchDay{}
	for rows.Next() {
		var d time.Time
		var cl, im int64
		var pw sql.NullFloat64
		if err := rows.Scan(&d, &cl, &im, &pw); err != nil {
			return nil, nil, fmt.Errorf("search daily: scan: %w", err)
		}
		day := SearchDay{Date: d.Format("2006-01-02"), SearchFigures: figures(cl, im, pw, q.Type)}
		if d.Before(q.Start) {
			before = append(before, day)
		} else {
			days = append(days, day)
		}
	}
	return days, before, rows.Err()
}

// SearchRow is a list's row: a keyword, a page, a country or a device, with its figures and the period before's (nil
// when it had no row then).
type SearchRow struct {
	Key    string         `json:"key"`
	Page   string         `json:"page,omitempty"`
	Brand  bool           `json:"brand,omitempty"`
	Now    SearchFigures  `json:"now"`
	Before *SearchFigures `json:"before"`
}

// Keyword tabs.
const (
	KeywordsTop     = "top"
	KeywordsName    = "name"
	KeywordsRising  = "rising"
	KeywordsFalling = "falling"
	KeywordsNew     = "new"
	KeywordsLost    = "lost"
)

// ValidKeywordTab says whether tab is one of the keyword list's tabs.
func ValidKeywordTab(tab string) bool {
	switch tab {
	case KeywordsTop, KeywordsName, KeywordsRising, KeywordsFalling, KeywordsNew, KeywordsLost:
		return true
	}
	return false
}

// SearchKeywords is a keyword tab's rows (at most limit) and how many it holds in all. Each keyword carries the page
// it brought the most clicks to (Page) and whether it holds one of brandTerms (Brand). The tabs: top (by clicks), name
// (the keywords holding a brand term), rising and falling (shown in both periods, by the change in clicks), new
// (shown now, not before), lost (shown before, not now: its Now is zero and its figures are in Before). The tabs split
// the keywords cleanly: one shown in only one of the periods is New or Lost, never Rising or Falling.
func (c *Client) SearchKeywords(ctx context.Context, q SearchQuery, tab string, brandTerms []string, limit int) ([]SearchRow, int, error) {
	if !ValidKeywordTab(tab) {
		return nil, 0, fmt.Errorf("search keywords: unknown tab %q", tab)
	}
	bStart, _ := q.Before()
	args := []any{}
	where, err := q.where(&args, bStart, q.End, false)
	if err != nil {
		return nil, 0, err
	}
	args = append(args, q.Start.Format("2006-01-02"))
	s := len(args)
	args = append(args, pq.Array(brandPatterns(brandTerms)))
	b := len(args)
	args = append(args, limit)
	l := len(args)

	var cond, order string
	switch tab {
	case KeywordsTop:
		cond, order = "shown > 0", "clicks DESC, shown DESC, query"
	case KeywordsName:
		cond, order = "shown > 0 AND brand", "clicks DESC, shown DESC, query"
	case KeywordsRising:
		cond, order = "shown > 0 AND prev_shown > 0 AND clicks > prev_clicks", "clicks - prev_clicks DESC, clicks DESC, query"
	case KeywordsFalling:
		cond, order = "shown > 0 AND prev_shown > 0 AND prev_clicks > clicks", "clicks - prev_clicks ASC, prev_clicks DESC, query"
	case KeywordsNew:
		cond, order = "shown > 0 AND prev_shown = 0", "clicks DESC, shown DESC, query"
	case KeywordsLost:
		cond, order = "shown = 0 AND prev_shown > 0", "prev_clicks DESC, prev_shown DESC, query"
	}
	stmt := fmt.Sprintf(`
		WITH qp AS (
			SELECT query, path,
			       COALESCE(sum(clicks) FILTER (WHERE date >= $%[1]d::date), 0) AS c,
			       COALESCE(sum(impressions) FILTER (WHERE date >= $%[1]d::date), 0) AS i,
			       COALESCE(sum(position * impressions) FILTER (WHERE date >= $%[1]d::date), 0) AS pw,
			       COALESCE(sum(clicks) FILTER (WHERE date < $%[1]d::date), 0) AS bc,
			       COALESCE(sum(impressions) FILTER (WHERE date < $%[1]d::date), 0) AS bi,
			       COALESCE(sum(position * impressions) FILTER (WHERE date < $%[1]d::date), 0) AS bpw
			  FROM gsc_rows WHERE %[2]s AND query <> ''
			 GROUP BY query, path
		), k AS (
			SELECT query, sum(c) AS clicks, sum(i) AS shown, sum(pw) AS pw,
			       sum(bc) AS prev_clicks, sum(bi) AS prev_shown, sum(bpw) AS bpw,
			       (array_agg(path ORDER BY c DESC, i DESC, path))[1] AS page,
			       query ILIKE ANY($%[3]d::text[]) AS brand
			  FROM qp GROUP BY query
		)
		SELECT query, page, brand, clicks, shown, pw, prev_clicks, prev_shown, bpw, count(*) OVER ()
		  FROM k WHERE %[4]s
		 ORDER BY %[5]s
		 LIMIT $%[6]d`, s, where, b, cond, order, l)
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("search keywords: %w", err)
	}
	defer rows.Close()
	out := []SearchRow{}
	total := 0
	for rows.Next() {
		var r SearchRow
		var cl, im, bc, bi int64
		var pw, bpw sql.NullFloat64
		if err := rows.Scan(&r.Key, &r.Page, &r.Brand, &cl, &im, &pw, &bc, &bi, &bpw, &total); err != nil {
			return nil, 0, fmt.Errorf("search keywords: scan: %w", err)
		}
		r.Now = figures(cl, im, pw, q.Type)
		if bi > 0 || bc > 0 {
			b := figures(bc, bi, bpw, q.Type)
			r.Before = &b
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// SearchGroups is a list grouped by a page, a country or a device, by clicks, with the period before's figures. by is
// "page", "country" or "device". Pages always read gsc_rows; countries and devices read gsc_totals unless a keyword or
// page filter is on.
func (c *Client) SearchGroups(ctx context.Context, q SearchQuery, by string, limit int) ([]SearchRow, int, error) {
	col, ok := map[string]string{"page": "path", "country": "country", "device": "device"}[by]
	if !ok {
		return nil, 0, fmt.Errorf("search groups: unknown grouping %q", by)
	}
	table := "gsc_rows"
	if by != "page" && !q.NeedsRows() {
		table = "gsc_totals"
	}
	bStart, _ := q.Before()
	args := []any{}
	where, err := q.where(&args, bStart, q.End, table == "gsc_totals")
	if err != nil {
		return nil, 0, err
	}
	if by == "device" {
		// Google does not split Discover by device: its rows carry none (''), and a device list has no row for it.
		where += " AND device <> ''"
	}
	args = append(args, q.Start.Format("2006-01-02"))
	s := len(args)
	args = append(args, limit)
	l := len(args)
	stmt := fmt.Sprintf(`
		WITH g AS (
			SELECT %[1]s AS key,
			       COALESCE(sum(clicks) FILTER (WHERE date >= $%[2]d::date), 0) AS c,
			       COALESCE(sum(impressions) FILTER (WHERE date >= $%[2]d::date), 0) AS i,
			       sum(position * impressions) FILTER (WHERE date >= $%[2]d::date) AS pw,
			       COALESCE(sum(clicks) FILTER (WHERE date < $%[2]d::date), 0) AS bc,
			       COALESCE(sum(impressions) FILTER (WHERE date < $%[2]d::date), 0) AS bi,
			       sum(position * impressions) FILTER (WHERE date < $%[2]d::date) AS bpw
			  FROM %[3]s WHERE %[4]s
			 GROUP BY %[1]s
		)
		SELECT key, c, i, pw, bc, bi, bpw, count(*) OVER ()
		  FROM g WHERE i > 0
		 ORDER BY c DESC, i DESC, key
		 LIMIT $%[5]d`, col, s, table, where, l)
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("search groups (%s): %w", by, err)
	}
	defer rows.Close()
	out := []SearchRow{}
	total := 0
	for rows.Next() {
		var r SearchRow
		var cl, im, bc, bi int64
		var pw, bpw sql.NullFloat64
		if err := rows.Scan(&r.Key, &cl, &im, &pw, &bc, &bi, &bpw, &total); err != nil {
			return nil, 0, fmt.Errorf("search groups (%s): scan: %w", by, err)
		}
		r.Now = figures(cl, im, pw, q.Type)
		if bi > 0 || bc > 0 {
			b := figures(bc, bi, bpw, q.Type)
			r.Before = &b
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// SearchPair is one keyword on one page: the clicks the page took from that keyword, the times Google showed the page
// for it, and the page's position for it, in the period.
type SearchPair struct {
	Path        string   `json:"path"`
	Query       string   `json:"query"`
	Clicks      int64    `json:"clicks"`
	Impressions int64    `json:"impressions"`
	Position    *float64 `json:"position"`
	Brand       bool     `json:"brand,omitempty"`
}

// SearchKeywordPairs is the data of Keywords by page.
type SearchKeywordPairs struct {
	// Pairs are the keyword-and-page pairs that brought a click, the most clicks first (at most the read's limit).
	Pairs []SearchPair `json:"pairs"`
	// PairsTotal and Clicks count every pair that brought a click, the ones past the limit included, so the page
	// can say what the drawing leaves out.
	PairsTotal int   `json:"pairs_total"`
	Clicks     int64 `json:"clicks"`
	// Keywords and Pages count the different keywords and pages among every pair, the ones past the limit included.
	Keywords int `json:"keywords"`
	Pages    int `json:"pages"`
	// BrandClicks are the clicks of the keywords holding the site's name, counted whether or not they are drawn.
	BrandClicks int64 `json:"brand_clicks"`
	// Unclicked is how many keywords Google showed without a click (none on any page), under the same rule for
	// the site's name as the pairs.
	Unclicked int `json:"unclicked"`
	// Shown counts the impressions of every pair Google showed (impressions above zero, a click or not), under the
	// same rule for the site's name; ShownPairs, ShownKeywords and ShownPages count those pairs and the different
	// keywords and pages among them, the ones past the limit included.
	Shown         int64 `json:"shown"`
	ShownPairs    int   `json:"shown_pairs"`
	ShownKeywords int   `json:"shown_keywords"`
	ShownPages    int   `json:"shown_pages"`
}

// The measures of Keywords by page: which pairs are drawn, and in what order. Clicks draws the pairs that brought a
// click, the most clicks first; impressions draws every pair Google showed, the most impressions first. The counts
// are the same under both.
const (
	PairsByClicks      = "clicks"
	PairsByImpressions = "impressions"
)

// pairsDrawn is each measure's set of pairs and its order (fixed text: never built from a request).
var pairsDrawn = map[string]struct{ set, order string }{
	PairsByClicks:      {"clicked", "c DESC, i DESC, path, query"},
	PairsByImpressions: {"shown", "i DESC, c DESC, path, query"},
}

// ValidPairsMeasure says whether m is a measure of Keywords by page.
func ValidPairsMeasure(m string) bool {
	_, ok := pairsDrawn[m]
	return ok
}

// SearchKeywordsByPage is the drawing's data: every keyword on every page in the period, as pairs (at most limit),
// under the measure: the pairs that brought a click, the most clicks first (PairsByClicks), or every pair Google
// showed, the most impressions first (PairsByImpressions). A keyword that brought clicks to two pages is two pairs, so
// a page's clicks here are its clicks in the pages list under the same filters, and the pairs add up to the keywords'
// clicks. withoutBrand leaves out the keywords holding one of brandTerms; their clicks are answered apart
// (BrandClicks).
func (c *Client) SearchKeywordsByPage(ctx context.Context, q SearchQuery, brandTerms []string, withoutBrand bool, measure string, limit int) (SearchKeywordPairs, error) {
	out := SearchKeywordPairs{Pairs: []SearchPair{}}
	drawn, ok := pairsDrawn[measure]
	if !ok {
		return out, fmt.Errorf("search keywords by page: unknown measure %q", measure)
	}
	args := []any{}
	where, err := q.where(&args, q.Start, q.End, false)
	if err != nil {
		return out, err
	}
	args = append(args, pq.Array(brandPatterns(brandTerms)))
	b := len(args)
	args = append(args, withoutBrand, limit)
	wb, l := len(args)-1, len(args)
	stmt := fmt.Sprintf(`
		WITH pk AS (
			SELECT path, query, sum(clicks) AS c, sum(impressions) AS i, sum(position * impressions) AS pw,
			       query ILIKE ANY($%[2]d::text[]) AS brand
			  FROM gsc_rows WHERE %[1]s AND query <> ''
			 GROUP BY path, query
		), clicked AS (
			SELECT * FROM pk WHERE c > 0 AND NOT ($%[3]d AND brand)
		), shown AS (
			SELECT * FROM pk WHERE i > 0 AND NOT ($%[3]d AND brand)
		), sums AS (
			SELECT (SELECT count(*) FROM clicked) AS n,
			       (SELECT COALESCE(sum(c), 0) FROM clicked) AS clicks,
			       (SELECT count(DISTINCT query) FROM clicked) AS keywords,
			       (SELECT count(DISTINCT path) FROM clicked) AS pages,
			       (SELECT COALESCE(sum(c), 0) FROM pk WHERE brand) AS brand_clicks,
			       (SELECT count(*) FROM (
			            SELECT query FROM pk WHERE NOT ($%[3]d AND brand)
			             GROUP BY query HAVING sum(c) = 0 AND sum(i) > 0) u) AS unclicked,
			       (SELECT COALESCE(sum(i), 0) FROM shown) AS shown,
			       (SELECT count(*) FROM shown) AS shown_pairs,
			       (SELECT count(DISTINCT query) FROM shown) AS shown_keywords,
			       (SELECT count(DISTINCT path) FROM shown) AS shown_pages
		)
		SELECT s.n, s.clicks, s.keywords, s.pages, s.brand_clicks, s.unclicked,
		       s.shown, s.shown_pairs, s.shown_keywords, s.shown_pages,
		       t.path, t.query, t.c, t.i, t.pw, t.brand
		  FROM sums s
		  LEFT JOIN LATERAL (SELECT * FROM %[5]s ORDER BY %[6]s LIMIT $%[4]d) t ON true
		 ORDER BY %[7]s`, where, b, wb, l, drawn.set, drawn.order, outerOrder(drawn.order))
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, stmt, args...)
	if err != nil {
		return out, fmt.Errorf("search keywords by page: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var path, query sql.NullString
		var cl, im sql.NullInt64
		var pw sql.NullFloat64
		var brand sql.NullBool
		if err := rows.Scan(&out.PairsTotal, &out.Clicks, &out.Keywords, &out.Pages, &out.BrandClicks, &out.Unclicked,
			&out.Shown, &out.ShownPairs, &out.ShownKeywords, &out.ShownPages, &path, &query, &cl, &im, &pw, &brand); err != nil {
			return out, fmt.Errorf("search keywords by page: scan: %w", err)
		}
		if !path.Valid {
			continue // no pair: the one row carries the sums only
		}
		f := figures(cl.Int64, im.Int64, pw, q.Type)
		out.Pairs = append(out.Pairs, SearchPair{Path: path.String, Query: query.String, Clicks: cl.Int64, Impressions: im.Int64, Position: f.Position, Brand: brand.Bool})
	}
	return out, rows.Err()
}

// outerOrder is a drawn order over the lateral join's columns: t.<column>, the first one NULLS LAST (the one row of
// sums with no pair sorts after every pair).
func outerOrder(order string) string {
	parts := strings.Split(order, ", ")
	for i, p := range parts {
		parts[i] = "t." + p
	}
	parts[0] += " NULLS LAST"
	return strings.Join(parts, ", ")
}

// brandPatterns are ILIKE patterns for the terms of the site's name: each term anywhere in a keyword, its LIKE
// characters escaped. An empty list matches nothing.
func brandPatterns(terms []string) []string {
	patterns := make([]string, 0, len(terms))
	for _, t := range terms {
		if t = strings.TrimSpace(t); t != "" {
			patterns = append(patterns, "%"+likeEscaper.Replace(t)+"%")
		}
	}
	return patterns
}

// SearchIndexPage is one page of the index block: its place among the last check's pages, its latest check, and its
// state on each checked day of the last 30 (a day with no row was not checked).
type SearchIndexPage struct {
	Path            string           `json:"path"`
	Rank            int              `json:"rank"`
	State           string           `json:"state"`
	Coverage        string           `json:"coverage"`
	LastCrawl       *time.Time       `json:"last_crawl"`
	GoogleCanonical string           `json:"google_canonical,omitempty"`
	Days            []SearchIndexDay `json:"days"`
}

// SearchIndexDay is one page's state on one day.
type SearchIndexDay struct {
	Day   string `json:"day"`
	State string `json:"state"`
}

// SearchIndex is the index block's data: the pages of the site's last check, in its order (the most visited first),
// each with its last 30 days. lastDay is that check's day (nil: never checked).
func (c *Client) SearchIndex(ctx context.Context, siteID string) (lastDay *time.Time, pages []SearchIndexPage, err error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	if err := c.getDB().QueryRowContext(ctx, `SELECT max(day) FROM gsc_index_checks WHERE site_id = $1`, siteID).Scan(&lastDay); err != nil {
		return nil, nil, fmt.Errorf("search index: last day: %w", err)
	}
	pages = []SearchIndexPage{}
	if lastDay == nil {
		return nil, pages, nil
	}
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT l.path, l.rank, l.state, l.coverage, l.last_crawl, l.google_canonical, d.day, d.state
		  FROM gsc_index_checks l
		  JOIN gsc_index_checks d ON d.site_id = l.site_id AND d.path = l.path AND d.day > $2::date - 30
		 WHERE l.site_id = $1 AND l.day = $2::date
		 ORDER BY l.rank, l.path, d.day`, siteID, lastDay.Format("2006-01-02"))
	if err != nil {
		return nil, nil, fmt.Errorf("search index: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p SearchIndexPage
		var day time.Time
		var dayState string
		if err := rows.Scan(&p.Path, &p.Rank, &p.State, &p.Coverage, &p.LastCrawl, &p.GoogleCanonical, &day, &dayState); err != nil {
			return nil, nil, fmt.Errorf("search index: scan: %w", err)
		}
		if len(pages) == 0 || pages[len(pages)-1].Path != p.Path {
			p.Days = []SearchIndexDay{}
			pages = append(pages, p)
		}
		pages[len(pages)-1].Days = append(pages[len(pages)-1].Days, SearchIndexDay{Day: day.Format("2006-01-02"), State: dayState})
	}
	return lastDay, pages, rows.Err()
}
