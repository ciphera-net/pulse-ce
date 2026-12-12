package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// * Changing a site's address until its first visit, against Postgres. Every handler test hands the handler a
// * stand-in, so the transaction itself is proven only here: what counts as attached and as a counted visit, that the
// * change decides for itself (a site with a first visit or a counted one, one that waits to be deleted and the demo
// * are not changed), that a row being written when the change starts is waited for, which of the two unique rules
// * a change met, and what goes with the address (the picture, the performance checks, the default uptime monitor).
// *
// * FAULTS THESE CASES ARE WRITTEN TO CATCH. 🔴 Not run as deliberate faults yet: every test here needs Postgres,
// * which CI has and the machine this was written on does not. The routes', the caches' and the guards' own faults
// * ARE run (an internal note).
// *  - drop `first_event_at IS NULL` from siteAddressRowFreeSQL: "a first visit locks" reads changed; drop
// *    `deleted_at IS NULL`: the binned site is changed; drop `is_demo = false`: the demo is changed.
// *  - drop one entry of siteAddressAttachments: that kind no longer locks, and TestSiteAddressAttachments loses it;
// *    read every import as attached (no `status <> 'cancelled'`): "a removed import" lists `import` and locks.
// *  - drop siteHasCountedVisitsSQL from the statement: "a counted visit locks" reads changed.
// *  - lock nothing (drop FOR UPDATE), or run under REPEATABLE READ: "a row being written is waited for" reads
// *    changed, because the statement then judges by a picture taken before the other row was committed.
// *  - treat the slug's rule as the address's: "the slug is another site's" reads ErrSiteAddressTaken; keep the old
// *    slug on a clash (the first build's rule): the same case fails on the slug, and its last step, a new site at
// *    the address the site left, is refused by the slug's rule.
// *  - write no slug at all: "the slug follows" fails; keep `is_verified`: the verified mark's line fails.
// *  - leave the name alone: "a site named after its address" keeps the old address as its name; rename every site:
// *    "a name a person chose" is lost, and the first case's name moves.
// *  - point the old monitor at the new address instead of replacing it (an UPDATE of url): the monitor keeps its
// *    id, its checks and its last status, and "the default uptime monitor" fails on each; replace every monitor of
// *    the site: the one with an address of its own is gone; commit before the three steps: they run on a finished
// *    transaction and every changing case fails.
// *  - make the change whatever address the site has under the lock (drop the `oldHost == host` test): "the site
// *    has the address already" reads changed and loses its picture; answer the address the caller read instead of
// *    the one read under the lock: "two changes one after the other" is still right here (one caller), which is
// *    why the handler's own test holds that half (TestSiteAddress_TheStatementDecides, "moved").
// *  - read the monitor and the site in two statements again: nothing here fails, the two readings only differ
// *    when a change commits between them; "the default uptime monitor" holds what one statement must answer.
// *  - leave the schedule of the next performance check as it was (drop the UPDATE of performance_config): "what
// *    described the old address" reads a next check that is still a month away.

