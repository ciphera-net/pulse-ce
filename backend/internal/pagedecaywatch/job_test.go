package pagedecaywatch

import (
	"strings"
	"testing"
	"time"

	"context"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// ══════════════════════════════════════════════════════════════════════════
// These tests cover the parts of this package that are NOT the model. The
// judgement — "has this page decayed" — is internal/pagedecay's and is tested
// there against hand-built history, with EIGHT mutations proving the suite can
// fail, including the one that made the first production run fire on 81% of
// judged paths.
//
// What lives here is: which day, on whose clock, when, how the batch is keyed,
// and what the rollout does with the answer.
// ══════════════════════════════════════════════════════════════════════════

func job(cfg Config, now time.Time) *Job {
	j := &Job{cfg: cfg}
	j.now = func() time.Time { return now }
	return j
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func ep(path, firstDay string, openedAt time.Time) freshEpisode {
	return freshEpisode{ep: database.PageDecayEpisode{
		SiteID: "site-1", Path: path, FirstDay: firstDay,
		Recent: 2, Baseline: 18, OpenedAt: openedAt,
	}}
}

// 🔴 THE SUBJECT DAY IS YESTERDAY ON THE SITE'S CLOCK, AND ONLY AFTER 06:00
// LOCAL. Judging a day that has not closed is the predecessor's first defect,
// and reading the server's clock instead of the site's is its second.
//
// MUTATION CHECK: replace now.In(loc) with now.UTC() in subjectDay and the
// Auckland and Los Angeles rows below flip.
func TestSubjectDayIsYesterdayOnTheSitesOwnClock(t *testing.T) {
	cases := []struct {
		name    string
		tz      string
		now     string
		wantDay string
		wantOK  bool
	}{
		{"UTC after the gate", "UTC", "2026-09-16T07:00:00Z", "2026-09-15", true},
		{"UTC before the gate", "UTC", "2026-09-16T05:59:00Z", "", false},
		// 07:00 UTC is 20:00 in Auckland on the SAME date, well past the gate,
		// and its yesterday is 09-15 too.
		{"Auckland, evening local", "Pacific/Auckland", "2026-09-16T08:00:00Z", "2026-09-15", true},
		// 07:00 UTC is midnight in Los Angeles — before the gate there, so this
		// site is simply not due yet. On the server's clock it would be.
		{"Los Angeles, still midnight", "America/Los_Angeles", "2026-09-16T07:00:00Z", "", false},
		// 16:00 UTC is 09:00 in Los Angeles: past the gate, yesterday is 09-15.
		{"Los Angeles, morning local", "America/Los_Angeles", "2026-09-16T16:00:00Z", "2026-09-15", true},
		{"empty timezone is UTC", "", "2026-09-16T07:00:00Z", "2026-09-15", true},
		{"unknown timezone is skipped, never guessed", "Mars/Olympus", "2026-09-16T07:00:00Z", "", false},
	}
	j := job(Config{}, time.Time{})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			day, ok := j.subjectDay(c.tz, at(c.now))
			if ok != c.wantOK || day != c.wantDay {
				t.Fatalf("subjectDay(%q, %s) = (%q, %v), want (%q, %v)",
					c.tz, c.now, day, ok, c.wantDay, c.wantOK)
			}
		})
	}
}

// 🔴 THE BATCH KEY CARRIES THE PATHS, not just the site and the day.
//
// Two passes on the same day that open DIFFERENT pages are two different pieces
// of news and must both be deliverable. A key of site+day alone would let Iris's
// UNIQUE INDEX on (product, dedup_key) silently drop the second — a page that
// started sliding would never be announced because an unrelated one already had
// been that morning.
//
// MUTATION CHECK: drop the path loop from batchKey and the "different pages"
// assertion fails.
func TestBatchKeyDistinguishesDifferentPages(t *testing.T) {
	now := at("2026-09-16T07:00:00Z")
	a := batchKey("site-1", "2026-09-15", []freshEpisode{ep("/a", "2026-09-15", now)})
	b := batchKey("site-1", "2026-09-15", []freshEpisode{ep("/b", "2026-09-15", now)})
	if a == b {
		t.Fatalf("two batches of DIFFERENT pages share a dedup key (%q) — the second would be dropped", a)
	}

	// The same batch must be STABLE: a later pass that re-derives it (before the
	// episodes are recognised as duplicates) must produce the identical key, or
	// "exactly once" becomes "once per pass".
	same := batchKey("site-1", "2026-09-15", []freshEpisode{ep("/a", "2026-09-15", now.Add(time.Hour))})
	if a != same {
		t.Fatalf("the same batch produced two keys: %q then %q", a, same)
	}

	// The day is in the key, so the same page decaying again on a later day is
	// news again once its episode has closed and reopened.
	later := batchKey("site-1", "2026-09-20", []freshEpisode{ep("/a", "2026-09-20", now)})
	if a == later {
		t.Fatalf("batches on different days share a key (%q)", a)
	}
	// And the site is in it, so two customers cannot collide.
	other := batchKey("site-2", "2026-09-15", []freshEpisode{ep("/a", "2026-09-15", now)})
	if a == other {
		t.Fatalf("two SITES share a dedup key (%q) — one customer's card would suppress another's", a)
	}
	if !strings.HasPrefix(a, "pagedecay:") {
		t.Errorf("key %q lacks the namespace prefix that keeps it clear of the other watchers'", a)
	}
}

