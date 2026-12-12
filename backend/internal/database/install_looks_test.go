package database_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/installlook"
)

// The looks before an install reminder (site_install_looks, migration 316): which sites are candidates, a row written
// and read back whole, a write for an address the site no longer has, and the purge.

// installSite is a live site of its own team, added at created, as the install reminders see it.
func installSite(t *testing.T, db *database.Client, created time.Time) (org, site, domain string) {
	t.Helper()
	org = dbtesting.SeedOrg(t, db)
	s := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET created_at = $1 WHERE id = $2`, created, s.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, s.ID).Scan(&domain); err != nil {
		t.Fatal(err)
	}
	return org, s.ID, domain
}

func candidateFor(t *testing.T, db *database.Client, from time.Time, org string) *database.InstallLookCandidate {
	t.Helper()
	all, err := db.ListInstallLookCandidates(context.Background(), from)
	if err != nil {
		t.Fatal(err)
	}
	var found *database.InstallLookCandidate
	for i := range all {
		if all[i].OrganizationID == org {
			if found != nil {
				t.Fatalf("team %s has two candidates: %+v and %+v", org, *found, all[i])
			}
			found = &all[i]
		}
	}
	return found
}

// MUST FAIL ON: an older site of a team listed in place of its newest one; a site that has data, is deleted, is the
// demo site, was verified, or dropped visits listed; a site added before the bound listed; the site's key or its look
// missing from the candidate.
func TestInstallLookCandidates(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	from := now.Add(-7 * 24 * time.Hour)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	t.Run("the newest site without data, with its key and its look", func(t *testing.T) {
		org, older, _ := installSite(t, db, now.Add(-48*time.Hour))
		newer := dbtesting.SeedSite(t, db, org)
		exec(`UPDATE sites SET created_at = $1 WHERE id = $2`, now.Add(-24*time.Hour), newer.ID)
		var domain, key string
		if err := db.DB().QueryRow(`SELECT domain, site_key FROM sites WHERE id = $1`, newer.ID).Scan(&domain, &key); err != nil {
			t.Fatal(err)
		}
		c := candidateFor(t, db, from, org)
		if c == nil || c.SiteID != newer.ID || c.Domain != domain || c.SiteKey != key || c.Look != nil ||
			!c.CreatedAt.Equal(now.Add(-24*time.Hour)) {
			t.Fatalf("candidate %+v, want the newer site %s (not %s) with its key and no look", c, newer.ID, older)
		}
		look := installlook.Look{SiteID: newer.ID, Host: domain, PageAt: now, Page: installlook.PageOpened, PageStatus: 200,
			PageTag: installlook.TagNone}
		if err := db.StoreInstallLook(ctx, look); err != nil {
			t.Fatal(err)
		}
		if c := candidateFor(t, db, from, org); c == nil || c.Look == nil || c.Look.Page != installlook.PageOpened || c.Look.Host != domain {
			t.Fatalf("candidate %+v, want its look", c)
		}
	})

	for _, c := range []struct {
		name  string
		apply func(t *testing.T, org, site, domain string)
	}{
		{"a site with data", func(t *testing.T, _, site, _ string) {
			exec(`UPDATE sites SET first_event_at = now() WHERE id = $1`, site)
		}},
		{"a deleted site", func(t *testing.T, _, site, _ string) { exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, site) }},
		{"a verified site", func(t *testing.T, _, site, _ string) { exec(`UPDATE sites SET is_verified = true WHERE id = $1`, site) }},
		{"a site whose visits were dropped", func(t *testing.T, _, site, domain string) {
			if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
				{SiteID: site, Host: domain, BucketHour: now.Truncate(time.Hour), Reason: "quarantined", Drops: 2},
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{"a site added before the bound", func(t *testing.T, _, site, _ string) {
			exec(`UPDATE sites SET created_at = $1 WHERE id = $2`, from.Add(-time.Hour), site)
		}},
	} {
		t.Run(c.name+" is no candidate", func(t *testing.T) {
			org, site, domain := installSite(t, db, now.Add(-24*time.Hour))
			if got := candidateFor(t, db, from, org); got == nil || got.SiteID != site {
				t.Fatalf("before: candidate %+v, want %s (the control)", got, site)
			}
			c.apply(t, org, site, domain)
			if got := candidateFor(t, db, from, org); got != nil {
				t.Errorf("candidate %+v, want none", *got)
			}
		})
	}

	t.Run("a newest site whose visits were dropped hides the older one", func(t *testing.T) {
		org, older, _ := installSite(t, db, now.Add(-48*time.Hour))
		newer := dbtesting.SeedSite(t, db, org)
		var domain string
		if err := db.DB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, newer.ID).Scan(&domain); err != nil {
			t.Fatal(err)
		}
		if _, err := db.FlushIngestDrops(ctx, []database.IngestDropBucket{
			{SiteID: newer.ID, Host: domain, BucketHour: now.Truncate(time.Hour), Reason: "page_rule_exclude", Drops: 1},
		}); err != nil {
			t.Fatal(err)
		}
		if got := candidateFor(t, db, from, org); got != nil {
			t.Errorf("candidate %+v: the journeys ask about the newer site, not %s", *got, older)
		}
	})

	t.Run("the demo site is no candidate", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		dbtesting.SeedDemoSite(t, db, org)
		if got := candidateFor(t, db, from, org); got != nil {
			t.Errorf("candidate %+v", *got)
		}
	})

	t.Run("the install lookup reads the site's key", func(t *testing.T) {
		org, site, _ := installSite(t, db, now.Add(-24*time.Hour))
		var key string
		if err := db.DB().QueryRow(`SELECT site_key FROM sites WHERE id = $1`, site).Scan(&key); err != nil {
			t.Fatal(err)
		}
		si, err := db.GetInstallNeverStarted(ctx, org, site)
		if err != nil || si == nil || si.SiteKey != key || !database.IsSiteKey(si.SiteKey) {
			t.Errorf("install = %+v %v, want the key %s", si, err, key)
		}
	})
}

// MUST FAIL ON: a column lost or mangled on its way in or out (a NULL read as a value or the other way round, an
// instant moved); a second look adding a row instead of replacing; a look written for an address the site no longer
// has; a code the table does not know accepted.
func TestInstallLookStoreAndRead(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, site, domain := installSite(t, db, now.Add(-24*time.Hour))

	if l, err := db.GetInstallLook(ctx, site); err != nil || l != nil {
		t.Fatalf("no row yet: %+v %v", l, err)
	}
	since, browserAt := now.Add(-4*time.Hour), now.Add(-time.Minute)
	full := installlook.Look{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageStatus: 403,
		PageChallenge: true, FinalHost: "example.org", Platform: "wordpress", PageTag: installlook.TagOther,
		PageTagDomain: "example.net", PageTagKey: true, BrowserAt: &browserAt, Browser: installlook.BrowserHTTPError,
		BrowserStatus: 503, BrowserDomain: "example.io"}
	if err := db.StoreInstallLook(ctx, full); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetInstallLook(ctx, site)
	if err != nil || got == nil {
		t.Fatalf("read: %+v %v", got, err)
	}
	normalize := func(l *installlook.Look) {
		l.PageAt = l.PageAt.UTC()
		if l.BrowserAt != nil {
			b := l.BrowserAt.UTC()
			l.BrowserAt = &b
		}
		if l.FailingSince != nil {
			f := l.FailingSince.UTC()
			l.FailingSince = &f
		}
	}
	normalize(got)
	if !reflect.DeepEqual(*got, full) {
		t.Errorf("read back\n got %+v\nwant %+v", *got, full)
	}

	// * The next look replaces the row, its NULLs included.
	failed := installlook.Look{SiteID: site, Host: domain, PageAt: now.Add(time.Minute), Page: installlook.PageNoAnswer,
		PageTag: installlook.TagNone, FailingSince: &since}
	if err := db.StoreInstallLook(ctx, failed); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetInstallLook(ctx, site)
	if err != nil || got == nil {
		t.Fatal(err)
	}
	normalize(got)
	if !reflect.DeepEqual(*got, failed) {
		t.Errorf("replaced\n got %+v\nwant %+v", *got, failed)
	}
	var rows int
	if err := db.DB().QueryRow(`SELECT count(*) FROM site_install_looks WHERE site_id = $1`, site).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("%d rows (%v), want one", rows, err)
	}

	// * A look at the address the site left is not written.
	moved := full
	moved.Host = "other-" + domain
	if err := db.StoreInstallLook(ctx, moved); !errors.Is(err, database.ErrSiteAddressChanged) {
		t.Errorf("a look at another address: %v, want ErrSiteAddressChanged", err)
	}
	if got, _ := db.GetInstallLook(ctx, site); got == nil || got.Host != domain || got.Page != installlook.PageNoAnswer {
		t.Errorf("the row moved: %+v", got)
	}

	// * An opened page that answered with an error carries its run of error answers (R227).
	errRun := installlook.Look{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageStatus: 503,
		PageTag: installlook.TagNone, FailingSince: &since}
	if err := db.StoreInstallLook(ctx, errRun); err != nil {
		t.Fatalf("store a run of error answers: %v", err)
	}
	if got, _ := db.GetInstallLook(ctx, site); got == nil || got.PageStatus != 503 || got.FailingSince == nil || !got.FailingSince.Equal(since) {
		t.Errorf("the run of error answers read back as %+v", got)
	}

	// * The table refuses what it does not know.
	for _, bad := range []installlook.Look{
		{SiteID: site, Host: domain, PageAt: now, Page: "parked", PageTag: installlook.TagNone},
		{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageTag: "maybe"},
		{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageTag: installlook.TagNone, BrowserAt: &browserAt, Browser: "great"},
		{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageTag: installlook.TagNone, FailingSince: &since},
		{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageStatus: 200, PageTag: installlook.TagNone, FailingSince: &since},
		{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageStatus: 403, PageTag: installlook.TagNone, FailingSince: &since},
		{SiteID: site, Host: domain, PageAt: now, Page: installlook.PageOpened, PageTag: installlook.TagNone, Platform: "Word Press"},
	} {
		if err := db.StoreInstallLook(ctx, bad); err == nil {
			t.Errorf("stored %+v", bad)
		}
	}
}

// MUST FAIL ON: a row a reminder can still read deleted; a row of a site with data, of a deleted site, or older than
// the bound kept.
func TestPurgeInstallLooks(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	store := func(site, domain string, at time.Time) {
		t.Helper()
		if err := db.StoreInstallLook(ctx, installlook.Look{SiteID: site, Host: domain, PageAt: at, Page: installlook.PageOpened,
			PageStatus: 200, PageTag: installlook.TagNone}); err != nil {
			t.Fatal(err)
		}
	}
	_, keep, keepDomain := installSite(t, db, now.Add(-24*time.Hour))
	_, withData, withDataDomain := installSite(t, db, now.Add(-24*time.Hour))
	_, deleted, deletedDomain := installSite(t, db, now.Add(-24*time.Hour))
	_, old, oldDomain := installSite(t, db, now.Add(-30*24*time.Hour))
	store(keep, keepDomain, now)
	store(withData, withDataDomain, now)
	store(deleted, deletedDomain, now)
	store(old, oldDomain, now.Add(-15*24*time.Hour))
	if _, err := db.DB().Exec(`UPDATE sites SET first_event_at = now() WHERE id = $1`, withData); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, deleted); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PurgeInstallLooks(ctx, now.Add(-14*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for site, want := range map[string]bool{keep: true, withData: false, deleted: false, old: false} {
		l, err := db.GetInstallLook(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		if (l != nil) != want {
			t.Errorf("site %s: row kept %v, want %v", site, l != nil, want)
		}
	}
}
