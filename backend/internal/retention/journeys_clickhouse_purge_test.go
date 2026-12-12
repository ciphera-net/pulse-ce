package retention

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// fakeJourneysWriter records what the retention purger asks the Journeys ClickHouse writer to do.
type fakeJourneysWriter struct {
	retention map[string]time.Time
	gcRuns    int
	sites     []string
	purged    []string
}

func (f *fakeJourneysWriter) WriteDay(context.Context, string, time.Time, []database.SessionFlowRecord, map[database.TransitionKey]int) error {
	return nil
}
func (f *fakeJourneysWriter) ResetSite(context.Context, string) error { return nil }
func (f *fakeJourneysWriter) PurgeRetention(_ context.Context, siteID string, cutoff time.Time) (uint64, error) {
	f.retention[siteID] = cutoff
	return 0, nil
}
func (f *fakeJourneysWriter) GCSuperseded(context.Context) (uint64, error) { f.gcRuns++; return 0, nil }
func (f *fakeJourneysWriter) SiteIDs(context.Context) ([]string, error)    { return f.sites, nil }
func (f *fakeJourneysWriter) PurgeSite(_ context.Context, siteID string) (uint64, error) {
	f.purged = append(f.purged, siteID)
	return 1, nil
}

// PUL-17: the journey step purges the ClickHouse Journeys store, Journeys' only store — the
// retention cutoff per site with retention (none for keep-forever), one garbage collection, and
// every site the store holds that no longer has a `sites` row (it has no foreign key to `sites`).
func TestRetentionPurgesJourneysOnClickHouse(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	kept := dbtesting.SeedSite(t, db, org)
	forever := dbtesting.SeedSite(t, db, org)
	gone := uuid.NewString() // * a site whose row was deleted

	w := &fakeJourneysWriter{retention: map[string]time.Time{}, sites: []string{kept.ID, forever.ID, gone}}
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })

	before := time.Now()
	p := NewPurger(db, time.Hour, nil)
	p.purgeJourneysClickHouse(ctx, []*database.SiteRetentionInfo{{ID: kept.ID, DataRetentionMonths: 6}, {ID: forever.ID, DataRetentionMonths: 0}})

	cutoff, ok := w.retention[kept.ID]
	if !ok || cutoff.Before(before.AddDate(0, -6, 0)) || cutoff.After(time.Now().AddDate(0, -6, 0)) {
		t.Fatalf("retention cutoff for the 6-month site = %v (ok=%v), want this run's now minus 6 months", cutoff, ok)
	}
	if _, ok := w.retention[forever.ID]; ok {
		t.Fatal("a keep-forever site was purged on ClickHouse")
	}
	if w.gcRuns != 1 {
		t.Fatalf("garbage collection ran %d times, want once", w.gcRuns)
	}
	sort.Strings(w.purged)
	if len(w.purged) != 1 || w.purged[0] != gone {
		t.Fatalf("purged sites %v, want only the one with no sites row", w.purged)
	}
}

// holdJourneysSiteLock holds siteID's Journeys lock (database/journeys_lock.go) until the returned
// release is called, the way a day write in progress does.
func holdJourneysSiteLock(t *testing.T, db *database.Client, siteID string) (release func()) {
	t.Helper()
	held, hold, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- db.WithJourneysSiteLock(context.Background(), siteID, 0, func(context.Context) error {
			close(held)
			<-hold
			return nil
		})
	}()
	<-held
	return func() {
		close(hold)
		if err := <-done; err != nil {
			t.Errorf("lock holder: %v", err)
		}
	}
}

// PUL-17, PR review (MEDIUM): the retention purge is a writer of the site's Journeys too, so it
// waits for a day write of that site to finish rather than deleting under it. (Its Postgres half
// went with session_flows / path_transitions; with no writer installed there is nothing to purge.)
func TestRetentionJourneysStepsWaitForTheSiteLock(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	sites := []*database.SiteRetentionInfo{{ID: site.ID, DataRetentionMonths: 6}}
	p := NewPurger(db, time.Hour, nil)

	for _, step := range []struct {
		name string
		run  func()
	}{
		{"clickhouse", func() {
			w := &fakeJourneysWriter{retention: map[string]time.Time{}, sites: []string{site.ID}}
			chjourneys.SetWriter(w)
			defer chjourneys.SetWriter(nil)
			p.purgeJourneysClickHouse(ctx, sites)
			if _, ok := w.retention[site.ID]; !ok {
				t.Error("the ClickHouse retention purge never ran for the site")
			}
		}},
	} {
		release := holdJourneysSiteLock(t, db, site.ID)
		done := make(chan struct{})
		go func() { step.run(); close(done) }()
		select {
		case <-done:
			t.Errorf("%s: the retention purge ran while a Journeys write of the site held its lock", step.name)
		case <-time.After(time.Second):
		}
		release()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: the retention purge never finished after the lock was released", step.name)
		}
	}
}
