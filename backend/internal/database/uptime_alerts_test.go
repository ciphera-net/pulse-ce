package database

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// A check's alerts as the popup saves them (migration 325, the Uptime module's phase 7): who gets its emails and its
// destinations, one of each kind at most, a webhook's signing secret kept across an address change.
//
// MUST FAIL ON: "me" stored without its member; a second destination of one kind; a webhook without a secret; a new
// address that loses the webhook's secret or keeps the old address's failures; a destination switched off that keeps
// its waiting deliveries; a removed destination that stays.
func TestUptimeAlertsWrite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	m := seedUptimeMonitor(t, c, site.ID).ID

	if err := c.WriteUptimeAlerts(ctx, m, "me", nil, nil); err == nil {
		t.Fatal(`"me" without the member who chose it must be refused`)
	}
	if err := c.WriteUptimeAlerts(ctx, m, "pager", nil, nil); err == nil {
		t.Fatal("an unknown email choice must be refused")
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_monitors SET alert_email = 'me', alert_email_user = NULL WHERE id = $1`, m); err == nil {
		t.Fatal(`the table must refuse "me" without a member too`)
	}

	user := "11111111-1111-4111-8111-111111111111"
	err := c.WriteUptimeAlerts(ctx, m, "me", &user, []UptimeAlertTargetWrite{
		{Kind: "slack", Enabled: true, AddressSealed: []byte("slack-1")},
		{Kind: "webhook", Enabled: true, AddressSealed: []byte("hook-1"), SecretSealed: []byte("secret-1")},
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := c.GetUptimeAlertTargets(ctx, m)
	if err != nil || len(got) != 2 || got[0].Kind != "slack" || got[1].Kind != "webhook" {
		t.Fatalf("targets = %+v %v, want slack then webhook", got, err)
	}
	if !bytes.Equal(got[1].SecretSealed, []byte("secret-1")) || got[0].SecretSealed != nil {
		t.Errorf("secrets = %q %q, want none for slack and the webhook's", got[0].SecretSealed, got[1].SecretSealed)
	}
	mon, err := c.GetUptimeMonitorByID(ctx, m, site.ID)
	if err != nil || mon.AlertEmail != "me" || mon.AlertEmailUser == nil || *mon.AlertEmailUser != user {
		t.Fatalf("monitor email = %v %v (%v), want me and the member", mon.AlertEmail, mon.AlertEmailUser, err)
	}

	// A webhook's new address keeps its secret and forgets the old address's failures.
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_alert_targets SET failures = 7, off_reason = 'failed', enabled = false WHERE monitor_id = $1 AND kind = 'webhook'`, m); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{
		{Kind: "webhook", Enabled: true, AddressSealed: []byte("hook-2"), SecretSealed: []byte("secret-2")},
	}); err != nil {
		t.Fatal(err)
	}
	got, _ = c.GetUptimeAlertTargets(ctx, m)
	if w := got[1]; !bytes.Equal(w.AddressSealed, []byte("hook-2")) || !bytes.Equal(w.SecretSealed, []byte("secret-1")) ||
		w.Failures != 0 || w.OffReason != nil || !w.Enabled {
		t.Errorf("webhook after a new address = %+v, want hook-2, secret-1 kept, failures forgotten, on", w)
	}
	if mon, _ := c.GetUptimeMonitorByID(ctx, m, site.ID); mon.AlertEmail != "team" || mon.AlertEmailUser != nil {
		t.Errorf("email = %v %v, want team and no member", mon.AlertEmail, mon.AlertEmailUser)
	}

	// Switched off by its owner: its waiting deliveries are retired, never sent late; its address stays.
	if _, err := c.EnqueueUptimeAlerts(ctx, m, "check.down", "uptime_down:"+m+":1", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{{Kind: "slack", Enabled: false}}); err != nil {
		t.Fatal(err)
	}
	var waiting int
	_ = c.getDB().QueryRowContext(ctx, `SELECT count(*) FROM uptime_alert_deliveries d JOIN uptime_alert_targets t ON t.id = d.target_id
		WHERE t.monitor_id = $1 AND t.kind = 'slack' AND d.state = 'pending'`, m).Scan(&waiting)
	got, _ = c.GetUptimeAlertTargets(ctx, m)
	if waiting != 0 || got[0].Enabled || !bytes.Equal(got[0].AddressSealed, []byte("slack-1")) {
		t.Errorf("slack switched off: %d waiting, %+v; want none waiting, off, its address kept", waiting, got[0])
	}

	// Removed: gone, with its deliveries.
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{{Kind: "slack", Remove: true}}); err != nil {
		t.Fatal(err)
	}
	if got, _ = c.GetUptimeAlertTargets(ctx, m); len(got) != 1 || got[0].Kind != "webhook" {
		t.Errorf("after removing slack: %+v, want the webhook alone", got)
	}
	if _, err := c.getDB().ExecContext(ctx, `INSERT INTO uptime_alert_targets (monitor_id, kind, address_sealed, secret_sealed) VALUES ($1, 'webhook', 'x', 'y')`, m); err == nil {
		t.Error("a second webhook for one check must be refused")
	}
	if _, err := c.getDB().ExecContext(ctx, `INSERT INTO uptime_alert_targets (monitor_id, kind, address_sealed) VALUES ($1, 'discord', 'x')`, m); err != nil {
		t.Errorf("a discord destination without a secret: %v", err)
	}
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{{Kind: "slack", Enabled: true, AddressSealed: []byte("s"), SecretSealed: nil}}); err != nil {
		t.Errorf("a slack destination needs no secret: %v", err)
	}
	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM uptime_alert_targets WHERE monitor_id = $1 AND kind = 'webhook'`, m); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{{Kind: "webhook", Enabled: true, AddressSealed: []byte("h")}}); err == nil {
		t.Error("a new webhook without its signing secret must be refused")
	}
}

// The outbox: one delivery a destination and outage event, claimed by one sender, finished once; the 20th dead one in a
// row switches its destination off.
//
// MUST FAIL ON: a second confirmation writing a second delivery; a destination switched off getting one; a claimed
// delivery claimed again inside its lease; a sent delivery not forgetting the destination's failures; the 20th dead
// delivery leaving the destination on, or its other waiting deliveries waiting; a delivery finished twice.
func TestUptimeAlertsOutbox(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	m := seedUptimeMonitor(t, c, site.ID).ID
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{
		{Kind: "slack", Enabled: true, AddressSealed: []byte("slack")},
		{Kind: "discord", Enabled: false, AddressSealed: []byte("discord")},
	}); err != nil {
		t.Fatal(err)
	}
	key := "uptime_down:" + m + ":100"
	if n, err := c.EnqueueUptimeAlerts(ctx, m, "check.down", key, []byte(`{"check_name":"Home"}`)); err != nil || n != 1 {
		t.Fatalf("enqueue = %d %v, want one (slack; discord is off)", n, err)
	}
	if n, _ := c.EnqueueUptimeAlerts(ctx, m, "check.down", key, []byte(`{}`)); n != 0 {
		t.Errorf("the same outage again wrote %d, want 0", n)
	}
	if _, err := c.EnqueueUptimeAlerts(ctx, m, "check.flap", key, nil); err == nil {
		t.Error("an unknown event must be refused")
	}

	claimed, err := c.ClaimUptimeAlertDeliveries(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v %v, want one", claimed, err)
	}
	d := claimed[0]
	if d.Kind != "slack" || d.MonitorID != m || d.Attempts != 1 || d.Event != "check.down" || d.DedupKey != key ||
		!bytes.Equal(d.AddressSealed, []byte("slack")) || !bytes.Contains(d.Facts, []byte("Home")) {
		t.Errorf("claimed = %+v", d)
	}
	if again, _ := c.ClaimUptimeAlertDeliveries(ctx, 10, time.Minute); len(again) != 0 {
		t.Errorf("claimed again inside its lease: %+v", again)
	}

	// Tried again later: a 503, the next try in five minutes.
	retry := time.Now().Add(5 * time.Minute)
	code := 503
	if off, err := c.FinishUptimeAlertDelivery(ctx, d.ID, UptimeAlertOutcome{RetryAt: &retry, Status: &code, Error: "answered 503"}); err != nil || off {
		t.Fatalf("retry = %v %v", off, err)
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_alert_deliveries SET next_attempt_at = now() WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}
	if again, _ := c.ClaimUptimeAlertDeliveries(ctx, 10, time.Minute); len(again) != 1 || again[0].Attempts != 2 {
		t.Fatalf("the retry, once due: %+v, want it with its second attempt", again)
	}
	// Sent: the destination's failures forgotten, when noted.
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_alert_targets SET failures = 5 WHERE monitor_id = $1`, m); err != nil {
		t.Fatal(err)
	}
	ok := 200
	if off, err := c.FinishUptimeAlertDelivery(ctx, d.ID, UptimeAlertOutcome{Sent: true, Status: &ok}); err != nil || off {
		t.Fatalf("sent = %v %v", off, err)
	}
	targets, _ := c.GetUptimeAlertTargets(ctx, m)
	if s := targets[0]; s.Failures != 0 || s.LastSentAt == nil || s.LastStatus == nil || *s.LastStatus != 200 {
		t.Errorf("slack after a send = %+v, want failures 0, sent now, 200", s)
	}
	// Finished twice: the second is a no-op, not an error.
	if off, err := c.FinishUptimeAlertDelivery(ctx, d.ID, UptimeAlertOutcome{}); err != nil || off {
		t.Errorf("a finished delivery finished again: %v %v", off, err)
	}

	// The 20th dead delivery in a row switches the destination off and retires what still waits.
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_alert_targets SET failures = 19 WHERE monitor_id = $1 AND kind = 'slack'`, m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"uptime_down:" + m + ":200", "uptime_recovered:" + m + ":200"} {
		if _, err := c.EnqueueUptimeAlerts(ctx, m, "check.down", k, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	two, _ := c.ClaimUptimeAlertDeliveries(ctx, 1, time.Minute)
	if len(two) != 1 {
		t.Fatalf("claim one of two: %+v", two)
	}
	notFound := 404
	off, err := c.FinishUptimeAlertDelivery(ctx, two[0].ID, UptimeAlertOutcome{Status: &notFound, Error: "answered 404"})
	if err != nil || !off {
		t.Fatalf("the 20th dead delivery: switched off %v (%v), want true", off, err)
	}
	targets, _ = c.GetUptimeAlertTargets(ctx, m)
	if s := targets[0]; s.Enabled || s.OffReason == nil || *s.OffReason != "failed" || s.Failures != 20 || s.LastStatus == nil || *s.LastStatus != 404 {
		t.Errorf("slack after 20 = %+v, want off for failures, 20, last 404", s)
	}
	var waiting int
	_ = c.getDB().QueryRowContext(ctx, `SELECT count(*) FROM uptime_alert_deliveries d JOIN uptime_alert_targets t ON t.id = d.target_id
		WHERE t.monitor_id = $1 AND d.state = 'pending'`, m).Scan(&waiting)
	if waiting != 0 {
		t.Errorf("%d deliveries still wait for a destination switched off", waiting)
	}
	if n, _ := c.EnqueueUptimeAlerts(ctx, m, "check.down", "uptime_down:"+m+":300", []byte(`{}`)); n != 0 {
		t.Errorf("a switched-off destination got %d new deliveries", n)
	}
	offs, err := c.GetUptimeAlertsOff(ctx, site.ID)
	if err != nil || len(offs[m]) != 1 || offs[m][0] != "slack" {
		t.Errorf("alerts off = %v %v, want slack for the check", offs, err)
	}

	// Turned on again by an edit (R47's line): Pulse's switch-off and the failures forgotten.
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{{Kind: "slack", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	targets, _ = c.GetUptimeAlertTargets(ctx, m)
	if s := targets[0]; !s.Enabled || s.OffReason != nil || s.Failures != 0 {
		t.Errorf("slack turned on again = %+v, want on, no reason, failures 0", s)
	}
}

// Deliveries that waited too long are dropped unsent and not counted against their destination; old finished ones
// are forgotten.
//
// MUST FAIL ON: an expired delivery counted as a failure; a waiting one younger than the cut expired; a pending one
// pruned; a recent finished one pruned.
func TestUptimeAlertsExpireAndPrune(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	m := seedUptimeMonitor(t, c, site.ID).ID
	if err := c.WriteUptimeAlerts(ctx, m, "team", nil, []UptimeAlertTargetWrite{{Kind: "slack", Enabled: true, AddressSealed: []byte("s")}}); err != nil {
		t.Fatal(err)
	}
	for i, age := range []string{"13 hours", "1 hour", "31 days"} {
		k := "uptime_down:" + m + ":" + string(rune('a'+i))
		if _, err := c.EnqueueUptimeAlerts(ctx, m, "check.down", k, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_alert_deliveries SET created_at = now() - $2::interval WHERE dedup_key = $1`, k, age); err != nil {
			t.Fatal(err)
		}
	}
	// The 31-day-old one was sent long ago.
	if _, err := c.getDB().ExecContext(ctx, `UPDATE uptime_alert_deliveries SET state = 'sent' WHERE dedup_key = $1`, "uptime_down:"+m+":c"); err != nil {
		t.Fatal(err)
	}
	if n, err := c.ExpireUptimeAlertDeliveries(ctx, time.Now().Add(-12*time.Hour)); err != nil || n != 1 {
		t.Fatalf("expired %d (%v), want the 13-hour-old one", n, err)
	}
	targets, _ := c.GetUptimeAlertTargets(ctx, m)
	if targets[0].Failures != 0 {
		t.Errorf("an expired delivery counted %d failures", targets[0].Failures)
	}
	if n, err := c.PruneUptimeAlertDeliveries(ctx, time.Now().Add(-30*24*time.Hour)); err != nil || n != 1 {
		t.Errorf("pruned %d (%v), want the 31-day-old sent one", n, err)
	}
	var left int
	_ = c.getDB().QueryRowContext(ctx, `SELECT count(*) FROM uptime_alert_deliveries d JOIN uptime_alert_targets t ON t.id = d.target_id WHERE t.monitor_id = $1`, m).Scan(&left)
	if left != 2 {
		t.Errorf("%d deliveries left, want the expired one and the waiting one", left)
	}
}

