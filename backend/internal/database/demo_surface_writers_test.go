package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Integration tests for the writers the demo site's generator uses for its Postgres surfaces (PUL-34 PR 3b, plan §4):
// the uptime monitor, raw checks, incidents and rollups, the performance schedule, the three provider connections and
// the three trimmers. Every test carries an ORDINARY-SITE CONTROL: the same call on a site that is not the demo site
// (or the same rows under another site) proves what the function is scoped to, and that the assertions can see a
// difference. Self-skip without TEST_DATABASE_URL, like every test of this package; named in
// ci/selectors/test/integration/internal/database/demo-surface-writers.txt.

// surfaceEnsureSearchPartitions creates the monthly partitions of the four Search Console tables from monthsBack months ago
// to next month. A migrated test database holds only the months around its creation, and these tests write days
// further back; production's partition manager keeps -16..+3 months (partition_manager.go).
func surfaceEnsureSearchPartitions(t *testing.T, c *Client, monthsBack int) {
	t.Helper()
	for i := -monthsBack; i <= 1; i++ {
		for _, fn := range []string{
			"create_monthly_partition_gsc", "create_monthly_partition_gsc_countries",
			"create_monthly_partition_gsc_devices", "create_monthly_partition_gsc_daily",
		} {
			if _, err := c.getDB().Exec(`SELECT `+fn+`($1)`, i); err != nil {
				t.Fatalf("%s(%d): %v", fn, i, err)
			}
		}
	}
}

func surfaceNow() time.Time { return time.Now().UTC().Truncate(time.Second) }

func surfaceCountRows(t *testing.T, c *Client, query string, args ...any) int {
	t.Helper()
	var n int
	if err := c.getDB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// surfaceSeedDemoAndOrdinary returns the demo site and an ordinary site of one organization.
func surfaceSeedDemoAndOrdinary(t *testing.T, c *Client) (demo, ordinary *Site, org string) {
	t.Helper()
	org = seedOrg(t, c)
	ordinary = seedSite(t, c, org)
	demo = seedDemoSite(t, c, org)
	return demo, ordinary, org
}

func surfaceMonitorFor(siteID string, createdAt, checkedAt time.Time) *UptimeMonitor {
	issuer := "R11"
	expires := checkedAt.Add(75 * 24 * time.Hour)
	checked := checkedAt.Add(-10 * time.Minute)
	ms := 212
	return &UptimeMonitor{
		ID: uuid.NewString(), SiteID: siteID, Name: "haldencycles.example", URL: "https://haldencycles.example",
		CheckIntervalSeconds: 300, ExpectedStatusCode: 200, TimeoutSeconds: 30, Enabled: true,
		LastCheckedAt: &checkedAt, LastStatus: "up", LastResponseTimeMs: &ms,
		TLSExpiresAt: &expires, TLSIssuer: &issuer, TLSCheckedAt: &checked, CreatedAt: createdAt,
	}
}

func TestInsertUptimeMonitorWithIDWritesTheFinalStateInOneRow(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()

	m := surfaceMonitorFor(demo.ID, now.AddDate(0, 0, -393), now.Add(-3*time.Minute))
	if err := c.InsertUptimeMonitorWithID(ctx, m); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := c.GetUptimeMonitorByID(ctx, m.ID, demo.ID)
	if err != nil || got == nil {
		t.Fatalf("read back: %v, %v", got, err)
	}
	if !got.Enabled || got.LastStatus != "up" || got.LastResponseTimeMs == nil || *got.LastResponseTimeMs != 212 {
		t.Errorf("state not written as given: %+v", got)
	}
	if got.LastCheckedAt == nil || !got.LastCheckedAt.Equal(*m.LastCheckedAt) {
		t.Errorf("last_checked_at = %v, want %v", got.LastCheckedAt, m.LastCheckedAt)
	}
	if !got.CreatedAt.Equal(m.CreatedAt) {
		t.Errorf("created_at = %v, want the explicit %v (not the database's NOW())", got.CreatedAt, m.CreatedAt)
	}
	if got.TLSIssuer == nil || *got.TLSIssuer != "R11" || got.TLSExpiresAt == nil || got.TLSCheckedAt == nil {
		t.Errorf("tls fields not written: %+v", got)
	}
	if got.Name != "haldencycles.example" || got.URL != "https://haldencycles.example" ||
		got.CheckIntervalSeconds != 300 || got.ExpectedStatusCode != 200 || got.TimeoutSeconds != 30 {
		t.Errorf("definition not written as given: %+v", got)
	}
	// Not due for the real checker: enabled with a last check inside its interval.
	due, err := c.GetEnabledMonitorsDueForCheck(ctx)
	if err != nil {
		t.Fatalf("due: %v", err)
	}
	for _, d := range due {
		if d.ID == m.ID {
			t.Errorf("the monitor is due for the checker right after its insert")
		}
	}

	// A repeat with the same id changes nothing, whatever it carries: the first state written stands.
	again := *m
	again.Name, again.LastStatus, again.Enabled = "other", "down", false
	if err := c.InsertUptimeMonitorWithID(ctx, &again); err != nil {
		t.Fatalf("repeat insert: %v", err)
	}
	got2, _ := c.GetUptimeMonitorByID(ctx, m.ID, demo.ID)
	if got2.Name != "haldencycles.example" || got2.LastStatus != "up" || !got2.Enabled {
		t.Errorf("a repeat insert changed the row: %+v", got2)
	}
	if n := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_monitors WHERE site_id = $1`, demo.ID); n != 1 {
		t.Errorf("monitors of the demo site = %d, want 1", n)
	}

	// Control: an ordinary site takes the same call, and the two sites' rows stay apart.
	o := surfaceMonitorFor(ordinary.ID, now.AddDate(0, 0, -10), now.Add(-time.Minute))
	if err := c.InsertUptimeMonitorWithID(ctx, o); err != nil {
		t.Fatalf("ordinary insert: %v", err)
	}
	if n := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_monitors WHERE site_id = $1`, ordinary.ID); n != 1 {
		t.Errorf("ordinary site monitors = %d, want 1", n)
	}
	if got, _ := c.GetUptimeMonitorByID(ctx, m.ID, ordinary.ID); got != nil {
		t.Errorf("the demo monitor is readable under the ordinary site")
	}

	// What it refuses.
	bad := *m
	bad.ID = "not-a-uuid"
	if err := c.InsertUptimeMonitorWithID(ctx, &bad); err == nil {
		t.Errorf("a non-uuid id was accepted")
	}
	bad = *surfaceMonitorFor(demo.ID, time.Time{}, now)
	if err := c.InsertUptimeMonitorWithID(ctx, &bad); err == nil || !strings.Contains(err.Error(), "created_at") {
		t.Errorf("a missing created_at was accepted: %v", err)
	}
}

