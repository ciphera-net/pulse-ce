package database_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Analyst's explanations of the watcher's changes (migration 273, design §12). Weeks in 2001, as the watcher's own
// tests use, keep the global resets table clear of anything a real pass could write; each test removes its resets.

func awfSite(t *testing.T) (*database.Client, *database.Site) {
	t.Helper()
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() {
		// * Deleting the episodes takes their findings with them (ON DELETE CASCADE).
		_, _ = c.DB().Exec(`DELETE FROM analyst_watch_episodes WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM analyst_watch_verdicts WHERE site_id = $1`, site.ID)
	})
	return c, site
}

// awfOpen records a judged fall for the week and returns the episode it opened.
func awfOpen(t *testing.T, c *database.Client, siteID, week string) *database.AnalystWatchEpisode {
	t.Helper()
	ok, ep, err := c.RecordAnalystWatchWeek(t.Context(), awJudged(siteID, week, "fall", 72, 172, -0.58, -7.6), database.AnalystWatchOpen, "fall")
	if err != nil || !ok || ep == nil {
		t.Fatalf("opening an episode for %s: ok=%v ep=%+v err=%v", week, ok, ep, err)
	}
	return ep
}

func awfFinding(siteID string, ep *database.AnalystWatchEpisode) database.AnalystWatchFinding {
	return database.AnalystWatchFinding{SiteID: siteID, EpisodeID: ep.ID, Week: ep.OpenedWeek, Direction: "fall", Visitors: 72,
		Usual: 172, Change: -0.58, Question: "Why did visitors to example.com fall to 72 in the week of 8 January, against a usual 172?"}
}

func awfMine(fs []database.AnalystWatchFinding, siteID string) []database.AnalystWatchFinding {
	var out []database.AnalystWatchFinding
	for _, f := range fs {
		if f.SiteID == siteID {
			out = append(out, f)
		}
	}
	return out
}

