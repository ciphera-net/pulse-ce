package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// * site_captures is the first-class home for a site's full-page capture,
// * decoupled from the Performance instrument (decision 19-08-2026).
// * One CURRENT row per (site, strategy), replaced in place. The row separates
// * ARTIFACT state (status/screenshot/captured_at — the newest usable image)
// * from ATTEMPT state (last_attempt_at/last_error — what scheduling reads),
// * so a failed render never clobbers the last good image and a failing domain
// * still backs off instead of being retried every tick.

const (
	CaptureSourceSweep            = "sweep"
	CaptureSourcePerformanceCheck = "performance_check"
)

// * sqlExecer is what a statement runs on: the pool, or a transaction (whileSiteHasAddress).
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// * UpsertSiteCaptureOK stores a successful capture: the artifact replaces
// * whatever the row held, and the attempt state records the success.
// *
// * 🔴 For a capture that was RENDERED from a site's address, use StoreSiteCaptureOf: this one writes whatever the
// * site's address is by now. It is for the demo site's generator, whose site is never changed.
func (c *Client) UpsertSiteCaptureOK(ctx context.Context, siteID, strategy, screenshot string, width, height int, source string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return upsertSiteCaptureOK(ctx, c.getDB(), siteID, strategy, screenshot, width, height, source)
}

// * StoreSiteCaptureOf is UpsertSiteCaptureOK for a capture of the page at host, stored only while the site still
// * has that address. ErrSiteAddressChanged when it has another by now: the picture shows an address the site left,
// * and nothing is written (whileSiteHasAddress says why the statement itself must ask).
func (c *Client) StoreSiteCaptureOf(ctx context.Context, siteID, host, strategy, screenshot string, width, height int, source string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.whileSiteHasAddress(ctx, siteID, host, func(tx *sql.Tx) error {
		return upsertSiteCaptureOK(ctx, tx, siteID, strategy, screenshot, width, height, source)
	})
}

func upsertSiteCaptureOK(ctx context.Context, db sqlExecer, siteID, strategy, screenshot string, width, height int, source string) error {
	query := `
		INSERT INTO site_captures
			(site_id, strategy, status, screenshot, width, height, error, source, captured_at, last_attempt_at, last_error)
		VALUES ($1, $2, 'ok', $3, $4, $5, NULL, $6, now(), now(), NULL)
		ON CONFLICT (site_id, strategy) DO UPDATE SET
			status = 'ok',
			screenshot = EXCLUDED.screenshot,
			width = EXCLUDED.width,
			height = EXCLUDED.height,
			error = NULL,
			source = EXCLUDED.source,
			captured_at = now(),
			last_attempt_at = now(),
			last_error = NULL
	`
	if _, err := db.ExecContext(ctx, query, siteID, strategy, screenshot, width, height, source); err != nil {
		return fmt.Errorf("upsert site capture: %w", err)
	}
	return nil
}

// * RecordSiteCaptureFailure records a failed attempt. The attempt state always
// * advances (that is what schedules the backoff); the ARTIFACT only becomes an
// * error row when there has never been a good image — an existing ok capture
// * is kept, because a stale real image beats rails for a site that rendered
// * fine yesterday.
func (c *Client) RecordSiteCaptureFailure(ctx context.Context, siteID, strategy, errText, source string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return recordSiteCaptureFailure(ctx, c.getDB(), siteID, strategy, errText, source)
}

// * RecordSiteCaptureFailureOf is RecordSiteCaptureFailure for a failed render of the page at host, recorded only
// * while the site still has that address (ErrSiteAddressChanged otherwise). A failure to render the address a site
// * left says nothing about the one it has now, and must not start that one's backoff.
func (c *Client) RecordSiteCaptureFailureOf(ctx context.Context, siteID, host, strategy, errText, source string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.whileSiteHasAddress(ctx, siteID, host, func(tx *sql.Tx) error {
		return recordSiteCaptureFailure(ctx, tx, siteID, strategy, errText, source)
	})
}