func TestSetUptimeMonitorStateWritesTheCallersInstantsAndStaysOnItsSite(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()

	m := surfaceMonitorFor(demo.ID, now.AddDate(0, 0, -393), now.Add(-time.Hour))
	o := surfaceMonitorFor(ordinary.ID, now.AddDate(0, 0, -10), now.Add(-time.Hour))
	for _, x := range []*UptimeMonitor{m, o} {
		if err := c.InsertUptimeMonitorWithID(ctx, x); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	at := now.Add(-2 * time.Minute)
	ms, issuer := 30002, "R12"
	expires, checked := now.AddDate(0, 0, 80), now.Add(-90*time.Second)
	st := UptimeMonitorState{LastCheckedAt: at, LastStatus: "up", LastResponseTimeMs: &ms,
		TLSExpiresAt: &expires, TLSIssuer: &issuer, TLSCheckedAt: &checked, Enabled: true}
	if err := c.SetUptimeMonitorState(ctx, m.ID, demo.ID, st); err != nil {
		t.Fatalf("set state: %v", err)
	}
	got, _ := c.GetUptimeMonitorByID(ctx, m.ID, demo.ID)
	if got.LastCheckedAt == nil || !got.LastCheckedAt.Equal(at) {
		t.Errorf("last_checked_at = %v, want the caller's %v (not NOW())", got.LastCheckedAt, at)
	}
	// A grace-period failure keeps its timeout as the response time while the status stays up (census T19).
	if got.LastStatus != "up" || got.LastResponseTimeMs == nil || *got.LastResponseTimeMs != 30002 {
		t.Errorf("status/response = %s/%v", got.LastStatus, got.LastResponseTimeMs)
	}
	if got.TLSIssuer == nil || *got.TLSIssuer != "R12" || got.TLSExpiresAt == nil || !got.TLSExpiresAt.Equal(expires) ||
		got.TLSCheckedAt == nil || !got.TLSCheckedAt.Equal(checked) {
		t.Errorf("tls state not written as given: %+v", got)
	}

	// Scoped by site: the right id under the wrong site matches nothing, and says so.
	if err := c.SetUptimeMonitorState(ctx, m.ID, ordinary.ID, st); err == nil {
		t.Errorf("setting the demo monitor's state under another site's id succeeded")
	}
	// Control: the ordinary site's monitor still has its own state.
	og, _ := c.GetUptimeMonitorByID(ctx, o.ID, ordinary.ID)
	if og.LastResponseTimeMs == nil || *og.LastResponseTimeMs != 212 || og.LastCheckedAt == nil || og.LastCheckedAt.Equal(at) {
		t.Errorf("the ordinary site's monitor changed: %+v", og)
	}
	// Disabling is a state too.
	st.Enabled = false
	if err := c.SetUptimeMonitorState(ctx, m.ID, demo.ID, st); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got, _ := c.GetUptimeMonitorByID(ctx, m.ID, demo.ID); got.Enabled {
		t.Errorf("enabled was not written")
	}
	if err := c.SetUptimeMonitorState(ctx, m.ID, demo.ID, UptimeMonitorState{LastStatus: "up"}); err == nil {
		t.Errorf("a state without last_checked_at was accepted")
	}
	if err := c.SetUptimeMonitorState(ctx, m.ID, demo.ID, UptimeMonitorState{LastCheckedAt: at, LastStatus: "weird"}); err == nil {
		t.Errorf("an unknown status was accepted")
	}
}

func TestInsertUptimeChecksAtIsIdempotentAndRefusesTheFuture(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()

	m := surfaceMonitorFor(demo.ID, now.AddDate(0, 0, -30), now)
	o := surfaceMonitorFor(ordinary.ID, now.AddDate(0, 0, -30), now)
	for _, x := range []*UptimeMonitor{m, o} {
		if err := c.InsertUptimeMonitorWithID(ctx, x); err != nil {
			t.Fatalf("insert monitor: %v", err)
		}
	}

	ms200, ms30k, code200 := 212, 30002, 200
	msg := `request failed: Get "https://haldencycles.example": context deadline exceeded`
	t0 := now.Add(-6 * time.Hour).Truncate(time.Second)
	rows := []UptimeCheckAt{
		{Status: "up", EffectiveStatus: "up", ResponseTimeMs: &ms200, StatusCode: &code200, CheckedAt: t0},
		{Status: "down", EffectiveStatus: "up", ResponseTimeMs: &ms30k, ErrorMessage: &msg, CheckedAt: t0.Add(5 * time.Minute)},
		{Status: "down", EffectiveStatus: "down", ResponseTimeMs: &ms30k, ErrorMessage: &msg, CheckedAt: t0.Add(10 * time.Minute)},
	}
	n, err := c.InsertUptimeChecksAt(ctx, m.ID, rows)
	if err != nil || n != 3 {
		t.Fatalf("first insert = %d, %v; want 3 new", n, err)
	}
	// The same rows again, and the same instant twice in one call: nothing new.
	n, err = c.InsertUptimeChecksAt(ctx, m.ID, append(rows, rows[0]))
	if err != nil || n != 0 {
		t.Fatalf("repeat insert = %d, %v; want 0 new", n, err)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_checks WHERE monitor_id = $1`, m.ID); got != 3 {
		t.Fatalf("rows = %d, want 3", got)
	}

	// Shapes: the grace-period failure is raw down / effective up with no status code and its timeout kept.
	recent, err := c.GetRecentUptimeChecks(ctx, m.ID, 10)
	if err != nil || len(recent) != 3 {
		t.Fatalf("recent = %d, %v", len(recent), err)
	}
	grace := recent[1] // newest first: down/down, down/up, up/up
	if grace.Status != "down" || grace.EffectiveStatus == nil || *grace.EffectiveStatus != "up" || grace.StatusCode != nil ||
		grace.ResponseTimeMs == nil || *grace.ResponseTimeMs != 30002 || grace.ErrorMessage == nil || *grace.ErrorMessage != msg {
		t.Errorf("grace-period row = %+v", grace)
	}
	if !grace.CheckedAt.Equal(t0.Add(5 * time.Minute)) {
		t.Errorf("checked_at = %v, want the caller's instant", grace.CheckedAt)
	}
	if grace.ID != uptimeCheckID(m.ID, t0.Add(5*time.Minute)) {
		t.Errorf("id = %s, want the deterministic id of (monitor, instant)", grace.ID)
	}

	// More than one statement's worth of rows.
	big := make([]UptimeCheckAt, 0, 1203)
	for i := 0; i < 1203; i++ {
		big = append(big, UptimeCheckAt{Status: "up", EffectiveStatus: "up", ResponseTimeMs: &ms200, StatusCode: &code200,
			CheckedAt: t0.Add(-time.Duration(i+1) * time.Minute)})
	}
	if n, err := c.InsertUptimeChecksAt(ctx, m.ID, big); err != nil || n != 1203 {
		t.Fatalf("big insert = %d, %v; want 1203", n, err)
	}

	// Never the future, and nothing is written when any row is refused.
	before := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_checks WHERE monitor_id = $1`, m.ID)
	future := []UptimeCheckAt{
		{Status: "up", EffectiveStatus: "up", ResponseTimeMs: &ms200, StatusCode: &code200, CheckedAt: now.Add(-time.Hour)},
		{Status: "up", EffectiveStatus: "up", ResponseTimeMs: &ms200, StatusCode: &code200, CheckedAt: time.Now().Add(time.Minute)},
	}
	if _, err := c.InsertUptimeChecksAt(ctx, m.ID, future); err == nil || !strings.Contains(err.Error(), "future") {
		t.Errorf("a check dated in the future was accepted: %v", err)
	}
	if after := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_checks WHERE monitor_id = $1`, m.ID); after != before {
		t.Errorf("a refused call wrote %d rows", after-before)
	}
	if _, err := c.InsertUptimeChecksAt(ctx, m.ID, []UptimeCheckAt{{Status: "up", EffectiveStatus: "", CheckedAt: t0}}); err == nil {
		t.Errorf("a check with no effective status was accepted")
	}

	// Control: the same instants under the ordinary site's monitor are separate rows (the id carries the monitor).
	if n, err := c.InsertUptimeChecksAt(ctx, o.ID, rows); err != nil || n != 3 {
		t.Fatalf("ordinary insert = %d, %v; want 3", n, err)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_checks WHERE monitor_id = $1`, o.ID); got != 3 {
		t.Errorf("ordinary site rows = %d, want 3", got)
	}
}

