package database

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Integration tests for a domain expiry check's registry reads (migration 314, the Uptime module's phase 3): when a
// check is due a read, what a read keeps, and what the page may read back. Self-skip without the test database
// (testDB); CI selects them by the TestUptime prefix in the database baseline.

func expirySpec(domain string, warn int) UptimeCheckSpec {
	cfg, _ := json.Marshal(map[string]int{"warn": warn})
	return UptimeCheckSpec{Name: "Domain", Kind: "expiry", URL: domain, Config: cfg, Places: []string{"gva"},
		CheckIntervalSeconds: 86400, ExpectedStatusCode: 200, TimeoutSeconds: 30}
}

func dueIDs(t *testing.T, c *Client) []string {
	t.Helper()
	due, err := c.GetUptimeDomainsDue(context.Background(), 50)
	if err != nil {
		t.Fatalf("due: %v", err)
	}
	ids := []string{}
	for _, m := range due {
		ids = append(ids, m.ID)
	}
	return ids
}

func holds(ids []string, id string) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// TestUptimeDomainDueKeptAndRead walks one expiry check through its reads.
//
// MUST FAIL ON: a page check (or a demo site's, or a paused one) read as a domain; a check read again within the day,
// or not read again after it; a failed read retried before six hours; a failed read wiping the last answered facts of
// the same domain; the facts of a domain shown after the check was edited to another; the facts readable from
// another site; the row outliving its check.
func TestUptimeDomainDueKeptAndRead(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	other := seedSite(t, c, seedOrg(t, c))
	m, err := c.CreateUptimeCheck(ctx, site.ID, expirySpec("haldencycles.example", 14), 10)
	if err != nil {
		t.Fatalf("create the expiry check: %v", err)
	}
	page, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("home"), 10)
	if err != nil {
		t.Fatalf("create a page check: %v", err)
	}
	ago := func(d string) {
		t.Helper()
		if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_domain_facts SET read_at = NOW() - $2::interval WHERE monitor_id = $1`, m.ID, d); err != nil {
			t.Fatal(err)
		}
	}

	// Never read: due; the page check never is.
	due := dueIDs(t, c)
	if !holds(due, m.ID) || holds(due, page.ID) {
		t.Fatalf("due %v: want the expiry check and not the page check", due)
	}
	if f, err := c.GetUptimeDomainFacts(ctx, site.ID, m.ID); err != nil || f != nil {
		t.Fatalf("facts before any read: %+v %v", f, err)
	}

	// An answered read: kept whole, not due within the day, due after it.
	expires := time.Date(2027, 3, 14, 10, 20, 31, 0, time.UTC)
	registered := time.Date(2014, 3, 14, 10, 20, 31, 0, time.UTC)
	registrar, web, locked, signed := "Gandi SAS", "https://www.gandi.net", true, false
	read := &UptimeDomainRead{ExpiresAt: &expires, RegisteredAt: &registered, Registrar: &registrar, RegistrarURL: &web,
		NameServers: []string{"ns1.gandi.net", "ns2.gandi.net"}, TransferLock: &locked, DNSSEC: &signed}
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.example", read, ""); err != nil {
		t.Fatalf("keep a read: %v", err)
	}
	if holds(dueIDs(t, c), m.ID) {
		t.Error("read a moment ago and due again")
	}
	f, err := c.GetUptimeDomainFacts(ctx, site.ID, m.ID)
	if err != nil || f == nil {
		t.Fatalf("facts: %+v %v", f, err)
	}
	if f.Domain != "haldencycles.example" || f.ReadError != nil || f.AnsweredAt == nil || f.ExpiresAt == nil || !f.ExpiresAt.Equal(expires) ||
		f.RegisteredAt == nil || !f.RegisteredAt.Equal(registered) || *f.Registrar != registrar || *f.RegistrarURL != web ||
		!reflect.DeepEqual(f.NameServers, []string{"ns1.gandi.net", "ns2.gandi.net"}) || !*f.TransferLock || *f.DNSSEC {
		t.Errorf("facts as kept: %+v", f)
	}
	ago("25 hours")
	if !holds(dueIDs(t, c), m.ID) {
		t.Error("answered a day ago and not due")
	}

	// A read the registry did not answer keeps the last answered facts, and is retried after six hours, not before.
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.example", nil, "read failed: the registry answered 503"); err != nil {
		t.Fatalf("keep a failed read: %v", err)
	}
	f, _ = c.GetUptimeDomainFacts(ctx, site.ID, m.ID)
	if f == nil || f.ReadError == nil || *f.ReadError != "read failed: the registry answered 503" || f.ExpiresAt == nil || !f.ExpiresAt.Equal(expires) || len(f.NameServers) != 2 {
		t.Errorf("after a failed read: %+v, want the reason and the last answered facts", f)
	}
	ago("1 hour")
	if holds(dueIDs(t, c), m.ID) {
		t.Error("a failed read retried within the hour")
	}
	ago("7 hours")
	if !holds(dueIDs(t, c), m.ID) {
		t.Error("a failed read not retried after six hours")
	}

	// Edited to another domain: due at once, and the old domain's facts never show under the new one, even after a
	// failed first read of it.
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_monitors SET url = 'haldencycles.co.uk' WHERE id = $1`, m.ID); err != nil {
		t.Fatal(err)
	}
	ago("1 minute")
	if !holds(dueIDs(t, c), m.ID) {
		t.Error("edited to another domain and not due")
	}
	if f, _ := c.GetUptimeDomainFacts(ctx, site.ID, m.ID); f != nil {
		t.Errorf("the old domain's facts under the new: %+v", f)
	}
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.co.uk", nil, "no registry service"); err != nil {
		t.Fatal(err)
	}
	f, _ = c.GetUptimeDomainFacts(ctx, site.ID, m.ID)
	if f == nil || f.Domain != "haldencycles.co.uk" || f.ExpiresAt != nil || f.Registrar != nil || len(f.NameServers) != 0 || f.AnsweredAt != nil {
		t.Errorf("the new domain's first failed read: %+v, want its reason and no facts", f)
	}

	// Scoped: another site reads nothing.
	if f, err := c.GetUptimeDomainFacts(ctx, other.ID, m.ID); err != nil || f != nil {
		t.Errorf("another site read %+v %v", f, err)
	}

	// Paused, or a demo site's: never due.
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_domain_facts SET read_at = NOW() - interval '2 days', read_error = NULL WHERE monitor_id = $1`, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_monitors SET enabled = false WHERE id = $1`, m.ID); err != nil {
		t.Fatal(err)
	}
	if holds(dueIDs(t, c), m.ID) {
		t.Error("a paused check is due")
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_monitors SET enabled = true WHERE id = $1`, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE sites SET is_demo = true WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	if holds(dueIDs(t, c), m.ID) {
		t.Error("a demo site's check is due")
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE sites SET is_demo = false WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}

	// Gone with its check; a read kept for a check deleted meanwhile is no fault.
	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM uptime_monitors WHERE id = $1`, m.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := c.getDB().QueryRowContext(ctx, `SELECT count(*) FROM uptime_domain_facts WHERE monitor_id = $1`, m.ID).Scan(&left); err != nil || left != 0 {
		t.Errorf("rows left after the check: %d %v", left, err)
	}
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.co.uk", read, ""); err != nil {
		t.Errorf("a read kept for a deleted check: %v, want nothing kept and no error", err)
	}
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.co.uk", nil, "not found"); err != nil {
		t.Errorf("a failed read kept for a deleted check: %v, want nothing kept and no error", err)
	}
}

