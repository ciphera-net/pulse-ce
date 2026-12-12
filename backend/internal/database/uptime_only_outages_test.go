package database

import (
	"context"
	"testing"
	"time"
)

// Integration tests for the rule of 23-11-2026: only an outage counts (migration 275). A check is up, down or
// inconclusive; an episode is a run of ONE confirmed status; availability is up over up plus down. Self-skip
// without TEST_DATABASE_URL; selected in CI by the baseline's TestUptime.

// insertCheckFull is insertCheckAt with a status code, for the rows whose code is what the page shows.
func insertCheckFull(t *testing.T, c *Client, monitorID string, at time.Time, raw, effective string, responseMs, code *int) {
	t.Helper()
	if _, err := c.getDB().Exec(`
		INSERT INTO uptime_checks (monitor_id, status, effective_status, response_time_ms, status_code, checked_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		monitorID, raw, effective, responseMs, code, at); err != nil {
		t.Fatalf("insertCheckFull: %v", err)
	}
}

func setMonitorState(t *testing.T, c *Client, monitorID, lastStatus string, lastCheckedAt time.Time, enabled bool) {
	t.Helper()
	if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET last_status = $2, last_checked_at = $3, enabled = $4 WHERE id = $1`,
		monitorID, lastStatus, lastCheckedAt, enabled); err != nil {
		t.Fatalf("setMonitorState: %v", err)
	}
}

type episodeRow struct {
	Status       string
	StartedAt    time.Time
	EndedAt      *time.Time
	FailedChecks int
}

