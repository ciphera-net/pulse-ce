package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// Integration tests for the Uptime module's checks (migration 306, phase 0 of
// an internal note): a check's kind, settings and places written and read back
// through the one column list, the checks-a-site limit held under the site's row lock, the edit and the delete, the due
// query taking the kinds the checker runs (a page, a word on a page, an API's answer since phase 2) and skipping the
// others, and the table refusing what the API never writes (306, and 309's texts). Self-skip
// without the test database (testDB); CI selects them by the TestUptime prefix in the database baseline.

func uptimeCheckSpec(name string, places ...string) UptimeCheckSpec {
	if len(places) == 0 {
		places = []string{"gva"}
	}
	return UptimeCheckSpec{Name: name, Kind: "page", URL: "https://test.example.com/" + name, Config: json.RawMessage(`{}`),
		Places: places, CheckIntervalSeconds: 300, ExpectedStatusCode: 200, TimeoutSeconds: 30}
}

func TestUptimeCheckCreateHoldsTheLimit(t *testing.T) {
	c := testDB(t)
	site := seedSite(t, c, seedOrg(t, c))
	ctx := context.Background()
	seedUptimeMonitor(t, c, site.ID) // the check Pulse creates when Uptime is switched on: it counts

	m, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("checkout", "gva", "fra"), 2)
	if err != nil {
		t.Fatalf("create the second check: %v", err)
	}
	if m.Kind != "page" || string(m.Config) != "{}" || !reflect.DeepEqual(m.Places, []string{"gva", "fra"}) || !m.Enabled {
		t.Errorf("read back: kind %q config %s places %v enabled %v", m.Kind, m.Config, m.Places, m.Enabled)
	}
	if _, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("api"), 2); !errors.Is(err, ErrUptimeCheckLimit) {
		t.Fatalf("third check at a limit of 2: err %v, want ErrUptimeCheckLimit", err)
	}
	monitors, err := c.ListUptimeMonitorsBySiteID(ctx, site.ID)
	if err != nil || len(monitors) != 2 {
		t.Fatalf("the site's checks: %d (%v), want 2", len(monitors), err)
	}
	// A row written before migration 306 reads as a page check from Geneva.
	for _, mon := range monitors {
		if mon.Kind == "" || len(mon.Places) == 0 || len(mon.Config) == 0 {
			t.Errorf("check %s read back without its kind, places or settings: %+v", mon.Name, mon)
		}
	}
}

func TestUptimeCheckUpdateAndDelete(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	other := seedSite(t, c, org)
	ctx := context.Background()
	m, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("home"), 3)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	spec := uptimeCheckSpec("home page", "gva", "fra", "iad")
	spec.CheckIntervalSeconds = 60
	got, err := c.UpdateUptimeCheck(ctx, m.ID, site.ID, spec, false)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if got.Name != "home page" || got.CheckIntervalSeconds != 60 || got.Enabled || len(got.Places) != 3 {
		t.Errorf("updated: %+v", got)
	}
	if _, err := c.UpdateUptimeCheck(ctx, m.ID, other.ID, spec, true); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("update through another site: err %v, want sql.ErrNoRows", err)
	}
	if deleted, err := c.DeleteUptimeMonitor(ctx, m.ID, other.ID); err != nil || deleted {
		t.Errorf("delete through another site: deleted %v err %v, want false", deleted, err)
	}
	if deleted, err := c.DeleteUptimeMonitor(ctx, m.ID, site.ID); err != nil || !deleted {
		t.Fatalf("delete: deleted %v err %v", deleted, err)
	}
	if deleted, err := c.DeleteUptimeMonitor(ctx, m.ID, site.ID); err != nil || deleted {
		t.Errorf("delete twice: deleted %v err %v, want false", deleted, err)
	}
}

