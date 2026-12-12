package eventstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
)

// Cut gate 7 (design §4A.11, §4A.14): retention, whole-site deletion and the orphan sweep cover
// pulse.event_engagement, as the write identity. Its rows are keyed by their event's own timestamp, so
// retention's cutoff removes exactly the measures of the events it deletes; a deleted site's engagement
// goes with its events, also when the events were already gone; and a site with engagement but no
// events is listed by the orphan sweep.
//
// Mutations: retention leaving engagement behind; the whole-site delete leaving it behind (or skipping
// it when the events are already gone); SiteIDs reading pulse.events alone — each fails here.
func TestCutRetentionAndSiteDeletionCoverEngagement(t *testing.T) {
	s := writerStore(t)
	ctx := context.Background()
	admin := adminConn(t)
	if err := admin.Exec(ctx, fmt.Sprintf(engagementSchema, "pulse.event_engagement")); err != nil {
		t.Fatalf("create pulse.event_engagement: %v", err)
	}
	site, gone, orphan := newSite(t), newSite(t), newSite(t)
	t.Cleanup(func() {
		for _, id := range []string{site, gone, orphan} {
			_ = admin.Exec(ctx, `ALTER TABLE pulse.event_engagement DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", id))
		}
	})
	cutoff := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	ns := func(t time.Time) uint64 { return uint64(t.UnixNano()) }
	old, kept := uuid.NewString(), uuid.NewString()
	seed(t, site,
		ev{id: old, ts: cutoff.Add(-time.Hour), path: "/old", excluded: boolp(false), version: ns(cutoff)},
		ev{id: kept, ts: cutoff.Add(time.Hour), path: "/new", excluded: boolp(false), version: ns(cutoff)})
	engagementRow(t, "pulse.event_engagement", site, old, cutoff.Add(-time.Hour), 1)
	engagementRow(t, "pulse.event_engagement", site, kept, cutoff.Add(time.Hour), 1)

	if n, err := s.DeleteSiteEventsBefore(ctx, site, cutoff, noLock); err != nil || n != 1 {
		t.Fatalf("DeleteSiteEventsBefore = %d, %v; want 1", n, err)
	}
	if got := engagementIDs(t, site); len(got) != 1 || !got[kept] {
		t.Fatalf("engagement after retention: %v; want only the kept event's", got)
	}

	// A whole-site delete takes the engagement too — and finishes it when the events went earlier.
	gEv := uuid.NewString()
	seed(t, gone, ev{id: gEv, ts: cutoff.Add(time.Hour), path: "/g", excluded: boolp(false), version: ns(cutoff)})
	engagementRow(t, "pulse.event_engagement", gone, gEv, cutoff.Add(time.Hour), 1)
	if _, err := s.DeleteSiteEvents(ctx, gone, noLock); err != nil {
		t.Fatal(err)
	}
	if got := engagementIDs(t, gone); len(got) != 0 {
		t.Fatalf("a deleted site's engagement survived: %v", got)
	}

	// An orphan: engagement rows, no event rows. The sweep lists it, and the delete clears it.
	engagementRow(t, "pulse.event_engagement", orphan, uuid.NewString(), cutoff.Add(time.Hour), 1)
	ids, err := s.SiteIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range ids {
		found = found || id == orphan
	}
	if !found {
		t.Fatal("a site with engagement but no events is not listed for the orphan sweep")
	}
	if _, err := s.DeleteSiteEvents(ctx, orphan, noLock); err != nil {
		t.Fatal(err)
	}
	if got := engagementIDs(t, orphan); len(got) != 0 {
		t.Fatalf("the orphan's engagement survived its delete: %v", got)
	}
}
