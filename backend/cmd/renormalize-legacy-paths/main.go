// Command renormalize-legacy-paths re-runs TODAY's exact ingest path normalisation
// (ingestnorm.URLPath + the site's query-param allowlist + page rules + learned dynamic parents,
// PULSE-128 design §3.3) over events rows written before some of those features existed, and
// rewrites the ones that disagree.
//
// Two shapes of legacy row motivated this (audit
// an internal note §4): a raw id that predates auto-grouping
// entirely (path = "/sites/<uuid>"), and a full, unstripped query string that predates the
// query-param allowlist (path = "/page?foo=bar&token=xyz" — the query never separated from the
// path at all). Both are reconstructed from COALESCE(raw_path, path), the same "effective source
// path" internal/pagerules.Reprocessor and internal/pathcardinality use, parsed as a URL reference
// so an embedded "?query" splits back into a path and a query.Values.
//
// It reports by default and only writes when told to, because rewriting changes historical rows a
// customer may already have exported or matched a funnel against.
//
//	# report only — safe, read-only, run this first. Never prints a path value, only counts.
//	./renormalize-legacy-paths
//
//	# one site
//	./renormalize-legacy-paths -site <uuid>
//
//	# actually rewrite the rows that differ
//	./renormalize-legacy-paths -apply
//
// Exit codes: 0 = every scanned row already matches today's normalisation (report mode), or
// -apply left nothing differing behind. 2 = report mode found rows that would be rewritten, or
// -apply could not rewrite everything it found (a row-level error). 1 = failed outright (config,
// connection, a site or query failure).
//
// 🔴 NEVER PRINTS A PATH, A RAW PATH, OR ANY OTHER STORED VALUE. Only site ids (an internal
// identifier, not visitor data) and counts reach stdout/stderr — see report().
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	_ "github.com/lib/pq"
)

// batchSize matches internal/pagerules.Reprocessor's own batch size — the same tool this one
// complements, scanning the same table the same way.
const batchSize = 1000

// siteReport is one site's outcome, printed by report() — counts only, never a value.
type siteReport struct {
	siteID    string
	scanned   int
	differing int // * would be rewritten (report mode) or WAS rewritten (apply mode)
	failed    int // * rows whose write failed in apply mode
}

func main() {
	var (
		apply  = flag.Bool("apply", false, "rewrite rows whose stored path differs from today's normalisation; without this the run is read-only")
		siteID = flag.String("site", "", "restrict to one site UUID (default: every non-deleted site)")
	)
	flag.Parse()
	// * Phase 4 §4A.15: Postgres `events` holds only pre-cut rows under INGEST_TARGET=clickhouse.
	if err := config.RefusePostgresEventsToolAfterCut("renormalize-legacy-paths", os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	cfg, err := config.LoadDatabase()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	db, err := database.NewClient(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	ctx := context.Background()

	siteIDs, err := listSiteIDs(ctx, db, *siteID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "list sites: %v\n", err)
		os.Exit(1)
	}

	wouldOrDidRewrite := 0
	failedRows := 0
	for _, id := range siteIDs {
		site, err := db.GetSiteByID(ctx, id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "site %s: load: %v\n", id, err)
			os.Exit(1)
		}
		if site == nil {
			continue // * deleted between listing and loading — skip, not a failure.
		}

		rep, err := renormalizeSite(ctx, db, site, *apply)
		if err != nil {
			fmt.Fprintf(os.Stderr, "site %s: %v\n", id, err)
			os.Exit(1)
		}
		report(rep, *apply)
		wouldOrDidRewrite += rep.differing
		failedRows += rep.failed
	}

	// * Report mode: "remaining" is every row that would need a rewrite (work found, not done).
	// * Apply mode: every row this run identified WAS rewritten (rep.differing already excludes
	// * write failures — see renormalizeSite), so "remaining" is only the rows that failed to
	// * write, never the successfully rewritten count.
	remaining := wouldOrDidRewrite
	if *apply {
		remaining = failedRows
	}
	if remaining > 0 {
		os.Exit(2)
	}
	if *apply {
		fmt.Println("done: every scanned row now matches today's normalisation")
	} else {
		fmt.Println("converged: every scanned row already matches today's normalisation")
	}
}

