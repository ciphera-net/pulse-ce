package database_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// * siteHost is the address seedSite gives the site with this id. A count of dropped visits names the address its
// * site had when it was made, and is stored only while the site still has it (FlushIngestDrops), so every bucket a
// * test here flushes carries it.
func siteHost(id string) string { return "d5-" + id[:8] + ".example" }

// * seedSite inserts a minimal sites row and returns its id. site_ingest_drops
// * has an FK to it, so every test here needs one.
func seedSite(t *testing.T, db *database.Client, tz string) string {
	t.Helper()
	id := uuid.NewString()
	slug := "d5-" + id[:8]
	_, err := db.GetDB().ExecContext(context.Background(), `
		INSERT INTO sites (id, user_id, domain, name, timezone, slug)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, id, uuid.NewString(), siteHost(id), "D5 test", tz, slug)
	if err != nil {
		t.Fatalf("seed site: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM sites WHERE id = $1`, id)
	})
	return id
}

func TestFlushIngestDrops_UpsertAccumulates(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")
	hour := time.Now().UTC().Truncate(time.Hour)

	for i := 0; i < 3; i++ {
		if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
			{SiteID: site, Host: siteHost(site), BucketHour: hour, Reason: "quarantined", Drops: 5},
		}); err != nil {
			t.Fatalf("flush %d: %v", i, err)
		}
	}

	var got int64
	if err := db.GetDB().QueryRowContext(ctx,
		`SELECT drops FROM site_ingest_drops WHERE site_id=$1 AND reason='quarantined'`, site,
	).Scan(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	// * ADDS, not replaces. The recorder's retry-on-failure correctness depends
	// * on this being additive AND on the batch being atomic (next test).
	if got != 15 {
		t.Errorf("three flushes of 5 must accumulate to 15, got %d", got)
	}
}

// 🔴 THE PROPERTY THE RETRY PATH DEPENDS ON.
//
// The recorder re-submits a failed batch verbatim. Because the UPSERT ADDS, that
// is only safe if a failed flush applied NOTHING. This drives a batch whose
// second row violates the reason CHECK and asserts the FIRST row is absent
// afterwards — i.e. that the whole thing rolled back.
//
// Without the transaction, the first row would be committed, the retry would add
// it a second time, and the count would drift upward on every failure. That is
// the self-poisoning retry shape pulse-backend #412 fixed elsewhere.
func TestFlushIngestDrops_BatchIsAtomic(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")
	hour := time.Now().UTC().Truncate(time.Hour)

	_, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: hour, Reason: "quarantined", Drops: 7},
		{SiteID: site, Host: siteHost(site), BucketHour: hour, Reason: "not_a_real_reason", Drops: 1},
	})
	if err == nil {
		t.Fatal("a batch containing an invalid reason must fail")
	}

	var n int
	if err := db.GetDB().QueryRowContext(ctx,
		`SELECT count(*) FROM site_ingest_drops WHERE site_id=$1`, site,
	).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("a failed batch must leave NOTHING applied, found %d row(s) — the retry would double-count", n)
	}
}

