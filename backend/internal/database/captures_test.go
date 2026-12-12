package database

import (
	"context"
	"testing"
	"time"
)

// Integration tests for site_captures (migration 149) — the scroll-depth
// card's imagery decoupled from the Performance instrument. Self-skip without
// TEST_DATABASE_URL (same contract as testDB). These MUST be listed in
// .woodpecker/test.yml's anchored -run allowlist or CI never runs them —
// verified by ./scripts/check-ci-test-selection.sh.

func TestSiteCaptureOKReplacesInPlace(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })

	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "desktop", "data:image/webp;base64,OLD", 1350, 6000, CaptureSourceSweep); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "desktop", "data:image/webp;base64,NEW", 1350, 6638, CaptureSourcePerformanceCheck); err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	var n int
	if err := c.getDB().QueryRow(`SELECT COUNT(*) FROM site_captures WHERE site_id = $1`, site.ID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("replace in place: want 1 row, got %d", n)
	}

	got, err := c.GetSiteCapture(ctx, site.ID, "desktop")
	if err != nil || got == nil {
		t.Fatalf("get: %v (row=%v)", err, got)
	}
	if got.Screenshot == nil || *got.Screenshot != "data:image/webp;base64,NEW" {
		t.Fatalf("newest artifact must win, got %v", got.Screenshot)
	}
	if got.Source != CaptureSourcePerformanceCheck {
		t.Fatalf("source must follow the newest writer, got %q", got.Source)
	}
	if got.LastError != nil {
		t.Fatalf("successful upsert must clear last_error, got %v", *got.LastError)
	}
}

func TestSiteCaptureFailureKeepsLastGoodImage(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })

	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "desktop", "data:image/webp;base64,GOOD", 1350, 6638, CaptureSourceSweep); err != nil {
		t.Fatalf("upsert ok: %v", err)
	}
	if err := c.RecordSiteCaptureFailure(ctx, site.ID, "desktop", "render timed out", CaptureSourceSweep); err != nil {
		t.Fatalf("record failure: %v", err)
	}

	got, err := c.GetSiteCapture(ctx, site.ID, "desktop")
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	// The ARTIFACT survives the failed attempt…
	if got.Status != "ok" || got.Screenshot == nil || *got.Screenshot != "data:image/webp;base64,GOOD" {
		t.Fatalf("a failure must not clobber the last good image; got status=%q screenshot=%v", got.Status, got.Screenshot)
	}
	// …while the ATTEMPT state records it (that is what schedules the backoff).
	if got.LastError == nil || *got.LastError != "render timed out" {
		t.Fatalf("failure must be recorded on last_error, got %v", got.LastError)
	}

	// The card still gets the image.
	p, err := c.GetLatestPagePreview(ctx, site.ID)
	if err != nil || p == nil || p.Screenshot != "data:image/webp;base64,GOOD" {
		t.Fatalf("page preview must keep serving the last good image, got %v (err %v)", p, err)
	}
}

func TestSiteCaptureFailureWithoutImageIsHonestError(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })

	if err := c.RecordSiteCaptureFailure(ctx, site.ID, "desktop", "dns lookup failed", CaptureSourceSweep); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	got, err := c.GetSiteCapture(ctx, site.ID, "desktop")
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != "error" || got.Screenshot != nil {
		t.Fatalf("no prior image → honest error row, got status=%q screenshot=%v", got.Status, got.Screenshot)
	}

	// Absence is a state: the card falls back, no error.
	p, err := c.GetLatestPagePreview(ctx, site.ID)
	if err != nil || p != nil {
		t.Fatalf("no usable capture → nil preview, nil error; got %v / %v", p, err)
	}
}

func TestGetLatestPagePreviewPrefersDesktop(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })

	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "desktop", "data:image/webp;base64,DESKTOP", 1350, 6638, CaptureSourceSweep); err != nil {
		t.Fatalf("desktop: %v", err)
	}
	// Mobile arrives LATER — desktop must still win (wider capture, the
	// sheets are landscape crops).
	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "mobile", "data:image/webp;base64,MOBILE", 412, 9900, CaptureSourcePerformanceCheck); err != nil {
		t.Fatalf("mobile: %v", err)
	}

	p, err := c.GetLatestPagePreview(ctx, site.ID)
	if err != nil || p == nil {
		t.Fatalf("get: %v", err)
	}
	if p.Strategy != "desktop" || p.Screenshot != "data:image/webp;base64,DESKTOP" {
		t.Fatalf("desktop preferred over recency, got strategy=%q", p.Strategy)
	}
}

