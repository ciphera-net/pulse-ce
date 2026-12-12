package database

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestUptimeStatusPageSaveAndRead walks a site's status page settings (migration 324): nothing before the first save,
// a save read back in the page's order, a second save replacing it whole, and the guards the table and the statement
// hold.
//
// MUST FAIL ON: a page read before any save; the checks' order lost; another site's check, or a check named twice,
// saved onto the page; a badge look outside the three; a domain without its state (or a state without a domain); the
// page outliving its site.
func TestUptimeStatusPageSaveAndRead(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	other := seedSite(t, c, org)
	mk := func(siteID, name string) *UptimeMonitor {
		t.Helper()
		m, err := c.CreateUptimeCheck(ctx, siteID, uptimeCheckSpec(name, "gva"), 10)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return m
	}
	home, pay, elsewhere := mk(site.ID, "home"), mk(site.ID, "pay"), mk(other.ID, "elsewhere")

	if p, err := c.GetUptimeStatusPage(ctx, site.ID); err != nil || p != nil {
		t.Fatalf("before any save: %+v %v, want nothing", p, err)
	}
	p, err := c.SaveUptimeStatusPage(ctx, site.ID, UptimeStatusPageSpec{Published: true, MonitorIDs: []string{pay.ID, home.ID}, ShowHistory: true, BadgeLook: "words"})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if !p.Published || !reflect.DeepEqual(p.MonitorIDs, []string{pay.ID, home.ID}) || p.ShowMaintenance || !p.ShowHistory || p.BadgeLook != "words" || p.UpdatedAt == nil {
		t.Errorf("read back %+v", p)
	}
	if p, err = c.SaveUptimeStatusPage(ctx, site.ID, UptimeStatusPageSpec{MonitorIDs: []string{home.ID}, ShowMaintenance: true, BadgeLook: "figure"}); err != nil {
		t.Fatalf("second save: %v", err)
	}
	if p.Published || !reflect.DeepEqual(p.MonitorIDs, []string{home.ID}) || !p.ShowMaintenance || p.ShowHistory || p.BadgeLook != "figure" {
		t.Errorf("a second save did not replace the first whole: %+v", p)
	}

	for name, ids := range map[string][]string{"another site's check": {home.ID, elsewhere.ID}, "a check twice": {home.ID, home.ID}} {
		if _, err := c.SaveUptimeStatusPage(ctx, site.ID, UptimeStatusPageSpec{MonitorIDs: ids, BadgeLook: "figure"}); !errors.Is(err, ErrUptimeStatusPageChecks) {
			t.Errorf("%s: %v, want ErrUptimeStatusPageChecks", name, err)
		}
	}
	if p, _ := c.GetUptimeStatusPage(ctx, site.ID); p == nil || !reflect.DeepEqual(p.MonitorIDs, []string{home.ID}) {
		t.Errorf("a refused save changed the page: %+v", p)
	}

	refused := func(what, q string, args ...any) {
		t.Helper()
		if _, err := c.getDB().ExecContext(ctx, q, args...); err == nil || !strings.Contains(err.Error(), "check") {
			t.Errorf("%s: %v, want a check constraint's refusal", what, err)
		}
	}
	refused("a badge look outside the three", `UPDATE uptime_status_pages SET badge_look = 'big' WHERE site_id = $1`, site.ID)
	refused("a domain without its state", `UPDATE uptime_status_pages SET domain = 'status.shop.example' WHERE site_id = $1`, site.ID)
	refused("a state without a domain", `UPDATE uptime_status_pages SET domain_state = 'live' WHERE site_id = $1`, site.ID)
	refused("a domain in capitals", `UPDATE uptime_status_pages SET domain = 'Status.Shop.Example', domain_state = 'waiting' WHERE site_id = $1`, site.ID)

	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM sites WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("delete the site: %v", err)
	}
	if p, err := c.GetUptimeStatusPage(ctx, site.ID); err != nil || p != nil {
		t.Errorf("the page outlived its site: %+v %v", p, err)
	}
}
