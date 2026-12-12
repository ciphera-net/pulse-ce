package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// ─── The performance-report emails (the monitoring-on-by-default beta; internal/jobs/performance_report_job.go) ───────
//
// A report is a site's NEWEST SCHEDULED check run when it is complete. A run is what the performance checker stores for
// one site in one sweep: a mobile and a desktop row under ONE checked_at (performance.Checker.checkSite stamps both
// strategies with the same instant). Complete: both rows are status 'ok', triggered_by 'scheduled', and carry a
// performance score. A manual "Run check" (triggered_by 'manual') is never a report, and a failed or partial run (an
// error row, a strategy the sweep's budget cut short, a check with no performance score) reports nothing. Only the
// newest scheduled run counts: when it is not complete, an older complete run is not reported in its place.
//
// The rest of the rule is the site's: not deleted, not the demo site (its checks are its generator's), in a team (the
// beta and the fan-out are per team), its performance_config enabled with frequency weekly or monthly (a daily check
// is not a report; daily sites move to weekly at the release).
//
// Two facts ride along, both from the site's own rows:
//   - First: no ok check of the site (either device, scheduled or manual) before the run. The first report's email is
//     its own, once per site.
//   - Previous: the newest complete scheduled run before this one, by the same rule of complete; nil when there is
//     none, so always nil when First.
//
// performance_checks is read by (site_id, strategy, checked_at DESC), its one index, from each enabled weekly or
// monthly site: no scan of the whole table.

// PerformanceReportCheck is one device's check of a run, as stored: its id, its four category scores (0 to 100) and its
// five lab timings; nil where the check has no value.
type PerformanceReportCheck struct {
	ID                 string
	PerformanceScore   *float64
	AccessibilityScore *float64
	BestPracticesScore *float64
	SEOScore           *float64
	FCPMs              *int
	LCPMs              *int
	TBTMs              *int
	CLS                *float64
	SIMs               *int
}

// PerformanceReportRun is a site's newest complete scheduled run, with everything its report states.
type PerformanceReportRun struct {
	SiteID         string
	OrganizationID string
	Domain         string
	Timezone       string // the site's IANA zone; "" means UTC (SiteLocation)
	Frequency      string // "weekly" or "monthly"
	CheckedAt      time.Time
	Mobile         PerformanceReportCheck
	Desktop        PerformanceReportCheck
	// MobileAudits is the mobile check's stored audits (performance.AuditSummary JSON), for the phone's fixes; nil when
	// the row has none.
	MobileAudits json.RawMessage
	// First: the site has no ok check, of either device, scheduled or manual, before this run.
	First bool
	// Previous is the site's newest complete scheduled run before this one; nil when it has none (always nil when First).
	// Its checks carry their ids and scores only.
	Previous *PerformanceReportPreviousRun
}

// PerformanceReportPreviousRun is the complete scheduled run a report compares with.
type PerformanceReportPreviousRun struct {
	CheckedAt time.Time
	Mobile    PerformanceReportCheck
	Desktop   PerformanceReportCheck
}

// performanceReportCheckCols reads one device's check of a run (the alias's columns, in scanCheck's order).
func performanceReportCheckCols(alias string) string {
	return alias + `.id::text, ` + alias + `.performance_score, ` + alias + `.accessibility_score, ` +
		alias + `.best_practices_score, ` + alias + `.seo_score, ` + alias + `.fcp_ms, ` + alias + `.lcp_ms, ` +
		alias + `.tbt_ms, ` + alias + `.cls, ` + alias + `.si_ms`
}

// performanceReportRunCheck is the one row of a strategy in the run at r.checked_at: the columns a report reads, and
// never the stored imagery (the newest ok check keeps its screenshot and filmstrip).
func performanceReportRunCheck(strategy, extra string) string {
	return `(SELECT c.id, c.status, c.performance_score, c.accessibility_score, c.best_practices_score, c.seo_score,
	                c.fcp_ms, c.lcp_ms, c.tbt_ms, c.cls, c.si_ms` + extra + `
	           FROM performance_checks c
	          WHERE c.site_id = r.site_id AND c.strategy = '` + strategy + `' AND c.triggered_by = 'scheduled'
	            AND c.checked_at = r.checked_at
	          ORDER BY c.id LIMIT 1)`
}