// 🔴 One finding per episode, explained once. MUTATION CHECK: drop ON CONFLICT DO NOTHING (the second ensure errors),
// or let SaveAnalystWatchExplanation update an answered finding (the late save overwrites it), and this fails.
func TestAnalystWatchFindingIsNotedOnceAndExplainedOnce(t *testing.T) {
	c, site := awfSite(t)
	ctx := t.Context()
	ep := awfOpen(t, c, site.ID, "2001-01-08")
	if added, err := c.EnsureAnalystWatchFinding(ctx, awfFinding(site.ID, ep)); err != nil || !added {
		t.Fatalf("first ensure: %v %v", added, err)
	}
	if added, err := c.EnsureAnalystWatchFinding(ctx, awfFinding(site.ID, ep)); err != nil || added {
		t.Fatalf("second ensure for the same episode: added=%v err=%v; want nothing added", added, err)
	}
	todo, err := c.AnalystWatchFindingsToExplain(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	mine := awfMine(todo, site.ID)
	if len(mine) != 1 || mine[0].Outcome != "pending" || mine[0].Answer != nil || mine[0].Attempts != 0 {
		t.Fatalf("to explain: %+v", mine)
	}
	answer := "LinkedIn sent 9 visitors, down from 88 the week before."
	saved, err := c.SaveAnalystWatchExplanation(ctx, mine[0].ID, database.AnalystWatchExplanation{Outcome: "answered", Answer: &answer,
		Steps: json.RawMessage(`[{"tool":"compare_periods","args":{},"ms":12}]`), FollowUps: []string{"Which pages did they read?"}, Tokens: 900})
	if err != nil || !saved {
		t.Fatalf("save: %v %v", saved, err)
	}
	late := "a late answer"
	if saved, err := c.SaveAnalystWatchExplanation(ctx, mine[0].ID, database.AnalystWatchExplanation{Outcome: "answered", Answer: &late}); err != nil || saved {
		t.Fatalf("a second save over an answer: saved=%v err=%v; want refused", saved, err)
	}
	todo, err = c.AnalystWatchFindingsToExplain(ctx, 3)
	if err != nil || len(awfMine(todo, site.ID)) != 0 {
		t.Fatalf("an answered finding is not explained again: %+v %v", awfMine(todo, site.ID), err)
	}
	got, err := c.AnalystWatchFindingByID(ctx, site.ID, mine[0].ID, time.Now().Add(-time.Hour))
	if err != nil || got == nil || got.Answer == nil || *got.Answer != answer || got.Attempts != 1 || got.Tokens != 900 ||
		len(got.FollowUps) != 1 || len(got.Steps) < 10 {
		t.Fatalf("read back: %+v %v", got, err)
	}
	list, err := c.AnalystWatchFindings(ctx, site.ID, time.Now().Add(-time.Hour))
	if err != nil || len(list) != 1 || list[0].ID != got.ID || list[0].Steps != nil {
		t.Fatalf("the list: %+v %v; want the finding without its steps", list, err)
	}
	if other, err := c.AnalystWatchFindingByID(ctx, "00000000-0000-4000-8000-000000000000", got.ID, time.Now().Add(-time.Hour)); err != nil || other != nil {
		t.Fatalf("another site's read: %+v %v; want nothing", other, err)
	}
}

// 🔴 A failed explanation is retried below the cap and kept after it. MUTATION CHECK: drop `attempts < $1`, or stop
// counting attempts, and this fails.
func TestAnalystWatchFindingFailureIsRetriedUntilTheCap(t *testing.T) {
	c, site := awfSite(t)
	ctx := t.Context()
	ep := awfOpen(t, c, site.ID, "2001-01-15")
	if _, err := c.EnsureAnalystWatchFinding(ctx, awfFinding(site.ID, ep)); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		todo, err := c.AnalystWatchFindingsToExplain(ctx, 3)
		mine := awfMine(todo, site.ID)
		if err != nil || len(mine) != 1 {
			t.Fatalf("attempt %d: to explain %+v %v", attempt, mine, err)
		}
		if saved, err := c.SaveAnalystWatchExplanation(ctx, mine[0].ID, database.AnalystWatchExplanation{Outcome: "error"}); err != nil || !saved {
			t.Fatalf("attempt %d: save %v %v", attempt, saved, err)
		}
	}
	todo, err := c.AnalystWatchFindingsToExplain(ctx, 3)
	if err != nil || len(awfMine(todo, site.ID)) != 0 {
		t.Fatalf("after three failures nothing is asked again: %+v %v", awfMine(todo, site.ID), err)
	}
	todo, err = c.AnalystWatchFindingsToExplain(ctx, 4)
	if mine := awfMine(todo, site.ID); err != nil || len(mine) != 1 || mine[0].Attempts != 3 || mine[0].Outcome != "error" {
		t.Fatalf("with a higher cap it is due again, three attempts kept: %+v %v", mine, err)
	}
}

