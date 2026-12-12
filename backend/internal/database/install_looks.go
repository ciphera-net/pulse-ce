package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/installlook"
)

// * The looks before an install reminder (site_install_looks, migration 316; design
// * an internal note). The job that looks (internal/jobs/install_look_job.go)
// * lists its candidates and writes one row per site; the send of a reminder reads the row (GetInstallLook) and
// * internal/installlook decides what the reminder may say. Every column is a code, a status, an instant or a cleaned
// * hostname: the page's own text is never kept.

// InstallLookCandidate is a site the install reminders may ask about, with what its last look found.
type InstallLookCandidate struct {
	SiteID         string
	OrganizationID string
	Domain         string
	SiteKey        string
	CreatedAt      time.Time
	// Look is the site's row of site_install_looks, nil when it has none. It may be about another address than Domain
	// (the address was changed since): the caller compares.
	Look *installlook.Look
}

// installLookColumns are site_install_looks' columns as scanInstallLook reads them, in that order.
const installLookColumns = `l.site_id, l.host, l.page_at, l.page, l.page_status, l.page_challenge, l.final_host, l.platform,
	l.page_tag, l.page_tag_domain, l.page_tag_key, l.failing_since, l.browser_at, l.browser, l.browser_status,
	l.browser_domain`

// ListInstallLookCandidates returns, per team, the site Dittofeed's install journeys ask about (the newest live site
// that is not the demo site and has no first event, as the lifecycle feed's pending site is chosen,
// ListLifecycleFeedWorkspaces), when nothing has reached ingest from it (not verified, no drop recorded) and it was
// added at or after createdFrom; with its row of site_install_looks. A site whose visits were filtered or refused is
// left out: its reminders say the script works.
func (c *Client) ListInstallLookCandidates(ctx context.Context, createdFrom time.Time) ([]InstallLookCandidate, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		WITH pending AS (
			SELECT DISTINCT ON (s.organization_id) s.id, s.organization_id, s.domain, s.site_key, s.created_at, s.is_verified
			  FROM sites s
			 WHERE s.organization_id IS NOT NULL
			   AND s.deleted_at IS NULL
			   AND NOT s.is_demo
			   AND s.first_event_at IS NULL
			 ORDER BY s.organization_id, s.created_at DESC, s.id DESC
		)
		SELECT p.id, p.organization_id, p.domain, p.site_key, p.created_at, l.site_id IS NOT NULL, `+installLookColumns+`
		  FROM pending p
		  LEFT JOIN site_install_looks l ON l.site_id = p.id
		 WHERE p.created_at >= $1
		   AND NOT p.is_verified
		   AND NOT EXISTS (SELECT 1 FROM site_ingest_drops d WHERE d.site_id = p.id)
		 ORDER BY p.created_at, p.id
		 LIMIT 1000`, createdFrom.UTC())
	if err != nil {
		return nil, fmt.Errorf("list install look candidates: %w", err)
	}
	defer rows.Close()
	var out []InstallLookCandidate
	for rows.Next() {
		var cand InstallLookCandidate
		var hasLook bool
		l := lookScan{}
		if err := rows.Scan(append([]any{&cand.SiteID, &cand.OrganizationID, &cand.Domain, &cand.SiteKey, &cand.CreatedAt, &hasLook},
			l.targets()...)...); err != nil {
			return nil, fmt.Errorf("scan install look candidate: %w", err)
		}
		if hasLook {
			cand.Look = l.look()
		}
		out = append(out, cand)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list install look candidates: %w", err)
	}
	return out, nil
}

// GetInstallLook returns the site's row of site_install_looks, or nil when it has none. One primary-key read: the send
// of an install reminder asks it, inside a call that has no timeout of its own.
func (c *Client) GetInstallLook(ctx context.Context, siteID string) (*installlook.Look, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	l := lookScan{}
	err := c.getDB().QueryRowContext(ctx, `SELECT `+installLookColumns+` FROM site_install_looks l WHERE l.site_id::text = $1`,
		siteID).Scan(l.targets()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get install look: %w", err)
	}
	return l.look(), nil
}

// StoreInstallLook writes a site's row, replacing the one it had, while the site still has the address the look was
// made for (whileSiteHasAddress): ErrSiteAddressChanged otherwise, and nothing is written. Empty strings and zero
// statuses are stored as NULL.
func (c *Client) StoreInstallLook(ctx context.Context, l installlook.Look) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.whileSiteHasAddress(ctx, l.SiteID, l.Host, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO site_install_looks
				(site_id, host, page_at, page, page_status, page_challenge, final_host, platform, page_tag, page_tag_domain,
				 page_tag_key, failing_since, browser_at, browser, browser_status, browser_domain)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (site_id) DO UPDATE SET
				host = EXCLUDED.host, page_at = EXCLUDED.page_at, page = EXCLUDED.page,
				page_status = EXCLUDED.page_status, page_challenge = EXCLUDED.page_challenge,
				final_host = EXCLUDED.final_host, platform = EXCLUDED.platform, page_tag = EXCLUDED.page_tag,
				page_tag_domain = EXCLUDED.page_tag_domain, page_tag_key = EXCLUDED.page_tag_key,
				failing_since = EXCLUDED.failing_since, browser_at = EXCLUDED.browser_at, browser = EXCLUDED.browser,
				browser_status = EXCLUDED.browser_status, browser_domain = EXCLUDED.browser_domain`,
			l.SiteID, l.Host, l.PageAt.UTC(), l.Page, installLookStatus(l.PageStatus), l.PageChallenge, installLookText(l.FinalHost),
			installLookText(l.Platform), l.PageTag, installLookText(l.PageTagDomain), l.PageTagKey, installLookTime(l.FailingSince),
			installLookTime(l.BrowserAt), installLookText(l.Browser), installLookStatus(l.BrowserStatus), installLookText(l.BrowserDomain))
		if err != nil {
			return fmt.Errorf("store install look: %w", err)
		}
		return nil
	})
}