func recordSiteCaptureFailure(ctx context.Context, db sqlExecer, siteID, strategy, errText, source string) error {
	query := `
		INSERT INTO site_captures
			(site_id, strategy, status, screenshot, width, height, error, source, captured_at, last_attempt_at, last_error)
		VALUES ($1, $2, 'error', NULL, NULL, NULL, $3, $4, now(), now(), $3)
		ON CONFLICT (site_id, strategy) DO UPDATE SET
			last_attempt_at = now(),
			last_error = EXCLUDED.last_error,
			status = CASE WHEN site_captures.status = 'ok' THEN 'ok' ELSE 'error' END,
			error = CASE WHEN site_captures.status = 'ok' THEN site_captures.error ELSE EXCLUDED.error END,
			source = CASE WHEN site_captures.status = 'ok' THEN site_captures.source ELSE EXCLUDED.source END,
			captured_at = CASE WHEN site_captures.status = 'ok' THEN site_captures.captured_at ELSE now() END
	`
	if _, err := db.ExecContext(ctx, query, siteID, strategy, errText, source); err != nil {
		return fmt.Errorf("record site capture failure: %w", err)
	}
	return nil
}

// * DueCaptureSite is one site the capture sweep should render now.
type DueCaptureSite struct {
	SiteID string
	Domain string
}

// * GetDueCaptureSites returns active sites due for a desktop capture.
// *
// * "Active" = the site received an event in the last 30 days (sites.last_event_at,
// * written on every event-buffer flush — it replaced a daily_stats lookup when that
// * table was retired, D2/PULSE-236), or was created in the last 7 (a brand-new site
// * should have its image ready when its first scroll data arrives). "Due" is level-triggered from attempt state: due
// * unless the last attempt SUCCEEDED after freshCutoff (daily cadence) or
// * FAILED after retryCutoff (failure backoff — a dead domain is retried a few
// * times a day, not every tick). A DELETED site is never due: until 07-10-2026
// * the sweep kept rendering a deleted site's domain every few hours (INFRA-143).
// * 🔴 The demo site is never due either: it is a synthetic site whose capture the demo generator
// * writes, and rendering its .example domain (which resolves nowhere) would record a failed
// * attempt on it, which CountStaleActiveCaptures then reads as stale.
// * (an internal note §5b, E8)
func (c *Client) GetDueCaptureSites(ctx context.Context, freshCutoff, retryCutoff time.Time, limit int) ([]DueCaptureSite, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT s.id, s.domain
		FROM sites s
		WHERE s.deleted_at IS NULL
		AND NOT s.is_demo
		AND (
			s.last_event_at > now() - interval '30 days'
			OR s.created_at > now() - interval '7 days'
		)
		AND NOT EXISTS (
			SELECT 1 FROM site_captures c
			WHERE c.site_id = s.id AND c.strategy = 'desktop'
			  AND (
				(c.last_error IS NULL AND c.last_attempt_at > $1)
				OR (c.last_error IS NOT NULL AND c.last_attempt_at > $2)
			  )
		)
		ORDER BY s.created_at
		LIMIT $3
	`
	rows, err := c.getDB().QueryContext(ctx, query, freshCutoff, retryCutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("get due capture sites: %w", err)
	}
	defer rows.Close()

	var due []DueCaptureSite
	for rows.Next() {
		var d DueCaptureSite
		if err := rows.Scan(&d.SiteID, &d.Domain); err != nil {
			return nil, fmt.Errorf("scan due capture site: %w", err)
		}
		due = append(due, d)
	}
	return due, rows.Err()
}

// * GetSiteCapture returns the stored capture row for (site, strategy), nil
// * when none exists. Test and operational visibility; the card's read path is
// * GetLatestPagePreview.
func (c *Client) GetSiteCapture(ctx context.Context, siteID, strategy string) (*SiteCapture, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT site_id, strategy, status, screenshot, width, height, error, source, captured_at, last_attempt_at, last_error
		FROM site_captures WHERE site_id = $1 AND strategy = $2
	`
	var sc SiteCapture
	err := c.getDB().QueryRowContext(ctx, query, siteID, strategy).Scan(
		&sc.SiteID, &sc.Strategy, &sc.Status, &sc.Screenshot, &sc.Width, &sc.Height,
		&sc.Error, &sc.Source, &sc.CapturedAt, &sc.LastAttemptAt, &sc.LastError,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get site capture: %w", err)
	}
	return &sc, nil
}

