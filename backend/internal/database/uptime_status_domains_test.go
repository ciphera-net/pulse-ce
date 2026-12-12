package database

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// TestUptimeStatusPageDomainSaves walks a site's own domain through the popup's saves and the connector's marks
// (migrations 324 and 328, R25).
//
// MUST FAIL ON: a new domain not starting at waiting with nothing seen; a save naming the same domain, or none at all,
// resetting a live domain; a changed domain keeping the old one's state or times; a removed domain leaving its state;
// a second site taking a domain another site's page has (the error must say so); the connector's mark landing on a
// domain the popup replaced meanwhile; the read by host answering a domain that is not live.
func TestUptimeStatusPageDomainSaves(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	site, other := seedSite(t, c, org), seedSite(t, c, org)
	home, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("home", "gva"), 10)
	if err != nil {
		t.Fatalf("create a check: %v", err)
	}
	suffix := strings.ReplaceAll(site.ID[:8], "-", "")
	host, second := "status-"+suffix+".shop.example", "uptime-"+suffix+".shop.example"
	spec := func(keep bool, domain *string) UptimeStatusPageSpec {
		return UptimeStatusPageSpec{Published: true, MonitorIDs: []string{home.ID}, BadgeLook: "figure", KeepDomain: keep, Domain: domain}
	}
	admin := c.DB()
	stateOf := func() (string, *string, bool, bool) {
		t.Helper()
		var state string
		var domain sql.NullString
		var checked, seen sql.NullTime
		if err := admin.QueryRowContext(ctx, `SELECT domain_state, domain, domain_checked_at, domain_seen_at FROM uptime_status_pages WHERE site_id = $1`, site.ID).
			Scan(&state, &domain, &checked, &seen); err != nil {
			t.Fatalf("read the row: %v", err)
		}
		if !domain.Valid {
			return state, nil, checked.Valid, seen.Valid
		}
		return state, &domain.String, checked.Valid, seen.Valid
	}

	p, err := c.SaveUptimeStatusPage(ctx, site.ID, spec(false, &host))
	if err != nil {
		t.Fatalf("save with a domain: %v", err)
	}
	if p.Domain == nil || *p.Domain != host || p.DomainState != "waiting" || p.DomainCheckedAt != nil {
		t.Fatalf("a new domain read back %+v", p)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if ok, err := MarkUptimeStatusDomain(ctx, admin, site.ID, host, "live", true, now); err != nil || !ok {
		t.Fatalf("mark live: %v %v", ok, err)
	}
	if got, err := c.GetUptimeStatusPageByDomain(ctx, host); err != nil || got == nil || got.SiteID != site.ID || got.DomainCheckedAt == nil {
		t.Fatalf("the read by host once live: %+v %v", got, err)
	}
	for name, s := range map[string]UptimeStatusPageSpec{"the same domain": spec(false, &host), "no domain named": spec(true, nil)} {
		if _, err := c.SaveUptimeStatusPage(ctx, site.ID, s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if state, d, checked, seen := stateOf(); state != "live" || d == nil || *d != host || !checked || !seen {
			t.Errorf("%s reset a live domain: %s %v %v %v", name, state, d, checked, seen)
		}
	}

	if _, err := c.SaveUptimeStatusPage(ctx, other.ID, UptimeStatusPageSpec{MonitorIDs: []string{}, BadgeLook: "figure", Domain: &host}); !errors.Is(err, ErrUptimeStatusDomainTaken) {
		t.Errorf("another site taking the domain: %v, want ErrUptimeStatusDomainTaken", err)
	}

	if _, err := c.SaveUptimeStatusPage(ctx, site.ID, spec(false, &second)); err != nil {
		t.Fatalf("change the domain: %v", err)
	}
	if state, d, checked, seen := stateOf(); state != "waiting" || d == nil || *d != second || checked || seen {
		t.Errorf("a changed domain: %s %v %v %v, want waiting with nothing checked or seen", state, d, checked, seen)
	}
	if ok, err := MarkUptimeStatusDomain(ctx, admin, site.ID, host, "live", true, now); err != nil || ok {
		t.Errorf("a mark for the replaced domain: %v %v, want no row changed", ok, err)
	}
	if got, err := c.GetUptimeStatusPageByDomain(ctx, second); err != nil || got != nil {
		t.Errorf("the read by host for a waiting domain: %+v %v, want nothing", got, err)
	}

	if _, err := c.SaveUptimeStatusPage(ctx, site.ID, spec(false, nil)); err != nil {
		t.Fatalf("remove the domain: %v", err)
	}
	if state, d, checked, seen := stateOf(); state != "none" || d != nil || checked || seen {
		t.Errorf("a removed domain: %s %v %v %v", state, d, checked, seen)
	}
	// The first site's domain is free again.
	if _, err := c.SaveUptimeStatusPage(ctx, other.ID, UptimeStatusPageSpec{MonitorIDs: []string{}, BadgeLook: "figure", Domain: &host}); err != nil {
		t.Errorf("a freed domain: %v", err)
	}
	list, err := ListUptimeStatusDomains(ctx, admin)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var mine []UptimeStatusDomain
	for _, d := range list {
		if d.SiteID == site.ID || d.SiteID == other.ID {
			mine = append(mine, d)
		}
	}
	if len(mine) != 1 || mine[0].SiteID != other.ID || mine[0].Domain != host || mine[0].State != "waiting" {
		t.Errorf("the connector's list: %+v", mine)
	}
}

// TestUptimeStatusDomainsUnderTheConnectorGrants runs the connector's two statements as a role holding exactly
// UptimeStatusDomainsGrantsSQL, and proves the role can do nothing else.
//
// 🔴 THIS IS THE ONLY TEST OF THE GRANTS. CI connects as a superuser, so a grant missing from the constant would pass
// every other test and fail the first production run with "permission denied".
//
// MUST FAIL ON: a grant the statements need missing; the role able to read whether a page is published or which checks
// it shows, to change a domain, to add or delete a page, or to read anything else.
func TestUptimeStatusDomainsUnderTheConnectorGrants(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	admin := c.DB()
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	host := "status-" + strings.ReplaceAll(site.ID[:8], "-", "") + ".grants.example"
	if _, err := c.SaveUptimeStatusPage(ctx, site.ID, UptimeStatusPageSpec{MonitorIDs: []string{}, BadgeLook: "figure", Domain: &host}); err != nil {
		t.Fatalf("seed a page with a domain: %v", err)
	}

	db, role := openStatusDomainsRole(t, admin)
	list, err := ListUptimeStatusDomains(ctx, db)
	if err != nil {
		t.Fatalf("list as %s: %v", role, err)
	}
	found := false
	for _, d := range list {
		found = found || (d.SiteID == site.ID && d.Domain == host && d.State == "waiting")
	}
	if !found {
		t.Errorf("list as %s: %+v, want the seeded domain", role, list)
	}
	if ok, err := MarkUptimeStatusDomain(ctx, db, site.ID, host, "live", true, time.Now()); err != nil || !ok {
		t.Fatalf("mark as %s: %v %v", role, ok, err)
	}
	if ok, err := MarkUptimeStatusDomain(ctx, db, site.ID, host, "waiting", false, time.Now()); err != nil || !ok {
		t.Fatalf("mark again as %s: %v %v", role, ok, err)
	}

	for what, q := range map[string]string{
		"read published":    `SELECT published FROM uptime_status_pages LIMIT 1`,
		"read the checks":   `SELECT monitor_ids FROM uptime_status_pages LIMIT 1`,
		"change a domain":   `UPDATE uptime_status_pages SET domain = 'x.grants.example' WHERE site_id = '` + site.ID + `'`,
		"publish a page":    `UPDATE uptime_status_pages SET published = true WHERE site_id = '` + site.ID + `'`,
		"delete a page":     `DELETE FROM uptime_status_pages WHERE site_id = '` + site.ID + `'`,
		"add a page":        `INSERT INTO uptime_status_pages (site_id) VALUES ('` + site.ID + `')`,
		"read the sites":    `SELECT domain FROM sites LIMIT 1`,
		"read the monitors": `SELECT url FROM uptime_monitors LIMIT 1`,
	} {
		if _, err := db.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s as %s: %v, want permission denied", what, role, err)
		}
	}
}

