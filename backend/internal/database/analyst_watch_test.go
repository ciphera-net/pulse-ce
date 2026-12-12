package database_test

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The Analyst watcher's tables (migration 272). Weeks in 2001 (1 January 2001 was a Monday) keep the global resets
// table clear of anything a real pass could write.

func awFloat(x float64) *float64 { return &x }
func awStr(x string) *string     { return &x }

func awJudged(siteID, week, direction string, visitors int, usual, change, z float64) database.AnalystWatchVerdict {
	return database.AnalystWatchVerdict{SiteID: siteID, Week: week, Judged: true, Visitors: visitors,
		Usual: awFloat(usual), Change: awFloat(change), Z: awFloat(z), Direction: direction}
}

func awSite(t *testing.T) (*database.Client, string) {
	t.Helper()
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM analyst_watch_episodes WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM analyst_watch_verdicts WHERE site_id = $1`, site.ID)
	})
	return c, site.ID
}

// 🔴 A week is judged and stepped once. MUTATION CHECK: drop ON CONFLICT DO NOTHING (the second record errors), or
// apply the step when the verdict already existed (a second episode, or a closed one), and this fails.
func TestAnalystWatchWeekIsRecordedAndSteppedOnce(t *testing.T) {
	c, site := awSite(t)
	ctx := t.Context()
	ok, ep, err := c.RecordAnalystWatchWeek(ctx, awJudged(site, "2001-01-08", "fall", 60, 100, -0.4, -4), database.AnalystWatchOpen, "fall")
	if err != nil || !ok || ep == nil || ep.Direction != "fall" || ep.OpenedWeek != "2001-01-08" {
		t.Fatalf("first record: ok=%v ep=%+v err=%v", ok, ep, err)
	}
	// The same week again, even with other figures and another step: nothing changes.
	ok, again, err := c.RecordAnalystWatchWeek(ctx, awJudged(site, "2001-01-08", "steady", 99, 100, -0.01, -0.1), database.AnalystWatchClose, "")
	if err != nil || ok || again != nil {
		t.Fatalf("second record of the same week: ok=%v ep=%+v err=%v; want nothing recorded", ok, again, err)
	}
	open, err := c.OpenAnalystWatchEpisode(ctx, site)
	if err != nil || open == nil || open.ID != ep.ID {
		t.Fatalf("open episode after the repeat: %+v, %v; want the first one, still open", open, err)
	}
	has, err := c.HasAnalystWatchVerdict(ctx, site, "2001-01-08")
	if err != nil || !has {
		t.Fatalf("HasAnalystWatchVerdict = %v, %v", has, err)
	}
	vs, err := c.AnalystWatchVerdictsForWeek(ctx, "2001-01-08")
	if err != nil {
		t.Fatal(err)
	}
	var mine *database.AnalystWatchVerdict
	for i := range vs {
		if vs[i].SiteID == site {
			mine = &vs[i]
		}
	}
	if mine == nil || mine.Visitors != 60 || mine.Direction != "fall" || mine.Usual == nil || *mine.Usual != 100 {
		t.Fatalf("stored verdict = %+v; want the first one's figures", mine)
	}
}

// An episode closes on a judged steady week and is replaced by a flag the other way, each with its reason.
func TestAnalystWatchEpisodeClosesAndReverses(t *testing.T) {
	c, site := awSite(t)
	ctx := t.Context()
	steps := []struct {
		v    database.AnalystWatchVerdict
		step database.AnalystWatchStep
		dir  string
	}{
		{awJudged(site, "2001-01-01", "fall", 60, 100, -0.4, -4), database.AnalystWatchOpen, "fall"},
		{awJudged(site, "2001-01-08", "fall", 50, 90, -0.44, -4.2), database.AnalystWatchKeep, ""},
		{awJudged(site, "2001-01-15", "rise", 160, 100, 0.6, 6), database.AnalystWatchOpen, "rise"},
		{awJudged(site, "2001-01-22", "steady", 101, 100, 0.01, 0.1), database.AnalystWatchClose, ""},
	}
	for _, st := range steps {
		if ok, _, err := c.RecordAnalystWatchWeek(ctx, st.v, st.step, st.dir); err != nil || !ok {
			t.Fatalf("week %s: ok=%v err=%v", st.v.Week, ok, err)
		}
	}
	rows, err := c.DB().QueryContext(ctx, `
		SELECT direction, to_char(opened_week, 'YYYY-MM-DD'), to_char(closed_week, 'YYYY-MM-DD'), closed_reason
		  FROM analyst_watch_episodes WHERE site_id = $1 ORDER BY opened_week`, site)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var d, o, cl, r string
		if err := rows.Scan(&d, &o, &cl, &r); err != nil {
			t.Fatal(err)
		}
		got = append(got, d+" "+o+".."+cl+" "+r)
	}
	want := []string{"fall 2001-01-01..2001-01-15 reversed", "rise 2001-01-15..2001-01-22 steady"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("episodes = %q, want %q", got, want)
	}
	if open, err := c.OpenAnalystWatchEpisode(ctx, site); err != nil || open != nil {
		t.Fatalf("open episode after a steady week: %+v, %v; want none", open, err)
	}
}

// The table refuses a verdict that would mean something the judgement never says.
func TestAnalystWatchVerdictsRefuseNonsense(t *testing.T) {
	c, site := awSite(t)
	ctx := t.Context()
	for name, v := range map[string]database.AnalystWatchVerdict{
		"a judged week without its figures": {SiteID: site, Week: "2001-01-01", Judged: true, Visitors: 60, Direction: "fall"},
		"a week that is not a Monday":       awJudged(site, "2001-01-03", "fall", 60, 100, -0.4, -4),
		"an unjudged week with a direction": {SiteID: site, Week: "2001-01-08", Reason: awStr("below_floor"), Visitors: 10, Usual: awFloat(20), Direction: "fall"},
		"a judged week with a reason":       {SiteID: site, Week: "2001-01-15", Judged: true, Reason: awStr("zero_week"), Visitors: 60, Usual: awFloat(100), Change: awFloat(-0.4), Z: awFloat(-4), Direction: "fall"},
		"an unknown reason":                 {SiteID: site, Week: "2001-01-22", Reason: awStr("too_small"), Visitors: 10, Direction: "steady"},
	} {
		if ok, _, err := c.RecordAnalystWatchWeek(ctx, v, database.AnalystWatchKeep, ""); err == nil || ok {
			t.Errorf("%s: recorded (ok=%v, err=%v); want a refusal", name, ok, err)
		}
	}
	// A week not judged that far stores NULLs, never zeros.
	nv := database.AnalystWatchVerdict{SiteID: site, Week: "2001-01-29", Reason: awStr("no_history"), Visitors: 0, Direction: "steady"}
	if ok, _, err := c.RecordAnalystWatchWeek(ctx, nv, database.AnalystWatchKeep, ""); err != nil || !ok {
		t.Fatalf("an unjudged week: ok=%v err=%v", ok, err)
	}
	var usualNull bool
	if err := c.DB().QueryRowContext(ctx, `SELECT usual IS NULL FROM analyst_watch_verdicts WHERE site_id = $1 AND week = '2001-01-29'`, site).Scan(&usualNull); err != nil || !usualNull {
		t.Fatalf("usual IS NULL = %v, %v", usualNull, err)
	}
}

// 🔴 A fleet hold closes every episode opened in the held week as fleet_hold, once, and its week is a reset.
// MUTATION CHECK: close episodes of every week, or forget to insert the reset, and this fails.
func TestAnalystWatchFleetHold(t *testing.T) {
	c, a := awSite(t)
	_, b := awSite(t)
	ctx := t.Context()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM analyst_watch_resets WHERE week BETWEEN '2001-01-01' AND '2001-12-31'`)
	})
	// a opened a change the week before (not held); b opened one in the held week.
	if _, _, err := c.RecordAnalystWatchWeek(ctx, awJudged(a, "2001-01-01", "fall", 60, 100, -0.4, -4), database.AnalystWatchOpen, "fall"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.RecordAnalystWatchWeek(ctx, awJudged(b, "2001-01-08", "fall", 60, 100, -0.4, -4), database.AnalystWatchOpen, "fall"); err != nil {
		t.Fatal(err)
	}
	if got, err := c.LatestAnalystWatchReset(ctx, "2001-01-29"); err != nil || got != "" {
		t.Fatalf("before any hold: latest reset %q, %v", got, err)
	}
	held, err := c.HoldAnalystWatchFleet(ctx, "2001-01-08", "3 of 5 judged sites fell")
	if err != nil || !held {
		t.Fatalf("hold: %v, %v", held, err)
	}
	if again, err := c.HoldAnalystWatchFleet(ctx, "2001-01-08", "again"); err != nil || again {
		t.Fatalf("a second hold of the same week: %v, %v; want false", again, err)
	}
	if open, err := c.OpenAnalystWatchEpisode(ctx, b); err != nil || open != nil {
		t.Fatalf("b's episode after the hold: %+v, %v; want it closed", open, err)
	}
	var cl, reason string
	if err := c.DB().QueryRowContext(ctx, `SELECT to_char(closed_week, 'YYYY-MM-DD'), closed_reason FROM analyst_watch_episodes WHERE site_id = $1`, b).Scan(&cl, &reason); err != nil || cl != "2001-01-15" || reason != "fleet_hold" {
		t.Fatalf("b's episode closed %q as %q (%v); want 2001-01-15 fleet_hold", cl, reason, err)
	}
	if open, err := c.OpenAnalystWatchEpisode(ctx, a); err != nil || open == nil {
		t.Fatalf("a's episode, opened the week before: %+v, %v; want it still open", open, err)
	}
	for upTo, want := range map[string]string{"2001-01-01": "", "2001-01-08": "2001-01-08", "2001-01-29": "2001-01-08"} {
		if got, err := c.LatestAnalystWatchReset(ctx, upTo); err != nil || got != want {
			t.Errorf("LatestAnalystWatchReset(%s) = %q, %v; want %q", upTo, got, err, want)
		}
	}
}

