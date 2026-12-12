package database

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// * site_script_sightings (migration 290) against Postgres: the statements internal/sitesightings' recorder and the
// * install status run. The recorder's own tests drive it over a fake; what the SQL does is proven only here.

// sightingAt is one sighting of host for siteID with n events, first and last seen at the two instants.
func sightingAt(siteID, host string, first, last time.Time, n int64) ScriptSighting {
	return ScriptSighting{SiteID: siteID, Host: host, Kind: SightingKindOther, FirstSeenAt: first, LastSeenAt: last, Events: n}
}

// * A flush adds a host's events and widens its window (never narrows it), in one transaction for the whole batch;
// * a site that no longer exists is skipped without failing the others; a row the table's CHECKs would refuse is
// * skipped the same way.
// *
// * MUTATION CHECK: replace instead of add in the upsert and the events go red; take EXCLUDED's window instead of
// * LEAST/GREATEST and the window goes red; drop `WHERE EXISTS` and the missing site fails the batch (foreign key),
// * so the good row in it is never written; drop the Go guard and the impossible rows abort the transaction.
func TestFlushScriptSightingsAddsWidensAndSkipsWhatCannotBeWritten(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()
	siteID := seedSiteAt(t, c, orgID, "s"+uuid.New().String()[:12]+".example.com", false)

	t0 := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	if err := c.FlushScriptSightings(ctx, []ScriptSighting{sightingAt(siteID, "example.org", t0, t0.Add(time.Minute), 2)}); err != nil {
		t.Fatalf("first flush: %v", err)
	}
	// * A later batch: an earlier first sighting (a replica that flushed late), a later last one, three more events,
	// * together with a site that does not exist and four rows the CHECKs would refuse.
	missing := uuid.New().String()
	batch := []ScriptSighting{
		sightingAt(missing, "gone.example.org", t0, t0, 1),
		sightingAt(siteID, "example.org", t0.Add(-10*time.Minute), t0.Add(5*time.Minute), 3),
		sightingAt(siteID, "no-events.example.org", t0, t0, 0),
		sightingAt(siteID, "", t0, t0, 1),
		sightingAt(siteID, strings.Repeat("a", 250)+".org", t0, t0, 1),
		sightingAt(siteID, "backwards.example.org", t0, t0.Add(-time.Second), 1),
		{SiteID: siteID, Host: "bad-kind.example.org", Kind: "elsewhere", FirstSeenAt: t0, LastSeenAt: t0, Events: 1},
		{SiteID: siteID, Host: "localhost", Kind: SightingKindLocal, FirstSeenAt: t0, LastSeenAt: t0, Events: 1},
	}
	if err := c.FlushScriptSightings(ctx, batch); err != nil {
		t.Fatalf("second flush: %v (a site that is gone, or a row the table would refuse, must not fail the batch)", err)
	}

	got, err := c.ListScriptSightings(ctx, siteID, t0.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("ListScriptSightings: %v", err)
	}
	byHost := map[string]ScriptSighting{}
	for _, s := range got {
		byHost[s.Host] = s
	}
	if len(got) != 2 {
		t.Fatalf("the site has %d host(s), want example.org and localhost: %+v", len(got), got)
	}
	if s := byHost["example.org"]; s.Events != 5 || !s.FirstSeenAt.Equal(t0.Add(-10*time.Minute)) || !s.LastSeenAt.Equal(t0.Add(5*time.Minute)) || s.Kind != SightingKindOther {
		t.Errorf("example.org: %+v, want 5 events from %v to %v", s, t0.Add(-10*time.Minute), t0.Add(5*time.Minute))
	}
	if s := byHost["localhost"]; s.Events != 1 || s.Kind != SightingKindLocal {
		t.Errorf("localhost: %+v, want 1 event of kind local", s)
	}

	var forMissing int
	if err := c.getDB().QueryRowContext(ctx, `SELECT count(*) FROM site_script_sightings WHERE site_id = $1`, missing).Scan(&forMissing); err != nil || forMissing != 0 {
		t.Errorf("%d row(s) for a site that does not exist (err %v)", forMissing, err)
	}
}