func episodesOf(t *testing.T, c *Client, monitorID string) []episodeRow {
	t.Helper()
	rows, err := c.getDB().Query(`SELECT status, started_at, ended_at, failed_checks FROM uptime_incidents WHERE monitor_id = $1 ORDER BY started_at, ended_at NULLS LAST`, monitorID)
	if err != nil {
		t.Fatalf("episodesOf: %v", err)
	}
	defer rows.Close()
	var out []episodeRow
	for rows.Next() {
		var e episodeRow
		if err := rows.Scan(&e.Status, &e.StartedAt, &e.EndedAt, &e.FailedChecks); err != nil {
			t.Fatalf("episodesOf scan: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("episodesOf rows: %v", err)
	}
	return out
}

// An episode is a run of one status, and a recovery knows whether the run of trouble it ends held an outage.
//
// MUST FAIL ON: an open episode upgraded in place when the monitor's trouble changes kind (the outage would date
// back to the bot check, or run on through it); a recovery from "couldn't check" that forgets the outage before
// it; time the checker could not see the site counted into the outage's seconds; a chain that jumps a gap.
func TestUptimeEpisodeIsOneStatus(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID).ID
	ctx := context.Background()

	t0 := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	t1, t2, t3, t4 := t0.Add(20*time.Minute), t0.Add(25*time.Minute), t0.Add(50*time.Minute), t0.Add(80*time.Minute)
	blocked, timeout := "bot check: cloudflare (status 403)", "request failed: context deadline exceeded"

	// A bot check from t0; the site goes down at t1 (a second confirmation at t2); from t3 the bot check answers
	// again; at t4 the site answers.
	if s, err := c.UpsertOpenUptimeIncident(ctx, m, t0, "inconclusive", intPtr(403), &blocked); err != nil || !s.Equal(t0) {
		t.Fatalf("open couldn't-check: %v %v", s, err)
	}
	if s, err := c.UpsertOpenUptimeIncident(ctx, m, t1, "down", nil, &timeout); err != nil || !s.Equal(t1) {
		t.Fatalf("the outage must start at its own confirmation %v, got %v (%v)", t1, s, err)
	}
	if s, err := c.UpsertOpenUptimeIncident(ctx, m, t2, "down", nil, &timeout); err != nil || !s.Equal(t1) {
		t.Fatalf("a second confirmation of the open outage must answer its start %v, got %v (%v)", t1, s, err)
	}
	if s, err := c.UpsertOpenUptimeIncident(ctx, m, t3, "inconclusive", intPtr(403), &blocked); err != nil || !s.Equal(t3) {
		t.Fatalf("couldn't-check after the outage: %v %v", s, err)
	}
	closed, err := c.CloseUptimeIncident(ctx, m, t4)
	if err != nil || closed == nil || closed.Status != "inconclusive" {
		t.Fatalf("the recovery closes the open couldn't-check episode: %+v %v", closed, err)
	}

	eps := episodesOf(t, c, m)
	want := []struct {
		status     string
		start, end time.Time
	}{{"inconclusive", t0, t1}, {"down", t1, t3}, {"inconclusive", t3, t4}}
	if len(eps) != len(want) {
		t.Fatalf("episodes = %+v, want three, one per run", eps)
	}
	for i, w := range want {
		if eps[i].Status != w.status || !eps[i].StartedAt.Equal(w.start) || eps[i].EndedAt == nil || !eps[i].EndedAt.Equal(w.end) {
			t.Errorf("episode %d = %+v, want %s %v to %v", i, eps[i], w.status, w.start, w.end)
		}
	}

	chain, err := c.GetUptimeOutageEndingAt(ctx, m, t4)
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	if !chain.ReachedDown || !chain.FirstDownAt.Equal(t1) {
		t.Errorf("chain = %+v, want an outage first confirmed at %v: the reader got a \"down\" for it", chain, t1)
	}
	if wantSeconds := int(t3.Sub(t1).Seconds()); chain.DownSeconds != wantSeconds {
		t.Errorf("down seconds = %d, want %d (the outage only, not the bot checks around it)", chain.DownSeconds, wantSeconds)
	}
	// * What opened the first outage (phase 7: a recovery's alert names its cause): the outage's own first check, never
	// * the bot check's answer around it.
	if chain.FirstDownMessage == nil || *chain.FirstDownMessage != timeout || chain.FirstDownCode != nil {
		t.Errorf("first down = %v %v, want the outage's own first failure %q and no code", chain.FirstDownMessage, chain.FirstDownCode, timeout)
	}

	// A run that never reached down owes no "back online".
	m2 := seedUptimeMonitor(t, c, site.ID).ID
	if _, err := c.UpsertOpenUptimeIncident(ctx, m2, t0, "inconclusive", intPtr(429), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CloseUptimeIncident(ctx, m2, t1); err != nil {
		t.Fatal(err)
	}
	if chain, err := c.GetUptimeOutageEndingAt(ctx, m2, t1); err != nil || chain.ReachedDown || chain.DownSeconds != 0 {
		t.Errorf("a couldn't-check run alone: %+v %v, want no outage", chain, err)
	}

	// A gap breaks the chain: an outage that ended, healthy time, then a bot check that ends now.
	m3 := seedUptimeMonitor(t, c, site.ID).ID
	if _, err := c.UpsertOpenUptimeIncident(ctx, m3, t0, "down", nil, &timeout); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CloseUptimeIncident(ctx, m3, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpsertOpenUptimeIncident(ctx, m3, t2, "inconclusive", intPtr(403), &blocked); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CloseUptimeIncident(ctx, m3, t3); err != nil {
		t.Fatal(err)
	}
	if chain, err := c.GetUptimeOutageEndingAt(ctx, m3, t3); err != nil || chain.ReachedDown {
		t.Errorf("an earlier, already-recovered outage joined a later run: %+v %v", chain, err)
	}
	if chain, err := c.GetUptimeOutageEndingAt(ctx, m3, t1); err != nil || !chain.ReachedDown || !chain.FirstDownAt.Equal(t0) {
		t.Errorf("the first run's own recovery: %+v %v, want its outage from %v", chain, err, t0)
	}

	// An outage that opened on a server error carries its code.
	m4 := seedUptimeMonitor(t, c, site.ID).ID
	serverError := "unexpected status code: 503 (expected 200)"
	if _, err := c.UpsertOpenUptimeIncident(ctx, m4, t0, "down", intPtr(503), &serverError); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CloseUptimeIncident(ctx, m4, t1); err != nil {
		t.Fatal(err)
	}
	if chain, err := c.GetUptimeOutageEndingAt(ctx, m4, t1); err != nil || chain.FirstDownCode == nil || *chain.FirstDownCode != 503 {
		t.Errorf("an outage opened by a 503: %+v %v, want its code 503", chain, err)
	}
}

// The level-triggered repair never dates a reopened episode into one that already ended. Found in production on
// 23-11-2026: a monitor turned off and on again inside one bad run had two episodes over the same weeks.
//
// MUST FAIL ON: the open rule starting the new episode at the first bad check of the run (inside the closed one).
func TestUptimeReconcileNeverOverlaps(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID).ID
	ctx := context.Background()

	base := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * 5 * time.Minute) }
	for i := 0; i < 6; i++ {
		insertCheckAt(t, c, m, at(i), "down", "down", nil)
	}
	if _, err := c.UpsertOpenUptimeIncident(ctx, m, at(0), "down", nil, nil); err != nil {
		t.Fatal(err)
	}

	// Turned off after the third check: the repair closes the episode at the monitor's last observation.
	setMonitorState(t, c, m, "down", at(2), false)
	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatalf("reconcile (off): %v", err)
	}
	// Turned on again, still down, three more checks in: no open episode, so the repair opens one.
	setMonitorState(t, c, m, "down", at(5), true)
	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatalf("reconcile (on again): %v", err)
	}

	eps := episodesOf(t, c, m)
	if len(eps) != 2 {
		t.Fatalf("episodes = %+v, want the closed one and the reopened one", eps)
	}
	first, second := eps[0], eps[1]
	if first.EndedAt == nil || !first.EndedAt.Equal(at(2)) {
		t.Fatalf("first episode = %+v, want it closed at the last observation %v", first, at(2))
	}
	if second.EndedAt != nil {
		t.Fatalf("second episode = %+v, want it open", second)
	}
	if second.StartedAt.Before(*first.EndedAt) {
		t.Fatalf("the reopened episode starts %v, inside the one that ended %v: the same time is charged twice", second.StartedAt, *first.EndedAt)
	}
	if !second.StartedAt.Equal(at(2)) {
		t.Errorf("the reopened episode starts %v, want %v, where the first one ended (the run never broke)", second.StartedAt, at(2))
	}

	// Idempotent.
	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatal(err)
	}
	if again := episodesOf(t, c, m); len(again) != 2 {
		t.Errorf("a second pass changed the episodes: %+v", again)
	}
}

