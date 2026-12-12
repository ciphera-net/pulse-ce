package database_test

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// 🔴 TestPageDecayEpisodeAnnouncesOnce pins the announce-once guarantee, which
// is the whole reason this table exists.
//
// The first pass that finds a page decayed must report isNew=true; every pass
// after it must report false while the episode stays open, and must NOT move
// first_day — a moving first_day mints a new dedup key every pass, which is
// precisely the "eight messages for four events" the programme measured one
// level down.
//
// MUTATION CHECK: change the ON CONFLICT to also SET first_day, or return a
// literal true for is_new, and this fails.
func TestPageDecayEpisodeAnnouncesOnce(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := t.Context()
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM site_page_decay_episodes WHERE site_id=$1`, site.ID) })

	ep, isNew, err := c.OpenPageDecayEpisode(ctx, site.ID, "/a", "2026-09-15", 2, 18)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if !isNew {
		t.Fatal("the FIRST pass reported the episode as not new — nothing would ever be announced")
	}
	if ep.FirstDay != "2026-09-15" {
		t.Fatalf("first_day = %q", ep.FirstDay)
	}

	// A later pass on a LATER day: same episode, refreshed figures, same day.
	again, isNew, err := c.OpenPageDecayEpisode(ctx, site.ID, "/a", "2026-09-18", 1, 20)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	if isNew {
		t.Fatal("a second pass reported the SAME open episode as new — the customer is told twice")
	}
	if again.FirstDay != "2026-09-15" {
		t.Fatalf("first_day MOVED to %q — every pass would mint a new dedup key", again.FirstDay)
	}
	if again.Recent != 1 || again.Baseline != 20 {
		t.Errorf("figures were not refreshed: recent %v baseline %v, want 1 and 20", again.Recent, again.Baseline)
	}
	if again.ID != ep.ID {
		t.Errorf("a SECOND row was created (%s then %s) — the partial unique index is not holding", ep.ID, again.ID)
	}
}

// 🔴 TestPageDecayEpisodesCloseWhenNothingIsDecayed pins the recovery path, and
// specifically the EMPTY case.
//
// An empty keep-list means "nothing on this site is decayed now" and must close
// everything. A guard that treated it as a no-op would strand every open
// episode, and a genuine later decline on those pages would be deduped away by
// a key that outlived its condition.
//
// MUTATION CHECK: add `if len(keep) == 0 { return 0, nil }` to
// ClosePageDecayEpisodesExcept and this fails.
func TestPageDecayEpisodesCloseWhenNothingIsDecayed(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := t.Context()
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM site_page_decay_episodes WHERE site_id=$1`, site.ID) })

	for _, p := range []string{"/a", "/b", "/c"} {
		if _, _, err := c.OpenPageDecayEpisode(ctx, site.ID, p, "2026-09-15", 2, 18); err != nil {
			t.Fatalf("seed %s: %v", p, err)
		}
	}
	if n, _ := c.CountOpenPageDecayEpisodes(ctx, site.ID); n != 3 {
		t.Fatalf("setup: %d open, want 3", n)
	}

	// Only /a is still decayed: /b and /c must close.
	closed, err := c.ClosePageDecayEpisodesExcept(ctx, site.ID, []string{"/a"})
	if err != nil {
		t.Fatalf("close except /a: %v", err)
	}
	if closed != 2 {
		t.Fatalf("closed %d, want 2", closed)
	}
	if n, _ := c.CountOpenPageDecayEpisodes(ctx, site.ID); n != 1 {
		t.Fatalf("%d still open, want 1", n)
	}

	// 🔴 Nothing is decayed now. The EMPTY list must close the last one.
	closed, err = c.ClosePageDecayEpisodesExcept(ctx, site.ID, nil)
	if err != nil {
		t.Fatalf("close with an empty keep list: %v", err)
	}
	if closed != 1 {
		t.Fatalf("an empty keep list closed %d episodes, want 1 — it was treated as a no-op, "+
			"which strands every open episode and dedups away the next real decline", closed)
	}
	if n, _ := c.CountOpenPageDecayEpisodes(ctx, site.ID); n != 0 {
		t.Fatalf("%d still open after closing everything", n)
	}

	// And a page that decays AGAIN after closing is new news.
	_, isNew, err := c.OpenPageDecayEpisode(ctx, site.ID, "/a", "2026-09-20", 1, 18)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if !isNew {
		t.Fatal("a page that decayed again after recovering was not reported as new")
	}
}

// Two sites' episodes are independent — one customer's page must never suppress
// another's.
func TestPageDecayEpisodesAreScopedToTheirSite(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	a := dbtesting.SeedSite(t, c, org)
	b := dbtesting.SeedSite(t, c, org)
	ctx := t.Context()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM site_page_decay_episodes WHERE site_id IN ($1,$2)`, a.ID, b.ID)
	})

	if _, _, err := c.OpenPageDecayEpisode(ctx, a.ID, "/shared", "2026-09-15", 2, 18); err != nil {
		t.Fatalf("open on a: %v", err)
	}
	_, isNew, err := c.OpenPageDecayEpisode(ctx, b.ID, "/shared", "2026-09-15", 2, 18)
	if err != nil {
		t.Fatalf("open on b: %v", err)
	}
	if !isNew {
		t.Fatal("the same path on a DIFFERENT site was treated as a duplicate")
	}
	if n, _ := c.ClosePageDecayEpisodesExcept(ctx, a.ID, nil); n != 1 {
		t.Fatalf("closing site a's episodes closed %d, want 1", n)
	}
	if n, _ := c.CountOpenPageDecayEpisodes(ctx, b.ID); n != 1 {
		t.Fatalf("closing site a's episodes also closed site b's (%d open, want 1)", n)
	}
}

var _ = database.PageDecayEpisode{}