// * A site keeps its MaxSightingsPerSite most recently seen hosts: the flush that brings a ninth deletes the one
// * seen longest ago, in the same transaction. Another site's rows are not touched by it.
// *
// * MUTATION CHECK: drop the trim and the count goes red; order it by first_seen_at or by events and the wrong host
// * is kept; trim without `site_id = $1` in the inner query and the other site loses its rows.
func TestFlushScriptSightingsKeepsTheMostRecentlySeenHosts(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()
	siteID := seedSiteAt(t, c, orgID, "s"+uuid.New().String()[:12]+".example.com", false)
	otherID := seedSiteAt(t, c, orgID, "s"+uuid.New().String()[:12]+".example.com", false)

	t0 := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	var batch []ScriptSighting
	for i := 0; i < MaxSightingsPerSite+4; i++ {
		// * host-0 was seen longest ago and has the MOST events: recency decides, not volume.
		at := t0.Add(time.Duration(i) * time.Minute)
		batch = append(batch, sightingAt(siteID, fmt.Sprintf("host-%02d.example.org", i), at, at, int64(100-i)))
	}
	for i := 0; i < 3; i++ {
		batch = append(batch, sightingAt(otherID, fmt.Sprintf("other-%d.example.org", i), t0, t0, 1))
	}
	if err := c.FlushScriptSightings(ctx, batch); err != nil {
		t.Fatalf("flush: %v", err)
	}

	got, err := c.ListScriptSightings(ctx, siteID, t0.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ListScriptSightings: %v", err)
	}
	if len(got) != MaxSightingsPerSite {
		t.Fatalf("the site keeps %d host(s), want %d", len(got), MaxSightingsPerSite)
	}
	// * Most recently seen first, and the four seen longest ago are gone.
	for i, s := range got {
		want := fmt.Sprintf("host-%02d.example.org", MaxSightingsPerSite+3-i)
		if s.Host != want {
			t.Errorf("position %d: %s, want %s (most recently seen first)", i, s.Host, want)
		}
	}
	if others, err := c.ListScriptSightings(ctx, otherID, t0.Add(-time.Hour)); err != nil || len(others) != 3 {
		t.Errorf("the other site has %d host(s) after the first site's trim (err %v), want its 3", len(others), err)
	}

	// * A host that comes back is the most recent again and pushes out the oldest that is left.
	back := t0.Add(2 * time.Hour)
	if err := c.FlushScriptSightings(ctx, []ScriptSighting{sightingAt(siteID, "host-00.example.org", back, back, 1)}); err != nil {
		t.Fatalf("flush: %v", err)
	}
	got, _ = c.ListScriptSightings(ctx, siteID, t0.Add(-time.Hour))
	if len(got) != MaxSightingsPerSite || got[0].Host != "host-00.example.org" {
		t.Fatalf("after a host came back: %d host(s), first %q; want %d with host-00 first", len(got), got[0].Host, MaxSightingsPerSite)
	}
	for _, s := range got {
		if s.Host == "host-04.example.org" {
			t.Error("host-04, the one seen longest ago, is still kept after a ninth host arrived")
		}
	}
}