func TestDueCaptureSitesLevelTriggered(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	// seedSite's created_at defaults to now(), so the site is "active" via the
	// recently-created arm without needing daily_stats.
	site := seedSite(t, c, seedOrg(t, c))
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })

	now := time.Now()
	fresh := now.Add(-23 * time.Hour)
	retry := now.Add(-6 * time.Hour)

	isDue := func() bool {
		t.Helper()
		due, err := c.GetDueCaptureSites(ctx, fresh, retry, 1000)
		if err != nil {
			t.Fatalf("due query: %v", err)
		}
		for _, d := range due {
			if d.SiteID == site.ID {
				return true
			}
		}
		return false
	}

	// No capture at all → due (the bootstrap case).
	if !isDue() {
		t.Fatal("a site with no capture must be due")
	}

	// Fresh successful attempt → not due.
	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "desktop", "data:image/webp;base64,X", 1350, 6638, CaptureSourceSweep); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if isDue() {
		t.Fatal("a freshly captured site must not be due")
	}

	// Age the attempt past the daily cadence → due again.
	if _, err := c.getDB().Exec(`UPDATE site_captures SET last_attempt_at = now() - interval '24 hours' WHERE site_id = $1`, site.ID); err != nil {
		t.Fatalf("age: %v", err)
	}
	if !isDue() {
		t.Fatal("a stale capture must be due")
	}

	// A failed attempt just now → backoff (not due), even though the ok
	// artifact itself is stale.
	if err := c.RecordSiteCaptureFailure(ctx, site.ID, "desktop", "boom", CaptureSourceSweep); err != nil {
		t.Fatalf("failure: %v", err)
	}
	if isDue() {
		t.Fatal("a recently failed site must back off")
	}

	// Age the failed attempt past the retry window → due again.
	if _, err := c.getDB().Exec(`UPDATE site_captures SET last_attempt_at = now() - interval '7 hours' WHERE site_id = $1`, site.ID); err != nil {
		t.Fatalf("age failure: %v", err)
	}
	if !isDue() {
		t.Fatal("an aged-out failure must be retried")
	}
}

// TestCaptureActivityArmReadsLastEventAt pins the sweep's "active" arm for a site past its
// new-site week: active iff sites.last_event_at is within 30 days (D2, PULSE-236 — it read a
// daily_stats row before). Due and stale-count use the same arm, so both are checked.
// MUTATION CHECK: restore the daily_stats EXISTS arm and the recent-event cases go red (this test
// writes no daily_stats row).
func TestCaptureActivityArmReadsLastEventAt(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })
	now := time.Now()

	set := func(lastEvent string) {
		t.Helper()
		if _, err := c.getDB().Exec(`UPDATE sites SET created_at = now() - interval '60 days', last_event_at = `+lastEvent+` WHERE id = $1`, site.ID); err != nil {
			t.Fatalf("set activity: %v", err)
		}
	}
	isDue := func() bool {
		t.Helper()
		due, err := c.GetDueCaptureSites(ctx, now.Add(-23*time.Hour), now.Add(-6*time.Hour), 1000)
		if err != nil {
			t.Fatalf("due query: %v", err)
		}
		for _, d := range due {
			if d.SiteID == site.ID {
				return true
			}
		}
		return false
	}
	stale := func() int {
		t.Helper()
		n, err := c.CountStaleActiveCaptures(ctx, now.Add(-23*time.Hour))
		if err != nil {
			t.Fatalf("stale count: %v", err)
		}
		return n.Stale + n.SiteCertFault
	}

	set("NULL")
	base := stale()
	if isDue() {
		t.Fatal("a 60-day-old site that never sent an event must not be due")
	}
	set("now() - interval '2 days'")
	if !isDue() {
		t.Fatal("a site with an event 2 days ago must be due (no capture yet)")
	}
	if got := stale(); got != base+1 {
		t.Fatalf("stale count with a recent event = %d, want %d (this site counted)", got, base+1)
	}
	set("now() - interval '40 days'")
	if isDue() {
		t.Fatal("a site whose last event is 40 days old must not be due")
	}
	if got := stale(); got != base {
		t.Fatalf("stale count with an old event = %d, want %d", got, base)
	}
}