// 🔑 THE TIMEZONE PROPERTY, AND IT IS THE WHOLE REASON BUCKETS ARE UTC HOURS.
//
// The same stored instant must resolve to a DIFFERENT local day for two sites in
// different timezones. An implementation that truncated in UTC (or that stored a
// pre-computed local day, the daily_stats mistake) returns the same day for both
// and passes any test that only checks one timezone — so this asserts the
// DISAGREEMENT, not just one answer.
func TestGetSiteIngestDrops_ResolvesSiteLocalDays(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	// Yesterday at 13:00 UTC. Auckland is UTC+12, so this instant is already
	// TOMORROW there relative to its UTC day — the discriminating case.
	instant := time.Now().UTC().AddDate(0, 0, -1).Truncate(24 * time.Hour).Add(13 * time.Hour)

	akl, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		t.Fatalf("load Auckland: %v", err)
	}
	wantUTC := instant.Format("2006-01-02")
	wantAKL := instant.In(akl).Format("2006-01-02")
	if wantUTC == wantAKL {
		t.Fatalf("test setup is not discriminating: both timezones say %s", wantUTC)
	}

	siteUTC := seedSite(t, db, "UTC")
	siteAKL := seedSite(t, db, "Pacific/Auckland")
	for _, s := range []string{siteUTC, siteAKL} {
		if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
			{SiteID: s, Host: siteHost(s), BucketHour: instant, Reason: "site_rate_limit", Drops: 4},
		}); err != nil {
			t.Fatalf("flush: %v", err)
		}
	}

	gotUTC, err := db.GetSiteIngestDrops(ctx, siteUTC, "UTC", 7)
	if err != nil {
		t.Fatalf("read UTC site: %v", err)
	}
	gotAKL, err := db.GetSiteIngestDrops(ctx, siteAKL, "Pacific/Auckland", 7)
	if err != nil {
		t.Fatalf("read Auckland site: %v", err)
	}

	if len(gotUTC) != 1 || gotUTC[0].Day != wantUTC {
		t.Errorf("UTC site: want one day %s, got %+v", wantUTC, gotUTC)
	}
	if len(gotAKL) != 1 || gotAKL[0].Day != wantAKL {
		t.Errorf("Auckland site: want one day %s, got %+v", wantAKL, gotAKL)
	}
	if len(gotUTC) == 1 && len(gotAKL) == 1 && gotUTC[0].Day == gotAKL[0].Day {
		t.Error("the same instant resolved to the same local day in UTC and Auckland — the timezone is not being applied")
	}
	if len(gotAKL) == 1 {
		if gotAKL[0].Total != 4 || gotAKL[0].Byreas["site_rate_limit"] != 4 {
			t.Errorf("counts must survive the timezone resolution: %+v", gotAKL[0])
		}
	}
}

// * An unknown timezone is an error, never a silent fallback to UTC. Silently
// * shifting a support answer by up to 13 hours is worse than refusing it.
func TestGetSiteIngestDrops_RejectsUnknownTimezone(t *testing.T) {
	db := dbtesting.OpenDB(t)
	site := seedSite(t, db, "UTC")
	if _, err := db.GetSiteIngestDrops(context.Background(), site, "Mars/Olympus_Mons", 7); err == nil {
		t.Error("an unknown timezone must be an error, not a silent UTC fallback")
	}
}

func TestGetSiteIngestDrops_RejectsNonPositiveDays(t *testing.T) {
	db := dbtesting.OpenDB(t)
	site := seedSite(t, db, "UTC")
	if _, err := db.GetSiteIngestDrops(context.Background(), site, "UTC", 0); err == nil {
		t.Error("days=0 must be an error rather than an empty window silently reading as 'no drops'")
	}
}

// * A day outside the requested window must be absent. The window is anchored on
// * the site's CURRENT local day, so a bucket older than `days` is excluded.
func TestGetSiteIngestDrops_HonoursTheWindow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")

	recent := time.Now().UTC().Truncate(time.Hour)
	old := recent.AddDate(0, 0, -30)

	if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: recent, Reason: "quarantined", Drops: 1},
		{SiteID: site, Host: siteHost(site), BucketHour: old, Reason: "quarantined", Drops: 99},
	}); err != nil {
		t.Fatalf("flush: %v", err)
	}

	got, err := db.GetSiteIngestDrops(ctx, site, "UTC", 7)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var total int64
	for _, d := range got {
		total += d.Total
	}
	if total != 1 {
		t.Errorf("a 7-day window must exclude the 30-day-old bucket: want total 1, got %d (%+v)", total, got)
	}
}

func TestDeleteExpiredIngestDropsBatch(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")

	now := time.Now().UTC().Truncate(time.Hour)
	if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: now, Reason: "quarantined", Drops: 1},
		{SiteID: site, Host: siteHost(site), BucketHour: now.AddDate(0, 0, -100), Reason: "quarantined", Drops: 1},
		{SiteID: site, Host: siteHost(site), BucketHour: now.AddDate(0, 0, -200), Reason: "test_traffic", Drops: 1},
	}); err != nil {
		t.Fatalf("flush: %v", err)
	}

	cutoff := now.AddDate(0, 0, -90)
	deleted, err := db.DeleteExpiredIngestDropsBatch(ctx, cutoff, 1000)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if deleted != 2 {
		t.Errorf("want 2 expired buckets deleted, got %d", deleted)
	}

	var n int
	if err := db.GetDB().QueryRowContext(ctx,
		`SELECT count(*) FROM site_ingest_drops WHERE site_id=$1`, site,
	).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("the in-window bucket must survive the purge: %d rows left", n)
	}
}

