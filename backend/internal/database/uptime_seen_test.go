package database

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Integration tests for what the checker saw (migration 310, the Uptime module's phase 2): kept under its check, read
// back only through the site and the monitor it belongs to, gone with its check, and the table's own bounds. Self-skip
// without the test database (testDB); CI selects them by the TestUptime prefix in the database baseline.
//
// MUST FAIL ON: a read that does not check the site or the monitor (another site's answer readable by guessing a check
// id); a second write for one check failing the checker's call; the row outliving its check; a body past 2 KB stored.
func TestUptimeCheckSeenKeptScopedAndGone(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	other := seedSite(t, c, seedOrg(t, c))
	m, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("home"), 3)
	if err != nil {
		t.Fatalf("create the check: %v", err)
	}
	second, err := c.CreateUptimeCheck(ctx, site.ID, uptimeCheckSpec("shop"), 3)
	if err != nil {
		t.Fatalf("create the second check: %v", err)
	}
	ms, msg := 120, "unexpected status code: 502 (expected 200)"
	code := 502
	checkID, _, err := c.InsertUptimeCheck(ctx, m.ID, site.ID, "down", "down", &ms, &code, &msg)
	if err != nil || checkID == "" {
		t.Fatalf("insert the check: id %q err %v", checkID, err)
	}

	line, body := "HTTP/1.1 502 Bad Gateway", "<html><title>502 Bad Gateway</title></html>"
	kept := &UptimeCheckSeen{
		Steps:      []UptimeCheckStep{{Step: "dns", Ms: 12}, {Step: "connect", Ms: 28}, {Step: "wait", Ms: 70}, {Step: "download", Ms: 2}},
		StatusLine: &line,
		Headers:    [][2]string{{"content-type", "text/html"}, {"server", "nginx"}},
		Body:       &body,
		BodyCut:    true,
	}
	if err := c.InsertUptimeCheckSeen(ctx, checkID, kept); err != nil {
		t.Fatalf("keep what it saw: %v", err)
	}
	if err := c.InsertUptimeCheckSeen(ctx, checkID, kept); err != nil {
		t.Errorf("a second write for the same check: %v, want nothing changed and no error", err)
	}

	got, err := c.GetUptimeCheckSeen(ctx, site.ID, m.ID, checkID)
	if err != nil || got == nil {
		t.Fatalf("read back: %v %v", got, err)
	}
	if got.CheckID != checkID || !reflect.DeepEqual(got.Steps, kept.Steps) || *got.StatusLine != line ||
		!reflect.DeepEqual(got.Headers, kept.Headers) || *got.Body != body || !got.BodyCut {
		t.Errorf("read back %+v, want %+v", got, kept)
	}
	for name, ask := range map[string][2]string{
		"another site":            {other.ID, m.ID},
		"another of its monitors": {site.ID, second.ID},
	} {
		if got, err := c.GetUptimeCheckSeen(ctx, ask[0], ask[1], checkID); err != nil || got != nil {
			t.Errorf("%s asked for the check: %+v %v, want nothing", name, got, err)
		}
	}

	// A check with no answer keeps its steps alone: the answer's columns read back as nothing.
	noAnswer, _, err := c.InsertUptimeCheck(ctx, m.ID, site.ID, "down", "down", nil, nil, &msg)
	if err != nil {
		t.Fatalf("insert the second check: %v", err)
	}
	if err := c.InsertUptimeCheckSeen(ctx, noAnswer, &UptimeCheckSeen{Steps: []UptimeCheckStep{{Step: "connect", Ms: 3, Failed: true}}}); err != nil {
		t.Fatalf("keep the steps alone: %v", err)
	}
	if got, err := c.GetUptimeCheckSeen(ctx, site.ID, m.ID, noAnswer); err != nil || got == nil || got.StatusLine != nil || got.Headers != nil || got.Body != nil || !got.Steps[0].Failed {
		t.Errorf("steps alone read back %+v %v", got, err)
	}

	// The picture of the page (migration 312): kept on the row, read back, and the pace sees it for the monitor only.
	pic := "data:image/webp;base64,UklGRg=="
	if err := c.SetUptimeCheckPicture(ctx, checkID, pic, 1350, 940); err != nil {
		t.Fatalf("keep the picture: %v", err)
	}
	if got, err := c.GetUptimeCheckSeen(ctx, site.ID, m.ID, checkID); err != nil || got == nil || got.Picture == nil || *got.Picture != pic || *got.PictureWidth != 1350 || *got.PictureHeight != 940 {
		t.Errorf("the picture read back: %+v %v", got, err)
	}
	if taken, err := c.UptimePictureTakenSince(ctx, m.ID, time.Now().Add(-time.Hour)); err != nil || !taken {
		t.Errorf("the pace for the monitor: %v %v, want taken", taken, err)
	}
	if taken, err := c.UptimePictureTakenSince(ctx, second.ID, time.Now().Add(-time.Hour)); err != nil || taken {
		t.Errorf("the pace for another monitor: %v %v, want not taken", taken, err)
	}

	// Gone with its check (the 90-day purge and a site's reset both delete checks).
	if _, err := c.getDB().Exec(`DELETE FROM uptime_checks WHERE id = $1`, checkID); err != nil {
		t.Fatalf("delete the check: %v", err)
	}
	var n int
	if err := c.getDB().QueryRow(`SELECT count(*) FROM uptime_check_seen WHERE check_id = $1`, checkID).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows left for the deleted check: %d %v, want 0", n, err)
	}

	// The table's bounds, which the checker keeps (internal/uptime/seen.go).
	long := strings.Repeat("a", 2049)
	fresh, _, err := c.InsertUptimeCheck(ctx, m.ID, site.ID, "down", "down", nil, nil, &msg)
	if err != nil {
		t.Fatalf("insert the third check: %v", err)
	}
	if err := c.InsertUptimeCheckSeen(ctx, fresh, &UptimeCheckSeen{Steps: []UptimeCheckStep{}, Body: &long}); err == nil {
		t.Errorf("a body of 2049 characters was stored")
	}
	if _, err := c.getDB().Exec(`INSERT INTO uptime_check_seen (check_id, steps) VALUES ($1, '{}')`, fresh); err == nil {
		t.Errorf("steps that are not a list were stored")
	}
}
