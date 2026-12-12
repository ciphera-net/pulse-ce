package reprocess_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/reprocess"
)

// TestTriggerRewritesExactlyOneSystemOfRecord pins the switch of Phase 4 step 6 (design §4A.11): a
// reprocess rewrites Postgres `events` while it is the system of record and pulse.events once
// ClickHouse is — never both, never the other one. Before the ingest cut a ClickHouse rewrite would
// be stamped in nanoseconds and outrank every later CDC version of the row; after it, a Postgres
// rewrite would rewrite an empty table and leave the stored paths unchanged.
//
// Both modes seed the same path in both stores and look at both afterwards.
func TestTriggerRewritesExactlyOneSystemOfRecord(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	rules := []pagerules.Rule{{Type: "group", Pattern: "/blog/*", Label: "/blog/:slug"}}
	now := time.Now().UTC()

	pgPath := func(id string) string {
		var p string
		if err := c.DB().QueryRow(`SELECT path FROM events WHERE id = $1`, id).Scan(&p); err != nil {
			t.Fatalf("read postgres event: %v", err)
		}
		return p
	}

	t.Run("postgres", func(t *testing.T) {
		_ = eventstoretest.Admin(t) // skips without ClickHouse: the point is that ClickHouse stays untouched
		site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
		eventstoretest.CleanupSite(t, site.ID)
		pgID := seedPageview(t, c, site.ID, "/blog/post-1", now.Add(-time.Hour))
		chID := eventstoretest.SeedRow(t, site.ID, "/blog/post-1", now.Add(-time.Hour))

		if ran, err := reprocess.Trigger(ctx, c, site.ID, rules, nil, false, 6, &now); err != nil || !ran {
			t.Fatalf("Trigger = %v, %v; want true, nil", ran, err)
		}
		if got := pgPath(pgID); got != "/blog/:slug" {
			t.Errorf("Postgres events path = %q, want /blog/:slug: Postgres is the system of record", got)
		}
		if got, ok := eventstoretest.Path(t, site.ID, chID); !ok || got != "/blog/post-1" {
			t.Errorf("pulse.events path = %q (present %v), want /blog/post-1 untouched: before the cut only pulse-cdc writes it", got, ok)
		}
	})

	t.Run("clickhouse", func(t *testing.T) {
		eventstoretest.Install(t)
		site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
		eventstoretest.CleanupSite(t, site.ID)
		pgID := seedPageview(t, c, site.ID, "/blog/post-1", now.Add(-time.Hour))
		chID := eventstoretest.SeedRow(t, site.ID, "/blog/post-1", now.Add(-time.Hour))

		if ran, err := reprocess.Trigger(ctx, c, site.ID, rules, nil, false, 6, &now); err != nil || !ran {
			t.Fatalf("Trigger = %v, %v; want true, nil", ran, err)
		}
		if got, ok := eventstoretest.Path(t, site.ID, chID); !ok || got != "/blog/:slug" {
			t.Errorf("pulse.events path = %q (present %v), want /blog/:slug: ClickHouse is the system of record", got, ok)
		}
		if got := pgPath(pgID); got != "/blog/post-1" {
			t.Errorf("Postgres events path = %q, want /blog/post-1 untouched once ClickHouse is the system of record", got)
		}
	})
}

// TestTriggerOnClickHouseWaitsForADeletionOfTheSameSite: each rewrite window runs under the site's
// events lock, which a deletion holds for its whole delete, so a rewrite cannot read a row before a
// delete and re-insert it after (a lightweight DELETE masks only rows that exist when it runs).
func TestTriggerOnClickHouseWaitsForADeletionOfTheSameSite(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	now := time.Now().UTC()
	chID := eventstoretest.SeedRow(t, site.ID, "/blog/post-1", now.Add(-time.Hour))

	held := make(chan struct{})
	release := make(chan struct{})
	lockErr := make(chan error, 1)
	go func() {
		lockErr <- c.WithSiteEventsLock(ctx, site.ID, 0, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	done := make(chan error, 1)
	go func() {
		_, err := reprocess.Trigger(ctx, c, site.ID, []pagerules.Rule{{Type: "group", Pattern: "/blog/*", Label: "/blog/:slug"}}, nil, false, 6, &now)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Trigger finished (%v) while a deletion held the site's events lock", err)
	case <-time.After(1500 * time.Millisecond):
	}
	if got, _ := eventstoretest.Path(t, site.ID, chID); got != "/blog/post-1" {
		t.Fatalf("the row was rewritten to %q while the lock was held", got)
	}
	close(release)
	if err := <-lockErr; err != nil {
		t.Fatalf("holding the lock: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if got, _ := eventstoretest.Path(t, site.ID, chID); got != "/blog/:slug" {
		t.Errorf("after the lock was released the row is %q, want /blog/:slug", got)
	}
}