// * The FK is ON DELETE CASCADE, so deleting a site takes its drop counters with
// * it. That is what keeps this table out of the 28-08-2026 retention review's
// * "grows forever, reachable by nothing" list.
func TestIngestDrops_CascadeOnSiteDelete(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")

	if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: time.Now().UTC().Truncate(time.Hour), Reason: "quarantined", Drops: 3},
	}); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if _, err := db.GetDB().ExecContext(ctx, `DELETE FROM sites WHERE id = $1`, site); err != nil {
		t.Fatalf("delete site: %v", err)
	}

	var n int
	if err := db.GetDB().QueryRowContext(ctx,
		`SELECT count(*) FROM site_ingest_drops WHERE site_id=$1`, site,
	).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("drop counters must cascade with the site, %d row(s) orphaned", n)
	}
}

// 🔴 A SITE WITH NO DROPS MUST ANSWER `[]`, NOT `null`.
//
// This shipped to production on 28-08-2026 and was found the same day: `var out
// []SiteIngestDropDay` stays nil when the query returns no rows, and a nil Go
// slice marshals to JSON `null`. A consumer calling `buckets.map(...)` throws on
// it — and the panel that renders this is a panel about ABSENCE, so "no drops"
// is its most ordinary case, not an edge one.
//
// Asserted at the data layer AND at the wire (see
// TestAdminIngestDrops_EmptyRangeIsAnEmptyArrayNotNull), because only the second
// catches a regression introduced between here and the handler.
func TestGetSiteIngestDrops_EmptyRangeReturnsAnEmptySliceNotNil(t *testing.T) {
	db := dbtesting.OpenDB(t)
	site := seedSite(t, db, "Europe/Brussels")

	got, err := db.GetSiteIngestDrops(context.Background(), site, "Europe/Brussels", 14)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("a site with no drops returned a NIL slice. It marshals to JSON `null`, " +
			"and every consumer doing buckets.map(...) breaks on it. Return []T{}.")
	}
	if len(got) != 0 {
		t.Fatalf("expected no buckets, got %d", len(got))
	}
}

// The same property for a site that HAS drops, but none inside the window —
// the case a nil check at the call site would still get wrong, because the
// query runs and simply matches nothing.
func TestGetSiteIngestDrops_DropsOutsideTheWindowStillAnswerAnEmptyArray(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")

	old := time.Now().UTC().AddDate(0, 0, -40).Truncate(time.Hour)
	if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: old, Reason: "site_rate_limit", Drops: 3},
	}); err != nil {
		t.Fatalf("flush: %v", err)
	}

	got, err := db.GetSiteIngestDrops(ctx, site, "UTC", 7)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("drops exist but fall outside the window, and the answer was NIL — " +
			"`[]` is the honest shape for 'we looked and found none in range'")
	}
	if len(got) != 0 {
		t.Fatalf("the 40-day-old bucket leaked into a 7-day window: %+v", got)
	}
}

