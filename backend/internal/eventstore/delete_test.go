package eventstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// Retention's primitive masks exactly the site's rows older than the cutoff — every version of each,
// tombstones included — leaves the rest and every other site alone, and dirty-marks only the boundary
// day's deleted buckets, after the delete.
func TestDeleteSiteEventsBeforeMasksOnlyTheSitesOlderRows(t *testing.T) {
	ctx := context.Background()
	site, other := newSite(t), newSite(t)
	now := time.Now().UTC().Truncate(time.Minute)
	before := now.Add(-10 * 24 * time.Hour)
	old := ev{id: uuid.NewString(), ts: before.Add(-30 * time.Hour), path: "/old", version: 10, session: "a"}
	boundary := ev{id: uuid.NewString(), ts: before.Add(-2 * time.Hour), path: "/boundary", version: 10, session: "a"}
	boundaryV2 := boundary
	boundaryV2.version, boundaryV2.path = 20, "/boundary-v2"
	tomb := ev{id: uuid.NewString(), ts: before.Add(-3 * time.Hour), path: "/tomb", version: 11, deleted: 1, session: "a"}
	kept := ev{id: uuid.NewString(), ts: before.Add(time.Hour), path: "/kept", version: 10, session: "a"}
	atCutoff := ev{id: uuid.NewString(), ts: before, path: "/at-cutoff", version: 10, session: "a"} // `<`, not `<=`
	// One insert per version: optimize_on_insert collapses two versions of a key inside one block.
	seed(t, site, old, boundary, tomb, kept, atCutoff)
	seed(t, site, boundaryV2)
	otherOld := ev{id: uuid.NewString(), ts: before.Add(-30 * time.Hour), path: "/other", version: 10, session: "b"}
	seed(t, other, otherOld)

	store := writerStore(t)
	eventstore.SetClock(store, func() time.Time { return now })
	// A background merge may collapse the boundary row's two versions at any moment (even between a
	// count here and the store's own), so the count is bounded, not pinned: 3 rows, 4 versions at most.
	n, err := store.DeleteSiteEventsBefore(ctx, site, before, noLock)
	if err != nil {
		t.Fatalf("DeleteSiteEventsBefore: %v", err)
	}
	if n < 3 || n > 4 {
		t.Errorf("deleted %d row versions, want 3 or 4 (old, the boundary row's one or two versions, the tombstone)", n)
	}
	got := finalRows(t, site)
	if len(got) != 2 || got[kept.id].path != "/kept" || got[atCutoff.id].path != "/at-cutoff" {
		t.Fatalf("rows left after retention = %v, want the kept row and the row exactly at the cutoff", got)
	}
	if countVersions(t, site) != 2 {
		t.Errorf("%d row versions still readable, want 2: an older version left unmasked would come back through FINAL", countVersions(t, site))
	}
	if r, ok := finalRows(t, other)[otherOld.id]; !ok || r.path != "/other" {
		t.Errorf("another site's row older than the cutoff was deleted: %v", finalRows(t, other))
	}
	m := markers(t, site)
	wantBuckets := map[time.Time]bool{boundary.ts.Truncate(15 * time.Minute): true, tomb.ts.Truncate(15 * time.Minute): true}
	if len(m) != len(wantBuckets) {
		t.Fatalf("markers %v, want the boundary day's deleted buckets %v and nothing older", m, wantBuckets)
	}
	for _, mk := range m {
		if !wantBuckets[mk.bucket] {
			t.Errorf("marker for %s, which is not a deleted bucket in the 24 h before the cutoff", mk.bucket)
		}
		if want := uint64(now.Add(eventstore.MarkerSkew()).UnixNano()); mk.lsn != want {
			t.Errorf("marker lsn %d, want now + skew %d", mk.lsn, want)
		}
	}
}

// A pass with nothing to delete sends no mutation: on this server a DELETE is a mutation over every
// part of the partitions it touches even when nothing matches, and retention runs for every site daily.
func TestDeleteSiteEventsBeforeWithNothingToDeleteSendsNoMutation(t *testing.T) {
	site := newSite(t)
	now := time.Now().UTC()
	seed(t, site, ev{id: uuid.NewString(), ts: now.Add(-time.Hour), path: "/recent", version: 1, session: "a"})
	n, err := writerStore(t).DeleteSiteEventsBefore(context.Background(), site, now.Add(-24*time.Hour), noLock)
	if err != nil || n != 0 {
		t.Fatalf("DeleteSiteEventsBefore = %d, %v; want 0, nil", n, err)
	}
	if m := mutationsOn(t, site); m != 0 {
		t.Errorf("%d mutation(s) sent for a pass that had nothing to delete", m)
	}
	if len(finalRows(t, site)) != 1 {
		t.Error("the recent row was deleted")
	}
}

// A deleted site's rows all go, every version, and nothing is dirty-marked (its per-day state is
// removed whole by the day-state orphan pass).
func TestDeleteSiteEventsRemovesEveryVersionOfEveryRow(t *testing.T) {
	ctx := context.Background()
	site, other := newSite(t), newSite(t)
	now := time.Now().UTC()
	a := ev{id: uuid.NewString(), ts: now.Add(-48 * time.Hour), path: "/a", version: 1, session: "s"}
	a2 := a
	a2.version = 2
	b := ev{id: uuid.NewString(), ts: now.Add(-time.Minute), path: "/b", version: 1, session: "s"}
	seed(t, site, a, b)
	seed(t, site, a2) // its own insert: optimize_on_insert collapses two versions inside one block
	seed(t, other, ev{id: uuid.NewString(), ts: now.Add(-time.Minute), path: "/o", version: 1, session: "s"})

	store := writerStore(t)
	n, err := store.DeleteSiteEvents(ctx, site, noLock)
	if err != nil || n < 2 || n > 3 { // 3 versions, or 2 once a background merge collapsed a's two
		t.Fatalf("DeleteSiteEvents = %d, %v; want 2 or 3, nil", n, err)
	}
	if countVersions(t, site) != 0 {
		t.Errorf("%d row versions of the deleted site are still readable", countVersions(t, site))
	}
	if len(finalRows(t, other)) != 1 {
		t.Error("another site's row was deleted")
	}
	if m := markers(t, site); len(m) != 0 {
		t.Errorf("a deleted site was dirty-marked: %v", m)
	}
	ids, err := store.SiteIDs(ctx)
	if err != nil {
		t.Fatalf("SiteIDs: %v", err)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	if seen[site] || !seen[other] {
		t.Errorf("SiteIDs after the delete: deleted site listed=%v, other site listed=%v; want false, true", seen[site], seen[other])
	}
}