// 🔴 THE FLOOR COMPARES AGAINST opened_at, NEVER first_day.
//
// first_day can be WEEKS old on the day the feature is switched on — that is
// exactly what a ledger built in shadow looks like — so comparing against it
// would announce the whole backlog at once. This is the same defect the traffic
// watcher's own floor exists to prevent, and it is the reason a shadow pass is
// run before the flip: it stamps opened_at on everything already sliding.
//
// MUTATION CHECK: compare against first_day instead and the first case flips to
// "announced".
func TestTheFloorReadsOpenedAtNotFirstDay(t *testing.T) {
	floor := at("2026-09-16T10:00:00Z")
	j := job(Config{Live: true, NotBefore: floor}, floor)

	// An episode whose FIRST DAY is ancient but which this pass opened AFTER the
	// floor is genuinely new news and must be announced.
	fresh := []freshEpisode{ep("/old-page", "2026-07-01", floor.Add(time.Minute))}
	if j.oldestOpenedAt(fresh).Before(j.cfg.NotBefore) {
		t.Fatalf("an episode opened AFTER the floor was suppressed — the floor is reading first_day")
	}

	// An episode opened during the shadow period, before the floor, must not be.
	old := []freshEpisode{ep("/old-page", "2026-09-15", floor.Add(-time.Hour))}
	if !j.oldestOpenedAt(old).Before(j.cfg.NotBefore) {
		t.Fatalf("an episode opened BEFORE the floor was announced — the backlog would blast")
	}

	// A mixed batch is judged on its OLDEST member, so one pre-floor page cannot
	// ride in on a post-floor one.
	mixed := []freshEpisode{
		ep("/new", "2026-09-15", floor.Add(time.Minute)),
		ep("/old", "2026-09-15", floor.Add(-time.Hour)),
	}
	if !j.oldestOpenedAt(mixed).Before(j.cfg.NotBefore) {
		t.Fatalf("a mixed batch was announced — a pre-floor page rode in on a post-floor one")
	}
}

// describe() is what a human reads in the shadow log, so it must carry enough to
// judge a line WITHOUT re-querying — that is the whole point of the shadow.
func TestShadowLineCarriesEnoughToJudgeIt(t *testing.T) {
	now := at("2026-09-16T07:00:00Z")
	got := describe([]freshEpisode{ep("/products/alpha", "2026-09-15", now), ep("/b", "2026-09-15", now)})
	for _, want := range []string{"/products/alpha", "/b", "2.0", "18.0"} {
		if !strings.Contains(got, want) {
			t.Errorf("shadow description is missing %q: %q", want, got)
		}
	}
}

// A page that is no longer decayed must lose its episode, and an EMPTY list is
// a meaningful call rather than a no-op: it means nothing on the site is decayed
// now, and every open episode must close. A guard that skipped it would leave a
// whole site's dedup keys alive forever, silently deduping away a genuine later
// decline.
//
// This pins the CONTRACT at the call site; the SQL itself is covered by a
// database test.
func TestAnEmptyKeepListStillClosesEverything(t *testing.T) {
	// The production call passes the slice straight through, so the only thing
	// to pin here is that nil and empty are treated alike by the layer below —
	// asserted in internal/database's own test — and that this package never
	// short-circuits on an empty list. That is a code-shape claim, so it is
	// checked by reading the source rather than by running it: the call must not
	// sit behind a length guard.
	src := jobSource(t)
	if strings.Contains(src, "if len(stillDecayed) > 0 {") {
		t.Fatal("ClosePageDecayEpisodesExcept is behind a length guard — an empty list is the " +
			"meaningful case (nothing is decayed) and skipping it strands every open episode")
	}
	if !strings.Contains(src, "ClosePageDecayEpisodesExcept(ctx, s.ID, stillDecayed)") {
		t.Fatal("the close call is not made with the pass's own stillDecayed list")
	}
}

// 🔴 A tick asks the kill switches first and, while the umbrella or this job's own switch is engaged,
// or before the rules have loaded, runs no pass at all (no selection, no ledger write, no send) and
// still advances the heartbeat. The job has no database here: a tick that ran its pass would panic.
func TestTickSkipsWhileAKillSwitchIsEngaged(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*featurestest.Fake)
	}{
		{"own switch", func(f *featurestest.Fake) { f.Set(features.PageDecayWatchDisabled, true) }},
		{"umbrella", func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }},
		{"rules not loaded", func(f *featurestest.Fake) { f.SetReady(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			tc.set(flags)
			j := New(nil, nil, Config{Live: true, Flags: flags})
			metrics.PageDecayLastSuccess.Set(0)
			j.tick(context.Background())
			if testutil.ToFloat64(metrics.PageDecayLastSuccess) == 0 {
				t.Error("a skipped tick did not advance the heartbeat")
			}
		})
	}
}

// Start without the flags is a wiring mistake that would leave a sending job unstoppable.
func TestStartRefusesNilFlags(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Start ran without the feature flags")
		}
	}()
	Start(context.Background(), nil, nil, Config{})
}