// * SiteCapture mirrors one site_captures row.
type SiteCapture struct {
	SiteID        string
	Strategy      string
	Status        string
	Screenshot    *string
	Width         *int
	Height        *int
	Error         *string
	Source        string
	CapturedAt    time.Time
	LastAttemptAt time.Time
	LastError     *string
}

// * StaleCaptureCounts splits the stale ACTIVE sites by whose fault it is.
type StaleCaptureCounts struct {
	// * Stale: no successful capture in the window, for a reason that may be
	// * OURS — the runner, egress, DNS, our trust store, a render timeout. This
	// * is what PulseStaleSiteCaptures pages on.
	Stale int
	// * SiteCertFault: the latest attempt failed because the SITE's own
	// * certificate is wrong for it — see siteCertFaultSQL. Still stale, still
	// * shown to the customer; not an operator's page.
	SiteCertFault int
	// * SiteRefused: the latest attempt RENDERED, but the site answered it with
	// * an HTTP error (a bot wall's 403, a CDN's 520) — see siteRefusedSQL. The
	// * site's choice, not our runner failing; same handling as SiteCertFault.
	SiteRefused int
	// * SitePaintRefused: the latest attempt RENDERED with HTTP 200, and the paint
	// * guard refused it because most of the bands the DOM says hold content
	// * painted nothing — see sitePaintRefusedSQL. The site's own CSS or JS holds
	// * content back from a full-page render; same handling as SiteRefused.
	SitePaintRefused int
	// * SiteNeverResolved: the site has NEVER had a good capture and its latest
	// * attempt failed in the runner's own DNS lookup with ENOTFOUND: its domain has
	// * no address — see siteNeverResolvedSQL. A mistyped or not-yet-live domain;
	// * same handling as SiteCertFault. An established site's ENOTFOUND stays Stale.
	SiteNeverResolved int
}

// * siteCertFaultSQL is the certificate failures that are a property of the
// * site's OWN certificate: a name it does not cover (COMMON_NAME_INVALID) or a
// * validity window it is outside (DATE_INVALID). Deliberately NOT included:
// * AUTHORITY_INVALID (what a broken trust store in the runner image, or an
// * intercepting proxy, looks like — our fault), and NAME_NOT_RESOLVED /
// * CONNECTION_* (what our DNS or egress breaking looks like). If one of those
// * went global, every site would move to it and the paging count must see it.
// * (A site whose domain has NEVER resolved for us is counted apart since
// * 01-12-2026, see siteNeverResolvedSQL; an established site's DNS failure is not.)
// * 🔴 INFRA-75, 29-09-2026: PulseStaleSiteCaptures fired for a week (~40
// * emails) on two customer sites whose certificates name another host.
const siteCertFaultSQL = `c.last_error ~ 'net::ERR_CERT_(COMMON_NAME_INVALID|DATE_INVALID)'`

// * siteRefusedSQL is a capture the runner completed and then REFUSED to store
// * because the page answered with an HTTP error (ShouldRejectCapture in
// * performance/capture_quality.go writes exactly this prefix). Chrome reached
// * the site and the site said no — a bot wall answering 403, a CDN's 520 —
// * which our side cannot fix. Our-side breakage looks different: a dead
// * runner, DNS or egress never gets an HTTP status at all.
// * 🔴 INFRA-143, 07-10-2026: two customer sites behind bot walls (403, 520)
// * kept PulseStaleSiteCaptures firing for 41h. If many sites refuse us at
// * once, the block is probably on OUR egress — PulseCaptureSitesRefusingWidespread.
const siteRefusedSQL = `c.last_error LIKE 'capture rejected: the page answered HTTP %'`

// * sitePaintRefusedSQL is a capture the runner rendered (HTTP 200) and the paint
// * guard then REFUSED to store, because most of the bands the DOM says hold
// * content painted nothing (ShouldRejectCapture writes exactly this text). The
// * guard refuses rather than storing a blank image, and by design the runner
// * does not force hidden content visible (capture-hazards.mjs: a scroll-reveal
// * that re-hides content IS the hazard the grade exists to catch), so a page
// * built that way is refused on every attempt and our side cannot fix it.
// * 🔴 27-11-2026: one customer site whose sections below the first screen stay
// * transparent until scrolled into view (refused on every attempt since its last
// * good capture on 09-11) kept PulseStaleSiteCaptures firing for over two weeks.
// * If many sites stop painting at once, the cause is probably OUR renderer (a
// * Chrome or runner change), which PulseCapturePaintRefusalsWidespread watches.
const sitePaintRefusedSQL = `c.last_error LIKE 'capture rejected: % bands that should hold content painted nothing%'`