func TestUpsertClosedUptimeIncidentIsIdempotentAndNeverOpen(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()

	m := surfaceMonitorFor(demo.ID, now.AddDate(0, 0, -400), now)
	o := surfaceMonitorFor(ordinary.ID, now.AddDate(0, 0, -400), now)
	for _, x := range []*UptimeMonitor{m, o} {
		if err := c.InsertUptimeMonitorWithID(ctx, x); err != nil {
			t.Fatalf("insert monitor: %v", err)
		}
	}

	start := now.AddDate(0, 0, -60).Truncate(time.Minute)
	msg, code := "unexpected status code: 502 (expected 200)", 502
	r := UptimeIncidentRow{ID: uuid.NewString(), MonitorID: m.ID, StartedAt: start, EndedAt: start.Add(16 * time.Minute),
		Status: "down", FirstErrorMessage: &msg, FirstStatusCode: &code, FailedChecks: 3}
	if err := c.UpsertClosedUptimeIncident(ctx, r); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// A repeat rewrites the same row.
	r.FailedChecks = 4
	if err := c.UpsertClosedUptimeIncident(ctx, r); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if n := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_incidents WHERE monitor_id = $1`, m.ID); n != 1 {
		t.Fatalf("incident rows = %d, want 1", n)
	}
	list, err := c.ListUptimeIncidentsForSite(ctx, demo.ID, start.AddDate(0, 0, -1).Format("2006-01-02"), now.Format("2006-01-02"), 50)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %d, %v", len(list), err)
	}
	got := list[0]
	if got.ID != r.ID || got.Status != "down" || got.FailedChecks != 4 || got.FirstStatusCode == nil || *got.FirstStatusCode != 502 ||
		got.FirstErrorMessage == nil || *got.FirstErrorMessage != msg || got.EndedAt == nil || !got.EndedAt.Equal(r.EndedAt) || !got.StartedAt.Equal(start) {
		t.Errorf("incident = %+v", got)
	}
	if n := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_incidents WHERE monitor_id = $1 AND ended_at IS NULL`, m.ID); n != 0 {
		t.Errorf("an open episode exists: %d", n)
	}

	// An open episode cannot be written through it.
	open := r
	open.ID, open.EndedAt = uuid.NewString(), time.Time{}
	if err := c.UpsertClosedUptimeIncident(ctx, open); err == nil {
		t.Errorf("an incident with no end was accepted")
	}
	back := r
	back.ID, back.EndedAt = uuid.NewString(), start.Add(-time.Minute)
	if err := c.UpsertClosedUptimeIncident(ctx, back); err == nil {
		t.Errorf("an incident ending before it starts was accepted")
	}
	weird := r
	weird.ID, weird.Status = uuid.NewString(), "up"
	if err := c.UpsertClosedUptimeIncident(ctx, weird); err == nil {
		t.Errorf("an incident with status up was accepted")
	}

	// Control: the same episode under the ordinary site's monitor is its own row, and the demo's is untouched.
	or := r
	or.ID, or.MonitorID, or.FailedChecks = uuid.NewString(), o.ID, 9
	if err := c.UpsertClosedUptimeIncident(ctx, or); err != nil {
		t.Fatalf("ordinary upsert: %v", err)
	}
	var failed int
	if err := c.getDB().QueryRow(`SELECT failed_checks FROM uptime_incidents WHERE id = $1`, r.ID).Scan(&failed); err != nil || failed != 4 {
		t.Errorf("the demo incident's failed_checks = %d, %v; want 4", failed, err)
	}
}

