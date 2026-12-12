package database

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"
)

// Integration tests for the uptime rebuild data layer (migration 135):
// incident episodes, daily p50/p95, and the response-time series buckets.
// Self-skip without TEST_DATABASE_URL (same contract as testDB). These MUST be
// listed in .woodpecker/test.yml's anchored -run allowlist or CI never runs
// them — verified by ./scripts/check-ci-test-selection.sh.

func seedUptimeMonitor(t *testing.T, c *Client, siteID string) *UptimeMonitor {
	t.Helper()
	m, err := c.CreateUptimeMonitor(context.Background(), siteID, "test-monitor", "https://test.example.com", 300, 200, 30)
	if err != nil {
		t.Fatalf("seedUptimeMonitor: %v", err)
	}
	// * Site cleanup cascades to monitors → checks/incidents/daily via FKs.
	return m
}

// insertCheckAt writes a raw check with a CONTROLLED checked_at — the
// production writer (InsertUptimeCheck) stamps NOW(), which the bucket and
// episode-window assertions cannot work with.
func insertCheckAt(t *testing.T, c *Client, monitorID string, at time.Time, raw, effective string, responseMs *int) {
	t.Helper()
	_, err := c.getDB().Exec(`
		INSERT INTO uptime_checks (monitor_id, status, effective_status, response_time_ms, checked_at)
		VALUES ($1, $2, $3, $4, $5)`,
		monitorID, raw, effective, responseMs, at)
	if err != nil {
		t.Fatalf("insertCheckAt: %v", err)
	}
}

func intPtr(v int) *int { return &v }

func fmtIntPtr(p *int) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprintf("%d", *p)
}

func TestUptimeIncidentLifecycle(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	base := time.Now().UTC().Truncate(time.Hour).Add(-6 * time.Hour)
	msg := "request failed: context deadline exceeded"
	code := 503

	// * A "couldn't check" run, then a confirmed outage, then a second confirmation of the same outage: the
	// * outage is its OWN episode from the check that confirmed it (23-11-2026; before, the open episode was
	// * upgraded in place and kept the earlier start), and the repeat lands on it. Exactly one open episode.
	blocked := "unexpected status code: 403 (expected 200)"
	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, base.Add(-5*time.Minute), "inconclusive", nil, &blocked); err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, base, "down", &code, &msg); err != nil {
		t.Fatalf("the outage: %v", err)
	}
	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, base.Add(10*time.Minute), "down", &code, &msg); err != nil {
		t.Fatalf("the repeat: %v", err)
	}

	var openCount int
	if err := c.getDB().QueryRow(`SELECT COUNT(*) FROM uptime_incidents WHERE monitor_id = $1 AND ended_at IS NULL`, m.ID).Scan(&openCount); err != nil {
		t.Fatalf("count open: %v", err)
	}
	if openCount != 1 {
		t.Fatalf("open episodes = %d, want exactly 1", openCount)
	}

	// * Confirmed-bad checks inside the episode window + the recovery check.
	insertCheckAt(t, c, m.ID, base, "down", "down", nil)
	insertCheckAt(t, c, m.ID, base.Add(5*time.Minute), "down", "down", nil)
	insertCheckAt(t, c, m.ID, base.Add(10*time.Minute), "down", "down", nil)
	end := base.Add(15 * time.Minute)
	insertCheckAt(t, c, m.ID, end, "up", "up", intPtr(40))

	inc, err := c.CloseUptimeIncident(ctx, m.ID, end)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if inc == nil || inc.EndedAt == nil {
		t.Fatal("close returned no episode")
	}
	if inc.Status != "down" {
		t.Errorf("status = %q, want down", inc.Status)
	}
	if !inc.StartedAt.Equal(base) {
		t.Errorf("started_at = %v, want the check that confirmed the OUTAGE %v, not the bot check before it", inc.StartedAt, base)
	}
	if inc.FailedChecks != 3 {
		t.Errorf("failed_checks = %d, want 3 (confirmed-bad rows in the window)", inc.FailedChecks)
	}
	if got := int(inc.EndedAt.Sub(inc.StartedAt).Seconds()); got != 900 {
		t.Errorf("duration = %ds, want 900", got)
	}
	if inc.FirstErrorMessage == nil || *inc.FirstErrorMessage != msg {
		t.Errorf("first_error_message = %v, want the OPENING check's error", inc.FirstErrorMessage)
	}

	// * Closing again is a no-op, not an error — recovery from a
	// * pre-migration state has no open episode to close.
	inc2, err := c.CloseUptimeIncident(ctx, m.ID, end.Add(time.Minute))
	if err != nil {
		t.Fatalf("second close: %v", err)
	}
	if inc2 != nil {
		t.Error("second close returned an episode; want nil")
	}

	// * A NEW episode after recovery is a second row, listed newest-first.
	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, end.Add(30*time.Minute), "down", &code, &msg); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	today := time.Now().UTC().Format("2006-01-02")
	weekAgo := time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02")
	list, err := c.ListUptimeIncidentsForSite(ctx, site.ID, weekAgo, today, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("episodes = %d, want 3 (the couldn't-check run, the outage, the new outage)", len(list))
	}
	if !list[0].StartedAt.After(list[1].StartedAt) {
		t.Error("list not ordered newest-first")
	}
	if list[0].EndedAt != nil {
		t.Error("newest episode should be the open one")
	}

	// * Overlap semantics: a range that ends before the episodes must be empty.
	old := time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02")
	older := time.Now().UTC().AddDate(0, 0, -37).Format("2006-01-02")
	empty, err := c.ListUptimeIncidentsForSite(ctx, site.ID, older, old, 50)
	if err != nil {
		t.Fatalf("list old range: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("old range returned %d episodes, want 0", len(empty))
	}
}