// * siteNeverResolvedSQL is a site that has never had a good capture (status is not
// * 'ok': RecordSiteCaptureFailure keeps 'ok' once any capture succeeded) whose latest
// * attempt failed in the runner's own lookup with ENOTFOUND: its domain has no
// * address, no such name or no A/AAAA record (runner/server.mjs, assertPublicTarget,
// * writes `dns lookup failed for <host>: <code>`). A site added on a mistyped or
// * not-yet-live domain: nothing on our side fixes it, and no retry of ours changes it.
// * 🔴 Deliberately NARROW (01-12-2026). A site that HAS rendered before and now
// * answers ENOTFOUND stays in the paging count, as INFRA-75 decided: that is what our
// * DNS breaking looks like, and it would move every established site at once. Only
// * a domain that has never resolved for us since the site was added is taken out,
// * and EAI_AGAIN (a timeout, a SERVFAIL) never is. Two sites added on 01-12-2026, one
// * on a domain that does not exist and one on a domain with no address records, would
// * otherwise have kept PulseStaleSiteCaptures firing for their first 7 days (the
// * new-site activity arm below).
const siteNeverResolvedSQL = `c.status <> 'ok' AND c.last_error ~ 'dns lookup failed for [^ ]+: ENOTFOUND$'`

// * CountStaleActiveCaptures counts ACTIVE sites (same activity arms as the
// * due query) with no SUCCESSFUL desktop capture attempt after the cutoff —
// * the capture-freshness alert's denominator-free health number. A site
// * failing every attempt counts stale once its last success ages out, which
// * is the honest reading: its imagery is old regardless of effort. Sites whose
// * latest failure is their own certificate, their own HTTP refusal, a render the
// * paint guard refused, or a domain that has never resolved, are counted separately. Deleted sites are not counted at all.
// * 🔴 Nor is the demo site, in any of the counts: the sweep never renders it
// * (GetDueCaptureSites), so once its capture is older than the cutoff it would count as
// * stale for good and PulseStaleSiteCaptures would alert an operator about a site the sweep
// * may not touch. (an internal note §5b, E8)
func (c *Client) CountStaleActiveCaptures(ctx context.Context, cutoff time.Time) (StaleCaptureCounts, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT COUNT(*) FILTER (WHERE NOT COALESCE(` + siteCertFaultSQL + `, false)
		                         AND NOT COALESCE(` + siteRefusedSQL + `, false)
		                         AND NOT COALESCE(` + sitePaintRefusedSQL + `, false)
		                         AND NOT COALESCE(` + siteNeverResolvedSQL + `, false)),
		       COUNT(*) FILTER (WHERE COALESCE(` + siteCertFaultSQL + `, false)),
		       COUNT(*) FILTER (WHERE COALESCE(` + siteRefusedSQL + `, false)),
		       COUNT(*) FILTER (WHERE COALESCE(` + sitePaintRefusedSQL + `, false)),
		       COUNT(*) FILTER (WHERE COALESCE(` + siteNeverResolvedSQL + `, false))
		FROM sites s
		LEFT JOIN site_captures c ON c.site_id = s.id AND c.strategy = 'desktop'
		WHERE s.deleted_at IS NULL
		AND NOT s.is_demo
		AND (
			s.last_event_at > now() - interval '30 days'
			OR s.created_at > now() - interval '7 days'
		)
		AND NOT EXISTS (
			SELECT 1 FROM site_captures ok
			WHERE ok.site_id = s.id AND ok.strategy = 'desktop'
			  AND ok.last_error IS NULL AND ok.last_attempt_at > $1
		)
	`
	var n StaleCaptureCounts
	if err := c.getDB().QueryRowContext(ctx, query, cutoff).Scan(&n.Stale, &n.SiteCertFault, &n.SiteRefused, &n.SitePaintRefused, &n.SiteNeverResolved); err != nil {
		return StaleCaptureCounts{}, fmt.Errorf("count stale active captures: %w", err)
	}
	return n, nil
}