// * The install status reads a site's hosts seen since a cutoff, and the purge deletes those last seen before one:
// * a host is read and kept by when it was LAST seen. And the rows go with their site.
// *
// * MUTATION CHECK: read or purge by first_seen_at and the long-running host goes red both ways; drop ON DELETE
// * CASCADE from migration 290 and the site cannot be deleted while it has rows.
func TestScriptSightingsAreReadAndPurgedByLastSeenAndGoWithTheirSite(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()
	siteID := seedSiteAt(t, c, orgID, "s"+uuid.New().String()[:12]+".example.com", false)

	now := time.Now().UTC().Truncate(time.Second)
	day := 24 * time.Hour
	if err := c.FlushScriptSightings(ctx, []ScriptSighting{
		// * Seen for the first time 60 days ago and again yesterday: current.
		sightingAt(siteID, "long-running.example.org", now.Add(-60*day), now.Add(-day), 9),
		// * Last seen 40 days ago: stale.
		sightingAt(siteID, "stale.example.org", now.Add(-50*day), now.Add(-40*day), 4),
	}); err != nil {
		t.Fatalf("flush: %v", err)
	}

	cutoff := now.Add(-30 * day)
	got, err := c.ListScriptSightings(ctx, siteID, cutoff)
	if err != nil || len(got) != 1 || got[0].Host != "long-running.example.org" {
		t.Fatalf("seen in the last 30 days: %+v (err %v), want long-running.example.org alone", got, err)
	}

	// * The purge is the table's, not the site's: count this site's rows before and after instead of the return
	// * value, which other tests' rows would move.
	if _, err := c.DeleteStaleScriptSightings(ctx, cutoff); err != nil {
		t.Fatalf("DeleteStaleScriptSightings: %v", err)
	}
	var hosts []string
	rows, err := c.getDB().QueryContext(ctx, `SELECT host FROM site_script_sightings WHERE site_id = $1 ORDER BY host`, siteID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, h)
	}
	rows.Close()
	if len(hosts) != 1 || hosts[0] != "long-running.example.org" {
		t.Fatalf("after the purge the site has %v, want long-running.example.org alone", hosts)
	}

	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM sites WHERE id = $1`, siteID); err != nil {
		t.Fatalf("deleting a site that has sightings: %v", err)
	}
	var left int
	if err := c.getDB().QueryRowContext(ctx, `SELECT count(*) FROM site_script_sightings WHERE site_id = $1`, siteID).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d sighting(s) outlived their site (err %v)", left, err)
	}
}

// * Two replicas can flush the same rows at once, each from its own recorder's map. FlushScriptSightings takes its
// * rows' locks in ONE order, by site and then host, whatever order its batch came in, so the second replica waits
// * for the first instead of holding one row while it waits for the other, which Postgres ends as a deadlock (R92,
// * 12-12-2026).
// *
// * Held without timing: another transaction holds the row that sorts first, the flush is handed the batch in the
// * opposite order and is waited for until Postgres shows it waiting on a lock, and then the row that sorts second is
// * asked for with NOWAIT. Taken in order, the flush is still waiting for the first row and has not touched the
// * second; in the batch's own order it would hold the second already.
// *
// * MUTATION CHECK: flush the batch in the order it came (drop sightingsInLockOrder from FlushScriptSightings) and
// * the second row is held: NOWAIT fails.
func TestFlushScriptSightingsLocksItsRowsInOneOrder(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()
	a := seedSiteAt(t, c, orgID, "s"+uuid.New().String()[:12]+".example.com", false)
	b := seedSiteAt(t, c, orgID, "s"+uuid.New().String()[:12]+".example.com", false)
	first, second := a, b
	if second < first {
		first, second = second, first
	}
	const host = "staging.example.org"
	t0 := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	if err := c.FlushScriptSightings(ctx, []ScriptSighting{sightingAt(first, host, t0, t0, 1), sightingAt(second, host, t0, t0, 1)}); err != nil {
		t.Fatalf("seed the two rows: %v", err)
	}

	holder, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	var one int
	if err := holder.QueryRowContext(ctx, `SELECT 1 FROM site_script_sightings WHERE site_id = $1 AND host = $2 FOR UPDATE`, first, host).Scan(&one); err != nil {
		t.Fatalf("hold the row that sorts first: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		// * The batch in the opposite order: the second row first.
		done <- c.FlushScriptSightings(ctx, []ScriptSighting{sightingAt(second, host, t0, t0.Add(time.Minute), 1), sightingAt(first, host, t0, t0.Add(time.Minute), 1)})
	}()

	// * Until the flush waits on a lock: the holder's, on the first row whichever order it took.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := c.getDB().QueryRowContext(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%INSERT INTO site_script_sightings%'`).Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the flush ended (%v) while another transaction held one of its rows", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the flush never waited on the held row")
		}
		time.Sleep(10 * time.Millisecond)
	}

	probe, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	probeErr := probe.QueryRowContext(ctx, `SELECT 1 FROM site_script_sightings WHERE site_id = $1 AND host = $2 FOR UPDATE NOWAIT`, second, host).Scan(&one)
	_ = probe.Rollback()
	if err := holder.Rollback(); err != nil {
		t.Fatalf("release the held row: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the flush failed once the row was released: %v", err)
	}
	if probeErr != nil {
		t.Fatalf("while the flush waited for the row that sorts first, it already held the one that sorts second (%v): "+
			"two replicas flushing the same rows in opposite orders deadlock", probeErr)
	}
}