// The repair splits an episode whose monitor moved to another kind of trouble while the transition write was lost.
//
// MUST FAIL ON: the open couldn't-check episode left open (or closed late) when the monitor is confirmed down, or
// the outage dated back to the bot check.
func TestUptimeReconcileSplitsKinds(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID).ID
	ctx := context.Background()

	base := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * 5 * time.Minute) }
	insertCheckFull(t, c, m, at(0), "inconclusive", "inconclusive", intPtr(100), intPtr(403))
	insertCheckFull(t, c, m, at(1), "inconclusive", "inconclusive", intPtr(100), intPtr(403))
	// Two timeouts in the grace (the monitor still shows couldn't check), the third confirms the outage.
	insertCheckAt(t, c, m, at(2), "down", "inconclusive", nil)
	insertCheckAt(t, c, m, at(3), "down", "inconclusive", nil)
	insertCheckAt(t, c, m, at(4), "down", "down", nil)
	insertCheckAt(t, c, m, at(5), "down", "down", nil)
	if _, err := c.UpsertOpenUptimeIncident(ctx, m, at(0), "inconclusive", intPtr(403), nil); err != nil {
		t.Fatal(err)
	}
	setMonitorState(t, c, m, "down", at(5), true) // the checker's own split at at(4) never landed

	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	eps := episodesOf(t, c, m)
	if len(eps) != 2 {
		t.Fatalf("episodes = %+v, want the couldn't-check run and the outage", eps)
	}
	if eps[0].Status != "inconclusive" || eps[0].EndedAt == nil || !eps[0].EndedAt.Equal(at(4)) || eps[0].FailedChecks != 4 {
		t.Errorf("couldn't-check episode = %+v, want it closed at %v, the first check confirmed otherwise, with its 4 checks", eps[0], at(4))
	}
	if eps[1].Status != "down" || !eps[1].StartedAt.Equal(at(4)) || eps[1].EndedAt != nil {
		t.Errorf("outage = %+v, want it open from %v, the check that confirmed it", eps[1], at(4))
	}
}

