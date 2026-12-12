package eventstore

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/pagerules"
)

// rewriteKeyExpr is one stored (path, raw_path, excluded) triple as a single string (columns read
// through the table alias prefix t, "" or "e."), injective by
// construction: each string is length-prefixed (bytes, which is what both length() and Go's len()
// count), a NULL raw_path is '-' (a length never starts with one) and excluded is one of n/t/f. The
// rewrite reads it back from the server and hands the same strings back, so Go never re-derives it.
func rewriteKeyExpr(t string) string {
	return `concat(toString(length(` + t + `path)), ':', ` + t + `path, ` +
		`if(` + t + `raw_path IS NULL, '-', concat(toString(length(ifNull(` + t + `raw_path, ''))), ':', ifNull(` + t + `raw_path, ''))), ` +
		`multiIf(` + t + `excluded IS NULL, 'n', ifNull(` + t + `excluded, false), 't', 'f'))`
}

// defaultMaxWindowRows bounds the stored row versions one rewrite window covers, and with them its
// distinct triples, the mapping it joins and the INSERT … SELECT's memory under the write identity's
// 100 MB per-query cap. Measured in §4A.11 on a synthetic worst case (every row a distinct path): a
// 15-minute window of 18 k rows and 18 k keys took 47 MiB; a 2-hour window of 146 k took over 91 MiB
// and failed. Then measured on PRODUCTION data (11-10-2026, scripts/measure-events-delete-cost.sh E8 on
// a hard-linked copy of partition 202610, the largest site, every triple mapped, the writer's cap and
// block settings): 30 k rows failed with MEMORY_LIMIT_EXCEEDED (98.2 MiB wanted), 15 k took 76.6 MiB,
// 10 k took 60.7 MiB in 0.65 s. Real rows are wider than the synthetic ones, so the bound is 10 k: ~40%
// headroom under the cap. Keep the script's E8_ROWS default equal to this.
const defaultMaxWindowRows = 10_000

// planGrain is the unit windows are packed from: one window is never smaller than one of these.
const planGrain = 15 * time.Minute

// RewriteResult is what one RewritePageRules call did.
type RewriteResult struct {
	Windows        int    // windows read
	WindowsChanged int    // windows that had at least one row to rewrite
	Keys           int    // distinct (path, raw_path, excluded) triples read
	KeysChanged    int    // of which the current rules change
	Rows           uint64 // rows re-inserted as new versions
	Buckets        int    // hours dirty-marked (one ds_dirty marker each)
	Version        uint64 // the job's version floor
	// ChangedHours are the UTC hour starts that held a row this call rewrote, or may have: a window whose write failed
	// part way counts its hours too, since some of its rows may hold the new paths. A caller rebuilds what it derives
	// from the rows for the days these hours reach (reprocess.Trigger: page_daily and Journeys). On an error it covers
	// the windows reached before it.
	ChangedHours []time.Time
}

// BeforeChange is told, before a window's rewritten rows are inserted, the first and last hour (UTC
// hour starts) that hold one of them. reprocess.Trigger dirty-marks the rollup days those rows reach
// with it (the funnels kind's pulse.funnel_daily, derived from the rows outside the per-day state). An
// error fails the window before anything is written, so the rewrite stops and a retry finds the same
// rows still to change and tells it again: a change is never written without its hook having run.
type BeforeChange func(ctx context.Context, firstHour, lastHour time.Time) error

// RewritePageRules applies the CURRENT page rules to every stored event of siteID from `from` on
// (the zero time: the site's first row), the ClickHouse twin of pagerules.Reprocessor.Run.
//
// The rule decision is NOT ported to SQL: per window it reads the distinct stored
// (path, raw_path, excluded) triples, runs each through pagerules.Reapply — the function the Postgres
// path calls — and sends back only the triples whose result differs, as parallel arrays. One
// INSERT … SELECT then re-inserts every row carrying such a triple as a new version with
// `SELECT * … REPLACE`, so every other column is copied by the server unchanged whatever the table's
// layout, and no row crosses the network.
//
// Versions: greatest(job start in nanoseconds, the row's version + 1). The job start outranks the
// original insert (rules are edited after the events exist); `+ 1` covers a row ingested after the job
// started, so a rewrite always outranks the version it read. Two rewrites of one site never overlap
// (the caller holds the site's page-rules reprocess lock), and each window's read-and-insert runs under
// `lock`, the site's events lock the deletion primitive also takes, so a rewrite can never re-insert a
// row a deletion masked.
//
// Idempotent: a second run reads triples that already equal their rule result and writes nothing.
//
// Dirty markers go to ds_dirty AFTER each window's insert is acknowledged (markDirty), one per hour
// that held a rewritten row, so the per-day state builder rebuilds those days. A crash
// between the insert and the markers leaves those days built from the old paths until something else
// dirties them; the window is one round trip and §4A.11 records it.
//
// before, when not nil, runs inside the window's lock after its changed rows are known and before
// they are written (BeforeChange): unlike the markers, whatever it records can never be missing for a
// change that landed.
func (s *Store) RewritePageRules(ctx context.Context, siteID string, from time.Time, rules []pagerules.Rule, autoGroup bool, learned []pagerules.LearnedDynamicParent, lock SiteLock, before BeforeChange) (RewriteResult, error) {
	if lock == nil {
		return RewriteResult{}, errNoLock
	}
	start := s.now().UTC()
	res := RewriteResult{Version: uint64(start.UnixNano())}

	windows, err := s.planWindows(ctx, siteID, from)
	if err != nil {
		return res, err
	}
	for _, win := range windows {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		var w windowResult
		err := lock.run(ctx, func(ctx context.Context) error {
			var err error
			w, err = s.rewriteWindow(ctx, siteID, win.lo, win.hi, res.Version, rules, autoGroup, learned, before)
			return err
		})
		res.ChangedHours = append(res.ChangedHours, w.writtenHours...)
		if err != nil {
			return res, fmt.Errorf("eventstore: rewrite %s [%s, %s): %w", siteID, win.lo.Format(time.RFC3339), win.hi.Format(time.RFC3339), err)
		}
		res.Windows++
		res.Keys += w.Keys
		if w.KeysChanged > 0 {
			res.WindowsChanged++
			res.KeysChanged += w.KeysChanged
			res.Rows += w.Rows
			res.Buckets += w.Buckets
		}
	}
	return res, nil
}

