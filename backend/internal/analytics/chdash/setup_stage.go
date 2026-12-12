package chdash

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// 🔴 PERFORMANCE: CREATE TEMPORARY TABLE … AS ANALYSES ITS SELECT TWICE (PUL-29, measured 15-10-2026 on
// production, ClickHouse 25.8.33). The server analyses the SELECT once to learn the table's structure
// and again to fill it: ch_marks' `CREATE … AS` cost what `CREATE … EMPTY AS` (analysis only, 151-158 ms)
// plus `INSERT INTO … SELECT` (220-240 ms) cost together. Query analysis is most of a dashboard build
// (a live build of two pageviews spent ~620 of ~830 ms in it), so the second pass is paid on every stage
// of every build. The columns a stage's statement produces do not change while its text does not, so
// the first build of a statement in this process runs it as written and caches the table's columns
// (DESCRIBE); every later build creates the table from that column list, a DDL that costs nothing, and
// fills it with INSERT … SELECT: one analysis. Measured on a live window, same output byte for byte:
// ch_marks 206 -> ~100 ms, ch_dim_out ~155 -> ~94 ms, ch_src ~94 -> ~56 ms.
//
// The cache is per process and keyed by the statement's full text (its template: parameters are bound
// server-side and are not part of it), so a deploy that changes a statement, or the schema under it,
// starts again from CREATE … AS. A table whose structure changed underneath a cached entry would fail
// its INSERT or convert into the cached types: the entry is dropped on any INSERT failure, the build
// fails as any ClickHouse error does, and the next build learns the columns again.

// createTempAsPrefix matches a setup stage's `CREATE TEMPORARY TABLE <name> AS` head; group 1 is the
// table's name, and the text after the match is its SELECT.
var createTempAsPrefix = regexp.MustCompile(`^CREATE TEMPORARY TABLE (\w+) AS\s+`)

// tempSchemaCacheCap bounds the cache: one entry per distinct setup statement. The unfiltered builds
// need a handful; a filtered build's text varies with the filter's shape (its values are parameters).
const tempSchemaCacheCap = 512

type tempSchemaCache struct {
	mu   sync.Mutex
	cols map[string]string // statement text -> "(`name` Type, …)"
}

func (t *tempSchemaCache) get(stmt string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cols, ok := t.cols[stmt]
	return cols, ok
}

// put stores cols for stmt unless the cache is full; it reports whether it stored them.
func (t *tempSchemaCache) put(stmt, cols string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cols == nil {
		t.cols = map[string]string{}
	}
	if _, ok := t.cols[stmt]; !ok && len(t.cols) >= tempSchemaCacheCap {
		return false
	}
	t.cols[stmt] = cols
	return true
}

func (t *tempSchemaCache) evict(stmt string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.cols, stmt)
}

// splitCreateTempAs returns a `CREATE TEMPORARY TABLE <name> AS <select>` statement's name and SELECT,
// or ok=false for any other statement.
func splitCreateTempAs(stmt string) (name, sel string, ok bool) {
	m := createTempAsPrefix.FindStringSubmatchIndex(stmt)
	if m == nil {
		return "", "", false
	}
	return stmt[m[2]:m[3]], stmt[m[1]:], true
}

// columnListDDL renders DESCRIBE's (name, type) rows as a CREATE TABLE column list.
func columnListDDL(cols [][2]string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = "`" + strings.ReplaceAll(c[0], "`", "``") + "` " + c[1]
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// execSetupStage runs one setup stage on conn: from the cached column list when this statement has
// run before in this process (CREATE from the list, then INSERT … SELECT), else as written, learning
// the table's columns afterwards. ctx is the caller's own (it sizes max_execution_time); settingsCtx
// carries the memory/thread guard every setup statement runs under.
func (c *Client) execSetupStage(ctx, settingsCtx context.Context, conn *sql.Conn, stmt string, args ...any) error {
	withTimeLimit := func(s string) string {
		if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
			return appendMaxExecutionTime(s, secs)
		}
		return s
	}
	name, sel, ok := splitCreateTempAs(stmt)
	if !ok {
		_, err := conn.ExecContext(settingsCtx, withTimeLimit(stmt), args...)
		return err
	}
	if cols, hit := c.tempSchemas.get(stmt); hit {
		if _, err := conn.ExecContext(settingsCtx, "CREATE TEMPORARY TABLE "+name+" "+cols+" ENGINE = Memory"); err != nil {
			return err
		}
		if _, err := conn.ExecContext(settingsCtx, withTimeLimit("INSERT INTO "+name+" "+sel), args...); err != nil {
			c.tempSchemas.evict(stmt)
			metrics.CHSetupSchemaTotal.WithLabelValues("evicted").Inc()
			return err
		}
		metrics.CHSetupSchemaTotal.WithLabelValues("hit").Inc()
		return nil
	}
	if _, err := conn.ExecContext(settingsCtx, withTimeLimit(stmt), args...); err != nil {
		return err
	}
	cols, err := describeTempTable(settingsCtx, conn, name)
	if err != nil {
		metrics.CHSetupSchemaTotal.WithLabelValues("learn_failed").Inc()
		return nil // the stage itself succeeded; the next build learns again
	}
	if c.tempSchemas.put(stmt, cols) {
		metrics.CHSetupSchemaTotal.WithLabelValues("learned").Inc()
	} else {
		metrics.CHSetupSchemaTotal.WithLabelValues("full").Inc()
	}
	return nil
}

// describeTempTable reads a temporary table's columns, in order, as a CREATE TABLE column list.
func describeTempTable(ctx context.Context, conn *sql.Conn, name string) (string, error) {
	rows, err := conn.QueryContext(ctx, "DESCRIBE TABLE "+name)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return "", err
	}
	var cols [][2]string
	for rows.Next() {
		vals := make([]any, len(colTypes))
		var colName, colType string
		vals[0], vals[1] = &colName, &colType
		for i := 2; i < len(vals); i++ {
			vals[i] = new(any)
		}
		if err := rows.Scan(vals...); err != nil {
			return "", err
		}
		cols = append(cols, [2]string{colName, colType})
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("chdash: DESCRIBE %s returned no columns", name)
	}
	return columnListDDL(cols), nil
}