// 🔴 A COUNT IS STORED ONLY WHILE ITS SITE STILL HAS THE ADDRESS IT WAS MADE UNDER.
//
// A site's address can be changed until its first visit, and that change deletes the site's counts: they say
// "requests for this address reach Pulse and are refused". A count waits in a server's memory for up to a flush
// interval, so one made before the change and flushed after it would put them back. And a bucket that cannot be
// written (its site is gone, its id is no id) is left out by itself, where it used to fail the whole flush, again at
// every retry.
//
// FAULTS THIS IS WRITTEN TO CATCH (it needs Postgres, which CI has): hold the sites by their id alone (drop the
// address from holdSitesAtAddress) and the old address's counts are stored after the change, here and in the next
// test; write every bucket that was asked and the flush fails on the site that is gone.
func TestFlushIngestDrops_OnlyWhileTheSiteHasTheAddress(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")
	other := seedSite(t, db, "UTC")
	hour := time.Now().UTC().Truncate(time.Hour)
	count := func(id string) (rows int, drops int64) {
		t.Helper()
		if err := db.GetDB().QueryRowContext(ctx,
			`SELECT count(*), COALESCE(SUM(drops), 0) FROM site_ingest_drops WHERE site_id = $1`, id).Scan(&rows, &drops); err != nil {
			t.Fatalf("count: %v", err)
		}
		return rows, drops
	}

	applied, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: hour, Reason: "test_traffic", Drops: 3},
		{SiteID: site, Host: "another-address.example", BucketHour: hour, Reason: "test_traffic", Drops: 100},
		{SiteID: site, BucketHour: hour, Reason: "session_dedup", Drops: 100}, // names no address at all
		{SiteID: other, Host: siteHost(other), BucketHour: hour, Reason: "site_rate_limit", Drops: 5},
		{SiteID: uuid.NewString(), Host: "gone.example", BucketHour: hour, Reason: "test_traffic", Drops: 100}, // no such site
		{SiteID: "not-an-id", Host: siteHost(site), BucketHour: hour, Reason: "test_traffic", Drops: 100},
	})
	if err != nil {
		t.Fatalf("a batch with buckets that cannot be stored failed whole: %v", err)
	}
	if applied != 2 {
		t.Errorf("applied %d buckets, want the 2 whose site has the address they name", applied)
	}
	if rows, drops := count(site); rows != 1 || drops != 3 {
		t.Errorf("the site holds %d row(s) with %d drops; want 1 row with 3", rows, drops)
	}
	if rows, drops := count(other); rows != 1 || drops != 5 {
		t.Errorf("the other site holds %d row(s) with %d drops; want 1 row with 5", rows, drops)
	}

	// The change of address deletes the site's counts, and a count made before it is not stored after it.
	moved := "moved-" + siteHost(site)
	if _, changed, err := db.ChangeSiteAddress(ctx, site, moved); err != nil || !changed {
		t.Fatalf("change the site's address: changed %v, err %v", changed, err)
	}
	if rows, _ := count(site); rows != 0 {
		t.Fatalf("the change left %d row(s): what follows proves nothing", rows)
	}
	applied, err = db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: siteHost(site), BucketHour: hour, Reason: "test_traffic", Drops: 7},
	})
	if err != nil || applied != 0 {
		t.Errorf("a count of the old address flushed after the change: applied %d, err %v; want 0 and no error", applied, err)
	}
	if rows, drops := count(site); rows != 0 {
		t.Errorf("the old address's count came back: %d row(s), %d drops", rows, drops)
	}
	// What the new address drops is counted as ever.
	if applied, err = db.FlushIngestDrops(ctx, []database.IngestDropBucket{
		{SiteID: site, Host: moved, BucketHour: hour, Reason: "test_traffic", Drops: 2},
	}); err != nil || applied != 1 {
		t.Errorf("a count of the new address: applied %d, err %v; want 1", applied, err)
	}
	if rows, drops := count(site); rows != 1 || drops != 2 {
		t.Errorf("the site holds %d row(s) with %d drops; want the new address's 1 row with 2", rows, drops)
	}
}