// TestUptimeDomainTableRefusals: the table takes an expiry check only with one of the popup's three warnings, and
// bounds what a registry's answer may store.
//
// MUST FAIL ON: an expiry check stored without its warning, with a day the popup does not offer, or with the days as
// text; a reason or a name server list past its bound stored.
func TestUptimeDomainTableRefusals(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	for _, cfg := range []string{`{}`, `{"warn":10}`, `{"warn":"14"}`, `{"warn":14.5}`} {
		spec := expirySpec("haldencycles.example", 14)
		spec.Config = json.RawMessage(cfg)
		if _, err := c.CreateUptimeCheck(ctx, site.ID, spec, 10); err == nil || !strings.Contains(err.Error(), "uptime_monitors_expiry_check") {
			t.Errorf("config %s: %v, want the table's refusal", cfg, err)
		}
	}
	m, err := c.CreateUptimeCheck(ctx, site.ID, expirySpec("haldencycles.example", 30), 10)
	if err != nil {
		t.Fatalf("a 30-day warning: %v", err)
	}
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.example", nil, strings.Repeat("x", 400)); err != nil {
		t.Errorf("a long reason: %v, want it cut to the bound", err)
	}
	many := make([]string, 14)
	for i := range many {
		many[i] = "ns" + string(rune('a'+i)) + ".example.net"
	}
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.example", &UptimeDomainRead{NameServers: many}, ""); err == nil {
		t.Error("fourteen name servers stored, want the table's refusal")
	}
}

