package eventstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestRewriteRunsBeforeChangeFirstAndStopsWhenItFails (design §4A.14, "The funnels rollup kind after
// the cut"): before a window's rewritten rows are written, BeforeChange is told the first and last
// hour holding one of them (reprocess.Trigger dirty-marks the rollup days from it). An error from it
// fails the window with nothing written, so a retry finds the same rows still to change and tells it
// again; a window with nothing to change never calls it. That ordering is what makes the dirty mark
// impossible to lose for a change that landed.
//
// MUTATION CHECKS: the hook called after the re-insert (the failing run leaves the row rewritten);
// its error ignored (the failing run succeeds); called for a window with no change (the unchanged day's
// window is reported); the first or last hour wrong (the reported span).
func TestRewriteRunsBeforeChangeFirstAndStopsWhenItFails(t *testing.T) {
	ctx := context.Background()
	site := newSite(t)
	now := time.Now().UTC().Truncate(time.Hour)
	early, late := now.Add(-50*time.Hour+10*time.Minute), now.Add(-47*time.Hour+40*time.Minute)
	unchanged := now.Add(-20 * time.Hour)
	ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	seed(t, site,
		ev{id: ids[0], ts: early, path: "/blog/a", excluded: boolp(false), version: 1, session: "s1"},
		ev{id: ids[1], ts: late, path: "/blog/b", excluded: boolp(false), version: 1, session: "s2"},
		ev{id: ids[2], ts: unchanged, path: "/pricing", excluded: boolp(false), version: 1, session: "s3"},
	)
	store := writerStore(t)

	refused := errors.New("rollup_state unreachable")
	calls := 0
	if _, err := store.RewritePageRules(ctx, site, time.Time{}, rewriteRules, true, nil, noLock,
		func(context.Context, time.Time, time.Time) error { calls++; return refused }); !errors.Is(err, refused) {
		t.Fatalf("a failing hook: %v; want the rewrite to fail with it", err)
	}
	if calls != 1 {
		t.Fatalf("a failing hook was called %d times; want once (the first changed window stops the job)", calls)
	}
	for _, id := range ids[:2] {
		if got := finalRows(t, site)[id].path; got == "/blog/:slug" {
			t.Fatalf("row %s was rewritten although its hook failed first", short(id))
		}
	}

	type span struct{ first, last time.Time }
	var told []span
	res, err := store.RewritePageRules(ctx, site, time.Time{}, rewriteRules, true, nil, noLock,
		func(_ context.Context, first, last time.Time) error {
			told = append(told, span{first, last})
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if res.WindowsChanged != len(told) || len(told) == 0 {
		t.Fatalf("%d windows changed, the hook was told %d times: %v", res.WindowsChanged, len(told), told)
	}
	first, last := told[0].first, told[0].last
	for _, s := range told[1:] {
		if s.first.Before(first) {
			first = s.first
		}
		if s.last.After(last) {
			last = s.last
		}
	}
	if !first.Equal(early.Truncate(time.Hour)) || !last.Equal(late.Truncate(time.Hour)) {
		t.Errorf("the hook was told [%s, %s]; want the changed rows' hours [%s, %s]", first, last, early.Truncate(time.Hour), late.Truncate(time.Hour))
	}
	for _, s := range told {
		if !s.last.Before(unchanged.Truncate(time.Hour)) {
			t.Errorf("the hook was told %v, which reaches the unchanged row's hour", s)
		}
	}
	for _, id := range ids[:2] {
		if got := finalRows(t, site)[id].path; got != "/blog/:slug" {
			t.Errorf("row %s path %q after the retry, want /blog/:slug", short(id), got)
		}
	}

	told = nil
	if _, err := store.RewritePageRules(ctx, site, time.Time{}, rewriteRules, true, nil, noLock,
		func(_ context.Context, first, last time.Time) error {
			told = append(told, span{first, last})
			return nil
		}); err != nil {
		t.Fatal(err)
	}
	if len(told) != 0 {
		t.Errorf("a run with nothing to change told the hook %v", told)
	}
}