func TestUptimeIncidentSingleCheckOutage(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	// * One confirmed-down check, then recovery. Episode boundaries are the
	// * CHECKS' timestamps (InsertUptimeCheck returns the DB-stamped
	// * checked_at and the checker threads it through), so the opening check
	// * is INSIDE [started_at, ended_at) and failed_checks is 1 — the
	// * Go-clock-after-insert convention undercounted this to 0.
	t0 := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	t1 := t0.Add(5 * time.Minute)
	insertCheckAt(t, c, m.ID, t0, "down", "down", nil)
	insertCheckAt(t, c, m.ID, t1, "up", "up", intPtr(30))

	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, t0, "down", nil, nil); err != nil {
		t.Fatalf("open: %v", err)
	}
	inc, err := c.CloseUptimeIncident(ctx, m.ID, t1)
	if err != nil || inc == nil {
		t.Fatalf("close: %v (inc=%v)", err, inc)
	}
	if inc.FailedChecks != 1 {
		t.Errorf("failed_checks = %d, want 1 (the opening check is part of its own episode)", inc.FailedChecks)
	}
	if got := int(inc.EndedAt.Sub(inc.StartedAt).Seconds()); got != 300 {
		t.Errorf("duration = %ds, want 300", got)
	}
}

func TestUptimeIncidentReconcile(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()

	// ─ Case 1: orphaned OPEN episode on a monitor that is back up (deploy
	//   window / swallowed close error) → reconcile closes it at the first
	//   confirmed-up check, with honest failed_checks.
	m1 := seedUptimeMonitor(t, c, site.ID)
	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	insertCheckAt(t, c, m1.ID, base, "down", "down", nil)
	insertCheckAt(t, c, m1.ID, base.Add(5*time.Minute), "down", "down", nil)
	recovery := base.Add(10 * time.Minute)
	insertCheckAt(t, c, m1.ID, recovery, "up", "up", intPtr(25))
	if _, err := c.UpsertOpenUptimeIncident(ctx, m1.ID, base, "down", nil, nil); err != nil {
		t.Fatalf("open m1: %v", err)
	}
	if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET last_status = 'up', last_checked_at = $2 WHERE id = $1`, m1.ID, recovery); err != nil {
		t.Fatalf("set m1 up: %v", err)
	}

	// ─ Case 2: monitor confirmed DOWN with no open episode (lost upsert) →
	//   reconcile opens one, started at the first bad check of the trailing run.
	m2 := seedUptimeMonitor(t, c, site.ID)
	insertCheckAt(t, c, m2.ID, base, "up", "up", intPtr(20))
	badStart := base.Add(20 * time.Minute)
	insertCheckAt(t, c, m2.ID, badStart, "down", "down", nil)
	insertCheckAt(t, c, m2.ID, badStart.Add(5*time.Minute), "down", "down", nil)
	if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET last_status = 'down', last_checked_at = $2 WHERE id = $1`, m2.ID, badStart.Add(5*time.Minute)); err != nil {
		t.Fatalf("set m2 down: %v", err)
	}

	// ─ Case 3: monitor DISABLED mid-outage → its open episode closes at the
	//   monitor's last observation; the disabled interval is never counted.
	m3 := seedUptimeMonitor(t, c, site.ID)
	insertCheckAt(t, c, m3.ID, base, "down", "down", nil)
	lastSeen := base.Add(5 * time.Minute)
	if _, err := c.UpsertOpenUptimeIncident(ctx, m3.ID, base, "down", nil, nil); err != nil {
		t.Fatalf("open m3: %v", err)
	}
	if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET enabled = false, last_status = 'down', last_checked_at = $2 WHERE id = $1`, m3.ID, lastSeen); err != nil {
		t.Fatalf("disable m3: %v", err)
	}

	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	today := time.Now().UTC().Format("2006-01-02")
	weekAgo := time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02")
	list, err := c.ListUptimeIncidentsForSite(ctx, site.ID, weekAgo, today, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byMonitor := map[string]*UptimeIncident{}
	for _, i := range list {
		byMonitor[i.MonitorID] = i
	}

	i1 := byMonitor[m1.ID]
	if i1 == nil || i1.EndedAt == nil {
		t.Fatalf("m1 episode not closed by reconcile: %+v", i1)
	}
	if !i1.EndedAt.Equal(recovery) {
		t.Errorf("m1 ended_at = %v, want the first confirmed-up check %v", i1.EndedAt, recovery)
	}
	if i1.FailedChecks != 2 {
		t.Errorf("m1 failed_checks = %d, want 2", i1.FailedChecks)
	}

	i2 := byMonitor[m2.ID]
	if i2 == nil || i2.EndedAt != nil {
		t.Fatalf("m2 lost episode not reopened as ongoing: %+v", i2)
	}
	if !i2.StartedAt.Equal(badStart) {
		t.Errorf("m2 started_at = %v, want first bad check of the trailing run %v", i2.StartedAt, badStart)
	}

	i3 := byMonitor[m3.ID]
	if i3 == nil || i3.EndedAt == nil {
		t.Fatalf("m3 episode not closed on disable: %+v", i3)
	}
	if !i3.EndedAt.Equal(lastSeen) {
		t.Errorf("m3 ended_at = %v, want the monitor's last observation %v (disabled interval is unknown, not downtime)", i3.EndedAt, lastSeen)
	}

	// * Idempotence: a second pass changes nothing and opens nothing new.
	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	list2, err := c.ListUptimeIncidentsForSite(ctx, site.ID, weekAgo, today, 50)
	if err != nil {
		t.Fatalf("list2: %v", err)
	}
	if len(list2) != len(list) {
		t.Errorf("second reconcile changed the episode count: %d → %d", len(list), len(list2))
	}
}

func TestUptimeIncidentSiteScoping(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	siteA := seedSite(t, c, org)
	siteB := seedSite(t, c, org)
	mB := seedUptimeMonitor(t, c, siteB.ID)
	ctx := context.Background()

	if _, err := c.UpsertOpenUptimeIncident(ctx, mB.ID, time.Now().UTC().Add(-time.Hour), "down", nil, nil); err != nil {
		t.Fatalf("open on B: %v", err)
	}

	today := time.Now().UTC().Format("2006-01-02")
	weekAgo := time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02")
	list, err := c.ListUptimeIncidentsForSite(ctx, siteA.ID, weekAgo, today, 50)
	if err != nil {
		t.Fatalf("list for A: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("site A sees %d of site B's incidents, want 0", len(list))
	}
}

func TestUptimeDailyPercentiles(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	// * Yesterday, UTC — matches the checker's aggregation window and never
	// * collides with "today edge" timing.
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	dayStr := day.Format("2006-01-02")

	// * Eleven timed checks 10..110 ms plus one transport failure (NULL time).
	// * percentile_cont must skip the NULL. Values are chosen so the
	// * interpolated percentiles are EXACT (p50: index 5 → 60; p95: index 9.5
	// * → 105.0) — a .5-boundary result like 95.5 rounds differently across
	// * platforms' float paths and made this test pass on arm64 and fail on
	// * CI's amd64.
	for i := 1; i <= 11; i++ {
		insertCheckAt(t, c, m.ID, day.Add(time.Duration(i)*time.Minute), "up", "up", intPtr(i*10))
	}
	insertCheckAt(t, c, m.ID, day.Add(20*time.Minute), "down", "down", nil)

	if err := c.AggregateUptimeDailyStats(ctx, m.ID, dayStr, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	stats, err := c.GetUptimeDailyStats(ctx, m.ID, dayStr, dayStr)
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats rows = %d, want 1", len(stats))
	}
	s := stats[0]
	if s.TotalChecks != 12 || s.FailedChecks != 1 {
		t.Errorf("total/failed = %d/%d, want 12/1", s.TotalChecks, s.FailedChecks)
	}
	if s.P50ResponseTimeMs == nil || *s.P50ResponseTimeMs != 60 {
		t.Errorf("p50 = %s, want 60", fmtIntPtr(s.P50ResponseTimeMs))
	}
	if s.P95ResponseTimeMs == nil || *s.P95ResponseTimeMs != 105 {
		t.Errorf("p95 = %s, want 105", fmtIntPtr(s.P95ResponseTimeMs))
	}
	if math.Abs(s.AvgResponseTimeMs-60.0) > 1e-9 {
		t.Errorf("avg = %v, want 60 (NULLs skipped)", s.AvgResponseTimeMs)
	}

	// * A day with ONLY transport failures has no timed samples: percentiles
	// * must be NULL — never a fabricated zero.
	day2 := day.AddDate(0, 0, -1)
	day2Str := day2.Format("2006-01-02")
	insertCheckAt(t, c, m.ID, day2.Add(time.Minute), "down", "down", nil)
	if err := c.AggregateUptimeDailyStats(ctx, m.ID, day2Str, day2, day2.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate day2: %v", err)
	}
	stats2, err := c.GetUptimeDailyStats(ctx, m.ID, day2Str, day2Str)
	if err != nil {
		t.Fatalf("get stats day2: %v", err)
	}
	if len(stats2) != 1 {
		t.Fatalf("day2 rows = %d, want 1", len(stats2))
	}
	if stats2[0].P50ResponseTimeMs != nil || stats2[0].P95ResponseTimeMs != nil {
		t.Errorf("day2 percentiles = %v/%v, want nil/nil (no timed samples)",
			stats2[0].P50ResponseTimeMs, stats2[0].P95ResponseTimeMs)
	}
}

func TestUptimeResponseTimeBuckets(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	h8 := day.Add(8 * time.Hour)
	h9 := day.Add(9 * time.Hour)

	insertCheckAt(t, c, m.ID, h8.Add(5*time.Minute), "up", "up", intPtr(100))
	insertCheckAt(t, c, m.ID, h8.Add(10*time.Minute), "up", "up", intPtr(200))
	insertCheckAt(t, c, m.ID, h8.Add(20*time.Minute), "down", "down", nil)
	insertCheckAt(t, c, m.ID, h9.Add(5*time.Minute), "up", "up", intPtr(400))

	buckets, err := c.GetUptimeResponseTimeBucketsFromChecks(ctx, m.ID, h8, day.Add(10*time.Hour), "UTC")
	if err != nil {
		t.Fatalf("hourly buckets: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("buckets = %d, want 2", len(buckets))
	}
	b8 := buckets[0]
	if !b8.BucketStart.Equal(h8) {
		t.Errorf("bucket[0] start = %v, want %v", b8.BucketStart, h8)
	}
	if b8.Samples != 3 || b8.FailedChecks != 1 {
		t.Errorf("bucket[0] samples/failed = %d/%d, want 3/1", b8.Samples, b8.FailedChecks)
	}
	if b8.AvgResponseTimeMs == nil || math.Abs(*b8.AvgResponseTimeMs-150.0) > 1e-9 {
		t.Errorf("bucket[0] avg = %v, want 150 (NULL skipped)", b8.AvgResponseTimeMs)
	}
	if b8.P50ResponseTimeMs == nil || *b8.P50ResponseTimeMs != 150 {
		t.Errorf("bucket[0] p50 = %v, want 150", b8.P50ResponseTimeMs)
	}
	if b8.MinResponseTimeMs == nil || *b8.MinResponseTimeMs != 100 || b8.MaxResponseTimeMs == nil || *b8.MaxResponseTimeMs != 200 {
		t.Errorf("bucket[0] min/max = %v/%v, want 100/200", b8.MinResponseTimeMs, b8.MaxResponseTimeMs)
	}
	if buckets[1].Samples != 1 || buckets[1].FailedChecks != 0 {
		t.Errorf("bucket[1] samples/failed = %d/%d, want 1/0", buckets[1].Samples, buckets[1].FailedChecks)
	}

	// * Range-wide summary over raw checks: exact percentiles over the window.
	sum, err := c.GetUptimeResponseTimeSummaryFromChecks(ctx, m.ID, h8, day.Add(10*time.Hour))
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if sum.Samples != 4 || sum.FailedChecks != 1 {
		t.Errorf("summary samples/failed = %d/%d, want 4/1", sum.Samples, sum.FailedChecks)
	}
	if sum.P50ResponseTimeMs == nil || *sum.P50ResponseTimeMs != 200 {
		t.Errorf("summary p50 = %v, want 200 (over 100/200/400, NULL skipped)", sum.P50ResponseTimeMs)
	}

	// * Daily source: aggregate the day, then the daily buckets carry the same
	// * shape — one bucket for the day, percentiles present.
	dayStr := day.Format("2006-01-02")
	if err := c.AggregateUptimeDailyStats(ctx, m.ID, dayStr, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	daily, err := c.GetUptimeResponseTimeBucketsFromDaily(ctx, m.ID, dayStr, dayStr)
	if err != nil {
		t.Fatalf("daily buckets: %v", err)
	}
	if len(daily) != 1 {
		t.Fatalf("daily buckets = %d, want 1", len(daily))
	}
	d := daily[0]
	if d.Samples != 4 || d.FailedChecks != 1 {
		t.Errorf("daily samples/failed = %d/%d, want 4/1", d.Samples, d.FailedChecks)
	}
	if d.P50ResponseTimeMs == nil {
		t.Error("daily p50 is nil after aggregation; want a value")
	}
}

// TestUptimeSiteTimezoneDayBuckets pins the 22-08-2026 conversion (superseding
// decision D5): the rollup's day KEY and its check WINDOW are the SITE's
// calendar day, so a check after the site's midnight lands on the site's new
// day even though it is still "yesterday" in UTC — and the row says which
// calendar bucketed it.
func TestUptimeSiteTimezoneDayBuckets(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	// Two checks straddling a Brussels midnight: 21:30Z is 23:30 CEST on
	// 10 Jun; 22:30Z is 00:30 CEST on 11 Jun.
	insertCheckAt(t, c, m.ID, time.Date(2026, 6, 10, 21, 30, 0, 0, time.UTC), "up", "up", intPtr(100))
	insertCheckAt(t, c, m.ID, time.Date(2026, 6, 10, 22, 30, 0, 0, time.UTC), "down", "down", intPtr(200))

	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	day11 := time.Date(2026, 6, 11, 0, 0, 0, 0, loc)
	if err := c.AggregateUptimeDailyStats(ctx, m.ID, "2026-06-11", day11, day11.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate site day: %v", err)
	}

	stats, err := c.GetUptimeDailyStats(ctx, m.ID, "2026-06-11", "2026-06-11")
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats rows = %d, want 1", len(stats))
	}
	// Only the 22:30Z check is inside the Brussels 11 Jun day. Catching both
	// would mean the window came from the date key's UTC cast — the bug the
	// explicit bounds exist to kill.
	if stats[0].TotalChecks != 1 || stats[0].FailedChecks != 1 {
		t.Errorf("site day caught total=%d failed=%d, want 1/1 (only the post-midnight check)",
			stats[0].TotalChecks, stats[0].FailedChecks)
	}

	var basis string
	if err := c.getDB().QueryRow(
		`SELECT day_basis FROM uptime_daily_stats WHERE monitor_id = $1 AND date = '2026-06-11'`,
		m.ID).Scan(&basis); err != nil {
		t.Fatalf("read day_basis: %v", err)
	}
	if basis != "site" {
		t.Errorf("day_basis = %q, want 'site'", basis)
	}

	// Paired positive for the window semantics: the UTC 10 Jun day contains
	// BOTH checks — same checks, different calendar, different answer.
	day10utc := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	m2 := seedUptimeMonitor(t, c, site.ID)
	insertCheckAt(t, c, m2.ID, time.Date(2026, 6, 10, 21, 30, 0, 0, time.UTC), "up", "up", intPtr(100))
	insertCheckAt(t, c, m2.ID, time.Date(2026, 6, 10, 22, 30, 0, 0, time.UTC), "down", "down", intPtr(200))
	if err := c.AggregateUptimeDailyStats(ctx, m2.ID, "2026-06-10", day10utc, day10utc.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate utc day: %v", err)
	}
	stats2, err := c.GetUptimeDailyStats(ctx, m2.ID, "2026-06-10", "2026-06-10")
	if err != nil {
		t.Fatalf("get stats2: %v", err)
	}
	if len(stats2) != 1 || stats2[0].TotalChecks != 2 {
		t.Errorf("utc day caught %d checks, want 2 — the bounds, not the key, decide the window", stats2[0].TotalChecks)
	}
}

// TestUptimeUtcBasisBoundaryAndCleanup pins the conversion bookkeeping: the
// boundary query reports the newest 'utc'-basis date IN RANGE (the UI labels
// it), and the recompute's cleanup deletes only 'utc' rows at/after its span
// start — never a site-basis row, never an older frozen one.
func TestUptimeUtcBasisBoundaryAndCleanup(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	days := []time.Time{
		time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC),
	}
	for _, d := range days {
		insertCheckAt(t, c, m.ID, d.Add(time.Hour), "up", "up", intPtr(50))
		if err := c.AggregateUptimeDailyStats(ctx, m.ID, d.Format("2006-01-02"), d, d.AddDate(0, 0, 1)); err != nil {
			t.Fatalf("aggregate %s: %v", d.Format("2006-01-02"), err)
		}
	}
	// The first two rows predate the conversion in this scenario.
	if _, err := c.getDB().Exec(
		`UPDATE uptime_daily_stats SET day_basis = 'utc' WHERE monitor_id = $1 AND date <= '2026-05-02'`,
		m.ID); err != nil {
		t.Fatalf("flip basis: %v", err)
	}

	b, err := c.GetUptimeUtcBasisBoundary(ctx, site.ID, "2026-04-01", "2026-06-01")
	if err != nil {
		t.Fatalf("boundary: %v", err)
	}
	if b == nil || *b != "2026-05-02" {
		t.Fatalf("boundary = %v, want 2026-05-02", b)
	}
	// A range past the boundary reports clean — the label must not appear on
	// ranges that contain no UTC days.
	b2, err := c.GetUptimeUtcBasisBoundary(ctx, site.ID, "2026-05-03", "2026-06-01")
	if err != nil {
		t.Fatalf("boundary2: %v", err)
	}
	if b2 != nil {
		t.Errorf("boundary for clean range = %v, want nil", *b2)
	}

	if n, err := c.CountUptimeUtcBasisRowsFrom(ctx, m.ID, "2026-05-02"); err != nil || n != 1 {
		t.Fatalf("count from 05-02 = %d (%v), want 1", n, err)
	}
	deleted, err := c.DeleteUptimeUtcBasisRows(ctx, m.ID, "2026-05-02")
	if err != nil || deleted != 1 {
		t.Fatalf("deleted = %d (%v), want exactly the in-span utc row", deleted, err)
	}
	// The older frozen row and the site-basis row both survive.
	if n, err := c.CountUptimeUtcBasisRowsFrom(ctx, m.ID, "2026-01-01"); err != nil || n != 1 {
		t.Fatalf("frozen pre-span utc rows = %d (%v), want 1", n, err)
	}
	stats, err := c.GetUptimeDailyStats(ctx, m.ID, "2026-05-03", "2026-05-03")
	if err != nil || len(stats) != 1 {
		t.Fatalf("site-basis row after cleanup: rows=%d err=%v, want 1", len(stats), err)
	}
}

// TestUptimeEscalationKeepsEpisodeStart pins the §5.3 dedup foundation with
// its n−1: a second confirmation of an OPEN outage upserts onto its episode
// and the returned started_at is the ORIGINAL start — so the produce's episode
// key is identical and Iris answers duplicate:true (one notification per
// outage, ruled). A NEW episode (closed, then reopened) returns a NEW start —
// a genuinely new notification.
func TestUptimeEscalationKeepsEpisodeStart(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID).ID
	ctx := context.Background()

	t0 := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	s1, err := c.UpsertOpenUptimeIncident(ctx, m, t0, "down", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !s1.Equal(t0) {
		t.Fatalf("first open returned %v, want %v", s1, t0)
	}
	// A second confirmation, five minutes later: SAME episode start must come back.
	s2, err := c.UpsertOpenUptimeIncident(ctx, m, t0.Add(5*time.Minute), "down", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !s2.Equal(t0) {
		t.Fatalf("the repeat returned %v, want the ORIGINAL episode start %v — a moved start mints a second notification for one outage", s2, t0)
	}

	// n−1: recover, then a fresh outage — a NEW episode start.
	if _, err := c.CloseUptimeIncident(ctx, m, t0.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(8 * time.Minute)
	s3, err := c.UpsertOpenUptimeIncident(ctx, m, t1, "down", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !s3.Equal(t1) {
		t.Fatalf("new episode returned %v, want %v — a re-down after recovery is a genuinely new notification", s3, t1)
	}
}