func TestUpsertUptimeDailyStatWritesASiteDayRow(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()

	m := surfaceMonitorFor(demo.ID, now.AddDate(0, 0, -400), now)
	o := surfaceMonitorFor(ordinary.ID, now.AddDate(0, 0, -400), now)
	for _, x := range []*UptimeMonitor{m, o} {
		if err := c.InsertUptimeMonitorWithID(ctx, x); err != nil {
			t.Fatalf("insert monitor: %v", err)
		}
	}

	min1, max1, p50, p95 := 150, 900, 205, 440
	s := UptimeDailyStat{Date: "2025-12-24", TotalChecks: 274, SuccessfulChecks: 270, FailedChecks: 3, DegradedChecks: 1,
		AvgResponseTimeMs: 231.5, MinResponseTimeMs: &min1, MaxResponseTimeMs: &max1, P50ResponseTimeMs: &p50, P95ResponseTimeMs: &p95,
		UptimePercentage: 98.54}
	if err := c.UpsertUptimeDailyStat(ctx, m.ID, s); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	stats, err := c.GetUptimeDailyStats(ctx, m.ID, "2025-12-24", "2025-12-24")
	if err != nil || len(stats) != 1 {
		t.Fatalf("read back = %d, %v", len(stats), err)
	}
	g := stats[0]
	if g.Date != "2025-12-24" || g.TotalChecks != 274 || g.SuccessfulChecks != 270 || g.FailedChecks != 3 || g.DegradedChecks != 1 ||
		g.AvgResponseTimeMs != 231.5 || g.UptimePercentage != 98.54 || g.P50ResponseTimeMs == nil || *g.P50ResponseTimeMs != 205 ||
		g.P95ResponseTimeMs == nil || *g.P95ResponseTimeMs != 440 || g.MinResponseTimeMs == nil || *g.MinResponseTimeMs != 150 ||
		g.MaxResponseTimeMs == nil || *g.MaxResponseTimeMs != 900 {
		t.Errorf("row = %+v", g)
	}
	var basis string
	if err := c.getDB().QueryRow(`SELECT day_basis FROM uptime_daily_stats WHERE monitor_id = $1`, m.ID).Scan(&basis); err != nil || basis != "site" {
		t.Errorf("day_basis = %q, %v; want site", basis, err)
	}

	// A repeat rewrites the row (one row per day), and flips a legacy 'utc' row of that day to 'site'.
	if _, err := c.getDB().Exec(`UPDATE uptime_daily_stats SET day_basis = 'utc' WHERE monitor_id = $1`, m.ID); err != nil {
		t.Fatalf("make it utc: %v", err)
	}
	s.TotalChecks, s.SuccessfulChecks, s.FailedChecks, s.DegradedChecks = 274, 274, 0, 0
	s.UptimePercentage = 100
	if err := c.UpsertUptimeDailyStat(ctx, m.ID, s); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if n := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_daily_stats WHERE monitor_id = $1`, m.ID); n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
	if err := c.getDB().QueryRow(`SELECT day_basis FROM uptime_daily_stats WHERE monitor_id = $1`, m.ID).Scan(&basis); err != nil || basis != "site" {
		t.Errorf("day_basis after a repeat = %q, %v; want site", basis, err)
	}

	// Refused: counts that do not add up, a bad date, a percentage outside 0-100.
	bad := s
	bad.FailedChecks = 5
	if err := c.UpsertUptimeDailyStat(ctx, m.ID, bad); err == nil {
		t.Errorf("counts that do not add up were accepted")
	}
	bad = s
	bad.Date = "24-12-2025"
	if err := c.UpsertUptimeDailyStat(ctx, m.ID, bad); err == nil {
		t.Errorf("a bad date was accepted")
	}
	bad = s
	bad.UptimePercentage = 100.5
	if err := c.UpsertUptimeDailyStat(ctx, m.ID, bad); err == nil {
		t.Errorf("a percentage over 100 was accepted")
	}

	// Control: the ordinary site's monitor has no row of that day, and writing one there does not touch the demo's.
	if n := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_daily_stats WHERE monitor_id = $1`, o.ID); n != 0 {
		t.Errorf("the ordinary site has %d rollups it never wrote", n)
	}
	os := s
	os.TotalChecks, os.SuccessfulChecks, os.UptimePercentage = 100, 100, 100
	if err := c.UpsertUptimeDailyStat(ctx, o.ID, os); err != nil {
		t.Fatalf("ordinary upsert: %v", err)
	}
	if st, _ := c.GetUptimeDailyStats(ctx, m.ID, "2025-12-24", "2025-12-24"); len(st) != 1 || st[0].TotalChecks != 274 {
		t.Errorf("the demo's rollup changed: %+v", st)
	}
}

func TestSetSiteUptimeEnabledTouchesOnlyItsSite(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()

	if err := c.SetSiteUptimeEnabled(ctx, demo.ID, true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	read := func(id string) bool {
		var on bool
		if err := c.getDB().QueryRow(`SELECT uptime_enabled FROM sites WHERE id = $1`, id).Scan(&on); err != nil {
			t.Fatalf("read: %v", err)
		}
		return on
	}
	if !read(demo.ID) {
		t.Errorf("the demo site's flag was not set")
	}
	if read(ordinary.ID) {
		t.Errorf("the ordinary site's flag was set by a call for the demo site")
	}
	if err := c.SetSiteUptimeEnabled(ctx, demo.ID, false); err != nil || read(demo.ID) {
		t.Errorf("disable: %v, still on = %v", err, read(demo.ID))
	}
	if err := c.SetSiteUptimeEnabled(ctx, uuid.NewString(), true); err == nil {
		t.Errorf("a site that does not exist was accepted")
	}
}

func TestUpsertPerformanceConfigScheduledIsNotDueAndKeepsItsCreatedAt(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()

	created := now.AddDate(0, 0, -393)
	next := now.Add(20 * time.Hour)
	if err := c.UpsertPerformanceConfigScheduled(ctx, demo.ID, "daily", next, created); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	cfg, err := c.GetPerformanceConfig(ctx, demo.ID)
	if err != nil || cfg == nil {
		t.Fatalf("read: %v, %v", cfg, err)
	}
	if !cfg.Enabled || cfg.Frequency != "daily" || cfg.NextCheckAt == nil || !cfg.NextCheckAt.Equal(next) || !cfg.CreatedAt.Equal(created) {
		t.Errorf("config = %+v", cfg)
	}
	// Not due for the checker...
	due, err := c.GetEnabledPerformanceSitesDueForCheck(ctx)
	if err != nil {
		t.Fatalf("due: %v", err)
	}
	for _, d := range due {
		if d.SiteID == demo.ID {
			t.Errorf("the scheduled config is due")
		}
	}
	// ...which is what UpsertPerformanceConfig's enabling is not: the control.
	if _, err := c.UpsertPerformanceConfig(ctx, ordinary.ID, true, "daily"); err != nil {
		t.Fatalf("ordinary enable: %v", err)
	}
	ocfg, _ := c.GetPerformanceConfig(ctx, ordinary.ID)
	if ocfg == nil || ocfg.NextCheckAt == nil || ocfg.NextCheckAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("the ordinary enable is expected to be due at once: %+v", ocfg)
	}

	// A repeat moves the schedule and keeps the created_at of the first write.
	next2 := now.Add(30 * time.Hour)
	if err := c.UpsertPerformanceConfigScheduled(ctx, demo.ID, "daily", next2, now); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	cfg, _ = c.GetPerformanceConfig(ctx, demo.ID)
	if !cfg.NextCheckAt.Equal(next2) || !cfg.CreatedAt.Equal(created) {
		t.Errorf("after a repeat: %+v (want next %v, created %v)", cfg, next2, created)
	}
	if o, _ := c.GetPerformanceConfig(ctx, ordinary.ID); o == nil || o.NextCheckAt.Equal(next2) {
		t.Errorf("the ordinary site's schedule moved with the demo's")
	}

	// A check that is due, or nearly, is refused rather than clamped.
	if err := c.UpsertPerformanceConfigScheduled(ctx, demo.ID, "daily", time.Now().Add(30*time.Minute), created); err == nil ||
		!strings.Contains(err.Error(), "ahead") {
		t.Errorf("a next check 30 minutes away was accepted: %v", err)
	}
	if err := c.UpsertPerformanceConfigScheduled(ctx, demo.ID, "hourly", next, created); err == nil {
		t.Errorf("a frequency the table does not allow was accepted")
	}
	if cfg, _ = c.GetPerformanceConfig(ctx, demo.ID); !cfg.NextCheckAt.Equal(next2) {
		t.Errorf("a refused call changed the schedule")
	}
}