type window struct{ lo, hi time.Time }

// planWindows packs consecutive 15-minute buckets of the site's rows from `from` on into windows of
// at most maxWindowRows row versions (a bucket holding more is a window of its own), read from one
// count per bucket that touches only the sorting key's first two columns. The first window starts at `from`
// itself, never before it: rows older than the retention cutoff are the purge's, exactly as the
// Postgres path's `timestamp >= cutoff` leaves them. A site with no rows gets no windows.
func (s *Store) planWindows(ctx context.Context, siteID string, from time.Time) ([]window, error) {
	// "Keep forever" passes the zero time, outside DateTime64's range; and the driver renders the
	// epoch itself as "0", which the server refuses to parse as a DateTime64 parameter. A day after it
	// precedes every stored event.
	if floor := time.Unix(86400, 0).UTC(); from.Before(floor) {
		from = floor
	}
	from = from.UTC()
	type hour struct {
		at time.Time
		n  uint64
	}
	var hours []hour
	if err := s.query(ctx, func(rows chdriver.Rows) error {
		var h hour
		if err := rows.Scan(&h.at, &h.n); err != nil {
			return err
		}
		hours = append(hours, h)
		return nil
	}, `
		-- cerberus-visibility-exempt: WRITER. Plans the page-rule rewrite's windows over every stored row, whatever its verdict.
		SELECT toStartOfFifteenMinutes(timestamp) AS h, count()
		FROM pulse.events
		WHERE site_id = {site_id:UUID} AND timestamp >= {from:DateTime64(6, 'UTC')}
		GROUP BY h ORDER BY h`,
		clickhouse.Named("site_id", siteID), clickhouse.Named("from", from)); err != nil {
		return nil, fmt.Errorf("eventstore: plan the rewrite of %s: %w", siteID, err)
	}
	var out []window
	var rows uint64
	for _, h := range hours {
		lo, hi := h.at.UTC(), h.at.UTC().Add(planGrain)
		if lo.Before(from) {
			lo = from
		}
		if len(out) > 0 && rows+h.n <= s.maxWindowRows {
			out[len(out)-1].hi = hi
			rows += h.n
			continue
		}
		out = append(out, window{lo: lo, hi: hi})
		rows = h.n
	}
	return out, nil
}

type windowResult struct {
	Keys, KeysChanged, Buckets int
	Rows                       uint64
	// writtenHours are the hours of the rows the window's write reached or may have reached: set once the write
	// starts (RewriteResult.ChangedHours).
	writtenHours []time.Time
}

// rewriteWindowArgs is one window's mapping, sent as server-side query parameters (never text).
type rewriteWindowArgs struct {
	keys     []string
	paths    []string
	raws     []string
	rawNull  []uint8
	excluded []bool
}