// saSeed inserts a site with everything a change of address reads on the row, and returns its id.
func saSeed(t *testing.T, c *Client, orgID, userID, domain, slug string, opts string) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.getDB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug, timezone, detected_framework, is_verified,
		                   first_event_at, deleted_at)
		VALUES ($1, $2, $3, $4, 'A name that stays', $5, 'Europe/Brussels', 'wordpress', true,
		        CASE WHEN $6 = 'visited' THEN NOW() END, CASE WHEN $6 = 'binned' THEN NOW() END)`,
		id, userID, orgID, domain, slug, opts)
	if err != nil {
		t.Fatalf("seed site %s: %v", domain, err)
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, id) })
	return id
}

type saRow struct {
	domain, slug, name, timezone, key string
	framework                         *string
	verified                          bool
}

func saRead(t *testing.T, c *Client, id string) saRow {
	t.Helper()
	var r saRow
	err := c.getDB().QueryRow(`
		SELECT domain, slug, name, timezone, site_key, detected_framework, is_verified
		  FROM sites WHERE id = $1`, id).
		Scan(&r.domain, &r.slug, &r.name, &r.timezone, &r.key, &r.framework, &r.verified)
	if err != nil {
		t.Fatalf("read site %s: %v", id, err)
	}
	return r
}

func TestSiteAddressAttachments(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	ctx := context.Background()
	tag := uuid.New().String()[:10]
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.getDB().Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", strings.Fields(query)[2], err)
		}
	}
	bare := seedSiteAt(t, c, org, "bare-"+tag+".example.com", false)
	full := seedSiteAt(t, c, org, "full-"+tag+".example.com", false)
	removed := seedSiteAt(t, c, org, "removed-"+tag+".example.com", false)
	one := seedSiteAt(t, c, org, "one-"+tag+".example.com", false)

	exec(`INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens)
	      VALUES ($1, $2, 'a@example.com', 'sc-domain:example.com', '\x00')`, full, org)
	exec(`INSERT INTO bing_connections (site_id, org_id, site_url, encrypted_api_key, status)
	      VALUES ($1, $2, 'https://a.example/', '\x00', 'active')`, full, org)
	exec(`INSERT INTO bunny_connections (site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status)
	      VALUES ($1, $2, 1, 'zone', '\x00', 'active')`, full, org)
	exec(`INSERT INTO data_imports (site_id, source, kind, status, finished_at)
	      VALUES ($1, 'history', 'oauth', 'failed', now())`, full)
	// An import the person removed: cancelled, its rows purged.
	exec(`INSERT INTO data_imports (site_id, source, kind, status, finished_at, rows_purged_at)
	      VALUES ($1, 'history', 'oauth', 'cancelled', now(), now())`, removed)
	exec(`INSERT INTO bunny_connections (site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status)
	      VALUES ($1, $2, 2, 'zone2', '\x00', 'error')`, one, org)

	for _, tc := range []struct {
		name, siteID, want string
	}{
		{"nothing attached", bare, ""},
		{"everything attached, in the order the answer lists it", full, "search_console,bing,cdn,import"},
		{"a removed import is not attached", removed, ""},
		{"one connection, in an error state: still attached", one, "cdn"},
		{"a site that does not exist", uuid.New().String(), ""},
	} {
		got, err := c.SiteAddressAttachments(ctx, tc.siteID)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s: attached %v, want %q", tc.name, got, tc.want)
		}
	}
}

func TestChangeSiteAddress(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	other := seedOrg(t, c)
	ctx := context.Background()
	tag := uuid.New().String()[:10]
	at := func(name string) string { return name + "-" + tag + ".example.com" }
	slugOf := func(host string) string { return strings.ReplaceAll(host, ".", "-") }
	person := uuid.New().String()

	t.Run("a live site without a first visit: the address, the slug and the platform move, the rest stays", func(t *testing.T) {
		id := saSeed(t, c, org, person, at("old"), slugOf(at("old")), "")
		before := saRead(t, c, id)
		from, changed, err := c.ChangeSiteAddress(ctx, id, at("new"))
		if err != nil || !changed {
			t.Fatalf("changed %v, err %v; want a change", changed, err)
		}
		if from != at("old") {
			t.Errorf("the change says it replaced %q, want %q", from, at("old"))
		}
		after := saRead(t, c, id)
		if after.domain != at("new") || after.slug != slugOf(at("new")) {
			t.Errorf("address %q slug %q; want %q and %q (the slug follows)", after.domain, after.slug, at("new"), slugOf(at("new")))
		}
		if after.framework != nil {
			t.Errorf("the detected platform is still %q: it described the old address", *after.framework)
		}
		if !before.verified || after.verified {
			t.Errorf("the verified mark: %v before, %v after; want true and then false (it spoke of the old address)", before.verified, after.verified)
		}
		if after.key != before.key || after.name != before.name || after.timezone != before.timezone {
			t.Errorf("key, name or timezone moved: before %+v after %+v", before, after)
		}
		if before.key == "" {
			t.Error("the seeded site has no key: the comparison above proves nothing")
		}
	})

	t.Run("a site named after its address is named after its new one; any other name stays", func(t *testing.T) {
		for _, tc := range []struct {
			label, name, want string
		}{
			{"the name is the address", at("named"), at("named2")},
			{"the name is the address, typed with a capital", strings.ToUpper(at("named")[:1]) + at("named")[1:], at("named2")},
			{"the name is the address with www. in front: a name of its own", "www." + at("named"), "www." + at("named")},
			{"a name a person chose", "Our shop", "Our shop"},
			{"a name that holds the address among other words", "Shop at " + at("named"), "Shop at " + at("named")},
		} {
			id := saSeed(t, c, org, person, at("named"), slugOf(at("named")), "")
			if _, err := c.getDB().Exec(`UPDATE sites SET name = $2 WHERE id = $1`, id, tc.name); err != nil {
				t.Fatal(err)
			}
			if _, changed, err := c.ChangeSiteAddress(ctx, id, at("named2")); err != nil || !changed {
				t.Fatalf("%s: changed %v, err %v; want a change", tc.label, changed, err)
			}
			if got := saRead(t, c, id).name; got != tc.want {
				t.Errorf("%s: the site is named %q after the change, want %q", tc.label, got, tc.want)
			}
			// The next row seeds the same two addresses again.
			if _, err := c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
		// An address longer than a name may be: the address changes, and the name is left as it was.
		long := strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "-" + tag + ".example.com"
		if len(long) <= MaxSiteNameLen {
			t.Fatalf("the long address has %d characters: the case proves nothing", len(long))
		}
		id := saSeed(t, c, org, person, at("shortname"), slugOf(at("shortname")), "")
		if _, err := c.getDB().Exec(`UPDATE sites SET name = domain WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if _, changed, err := c.ChangeSiteAddress(ctx, id, long); err != nil || !changed {
			t.Fatalf("to a long address: changed %v, err %v; want a change", changed, err)
		}
		if after := saRead(t, c, id); after.domain != long || after.name != at("shortname") {
			t.Errorf("after a change to an address longer than a name may be: address %q, name %q; want the new address and the name it had", after.domain, after.name)
		}
	})

	t.Run("a first visit locks: no row changes", func(t *testing.T) {
		id := saSeed(t, c, org, person, at("visited"), slugOf(at("visited")), "visited")
		before := saRead(t, c, id)
		_, changed, err := c.ChangeSiteAddress(ctx, id, at("visited2"))
		if err != nil || changed {
			t.Fatalf("changed %v, err %v; want no change and no error", changed, err)
		}
		if after := saRead(t, c, id); after.domain != before.domain || after.slug != before.slug || after.framework == nil || !after.verified {
			t.Errorf("the row moved: before %+v after %+v", before, after)
		}
	})

	t.Run("something attached locks too, each kind by itself, and a removed import does not", func(t *testing.T) {
		attach := map[string]string{
			AttachedSearchConsole: `INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens)
			                        VALUES ($1, $2, 'a@example.com', 'sc-domain:example.com', '\x00')`,
			AttachedBing: `INSERT INTO bing_connections (site_id, org_id, site_url, encrypted_api_key, status)
			               VALUES ($1, $2, 'https://a.example/', '\x00', 'active')`,
			AttachedCDN: `INSERT INTO bunny_connections (site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status)
			              VALUES ($1, $2, 7, 'zone', '\x00', 'active')`,
			AttachedImport: `INSERT INTO data_imports (site_id, source, kind, status, finished_at)
			                 SELECT $1, 'history', 'oauth', 'failed', now() WHERE $2::text <> ''`,
		}
		for kind, insert := range attach {
			id := saSeed(t, c, org, person, at("with-"+kind), slugOf(at("with-"+kind)), "")
			if _, err := c.getDB().Exec(insert, id, org); err != nil {
				t.Fatalf("attach %s: %v", kind, err)
			}
			_, changed, err := c.ChangeSiteAddress(ctx, id, at("moved-"+kind))
			if err != nil || changed {
				t.Errorf("with %s attached: changed %v, err %v; want no change and no error", kind, changed, err)
			}
			if after := saRead(t, c, id); after.domain != at("with-"+kind) {
				t.Errorf("with %s attached the address is %q", kind, after.domain)
			}
		}
		id := saSeed(t, c, org, person, at("removedimport"), slugOf(at("removedimport")), "")
		if _, err := c.getDB().Exec(`INSERT INTO data_imports (site_id, source, kind, status, finished_at, rows_purged_at)
			VALUES ($1, 'history', 'oauth', 'cancelled', now(), now())`, id); err != nil {
			t.Fatalf("seed a removed import: %v", err)
		}
		if _, changed, err := c.ChangeSiteAddress(ctx, id, at("afterimport")); err != nil || !changed {
			t.Errorf("with a removed import only: changed %v, err %v; want a change", changed, err)
		}
	})

	t.Run("a site that waits to be deleted is not changed", func(t *testing.T) {
		id := saSeed(t, c, org, person, at("binned"), slugOf(at("binned")), "binned")
		_, changed, err := c.ChangeSiteAddress(ctx, id, at("binned2"))
		if err != nil || changed {
			t.Fatalf("changed %v, err %v; want no change and no error", changed, err)
		}
		if after := saRead(t, c, id); after.domain != at("binned") {
			t.Errorf("the address is %q", after.domain)
		}
	})

	t.Run("the demo is not changed", func(t *testing.T) {
		// seedDemoSite makes the one demo site this database may hold (no first visit, nothing attached: only
		// is_demo stands between it and a change), and removes it when this case ends.
		demo := seedDemoSite(t, c, org)
		before := saRead(t, c, demo.ID)
		from, changed, err := c.ChangeSiteAddress(ctx, demo.ID, at("demo2"))
		if err != nil || changed || from != "" {
			t.Fatalf("changed %v from %q, err %v; want no change and no error", changed, from, err)
		}
		if after := saRead(t, c, demo.ID); after.domain != before.domain || after.slug != before.slug {
			t.Errorf("the demo's row moved: before %+v after %+v", before, after)
		}
	})

	t.Run("the site has the address already: no change, and nothing is cleared a second time", func(t *testing.T) {
		id := saSeed(t, c, org, person, at("already"), slugOf(at("already")), "")
		if err := c.UpsertSiteCaptureOK(ctx, id, "desktop", "picture", 10, 10, "sweep"); err != nil {
			t.Fatalf("seed a picture: %v", err)
		}
		from, changed, err := c.ChangeSiteAddress(ctx, id, at("already"))
		if err != nil || changed || from != "" {
			t.Fatalf("changed %v from %q, err %v; want no change and no error", changed, from, err)
		}
		var pictures int
		if err := c.getDB().QueryRow(`SELECT count(*) FROM site_captures WHERE site_id = $1`, id).Scan(&pictures); err != nil {
			t.Fatal(err)
		}
		if after := saRead(t, c, id); pictures != 1 || after.framework == nil || !after.verified {
			t.Errorf("a change to the address the site has cleared something: %d picture(s), platform %v, verified %v", pictures, after.framework, after.verified)
		}
	})

	t.Run("two changes one after the other: each says what it replaced", func(t *testing.T) {
		id := saSeed(t, c, org, person, at("first"), slugOf(at("first")), "")
		for _, step := range [][2]string{{at("first"), at("second")}, {at("second"), at("third")}} {
			from, changed, err := c.ChangeSiteAddress(ctx, id, step[1])
			if err != nil || !changed || from != step[0] {
				t.Fatalf("to %s: changed %v from %q, err %v; want a change from %s", step[1], changed, from, err, step[0])
			}
		}
		if after := saRead(t, c, id); after.domain != at("third") {
			t.Errorf("the address is %q, want %q", after.domain, at("third"))
		}
	})

	t.Run("an address another site has: ErrSiteAddressTaken, and nothing moves", func(t *testing.T) {
		id := saSeed(t, c, org, person, at("mine"), slugOf(at("mine")), "")
		seedSiteAt(t, c, other, at("theirs"), false)
		before := saRead(t, c, id)
		_, changed, err := c.ChangeSiteAddress(ctx, id, at("theirs"))
		if !errors.Is(err, ErrSiteAddressTaken) || changed {
			t.Fatalf("changed %v, err %v; want ErrSiteAddressTaken", changed, err)
		}
		if after := saRead(t, c, id); after.domain != before.domain || after.slug != before.slug || after.framework == nil {
			t.Errorf("the row moved: before %+v after %+v", before, after)
		}
		// A site that waits to be deleted still holds its address.
		seedSiteAt(t, c, other, at("theirbin"), true)
		if _, _, err := c.ChangeSiteAddress(ctx, id, at("theirbin")); !errors.Is(err, ErrSiteAddressTaken) {
			t.Errorf("an address held by a site that waits to be deleted: err %v; want ErrSiteAddressTaken", err)
		}
	})

	t.Run("the slug is another site's of the same person: the address changes, with a slug of the site's own", func(t *testing.T) {
		// a.b-<tag>.example.com and a-b-<tag>.example.com make one slug.
		dotted, hyphened := "a.b-"+tag+".example.com", "a-b-"+tag+".example.com"
		if slugOf(dotted) != slugOf(hyphened) {
			t.Fatal("the two addresses do not make one slug: the case proves nothing")
		}
		saSeed(t, c, org, person, hyphened, slugOf(hyphened), "")
		id := saSeed(t, c, org, person, at("moving"), slugOf(at("moving")), "")
		_, changed, err := c.ChangeSiteAddress(ctx, id, dotted)
		if err != nil || !changed {
			t.Fatalf("changed %v, err %v; want a change (a taken slug is no taken address)", changed, err)
		}
		after := saRead(t, c, id)
		if after.domain != dotted || after.framework != nil {
			t.Errorf("address %q platform %v; want the new address and no platform", after.domain, after.framework)
		}
		if want := slugOf(dotted) + "_" + id; after.slug != want {
			t.Errorf("slug %q; want %q (the plain slug with the site's own id, never the slug it had)", after.slug, want)
		}
		// The address the site left is free again, slug and all: the same person can add a site there. With the old
		// slug kept, this insert met the slug's rule with an address that was free.
		saSeed(t, c, org, person, at("moving"), slugOf(at("moving")), "")
		// And a second site of the person that moves onto the same slug gets a slug of ITS own.
		second := saSeed(t, c, org, person, at("moving2"), slugOf(at("moving2")), "")
		dotted2 := "a.b-" + tag + "-example.com"
		if slugOf(dotted2) != slugOf(hyphened) {
			t.Fatal("the third address does not make the same slug: the case proves nothing")
		}
		if _, changed, err := c.ChangeSiteAddress(ctx, second, dotted2); err != nil || !changed {
			t.Fatalf("a second site onto the same slug: changed %v, err %v; want a change", changed, err)
		}
		if got, want := saRead(t, c, second).slug, slugOf(dotted2)+"_"+second; got != want {
			t.Errorf("the second site's slug %q; want %q", got, want)
		}
	})

	t.Run("a counted visit locks, whatever the row says", func(t *testing.T) {
		id := saSeed(t, c, org, person, at("counted"), slugOf(at("counted")), "")
		quiet := saSeed(t, c, org, person, at("quiet"), slugOf(at("quiet")), "")
		if _, err := c.getDB().Exec(`INSERT INTO ingest_accepted_daily (site_id, day, accepted) VALUES ($1, CURRENT_DATE, 1)`, id); err != nil {
			t.Fatalf("seed a counted visit: %v", err)
		}
		t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM ingest_accepted_daily WHERE site_id = $1`, id) })
		for siteID, want := range map[string]bool{id: true, quiet: false, uuid.New().String(): false} {
			if got, err := c.SiteHasCountedVisits(ctx, siteID); err != nil || got != want {
				t.Errorf("SiteHasCountedVisits(%s) = %v, %v; want %v", siteID, got, err, want)
			}
		}
		_, changed, err := c.ChangeSiteAddress(ctx, id, at("counted2"))
		if err != nil || changed {
			t.Fatalf("changed %v, err %v; want no change and no error", changed, err)
		}
		if after := saRead(t, c, id); after.domain != at("counted") {
			t.Errorf("the address is %q", after.domain)
		}
		if _, changed, err := c.ChangeSiteAddress(ctx, quiet, at("quiet2")); err != nil || !changed {
			t.Errorf("a site without one: changed %v, err %v; want a change", changed, err)
		}
	})

	t.Run("a row being written when the change starts is waited for, and decides", func(t *testing.T) {
		connect := `INSERT INTO bunny_connections (site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status)
		            VALUES ($1, $2, 9, 'zone', '\x00', 'active')`
		for _, tc := range []struct {
			label, name string
			commit      bool
			wantChanged bool
		}{
			{"the connection is committed: it wins", "committed", true, false},
			{"the connection is taken back: the change is made", "takenback", false, true},
		} {
			from, to := at("racing-"+tc.name), at("raced-"+tc.name)
			id := saSeed(t, c, org, person, from, slugOf(from), "")
			// Another session writes a connection and has not committed: it holds a key-share lock on the site's row.
			tx, err := c.getDB().Begin()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(connect, id, org); err != nil {
				_ = tx.Rollback()
				t.Fatalf("%s: write the connection: %v", tc.label, err)
			}
			type result struct {
				changed bool
				err     error
			}
			done := make(chan result, 1)
			go func() {
				_, changed, err := c.ChangeSiteAddress(ctx, id, to)
				done <- result{changed, err}
			}()
			select {
			case r := <-done:
				_ = tx.Rollback()
				t.Fatalf("%s: the change did not wait for the row that was being written (changed %v, err %v)", tc.label, r.changed, r.err)
			case <-time.After(400 * time.Millisecond):
			}
			if tc.commit {
				err = tx.Commit()
			} else {
				err = tx.Rollback()
			}
			if err != nil {
				t.Fatalf("%s: end the other session: %v", tc.label, err)
			}
			r := <-done
			if r.err != nil || r.changed != tc.wantChanged {
				t.Errorf("%s: changed %v, err %v; want changed %v and no error", tc.label, r.changed, r.err, tc.wantChanged)
			}
			wantAddress := from
			if tc.wantChanged {
				wantAddress = to
			}
			if after := saRead(t, c, id); after.domain != wantAddress {
				t.Errorf("%s: the address is %q, want %q", tc.label, after.domain, wantAddress)
			}
		}
	})

	t.Run("what described the old address goes with it, and another site keeps its own", func(t *testing.T) {
		moved := saSeed(t, c, org, person, at("pictured"), slugOf(at("pictured")), "")
		kept := saSeed(t, c, org, person, at("keptpicture"), slugOf(at("keptpicture")), "")
		refused := saSeed(t, c, org, person, at("refusedpicture"), slugOf(at("refusedpicture")), "visited")
		for _, id := range []string{moved, kept, refused} {
			if err := c.UpsertSiteCaptureOK(ctx, id, "desktop", "picture", 10, 10, "sweep"); err != nil {
				t.Fatalf("seed a picture: %v", err)
			}
			if _, err := c.getDB().Exec(`
				INSERT INTO performance_checks (id, site_id, strategy, source, status, error, triggered_by, checked_at)
				VALUES ($1, $2, 'mobile', 'lighthouse', 'error', 'every run failed', 'scheduled', now())`, uuid.New().String(), id); err != nil {
				t.Fatalf("seed a performance check: %v", err)
			}
			// What ingest dropped for the site: the install reminder reads their sum.
			if _, err := c.getDB().Exec(`
				INSERT INTO site_ingest_drops (site_id, bucket_hour, reason, drops)
				VALUES ($1, date_trunc('hour', now()), 'test_traffic', 3)`, id); err != nil {
				t.Fatalf("seed dropped visits: %v", err)
			}
			// The next scheduled performance check, a month away, as a check that ran a moment ago leaves it.
			if _, err := c.getDB().Exec(`
				INSERT INTO performance_config (site_id, enabled, frequency, next_check_at)
				VALUES ($1, true, 'monthly', now() + interval '30 days')`, id); err != nil {
				t.Fatalf("seed a performance schedule: %v", err)
			}
		}
		// due reports whether the site's next scheduled performance check is due.
		due := func(id string) bool {
			t.Helper()
			var isDue bool
			if err := c.getDB().QueryRow(`SELECT next_check_at <= now() FROM performance_config WHERE site_id = $1`, id).Scan(&isDue); err != nil {
				t.Fatalf("read the performance schedule: %v", err)
			}
			return isDue
		}
		if due(moved) {
			t.Fatal("the seeded schedule is due already: the check below proves nothing")
		}
		count := func(table, id string) int {
			t.Helper()
			var n int
			if err := c.getDB().QueryRow(`SELECT count(*) FROM `+table+` WHERE site_id = $1`, id).Scan(&n); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			return n
		}
		if count("site_captures", moved) != 1 || count("performance_checks", moved) != 1 || count("site_ingest_drops", moved) != 1 {
			t.Fatal("the seed did not land: the checks below prove nothing")
		}
		if _, changed, err := c.ChangeSiteAddress(ctx, moved, at("pictured2")); err != nil || !changed {
			t.Fatalf("changed %v, err %v; want a change", changed, err)
		}
		if _, changed, err := c.ChangeSiteAddress(ctx, refused, at("refusedpicture2")); err != nil || changed {
			t.Fatalf("the visited site: changed %v, err %v; want no change", changed, err)
		}
		if p, k, d := count("site_captures", moved), count("performance_checks", moved), count("site_ingest_drops", moved); p != 0 || k != 0 || d != 0 {
			t.Errorf("after the change: %d picture(s), %d performance check(s) and %d dropped-visit count(s) of the old address", p, k, d)
		}
		// The checks of the old address are gone, so the next one must not wait for the old schedule.
		if !due(moved) {
			t.Error("after the change the next performance check is still a month away: the new address would stay unmeasured until then")
		}
		for label, id := range map[string]string{"another site": kept, "a site whose change was refused": refused} {
			if p, k, d := count("site_captures", id), count("performance_checks", id), count("site_ingest_drops", id); p != 1 || k != 1 || d != 1 {
				t.Errorf("%s lost its picture, its performance check or its dropped-visit count: %d, %d and %d", label, p, k, d)
			}
			if due(id) {
				t.Errorf("%s: its next performance check was made due", label)
			}
		}
	})

	t.Run("the default uptime monitor is replaced by one for the new address; an address of its own stays", func(t *testing.T) {
		oldHost, newHost := at("watched"), at("watched2")
		id := saSeed(t, c, org, person, oldHost, slugOf(oldHost), "")
		neighbour := saSeed(t, c, org, person, at("neighbour"), slugOf(at("neighbour")), "")
		monitor := func(siteID, name, url string, interval int, enabled bool) string {
			t.Helper()
			var mid string
			err := c.getDB().QueryRow(`
				INSERT INTO uptime_monitors (site_id, name, url, check_interval_seconds, expected_status_code, timeout_seconds,
				                             enabled, last_checked_at, last_status, last_response_time_ms, tls_expires_at, tls_issuer)
				VALUES ($1, $2, $3, $4, 204, 12, $5, now(), 'down', 321, now() + interval '5 days', 'An issuer')
				RETURNING id`, siteID, name, url, interval, enabled).Scan(&mid)
			if err != nil {
				t.Fatalf("seed a monitor: %v", err)
			}
			for _, q := range []string{
				`INSERT INTO uptime_checks (monitor_id, status, effective_status) VALUES ($1, 'down', 'down')`,
				`INSERT INTO uptime_daily_stats (monitor_id, date, total_checks, failed_checks) VALUES ($1, CURRENT_DATE, 1, 1)`,
				`INSERT INTO uptime_incidents (monitor_id, started_at, status) VALUES ($1, now(), 'down')`,
			} {
				if _, err := c.getDB().Exec(q, mid); err != nil {
					t.Fatalf("seed the monitor's history (%s): %v", strings.Fields(q)[2], err)
				}
			}
			return mid
		}
		history := func(mid string) (n int) {
			t.Helper()
			err := c.getDB().QueryRow(`
				SELECT (SELECT count(*) FROM uptime_checks      WHERE monitor_id = $1)
				     + (SELECT count(*) FROM uptime_daily_stats WHERE monitor_id = $1)
				     + (SELECT count(*) FROM uptime_incidents   WHERE monitor_id = $1)`, mid).Scan(&n)
			if err != nil {
				t.Fatalf("count a monitor's history: %v", err)
			}
			return n
		}
		// The default monitor as the toggle makes it, with a person's own interval and switched off; a second
		// default that a person renamed; a monitor with an address of its own; and another site's default.
		def := monitor(id, oldHost, DefaultUptimeURL(oldHost), 600, false)
		renamed := monitor(id, "Home page", DefaultUptimeURL(oldHost), 300, true)
		own := monitor(id, "Status page", "https://status."+oldHost+"/health", 300, true)
		theirs := monitor(neighbour, at("neighbour"), DefaultUptimeURL(at("neighbour")), 300, true)
		if history(def) != 3 || history(own) != 3 {
			t.Fatal("the monitors' history did not land: the checks below prove nothing")
		}
		// notice is what the checker reads, in one statement, before it tells the team about a monitor: the address
		// an email would name and the URL the monitor checks, and "gone" when the monitor no longer exists (no email
		// of any kind is then sent).
		notice := func(mid string) string {
			t.Helper()
			site, err := c.UptimeNoticeSiteOf(ctx, mid)
			if err != nil {
				t.Fatalf("UptimeNoticeSiteOf: %v", err)
			}
			if site == nil {
				return "gone"
			}
			if site.OrganizationID != org {
				t.Errorf("the email about monitor %s would go to team %q, want %q", mid, site.OrganizationID, org)
			}
			return site.Domain + " " + site.MonitorURL
		}
		if got, want := notice(def), oldHost+" "+DefaultUptimeURL(oldHost); got != want {
			t.Fatalf("before the change the checker reads %q for the default monitor, want %q", got, want)
		}

		if _, changed, err := c.ChangeSiteAddress(ctx, id, newHost); err != nil || !changed {
			t.Fatalf("changed %v, err %v; want a change", changed, err)
		}

		type row struct {
			id, name, url, status string
			interval, expected    int
			timeout               int
			enabled               bool
			checked, tls          *time.Time
			issuer                *string
			responseMs            *int
		}
		var rows []row
		res, err := c.getDB().Query(`
			SELECT id, name, url, last_status, check_interval_seconds, expected_status_code, timeout_seconds, enabled,
			       last_checked_at, tls_expires_at, tls_issuer, last_response_time_ms
			  FROM uptime_monitors WHERE site_id = $1 ORDER BY name`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		for res.Next() {
			var r row
			if err := res.Scan(&r.id, &r.name, &r.url, &r.status, &r.interval, &r.expected, &r.timeout, &r.enabled,
				&r.checked, &r.tls, &r.issuer, &r.responseMs); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, r)
		}
		if err := res.Err(); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 3 {
			t.Fatalf("the site has %d monitor(s) after the change, want 3: %+v", len(rows), rows)
		}
		byName := map[string]row{}
		for _, r := range rows {
			byName[r.name] = r
		}
		for _, tc := range []struct {
			label, name, oldID string
			interval           int
			enabled            bool
		}{
			{"the default monitor", newHost, def, 600, false},
			{"the default monitor a person renamed", "Home page", renamed, 300, true},
		} {
			r, ok := byName[tc.name]
			if !ok {
				t.Errorf("%s: no monitor named %q after the change: %+v", tc.label, tc.name, rows)
				continue
			}
			if r.url != DefaultUptimeURL(newHost) {
				t.Errorf("%s checks %q, want %q", tc.label, r.url, DefaultUptimeURL(newHost))
			}
			if r.id == tc.oldID {
				t.Errorf("%s kept its row: a check of the old address still running could write to it", tc.label)
			}
			if r.interval != tc.interval || r.expected != 204 || r.timeout != 12 || r.enabled != tc.enabled {
				t.Errorf("%s lost a setting: interval %d, expected status %d, timeout %d, enabled %v; want %d, 204, 12, %v",
					tc.label, r.interval, r.expected, r.timeout, r.enabled, tc.interval, tc.enabled)
			}
			if r.status != "unknown" || r.checked != nil || r.tls != nil || r.issuer != nil || r.responseMs != nil {
				t.Errorf("%s carries what was seen at the old address: status %q, checked %v, certificate %v %v, response %v",
					tc.label, r.status, r.checked, r.tls, r.issuer, r.responseMs)
			}
			if n := history(r.id); n != 0 {
				t.Errorf("%s has %d row(s) of history at the new address", tc.label, n)
			}
			if n := history(tc.oldID); n != 0 {
				t.Errorf("%s: %d row(s) of the old address's history are left", tc.label, n)
			}
			// What a check of the old address that was still running reads before it sends any email: no monitor,
			// so no email names the site's new address for a result about the old one.
			if got := notice(tc.oldID); got != "gone" {
				t.Errorf("%s: a check of the old address that ends now reads %q and would send an email; want no monitor", tc.label, got)
			}
			if got, want := notice(r.id), newHost+" "+DefaultUptimeURL(newHost); got != want {
				t.Errorf("%s: the checker reads %q for the new monitor, want %q", tc.label, got, want)
			}
		}
		if r, ok := byName["Status page"]; !ok || r.id != own || r.url != "https://status."+oldHost+"/health" || r.status != "down" || history(own) != 3 {
			t.Errorf("the monitor with an address of its own was touched: %+v, history %d", r, history(own))
		}
		// It is the site's monitor still: its emails name the site's address as it is now, and say what it checks.
		if got, want := notice(own), newHost+" https://status."+oldHost+"/health"; got != want {
			t.Errorf("the checker reads %q for the monitor with an address of its own, want %q", got, want)
		}
		var theirURL string
		if err := c.getDB().QueryRow(`SELECT url FROM uptime_monitors WHERE id = $1`, theirs).Scan(&theirURL); err != nil || theirURL != DefaultUptimeURL(at("neighbour")) || history(theirs) != 3 {
			t.Errorf("another site's monitor: url %q, err %v, history %d; want it untouched", theirURL, err, history(theirs))
		}
	})

	t.Run("a site that does not exist", func(t *testing.T) {
		_, changed, err := c.ChangeSiteAddress(ctx, uuid.New().String(), at("nobody"))
		if err != nil || changed {
			t.Errorf("changed %v, err %v; want no change and no error", changed, err)
		}
	})
}

// * A result that describes a site's address is stored only while the site still has that address: the picture and
// * its failures, a performance check, the detected platform and the verified mark. Every one of them is made by
// * work that reads the address, runs for seconds or minutes, and then writes under the site's id.
// *
// * FAULTS THESE CASES ARE WRITTEN TO CATCH (not run yet, as above): drop `AND domain = $2` from whileSiteHasAddress
// * and every refusal below is a write; drop it from UpdateDetectedSiteFramework or VerifySiteAt and that case
// * writes; take no lock in whileSiteHasAddress (drop FOR KEY SHARE) and the last case's change does not wait;
// * write the schedule of the next performance check under the site's id alone and a check of the address a site
// * left moves it on by a month, in the first case and after the change.
func TestWritesHoldASitesAddress(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	ctx := context.Background()
	tag := uuid.New().String()[:10]
	at := func(name string) string { return name + "-" + tag + ".example.com" }
	slugOf := func(host string) string { return strings.ReplaceAll(host, ".", "-") }
	person := uuid.New().String()
	count := func(table, id string) int {
		t.Helper()
		var n int
		if err := c.getDB().QueryRow(`SELECT count(*) FROM `+table+` WHERE site_id = $1`, id).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	// plain is a site without a detected platform or a verified mark, at host.
	plain := func(host string) string {
		t.Helper()
		id := saSeed(t, c, org, person, host, slugOf(host), "")
		if _, err := c.getDB().Exec(`UPDATE sites SET detected_framework = NULL, is_verified = false WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	refused := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, ErrSiteAddressChanged) {
			t.Errorf("%s: err %v; want ErrSiteAddressChanged", label, err)
		}
	}
	// schedule gives the site a performance schedule whose next check is at next; nextCheck reads it back.
	schedule := func(id string, next time.Time) {
		t.Helper()
		if _, err := c.getDB().Exec(`
			INSERT INTO performance_config (site_id, enabled, frequency, next_check_at) VALUES ($1, true, 'monthly', $2)`, id, next); err != nil {
			t.Fatalf("seed a performance schedule: %v", err)
		}
	}
	nextCheck := func(id string) time.Time {
		t.Helper()
		var next time.Time
		if err := c.getDB().QueryRow(`SELECT next_check_at FROM performance_config WHERE site_id = $1`, id).Scan(&next); err != nil {
			t.Fatalf("read the performance schedule: %v", err)
		}
		return next
	}

	t.Run("each writer, for the address the site has and for another", func(t *testing.T) {
		host, other := at("held"), at("elsewhere")
		id := plain(host)

		if err := c.StoreSiteCaptureOf(ctx, id, host, "desktop", "the picture", 10, 10, CaptureSourceSweep); err != nil {
			t.Fatalf("a picture of the site's own address: %v", err)
		}
		refused("a picture of another address", c.StoreSiteCaptureOf(ctx, id, other, "desktop", "another picture", 20, 20, CaptureSourceSweep))
		refused("a failed render of another address", c.RecordSiteCaptureFailureOf(ctx, id, other, "desktop", "boom", CaptureSourceSweep))
		var shot string
		var lastError *string
		if err := c.getDB().QueryRow(`SELECT screenshot, last_error FROM site_captures WHERE site_id = $1 AND strategy = 'desktop'`, id).Scan(&shot, &lastError); err != nil {
			t.Fatal(err)
		}
		if shot != "the picture" || lastError != nil {
			t.Errorf("the picture row was touched by a write for another address: screenshot %q, last error %v", shot, lastError)
		}
		if err := c.RecordSiteCaptureFailureOf(ctx, id, host, "desktop", "boom", CaptureSourceSweep); err != nil {
			t.Fatalf("a failed render of the site's own address: %v", err)
		}
		if err := c.getDB().QueryRow(`SELECT last_error FROM site_captures WHERE site_id = $1 AND strategy = 'desktop'`, id).Scan(&lastError); err != nil || lastError == nil || *lastError != "boom" {
			t.Errorf("a failed render of the site's own address was not recorded: %v, %v", lastError, err)
		}
		refused("a picture of a site that does not exist", c.StoreSiteCaptureOf(ctx, uuid.New().String(), host, "desktop", "x", 1, 1, CaptureSourceSweep))

		now := time.Now().UTC()
		first := errCheck(id, "mobile", now, "every run failed")
		if err := c.InsertPerformanceCheckOf(ctx, host, first); err != nil || first.ID == "" {
			t.Fatalf("a check of the site's own address: %v (id %q)", err, first.ID)
		}
		refused("a check of another address", c.InsertPerformanceCheckOf(ctx, other, errCheck(id, "desktop", now, "every run failed")))
		if n := count("performance_checks", id); n != 1 {
			t.Errorf("%d performance check(s) stored, want the one of the site's own address", n)
		}

		// The schedule of the next check moves on for the address that was measured, and for no other.
		was, next := now.Truncate(time.Second), now.Add(30*24*time.Hour).Truncate(time.Second)
		schedule(id, was)
		refused("the schedule after a check of another address", c.UpdatePerformanceNextCheckOf(ctx, other, id, next))
		if got := nextCheck(id); !got.Equal(was) {
			t.Errorf("a check of another address moved the schedule to %v; want it left at %v", got, was)
		}
		if err := c.UpdatePerformanceNextCheckOf(ctx, host, id, next); err != nil {
			t.Fatalf("the schedule after a check of the site's own address: %v", err)
		}
		if got := nextCheck(id); !got.Equal(next) {
			t.Errorf("after a check of the site's own address the next one is at %v, want %v", got, next)
		}
		refused("the schedule of a site that does not exist", c.UpdatePerformanceNextCheckOf(ctx, host, uuid.New().String(), next))

		if err := c.UpdateDetectedSiteFramework(ctx, id, other, "wordpress"); err != nil {
			t.Fatalf("a platform detected at another address: %v (writing nothing is no error)", err)
		}
		if marked, err := c.VerifySiteAt(ctx, id, other); err != nil || marked {
			t.Errorf("the mark for another address: marked %v, err %v; want not marked and no error", marked, err)
		}
		if r := saRead(t, c, id); r.framework != nil || r.verified {
			t.Errorf("the site's row took a result for another address: platform %v, verified %v", r.framework, r.verified)
		}
		if err := c.UpdateDetectedSiteFramework(ctx, id, host, "nextjs"); err != nil {
			t.Fatal(err)
		}
		if marked, err := c.VerifySiteAt(ctx, id, host); err != nil || !marked {
			t.Errorf("the mark for the site's own address: marked %v, err %v; want marked", marked, err)
		}
		if r := saRead(t, c, id); r.framework == nil || *r.framework != "nextjs" || !r.verified {
			t.Errorf("the site's row did not take a result for its own address: platform %v, verified %v", r.framework, r.verified)
		}
	})

	t.Run("a look at the old address that ends after the change stores nothing", func(t *testing.T) {
		oldHost, newHost := at("looked"), at("looked2")
		id := plain(oldHost)
		if err := c.StoreSiteCaptureOf(ctx, id, oldHost, "desktop", "the old picture", 10, 10, CaptureSourceSweep); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		// A scheduled check of the old address stored its rows and is about to move the schedule on by a month.
		schedule(id, now.Add(-time.Minute).Truncate(time.Second))
		if _, changed, err := c.ChangeSiteAddress(ctx, id, newHost); err != nil || !changed {
			t.Fatalf("changed %v, err %v; want a change", changed, err)
		}
		if n := count("site_captures", id); n != 0 {
			t.Fatalf("the change left %d picture(s): the case below proves nothing", n)
		}
		// The change has made the site due; the old check's move of the schedule is refused and leaves it due.
		refused("the move of the schedule", c.UpdatePerformanceNextCheckOf(ctx, oldHost, id, now.Add(30*24*time.Hour)))
		if got := nextCheck(id); got.After(time.Now().Add(time.Minute)) {
			t.Errorf("a check of the old address moved the schedule on to %v: the new address would stay unmeasured until then", got)
		}
		refused("the picture", c.StoreSiteCaptureOf(ctx, id, oldHost, "desktop", "the old picture again", 10, 10, CaptureSourceSweep))
		refused("the failed render", c.RecordSiteCaptureFailureOf(ctx, id, oldHost, "desktop", "boom", CaptureSourceSweep))
		refused("the performance check", c.InsertPerformanceCheckOf(ctx, oldHost, errCheck(id, "mobile", now, "every run failed")))
		if err := c.UpdateDetectedSiteFramework(ctx, id, oldHost, "wordpress"); err != nil {
			t.Fatal(err)
		}
		if marked, err := c.VerifySiteAt(ctx, id, oldHost); err != nil || marked {
			t.Errorf("the mark: marked %v, err %v; want not marked", marked, err)
		}
		if p, k := count("site_captures", id), count("performance_checks", id); p != 0 || k != 0 {
			t.Errorf("results of the old address came back: %d picture(s), %d performance check(s)", p, k)
		}
		if r := saRead(t, c, id); r.framework != nil || r.verified || r.domain != newHost {
			t.Errorf("the site's row took a result of the old address: %+v", r)
		}
		// The same work for the address the site has now is stored.
		if err := c.StoreSiteCaptureOf(ctx, id, newHost, "desktop", "the new picture", 10, 10, CaptureSourceSweep); err != nil {
			t.Errorf("a picture of the new address: %v", err)
		}
		if err := c.InsertPerformanceCheckOf(ctx, newHost, errCheck(id, "mobile", now, "every run failed")); err != nil {
			t.Errorf("a check of the new address: %v", err)
		}
		month := now.Add(30 * 24 * time.Hour).Truncate(time.Second)
		if err := c.UpdatePerformanceNextCheckOf(ctx, newHost, id, month); err != nil || !nextCheck(id).Equal(month) {
			t.Errorf("the schedule after a check of the new address: err %v, next check %v; want it moved to %v", err, nextCheck(id), month)
		}
	})

	t.Run("the change waits for a write that holds the address, and takes its row along", func(t *testing.T) {
		oldHost, newHost := at("writing"), at("writing2")
		id := plain(oldHost)
		// The real guard, stopped between its lock and its write: at that point nothing but the guard's own lock
		// stands in the change's way (the write's row, whose foreign key would hold the site's row too, is not
		// written yet).
		entered, release := make(chan struct{}), make(chan struct{})
		// However this case ends, the write is let go and its transaction has an end: a guard left waiting would
		// hold the site's row, and the site's own cleanup (a delete of that row) would wait for it until the whole
		// package timed out. Registered after the site's cleanup, so it runs before it.
		var once sync.Once
		free := func() { once.Do(func() { close(release) }) }
		t.Cleanup(free)
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		t.Cleanup(cancel)
		written := make(chan error, 1)
		go func() {
			written <- c.whileSiteHasAddress(wctx, id, oldHost, func(tx *sql.Tx) error {
				close(entered)
				<-release
				_, err := tx.ExecContext(wctx, `
					INSERT INTO site_captures (site_id, strategy, status, screenshot, width, height, source)
					VALUES ($1, 'desktop', 'ok', 'a picture written under the lock', 10, 10, 'sweep')`, id)
				return err
			})
		}()
		select {
		case <-entered:
		case err := <-written:
			t.Fatalf("the write never held the address: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("the write never held the address")
		}
		type result struct {
			changed bool
			err     error
		}
		done := make(chan result, 1)
		go func() {
			_, changed, err := c.ChangeSiteAddress(ctx, id, newHost)
			done <- result{changed, err}
		}()
		select {
		case r := <-done:
			free()
			<-written
			t.Fatalf("the change did not wait for the write that held the address (changed %v, err %v)", r.changed, r.err)
		case <-time.After(400 * time.Millisecond):
		}
		free()
		if err := <-written; err != nil {
			t.Fatalf("the write under the lock: %v", err)
		}
		if r := <-done; r.err != nil || !r.changed {
			t.Fatalf("after the write ended: changed %v, err %v; want the change", r.changed, r.err)
		}
		if n := count("site_captures", id); n != 0 {
			t.Errorf("the picture written just before the change is still there (%d row): the change's own delete must take it", n)
		}
	})
}