// Every cause of a site hold is read, for this site only, up to the instant asked. MUTATION CHECK: drop the reset
// half of the UNION, or the site filter, or the upTo bound, and this fails.
func TestAnalystWatchSiteHoldReadsEveryCauseForTheSiteOnly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	other := dbtesting.SeedSite(t, c, org)
	ctx := t.Context()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
		_, _ = c.DB().Exec(`DELETE FROM event_deletions WHERE site_id IN ($1, $2)`, site.ID, other.ID)
	})
	at := func(day string) time.Time { tm, _ := time.Parse(time.RFC3339, day+"T12:00:00Z"); return tm }
	audit := func(action, siteID string, when time.Time) {
		t.Helper()
		if _, err := c.DB().Exec(`INSERT INTO org_audit_log (id, org_id, action, resource_type, occurred_at, payload)
			VALUES (gen_random_uuid()::text, $1, $2, 'site', $3, jsonb_build_object('site_id', $4::text))`, org, action, when, siteID); err != nil {
			t.Fatal(err)
		}
	}
	audit("site_timezone_changed", site.ID, at("2001-01-02"))
	audit("site_privacy_signals_changed", site.ID, at("2001-01-09"))
	audit("site_script_features_changed", site.ID, at("2001-01-16"))
	audit("site_script_features_changed", other.ID, at("2001-01-30")) // another site's change
	audit("site_created", site.ID, at("2001-01-31"))                  // not a hold
	if _, err := c.DB().Exec(`INSERT INTO event_deletions (site_id, reason, recorded_at, version_through) VALUES ($1, 'site_reset', $2, 1)`, site.ID, at("2001-01-23")); err != nil {
		t.Fatal(err)
	}
	for upTo, want := range map[string]string{
		"2001-01-01": "",           // before every hold
		"2001-01-10": "2001-01-09", // the privacy change, not the later ones
		"2001-01-20": "2001-01-16", // the script change
		"2001-02-05": "2001-01-23", // the reset; another site's and a non-hold action are ignored
	} {
		got, err := c.LatestAnalystWatchSiteHold(ctx, site.ID, at(upTo))
		if err != nil {
			t.Fatal(err)
		}
		gotDay := ""
		if !got.IsZero() {
			gotDay = got.UTC().Format("2006-01-02")
		}
		if gotDay != want {
			t.Errorf("hold up to %s = %q, want %q", upTo, gotDay, want)
		}
	}
}