// The notice read carries what a check's alerts need, in its one statement: the site's id and time zone, the check's
// name, kind and settings, and who gets its emails.
//
// MUST FAIL ON: any of them missing; the site's own zone not read (a new site's is UTC, its column's default).
func TestUptimeAlertsNoticeSite(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	m := seedUptimeMonitor(t, c, site.ID).ID
	user := "22222222-2222-4222-8222-222222222222"
	if err := c.WriteUptimeAlerts(ctx, m, "me", &user, nil); err != nil {
		t.Fatal(err)
	}
	n, err := c.UptimeNoticeSiteOf(ctx, m)
	if err != nil || n == nil {
		t.Fatalf("notice = %v %v", n, err)
	}
	if n.SiteID != site.ID || n.Timezone != "UTC" || n.MonitorName != "test-monitor" || n.MonitorKind != "page" ||
		len(n.MonitorConfig) == 0 || n.AlertEmail != "me" || n.AlertEmailUser == nil || *n.AlertEmailUser != user {
		t.Errorf("notice = %+v", n)
	}
	if _, err := c.getDB().ExecContext(ctx, `UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := c.UptimeNoticeSiteOf(ctx, m); n.Timezone != "Europe/Brussels" {
		t.Errorf("timezone = %q, want the site's", n.Timezone)
	}
}