// TestUptimeDomainWarningsDue walks the warning email's candidates and its watermark (migration 319).
//
// MUST FAIL ON: an expiry inside its warning not offered, or one beyond the warning and its two days' slack offered; an
// expiry warned for offered again, or another expiry instant (a renewal, a corrected date) not re-arming it; the
// page's "emailed you" date shown for another expiry than the one it shows; the watermark kept across an answered read
// of another domain, or the mark of the old domain landing on the new; a failed read's kept facts not offered, or a
// domain the registry no longer holds offered; an expiry long past offered; a paused check's, a demo site's, a deleted
// site's or a site without a team offered; the candidates ordered by expiry rather than by when the warning opened.
func TestUptimeDomainWarningsDue(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m, err := c.CreateUptimeCheck(ctx, site.ID, expirySpec("haldencycles.example", 14), 10)
	if err != nil {
		t.Fatalf("create the expiry check: %v", err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.getDB().ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`UPDATE sites SET timezone = 'Pacific/Auckland' WHERE id = $1`, site.ID)
	registrar := "Gandi SAS"
	keep := func(domain string, expires time.Time) {
		t.Helper()
		if err := c.SaveUptimeDomainRead(ctx, m.ID, domain, &UptimeDomainRead{ExpiresAt: &expires, Registrar: &registrar}, ""); err != nil {
			t.Fatalf("keep a read: %v", err)
		}
	}
	offered := func(monitorID string) *UptimeDomainWarning {
		t.Helper()
		due, err := c.GetUptimeDomainWarningsDue(ctx, 50)
		if err != nil {
			t.Fatalf("warnings due: %v", err)
		}
		for _, w := range due {
			if w.MonitorID == monitorID {
				return w
			}
		}
		return nil
	}
	mark := func(domain string, expires time.Time) {
		t.Helper()
		if err := c.MarkUptimeDomainWarned(ctx, m.ID, domain, expires); err != nil {
			t.Fatalf("mark: %v", err)
		}
	}
	warnedAt := func() *time.Time {
		t.Helper()
		f, err := c.GetUptimeDomainFacts(ctx, site.ID, m.ID)
		if err != nil || f == nil {
			t.Fatalf("facts: %+v %v", f, err)
		}
		return f.WarnedAt
	}
	day := 24 * time.Hour
	now := time.Now().UTC().Truncate(time.Second)

	// Nothing read yet, then an expiry 40 days out for a 14-day warning: nothing offered.
	if w := offered(m.ID); w != nil {
		t.Fatalf("offered before any read: %+v", w)
	}
	keep("haldencycles.example", now.Add(40*day))
	if w := offered(m.ID); w != nil {
		t.Errorf("an expiry 40 days out offered for a 14-day warning: %+v", w)
	}

	// Ten days out: offered, with everything the email needs.
	expires := now.Add(10 * day)
	keep("haldencycles.example", expires)
	w := offered(m.ID)
	if w == nil || w.SiteID != site.ID || w.OrganizationID != org || w.Timezone != "Pacific/Auckland" ||
		w.Domain != "haldencycles.example" || !w.ExpiresAt.Equal(expires) || w.Registrar == nil || *w.Registrar != registrar || w.Warn != 14 {
		t.Fatalf("ten days out: %+v", w)
	}
	if at := warnedAt(); at != nil {
		t.Errorf("the page says it emailed before the warning went out: %v", at)
	}

	// Marked: offered no more, the next day's read of the same expiry included, and the page has the date.
	mark("haldencycles.example", expires)
	if w := offered(m.ID); w != nil {
		t.Errorf("offered again after its warning: %+v", w)
	}
	if at := warnedAt(); at == nil || time.Since(*at) > time.Minute {
		t.Errorf("the page's emailed date: %v, want a moment ago", at)
	}
	keep("haldencycles.example", expires)
	if w := offered(m.ID); w != nil {
		t.Errorf("the same expiry read again and offered again: %+v", w)
	}

	// Another expiry instant (renewed, or the registry corrected its date): re-armed, and the page no longer says it
	// emailed about this one.
	corrected := expires.Add(time.Hour)
	keep("haldencycles.example", corrected)
	if w := offered(m.ID); w == nil || !w.ExpiresAt.Equal(corrected) {
		t.Errorf("another expiry not re-armed: %+v", w)
	}
	if at := warnedAt(); at != nil {
		t.Errorf("the page says it emailed about an expiry it did not warn for: %v", at)
	}

	// A read the registry did not answer keeps the facts, and they still warn; a domain it no longer holds does not.
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.example", nil, "read failed: the registry answered 503"); err != nil {
		t.Fatal(err)
	}
	if w := offered(m.ID); w == nil {
		t.Error("a failed read's kept facts not offered")
	}
	if err := c.SaveUptimeDomainRead(ctx, m.ID, "haldencycles.example", nil, "not found"); err != nil {
		t.Fatal(err)
	}
	if w := offered(m.ID); w != nil {
		t.Errorf("a domain the registry no longer holds offered: %+v", w)
	}

	// Warned, then edited to another domain read with the same expiry instant: its own warning. The old domain's mark
	// never lands on the new one.
	keep("haldencycles.example", corrected)
	mark("haldencycles.example", corrected)
	exec(`UPDATE uptime_monitors SET url = 'haldencycles.co.uk' WHERE id = $1`, m.ID)
	keep("haldencycles.co.uk", corrected)
	if w := offered(m.ID); w == nil || w.Domain != "haldencycles.co.uk" {
		t.Errorf("the new domain inherited the old one's warning: %+v", w)
	}
	mark("haldencycles.example", corrected)
	if w := offered(m.ID); w == nil {
		t.Error("the old domain's mark landed on the new one")
	}

	// Expired three days ago: past the slack, never offered.
	keep("haldencycles.co.uk", now.Add(-3*day))
	if w := offered(m.ID); w != nil {
		t.Errorf("an expiry three days past offered: %+v", w)
	}

	// Paused, a demo site's, a deleted site's, a site without a team: never offered.
	keep("haldencycles.co.uk", now.Add(5*day))
	if offered(m.ID) == nil {
		t.Fatal("five days out not offered")
	}
	for _, tc := range []struct{ name, set, reset string }{
		{"paused", `UPDATE uptime_monitors SET enabled = false WHERE id = $1`, `UPDATE uptime_monitors SET enabled = true WHERE id = $1`},
		{"a demo site's", `UPDATE sites SET is_demo = true WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`,
			`UPDATE sites SET is_demo = false WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`},
		{"a deleted site's", `UPDATE sites SET deleted_at = NOW() WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`,
			`UPDATE sites SET deleted_at = NULL WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`},
	} {
		exec(tc.set, m.ID)
		if w := offered(m.ID); w != nil {
			t.Errorf("%s check offered: %+v", tc.name, w)
		}
		exec(tc.reset, m.ID)
	}
	exec(`UPDATE sites SET organization_id = NULL WHERE id = $1`, site.ID)
	if w := offered(m.ID); w != nil {
		t.Errorf("a site without a team offered: %+v", w)
	}
	exec(`UPDATE sites SET organization_id = $2 WHERE id = $1`, site.ID, org)

	// Ordered by when the warning opened: this 14-day check five days out (opened nine days ago) goes before a 7-day
	// check three days out (opened four days ago), though that one expires first.
	m2, err := c.CreateUptimeCheck(ctx, site.ID, expirySpec("haldencycles.fr", 7), 10)
	if err != nil {
		t.Fatalf("create a second expiry check: %v", err)
	}
	soon := now.Add(3 * day)
	if err := c.SaveUptimeDomainRead(ctx, m2.ID, "haldencycles.fr", &UptimeDomainRead{ExpiresAt: &soon}, ""); err != nil {
		t.Fatal(err)
	}
	due, err := c.GetUptimeDomainWarningsDue(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	order := []string{}
	for _, w := range due {
		if w.MonitorID == m.ID || w.MonitorID == m2.ID {
			order = append(order, w.MonitorID)
		}
	}
	if !reflect.DeepEqual(order, []string{m.ID, m2.ID}) {
		t.Errorf("order %v, want the warning open longest first: %v", order, []string{m.ID, m2.ID})
	}
	if w := offered(m2.ID); w == nil || w.Registrar != nil || w.Warn != 7 {
		t.Errorf("no registrar named: %+v, want a nil registrar and the 7-day warning", w)
	}
}

// TestUptimePlaces walks a check's places (migration 320): Geneva's schedule, a worker's work and results, each
// place's own run of results, and the state the agreement reads.
//
// MUST FAIL ON: Geneva running a check that does not name it; a worker handed a check twice in one interval, a check
// that does not name its place, a paused one, a demo site's, a heartbeat or a domain check; a result kept for a check
// that does not name the place; a worker's clock trusted past now or before ten minutes ago; a staged result that is
// too old recorded; results handed back out of order; one place's checks breaking another's run; a worker's check moving
// Geneva's schedule.
func TestUptimePlaces(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.getDB().ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mk := func(name string, places []string) *UptimeMonitor {
		t.Helper()
		spec := uptimeCheckSpec(name)
		spec.Places = places
		m, err := c.CreateUptimeCheck(ctx, site.ID, spec, 10)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return m
	}
	both := mk("both", []string{"gva", "fra"})
	fraOnly := mk("fra only", []string{"fra"})
	gvaOnly := mk("gva only", []string{"gva"})
	ids := func(ms []*UptimeMonitor) map[string]bool {
		out := map[string]bool{}
		for _, m := range ms {
			out[m.ID] = true
		}
		return out
	}

	// Geneva runs what names it.
	due, err := c.GetEnabledMonitorsDueForCheck(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d := ids(due); !d[both.ID] || !d[gvaOnly.ID] || d[fraOnly.ID] {
		t.Errorf("Geneva's due %v: want both and gva-only, never fra-only", d)
	}

	// A worker takes what names its place, once an interval.
	work, err := c.ClaimUptimePlaceWork(ctx, "fra", 50)
	if err != nil {
		t.Fatal(err)
	}
	if w := ids(work); !w[both.ID] || !w[fraOnly.ID] || w[gvaOnly.ID] {
		t.Errorf("Frankfurt's work %v: want both and fra-only", w)
	}
	if again, _ := c.ClaimUptimePlaceWork(ctx, "fra", 50); len(ids(again)) != 0 && (ids(again)[both.ID] || ids(again)[fraOnly.ID]) {
		t.Errorf("handed out again within the interval: %v", ids(again))
	}
	if iad, _ := c.ClaimUptimePlaceWork(ctx, "iad", 50); ids(iad)[both.ID] {
		t.Error("Virginia handed a check that does not name it")
	}
	exec(`UPDATE uptime_monitor_places SET claimed_at = NOW() - interval '10 minutes' WHERE monitor_id = $1 AND place = 'fra'`, both.ID)
	if again, _ := c.ClaimUptimePlaceWork(ctx, "fra", 50); !ids(again)[both.ID] {
		t.Error("not handed out again after its interval")
	}
	for _, tc := range []struct{ name, set, reset string }{
		{"paused", `UPDATE uptime_monitors SET enabled = false WHERE id = $1`, `UPDATE uptime_monitors SET enabled = true WHERE id = $1`},
		{"a heartbeat", `UPDATE uptime_monitors SET kind = 'heartbeat', heartbeat_token = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', config = '{"grace":900}' WHERE id = $1`,
			`UPDATE uptime_monitors SET kind = 'page', heartbeat_token = NULL, config = '{}' WHERE id = $1`},
		{"a demo site's", `UPDATE sites SET is_demo = true WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`,
			`UPDATE sites SET is_demo = false WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`},
	} {
		exec(`UPDATE uptime_monitor_places SET claimed_at = NULL WHERE monitor_id = $1`, fraOnly.ID)
		exec(tc.set, fraOnly.ID)
		if w, _ := c.ClaimUptimePlaceWork(ctx, "fra", 50); ids(w)[fraOnly.ID] {
			t.Errorf("%s check handed to a worker", tc.name)
		}
		exec(tc.reset, fraOnly.ID)
	}

	// Results: kept for checks that name the place, the clock held to the last ten minutes, handed back in order.
	now := time.Now()
	down, code, msg := "down", 503, "HTTP 503"
	results := []UptimePlaceResult{
		{MonitorID: both.ID, CheckedAt: now.Add(-20 * time.Second), Status: down, StatusCode: &code, ErrorMessage: &msg},
		{MonitorID: fraOnly.ID, CheckedAt: now.Add(time.Hour), Status: "up"},
		{MonitorID: gvaOnly.ID, CheckedAt: now, Status: "up"},
		{MonitorID: both.ID, CheckedAt: now.Add(-2 * time.Hour), Status: "up"},
	}
	kept, err := c.StageUptimePlaceResults(ctx, "fra", results)
	if err != nil || kept != 3 {
		t.Fatalf("staged %d %v, want 3 (gva-only does not name Frankfurt)", kept, err)
	}
	states, _ := c.GetUptimePlaceStates(ctx, both.ID)
	var fra *UptimePlaceState
	for i := range states {
		if states[i].Place == "fra" {
			fra = &states[i]
		}
	}
	if fra == nil || fra.AnsweredAt == nil || fra.AnsweredAt.Before(now.Add(-30*time.Second)) {
		t.Errorf("Frankfurt's answer for both: %+v, want the newest result's time", fra)
	}
	claimed, err := c.ClaimUptimePlaceResults(ctx, 50)
	if err != nil || len(claimed) != 3 {
		t.Fatalf("claimed %d %v", len(claimed), err)
	}
	for i := 1; i < len(claimed); i++ {
		if claimed[i].CheckedAt.Before(claimed[i-1].CheckedAt) {
			t.Errorf("results out of order: %v before %v", claimed[i-1].CheckedAt, claimed[i].CheckedAt)
		}
	}
	for _, r := range claimed {
		if r.CheckedAt.After(time.Now().Add(time.Second)) || r.CheckedAt.Before(now.Add(-11*time.Minute)) {
			t.Errorf("a worker's clock kept as it was: %v", r.CheckedAt)
		}
	}
	if again, _ := c.ClaimUptimePlaceResults(ctx, 50); len(again) != 0 {
		t.Errorf("results handed back twice: %d", len(again))
	}
	if _, err := c.StageUptimePlaceResults(ctx, "fra", results[:1]); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE uptime_place_results SET staged_at = NOW() - interval '11 minutes'`)
	if old, _ := c.ClaimUptimePlaceResults(ctx, 50); len(old) != 0 {
		t.Errorf("a result held past ten minutes handed back: %d", len(old))
	}

	// Each place's run of results is its own; a worker's check does not move Geneva's schedule.
	exec(`UPDATE uptime_monitors SET last_checked_at = NOW() - interval '1 hour' WHERE id = $1`, both.ID)
	for _, p := range []string{"gva", "fra", "gva", "fra"} {
		place := p
		if _, _, err := c.InsertUptimePlaceCheck(ctx, both.ID, site.ID, place, down, down, nil, &code, &msg); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := c.GetConsecutiveUptimePlaceResults(ctx, both.ID, "gva", down, 10); n != 2 {
		t.Errorf("Geneva's run %d, want 2 (Frankfurt's checks between them neither break nor extend it)", n)
	}
	if _, _, err := c.InsertUptimePlaceCheck(ctx, both.ID, site.ID, "fra", "up", "up", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := c.GetConsecutiveUptimePlaceResults(ctx, both.ID, "gva", down, 10); n != 2 {
		t.Errorf("Frankfurt's up broke Geneva's run: %d", n)
	}
	var lastGva time.Time
	_ = c.getDB().QueryRowContext(ctx, `SELECT last_checked_at FROM uptime_monitors WHERE id = $1`, both.ID).Scan(&lastGva)
	exec(`UPDATE uptime_monitors SET last_checked_at = NOW() - interval '1 hour' WHERE id = $1`, both.ID)
	if _, _, err := c.InsertUptimePlaceCheck(ctx, both.ID, site.ID, "fra", "up", "up", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var after time.Time
	_ = c.getDB().QueryRowContext(ctx, `SELECT last_checked_at FROM uptime_monitors WHERE id = $1`, both.ID).Scan(&after)
	if time.Since(after) < 30*time.Minute {
		t.Error("a Frankfurt check moved Geneva's schedule")
	}
	if _, _, err := c.InsertUptimePlaceCheck(ctx, fraOnly.ID, site.ID, "fra", "up", "up", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var fraLast *time.Time
	_ = c.getDB().QueryRowContext(ctx, `SELECT last_checked_at FROM uptime_monitors WHERE id = $1`, fraOnly.ID).Scan(&fraLast)
	if fraLast == nil || time.Since(*fraLast) > time.Minute {
		t.Error("a check that does not name Geneva kept no last check")
	}

	// The settled status the agreement reads.
	if err := c.SetUptimePlaceSettled(ctx, both.ID, "gva", down, true); err != nil {
		t.Fatal(err)
	}
	states, _ = c.GetUptimePlaceStates(ctx, both.ID)
	found := false
	for _, s := range states {
		if s.Place == "gva" {
			found = s.Settled == down && s.AnsweredAt != nil && time.Since(*s.AnsweredAt) < time.Minute
		}
	}
	if !found {
		t.Errorf("Geneva's settled status not kept: %+v", states)
	}

	// Each place's own view over a range: Geneva's two downs, Frankfurt's two downs and two ups.
	sums, err := c.GetUptimePlaceSummaries(ctx, both.ID, now.Add(-time.Hour), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	byPlace := map[string]UptimePlaceSummary{}
	for _, s := range sums {
		byPlace[s.Place] = s
	}
	if g, f := byPlace["gva"], byPlace["fra"]; g.Checks != 2 || g.Failed != 2 || g.Up != 0 || f.Checks != 4 || f.Up != 2 || f.Failed != 2 {
		t.Errorf("place summaries %+v, want Geneva 2 down, Frankfurt 2 down and 2 up", sums)
	}
}