func TestUptimeCheckDueSkipsKindsNotRunnable(t *testing.T) {
	c := testDB(t)
	site := seedSite(t, c, seedOrg(t, c))
	ctx := context.Background()
	page, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("page"), 3)
	if err != nil {
		t.Fatalf("create the page check: %v", err)
	}
	// Phase 2's kinds, as the API writes them: the checker runs them.
	wordSpec := uptimeCheckSpec("word")
	wordSpec.Kind, wordSpec.Config = "keyword", json.RawMessage(`{"word":"Pay now"}`)
	word, err := c.CreateUptimeCheck(ctx, site.ID, wordSpec, 4)
	if err != nil {
		t.Fatalf("create the word check: %v", err)
	}
	apiSpec := uptimeCheckSpec("api")
	apiSpec.Kind, apiSpec.Config = "api", json.RawMessage(`{"contains":"\"status\":\"ok\""}`)
	api, err := c.CreateUptimeCheck(ctx, site.ID, apiSpec, 4)
	if err != nil {
		t.Fatalf("create the API check: %v", err)
	}
	port, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("port"), 4)
	if err != nil {
		t.Fatalf("create the fourth check: %v", err)
	}
	// A domain expiry check (migration 314): never due for a CHECK, its registry is read once a day instead
	// (GetUptimeDomainsDue).
	if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET kind = 'expiry', config = '{"warn":14}' WHERE id = $1`, port.ID); err != nil {
		t.Fatalf("make it a domain expiry check: %v", err)
	}
	due, err := c.GetEnabledMonitorsDueForCheck(ctx)
	if err != nil {
		t.Fatalf("due: %v", err)
	}
	saw := map[string]bool{}
	for _, m := range due {
		saw[m.ID] = true
		if m.ID == word.ID && (m.Kind != "keyword" || !strings.Contains(string(m.Config), "Pay now")) {
			t.Errorf("the word check is due without its settings: kind %q config %s", m.Kind, m.Config)
		}
	}
	if !saw[page.ID] || !saw[word.ID] || !saw[api.ID] || saw[port.ID] {
		t.Errorf("due: page %v keyword %v api %v expiry %v; want every one but the domain expiry check",
			saw[page.ID], saw[word.ID], saw[api.ID], saw[port.ID])
	}
}

func TestUptimeCheckTableRefusesWhatTheAPINeverWrites(t *testing.T) {
	c := testDB(t)
	site := seedSite(t, c, seedOrg(t, c))
	m, err := c.CreateUptimeCheck(context.Background(), site.ID, uptimeCheckSpec("home"), 3)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for name, set := range map[string]string{
		"an unknown kind":  `kind = 'smtp'`,
		"an unknown place": `places = '{sfo}'`,
		"no place":         `places = '{}'`,
		"a list config":    `config = '[]'`,
		// Migration 309: a word on a page and an API check hold their text.
		"a word check without its word":   `kind = 'keyword', config = '{}'`,
		"a word check with an empty word": `kind = 'keyword', config = '{"word":""}'`,
		"a word that is not text":         `kind = 'keyword', config = '{"word":7}'`,
		"a word of 201 characters":        `kind = 'keyword', config = jsonb_build_object('word', repeat('é', 201))`,
		"an API check without its text":   `kind = 'api', config = '{"word":"ok"}'`,
		"an API text of 501 characters":   `kind = 'api', config = jsonb_build_object('contains', repeat('a', 501))`,
		// Migration 311: a port and a DNS check hold their settings.
		"a port check without its port":    `kind = 'port', config = '{}'`,
		"a port of 0":                      `kind = 'port', config = '{"port":0}'`,
		"a port past 65535":                `kind = 'port', config = '{"port":65536}'`,
		"a port that is not a whole one":   `kind = 'port', config = '{"port":5.5}'`,
		"a port written as text":           `kind = 'port', config = '{"port":"587"}'`,
		"a DNS check without its record":   `kind = 'dns', config = '{"points_to":"203.0.113.7"}'`,
		"a DNS check of an unknown record": `kind = 'dns', config = '{"record":"SRV","points_to":"x"}'`,
		"a DNS check pointing nowhere":     `kind = 'dns', config = '{"record":"A","points_to":""}'`,
		// Migration 313: a heartbeat holds its token and its grace, and only a heartbeat holds a token.
		"a heartbeat without its token":  `kind = 'heartbeat', config = '{"grace":900}'`,
		"a heartbeat late by 2 minutes":  `kind = 'heartbeat', config = '{"grace":120}', heartbeat_token = '0123456789abcdef0123456789abcdef'`,
		"a heartbeat with a short token": `kind = 'heartbeat', config = '{"grace":900}', heartbeat_token = 'abc'`,
		"a page check with a token":      `heartbeat_token = 'fedcba9876543210fedcba9876543210'`,
	} {
		if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET `+set+` WHERE id = $1`, m.ID); err == nil {
			t.Errorf("%s: the table accepted it", name)
		}
	}
	// And it takes what the API writes, up to the longest texts (characters, not bytes: 200 of "é" are 400 bytes).
	for name, set := range map[string]string{
		"a word of 200 characters":      `kind = 'keyword', config = jsonb_build_object('word', repeat('é', 200)), heartbeat_token = NULL`,
		"an API text of 500 characters": `kind = 'api', config = jsonb_build_object('contains', repeat('a', 500)), heartbeat_token = NULL`,
		"a port check":                  `kind = 'port', config = '{"port":587}', heartbeat_token = NULL`,
		"a DNS check":                   `kind = 'dns', config = '{"record":"TXT","points_to":"v=DMARC1; p=reject"}', heartbeat_token = NULL`,
		"a heartbeat":                   `kind = 'heartbeat', config = '{"grace":900}', heartbeat_token = '0123456789abcdef0123456789abcdef'`,
		"a page check again":            `kind = 'page', config = '{}', heartbeat_token = NULL`,
	} {
		if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET `+set+` WHERE id = $1`, m.ID); err != nil {
			t.Errorf("%s: the table refused it: %v", name, err)
		}
	}
}

// TestUptimeHeartbeatDueStampAndToken: a heartbeat is due with a ping to record or once overdue (and then once an
// interval), never while fresh; a ping stamps only its own heartbeat; a token is one heartbeat's.
//
// MUST FAIL ON: a heartbeat created a moment ago read as missed; a recorded ping due again; an overdue heartbeat due on
// every tick (a down check every 30 seconds); a token two heartbeats share.
func TestUptimeHeartbeatDueStampAndToken(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	const token = "0123456789abcdef0123456789abcdef"
	heartbeat := func(name, tok string) UptimeCheckSpec {
		spec := uptimeCheckSpec(name)
		tk := tok
		spec.Kind, spec.URL, spec.Config, spec.CheckIntervalSeconds, spec.HeartbeatToken = "heartbeat", "", json.RawMessage(`{"grace":900}`), 3600, &tk
		return spec
	}
	hb, err := c.CreateUptimeCheck(ctx, site.ID, heartbeat("backup", token), 5)
	if err != nil {
		t.Fatalf("create the heartbeat: %v", err)
	}
	if hb.HeartbeatToken == nil || *hb.HeartbeatToken != token || hb.URL != "" {
		t.Fatalf("read back: token %v url %q", hb.HeartbeatToken, hb.URL)
	}
	due := func() bool {
		t.Helper()
		ms, err := c.GetEnabledMonitorsDueForCheck(ctx)
		if err != nil {
			t.Fatalf("due: %v", err)
		}
		for _, m := range ms {
			if m.ID == hb.ID {
				return true
			}
		}
		return false
	}
	set := func(sql string) {
		t.Helper()
		if _, err := c.getDB().Exec(`UPDATE uptime_monitors SET `+sql+` WHERE id = $1`, hb.ID); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	if due() {
		t.Errorf("a heartbeat made a moment ago is due before its first interval")
	}
	if found, err := c.StampHeartbeatPing(ctx, token); err != nil || !found {
		t.Fatalf("stamp: %v %v", found, err)
	}
	if !due() {
		t.Errorf("a ping to record is not due")
	}
	if _, _, err := c.InsertUptimeCheck(ctx, hb.ID, site.ID, "up", "up", nil, nil, nil); err != nil {
		t.Fatalf("record the ping: %v", err)
	}
	if due() {
		t.Errorf("a recorded ping is due again")
	}
	set(`last_ping_at = NOW() - interval '2 hours', last_checked_at = NOW() - interval '2 hours'`)
	if !due() {
		t.Errorf("a heartbeat past its interval and grace is not due")
	}
	set(`last_checked_at = NOW() - interval '10 minutes'`)
	if due() {
		t.Errorf("an overdue heartbeat looked at 10 minutes ago is due again within its interval")
	}
	if found, err := c.StampHeartbeatPing(ctx, "ffffffffffffffffffffffffffffffff"); err != nil || found {
		t.Errorf("an unknown token: %v %v, want nothing stamped", found, err)
	}
	if _, err := c.CreateUptimeCheck(ctx, site.ID, heartbeat("again", token), 5); !errors.Is(err, ErrHeartbeatTokenTaken) {
		t.Errorf("a second heartbeat with the token: %v, want ErrHeartbeatTokenTaken", err)
	}
}