func TestCreateGSCConnectionSyncedIsFinalCredentiallessAndDemoOnly(t *testing.T) {
	c := testDB(t)
	demo, ordinary, org := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()
	created, synced := now.AddDate(0, 0, -393), now.Add(-2*time.Hour)

	conn := &GSCConnection{SiteID: demo.ID, OrgID: org, GoogleEmail: "webmaster@haldencycles.example",
		GSCProperty: "sc-domain:haldencycles.example", EncryptedTokens: []byte("must-not-be-stored"), Status: "error",
		ConnectedByUserID: surfacePtr(uuid.NewString())}
	if err := c.CreateGSCConnectionSynced(ctx, conn, created, synced); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := c.GetGSCConnection(ctx, demo.ID)
	if err != nil || got == nil {
		t.Fatalf("read: %v, %v", got, err)
	}
	if got.Status != "active" || got.RetryCount != 0 || got.ErrorMessage != nil || len(got.EncryptedTokens) != 0 || got.ConnectedByUserID != nil {
		t.Errorf("not in its final credential-less state: %+v", got)
	}
	if got.LastSyncedAt == nil || !got.LastSyncedAt.Equal(synced) || got.LastAttemptAt == nil || !got.LastAttemptAt.Equal(synced) ||
		!got.CreatedAt.Equal(created) || got.FullSyncRequestedAt != nil || got.GSCDailyBackfilledAt != nil {
		t.Errorf("instants/flags = %+v", got)
	}
	if got.ID != syncedConnectionID("gsc", demo.ID) || conn.ID != got.ID {
		t.Errorf("id = %s (conn.ID %s), want the deterministic one", got.ID, conn.ID)
	}
	// Not due for the syncer, and no grant holder.
	due, _ := c.ListGSCConnectionsDueSync(ctx)
	for _, d := range due {
		if d.SiteID == demo.ID {
			t.Errorf("the demo connection is due for the syncer")
		}
	}
	if n, err := c.CountGSCGrantHolders(ctx, "webmaster@haldencycles.example", ordinary.ID); err != nil || n != 0 {
		t.Errorf("grant holders = %d, %v; an empty credential is never a grant", n, err)
	}

	// A repeat changes nothing.
	conn2 := *conn
	conn2.GSCProperty = "sc-domain:other.example"
	if err := c.CreateGSCConnectionSynced(ctx, &conn2, now.AddDate(0, 0, -1), now.Add(-time.Minute)); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	again, _ := c.GetGSCConnection(ctx, demo.ID)
	if again.GSCProperty != got.GSCProperty || !again.CreatedAt.Equal(created) || !again.LastSyncedAt.Equal(synced) {
		t.Errorf("a repeat changed the row: %+v", again)
	}

	// Refusals; the ordinary site is the control that the demo gate is what lets the first call through.
	oc := &GSCConnection{SiteID: ordinary.ID, OrgID: org, GoogleEmail: "webmaster@haldencycles.example", GSCProperty: "sc-domain:x.example"}
	if err := c.CreateGSCConnectionSynced(ctx, oc, created, synced); err == nil || !strings.Contains(err.Error(), "not the demo site") {
		t.Errorf("an ordinary site took a credential-less connection: %v", err)
	}
	if got, _ := c.GetGSCConnection(ctx, ordinary.ID); got != nil {
		t.Errorf("a connection exists on the ordinary site")
	}
	real := *conn
	real.SiteID, real.GoogleEmail = demo.ID, "someone@gmail.com"
	if err := c.CreateGSCConnectionSynced(ctx, &real, created, synced); err == nil {
		t.Errorf("a real Google address was accepted")
	}
	if err := c.CreateGSCConnectionSynced(ctx, conn, synced, created); err == nil {
		t.Errorf("last_synced_at before created_at was accepted")
	}
	if err := c.CreateGSCConnectionSynced(ctx, conn, created, time.Now().Add(time.Hour)); err == nil {
		t.Errorf("a last_synced_at in the future was accepted")
	}
}

func surfacePtr[T any](v T) *T { return &v }