// openStatusDomainsRole is a throwaway login holding exactly UptimeStatusDomainsGrantsSQL, connected through
// TEST_DATABASE_URL's host and options.
func openStatusDomainsRole(t *testing.T, admin *sql.DB) (*sql.DB, string) {
	t.Helper()
	name, secret := make([]byte, 4), make([]byte, 16)
	if _, err := rand.Read(name); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	role, password := "sdomains_"+hex.EncodeToString(name), hex.EncodeToString(secret)
	if _, err := admin.Exec(`CREATE ROLE ` + role + ` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT PASSWORD '` + password + `'`); err != nil {
		t.Fatalf("create the throwaway role: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP OWNED BY ` + role)
		_, _ = admin.Exec(`DROP ROLE IF EXISTS ` + role)
	})
	grants := strings.ReplaceAll(UptimeStatusDomainsGrantsSQL, " TO pulse_status_domains;", " TO "+role+";")
	if strings.Contains(grants, "pulse_status_domains") || strings.Count(grants, role) != strings.Count(UptimeStatusDomainsGrantsSQL, "GRANT ") {
		t.Fatalf("not every line of UptimeStatusDomainsGrantsSQL ends in \" TO pulse_status_domains;\":\n%s", UptimeStatusDomainsGrantsSQL)
	}
	if _, err := admin.Exec(grants); err != nil {
		t.Fatalf("apply the grants to the throwaway role: %v", err)
	}
	u, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		t.Fatal("TEST_DATABASE_URL must be a postgres:// URL, to connect as the throwaway role with the same host and options")
	}
	u.User = url.UserPassword(role, password)
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open as the throwaway role: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("connect as the throwaway role: %v", err)
	}
	return db, role
}