// Availability is up over up plus down, and a challenge page's response time is not the site's.
//
// MUST FAIL ON: an inconclusive (or legacy degraded) check counted against availability; its response time in the
// day's average or percentiles; a day of nothing but inconclusive checks claiming a response time.
func TestUptimeDailyStatsCountOnlyOutages(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID).ID
	ctx := context.Background()

	day := time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return day.Add(time.Duration(i) * 30 * time.Minute) }
	n := 0
	for i := 0; i < 6; i++ { // six healthy checks, 200 ms each
		insertCheckFull(t, c, m, at(n), "up", "up", intPtr(200), intPtr(200))
		n++
	}
	for i := 0; i < 2; i++ { // two confirmed timeouts
		insertCheckAt(t, c, m, at(n), "down", "down", nil)
		n++
	}
	for i := 0; i < 4; i++ { // four bot checks, answered by the firewall in 90 ms
		insertCheckFull(t, c, m, at(n), "inconclusive", "inconclusive", intPtr(90), intPtr(403))
		n++
	}
	// One bot check in the grace period: it showed as up, and its 90 ms is still not the site's.
	insertCheckFull(t, c, m, at(n), "inconclusive", "up", intPtr(90), intPtr(403))
	n++
	// One row from before the rule.
	insertCheckFull(t, c, m, at(n), "degraded", "degraded", intPtr(6000), intPtr(200))

	const dayStr = "2026-07-14"
	if err := c.AggregateUptimeDailyStats(ctx, m, dayStr, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	stats, err := c.GetUptimeDailyStats(ctx, m, dayStr, dayStr)
	if err != nil || len(stats) != 1 {
		t.Fatalf("daily stats: %+v %v", stats, err)
	}
	s := stats[0]
	if s.TotalChecks != 14 || s.SuccessfulChecks != 7 || s.FailedChecks != 2 || s.InconclusiveChecks != 4 || s.DegradedChecks != 1 {
		t.Fatalf("counts = total %d, up %d, down %d, inconclusive %d, degraded %d; want 14, 7, 2, 4, 1",
			s.TotalChecks, s.SuccessfulChecks, s.FailedChecks, s.InconclusiveChecks, s.DegradedChecks)
	}
	// 7 up of 9 counted: 77.78. With the old rule (up over all 14) it read 50.00.
	if s.UptimePercentage < 77.77 || s.UptimePercentage > 77.79 {
		t.Errorf("uptime percentage = %v, want 77.78 (7 up of the 9 checks that saw the site)", s.UptimePercentage)
	}
	// Timed samples: six at 200 ms and the legacy one at 6000 ms. The five 90 ms challenge answers stay out.
	if wantAvg := (6*200.0 + 6000.0) / 7; s.AvgResponseTimeMs < wantAvg-0.01 || s.AvgResponseTimeMs > wantAvg+0.01 {
		t.Errorf("avg = %v, want %v: a challenge page's time is the firewall's, not the site's", s.AvgResponseTimeMs, wantAvg)
	}
	if s.MinResponseTimeMs == nil || *s.MinResponseTimeMs != 200 {
		t.Errorf("min = %s, want 200 (not the 90 ms of a challenge)", fmtIntPtr(s.MinResponseTimeMs))
	}

	// The same day read hour by hour: the counts add up and the challenge hours carry no response time.
	buckets, err := c.GetUptimeResponseTimeBucketsFromChecks(ctx, m, day, day.AddDate(0, 0, 1), "UTC")
	if err != nil {
		t.Fatalf("hourly buckets: %v", err)
	}
	var inconclusive, down, samples int
	for _, b := range buckets {
		inconclusive += b.InconclusiveChecks
		down += b.FailedChecks
		samples += b.Samples
		if b.InconclusiveChecks == b.Samples && b.AvgResponseTimeMs != nil {
			t.Errorf("the hour %v holds only bot checks and still claims %v ms", b.BucketStart, *b.AvgResponseTimeMs)
		}
	}
	if samples != 14 || inconclusive != 4 || down != 2 {
		t.Errorf("hourly totals = %d samples, %d inconclusive, %d down; want 14, 4, 2", samples, inconclusive, down)
	}
	summary, err := c.GetUptimeResponseTimeSummaryFromChecks(ctx, m, day, day.AddDate(0, 0, 1))
	if err != nil || summary.InconclusiveChecks != 4 || summary.FailedChecks != 2 || summary.Samples != 14 {
		t.Errorf("summary = %+v %v, want 14 samples, 4 inconclusive, 2 down", summary, err)
	}

	// A day the checker never saw the site: nothing to divide, nothing timed.
	m2 := seedUptimeMonitor(t, c, site.ID).ID
	for i := 0; i < 3; i++ {
		insertCheckFull(t, c, m2, at(i), "inconclusive", "inconclusive", intPtr(95), intPtr(403))
	}
	if err := c.AggregateUptimeDailyStats(ctx, m2, dayStr, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate (all inconclusive): %v", err)
	}
	daily, err := c.GetUptimeResponseTimeBucketsFromDaily(ctx, m2, dayStr, dayStr)
	if err != nil || len(daily) != 1 {
		t.Fatalf("daily buckets: %+v %v", daily, err)
	}
	if b := daily[0]; b.Samples != 3 || b.InconclusiveChecks != 3 || b.FailedChecks != 0 || b.AvgResponseTimeMs != nil {
		t.Errorf("a day of bot checks = %+v, want 3 samples, all inconclusive, and no response time at all", b)
	}

	// A monitor that STARTS behind a bot check: its first two checks show as up while the run is confirmed, and
	// not one check of the day timed the site. The counts by shown status read "2 up, 3 inconclusive", so only the
	// samples themselves can say there is no response time.
	// MUST FAIL ON: telling a day without a timed sample by its counts (it read 0 ms for such a day).
	m3 := seedUptimeMonitor(t, c, site.ID).ID
	for i := 0; i < 2; i++ {
		insertCheckFull(t, c, m3, at(i), "inconclusive", "up", intPtr(95), intPtr(403))
	}
	for i := 2; i < 5; i++ {
		insertCheckFull(t, c, m3, at(i), "inconclusive", "inconclusive", intPtr(95), intPtr(403))
	}
	if err := c.AggregateUptimeDailyStats(ctx, m3, dayStr, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("aggregate (started behind a bot check): %v", err)
	}
	daily, err = c.GetUptimeResponseTimeBucketsFromDaily(ctx, m3, dayStr, dayStr)
	if err != nil || len(daily) != 1 {
		t.Fatalf("daily buckets (started behind a bot check): %+v %v", daily, err)
	}
	if b := daily[0]; b.Samples != 5 || b.InconclusiveChecks != 3 || b.AvgResponseTimeMs != nil {
		t.Errorf("a day that began behind a bot check = %+v, want 5 samples, 3 inconclusive, and no response time at all (it read 0 ms)", b)
	}
}