// 🔴 The work is derived from the tables. MUTATION CHECK: drop the fleet_hold condition, the finding anti-join or the
// since bound, and this fails.
func TestAnalystWatchEpisodesToNoteAreDerivedFromTheTables(t *testing.T) {
	c, site := awfSite(t)
	ctx := t.Context()
	held := awfOpen(t, c, site.ID, "2001-01-22")
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM analyst_watch_resets WHERE week = '2001-01-22'`) })
	if ok, err := c.HoldAnalystWatchFleet(ctx, "2001-01-22", "test"); err != nil || !ok {
		t.Fatalf("fleet hold: %v %v", ok, err)
	}
	ep := awfOpen(t, c, site.ID, "2001-01-29")
	todo, err := c.AnalystWatchEpisodesToNote(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var mine []database.AnalystWatchEpisodeToNote
	for _, e := range todo {
		if e.SiteID == site.ID {
			mine = append(mine, e)
		}
	}
	// * dbtesting.SeedSite writes the domain test-<id>.example.com and returns no Domain on the struct.
	if len(mine) != 1 || mine[0].EpisodeID != ep.ID || mine[0].Domain != "test-"+site.ID+".example.com" || mine[0].Week != "2001-01-29" ||
		mine[0].Visitors != 72 || mine[0].Usual != 172 || mine[0].Change != -0.58 || mine[0].Direction != "fall" {
		t.Fatalf("to note: %+v; want only the episode %s (the held one %s left out)", mine, ep.ID, held.ID)
	}
	if _, err := c.EnsureAnalystWatchFinding(ctx, awfFinding(site.ID, ep)); err != nil {
		t.Fatal(err)
	}
	todo, err = c.AnalystWatchEpisodesToNote(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range todo {
		if e.SiteID == site.ID {
			t.Fatalf("an episode with a finding is not noted again: %+v", e)
		}
	}
	// * A fresh episode on another week, then a since after it was opened: it must not be noted.
	if _, _, err := c.RecordAnalystWatchWeek(ctx, awJudged(site.ID, "2001-02-05", "steady", 170, 172, -0.01, -0.1), database.AnalystWatchClose, ""); err != nil {
		t.Fatal(err)
	}
	awfOpen(t, c, site.ID, "2001-02-12")
	later, err := c.AnalystWatchEpisodesToNote(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range later {
		if e.SiteID == site.ID {
			t.Fatalf("an episode opened before since is not noted: %+v", e)
		}
	}
}

// 🔴 A fleet hold withholds the week's findings everywhere. MUTATION CHECK: drop the UPDATE in HoldAnalystWatchFleet,
// or the withheld_at condition of any read, and this fails.
func TestAnalystWatchFleetHoldWithholdsTheWeeksFindings(t *testing.T) {
	c, site := awfSite(t)
	ctx := t.Context()
	ep := awfOpen(t, c, site.ID, "2001-02-05")
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM analyst_watch_resets WHERE week = '2001-02-05'`) })
	if _, err := c.EnsureAnalystWatchFinding(ctx, awfFinding(site.ID, ep)); err != nil {
		t.Fatal(err)
	}
	list, err := c.AnalystWatchFindings(ctx, site.ID, time.Now().Add(-time.Hour))
	if err != nil || len(list) != 1 {
		t.Fatalf("before the hold: %+v %v", list, err)
	}
	id := list[0].ID
	if ok, err := c.HoldAnalystWatchFleet(ctx, "2001-02-05", "test"); err != nil || !ok {
		t.Fatalf("fleet hold: %v %v", ok, err)
	}
	if list, err := c.AnalystWatchFindings(ctx, site.ID, time.Now().Add(-time.Hour)); err != nil || len(list) != 0 {
		t.Errorf("the list after the hold: %+v %v", list, err)
	}
	if f, err := c.AnalystWatchFindingByID(ctx, site.ID, id, time.Now().Add(-time.Hour)); err != nil || f != nil {
		t.Errorf("the read after the hold: %+v %v", f, err)
	}
	todo, err := c.AnalystWatchFindingsToExplain(ctx, 3)
	if err != nil || len(awfMine(todo, site.ID)) != 0 {
		t.Errorf("a withheld finding is never explained: %+v %v", awfMine(todo, site.ID), err)
	}
	a := "too late"
	if saved, err := c.SaveAnalystWatchExplanation(ctx, id, database.AnalystWatchExplanation{Outcome: "answered", Answer: &a}); err != nil || saved {
		t.Errorf("a save after the hold: saved=%v err=%v; want refused", saved, err)
	}
}

