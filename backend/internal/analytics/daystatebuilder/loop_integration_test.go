package daystatebuilder_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
)

// ══════════════════════════════════════════════════════════════════════════════════
// Scheduler ↔ Builder integration (PULSE-260). These tests drive the REAL BuildPlan
// (candidateDaysForTier + FetchDayStatuses + IsStale, scheduler.go/candidates.go/
// staleness.go) against ds966-clickhouse, feeding its output straight into the REAL
// daystate.Builder.BuildChunk — not fakes, as scheduler_test.go's own unit tests use.
// The per-day BUILD CORRECTNESS oracle (built state == chdash's raw-ClickHouse answer)
// is already exhaustively proven in internal/analytics/daystate's own equivalence suite
// (build_merge_equivalence_test.go); re-deriving that here would duplicate already-proven
// work. What THIS suite proves is the layer above it: that a real (site, day) becomes
// non-stale after a real build, that a real ds_dirty marker (as pulse-cdc would write
// one) makes it stale again once the debounce window passes, that a stored tz/def_hash
// mismatch is caught without any debounce at all, and that the open-day cadence floor
// re-touches an unchanged day on schedule.
// ══════════════════════════════════════════════════════════════════════════════════

// dsIntegrationEventsSchemaSQL mirrors internal/analytics/daystate's own
// dsEventsSchemaSQL (daystate_test_helper_test.go) — reproduced, not imported, for the
// same reason that file gives for not importing internal/cdc's: this is a _test.go file
// in a different package, and the real one is unexported.
const dsIntegrationEventsSchemaSQL = `
CREATE TABLE IF NOT EXISTS events
(
    id                   UUID,
    site_id              UUID,
    session_id           String,
    event_name           String,
    path                 String,
    referrer             Nullable(String),
    country              Nullable(String),
    city                 Nullable(String),
    region               Nullable(String),
    device_type          String,
    screen_resolution    Nullable(String),
    browser              Nullable(String),
    os                   Nullable(String),
    timestamp            DateTime64(6, 'UTC'),
    created_at           Nullable(DateTime64(6, 'UTC')),
    utm_source           Nullable(String),
    utm_medium           Nullable(String),
    utm_campaign         Nullable(String),
    utm_term             Nullable(String),
    utm_content          Nullable(String),
    properties           Nullable(String),
    duration             Nullable(Float64),
    language             Nullable(String),
    timezone             Nullable(String),
    scroll_depth         Nullable(Int16),
    visible_duration     Nullable(Float64),
    raw_referrer         Nullable(String),
    raw_path             Nullable(String),
    excluded             Nullable(Bool),
    revenue              Nullable(Decimal(12, 4)),
    is_datacenter        Nullable(Bool),
    cerberus_verdict_id  Nullable(UUID),
    human_signals        Nullable(Int16),
    visitor_id           Nullable(String),
    engaged_duration     Nullable(Float64),
    _version             UInt64,
    _deleted             UInt8
)
ENGINE = ReplacingMergeTree(_version, _deleted)
PARTITION BY toYYYYMM(timestamp)
ORDER BY (site_id, timestamp, id)`

