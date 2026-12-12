package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"
)

// ─── Imported history's ClickHouse mirror: the Postgres side (PUL-17, Phase 2) ──────────────────
//
// Design: an internal note §3.3 (option B, as
// built: its as-built section). internal/analytics/chimport copies every VISIBLE import's rows into
// ClickHouse as one immutable generation per (import_id, sites.import_through,
// data_imports.mirror_version) — the triple ImportCoverage carries — and the ClickHouse dashboard
// merges a generation only when its triple is exactly the request's (ImportMergePlan). This file is
// everything that side needs from Postgres: the desired set, the copy's keyset pages, and the one
// registry that says which columns are copied.
//
// 🔑 ONE REGISTRY (ImportedMirrorTables), TWO ENGINES. The copier's SELECT, the ClickHouse DDL
// (chimport.Schema), the copy's verification sums and the drift check's content hash are all
// generated from it, so a column cannot be copied by one and missing from another (R9 for this
// family). TestImportedMirrorTablesCoverEveryImportedColumn reads the Postgres catalogue: every
// column of every table in importedTables is either copied or listed as deliberately not copied,
// so a new column forces a decision; TestImportedMirrorTablesAreImportedTables holds the table list
// itself to importedTables (the purger's list).

// ImportMirrorKey is one visible import's mirror key: the triple a ClickHouse generation is a copy
// of, plus the site it belongs to.
type ImportMirrorKey struct {
	ImportID string
	SiteID   string
	// Through is sites.import_through (YYYY-MM-DD).
	Through string
	// Version is data_imports.mirror_version.
	Version int64
}

// visibleImportFromWhere is visibleImport's own FROM and WHERE, shared with the mirror's desired
// set so the two cannot disagree on which import is visible: the one non-cancelled import of a site
// whose import_through is set, with a planned range.
const visibleImportFromWhere = `
		FROM sites s
		JOIN data_imports di ON di.site_id = s.id AND di.status <> 'cancelled'
		WHERE s.import_through IS NOT NULL AND di.range_start IS NOT NULL`