// report prints ONE line per site: the site id and counts only. Never a path, a raw path, or any
// other stored value.
func report(rep siteReport, apply bool) {
	if apply {
		fmt.Printf("site %s: %d scanned, %d rewritten, %d failed\n", rep.siteID, rep.scanned, rep.differing, rep.failed)
		return
	}
	fmt.Printf("site %s: %d scanned, %d would be rewritten\n", rep.siteID, rep.scanned, rep.differing)
}

func listSiteIDs(ctx context.Context, db *database.Client, only string) ([]string, error) {
	if only != "" {
		return []string{only}, nil
	}
	rows, err := db.GetDB().QueryContext(ctx, `SELECT id FROM sites WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// rawPathEqual compares two nullable raw_path values the way the events row comparison in
// renormalizeSite needs: equal when both are nil, or both non-nil and equal by value. A plain `*a
// == *b` would panic on a nil operand, and comparing the pointers themselves would almost always
// disagree even for two equal strings.
func rawPathEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// renormalizeSite scans every event row for one site — DELIBERATELY with no age cutoff, unlike
// internal/pagerules.Reprocessor (which bounds itself to the site's DataRetentionMonths). This
// tool's whole purpose is reaching rows OLDER than the features it re-applies, and a
// "keep forever" site (DataRetentionMonths == 0) would otherwise have that cutoff collapse to
// "today", making the tool a no-op on exactly the sites most likely to still hold a pre-feature
// row. Retention purging already bounds how far back any row can be for a retention-limited site,
// so a row's mere presence in the table is the only scope this tool needs.
func renormalizeSite(ctx context.Context, db *database.Client, site *database.Site, apply bool) (siteReport, error) {
	rep := siteReport{siteID: site.ID}
	rules := site.ParsedPageRules()
	learned := site.ParsedLearnedDynamicParents()

	// * Keyset pagination, not LIMIT/OFFSET (PULSE-128 adversarial review finding #8): this tool
	// * UPDATEs rows in the same table it is paging through, and unlike
	// * internal/pagerules.Reprocessor.Run (which only ever rewrites path/raw_path/excluded, never
	// * timestamp — so an OFFSET-paginated ORDER BY timestamp stays stable under it), a fresh tool
	// * with no such constraint is one rewrite-touches-the-sort-key mistake away from an OFFSET
	// * silently skipping or repeating rows. (id, timestamp) are both immutable and (id) is
	// * globally unique, so ordering by (timestamp, id) and resuming strictly after the last row's
	// * key is stable regardless of what any UPDATE changes.
	var lastTimestamp time.Time
	var lastID string
	haveCursor := false

	for {
		var rows *sql.Rows
		var err error
		if !haveCursor {
			rows, err = db.GetDB().QueryContext(ctx, `
				SELECT id, path, raw_path, excluded, timestamp
				FROM events
				WHERE site_id = $1
				ORDER BY timestamp, id
				LIMIT $2
			`, site.ID, batchSize)
		} else {
			rows, err = db.GetDB().QueryContext(ctx, `
				SELECT id, path, raw_path, excluded, timestamp
				FROM events
				WHERE site_id = $1 AND (timestamp, id) > ($2, $3::uuid)
				ORDER BY timestamp, id
				LIMIT $4
			`, site.ID, lastTimestamp, lastID, batchSize)
		}
		if err != nil {
			return rep, fmt.Errorf("query: %w", err)
		}

		type row struct {
			id        string
			path      string
			rawPath   *string
			excluded  bool
			timestamp time.Time
		}
		var batch []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.path, &r.rawPath, &r.excluded, &r.timestamp); err != nil {
				rows.Close()
				return rep, fmt.Errorf("scan: %w", err)
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, fmt.Errorf("rows: %w", err)
		}
		if len(batch) == 0 {
			break
		}

		var tx *sql.Tx
		var stmt *sql.Stmt
		if apply {
			tx, err = db.GetDB().BeginTx(ctx, nil)
			if err != nil {
				return rep, fmt.Errorf("begin tx: %w", err)
			}
			stmt, err = tx.PrepareContext(ctx, `UPDATE events SET path = $1, raw_path = $2, excluded = $3 WHERE id = $4 AND timestamp = $5`)
			if err != nil {
				tx.Rollback()
				return rep, fmt.Errorf("prepare: %w", err)
			}
		}

		for _, r := range batch {
			rep.scanned++

			sourcePath := r.path
			if r.rawPath != nil {
				sourcePath = *r.rawPath
			}

			stored, raw, excluded := normalizeToday(rules, site.AutoGroupDynamicPaths, learned, site.AllowedQueryParams, site.CollectPagePaths, sourcePath)

			// * PULSE-128 adversarial review finding #3: comparing `stored` alone treated a row as
			// * "already matches" whenever the resulting STORED path happened to be unchanged, even
			// * when raw_path or excluded disagreed with what today's normalisation would write —
			// * e.g. a row whose path already reads "/sites/:id" but whose raw_path is stale (or
			// * nil when it should carry the pre-grouping path, or vice versa), or a row that today
			// * would be excluded but is currently stored non-excluded. All three columns the write
			// * below can change must agree before a row counts as already normalised.
			if stored == r.path && rawPathEqual(raw, r.rawPath) && excluded == r.excluded {
				continue // * already matches — nothing to report or rewrite for this row.
			}
			rep.differing++

			if !apply {
				continue
			}
			if _, err := stmt.ExecContext(ctx, stored, raw, excluded, r.id, r.timestamp); err != nil {
				rep.failed++
				rep.differing--
				slog.Error("renormalize-legacy-paths: row write failed", "error", err, "siteID", site.ID)
			}
		}

		if apply {
			stmt.Close()
			if err := tx.Commit(); err != nil {
				return rep, fmt.Errorf("commit: %w", err)
			}
		}

		last := batch[len(batch)-1]
		lastTimestamp, lastID, haveCursor = last.timestamp, last.id, true

		if len(batch) < batchSize {
			break
		}
		time.Sleep(50 * time.Millisecond) // * same pacing as pagerules.Reprocessor.Run.
	}

	return rep, nil
}

// normalizeToday reproduces the ENTIRE stored-path pipeline live ingest runs
// (internal/api/events.go), starting from a raw source path that may still carry an unstripped
// "?query" — the one shape today's live ingest never sees, because it always starts from a freshly
// parsed request URL. url.Parse handles a bare "/path?query" reference just as well as a full URL.
//
// collectPagePaths mirrors internal/api/events.go ~970 EXACTLY: the collect_page_paths gate runs
// BEFORE page rules, not after. Live ingest computes cleanPath first (query-param filtering still
// applies) and only THEN overwrites storedPath with the literal placeholder "/" when the site has
// path collection off — so an exclude rule matching "/" must still fire for such a site, and a
// group/keep rule matching "/" must still apply. Gating AFTER ApplyRules instead (as this tool did
// until PULSE-128's adversarial review caught it) would run every rule against the real cleanPath
// and only discard the result afterwards, which can pick a different rule than live ingest did — or
// none at all, if the only matching rule targets "/" specifically.
func normalizeToday(rules []pagerules.Rule, autoGroup bool, learned []pagerules.LearnedDynamicParent, allowedQueryParams []string, collectPagePaths bool, sourcePath string) (stored string, raw *string, excluded bool) {
	u, err := url.Parse(sourcePath)
	if err != nil {
		// * Unparsable: treat the whole string as a bare path with no query, same fallback
		// * ingestnorm.URLPath(nil) gives at ingest.
		u = &url.URL{Path: sourcePath}
	}
	canonicalPath := ingestnorm.URLPath(u)
	cleanPath := ingestnorm.CleanPath(canonicalPath, u.Query(), allowedQueryParams)

	storedPath := cleanPath
	if !collectPagePaths {
		storedPath = "/"
	}
	return pagerules.ApplyRules(rules, autoGroup, learned, storedPath)
}