// The purge removes findings past their days and keeps the rest.
func TestAnalystWatchFindingsArePurgedAfterTheirDays(t *testing.T) {
	c, site := awfSite(t)
	ctx := t.Context()
	oldEp := awfOpen(t, c, site.ID, "2001-02-12")
	if _, _, err := c.RecordAnalystWatchWeek(ctx, awJudged(site.ID, "2001-02-19", "steady", 170, 172, -0.01, -0.1), database.AnalystWatchClose, ""); err != nil {
		t.Fatal(err)
	}
	newEp := awfOpen(t, c, site.ID, "2001-02-26")
	for _, ep := range []*database.AnalystWatchEpisode{oldEp, newEp} {
		if _, err := c.EnsureAnalystWatchFinding(ctx, awfFinding(site.ID, ep)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.DB().Exec(`UPDATE analyst_watch_findings SET created_at = now() - interval '91 days' WHERE episode_id = $1`, oldEp.ID); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-database.AnalystWatchFindingDays * 24 * time.Hour)
	if _, err := c.PurgeAnalystWatchFindings(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	var left []string
	rows, err := c.DB().Query(`SELECT episode_id FROM analyst_watch_findings WHERE site_id = $1`, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		left = append(left, id)
	}
	if len(left) != 1 || left[0] != newEp.ID {
		t.Fatalf("after the purge: %v; want only %s", left, newEp.ID)
	}
}

// The table refuses what the code never writes: an answer without the answered outcome, and an unknown outcome.
func TestAnalystWatchFindingsRefuseAnAnswerWithoutAnsweredOutcome(t *testing.T) {
	c, site := awfSite(t)
	ctx := t.Context()
	ep := awfOpen(t, c, site.ID, "2001-03-05")
	if _, err := c.EnsureAnalystWatchFinding(ctx, awfFinding(site.ID, ep)); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE analyst_watch_findings SET answer = 'x', outcome = 'error' WHERE episode_id = $1`,
		`UPDATE analyst_watch_findings SET outcome = 'answered' WHERE episode_id = $1`,
		`UPDATE analyst_watch_findings SET outcome = 'maybe' WHERE episode_id = $1`,
	} {
		if _, err := c.DB().Exec(stmt, ep.ID); err == nil {
			t.Errorf("the table accepted %q", stmt)
		}
	}
}

// The Monday summary's read (options round B4): a week's findings for the workspace's sites, oldest first, never
// another week's, another site's or a withheld one. MUTATION CHECK: drop the week, the site or the withheld_at
// condition and this fails.
func TestAnalystWatchFindingsForWeekAreTheSummarysOnly(t *testing.T) {
	c, site := awfSite(t)
	_, other := awfSite(t)
	ctx := t.Context()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM analyst_watch_resets WHERE week IN ('2001-03-05', '2001-03-12')`)
	})
	mine := awfOpen(t, c, site.ID, "2001-03-05")
	theirs := awfOpen(t, c, other.ID, "2001-03-05")
	for _, f := range []database.AnalystWatchFinding{awfFinding(site.ID, mine), awfFinding(other.ID, theirs)} {
		if _, err := c.EnsureAnalystWatchFinding(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.AnalystWatchFindingsForWeek(ctx, []string{site.ID}, "2001-03-05")
	if err != nil || len(got) != 1 || got[0].SiteID != site.ID || got[0].Week != "2001-03-05" || got[0].Visitors != 72 ||
		got[0].Usual != 172 || got[0].Direction != "fall" || got[0].Outcome != "pending" || got[0].Steps != nil {
		t.Fatalf("the site's finding of that week, steps left out: %+v %v", got, err)
	}
	if got, err := c.AnalystWatchFindingsForWeek(ctx, []string{site.ID, other.ID}, "2001-03-05"); err != nil || len(got) != 2 {
		t.Fatalf("both sites' findings of that week: %+v %v", got, err)
	}
	if got, err := c.AnalystWatchFindingsForWeek(ctx, []string{site.ID}, "2001-03-12"); err != nil || len(got) != 0 {
		t.Fatalf("not another week's: %+v %v", got, err)
	}
	if got, err := c.AnalystWatchFindingsForWeek(ctx, nil, "2001-03-05"); err != nil || got != nil {
		t.Fatalf("no sites, no query: %+v %v", got, err)
	}
	if ok, err := c.HoldAnalystWatchFleet(ctx, "2001-03-05", "test"); err != nil || !ok {
		t.Fatalf("fleet hold: %v %v", ok, err)
	}
	if got, err := c.AnalystWatchFindingsForWeek(ctx, []string{site.ID, other.ID}, "2001-03-05"); err != nil || len(got) != 0 {
		t.Fatalf("a withheld week states nothing: %+v %v", got, err)
	}
}