// ListImportMirrorKeys returns every visible import's mirror key — the reconciler's desired set.
// One row per importing site (data_imports_one_per_site), so it is small by construction.
func (c *Client) ListImportMirrorKeys(ctx context.Context) ([]ImportMirrorKey, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT di.id, di.site_id, to_char(s.import_through, 'YYYY-MM-DD'), di.mirror_version`+
		visibleImportFromWhere+`
		ORDER BY di.id`)
	if err != nil {
		return nil, fmt.Errorf("list import mirror keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ImportMirrorKey
	for rows.Next() {
		var k ImportMirrorKey
		if err := rows.Scan(&k.ImportID, &k.SiteID, &k.Through, &k.Version); err != nil {
			return nil, fmt.Errorf("list import mirror keys: scan: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list import mirror keys: %w", err)
	}
	return out, nil
}

// ImportMirrorKeyOf returns importID's mirror key while it is visible, nil when it is not (cancelled,
// its bound cleared, its site gone). The copy reads it before its first page and after its last: an
// unchanged key means no write touched an exposed row in between (migration 229), so every page saw
// the same rows.
func (c *Client) ImportMirrorKeyOf(ctx context.Context, importID string) (*ImportMirrorKey, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var k ImportMirrorKey
	err := c.getDB().QueryRowContext(ctx, `
		SELECT di.id, di.site_id, to_char(s.import_through, 'YYYY-MM-DD'), di.mirror_version`+
		visibleImportFromWhere+` AND di.id = $1`, importID).Scan(&k.ImportID, &k.SiteID, &k.Through, &k.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("import mirror key: %w", err)
	}
	return &k, nil
}

// ImportMirrorReadContext marks ctx for the mirror's Postgres reads: replica-only when a read
// replica is configured (WithReplicaOnly — a copy reads ONE server in replay order and never adds
// load to the primary; a replica-only read is never retried on the primary, replica.go), and the
// primary otherwise (CI, local development, an environment with no replica). The reconciler marks
// every read of one pass with it: the desired set, both key reads of a copy, and every page.
func (c *Client) ImportMirrorReadContext(ctx context.Context) context.Context {
	if c.replicaPtr.Load() != nil {
		return WithReplicaOnly(ctx)
	}
	return ctx
}

// ─── The registry ───────────────────────────────────────────────────────────────────────────────

// ImportedMirrorKind is a copied column's type, which decides its ClickHouse type, how the copier
// scans it from Postgres and how the content hash renders it.
type ImportedMirrorKind int

const (
	// MirrorDate is a Postgres DATE, copied as ClickHouse Date32 (Date cannot hold a day before
	// 1970-01-01, and a source's history can start there).
	MirrorDate ImportedMirrorKind = iota
	// MirrorText is TEXT NOT NULL → String.
	MirrorText
	// MirrorTextLowCard is TEXT NOT NULL with a handful of values → LowCardinality(String).
	MirrorTextLowCard
	// MirrorNullText is a nullable TEXT → Nullable(String).
	MirrorNullText
	// MirrorInt is INT NOT NULL → Int64.
	MirrorInt
	// MirrorNullInt is a nullable INT → Nullable(Int64).
	MirrorNullInt
	// MirrorBool is BOOLEAN NOT NULL → Bool.
	MirrorBool
)

// ImportedMirrorColumn is one copied column.
type ImportedMirrorColumn struct {
	Name string
	Kind ImportedMirrorKind
	// Count marks a column the copy verifies by its sum (the counts every read adds up).
	Count bool
}

// ImportedMirrorTable is one imported_* table's copy: its copied columns, its keyset order and
// which of its rows are exposed. The ClickHouse table has the same name, in the pulse_imported database,
// with import_id, site_id and gen first.
type ImportedMirrorTable struct {
	Name string
	// Columns are the copied columns after import_id and site_id, in ClickHouse column order.
	Columns []ImportedMirrorColumn
	// NotMirrored are the Postgres columns deliberately not copied: no read uses them (the design's
	// §1.1 table). Primary-key columns among them are still read for the keyset.
	NotMirrored []string
	// Key is the Postgres primary key after import_id, the keyset order of the copy's pages.
	Key []ImportedMirrorColumn
	// exposedSQL selects the rows a visible import exposes, given $2 = sites.import_through: the
	// same rows migration 229's triggers watch.
	exposedSQL string
}

// ImportedMirrorTables is the registry: one entry per table of importedTables, in copy order.
var ImportedMirrorTables = []ImportedMirrorTable{
	{
		Name: "imported_daily",
		Columns: []ImportedMirrorColumn{
			{Name: "date", Kind: MirrorDate},
			{Name: "visitors", Kind: MirrorInt, Count: true},
			{Name: "visits", Kind: MirrorInt, Count: true},
			{Name: "pageviews", Kind: MirrorInt, Count: true},
		},
		NotMirrored: []string{"src_bounces", "src_engagement_seconds"},
		Key:         []ImportedMirrorColumn{{Name: "date", Kind: MirrorDate}},
		exposedSQL:  `date <= $2::date`,
	},
	{
		Name: "imported_monthly",
		Columns: []ImportedMirrorColumn{
			{Name: "month", Kind: MirrorDate},
			{Name: "visitors", Kind: MirrorInt, Count: true},
			{Name: "full_month", Kind: MirrorBool},
		},
		Key:        []ImportedMirrorColumn{{Name: "month", Kind: MirrorDate}},
		exposedSQL: `(month + interval '1 month' - interval '1 day')::date <= $2::date`,
	},
	{
		Name: "imported_acquisition",
		Columns: []ImportedMirrorColumn{
			{Name: "date", Kind: MirrorDate},
			{Name: "referrer", Kind: MirrorText},
			{Name: "utm_source", Kind: MirrorNullText},
			{Name: "utm_medium", Kind: MirrorNullText},
			{Name: "utm_campaign", Kind: MirrorNullText},
			{Name: "visitors", Kind: MirrorInt, Count: true},
			{Name: "visits", Kind: MirrorInt, Count: true},
			{Name: "pageviews", Kind: MirrorInt, Count: true},
		},
		NotMirrored: []string{"src_source", "src_medium", "src_campaign", "src_channel_group"},
		Key: []ImportedMirrorColumn{
			{Name: "date", Kind: MirrorDate}, {Name: "src_source", Kind: MirrorText},
			{Name: "src_medium", Kind: MirrorText}, {Name: "src_campaign", Kind: MirrorText},
			{Name: "referrer", Kind: MirrorText},
		},
		exposedSQL: `date <= $2::date`,
	},
	{
		Name: "imported_dimensions",
		Columns: []ImportedMirrorColumn{
			{Name: "dimension", Kind: MirrorTextLowCard},
			{Name: "date", Kind: MirrorDate},
			{Name: "parent", Kind: MirrorText},
			{Name: "value", Kind: MirrorText},
			{Name: "visitors", Kind: MirrorInt, Count: true},
			{Name: "visits", Kind: MirrorNullInt, Count: true},
			{Name: "pageviews", Kind: MirrorNullInt, Count: true},
		},
		Key: []ImportedMirrorColumn{
			{Name: "dimension", Kind: MirrorText}, {Name: "date", Kind: MirrorDate},
			{Name: "parent", Kind: MirrorText}, {Name: "value", Kind: MirrorText},
		},
		exposedSQL: `date <= $2::date`,
	},
	{
		Name: "imported_events",
		Columns: []ImportedMirrorColumn{
			{Name: "date", Kind: MirrorDate},
			{Name: "name", Kind: MirrorText},
			{Name: "visitors", Kind: MirrorNullInt, Count: true},
			{Name: "count", Kind: MirrorInt, Count: true},
		},
		NotMirrored: []string{"source_name"},
		Key:         []ImportedMirrorColumn{{Name: "date", Kind: MirrorDate}, {Name: "source_name", Kind: MirrorText}},
		exposedSQL:  `date <= $2::date`,
	},
}

// ImportedMirrorRow is one copied row: Values in the table's Columns order, each a string (MirrorDate
// as YYYY-MM-DD, MirrorText*), *string (MirrorNullText), int64, *int64 (MirrorNullInt) or bool.
type ImportedMirrorRow struct {
	Values []any
}

// ImportedMirrorPage is one keyset page of a table's exposed rows. Cursor resumes after its last
// row; Done is true when the page was shorter than the limit (the table is exhausted).
type ImportedMirrorPage struct {
	Rows   []ImportedMirrorRow
	Cursor []string
	Done   bool
}

// ReadImportedMirrorPage reads up to limit exposed rows of table for importID, after cursor (nil
// for the first page), in primary-key order. Each page is ONE short statement, never a transaction
// held across pages: the standby cancels a query that blocks replay for longer than
// max_standby_streaming_delay (30 s, config.go), and a copy of a large import would be cancelled
// forever under one snapshot. The caller brackets the pages with ImportMirrorKeyOf instead.
func (c *Client) ReadImportedMirrorPage(ctx context.Context, table ImportedMirrorTable, importID, through string, cursor []string, limit int) (ImportedMirrorPage, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var sel []string
	for _, k := range table.Key {
		sel = append(sel, mirrorTextExpr(k))
	}
	for _, col := range table.Columns {
		sel = append(sel, mirrorSelectExpr(col))
	}
	args := []any{importID, through}
	where := `import_id = $1 AND ` + table.exposedSQL
	if cursor != nil {
		if len(cursor) != len(table.Key) {
			return ImportedMirrorPage{}, fmt.Errorf("imported mirror page %s: cursor has %d keys, want %d", table.Name, len(cursor), len(table.Key))
		}
		// * The row comparison runs in the column's own collation, exactly as the ORDER BY does,
		// * so the keyset never skips or repeats a row. import_id leads it to match the primary key.
		var lhs, rhs []string
		lhs = append(lhs, "import_id")
		rhs = append(rhs, "$1")
		for i, k := range table.Key {
			lhs = append(lhs, k.Name)
			ph := "$" + strconv.Itoa(len(args)+1)
			if k.Kind == MirrorDate {
				ph += "::date"
			}
			rhs = append(rhs, ph)
			args = append(args, cursor[i])
		}
		where += fmt.Sprintf(" AND (%s) > (%s)", strings.Join(lhs, ", "), strings.Join(rhs, ", "))
	}
	var order []string
	for _, k := range table.Key {
		order = append(order, k.Name)
	}
	args = append(args, limit)
	query := fmt.Sprintf(`SELECT %s FROM %s WHERE %s ORDER BY import_id, %s LIMIT $%d`,
		strings.Join(sel, ", "), table.Name, where, strings.Join(order, ", "), len(args))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return ImportedMirrorPage{}, fmt.Errorf("imported mirror page %s: %w", table.Name, err)
	}
	defer func() { _ = rows.Close() }()
	var page ImportedMirrorPage
	for rows.Next() {
		keys := make([]string, len(table.Key))
		dest := make([]any, 0, len(table.Key)+len(table.Columns))
		for i := range keys {
			dest = append(dest, &keys[i])
		}
		holders := make([]any, len(table.Columns))
		for i, col := range table.Columns {
			holders[i] = mirrorScanHolder(col.Kind)
			dest = append(dest, holders[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return ImportedMirrorPage{}, fmt.Errorf("imported mirror page %s: scan: %w", table.Name, err)
		}
		row := ImportedMirrorRow{Values: make([]any, len(table.Columns))}
		for i, col := range table.Columns {
			row.Values[i] = mirrorScanValue(col.Kind, holders[i])
		}
		page.Rows = append(page.Rows, row)
		page.Cursor = keys
	}
	if err := rows.Err(); err != nil {
		return ImportedMirrorPage{}, fmt.Errorf("imported mirror page %s: %w", table.Name, err)
	}
	page.Done = len(page.Rows) < limit
	return page, nil
}

// CountImportedMirrorRows counts importID's exposed rows across the five tables: one primary-key
// range count per table. The reconciler asks only during the 19:00–20:00 UTC peak, to defer a copy
// above its size threshold.
func (c *Client) CountImportedMirrorRows(ctx context.Context, importID, through string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var total int64
	for _, t := range ImportedMirrorTables {
		var n int64
		if err := c.getDB().QueryRowContext(ctx,
			`SELECT count(*) FROM `+t.Name+` WHERE import_id = $1 AND `+t.exposedSQL, importID, through).Scan(&n); err != nil {
			return 0, fmt.Errorf("count imported mirror rows %s: %w", t.Name, err)
		}
		total += n
	}
	return total, nil
}

// mirrorTextExpr renders a key column as text for the cursor (dates as YYYY-MM-DD).
func mirrorTextExpr(k ImportedMirrorColumn) string {
	if k.Kind == MirrorDate {
		return fmt.Sprintf("to_char(%s, 'YYYY-MM-DD')", k.Name)
	}
	return k.Name
}

// mirrorSelectExpr renders a copied column for the copier's SELECT.
func mirrorSelectExpr(col ImportedMirrorColumn) string {
	switch col.Kind {
	case MirrorDate:
		return fmt.Sprintf("to_char(%s, 'YYYY-MM-DD')", col.Name)
	case MirrorInt, MirrorNullInt:
		return col.Name + "::bigint"
	default:
		return col.Name
	}
}

func mirrorScanHolder(kind ImportedMirrorKind) any {
	switch kind {
	case MirrorDate, MirrorText, MirrorTextLowCard:
		return new(string)
	case MirrorNullText:
		return new(sql.NullString)
	case MirrorInt:
		return new(int64)
	case MirrorNullInt:
		return new(sql.NullInt64)
	case MirrorBool:
		return new(bool)
	}
	panic(fmt.Sprintf("imported mirror: unknown column kind %d", kind))
}

func mirrorScanValue(kind ImportedMirrorKind, holder any) any {
	switch kind {
	case MirrorDate, MirrorText, MirrorTextLowCard:
		return *holder.(*string)
	case MirrorNullText:
		ns := holder.(*sql.NullString)
		if !ns.Valid {
			return (*string)(nil)
		}
		s := ns.String
		return &s
	case MirrorInt:
		return *holder.(*int64)
	case MirrorNullInt:
		ni := holder.(*sql.NullInt64)
		if !ni.Valid {
			return (*int64)(nil)
		}
		v := ni.Int64
		return &v
	case MirrorBool:
		return *holder.(*bool)
	}
	panic(fmt.Sprintf("imported mirror: unknown column kind %d", kind))
}

// ─── The copy's stamp: what a generation is checked against ─────────────────────────────────────

// ImportedMirrorStamp accumulates, per table, the row count, each count column's sum and an
// order-independent content hash of the copied rows. The copier builds one from the pages it
// inserts and checks ClickHouse's own counts and sums against it before it marks a generation
// ready; the drift check builds a second one from Postgres later and compares it, hash included,
// with the stamp the generation recorded. The hash covers every copied value (a remap of `name`
// that keeps every count would change it); being a sum of per-row hashes, it ignores row order and
// counts a repeated row twice.
type ImportedMirrorStamp map[string]int64

// Add folds one copied row of table into the stamp.
func (s ImportedMirrorStamp) Add(table ImportedMirrorTable, row ImportedMirrorRow) {
	s[table.Name+".rows"]++
	h := fnv.New64a()
	_, _ = h.Write([]byte(table.Name))
	for i, col := range table.Columns {
		v := row.Values[i]
		_, _ = h.Write([]byte{0x1f})
		_, _ = h.Write([]byte(mirrorHashText(v)))
		if col.Count {
			switch n := v.(type) {
			case int64:
				s[table.Name+"."+col.Name] += n
			case *int64:
				if n != nil {
					s[table.Name+"."+col.Name] += *n
				}
			}
		}
	}
	// * Wrapping addition: the hash is a multiset fingerprint, overflow is part of the definition.
	s[table.Name+".hash"] = int64(uint64(s[table.Name+".hash"]) + h.Sum64())
}

func mirrorHashText(v any) string {
	switch x := v.(type) {
	case string:
		return "s" + x
	case *string:
		if x == nil {
			return "n"
		}
		return "s" + *x
	case int64:
		return "i" + strconv.FormatInt(x, 10)
	case *int64:
		if x == nil {
			return "n"
		}
		return "i" + strconv.FormatInt(*x, 10)
	case bool:
		if x {
			return "t"
		}
		return "f"
	}
	return fmt.Sprintf("?%v", v)
}

// WithAllTables makes every table's keys present (zero), so a table with no exposed rows still compares.
func (s ImportedMirrorStamp) WithAllTables() ImportedMirrorStamp {
	for _, t := range ImportedMirrorTables {
		s[t.Name+".rows"] += 0
		s[t.Name+".hash"] += 0
		for _, col := range t.Columns {
			if col.Count {
				s[t.Name+"."+col.Name] += 0
			}
		}
	}
	return s
}

// TotalRows is the stamp's total row count.
func (s ImportedMirrorStamp) TotalRows() int64 {
	var n int64
	for _, t := range ImportedMirrorTables {
		n += s[t.Name+".rows"]
	}
	return n
}

// FirstDifference names the first key whose value differs between s and other (ignoring the `.hash` keys when
// withHash is false — ClickHouse does not compute it), or "" when they agree.
func (s ImportedMirrorStamp) FirstDifference(other ImportedMirrorStamp, withHash bool) string {
	for _, t := range ImportedMirrorTables {
		keys := []string{t.Name + ".rows"}
		for _, col := range t.Columns {
			if col.Count {
				keys = append(keys, t.Name+"."+col.Name)
			}
		}
		if withHash {
			keys = append(keys, t.Name+".hash")
		}
		for _, k := range keys {
			if s[k] != other[k] {
				return fmt.Sprintf("%s: %d != %d", k, s[k], other[k])
			}
		}
	}
	return ""
}

// ParseMirrorDate parses a registry date (YYYY-MM-DD) as a UTC midnight, the value a Date32 column
// stores for that calendar day.
func ParseMirrorDate(day string) (time.Time, error) {
	return time.Parse(dayLayout, day)
}