// * Two replicas can flush the same site at once, each with hosts of its own, and each flush then trims the site to
// * its MaxSightingsPerSite most recently seen hosts. Each trim deletes a row the other's upsert holds: in one
// * transaction each, the two waited for each other and Postgres ended one as a deadlock (R92, 12-12-2026). A flush
// * takes its sites' advisory locks first, in site order (lockScriptSightingSites), so a second flush of a site waits
// * for the first to end before it touches a row.
// *
// * Held without timing: another transaction plays the other replica's flush (the site's lock as a flush takes it,
// * then its upsert of one host and one new host); the flush under test is started and waited for until Postgres
// * shows it waiting on a lock; then the other transaction trims, as its flush does next. Locked by site, the flush
// * is waiting for the site's lock and holds no row, the trim deletes the row it chose, and both end. Without the lock
// * the flush has upserted its host and waits to delete the other's, the trim waits for the flush's host, and one of
// * the two is ended as a deadlock.
// *
// * MUTATION CHECK: take no site lock in FlushScriptSightings and one of the two transactions ends as a deadlock.
func TestFlushScriptSightingsWaitsForAnotherFlushOfTheSite(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()
	site := seedSiteAt(t, c, orgID, "s"+uuid.New().String()[:12]+".example.com", false)

	// * The site holds MaxSightingsPerSite hosts, h1 seen longest ago.
	t0 := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	var seed []ScriptSighting
	for i := 1; i <= MaxSightingsPerSite; i++ {
		at := t0.Add(time.Duration(i) * time.Minute)
		seed = append(seed, sightingAt(site, fmt.Sprintf("h%d.example.org", i), at, at, 1))
	}
	if err := c.FlushScriptSightings(ctx, seed); err != nil {
		t.Fatalf("seed the site's hosts: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	// * The other replica's flush, by hand: the site's lock, then its upsert of h1 and of a host of its own.
	other, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback() }()
	var otherPID int
	if err := other.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&otherPID); err != nil {
		t.Fatal(err)
	}
	if err := lockScriptSightingSites(ctx, other, []string{site}); err != nil {
		t.Fatalf("the other flush's site lock: %v", err)
	}
	if _, err := other.ExecContext(ctx, `UPDATE site_script_sightings SET last_seen_at = $3, events = events + 1
		WHERE site_id = $1 AND host = $2`, site, "h1.example.org", now); err != nil {
		t.Fatalf("the other flush's upsert: %v", err)
	}
	if _, err := other.ExecContext(ctx, `INSERT INTO site_script_sightings (site_id, host, kind, first_seen_at, last_seen_at, events)
		VALUES ($1, 'other-new.example.org', 'other', $2, $2, 1)`, site, now); err != nil {
		t.Fatalf("the other flush's new host: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- c.FlushScriptSightings(ctx, []ScriptSighting{sightingAt(site, "h2.example.org", now, now, 1), sightingAt(site, "flush-new.example.org", now, now, 1)})
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := c.getDB().QueryRowContext(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> $1 AND wait_event_type = 'Lock'
			  AND (query LIKE '%site_script_sightings%' OR query LIKE '%pg_advisory_xact_lock%')`, otherPID).Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the flush ended (%v) while another flush of the site was under way", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the flush never waited for the other flush of the site")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// * The other replica trims the site, as its flush does next.
	_, trimErr := other.ExecContext(ctx, trimScriptSightingsSQL, site, MaxSightingsPerSite)
	if trimErr == nil {
		trimErr = other.Commit()
	}
	flushErr := <-done
	if trimErr != nil || flushErr != nil {
		t.Fatalf("two flushes of one site: the other's trim ended with %v, the flush with %v; want both to land", trimErr, flushErr)
	}
	var hosts int
	if err := c.getDB().QueryRowContext(ctx, `SELECT count(*) FROM site_script_sightings WHERE site_id = $1`, site).Scan(&hosts); err != nil {
		t.Fatal(err)
	}
	if hosts != MaxSightingsPerSite {
		t.Errorf("the site holds %d hosts after both flushes, want %d", hosts, MaxSightingsPerSite)
	}
}