// chIntegrationDB is chTestDB plus the events schema the scheduler's candidates.go
// (EstimateRowCount reads pulse.events) and the real daystate.Builder.BuildChunk both need, and the
// pre-cut watermark's table (internal/cdc/precut): this suite loads its rows the pre-cut way, with
// WAL-LSN versions and markers, and builds at that watermark (setWatermark, Loop.PreCutWatermark).
// retention_test.go's own chTestDB only needs the minimal events shape, since nothing there builds.
func chIntegrationDB(t *testing.T) *sql.DB {
	t.Helper()
	db := chTestDB(t) // applies daystate's schema + the minimal events table
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, dsIntegrationEventsSchemaSQL); err != nil {
		t.Fatalf("chIntegrationDB: full events schema: %v", err)
	}
	if err := precut.ApplySchema(ctx, db); err != nil {
		t.Fatalf("chIntegrationDB: %v", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS conviction_holds
(
    site_id     UUID,
    session_id  String,
    verdict_id  UUID,
    first_at    DateTime64(6, 'UTC'),
    last_at     DateTime64(6, 'UTC'),
    held_since  DateTime64(6, 'UTC'),
    _version    UInt64,
    _deleted    UInt8
)
ENGINE = ReplacingMergeTree(_version, _deleted)
ORDER BY (site_id, session_id)`); err != nil {
		t.Fatalf("conviction_holds schema: %v", err)
	}
	return db
}

func seedPageviews(t *testing.T, db *sql.DB, siteID string, day time.Time, n int) {
	t.Helper()
	ctx := context.Background()
	// excluded is a Nullable(Bool) in the real schema and build_sql.go's own scan filters
	// WHERE excluded = false — a Nullable column left unset defaults to NULL, and
	// `NULL = false` is NULL (neither true nor false) in SQL's three-valued logic, so an
	// omitted `excluded` would silently filter every seeded row out of the build. It
	// must be bound explicitly.
	const cols = `id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted`
	insertSQL := fmt.Sprintf(`INSERT INTO events (%s) VALUES (?,?,?,?,?,?,?,?,?,?)`, cols)
	base := time.Date(day.Year(), day.Month(), day.Day(), 10, 0, 0, 0, time.UTC)
	ver := uint64(time.Now().UnixNano())
	for i := 0; i < n; i++ {
		if _, err := db.ExecContext(ctx, insertSQL,
			uuid.New().String(), siteID, fmt.Sprintf("session-%d", i), "pageview", "/", "desktop",
			base.Add(time.Duration(i)*time.Second), false, ver+uint64(i), uint8(0),
		); err != nil {
			t.Fatalf("seedPageviews: row %d: %v", i, err)
		}
	}
}

// setWatermark stamps the pre-cut watermark comfortably ahead of now — mirrors
// daystate_test_helper_test.go's own dsSetWatermark exactly, same justification: this
// suite builds and reads within milliseconds of seeding.
func setWatermark(t *testing.T, db *sql.DB, lsn uint64) {
	t.Helper()
	if err := precut.StampAhead(context.Background(), db, lsn); err != nil {
		t.Fatalf("setWatermark: %v", err)
	}
}

// insertDirtyMarker writes a ds_dirty row exactly as internal/cdc's WriteDirtyMarkers
// would, for the 15-minute UTC bucket containing ts.
// waitPastUTCMidnight sleeps until just after the next UTC midnight when it is closer than margin, so a test whose
// "today" must hold from start to finish cannot straddle two days.
func waitPastUTCMidnight(t *testing.T, margin time.Duration) {
	t.Helper()
	now := time.Now().UTC()
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	if d := next.Sub(now); d < margin {
		t.Logf("%s to UTC midnight: waiting for the new day", d.Round(time.Second))
		time.Sleep(d + time.Second)
	}
}

func insertDirtyMarker(t *testing.T, db *sql.DB, siteID string, ts time.Time, lsn uint64) {
	t.Helper()
	bucket := ts.UTC().Truncate(15 * time.Minute)
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO ds_dirty (site_id, bucket, lsn) VALUES ({site_id:UUID}, {bucket:DateTime('UTC')}, {lsn:UInt64})`,
		chdriver.Named("site_id", siteID), chdriver.Named("bucket", bucket), chdriver.Named("lsn", lsn)); err != nil {
		t.Fatalf("insertDirtyMarker: %v", err)
	}
}

// deps builds a Deps wired to the REAL scheduler/builder functions against ch, with a
// clock callers can move by assigning *clock directly (no real sleeping).
func integrationDeps(ch *sql.DB, sites []daystatebuilder.SiteSchedulingInput, clock *time.Time, openDayEnabled bool) daystatebuilder.Deps {
	return daystatebuilder.Deps{
		Sites: sites, Now: func() time.Time { return *clock }, OpenDayEnabled: openDayEnabled,
		Params:    daystatebuilder.SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		RowBudget: 0,
		StatusFn: func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]daystatebuilder.DayStatus, error) {
			return daystatebuilder.FetchDayStatuses(ctx, ch, siteID, days, loc, now)
		},
		EstimateFn: func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) {
			return daystate.EstimateRowCount(ctx, ch, siteID, s, e)
		},
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) {
			return precut.Watermark(ctx, ch)
		},
	}
}