// * INFRA-75: a site whose OWN certificate is wrong for it is stale, but it is the
// * customer's fault and must not page the operator. Our-side failures — a trust
// * store the runner cannot use, DNS, a timeout — must still count as stale.
// * Measured as DELTAS against a baseline: the count is estate-wide and other
// * tests' sites are in the same database.
func TestSiteCaptureStaleCountSeparatesTheSitesOwnCertificateFaults(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c)) // created now() → active via the new-site arm
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })
	cutoff := time.Now().Add(-48 * time.Hour)

	count := func() StaleCaptureCounts {
		t.Helper()
		n, err := c.CountStaleActiveCaptures(ctx, cutoff)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	// A fresh success is in neither count — the baseline.
	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "desktop", "data:image/webp;base64,X", 1350, 6638, CaptureSourceSweep); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	base := count()

	for _, tc := range []struct {
		errText                               string
		stale, sitecrt, refused, paint, never int
	}{
		{"capture: runner returned 502: capture: navigation failed: net::ERR_CERT_COMMON_NAME_INVALID", 0, 1, 0, 0, 0},
		{"capture: runner returned 502: capture: navigation failed: net::ERR_CERT_DATE_INVALID", 0, 1, 0, 0, 0},
		// INFRA-143: the site rendered and answered with an HTTP error — its choice.
		// The exact text ShouldRejectCapture writes.
		{"capture rejected: the page answered HTTP 403 — an error page or a bot wall renders fine and would otherwise be stored as the customer's site", 0, 0, 1, 0, 0},
		{"capture rejected: the page answered HTTP 520 — an error page or a bot wall renders fine and would otherwise be stored as the customer's site", 0, 0, 1, 0, 0},
		// 27-11-2026: the site rendered with HTTP 200 and the paint guard refused it:
		// its sections stay transparent until scrolled into view. The exact text
		// ShouldRejectCapture writes.
		{"capture rejected: 13 of 18 bands that should hold content painted nothing (72%, longest run 1200px starting at 1000px) — the page rendered but did not paint", 0, 0, 0, 1, 0},
		// ours, not theirs: a trust store the runner cannot use, DNS, a plain timeout,
		// and a runner that answered US with an HTTP error (no page status at all)
		{"capture: runner returned 502: capture: navigation failed: net::ERR_CERT_AUTHORITY_INVALID", 1, 0, 0, 0, 0},
		{"capture: runner returned 502: capture: navigation failed: net::ERR_NAME_NOT_RESOLVED", 1, 0, 0, 0, 0},
		{"capture: runner timed out", 1, 0, 0, 0, 0},
		// 01-12-2026: this site HAS rendered (the baseline success above), so its
		// ENOTFOUND is what our DNS breaking looks like and it still pages. Only a
		// domain that never resolved for us is taken out (the next test).
		{"capture: runner returned 400: dns lookup failed for example.invalid: ENOTFOUND", 1, 0, 0, 0, 0},
	} {
		if err := c.RecordSiteCaptureFailure(ctx, site.ID, "desktop", tc.errText, CaptureSourceSweep); err != nil {
			t.Fatalf("failure: %v", err)
		}
		// Age the last success out of the window so the site is stale at all.
		if _, err := c.getDB().Exec(`UPDATE site_captures SET last_attempt_at = now() - interval '72 hours' WHERE site_id = $1`, site.ID); err != nil {
			t.Fatalf("age: %v", err)
		}
		got := count()
		if got.Stale-base.Stale != tc.stale || got.SiteCertFault-base.SiteCertFault != tc.sitecrt ||
			got.SiteRefused-base.SiteRefused != tc.refused || got.SitePaintRefused-base.SitePaintRefused != tc.paint ||
			got.SiteNeverResolved-base.SiteNeverResolved != tc.never {
			t.Errorf("%q: stale +%d cert +%d refused +%d paint +%d never +%d, want +%d / +%d / +%d / +%d / +%d", tc.errText,
				got.Stale-base.Stale, got.SiteCertFault-base.SiteCertFault, got.SiteRefused-base.SiteRefused,
				got.SitePaintRefused-base.SitePaintRefused, got.SiteNeverResolved-base.SiteNeverResolved,
				tc.stale, tc.sitecrt, tc.refused, tc.paint, tc.never)
		}
	}
}