// * A site's first visit is stamped by ingest before it accepts the event, in a statement that carries the address
// * the request read (StampFirstVisitAt). It and the change of address take the same row, so exactly one of them
// * comes first: a visit is never accepted under an address the site has left, and a site is never changed after a
// * visit was accepted. Ingest's half (when it stamps, and what it does with an event whose stamp was not made) is
// * in internal/api/events_first_visit_stamp_test.go.
// *
// * FAULTS THESE CASES ARE WRITTEN TO CATCH (not run yet, as above): drop `AND domain = $2` from the stamp and a
// * visit of the address a site left is stamped, in the plain cases and after the wait; drop `deleted_at IS NULL`
// * and a binned site is stamped; set first_event_at outright (no COALESCE) and the second stamp moves it; read
// * first_event_at in the change without the lock (drop FOR UPDATE) and "a stamp in flight" reads changed.
func TestTheFirstVisitStampAndTheChangeOfAddress(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	ctx := context.Background()
	tag := uuid.New().String()[:10]
	at := func(name string) string { return name + "-" + tag + ".example.com" }
	slugOf := func(host string) string { return strings.ReplaceAll(host, ".", "-") }
	person := uuid.New().String()
	visits := func(id string) (first, last *time.Time) {
		t.Helper()
		if err := c.getDB().QueryRow(`SELECT first_event_at, last_event_at FROM sites WHERE id = $1`, id).Scan(&first, &last); err != nil {
			t.Fatalf("read the site's visits: %v", err)
		}
		return first, last
	}
	early := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)

	t.Run("the stamp is made for the address the site has, once, and for no other", func(t *testing.T) {
		host := at("stamped")
		id := saSeed(t, c, org, person, host, slugOf(host), "")
		if stamped, err := c.StampFirstVisitAt(ctx, id, at("elsewhere"), early); err != nil || stamped {
			t.Errorf("a stamp for another address: stamped %v, err %v; want not stamped and no error", stamped, err)
		}
		if first, last := visits(id); first != nil || last != nil {
			t.Fatalf("a stamp for another address touched the row: first %v, last %v", first, last)
		}
		if stamped, err := c.StampFirstVisitAt(ctx, id, host, early); err != nil || !stamped {
			t.Fatalf("a stamp for the site's own address: stamped %v, err %v; want stamped", stamped, err)
		}
		if first, last := visits(id); first == nil || !first.Equal(early) || last == nil || !last.Equal(early) {
			t.Errorf("after the first stamp: first %v, last %v; want both %v", first, last, early)
		}
		// A site that has its first visit already answers stamped all the same, and keeps the first.
		if stamped, err := c.StampFirstVisitAt(ctx, id, host, late); err != nil || !stamped {
			t.Fatalf("a second stamp: stamped %v, err %v; want stamped", stamped, err)
		}
		if first, last := visits(id); first == nil || !first.Equal(early) || last == nil || !last.Equal(late) {
			t.Errorf("after a second stamp: first %v, last %v; want the first kept (%v) and the last moved (%v)", first, last, early, late)
		}
		// And the stamp is what locks the address.
		if from, changed, err := c.ChangeSiteAddress(ctx, id, at("stamped2")); err != nil || changed || from != "" {
			t.Errorf("a change after the stamp: changed %v from %q, err %v; want no change", changed, from, err)
		}

		binned := saSeed(t, c, org, person, at("stampbinned"), slugOf(at("stampbinned")), "binned")
		if stamped, err := c.StampFirstVisitAt(ctx, binned, at("stampbinned"), early); err != nil || stamped {
			t.Errorf("a stamp for a site that waits to be deleted: stamped %v, err %v; want not stamped", stamped, err)
		}
		if stamped, err := c.StampFirstVisitAt(ctx, uuid.New().String(), host, early); err != nil || stamped {
			t.Errorf("a stamp for a site that does not exist: stamped %v, err %v; want not stamped", stamped, err)
		}
	})

	t.Run("after a change, a visit of the old address is not stamped and one of the new address is", func(t *testing.T) {
		oldHost, newHost := at("left"), at("arrived")
		id := saSeed(t, c, org, person, oldHost, slugOf(oldHost), "")
		if _, changed, err := c.ChangeSiteAddress(ctx, id, newHost); err != nil || !changed {
			t.Fatalf("changed %v, err %v; want a change", changed, err)
		}
		if stamped, err := c.StampFirstVisitAt(ctx, id, oldHost, early); err != nil || stamped {
			t.Errorf("a visit that was read under the old address: stamped %v, err %v; want not stamped", stamped, err)
		}
		if first, _ := visits(id); first != nil {
			t.Fatalf("the site has a first visit (%v) from the address it left", first)
		}
		if stamped, err := c.StampFirstVisitAt(ctx, id, newHost, early); err != nil || !stamped {
			t.Errorf("a visit of the new address: stamped %v, err %v; want stamped", stamped, err)
		}
	})

	t.Run("a stamp in flight is waited for by the change, and wins", func(t *testing.T) {
		host := at("stamping")
		id := saSeed(t, c, org, person, host, slugOf(host), "")
		// Another session has made the stamp and not committed, as ingest's statement is for its own moment.
		tx, err := c.getDB().Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`UPDATE sites SET first_event_at = COALESCE(first_event_at, $3), last_event_at = GREATEST(last_event_at, $3)
			WHERE id = $1 AND domain = $2 AND deleted_at IS NULL`, id, host, early); err != nil {
			_ = tx.Rollback()
			t.Fatalf("make the stamp: %v", err)
		}
		type result struct {
			changed bool
			err     error
		}
		done := make(chan result, 1)
		go func() {
			_, changed, err := c.ChangeSiteAddress(ctx, id, at("stamping2"))
			done <- result{changed, err}
		}()
		select {
		case r := <-done:
			_ = tx.Rollback()
			t.Fatalf("the change did not wait for the stamp in flight (changed %v, err %v)", r.changed, r.err)
		case <-time.After(400 * time.Millisecond):
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if r := <-done; r.err != nil || r.changed {
			t.Errorf("after the stamp was committed: changed %v, err %v; want no change (the site has a visit)", r.changed, r.err)
		}
		if got := saRead(t, c, id).domain; got != host {
			t.Errorf("the address is %q, want %q", got, host)
		}
	})

	t.Run("a change in flight is waited for by the stamp, and wins", func(t *testing.T) {
		oldHost, newHost := at("changing"), at("changed")
		id := saSeed(t, c, org, person, oldHost, slugOf(oldHost), "")
		// Another session holds the site's row as the change does, and has moved the address without committing.
		tx, err := c.getDB().Begin()
		if err != nil {
			t.Fatal(err)
		}
		var one int
		if err := tx.QueryRow(`SELECT 1 FROM sites WHERE id = $1 FOR UPDATE`, id).Scan(&one); err != nil {
			_ = tx.Rollback()
			t.Fatalf("hold the site's row: %v", err)
		}
		if _, err := tx.Exec(`UPDATE sites SET domain = $2, slug = $3 WHERE id = $1`, id, newHost, slugOf(newHost)); err != nil {
			_ = tx.Rollback()
			t.Fatalf("move the address: %v", err)
		}
		type result struct {
			stamped bool
			err     error
		}
		done := make(chan result, 1)
		go func() {
			stamped, err := c.StampFirstVisitAt(ctx, id, oldHost, early)
			done <- result{stamped, err}
		}()
		select {
		case r := <-done:
			_ = tx.Rollback()
			t.Fatalf("the stamp did not wait for the change in flight (stamped %v, err %v)", r.stamped, r.err)
		case <-time.After(400 * time.Millisecond):
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if r := <-done; r.err != nil || r.stamped {
			t.Errorf("after the change was committed: stamped %v, err %v; want not stamped (the visit was read under the address the site left)", r.stamped, r.err)
		}
		if first, _ := visits(id); first != nil {
			t.Errorf("the site at its new address has a first visit (%v) of the old one", first)
		}
	})
}
