package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Round-6 decision B (10-09-2026): the visits list shows the most RECENT
// page, read oldest → newest.
//
// 🔴 THE POINT OF THIS TEST IS THAT ONE ORDER IS NOT ENOUGH. Two different
// orderings have to hold at once, and each of the two single-order
// implementations passes half of it:
//
//   - plain DESC  (what shipped before) — page 1 is right, the rows read backwards
//   - plain ASC   (the one-word "fix")  — the rows read right, page 1 is the OLDEST
//
// So the assertions below check WHICH visits land on page 1 *and* the direction
// they are returned in, and either mutation reddens it. Self-skips without
// TEST_DATABASE_URL, like every other DB test here. MUST be listed in
// .woodpecker/test.yml's anchored -run allowlist or CI never runs it —
// ./scripts/check-ci-test-selection.sh enforces that.
func TestListVisitorVisitsReturnsNewestPageOldestFirst(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// 24 visits for ONE visitor, one session each, on 24 consecutive days.
	// 24 > VISITS_PAGE_SIZE (20) on purpose: below the page size every ordering
	// looks identical, which is exactly why the original report — a screenshot
	// of a SEVEN-visit visitor — could not tell them apart.
	const nVisits = 24
	const pageSize = 20
	visitorID := strings.ReplaceAll(uuid.New().String(), "-", "")[:32]

	// 🔴 ANCHORED TO THE CURRENT MONTH, AND ONE HOUR APART — NOT A FIXED DATE.
	//
	// `events` is partitioned by month and the partitions are created relative to
	// CURRENT_DATE (migrations 037/063 make this month and the next). A hardcoded
	// 2026-08-01 passed on my machine, whose pulse_test still had an August
	// partition from earlier use, and failed on CI's freshly migrated database
	// with `no partition of relation "events" found for row` — the local database
	// being RICHER than CI's is what hid it.
	//
	// Hours rather than days keeps all 24 inside one partition, and inside one
	// calendar month, which is also the truth of the data: a visitor key cannot
	// span two months, because visitor_id rotates per site-local month.
	now := time.Now().UTC()
	base := time.Date(now.Year(), now.Month(), 1, 0, 30, 0, 0, time.UTC)

	// 🔴 AND THE PARTITION HAS TO BE ASKED FOR. On a freshly migrated database
	// `events` is a partitioned table with ZERO partitions — measured: the
	// migrations define create_monthly_partition() but never call it, and the
	// caller is the running server's partition manager, which CI does not start.
	// So every event-inserting test here creates the month it writes into (the
	// funnels/ledger tests are the precedent). months_ahead = 0 is this month,
	// which is where `base` above points.
	if _, err := c.getDB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("create events partition for the current month: %v", err)
	}

	for day := 0; day < nVisits; day++ {
		_, err := c.getDB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
			VALUES ($1, $2, $3, $4, 'pageview', '/', 'desktop', $5)`,
			uuid.New().String(), site.ID,
			strings.ReplaceAll(uuid.New().String(), "-", "")[:32],
			visitorID,
			base.Add(time.Duration(day)*time.Hour),
		)
		if err != nil {
			t.Fatalf("seed visit day %d: %v", day, err)
		}
	}

	start := base.Add(-time.Hour)
	end := base.Add(time.Duration(nVisits+1) * time.Hour)

	// ── page 1 ──────────────────────────────────────────────────────────
	rows, total, err := c.ListVisitorVisits(ctx, site.ID, "UTC", visitorID, start, end, 1, pageSize)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if total != nVisits {
		t.Fatalf("total must be the pre-LIMIT count: want %d, got %d", nVisits, total)
	}
	if len(rows) != pageSize {
		t.Fatalf("page 1 must be full: want %d rows, got %d", pageSize, len(rows))
	}

	// SELECTION is DESC: page 1 holds the NEWEST 20, i.e. days 4..23 (0-indexed).
	// Under plain ASC this row would be day 0 — the first half of the mutation test.
	wantFirst := base.Add(time.Duration(nVisits-pageSize) * time.Hour) // the 5th visit
	if !rows[0].StartedAt.UTC().Equal(wantFirst.UTC()) {
		t.Fatalf("page 1 must hold the NEWEST %d visits, so its first row is %s (plain ASC would give %s); got %s",
			pageSize, wantFirst.Format(time.RFC3339), base.Format(time.RFC3339),
			rows[0].StartedAt.UTC().Format(time.RFC3339))
	}

	// DISPLAY is ASC: the last row of page 1 is the most recent visit of all.
	// Under plain DESC this row would be day 4 — the other half.
	wantLast := base.Add(time.Duration(nVisits-1) * time.Hour) // the newest visit
	if !rows[len(rows)-1].StartedAt.UTC().Equal(wantLast.UTC()) {
		t.Fatalf("page 1 must READ oldest→newest, so its last row is the newest visit %s (plain DESC would give %s); got %s",
			wantLast.Format(time.RFC3339), wantFirst.Format(time.RFC3339),
			rows[len(rows)-1].StartedAt.UTC().Format(time.RFC3339))
	}

	// Monotonically ascending throughout — not just at the ends.
	for i := 1; i < len(rows); i++ {
		if rows[i].StartedAt.Before(rows[i-1].StartedAt) {
			t.Fatalf("row %d (%s) is older than row %d (%s): the page must ascend",
				i, rows[i].StartedAt.UTC().Format(time.RFC3339),
				i-1, rows[i-1].StartedAt.UTC().Format(time.RFC3339))
		}
	}

	// ── page 2 ──────────────────────────────────────────────────────────
	// "Page 2 still means older" is the property that makes B preferable to
	// landing on the last page: paging keeps its ordinary meaning.
	older, total2, err := c.ListVisitorVisits(ctx, site.ID, "UTC", visitorID, start, end, 2, pageSize)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if total2 != nVisits {
		t.Fatalf("page 2 total: want %d, got %d", nVisits, total2)
	}
	if len(older) != nVisits-pageSize {
		t.Fatalf("page 2 must hold the remainder: want %d rows, got %d", nVisits-pageSize, len(older))
	}
	if !older[0].StartedAt.UTC().Equal(base.UTC()) {
		t.Fatalf("page 2 must start at the OLDEST visit %s, got %s",
			base.Format(time.RFC3339), older[0].StartedAt.UTC().Format(time.RFC3339))
	}
	if !older[len(older)-1].StartedAt.Before(rows[0].StartedAt) {
		t.Fatalf("every visit on page 2 must be older than every visit on page 1: page 2 ends %s, page 1 starts %s",
			older[len(older)-1].StartedAt.UTC().Format(time.RFC3339),
			rows[0].StartedAt.UTC().Format(time.RFC3339))
	}
}