// An ongoing episode counts its checks when it is read; the stored count is written only when it closes.
//
// MUST FAIL ON: an open episode reading 0 checks (it did until 23-11-2026).
func TestUptimeOpenEpisodeCountsItsChecks(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID).ID
	ctx := context.Background()

	start := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Microsecond)
	insertCheckAt(t, c, m, start.Add(-5*time.Minute), "up", "up", intPtr(30)) // before the episode
	for i := 0; i < 3; i++ {
		insertCheckAt(t, c, m, start.Add(time.Duration(i)*5*time.Minute), "down", "down", nil)
	}
	if _, err := c.UpsertOpenUptimeIncident(ctx, m, start, "down", nil, nil); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")
	weekAgo := time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02")
	list, err := c.ListUptimeIncidentsForSite(ctx, site.ID, weekAgo, today, 50)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if list[0].EndedAt != nil || list[0].FailedChecks != 3 {
		t.Errorf("open episode = %+v, want it ongoing with its 3 checks counted", list[0])
	}
}

// The confirmation counts checks with the SAME result.
//
// MUST FAIL ON: counting every check that is not up (one timeout after a run of bot checks would confirm an
// outage), or counting past a check with another result.
func TestUptimeConsecutiveResults(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID).ID
	ctx := context.Background()

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * 5 * time.Minute) }
	count := func(result string) int {
		t.Helper()
		n, err := c.GetConsecutiveUptimeResults(ctx, m, result, 5)
		if err != nil {
			t.Fatalf("count %s: %v", result, err)
		}
		return n
	}

	if n := count("down"); n != 0 {
		t.Fatalf("no checks yet: %d", n)
	}
	insertCheckAt(t, c, m, at(0), "down", "up", nil)
	insertCheckFull(t, c, m, at(1), "inconclusive", "up", intPtr(90), intPtr(403))
	insertCheckFull(t, c, m, at(2), "inconclusive", "up", intPtr(90), intPtr(403))
	if d, i := count("down"), count("inconclusive"); d != 0 || i != 2 {
		t.Fatalf("after down, bot check, bot check: down %d, inconclusive %d; want 0 and 2", d, i)
	}
	insertCheckAt(t, c, m, at(3), "down", "inconclusive", nil)
	if d, i := count("down"), count("inconclusive"); d != 1 || i != 0 {
		t.Fatalf("one timeout after the bot checks: down %d, inconclusive %d; want 1 and 0 (a timeout is not a third bot check, and the bot checks are not two timeouts)", d, i)
	}
	insertCheckAt(t, c, m, at(4), "up", "up", intPtr(40))
	if d, i := count("down"), count("inconclusive"); d != 0 || i != 0 {
		t.Fatalf("after a healthy check: down %d, inconclusive %d; want 0 and 0", d, i)
	}
}
