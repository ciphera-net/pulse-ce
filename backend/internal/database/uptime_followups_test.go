package database

import (
	"context"
	"testing"
	"time"
)

// The journeys' next steps (copy round 8, migration 258): the open outage the still-down email re-checks, and the
// certificate steps' watermarks. Self-skip without TEST_DATABASE_URL; selected in CI by the baseline's TestUptime.

// MUST FAIL ON: a "couldn't check" episode, a closed one, a disabled monitor or a deleted site answered as an open
// outage, or the outage's start, site, domain or workspace read wrong.
func TestUptimeOpenIncidentForStillDown(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	if inc, err := c.GetOpenUptimeIncident(ctx, m.ID); err != nil || inc != nil {
		t.Fatalf("no episode: %+v %v, want nil", inc, err)
	}
	start := time.Now().UTC().Add(-25 * time.Hour).Truncate(time.Microsecond)
	code, msg := 503, "request failed"
	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, start, "inconclusive", &code, &msg); err != nil {
		t.Fatal(err)
	}
	if inc, err := c.GetOpenUptimeIncident(ctx, m.ID); err != nil || inc != nil {
		t.Errorf("a couldn't-check episode (no down email to follow): %+v %v, want nil", inc, err)
	}
	// The outage is confirmed a minute later: its own episode, from that minute (23-11-2026). Before, the open
	// episode was upgraded in place and the outage dated back to where the trouble of another kind began.
	downAt := start.Add(time.Minute)
	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, downAt, "down", &code, &msg); err != nil {
		t.Fatal(err)
	}
	inc, err := c.GetOpenUptimeIncident(ctx, m.ID)
	if err != nil || inc == nil {
		t.Fatalf("an open down episode: %+v %v", inc, err)
	}
	domain := "test-" + site.ID + ".example.com" // seedSite's domain (its returned struct carries only the id)
	if inc.MonitorID != m.ID || inc.SiteID != site.ID || inc.Domain != domain || inc.OrganizationID != org ||
		!inc.StartedAt.Equal(downAt) {
		t.Errorf("open episode = %+v, want monitor %s, site %s, %s, org %s, started %s (where the outage was confirmed)",
			inc, m.ID, site.ID, domain, org, downAt)
	}

	for name, sql := range map[string][2]string{
		"a disabled monitor": {`UPDATE uptime_monitors SET enabled = false WHERE id = $1`, `UPDATE uptime_monitors SET enabled = true WHERE id = $1`},
		"a deleted site": {`UPDATE sites SET deleted_at = NOW() WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`,
			`UPDATE sites SET deleted_at = NULL WHERE id = (SELECT site_id FROM uptime_monitors WHERE id = $1)`},
	} {
		if _, err := c.getDB().Exec(sql[0], m.ID); err != nil {
			t.Fatal(err)
		}
		if inc, err := c.GetOpenUptimeIncident(ctx, m.ID); err != nil || inc != nil {
			t.Errorf("%s: %+v %v, want nil", name, inc, err)
		}
		if _, err := c.getDB().Exec(sql[1], m.ID); err != nil {
			t.Fatal(err)
		}
	}
	if inc, err := c.GetOpenUptimeIncident(ctx, m.ID); err != nil || inc == nil {
		t.Fatalf("restored: %+v %v, want the episode again", inc, err)
	}
	if _, err := c.CloseUptimeIncident(ctx, m.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if inc, err := c.GetOpenUptimeIncident(ctx, m.ID); err != nil || inc != nil {
		t.Errorf("recovered (episode closed): %+v %v, want nil", inc, err)
	}
}

// MUST FAIL ON: a watermark written to the wrong column, or a column the monitor scan does not read back.
func TestUptimeTLSFollowUpWatermarks(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	m := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	notAfter := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	if err := c.MarkTLSExpirySoonNotified(ctx, m.ID, notAfter); err != nil {
		t.Fatal(err)
	}
	if err := c.MarkTLSExpiredNotified(ctx, m.ID, notAfter.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetUptimeMonitorByID(ctx, m.ID, site.ID)
	if err != nil || got == nil {
		t.Fatalf("read back: %+v %v", got, err)
	}
	if got.TLSExpirySoonNotifiedFor == nil || !got.TLSExpirySoonNotifiedFor.Equal(notAfter) {
		t.Errorf("3-day watermark = %v, want %s", got.TLSExpirySoonNotifiedFor, notAfter)
	}
	if got.TLSExpiredNotifiedFor == nil || !got.TLSExpiredNotifiedFor.Equal(notAfter.Add(time.Hour)) {
		t.Errorf("expired watermark = %v, want %s", got.TLSExpiredNotifiedFor, notAfter.Add(time.Hour))
	}
	if got.TLSExpiryNotifiedFor != nil {
		t.Errorf("14-day watermark = %v, want untouched (nil)", got.TLSExpiryNotifiedFor)
	}
}