var performanceReportRunsQuery = `
	WITH runs AS (
		SELECT s.id AS site_id, s.organization_id::text AS organization_id, s.domain,
		       COALESCE(s.timezone, '') AS timezone, cfg.frequency, newest.checked_at
		  FROM performance_config cfg
		  JOIN sites s ON s.id = cfg.site_id
		 CROSS JOIN LATERAL (
		       SELECT max(pc.checked_at) AS checked_at
		         FROM performance_checks pc
		        WHERE pc.site_id = cfg.site_id AND pc.triggered_by = 'scheduled'
		 ) newest
		 WHERE cfg.enabled AND cfg.frequency IN ('weekly', 'monthly')
		   AND s.deleted_at IS NULL AND NOT s.is_demo AND s.organization_id IS NOT NULL
		   AND newest.checked_at >= $1
	)
	SELECT r.site_id, r.organization_id, r.domain, r.timezone, r.frequency, r.checked_at,
	       ` + performanceReportCheckCols("m") + `, m.audits,
	       ` + performanceReportCheckCols("d") + `,
	       NOT EXISTS (SELECT 1 FROM performance_checks e
	                    WHERE e.site_id = r.site_id AND e.status = 'ok' AND e.checked_at < r.checked_at) AS first,
	       p.checked_at,
	       p.m_id, p.m_performance, p.m_accessibility, p.m_best_practices, p.m_seo,
	       p.d_id, p.d_performance, p.d_accessibility, p.d_best_practices, p.d_seo
	  FROM runs r
	  JOIN LATERAL ` + performanceReportRunCheck("mobile", ", c.audits") + ` m ON true
	  JOIN LATERAL ` + performanceReportRunCheck("desktop", "") + ` d ON true
	  LEFT JOIN LATERAL (
	       SELECT pm.checked_at,
	              pm.id::text AS m_id, pm.performance_score AS m_performance, pm.accessibility_score AS m_accessibility,
	              pm.best_practices_score AS m_best_practices, pm.seo_score AS m_seo,
	              pd.id::text AS d_id, pd.performance_score AS d_performance, pd.accessibility_score AS d_accessibility,
	              pd.best_practices_score AS d_best_practices, pd.seo_score AS d_seo
	         FROM performance_checks pm
	         JOIN performance_checks pd
	           ON pd.site_id = pm.site_id AND pd.checked_at = pm.checked_at AND pd.strategy = 'desktop'
	          AND pd.triggered_by = 'scheduled' AND pd.status = 'ok' AND pd.performance_score IS NOT NULL
	        WHERE pm.site_id = r.site_id AND pm.strategy = 'mobile' AND pm.triggered_by = 'scheduled'
	          AND pm.status = 'ok' AND pm.performance_score IS NOT NULL AND pm.checked_at < r.checked_at
	        ORDER BY pm.checked_at DESC, pm.id, pd.id
	        LIMIT 1
	  ) p ON true
	 WHERE m.status = 'ok' AND d.status = 'ok' AND m.performance_score IS NOT NULL AND d.performance_score IS NOT NULL
	 ORDER BY r.checked_at, r.site_id`

// ListPerformanceReportRuns returns every site's newest scheduled run that is complete and was checked at or after
// since, oldest first (see the rule above). The job passes the later of its PERFORMANCE_REPORT_NOT_BEFORE floor and
// 48 hours ago.
func (c *Client) ListPerformanceReportRuns(ctx context.Context, since time.Time) ([]PerformanceReportRun, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, performanceReportRunsQuery, since)
	if err != nil {
		return nil, fmt.Errorf("list performance report runs: %w", err)
	}
	defer rows.Close()
	var out []PerformanceReportRun
	for rows.Next() {
		var (
			r        PerformanceReportRun
			audits   []byte
			prevAt   sql.NullTime
			prevM    PerformanceReportCheck
			prevD    PerformanceReportCheck
			prevMID  sql.NullString
			prevDID  sql.NullString
			mobile   = checkScanTargets(&r.Mobile)
			desktop  = checkScanTargets(&r.Desktop)
			previous = []any{&prevAt,
				&prevMID, &prevM.PerformanceScore, &prevM.AccessibilityScore, &prevM.BestPracticesScore, &prevM.SEOScore,
				&prevDID, &prevD.PerformanceScore, &prevD.AccessibilityScore, &prevD.BestPracticesScore, &prevD.SEOScore}
		)
		dest := []any{&r.SiteID, &r.OrganizationID, &r.Domain, &r.Timezone, &r.Frequency, &r.CheckedAt}
		dest = append(dest, mobile...)
		dest = append(dest, &audits)
		dest = append(dest, desktop...)
		dest = append(dest, &r.First)
		dest = append(dest, previous...)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("list performance report runs: scan: %w", err)
		}
		if len(audits) > 0 {
			r.MobileAudits = json.RawMessage(audits)
		}
		if prevAt.Valid {
			prevM.ID, prevD.ID = prevMID.String, prevDID.String
			r.Previous = &PerformanceReportPreviousRun{CheckedAt: prevAt.Time, Mobile: prevM, Desktop: prevD}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// checkScanTargets is where one device's check columns (performanceReportCheckCols) scan to.
func checkScanTargets(c *PerformanceReportCheck) []any {
	return []any{&c.ID, &c.PerformanceScore, &c.AccessibilityScore, &c.BestPracticesScore, &c.SEOScore,
		&c.FCPMs, &c.LCPMs, &c.TBTMs, &c.CLS, &c.SIMs}
}