func TestCreateBunnyConnectionSyncedIsFinalCredentiallessAndDemoOnly(t *testing.T) {
	c := testDB(t)
	demo, ordinary, org := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()
	created, synced := now.AddDate(0, 0, -393), now.Add(-90*time.Minute)

	conn := &BunnyConnection{SiteID: demo.ID, OrgID: org, PullZoneID: 4412096, PullZoneName: "haldencycles",
		EncryptedAPIKey: []byte("must-not-be-stored"), Status: "error"}
	if err := c.CreateBunnyConnectionSynced(ctx, conn, created, synced); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := c.GetBunnyConnection(ctx, demo.ID)
	if err != nil || got == nil {
		t.Fatalf("read: %v, %v", got, err)
	}
	if got.Status != "active" || got.ErrorMessage != nil || len(got.EncryptedAPIKey) != 0 || got.FullSyncRequestedAt != nil ||
		got.PullZoneID != 4412096 || got.PullZoneName != "haldencycles" {
		t.Errorf("not in its final credential-less state: %+v", got)
	}
	if got.LastSyncedAt == nil || !got.LastSyncedAt.Equal(synced) || !got.CreatedAt.Equal(created) {
		t.Errorf("instants = %+v", got)
	}
	if got.ID != syncedConnectionID("bunny", demo.ID) {
		t.Errorf("id = %s, want the deterministic one", got.ID)
	}
	due, _ := c.ListBunnyConnectionsDueSync(ctx)
	for _, d := range due {
		if d.SiteID == demo.ID {
			t.Errorf("the demo connection is due for the syncer")
		}
	}
	conn2 := *conn
	conn2.PullZoneName = "other"
	if err := c.CreateBunnyConnectionSynced(ctx, &conn2, now.AddDate(0, 0, -1), now.Add(-time.Minute)); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if again, _ := c.GetBunnyConnection(ctx, demo.ID); again.PullZoneName != "haldencycles" || !again.CreatedAt.Equal(created) {
		t.Errorf("a repeat changed the row: %+v", again)
	}
	oc := &BunnyConnection{SiteID: ordinary.ID, OrgID: org, PullZoneID: 1, PullZoneName: "x"}
	if err := c.CreateBunnyConnectionSynced(ctx, oc, created, synced); err == nil || !strings.Contains(err.Error(), "not the demo site") {
		t.Errorf("an ordinary site took a credential-less connection: %v", err)
	}
	if got, _ := c.GetBunnyConnection(ctx, ordinary.ID); got != nil {
		t.Errorf("a connection exists on the ordinary site")
	}
}

func TestCreateBingConnectionSyncedIsFinalCredentiallessAndDemoOnly(t *testing.T) {
	c := testDB(t)
	demo, ordinary, org := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()
	created, synced := now.AddDate(0, 0, -200), now.Add(-5*time.Hour)

	conn := &BingConnection{SiteID: demo.ID, OrgID: org, SiteURL: "https://haldencycles.example/",
		EncryptedAPIKey: []byte("must-not-be-stored"), Status: "error"}
	if err := c.CreateBingConnectionSynced(ctx, conn, created, synced); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := c.GetBingConnection(ctx, demo.ID)
	if err != nil || got == nil {
		t.Fatalf("read: %v, %v", got, err)
	}
	if got.Status != "active" || got.ErrorMessage != nil || len(got.EncryptedAPIKey) != 0 || got.SiteURL != "https://haldencycles.example/" {
		t.Errorf("not in its final credential-less state: %+v", got)
	}
	if got.LastSyncedAt == nil || !got.LastSyncedAt.Equal(synced) || !got.CreatedAt.Equal(created) {
		t.Errorf("instants = %+v", got)
	}
	if got.ID != syncedConnectionID("bing", demo.ID) {
		t.Errorf("id = %s, want the deterministic one", got.ID)
	}
	due, _ := c.ListBingConnectionsDueSync(ctx)
	for _, d := range due {
		if d.SiteID == demo.ID {
			t.Errorf("the demo connection is due for the syncer")
		}
	}
	// A repeat changes nothing (ConnectBingConnection would replace the property, the key and the error state).
	conn2 := *conn
	conn2.SiteURL = "https://other.example/"
	if err := c.CreateBingConnectionSynced(ctx, &conn2, now.AddDate(0, 0, -1), now.Add(-time.Minute)); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if again, _ := c.GetBingConnection(ctx, demo.ID); again.SiteURL != "https://haldencycles.example/" || !again.CreatedAt.Equal(created) ||
		again.LastSyncedAt == nil || !again.LastSyncedAt.Equal(synced) {
		t.Errorf("a repeat changed the row: %+v", again)
	}
	oc := &BingConnection{SiteID: ordinary.ID, OrgID: org, SiteURL: "https://x.example/"}
	if err := c.CreateBingConnectionSynced(ctx, oc, created, synced); err == nil || !strings.Contains(err.Error(), "not the demo site") {
		t.Errorf("an ordinary site took a credential-less connection: %v", err)
	}
	if got, _ := c.GetBingConnection(ctx, ordinary.ID); got != nil {
		t.Errorf("a connection exists on the ordinary site")
	}
}

func TestDeleteSearchRowsBeforeKeepsLaterDaysAndOtherSites(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	surfaceEnsureSearchPartitions(t, c, 4)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	old, mid, recent := today.AddDate(0, 0, -100), today.AddDate(0, 0, -50), today.AddDate(0, 0, -5)

	for _, site := range []string{demo.ID, ordinary.ID} {
		for _, d := range []time.Time{old, mid, recent} {
			if err := c.UpsertGSCDaily(ctx, site, d, 3, 60, 0.05, 12.3); err != nil {
				t.Fatalf("daily: %v", err)
			}
			if err := c.UpsertGSCData(ctx, site, d, "gravel bike", "https://haldencycles.example/bikes/gravel", 60, 3, 0.05, 9.1); err != nil {
				t.Fatalf("data: %v", err)
			}
			if err := c.UpsertGSCCountry(ctx, site, d, "nor", 2, 40, 0.05, 11); err != nil {
				t.Fatalf("country: %v", err)
			}
			if err := c.UpsertGSCDevice(ctx, site, d, "MOBILE", 2, 40, 0.05, 11); err != nil {
				t.Fatalf("device: %v", err)
			}
		}
	}
	tables := []string{"gsc_daily", "gsc_data", "gsc_countries", "gsc_devices"}
	count := func(table, site string) int {
		return surfaceCountRows(t, c, `SELECT COUNT(*) FROM `+table+` WHERE site_id = $1`, site)
	}
	for _, tb := range tables {
		if count(tb, demo.ID) != 3 || count(tb, ordinary.ID) != 3 {
			t.Fatalf("%s: setup holds %d / %d rows, want 3 / 3", tb, count(tb, demo.ID), count(tb, ordinary.ID))
		}
	}

	// The horizon is mid: the day before it goes, mid and later stay, and only for the demo site.
	if err := c.DeleteSearchRowsBefore(ctx, demo.ID, mid); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, tb := range tables {
		if got := count(tb, demo.ID); got != 2 {
			t.Errorf("%s: demo rows = %d, want 2 (mid and recent)", tb, got)
		}
		if got := count(tb, ordinary.ID); got != 3 {
			t.Errorf("%s: the ordinary site lost rows: %d, want 3", tb, got)
		}
		if n := surfaceCountRows(t, c, `SELECT COUNT(*) FROM `+tb+` WHERE site_id = $1 AND date = $2::date`, demo.ID, mid.Format("2006-01-02")); n != 1 {
			t.Errorf("%s: the horizon day itself was deleted (%d rows)", tb, n)
		}
	}
	// Idempotent.
	if err := c.DeleteSearchRowsBefore(ctx, demo.ID, mid); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if got := count("gsc_data", demo.ID); got != 2 {
		t.Errorf("a repeat changed the rows: %d", got)
	}
	if err := c.DeleteSearchRowsBefore(ctx, "not-a-uuid", mid); err == nil {
		t.Errorf("a non-uuid site id was accepted")
	}
}