func (s *Store) rewriteWindow(ctx context.Context, siteID string, lo, hi time.Time, version uint64, rules []pagerules.Rule, autoGroup bool, learned []pagerules.LearnedDynamicParent, before BeforeChange) (windowResult, error) {
	var out windowResult
	var a rewriteWindowArgs
	dirtyHours := map[time.Time]bool{}
	if err := s.query(ctx, func(rows chdriver.Rows) error {
		var (
			k, path  string
			rawPath  *string
			excluded *bool
			n        uint64
			hours    []time.Time
		)
		if err := rows.Scan(&k, &path, &rawPath, &excluded, &n, &hours); err != nil {
			return err
		}
		out.Keys++
		stored, raw, ex := pagerules.Reapply(rules, autoGroup, learned, path, rawPath)
		if stored == path && equalStringPtr(raw, rawPath) && excluded != nil && *excluded == ex {
			return nil
		}
		out.KeysChanged++
		out.Rows += n
		for _, h := range hours {
			dirtyHours[h.UTC()] = true
		}
		a.keys = append(a.keys, k)
		a.paths = append(a.paths, stored)
		if raw == nil {
			a.raws = append(a.raws, "")
			a.rawNull = append(a.rawNull, 1)
		} else {
			a.raws = append(a.raws, *raw)
			a.rawNull = append(a.rawNull, 0)
		}
		a.excluded = append(a.excluded, ex)
		return nil
	}, `
		-- cerberus-visibility-exempt: WRITER. Page-rule reprocessing rewrites path/raw_path/excluded of every stored row, convicted or not.
		SELECT `+rewriteKeyExpr("")+` AS k, path, raw_path, excluded, count() AS n, groupUniqArray(toStartOfHour(timestamp)) AS hours
		FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND timestamp >= {lo:DateTime64(6, 'UTC')} AND timestamp < {hi:DateTime64(6, 'UTC')}
		GROUP BY path, raw_path, excluded`,
		clickhouse.Named("site_id", siteID), clickhouse.Named("lo", lo), clickhouse.Named("hi", hi)); err != nil {
		return out, fmt.Errorf("read keys: %w", err)
	}
	if out.KeysChanged == 0 {
		return out, nil
	}
	if before != nil {
		var first, last time.Time
		for h := range dirtyHours {
			if first.IsZero() || h.Before(first) {
				first = h
			}
			if h.After(last) {
				last = h
			}
		}
		if err := before(ctx, first, last); err != nil {
			return out, fmt.Errorf("before the change: %w", err)
		}
	}

	// From here the window's rows may change, whatever fails next.
	for h := range dirtyHours {
		out.writtenHours = append(out.writtenHours, h)
	}

	// The window's mapping goes into pagerule_rewrite_map as one native batch, and the re-insert joins
	// it: measured, this costs a fraction of the query memory the same mapping costs as array
	// parameters (schema.sql).
	if err := s.ensureSchema(ctx); err != nil {
		return out, err
	}
	if err := s.writeMapping(ctx, siteID, version, lo, a); err != nil {
		return out, err
	}
	if err := s.exec(ctx, `
		-- cerberus-visibility-exempt: WRITER. Re-inserts the rows whose page-rule result changed as new versions; every other column is copied unchanged.
		INSERT INTO pulse.events
		SELECT e.* REPLACE (
			m.path AS path,
			m.raw_path AS raw_path,
			m.excluded AS excluded,
			greatest({version:UInt64}, e._version + 1) AS _version
		)
		FROM pulse.events AS e FINAL
		INNER JOIN (
			SELECT k, path, raw_path, excluded FROM pagerule_rewrite_map
			WHERE site_id = {site_id:UUID} AND job = {version:UInt64} AND window_lo = {lo:DateTime64(6, 'UTC')}
		) AS m ON `+rewriteKeyExpr("e.")+` = m.k
		WHERE e.site_id = {site_id:UUID} AND e.timestamp >= {lo:DateTime64(6, 'UTC')} AND e.timestamp < {hi:DateTime64(6, 'UTC')}
		SETTINGS insert_deduplicate = 0, max_block_size = 2048,
		         max_insert_block_size = 8192, min_insert_block_size_rows = 8192, min_insert_block_size_bytes = 0`,
		clickhouse.Named("site_id", siteID), clickhouse.Named("lo", lo), clickhouse.Named("hi", hi),
		clickhouse.Named("version", version)); err != nil {
		return out, fmt.Errorf("re-insert: %w", err)
	}
	// One marker per hour that held a rewritten row (an hour start is a 15-minute bucket): the builder
	// rebuilds whole site-local days, so a marker anywhere inside a day is what matters, and the hours
	// come with the keys instead of from a second FINAL scan of the window.
	buckets := make([]time.Time, 0, len(dirtyHours))
	for h := range dirtyHours {
		buckets = append(buckets, h)
	}
	if err := s.markDirty(ctx, siteID, buckets); err != nil {
		return out, err
	}
	out.Buckets = len(buckets)
	return out, nil
}

func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// writeMapping writes one window's changed triples into pagerule_rewrite_map under (site, job, window).
func (s *Store) writeMapping(ctx context.Context, siteID string, job uint64, windowLo time.Time, a rewriteWindowArgs) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	batch, err := s.conn.PrepareBatch(ctx, "INSERT INTO pagerule_rewrite_map (site_id, job, window_lo, k, path, raw_path, excluded)")
	if err != nil {
		return fmt.Errorf("prepare the rewrite mapping: %w", err)
	}
	defer batch.Close()
	for i, k := range a.keys {
		var raw *string
		if a.rawNull[i] == 0 {
			raw = &a.raws[i]
		}
		if err := batch.Append(siteID, job, windowLo, k, a.paths[i], raw, a.excluded[i]); err != nil {
			return fmt.Errorf("append to the rewrite mapping: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("write the rewrite mapping: %w", err)
	}
	return nil
}