// 🔴 THE FLUSH TAKES THE SITE'S ROW BEFORE ANY COUNTS ROW, as the change of address does, AND WAITS FOR NOBODY.
//
// Before 04-12-2026 it locked a counts row first (adding to a bucket that exists checks no foreign key) and the
// site's row afterwards (a new bucket does), while a change locks the site's row first and deletes the counts
// afterwards: two orders, and a deadlock when both ran. Now the site's row comes first. And it is never waited for:
// a batch names many sites, and a flush that waited for one row while holding the others deadlocked with a
// deletion of several sites, and sat behind one site's deletion (up to 25 seconds) holding all the others. A site
// whose row is held for a change or a deletion is left out of this flush, and every other site is written at once.
//
// Here another session holds the site's row as a change (or a deletion) does. A flush that would only ADD TO AN
// EXISTING bucket of that site must not touch it, and must not wait either: it returns, with the other site of its
// batch written. When that session gives the row up, the next flush counts as ever; when it commits a change, the
// old address's count is not stored.
//
// FAULTS THIS IS WRITTEN TO CATCH: write the counts without holding the site's row first and the held site's
// bucket takes the add at once (applied 2, 8 drops: the old order); wait for the row (drop SKIP LOCKED) and the
// flush does not return while the row is held.
func TestFlushIngestDrops_HoldsTheSitesRowBeforeTheCountsAndWaitsForNobody(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := seedSite(t, db, "UTC")
	free := seedSite(t, db, "UTC")
	hour := time.Now().UTC().Truncate(time.Hour)
	ofSite := database.IngestDropBucket{SiteID: site, Host: siteHost(site), BucketHour: hour, Reason: "test_traffic", Drops: 4}
	ofFree := database.IngestDropBucket{SiteID: free, Host: siteHost(free), BucketHour: hour, Reason: "test_traffic", Drops: 5}
	if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{ofSite}); err != nil {
		t.Fatalf("seed the bucket: %v", err)
	}
	drops := func(id string) (n int64) {
		t.Helper()
		if err := db.GetDB().QueryRowContext(ctx, `SELECT COALESCE(SUM(drops), 0) FROM site_ingest_drops WHERE site_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// hold takes the site's row as a change of address or a deletion does, in a session of its own.
	hold := func() *sql.Tx {
		t.Helper()
		tx, err := db.GetDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// However the test ends, the row is let go before the site's own cleanup deletes it (registered after it, so
		// it runs first; giving up a transaction that is over already does nothing). A helper that fails the test
		// while the row is held would otherwise leave that delete waiting until the whole package timed out.
		t.Cleanup(func() { _ = tx.Rollback() })
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sites WHERE id = $1 FOR UPDATE`, site).Scan(&one); err != nil {
			t.Fatalf("hold the site's row: %v", err)
		}
		return tx
	}
	// flush runs one flush of both sites' counts and fails the test when it does not come back: it must never wait
	// for the session that holds the site's row.
	flush := func(held *sql.Tx) int {
		t.Helper()
		type result struct {
			applied int
			err     error
		}
		done := make(chan result, 1)
		go func() {
			applied, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{ofSite, ofFree})
			done <- result{applied, err}
		}()
		select {
		case r := <-done:
			if r.err != nil {
				_ = held.Rollback()
				t.Fatalf("a flush beside a held row failed: %v", r.err)
			}
			return r.applied
		case <-time.After(5 * time.Second):
			// Let it go before failing, so that neither it nor the cleanup is left waiting.
			_ = held.Rollback()
			<-done
			t.Fatal("the flush waited for the session that holds the site's row")
			return 0
		}
	}

	// * The row is held and then given up (a change that is refused under its lock, a deletion that fails).
	tx := hold()
	if applied := flush(tx); applied != 1 {
		_ = tx.Rollback()
		t.Fatalf("beside a held row the flush applied %d bucket(s), want the other site's 1", applied)
	}
	if got := drops(free); got != 5 {
		t.Errorf("the other site of the batch holds %d drops, want its 5: it must not wait for a row that is not its own", got)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := drops(site); got != 4 {
		t.Errorf("the held site holds %d drops, want the 4 from before: its row was held, so nothing may be added", got)
	}
	// Given up: the next flush counts for both sites.
	if applied, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{ofSite, ofFree}); err != nil || applied != 2 {
		t.Fatalf("after the row was given up: applied %d, err %v; want 2", applied, err)
	}
	if s, f := drops(site), drops(free); s != 8 || f != 10 {
		t.Errorf("after the row was given up the sites hold %d and %d drops, want 8 and 10", s, f)
	}

	// * The row is held and the change is made: the address moves and the counts go, as ChangeSiteAddress does.
	tx = hold()
	if applied := flush(tx); applied != 1 {
		_ = tx.Rollback()
		t.Fatalf("beside a change in flight the flush applied %d bucket(s), want the other site's 1", applied)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sites SET domain = $2 WHERE id = $1`, site, "moved-"+siteHost(site)); err != nil {
		_ = tx.Rollback()
		t.Fatalf("move the address: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM site_ingest_drops WHERE site_id = $1`, site); err != nil {
		_ = tx.Rollback()
		t.Fatalf("delete the counts: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A count made under the old address and flushed now is not stored.
	if applied, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{ofSite}); err != nil || applied != 0 {
		t.Errorf("a count of the old address after the change: applied %d, err %v; want 0 and no error", applied, err)
	}
	if got := drops(site); got != 0 {
		t.Errorf("the site at its new address holds %d drops of the old one's counts", got)
	}
}