func TestIntegration_SchedulerAndBuilder(t *testing.T) {
	ch := chIntegrationDB(t)
	siteID := uuid.New().String()
	builder := daystate.NewBuilder(ch)
	ctx := context.Background()

	// The steps below move the injected clock 151 s ahead while the builder stamps built_at with the real time, so
	// the open day this asserts on must not become yesterday mid-test (a run that reached 23:59:59 UTC failed "today's
	// reason after the marker", 09-11-2026). Within 3 minutes of UTC midnight, wait for the new day first.
	waitPastUTCMidnight(t, 3*time.Minute)
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	const eventCount = 25

	seedPageviews(t, ch, siteID, today, eventCount)
	setWatermark(t, ch, 1000)

	clock := now
	sites := []daystatebuilder.SiteSchedulingInput{{SiteID: siteID, TZ: "UTC", RecentlyViewed: true}}

	// ── Step 1: first-ever sweep. Every day (today, yesterday, every recent-closed and
	// backfill day) has NO ds_meta row, so every tier has stale work for this site —
	// TierOpenDay must win (recently viewed + flag on, earliest in priority order).
	plan, err := daystatebuilder.BuildPlan(ctx, integrationDeps(ch, sites, &clock, true))
	if err != nil {
		t.Fatalf("BuildPlan (initial): %v", err)
	}
	if plan == nil {
		t.Fatal("expected a plan: no ds_meta exists anywhere for this brand-new site")
	}
	if plan.Tier != daystatebuilder.TierOpenDay {
		t.Fatalf("tier = %s, want open_day (recently viewed, flag on, nothing built yet)", plan.Tier)
	}
	if plan.Reasons[today.Format("2006-01-02")] != daystatebuilder.StaleReasonNoMeta {
		t.Fatalf("today's reason = %q, want no_meta", plan.Reasons[today.Format("2006-01-02")])
	}
	if len(plan.Chunks) != 1 || len(plan.Chunks[0].Days) != 1 || plan.Chunks[0].Tier != daystate.Settling {
		t.Fatalf("expected exactly one 1-day Settling chunk for today, got %+v", plan.Chunks)
	}

	res, err := builder.BuildChunk(ctx, plan.Chunks[0])
	if err != nil {
		t.Fatalf("BuildChunk (today): %v", err)
	}
	if len(res.Days) != 1 || res.Days[0].RowCount != eventCount {
		t.Fatalf("built row_count = %+v, want exactly %d for today", res.Days, eventCount)
	}

	// ── Step 2: immediately re-check. The open day was JUST built (BuiltAt=now via this
	// SAME clock), so it must be fresh — the OpenDayDebounce floor (30 s) has not elapsed and nothing wrote
	// a marker.
	statuses, err := daystatebuilder.FetchDayStatuses(ctx, ch, siteID, []time.Time{today}, time.UTC, clock)
	if err != nil {
		t.Fatalf("FetchDayStatuses (after build): %v", err)
	}
	if len(statuses) != 1 || !statuses[0].Meta.Exists {
		t.Fatalf("expected a meta row for today immediately after building it, got %+v", statuses)
	}
	stale, reason := daystatebuilder.IsStale(statuses[0].Meta, statuses[0].MarkerLSN, "UTC", daystate.DefHash(),
		statuses[0].Settling, true, true, clock)
	if stale {
		t.Fatalf("today reported stale (%s) immediately after being built — the open-day floor should hold", reason)
	}

	builtLSN := statuses[0].Meta.BuiltLSN

	// ── Step 3: a real ds_dirty marker (as pulse-cdc would write one), lsn above
	// built_lsn — but the clock has not moved, so the open-day debounce (OpenDayDebounce, 30 s) must still
	// suppress it.
	insertDirtyMarker(t, ch, siteID, today.Add(2*time.Hour), builtLSN+1)
	statuses, err = daystatebuilder.FetchDayStatuses(ctx, ch, siteID, []time.Time{today}, time.UTC, clock)
	if err != nil {
		t.Fatalf("FetchDayStatuses (marker written, clock unchanged): %v", err)
	}
	if statuses[0].MarkerLSN <= builtLSN {
		t.Fatalf("marker not visible: MarkerLSN=%d, built_lsn=%d", statuses[0].MarkerLSN, builtLSN)
	}
	stale, reason = daystatebuilder.IsStale(statuses[0].Meta, statuses[0].MarkerLSN, "UTC", daystate.DefHash(),
		statuses[0].Settling, true, true, clock)
	if stale {
		t.Fatalf("marker triggered an immediate rebuild inside the open-day debounce (reason=%s) — debounce is not holding", reason)
	}

	// ── Step 4: advance the clock past the open-day debounce (30 s). The SAME marker must
	// now win, via BuildPlan end to end (not just IsStale in isolation).
	clock = clock.Add(61 * time.Second)
	plan, err = daystatebuilder.BuildPlan(ctx, integrationDeps(ch, sites, &clock, true))
	if err != nil {
		t.Fatalf("BuildPlan (after debounce elapses): %v", err)
	}
	if plan == nil || plan.Tier != daystatebuilder.TierOpenDay {
		var gotTier any
		if plan != nil {
			gotTier = plan.Tier
		}
		t.Fatalf("expected TierOpenDay once the marker's debounce window elapsed, got tier=%v (plan=%v)", gotTier, plan)
	}
	if plan.Reasons[today.Format("2006-01-02")] != daystatebuilder.StaleReasonMarker {
		t.Fatalf("today's reason after the marker = %q, want marker", plan.Reasons[today.Format("2006-01-02")])
	}
	if _, err := builder.BuildChunk(ctx, plan.Chunks[0]); err != nil {
		t.Fatalf("BuildChunk (marker-driven rebuild): %v", err)
	}

	// ── Step 5: a TIMEZONE mismatch must be caught with NO debounce at all, even
	// though the day was just rebuilt this instant. Checked directly against the real
	// just-written meta row (ds_meta.tz='UTC') by asking IsStale about a DIFFERENT
	// current timezone — proving the real stored tz value round-trips correctly and the
	// C3 rule bypasses the debounce exactly as staleness_test.go's pure suite asserts.
	statuses, err = daystatebuilder.FetchDayStatuses(ctx, ch, siteID, []time.Time{today}, time.UTC, clock)
	if err != nil {
		t.Fatalf("FetchDayStatuses (for tz check): %v", err)
	}
	stale, reason = daystatebuilder.IsStale(statuses[0].Meta, statuses[0].MarkerLSN, "America/New_York", daystate.DefHash(),
		statuses[0].Settling, true, true, clock)
	if !stale || reason != daystatebuilder.StaleReasonTimezone {
		t.Fatalf("timezone mismatch on a just-built day = (%v, %q), want (true, timezone)", stale, reason)
	}

	// ── Step 6: a DEF_HASH mismatch, same no-debounce guarantee, proven the same way.
	stale, reason = daystatebuilder.IsStale(statuses[0].Meta, statuses[0].MarkerLSN, "UTC", "a-different-def-hash",
		statuses[0].Settling, true, true, clock)
	if !stale || reason != daystatebuilder.StaleReasonDefHash {
		t.Fatalf("def_hash mismatch on a just-built day = (%v, %q), want (true, def_hash)", stale, reason)
	}

	// ── Step 7: open-day refresh CADENCE — no marker, nothing changed, but the clock
	// has moved past OpenDayDebounce beyond the day's own built_at. The day must still count as
	// stale (StaleReasonMarker — the "re-touch" floor, §4.6's bounded-freshness target),
	// so SnapshotAt keeps advancing for a quiet site under DAYSTATE_OPEN_DAY.
	clock = clock.Add(90 * time.Second)
	statuses, err = daystatebuilder.FetchDayStatuses(ctx, ch, siteID, []time.Time{today}, time.UTC, clock)
	if err != nil {
		t.Fatalf("FetchDayStatuses (cadence check): %v", err)
	}
	stale, reason = daystatebuilder.IsStale(statuses[0].Meta, statuses[0].MarkerLSN, "UTC", daystate.DefHash(),
		statuses[0].Settling, true, true, clock)
	if !stale || reason != daystatebuilder.StaleReasonMarker {
		t.Fatalf("open-day cadence floor did not re-touch an unchanged day after 90s: (%v, %q)", stale, reason)
	}

	// ── Step 8: with DAYSTATE_OPEN_DAY disabled, the exact same unchanged day must NOT
	// be forced stale by the cadence floor — off means "today's behaviour exactly" (the
	// shared contract's own wording), never a silent partial activation.
	stale, reason = daystatebuilder.IsStale(statuses[0].Meta, statuses[0].MarkerLSN, "UTC", daystate.DefHash(),
		statuses[0].Settling, true, false, clock)
	if stale {
		t.Fatalf("open-day cadence floor fired with DAYSTATE_OPEN_DAY=off: (%v, %q)", stale, reason)
	}
}