func TestDeleteBingDailyBeforeKeepsLaterDaysAndOtherSites(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	old, mid, recent := today.AddDate(0, 0, -300), today.AddDate(0, 0, -90), today.AddDate(0, 0, -3)

	for _, site := range []string{demo.ID, ordinary.ID} {
		for _, d := range []time.Time{old, mid, recent} {
			if err := c.UpsertBingDaily(ctx, site, d, 4, 140); err != nil {
				t.Fatalf("upsert: %v", err)
			}
		}
	}
	if err := c.DeleteBingDailyBefore(ctx, demo.ID, mid); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM bing_daily WHERE site_id = $1`, demo.ID); got != 2 {
		t.Errorf("demo rows = %d, want 2", got)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM bing_daily WHERE site_id = $1 AND date = $2::date`, demo.ID, mid.Format("2006-01-02")); got != 1 {
		t.Errorf("the horizon day itself was deleted")
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM bing_daily WHERE site_id = $1`, ordinary.ID); got != 3 {
		t.Errorf("the ordinary site lost rows: %d, want 3", got)
	}
	if err := c.DeleteBingDailyBefore(ctx, "not-a-uuid", mid); err == nil {
		t.Errorf("a non-uuid site id was accepted")
	}
}

func TestDeleteUptimeHistoryBeforeTrimsRollupsAndIncidentsOfOneMonitor(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	now := surfaceNow()

	m := surfaceMonitorFor(demo.ID, now.AddDate(0, 0, -500), now)
	o := surfaceMonitorFor(ordinary.ID, now.AddDate(0, 0, -500), now)
	for _, x := range []*UptimeMonitor{m, o} {
		if err := c.InsertUptimeMonitorWithID(ctx, x); err != nil {
			t.Fatalf("insert monitor: %v", err)
		}
	}
	horizon := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -365)
	days := []time.Time{horizon.AddDate(0, 0, -30), horizon.AddDate(0, 0, -1), horizon, horizon.AddDate(0, 0, 10)}
	for _, mon := range []string{m.ID, o.ID} {
		for _, d := range days {
			s := UptimeDailyStat{Date: d.Format("2006-01-02"), TotalChecks: 274, SuccessfulChecks: 274, AvgResponseTimeMs: 210, UptimePercentage: 100}
			if err := c.UpsertUptimeDailyStat(ctx, mon, s); err != nil {
				t.Fatalf("daily: %v", err)
			}
		}
		for i, d := range days {
			start := d.Add(9 * time.Hour)
			r := UptimeIncidentRow{ID: uuid.NewString(), MonitorID: mon, StartedAt: start, EndedAt: start.Add(10 * time.Minute), Status: "down", FailedChecks: 2 + i}
			if err := c.UpsertClosedUptimeIncident(ctx, r); err != nil {
				t.Fatalf("incident: %v", err)
			}
		}
	}

	// The horizon is written the way the generator writes it: a site-local midnight, whose calendar date is the day.
	oslo, _ := time.LoadLocation("Europe/Oslo")
	before := time.Date(horizon.Year(), horizon.Month(), horizon.Day(), 0, 0, 0, 0, oslo)
	if err := c.DeleteUptimeHistoryBefore(ctx, m.ID, before); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_daily_stats WHERE monitor_id = $1`, m.ID); got != 2 {
		t.Errorf("demo rollups = %d, want 2 (the horizon day and later)", got)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_daily_stats WHERE monitor_id = $1 AND date = $2::date`, m.ID, horizon.Format("2006-01-02")); got != 1 {
		t.Errorf("the horizon day's rollup was deleted")
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_incidents WHERE monitor_id = $1`, m.ID); got != 2 {
		t.Errorf("demo incidents = %d, want 2 (those that ended after the horizon)", got)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_daily_stats WHERE monitor_id = $1`, o.ID); got != 4 {
		t.Errorf("the ordinary monitor's rollups changed: %d, want 4", got)
	}
	if got := surfaceCountRows(t, c, `SELECT COUNT(*) FROM uptime_incidents WHERE monitor_id = $1`, o.ID); got != 4 {
		t.Errorf("the ordinary monitor's incidents changed: %d, want 4", got)
	}
	if err := c.DeleteUptimeHistoryBefore(ctx, "not-a-uuid", before); err == nil {
		t.Errorf("a non-uuid monitor id was accepted")
	}
}

func TestListGSCDailyDatesReadsGSCDailyWhateverTheWatermarkSays(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	surfaceEnsureSearchPartitions(t, c, 2)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	d := func(n int) time.Time { return today.AddDate(0, 0, -n) }

	// No connection, so no watermark: GetGSCDailyTotals would read gsc_data and see nothing of these.
	for _, site := range []string{demo.ID, ordinary.ID} {
		for _, n := range []int{9, 5, 4, 2} {
			if err := c.UpsertGSCDaily(ctx, site, d(n), 3, 60, 0.05, 12); err != nil {
				t.Fatalf("daily: %v", err)
			}
		}
	}
	if err := c.UpsertGSCDaily(ctx, ordinary.ID, d(3), 1, 10, 0.1, 12); err != nil {
		t.Fatalf("daily: %v", err)
	}
	got, err := c.ListGSCDailyDates(ctx, demo.ID, d(9), d(2))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := []string{d(9).Format("2006-01-02"), d(5).Format("2006-01-02"), d(4).Format("2006-01-02"), d(2).Format("2006-01-02")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("dates = %v, want %v (oldest first, the ordinary site's d-3 not among them)", got, want)
	}
	// Both bounds are inclusive and the range is honoured.
	if got, _ := c.ListGSCDailyDates(ctx, demo.ID, d(5), d(4)); len(got) != 2 {
		t.Errorf("d-5..d-4 = %v, want 2 dates", got)
	}
	if got, _ := c.ListGSCDailyDates(ctx, demo.ID, d(8), d(6)); len(got) != 0 {
		t.Errorf("d-8..d-6 = %v, want none", got)
	}
	// Control: the ordinary site's own dates.
	if got, _ := c.ListGSCDailyDates(ctx, ordinary.ID, d(9), d(2)); len(got) != 5 {
		t.Errorf("the ordinary site lists %v, want its 5 dates", got)
	}
	if _, err := c.ListGSCDailyDates(ctx, "not-a-uuid", d(9), d(2)); err == nil {
		t.Errorf("a non-uuid site id was accepted")
	}
}

// surfaceEnsureFinePartitions creates the monthly partitions of the finer Search Console tables (migration 294) from
// monthsBack months ago to next month, as surfaceEnsureSearchPartitions does for the four older tables.
func surfaceEnsureFinePartitions(t *testing.T, c *Client, monthsBack int) {
	t.Helper()
	for i := -monthsBack; i <= 1; i++ {
		for _, fn := range []string{"create_monthly_partition_gsc_totals", "create_monthly_partition_gsc_rows"} {
			if _, err := c.getDB().Exec(`SELECT `+fn+`($1)`, i); err != nil {
				t.Fatalf("%s(%d): %v", fn, i, err)
			}
		}
	}
}

func TestListGSCTotalsDatesReadsOneKindOfOneSite(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	surfaceEnsureFinePartitions(t, c, 2)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	d := func(n int) time.Time { return today.AddDate(0, 0, -n) }
	cell := func(n int, country string) GSCTotalRow {
		return GSCTotalRow{Date: d(n), Country: country, Device: "MOBILE", Clicks: 1, Impressions: 9, Position: 4}
	}

	// Two cells on d-5: a day is listed once. Another kind on d-4 and another site on d-3 are not the demo's web days.
	if err := c.UpsertGSCTotals(ctx, demo.ID, "web", []GSCTotalRow{cell(9, "nor"), cell(5, "nor"), cell(5, "swe"), cell(2, "nor")}); err != nil {
		t.Fatalf("web totals: %v", err)
	}
	if err := c.UpsertGSCTotals(ctx, demo.ID, "image", []GSCTotalRow{cell(4, "nor")}); err != nil {
		t.Fatalf("image totals: %v", err)
	}
	if err := c.UpsertGSCTotals(ctx, ordinary.ID, "web", []GSCTotalRow{cell(3, "nor")}); err != nil {
		t.Fatalf("the ordinary site's totals: %v", err)
	}
	got, err := c.ListGSCTotalsDates(ctx, demo.ID, "web", d(9), d(2))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := []string{d(9).Format("2006-01-02"), d(5).Format("2006-01-02"), d(2).Format("2006-01-02")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("dates = %v, want %v (oldest first, each once, the image day and the ordinary site's day not among them)", got, want)
	}
	// Both bounds are inclusive and the range is honoured.
	if got, _ := c.ListGSCTotalsDates(ctx, demo.ID, "web", d(5), d(2)); len(got) != 2 {
		t.Errorf("d-5..d-2 = %v, want 2 dates", got)
	}
	if got, _ := c.ListGSCTotalsDates(ctx, demo.ID, "web", d(8), d(6)); len(got) != 0 {
		t.Errorf("d-8..d-6 = %v, want none", got)
	}
	// Controls: the other kind and the ordinary site read their own days.
	if got, _ := c.ListGSCTotalsDates(ctx, demo.ID, "image", d(9), d(2)); len(got) != 1 {
		t.Errorf("the image kind lists %v, want its one date", got)
	}
	if got, _ := c.ListGSCTotalsDates(ctx, ordinary.ID, "web", d(9), d(2)); len(got) != 1 {
		t.Errorf("the ordinary site lists %v, want its one date", got)
	}
	if _, err := c.ListGSCTotalsDates(ctx, "not-a-uuid", "web", d(9), d(2)); err == nil {
		t.Errorf("a non-uuid site id was accepted")
	}
}

func TestListGSCIndexCheckDaysReadsOneSite(t *testing.T) {
	c := testDB(t)
	demo, ordinary, _ := surfaceSeedDemoAndOrdinary(t, c)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	d := func(n int) time.Time { return today.AddDate(0, 0, -n) }
	check := func(path string) GSCIndexCheck {
		return GSCIndexCheck{Path: path, URL: "https://haldencycles.example" + path, State: "indexed", Verdict: "PASS",
			Coverage: "Submitted and indexed"}
	}

	// Two pages a day: a day is listed once. The ordinary site's d-5 is not the demo's.
	for _, n := range []int{7, 3} {
		if err := c.UpsertGSCIndexChecks(ctx, demo.ID, d(n), []GSCIndexCheck{check("/"), check("/bikes")}); err != nil {
			t.Fatalf("checks: %v", err)
		}
	}
	if err := c.UpsertGSCIndexChecks(ctx, ordinary.ID, d(5), []GSCIndexCheck{check("/")}); err != nil {
		t.Fatalf("the ordinary site's checks: %v", err)
	}
	got, err := c.ListGSCIndexCheckDays(ctx, demo.ID, d(7), d(3))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := []string{d(7).Format("2006-01-02"), d(3).Format("2006-01-02")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("days = %v, want %v (oldest first, each once, the ordinary site's d-5 not among them)", got, want)
	}
	// Both bounds are inclusive and the range is honoured.
	if got, _ := c.ListGSCIndexCheckDays(ctx, demo.ID, d(3), d(3)); len(got) != 1 {
		t.Errorf("d-3..d-3 = %v, want 1 day", got)
	}
	if got, _ := c.ListGSCIndexCheckDays(ctx, demo.ID, d(6), d(4)); len(got) != 0 {
		t.Errorf("d-6..d-4 = %v, want none", got)
	}
	// Control: the ordinary site's own day.
	if got, _ := c.ListGSCIndexCheckDays(ctx, ordinary.ID, d(7), d(3)); len(got) != 1 {
		t.Errorf("the ordinary site lists %v, want its one day", got)
	}
	if _, err := c.ListGSCIndexCheckDays(ctx, "not-a-uuid", d(7), d(3)); err == nil {
		t.Errorf("a non-uuid site id was accepted")
	}
}
