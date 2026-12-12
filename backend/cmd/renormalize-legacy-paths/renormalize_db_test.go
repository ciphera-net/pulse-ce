package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// DB-backed tests for renormalizeSite; self-skip without TEST_DATABASE_URL (dbtesting.OpenDB).
// Wired into CI at .woodpecker/test.yml's integration step, same as cmd/cerberus-backfill-* —
// this package has no -run allowlist, so every test here is expected to run.

func ensurePartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

// insertLegacyEvent seeds one event row with EXPLICIT path/raw_path/excluded — the shape this
// tool exists to repair, which is why (unlike dbtesting's own insertPageview helpers elsewhere)
// this does not simply store a clean path and let ingest-shaped defaults apply.
func insertLegacyEvent(t *testing.T, c *database.Client, siteID, path string, rawPath *string, excluded bool, ts time.Time) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, raw_path, excluded, device_type, browser, timestamp)
		VALUES ($1, $2, $3, 'pageview', $4, $5, $6, 'desktop', 'Firefox', $7)`,
		id, siteID, uuid.New().String(), path, rawPath, excluded, ts,
	)
	if err != nil {
		t.Fatalf("insert legacy event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	return id
}

// seedIdenticalLegacyEvents bulk-inserts `n` pageview rows for siteID, all sharing the exact same
// timestamp, in as few round trips as practical — a single-row-at-a-time Exec loop for
// batchSize-plus-scale counts would make this test slow enough to avoid writing. Every row is
// already-clean ("/pricing", no raw_path, not excluded), so it exists purely to exercise the
// PAGINATION path, not the normalisation decision.
func seedIdenticalLegacyEvents(t *testing.T, c *database.Client, siteID string, ts time.Time, n int) {
	t.Helper()
	const chunk = 500
	for start := 0; start < n; start += chunk {
		end := start + chunk
		if end > n {
			end = n
		}
		var sb strings.Builder
		sb.WriteString(`INSERT INTO events (id, site_id, session_id, event_name, path, excluded, device_type, browser, timestamp) VALUES `)
		args := make([]interface{}, 0, (end-start)*6)
		ids := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			if i > start {
				sb.WriteString(", ")
			}
			base := len(args)
			fmt.Fprintf(&sb, "($%d, $%d, $%d, 'pageview', $%d, $%d, 'desktop', 'Firefox', $%d)",
				base+1, base+2, base+3, base+4, base+5, base+6)
			id := uuid.New().String()
			ids = append(ids, id)
			args = append(args, id, siteID, uuid.New().String(), "/pricing", false, ts)
		}
		if _, err := c.DB().Exec(sb.String(), args...); err != nil {
			t.Fatalf("bulk insert legacy events [%d:%d]: %v", start, end, err)
		}
		batchIDs := ids
		t.Cleanup(func() {
			ph := make([]string, len(batchIDs))
			cleanupArgs := make([]interface{}, len(batchIDs))
			for i, id := range batchIDs {
				ph[i] = fmt.Sprintf("$%d", i+1)
				cleanupArgs[i] = id
			}
			_, _ = c.DB().Exec(`DELETE FROM events WHERE id IN (`+strings.Join(ph, ",")+`)`, cleanupArgs...)
		})
	}
}

// TestRenormalizeSiteAppliesCollectPagePathsGateBeforeRules pins PULSE-128 adversarial review
// finding #2 end to end through renormalizeSite (not just the pure-function normalizeToday unit
// tests in main_test.go): a site with collect_page_paths OFF must still have an exclude rule
// matching "/" fire against a legacy row, exactly as live ingest (internal/api/events.go ~970)
// would have stored it, and must NOT be excluded by a rule that only matches the real path.
func TestRenormalizeSiteAppliesCollectPagePathsGateBeforeRules(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	if _, err := c.DB().Exec(
		`UPDATE sites SET collect_page_paths = false, page_rules = $1 WHERE id = $2`,
		`[{"type":"exclude","pattern":"/"}]`, site.ID,
	); err != nil {
		t.Fatalf("disable collect_page_paths: %v", err)
	}

	now := time.Now().UTC()
	// * A legacy row that predates collect_page_paths=false ever being applied at ingest — its
	// * stored path is still the real path, not yet collapsed to "/".
	eventID := insertLegacyEvent(t, c, site.ID, "/checkout/secret-order-42", nil, false, now)

	full, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}

	rep, err := renormalizeSite(ctx, c, full, true)
	if err != nil {
		t.Fatalf("renormalizeSite: %v", err)
	}
	if rep.differing != 1 || rep.failed != 0 {
		t.Fatalf("rep = %+v, want exactly 1 rewritten row", rep)
	}

	var path string
	var excluded bool
	if err := c.DB().QueryRow(`SELECT path, excluded FROM events WHERE id = $1`, eventID).Scan(&path, &excluded); err != nil {
		t.Fatalf("read event: %v", err)
	}
	if !excluded {
		t.Errorf("excluded = false, want true — the \"/\" exclude rule must fire once collect_page_paths is off, the same as live ingest")
	}
	if path != "/" {
		t.Errorf("path = %q, want \"/\" (the generic placeholder collect_page_paths=false stores)", path)
	}
}

// TestRenormalizeSiteDetectsRawPathAndExcludedDrift pins PULSE-128 adversarial review finding #3:
// a row whose STORED PATH already happens to equal what today's normalisation would write, but
// whose raw_path or excluded column does not, must still be reported and rewritten. The old
// `if stored == r.path { continue }` check only ever compared the stored path and silently left
// such rows drifted forever.
func TestRenormalizeSiteDetectsRawPathAndExcludedDrift(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	// * No page rules, autoGroup left at its column default (true) — irrelevant here, "/pricing"
	// * is never shape-grouped either way. Today's normalisation of "/pricing" is unambiguous:
	// * stored="/pricing", raw=nil, excluded=false.
	now := time.Now().UTC()

	// * A raw_path that DUPLICATES the stored path: since renormalizeSite's own sourcePath is
	// * COALESCE(raw_path, path), a raw_path pointing somewhere else entirely would itself change
	// * the recomputed stored path — which would make the OLD buggy `stored == r.path` comparison
	// * catch this row by accident, for the wrong reason, and prove nothing about the fix. Making
	// * raw_path equal path in isolation (a real corruption shape: "nothing was grouped" should be
	// * raw_path=nil, not a copy of path) reproduces exactly what finding #3 describes: the
	// * recomputed STORED path is identical either way, and only comparing raw_path itself
	// * catches the drift.
	stalePath := "/pricing"
	rawDriftID := insertLegacyEvent(t, c, site.ID, "/pricing", &stalePath, false, now)
	excludedDriftID := insertLegacyEvent(t, c, site.ID, "/pricing", nil, true, now)
	alreadyCleanID := insertLegacyEvent(t, c, site.ID, "/pricing", nil, false, now)

	full, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}

	// * Report mode first: both drifted rows must be COUNTED even though neither one's stored
	// * `path` column differs from what normalization would write.
	rep, err := renormalizeSite(ctx, c, full, false)
	if err != nil {
		t.Fatalf("renormalizeSite (report): %v", err)
	}
	if rep.differing != 2 {
		t.Fatalf("differing = %d, want 2 (raw_path drift + excluded drift), scanned=%d", rep.differing, rep.scanned)
	}

	// * Nothing written in report mode.
	var excluded bool
	var rawPath *string
	if err := c.DB().QueryRow(`SELECT excluded, raw_path FROM events WHERE id = $1`, excludedDriftID).Scan(&excluded, &rawPath); err != nil {
		t.Fatalf("read excludedDrift after report mode: %v", err)
	}
	if !excluded {
		t.Fatalf("report mode must not write anything: excluded flipped to %v", excluded)
	}

	// * Apply mode: both drifted rows must be corrected; the already-clean row must be untouched.
	rep, err = renormalizeSite(ctx, c, full, true)
	if err != nil {
		t.Fatalf("renormalizeSite (apply): %v", err)
	}
	if rep.differing != 2 || rep.failed != 0 {
		t.Fatalf("apply rep = %+v, want 2 rewritten, 0 failed", rep)
	}

	if err := c.DB().QueryRow(`SELECT raw_path FROM events WHERE id = $1`, rawDriftID).Scan(&rawPath); err != nil {
		t.Fatalf("read rawDrift: %v", err)
	}
	if rawPath != nil {
		t.Errorf("raw_path = %q after apply, want nil", *rawPath)
	}
	if err := c.DB().QueryRow(`SELECT excluded FROM events WHERE id = $1`, excludedDriftID).Scan(&excluded); err != nil {
		t.Fatalf("read excludedDrift: %v", err)
	}
	if excluded {
		t.Errorf("excluded = true after apply, want false")
	}
	// * The already-clean row was never "differing", so touching it is not itself a failure the
	// * assertions above would catch — read it back explicitly to prove it, byte for byte.
	var cleanPath string
	if err := c.DB().QueryRow(`SELECT path, raw_path, excluded FROM events WHERE id = $1`, alreadyCleanID).Scan(&cleanPath, &rawPath, &excluded); err != nil {
		t.Fatalf("read alreadyClean: %v", err)
	}
	if cleanPath != "/pricing" || rawPath != nil || excluded {
		t.Errorf("already-clean row changed: path=%q raw_path=%v excluded=%v", cleanPath, rawPath, excluded)
	}
}

// TestRenormalizeSiteKeysetPaginationHandlesTiedTimestamps pins PULSE-128 adversarial review
// finding #8: pagination keys on (timestamp, id), not timestamp alone. Every row here shares the
// EXACT same timestamp and there are more of them than one batch (batchSize), so the boundary
// between the first and second page falls inside a run of tied timestamps. A cursor that resumed
// on `timestamp > $lastTimestamp` alone (forgetting the id tie-break) would find ZERO rows on the
// second query — every remaining row shares that exact timestamp — and silently drop the rest of
// the site's events for the rest of this run, forever, since nothing would remain to page through.
func TestRenormalizeSiteKeysetPaginationHandlesTiedTimestamps(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	const total = batchSize + 50 // * forces at least two pages, ALL sharing one timestamp.
	same := time.Now().UTC()
	seedIdenticalLegacyEvents(t, c, site.ID, same, total)

	full, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}

	rep, err := renormalizeSite(ctx, c, full, false)
	if err != nil {
		t.Fatalf("renormalizeSite: %v", err)
	}
	if rep.scanned != total {
		t.Fatalf("scanned = %d, want %d — a tied-timestamp page boundary must not skip rows", rep.scanned, total)
	}
	// * Every seeded row is already-clean ("/pricing", no rules, no rawPath, not excluded), so
	// * nothing should be reported as differing — this also proves no row was visited TWICE
	// * (which would still leave `scanned` correct by coincidence in this all-clean fixture but
	// * is worth pinning: a duplicate visit of an already-clean row still counts as scanned once
	// * per visit, so an inflated `scanned` above already rules it out).
	if rep.differing != 0 {
		t.Fatalf("differing = %d, want 0 (every seeded row is already clean)", rep.differing)
	}
}
