package eventstore_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/pagerules"
)

var rewriteRules = []pagerules.Rule{
	{Type: "group", Pattern: "/blog/*", Label: "/blog/:slug"},
	{Type: "exclude", Pattern: "/admin/**"},
	{Type: "keep", Pattern: "/products/*"},
}

var rewriteLearned = []pagerules.LearnedDynamicParent{{Template: "/sites/:id/visitors"}}

type rewriteCase struct {
	ev
	name string
}

// rewriteFixture is every shape the rule pipeline distinguishes, spread over three UTC days (one of
// which only holds rows the rules leave alone), plus a row before the window and a convicted row.
func rewriteFixture(now time.Time) (from time.Time, cases []rewriteCase) {
	d1 := now.Add(-72 * time.Hour)
	d2 := now.Add(-48 * time.Hour)
	d3 := now.Add(-24 * time.Hour)
	// Inside day 1 and inside a 15-minute bucket: the window plan works in whole buckets, so the first
	// window must still start at `from` itself, with the "before the window" row in the same bucket.
	from = d1.Truncate(24 * time.Hour).Add(time.Hour + 7*time.Minute)
	mk := func(name string, ts time.Time, path string, raw *string, excl *bool) rewriteCase {
		return rewriteCase{name: name, ev: ev{id: uuid.NewString(), ts: ts, path: path, rawPath: raw, excluded: excl, version: 1_500_000_000_000, session: uuid.NewString(), country: "BE", duration: 12.5}}
	}
	cases = []rewriteCase{
		mk("manual group", from.Add(3*time.Minute), "/blog/post-1", nil, boolp(false)), // the bucket that holds `from`
		mk("manual exclude keeps the stored raw_path", from.Add(3*time.Hour), "/admin/:id", strp("/admin/12345"), boolp(false)),
		mk("keep beats shape grouping", d2.Add(time.Minute), "/products/123456", nil, boolp(false)),
		mk("shape grouping", d2.Add(20*time.Minute), "/users/123456/profile", nil, boolp(false)),
		mk("learned parent wins and drops raw_path", d2.Add(40*time.Minute), "/sites/123456/visitors/9f8e7d6c5b4a39281706f5e4d3c2b1a0", nil, boolp(false)),
		mk("an old grouping no rule makes any more is undone", d2.Add(50*time.Minute), "/old/:x", strp("/old/abc"), boolp(false)),
		mk("NULL excluded becomes false, as the Postgres UPDATE writes", d2.Add(55*time.Minute), "/contact", nil, nil),
		mk("unchanged", d2.Add(56*time.Minute), "/about", nil, boolp(false)),
		mk("unchanged day", d3.Add(time.Minute), "/pricing", nil, boolp(false)),
		mk("before the window", from.Add(-4*time.Minute), "/blog/early", nil, boolp(false)),
	}
	convicted := mk("convicted row keeps its verdict", from.Add(4*time.Hour), "/blog/post-2", nil, boolp(false))
	convicted.verdictID = strp(uuid.NewString())
	cases = append(cases, convicted)
	late := mk("written after the job started", d2.Add(57*time.Minute), "/blog/late", nil, boolp(false))
	late.version = uint64(now.UnixNano()) + 1000
	return from, append(cases, late)
}