// PurgeInstallLooks deletes the rows no reminder can read any more: a site that has its first event or is deleted
// (its reminders have stopped), and a look older than olderThan (FreshFor is hours; the next window looks again).
func (c *Client) PurgeInstallLooks(ctx context.Context, olderThan time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		DELETE FROM site_install_looks l
		 USING sites s
		 WHERE s.id = l.site_id
		   AND (s.first_event_at IS NOT NULL OR s.deleted_at IS NOT NULL OR l.page_at < $1)`, olderThan.UTC())
	if err != nil {
		return 0, fmt.Errorf("purge install looks: %w", err)
	}
	return res.RowsAffected()
}

// lookScan holds one row's columns while it is scanned. Every one is nullable: in a candidate's row they come from a
// LEFT JOIN, and the look is built only when the row exists.
type lookScan struct {
	siteID, host, page, pageTag                            sql.NullString
	pageAt, failingSince, browserAt                        sql.NullTime
	pageStatus, browserStatus                              sql.NullInt64
	challenge, tagKey                                      sql.NullBool
	finalHost, platform, tagDomain, browser, browserDomain sql.NullString
}

// targets are the scan destinations for installLookColumns, in that order.
func (s *lookScan) targets() []any {
	return []any{&s.siteID, &s.host, &s.pageAt, &s.page, &s.pageStatus, &s.challenge, &s.finalHost, &s.platform,
		&s.pageTag, &s.tagDomain, &s.tagKey, &s.failingSince, &s.browserAt, &s.browser, &s.browserStatus, &s.browserDomain}
}

// look is the scanned row as an installlook.Look.
func (s *lookScan) look() *installlook.Look {
	l := &installlook.Look{
		SiteID: s.siteID.String, Host: s.host.String, PageAt: s.pageAt.Time, Page: s.page.String,
		PageStatus: int(s.pageStatus.Int64), PageChallenge: s.challenge.Bool, FinalHost: s.finalHost.String,
		Platform: s.platform.String, PageTag: s.pageTag.String, PageTagDomain: s.tagDomain.String,
		PageTagKey: s.tagKey.Bool, Browser: s.browser.String, BrowserStatus: int(s.browserStatus.Int64),
		BrowserDomain: s.browserDomain.String,
	}
	if s.failingSince.Valid {
		t := s.failingSince.Time
		l.FailingSince = &t
	}
	if s.browserAt.Valid {
		t := s.browserAt.Time
		l.BrowserAt = &t
	}
	return l
}

func installLookText(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func installLookStatus(n int) sql.NullInt64 { return sql.NullInt64{Int64: int64(n), Valid: n > 0} }

func installLookTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}
