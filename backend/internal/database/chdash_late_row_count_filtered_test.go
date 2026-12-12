package database_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-291 part B (pulse-backend#1005) — chdash.Client.LateRowCountFiltered against a real
// ClickHouse connection. chLoadSiteFixture (chdash_test_helper_test.go) never copies created_at
// (no pre-existing equivalence test reads it), so these insert their own minimal rows directly —
// the column this file's whole point is to exercise.
// ══════════════════════════════════════════════════════════════════════════════════════════════

// chLateRowCols is the minimal pulse.events column set LateRowCount{,Filtered} actually read:
// site_id/timestamp (the range), created_at (the late-row cutoff), _deleted (FINAL-equivalent
// filtering), excluded/cerberus_verdict_id (PULSE-291 review finding 2's own population guard,
// pulse-backend#1005), plus utm_medium so a filter has something real to discriminate on. Every
// other column takes ClickHouse's own NULL/empty default.
const chLateRowCols = `id, site_id, session_id, event_name, path, device_type, timestamp, created_at, utm_medium, excluded, cerberus_verdict_id, _version, _deleted`

// chInsertLateRow inserts an ordinary (excluded=false, not convicted) late-row fixture — every
// existing call site's row is part of the REAL population LateRowCount{,Filtered} must count,
// which since the finding-2 fix requires `excluded = false` explicitly (a ClickHouse NULL fails
// that comparison exactly like Postgres's identical `excluded = false` does — chdash_hardcases_
// test.go's TestCHDashboardNullExcludedRowDroppedLikePostgres proved this directly), so this
// helper sets it rather than leaving the column at its Nullable default.
func chInsertLateRow(t *testing.T, ch *sql.DB, siteID string, ts, createdAt time.Time, utmMedium string) {
	t.Helper()
	chInsertLateRowWithPopulation(t, ch, siteID, ts, createdAt, utmMedium, false, "")
}

// chInsertLateRowWithPopulation is chInsertLateRow plus explicit excluded/convictedVerdictID
// control, for TestLateRowCountExcludesExcludedAndConvictedRows below. convictedVerdictID == ""
// inserts a ClickHouse NULL (not convicted) — any non-empty UUID string marks the row convicted.
func chInsertLateRowWithPopulation(t *testing.T, ch *sql.DB, siteID string, ts, createdAt time.Time, utmMedium string, excluded bool, convictedVerdictID string) {
	t.Helper()
	var medium, verdict any
	if utmMedium != "" {
		medium = utmMedium
	}
	if convictedVerdictID != "" {
		verdict = convictedVerdictID
	}
	session := uuid.New().String()
	if _, err := ch.ExecContext(context.Background(),
		`INSERT INTO pulse.events (`+chLateRowCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.New().String(), siteID, session, "pageview", "/", "desktop",
		ts, createdAt, medium, excluded, verdict, uint64(1), uint8(0),
	); err != nil {
		t.Fatalf("chInsertLateRowWithPopulation: %v", err)
	}
	// A convicted row's session is held (invariant H): since Phase 4 §4A.15 the hold is the only
	// conviction record a ClickHouse read filters on.
	if convictedVerdictID != "" {
		if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.conviction_holds
			(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, ?, ?, ?, ?, ?, 1, 0)`,
			siteID, session, convictedVerdictID, ts, ts, ts); err != nil {
			t.Fatalf("chInsertLateRowWithPopulation: hold: %v", err)
		}
	}
}

func TestLateRowCountFilteredWithNoFilterMatchesLateRowCount(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	ctx := context.Background()
	siteID := uuid.New().String()

	base := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	start, end := base.Add(-time.Hour), base.Add(time.Hour)
	since := base.Add(-10 * time.Minute)

	// Three rows created AFTER since (late), one created BEFORE (not late) — mixed utm_medium.
	chInsertLateRow(t, ch, siteID, base, since.Add(time.Minute), "email")
	chInsertLateRow(t, ch, siteID, base.Add(time.Minute), since.Add(2*time.Minute), "cpc")
	chInsertLateRow(t, ch, siteID, base.Add(2*time.Minute), since.Add(3*time.Minute), "")
	chInsertLateRow(t, ch, siteID, base.Add(3*time.Minute), since.Add(-time.Minute), "email") // not late

	gotFiltered, err := cc.LateRowCountFiltered(ctx, siteID, start, end, since, "", nil, nil)
	if err != nil {
		t.Fatalf("LateRowCountFiltered: %v", err)
	}
	gotUnfiltered, err := cc.LateRowCount(ctx, siteID, start, end, since)
	if err != nil {
		t.Fatalf("LateRowCount: %v", err)
	}
	if gotFiltered != 3 {
		t.Errorf("LateRowCountFiltered(no filter) = %d, want 3 (the three rows created after since)", gotFiltered)
	}
	if gotFiltered != gotUnfiltered {
		t.Errorf("LateRowCountFiltered(no filter) = %d, LateRowCount = %d — an empty filter fragment must reproduce LateRowCount's own query byte for byte", gotFiltered, gotUnfiltered)
	}
}

func TestLateRowCountFilteredAppliesTheFilter(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	ctx := context.Background()
	siteID := uuid.New().String()

	base := time.Date(2026, 10, 5, 13, 0, 0, 0, time.UTC)
	start, end := base.Add(-time.Hour), base.Add(time.Hour)
	since := base.Add(-10 * time.Minute)

	// All three rows are late; only one carries utm_medium=email.
	chInsertLateRow(t, ch, siteID, base, since.Add(time.Minute), "email")
	chInsertLateRow(t, ch, siteID, base.Add(time.Minute), since.Add(2*time.Minute), "cpc")
	chInsertLateRow(t, ch, siteID, base.Add(2*time.Minute), since.Add(3*time.Minute), "organic")

	filters := []database.DimensionFilter{{Dimension: "utm_medium", Operator: "is", Values: []string{"email"}}}
	where, args, _, err := chfilter.Compile(filters, "")
	if err != nil {
		t.Fatalf("chfilter.Compile: %v", err)
	}

	got, err := cc.LateRowCountFiltered(ctx, siteID, start, end, since, where, args, nil)
	if err != nil {
		t.Fatalf("LateRowCountFiltered: %v", err)
	}
	if got != 1 {
		t.Errorf("LateRowCountFiltered(utm_medium=email) = %d, want 1 (only the matching row, never the unfiltered 3)", got)
	}

	unfiltered, err := cc.LateRowCount(ctx, siteID, start, end, since)
	if err != nil {
		t.Fatalf("LateRowCount: %v", err)
	}
	if unfiltered != 3 {
		t.Fatalf("test fixture sanity: LateRowCount (unfiltered) = %d, want 3", unfiltered)
	}
	if got >= unfiltered {
		t.Errorf("filtered count (%d) must be strictly less than unfiltered (%d) — the whole point of this surface", got, unfiltered)
	}
}

// TestLateRowCountExcludesExcludedAndConvictedRows is the PULSE-291 review finding 2 regression
// pin (blocker, pulse-backend#1005): LateRowCount/LateRowCountFiltered must apply the SAME
// `excluded = false AND cerberus_verdict_id IS NULL` population guard every real dashboard
// statement uses, or a late-arriving excluded/convicted row inflates the ceiling
// shadowDiffWithinMagnitude bounds a real diff's magnitude by, without being able to explain any
// of that diff. Three late rows: one ordinary (must count), one excluded=true (must not), one
// convicted (cerberus_verdict_id set, must not) — both LateRowCount and LateRowCountFiltered
// (unfiltered) must report exactly 1, never 3.
func TestLateRowCountExcludesExcludedAndConvictedRows(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	ctx := context.Background()
	siteID := uuid.New().String()

	base := time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC)
	start, end := base.Add(-time.Hour), base.Add(time.Hour)
	since := base.Add(-10 * time.Minute)

	// The one row that belongs in the real population: late, not excluded, not convicted.
	chInsertLateRowWithPopulation(t, ch, siteID, base, since.Add(time.Minute), "", false, "")
	// Late, but excluded (test-traffic rule fired synchronously at ingest, or retroactive page-rule
	// reprocessing) — must never count, even though it landed inside the margin window.
	chInsertLateRowWithPopulation(t, ch, siteID, base.Add(time.Minute), since.Add(2*time.Minute), "", true, "")
	// Late, but convicted (Cerberus verdict) — must never count either.
	chInsertLateRowWithPopulation(t, ch, siteID, base.Add(2*time.Minute), since.Add(3*time.Minute), "", false, uuid.New().String())

	gotUnfiltered, err := cc.LateRowCount(ctx, siteID, start, end, since)
	if err != nil {
		t.Fatalf("LateRowCount: %v", err)
	}
	if gotUnfiltered != 1 {
		t.Errorf("LateRowCount = %d, want 1 (the excluded and convicted late rows must never count — they explain nothing about a real ClickHouse-vs-Postgres diff, which never sees them either)", gotUnfiltered)
	}

	gotFiltered, err := cc.LateRowCountFiltered(ctx, siteID, start, end, since, "", nil, nil)
	if err != nil {
		t.Fatalf("LateRowCountFiltered: %v", err)
	}
	if gotFiltered != 1 {
		t.Errorf("LateRowCountFiltered(no filter) = %d, want 1 — must apply the identical excluded/cerberus_verdict_id guard LateRowCount does", gotFiltered)
	}
}