func TestRewritePageRulesAppliesTheGoPipelineToEveryStoredRow(t *testing.T) {
	ctx := context.Background()
	site := newSite(t)
	other := newSite(t)
	now := time.Now().UTC().Truncate(time.Hour).Add(30 * time.Minute)
	from, cases := rewriteFixture(now)
	var evs []ev
	for _, c := range cases {
		evs = append(evs, c.ev)
	}
	seed(t, site, evs...)
	otherID := uuid.NewString()
	seed(t, other, ev{id: otherID, ts: from.Add(time.Hour), path: "/blog/other-site", excluded: boolp(false), version: 7, session: "s"})

	before := finalRows(t, site)
	store := writerStore(t)
	eventstore.SetClock(store, func() time.Time { return now })
	// Three row versions a window: the fixture is cut into several windows, some of them inside one
	// day, so a row lost or doubled at a window edge shows up below.
	eventstore.SetMaxWindowRows(store, 3)
	res, err := store.RewritePageRules(ctx, site, from, rewriteRules, true, rewriteLearned, noLock, nil)
	if err != nil {
		t.Fatalf("RewritePageRules: %v", err)
	}
	after := finalRows(t, site)
	jobV := uint64(now.UnixNano())

	wantBuckets := map[time.Time]bool{}
	for _, c := range cases {
		b, a := before[c.id], after[c.id]
		if a.rest != b.rest {
			t.Errorf("%s: a column other than path/raw_path/excluded/_version changed", c.name)
		}
		if c.name == "before the window" {
			if a.version != b.version || a.path != b.path {
				t.Errorf("%s: rewritten although it is older than `from`: %+v -> %+v", c.name, b, a)
			}
			continue
		}
		path, raw, excl := pagerules.Reapply(rewriteRules, true, rewriteLearned, c.path, c.rawPath)
		if a.path != path || !eqp(a.rawPath, raw) || a.excluded == nil || *a.excluded != excl {
			t.Errorf("%s: stored (%q, %v, %v), the Go pipeline says (%q, %v, %v)", c.name, a.path, deref(a.rawPath), derefb(a.excluded), path, deref(raw), excl)
		}
		changed := b.path != path || !eqp(b.rawPath, raw) || b.excluded == nil || *b.excluded != excl
		switch {
		case !changed && a.version != b.version:
			t.Errorf("%s: unchanged by the rules but re-inserted (version %d -> %d)", c.name, b.version, a.version)
		case changed && c.name == "written after the job started" && a.version != b.version+1:
			t.Errorf("%s: version %d, want the version it read + 1 = %d", c.name, a.version, b.version+1)
		case changed && c.name != "written after the job started" && a.version != jobV:
			t.Errorf("%s: version %d, want the job's start %d", c.name, a.version, jobV)
		}
		if changed {
			wantBuckets[c.ts.Truncate(time.Hour)] = true // one marker per hour that held a rewritten row
		}
	}
	// The rules the fixture names must actually be exercised, or the comparisons above are vacuous.
	for _, name := range []string{"manual group", "manual exclude keeps the stored raw_path", "shape grouping", "learned parent wins and drops raw_path", "an old grouping no rule makes any more is undone", "NULL excluded becomes false, as the Postgres UPDATE writes"} {
		for _, c := range cases {
			if c.name == name && after[c.id].version == before[c.id].version {
				t.Errorf("%s: the fixture expected a rewrite and none happened", name)
			}
		}
	}
	if got := finalRows(t, other)[otherID]; got.path != "/blog/other-site" || got.version != 7 {
		t.Errorf("another site's row was touched: %+v", got)
	}
	if res.Windows < 4 || res.WindowsChanged == 0 || res.WindowsChanged == res.Windows {
		t.Errorf("windows %d, changed %d: want several windows, some with nothing to rewrite (day 3)", res.Windows, res.WindowsChanged)
	}

	got := markers(t, site)
	var gotB []time.Time
	for _, m := range got {
		gotB = append(gotB, m.bucket)
		if want := uint64(now.Add(eventstore.MarkerSkew()).UnixNano()); m.lsn != want {
			t.Errorf("marker %s lsn %d, want now + skew = %d", m.bucket, m.lsn, want)
		}
	}
	var wantB []time.Time
	for b := range wantBuckets {
		wantB = append(wantB, b)
	}
	sort.Slice(wantB, func(i, j int) bool { return wantB[i].Before(wantB[j]) })
	if len(gotB) != len(wantB) {
		t.Fatalf("dirty buckets %v, want exactly the hours of the rewritten rows %v", gotB, wantB)
	}
	for i := range wantB {
		if !gotB[i].Equal(wantB[i]) {
			t.Fatalf("dirty buckets %v, want %v", gotB, wantB)
		}
	}

	// Idempotent: a second run finds every triple already equal to its rule result.
	versions := countVersions(t, site)
	res2, err := store.RewritePageRules(ctx, site, from, rewriteRules, true, rewriteLearned, noLock, nil)
	if err != nil {
		t.Fatalf("second RewritePageRules: %v", err)
	}
	if res2.KeysChanged != 0 || res2.Rows != 0 || countVersions(t, site) != versions {
		t.Errorf("second run rewrote again: %+v, versions %d -> %d", res2, versions, countVersions(t, site))
	}
}

// A site with no rows is a no-op, not an error and not a loop from year 1.
func TestRewritePageRulesOnAnEmptySiteDoesNothing(t *testing.T) {
	site := newSite(t)
	res, err := writerStore(t).RewritePageRules(context.Background(), site, time.Time{}, rewriteRules, true, nil, noLock, nil)
	if err != nil || res.Windows != 0 {
		t.Fatalf("RewritePageRules on an empty site = %+v, %v; want no windows, nil", res, err)
	}
}

func eqp(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func deref(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func derefb(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}