// * 01-12-2026: a site whose domain has NEVER resolved for us since it was added (no
// * good capture ever, latest failure the runner's ENOTFOUND) is nothing our side can
// * fix, and not a page. A temporary DNS failure (EAI_AGAIN) on the same site still pages, and
// * once the site has rendered, its ENOTFOUND pages again: that is what our DNS
// * breaking looks like (INFRA-75). Measured as deltas: the count is estate-wide.
// * MUTATION CHECK: drop `c.status <> 'ok'` from siteNeverResolvedSQL and the last
// * step goes red; drop the ENOTFOUND match and the EAI_AGAIN baseline goes red.
func TestSiteCaptureStaleCountSeparatesADomainThatNeverResolved(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c)) // created now() → active via the new-site arm, never captured
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })
	cutoff := time.Now().Add(-48 * time.Hour)

	record := func(errText string) StaleCaptureCounts {
		t.Helper()
		if err := c.RecordSiteCaptureFailure(ctx, site.ID, "desktop", errText, CaptureSourceSweep); err != nil {
			t.Fatalf("failure: %v", err)
		}
		n, err := c.CountStaleActiveCaptures(ctx, cutoff)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	const temporary = "capture: runner returned 400: dns lookup failed for example.invalid: EAI_AGAIN"
	const noAddress = "capture: runner returned 400: dns lookup failed for example.invalid: ENOTFOUND"

	// A temporary DNS failure on a site that never rendered pages: the baseline.
	base := record(temporary)

	// The same site's domain answering ENOTFOUND: no address, not a page.
	if got := record(noAddress); got.Stale-base.Stale != -1 || got.SiteNeverResolved-base.SiteNeverResolved != 1 {
		t.Errorf("never-rendered ENOTFOUND: stale %+d never %+d, want -1 / +1", got.Stale-base.Stale, got.SiteNeverResolved-base.SiteNeverResolved)
	}

	// Back to a temporary failure: it pages again.
	if got := record(temporary); got.Stale != base.Stale || got.SiteNeverResolved != base.SiteNeverResolved {
		t.Errorf("EAI_AGAIN after ENOTFOUND: stale %+d never %+d, want 0 / 0", got.Stale-base.Stale, got.SiteNeverResolved-base.SiteNeverResolved)
	}

	// Once the site has rendered, ENOTFOUND is what our DNS breaking looks like: it pages.
	if err := c.UpsertSiteCaptureOK(ctx, site.ID, "desktop", "data:image/webp;base64,X", 1350, 6638, CaptureSourceSweep); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got := record(noAddress); got.Stale != base.Stale || got.SiteNeverResolved != base.SiteNeverResolved {
		t.Errorf("rendered-before ENOTFOUND: stale %+d never %+d, want 0 / 0 (it pages)", got.Stale-base.Stale, got.SiteNeverResolved-base.SiteNeverResolved)
	}
}

// * INFRA-143: a DELETED site is neither swept nor counted. Until 07-10-2026 both
// * queries lacked the filter, so the sweep kept rendering a deleted site's domain
// * and its failures kept PulseStaleSiteCaptures firing.
// * MUTATION CHECK: drop `s.deleted_at IS NULL` from either query and its half goes red.
func TestSiteCaptureSkipsDeletedSites(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c)) // created now() → active via the new-site arm
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM site_captures WHERE site_id = $1`, site.ID) })
	now := time.Now()

	isDue := func() bool {
		t.Helper()
		due, err := c.GetDueCaptureSites(ctx, now.Add(-23*time.Hour), now.Add(-6*time.Hour), 100000)
		if err != nil {
			t.Fatalf("due query: %v", err)
		}
		for _, d := range due {
			if d.SiteID == site.ID {
				return true
			}
		}
		return false
	}
	total := func() int {
		t.Helper()
		n, err := c.CountStaleActiveCaptures(ctx, now.Add(-48*time.Hour))
		if err != nil {
			t.Fatalf("stale count: %v", err)
		}
		return n.Stale + n.SiteCertFault + n.SiteRefused + n.SitePaintRefused
	}

	// A live site that has never captured is due and counted stale.
	if !isDue() {
		t.Fatal("a live site with no capture must be due")
	}
	live := total()

	if _, err := c.getDB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if isDue() {
		t.Fatal("a deleted site must never be due for a capture")
	}
	if got := total(); got != live-1 {
		t.Fatalf("stale count after deleting the site = %d, want %d", got, live-1)
	}
}
