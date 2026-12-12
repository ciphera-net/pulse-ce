package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// * Performance check status values. An 'error' row records a check that ran and
// * failed, with NULL scores — before the rebuild a failure wrote NO row at all,
// * so the page could not tell "we did not look" from "we looked and it broke"
// * and silently re-displayed the previous check's numbers (audit finding F4).
const (
	PerformanceStatusOK    = "ok"
	PerformanceStatusError = "error"
)

// * Performance check sources. 'psi' is every row written before the 14-08-2026
// * cutover to the self-hosted runner; 'lighthouse' is everything after. The
// * trend chart draws its provenance boundary off this column.
const (
	PerformanceSourcePSI        = "psi"
	PerformanceSourceLighthouse = "lighthouse"
)

// * PerformanceConfig represents the pagespeed monitoring configuration for a site.
// *
// * There is deliberately no URL field. Checks are homepage-only (decision D5):
// * performance_config.url was NULL on every site in the fleet and its plumbing is
// * removed here. The COLUMN drops one release later in migration 140 — dropping
// * it in the same release as the code would break the old pod, which is still
// * serving while the new pod's initContainer runs migrations.
type PerformanceConfig struct {
	SiteID      string     `json:"site_id"`
	Enabled     bool       `json:"enabled"`
	Frequency   string     `json:"frequency"`
	NextCheckAt *time.Time `json:"next_check_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// * PerformanceCheck represents a single stored check — the median of up to
// * RunsPerCheck Lighthouse runs, or an error row when every run failed.
type PerformanceCheck struct {
	ID       string `json:"id"`
	SiteID   string `json:"site_id"`
	Strategy string `json:"strategy"`

	// * Provenance. Source and Status are NOT NULL in the schema; LighthouseVersion
	// * is NULL on every pre-cutover row, which is the honest value — PSI returned
	// * it for five months and nothing stored it (audit finding F1).
	Source            string          `json:"source"`
	Status            string          `json:"status"`
	Error             *string         `json:"error"`
	LighthouseVersion *string         `json:"lighthouse_version"`
	Runs              *int            `json:"runs"`
	RunsDetail        json.RawMessage `json:"runs_detail,omitempty"`

	PerformanceScore   *float32 `json:"performance_score"`
	AccessibilityScore *float32 `json:"accessibility_score"`
	BestPracticesScore *float32 `json:"best_practices_score"`
	SEOScore           *float32 `json:"seo_score"`
	LCPMs              *int     `json:"lcp_ms"`
	CLS                *float32 `json:"cls"`
	TBTMs              *int     `json:"tbt_ms"`
	FCPMs              *int     `json:"fcp_ms"`
	SIMs               *int     `json:"si_ms"`
	TTIMs              *int     `json:"tti_ms"`

	Audits      json.RawMessage `json:"audits"`
	Screenshot  *string         `json:"screenshot,omitempty"`
	Filmstrip   json.RawMessage `json:"filmstrip,omitempty"`
	TriggeredBy string          `json:"triggered_by"`
	CheckedAt   time.Time       `json:"checked_at"`
}

// * PerformanceAttempt is the metadata of the most recent check attempt for a
// * strategy, successful or not. The page needs BOTH this and the most recent
// * successful check: the status line reports what happened last, while the
// * gauges show the last numbers that actually exist. Conflating them is how the
// * old page silently presented a stale check as current.
type PerformanceAttempt struct {
	ID                string    `json:"id"`
	Strategy          string    `json:"strategy"`
	Source            string    `json:"source"`
	Status            string    `json:"status"`
	Error             *string   `json:"error"`
	LighthouseVersion *string   `json:"lighthouse_version"`
	Runs              *int      `json:"runs"`
	TriggeredBy       string    `json:"triggered_by"`
	CheckedAt         time.Time `json:"checked_at"`
}

// * PerformanceScores is the score-only projection used to compute alert medians.
type PerformanceScores struct {
	PerformanceScore   *float32
	AccessibilityScore *float32
	BestPracticesScore *float32
	SEOScore           *float32
	CheckedAt          time.Time
}

// ---------------------------------------------------------------------------
// Column lists and scan destinations.
//
// These are defined ONCE and in the same order, immediately next to each other,
// because the failure they prevent is silent: a column added to the INSERT but
// missed in a SELECT becomes write-only forever, and nothing fails — the field
// just reads back as its zero value everywhere in the product. That is exactly
// how sites.siteColumns drifted. Adding a scalar column means editing the two
// adjacent blocks below and nothing else; the blob list composes onto the base
// so both read paths pick it up.
// ---------------------------------------------------------------------------

const performanceCheckColumns = `id, site_id, strategy, source, status, error, lighthouse_version, runs, runs_detail,
		performance_score, accessibility_score, best_practices_score, seo_score,
		lcp_ms, cls, tbt_ms, fcp_ms, si_ms, tti_ms, triggered_by, checked_at`

const performanceCheckColumnsWithBlobs = performanceCheckColumns + `, audits, screenshot, filmstrip`

func performanceCheckDests(c *PerformanceCheck) []any {
	return []any{
		&c.ID, &c.SiteID, &c.Strategy, &c.Source, &c.Status, &c.Error, &c.LighthouseVersion, &c.Runs, nullRaw{&c.RunsDetail},
		&c.PerformanceScore, &c.AccessibilityScore, &c.BestPracticesScore, &c.SEOScore,
		&c.LCPMs, &c.CLS, &c.TBTMs, &c.FCPMs, &c.SIMs, &c.TTIMs, &c.TriggeredBy, &c.CheckedAt,
	}
}

func performanceCheckDestsWithBlobs(c *PerformanceCheck) []any {
	return append(performanceCheckDests(c), nullRaw{&c.Audits}, &c.Screenshot, nullRaw{&c.Filmstrip})
}

// * nullRaw scans a possibly-NULL JSONB column into a json.RawMessage.
// *
// * database/sql CANNOT do this directly, and the way it fails is worth knowing:
// * its nil-source fast path type-switches on *[]byte EXACTLY, and
// * json.RawMessage is a NAMED []byte, so a SQL NULL misses that case, falls
// * through to the reflection path and errors with "unsupported Scan, storing
// * driver.Value type <nil>".
// *
// * This was already latent before the rebuild — the old reads scanned
// * &ch.Filmstrip the same way — and never fired only because every PSI check
// * happened to carry a filmstrip. The blob diet (D3) NULLs imagery on every row
// * but the newest, which would have turned "view a previous check" into a 500
// * for every historical check on the platform.
type nullRaw struct{ dest *json.RawMessage }

func (n nullRaw) Scan(src any) error {
	if src == nil {
		*n.dest = nil
		return nil
	}
	switch v := src.(type) {
	case []byte:
		// * Copy: the driver may reuse its buffer for the next row, which is
		// * exactly why database/sql's own []byte path clones rather than aliases.
		b := make([]byte, len(v))
		copy(b, v)
		*n.dest = b
		return nil
	case string:
		*n.dest = json.RawMessage(v)
		return nil
	}
	return fmt.Errorf("cannot scan %T into json.RawMessage", src)
}

// * GetPerformanceConfig returns the pagespeed config for a site, or nil if not found
func (c *Client) GetPerformanceConfig(ctx context.Context, siteID string) (*PerformanceConfig, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT site_id, enabled, frequency, next_check_at, created_at, updated_at
		FROM performance_config
		WHERE site_id = $1
	`
	var cfg PerformanceConfig
	err := c.getDB().QueryRowContext(ctx, query, siteID).Scan(
		&cfg.SiteID, &cfg.Enabled, &cfg.Frequency, &cfg.NextCheckAt,
		&cfg.CreatedAt, &cfg.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get pagespeed config: %w", err)
	}
	return &cfg, nil
}

// * UpsertPerformanceConfig creates or updates pagespeed config for a site.
// * When enabling, sets next_check_at = NOW() so the first check runs immediately.
func (c *Client) UpsertPerformanceConfig(ctx context.Context, siteID string, enabled bool, frequency string) (*PerformanceConfig, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		INSERT INTO performance_config (site_id, enabled, frequency, next_check_at)
		VALUES ($1, $2, $3, CASE WHEN $2 = true THEN NOW() ELSE NULL END)
		ON CONFLICT (site_id) DO UPDATE SET
			enabled = $2,
			frequency = $3,
			next_check_at = CASE WHEN $2 = true AND performance_config.enabled = false THEN NOW() ELSE performance_config.next_check_at END,
			updated_at = NOW()
		RETURNING site_id, enabled, frequency, next_check_at, created_at, updated_at
	`
	var cfg PerformanceConfig
	err := c.getDB().QueryRowContext(ctx, query, siteID, enabled, frequency).Scan(
		&cfg.SiteID, &cfg.Enabled, &cfg.Frequency, &cfg.NextCheckAt,
		&cfg.CreatedAt, &cfg.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("upsert pagespeed config: %w", err)
	}
	return &cfg, nil
}

// * GetEnabledPerformanceSitesDueForCheck returns all enabled pagespeed configs that are due for a check.
// * 🔴 The demo site's config is never due: its performance checks are written by the demo generator,
// * and a real Lighthouse run against its .example domain (which resolves nowhere) would store an
// * error row and email the operators.
// * (an internal note §5b, E8)
// * 🔴 Nor is a site in the bin (deleted_at set, for its seven days before the purge): nobody can see its checks, and
// * each one takes the one test browser for minutes (R92, 10-12-2026; until then the bin was measured like any site).
// * Its config is kept, so a restored site is due at once.
func (c *Client) GetEnabledPerformanceSitesDueForCheck(ctx context.Context) ([]*PerformanceConfig, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT site_id, enabled, frequency, next_check_at, created_at, updated_at
		FROM performance_config
		WHERE enabled = true
			AND (next_check_at IS NULL OR next_check_at <= NOW())
			AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = performance_config.site_id AND s.is_demo)
			AND EXISTS (SELECT 1 FROM sites s WHERE s.id = performance_config.site_id AND s.deleted_at IS NULL)
		ORDER BY next_check_at ASC NULLS FIRST
	`
	rows, err := c.getDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("get enabled pagespeed sites due for check: %w", err)
	}
	defer rows.Close()

	var configs []*PerformanceConfig
	for rows.Next() {
		var cfg PerformanceConfig
		if err := rows.Scan(
			&cfg.SiteID, &cfg.Enabled, &cfg.Frequency, &cfg.NextCheckAt,
			&cfg.CreatedAt, &cfg.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("get enabled pagespeed sites due for check: %w", err)
		}
		configs = append(configs, &cfg)
	}
	return configs, rows.Err()
}

// * UpdatePerformanceNextCheckOf moves a site's next scheduled check to nextCheckAt after a check that measured the
// * page at host, and only while the site still has that address. ErrSiteAddressChanged when it has another by now,
// * and nothing is written.
// *
// * 🔴 Why the schedule's own write must ask, and not only the caller. A change of address deletes the site's checks
// * and makes the next one due at once (ChangeSiteAddress). A scheduled check of the OLD address that stored its rows
// * a moment before that change would, written under the site's id alone, move the schedule a day, a week or a month
// * ahead right after it: the rows it stored are gone, and the new address would stay unmeasured for that long. Held
// * like every other result of a look at an address (whileSiteHasAddress), the two are strictly one after the other:
// * this first, and the change then makes the site due again; or the change first, and this writes nothing.
// *
// * SlowQueryTimeout, and not the short one a single small update would take: this write waits for the site's row,
// * and a change of address may hold it for as long as its own budget (MediumQueryTimeout). Giving up before the
// * change does read a wait as a fault, and, when the change then came to nothing, left the schedule unmoved and
// * the site to be measured twice. One site's deletion can hold the row for longer still (up to 25 seconds): this
// * write then gives up at its own end and is logged as an error, or finds the site gone and is refused like a
// * changed address. Nothing is lost either way, the site is going away. (A caller with less time left than this
// * keeps its own end: withTimeout never lengthens a deadline.)
func (c *Client) UpdatePerformanceNextCheckOf(ctx context.Context, host, siteID string, nextCheckAt time.Time) error {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	return c.whileSiteHasAddress(ctx, siteID, host, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE performance_config SET next_check_at = $2 WHERE site_id = $1`, siteID, nextCheckAt); err != nil {
			return fmt.Errorf("update pagespeed next check: %w", err)
		}
		return nil
	})
}

// * InsertPerformanceCheck inserts a new pagespeed check result.
// * Assigns check.ID in place when empty, so the caller can use it for the
// * subsequent imagery cleanup without a second round trip.
//
// 🔴 For a check that MEASURED a site's address, use InsertPerformanceCheckOf: this one writes whatever the site's
// address is by now. It is for the demo site's generator, whose site is never changed.
func (c *Client) InsertPerformanceCheck(ctx context.Context, check *PerformanceCheck) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return insertPerformanceCheck(ctx, c.getDB(), check)
}

// * InsertPerformanceCheckOf is InsertPerformanceCheck for a check that measured the page at host, stored only while
// * the site still has that address. ErrSiteAddressChanged when it has another by now: the numbers describe an
// * address the site left, and nothing is written (whileSiteHasAddress says why the statement itself must ask; a
// * check runs for minutes).
func (c *Client) InsertPerformanceCheckOf(ctx context.Context, host string, check *PerformanceCheck) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.whileSiteHasAddress(ctx, check.SiteID, host, func(tx *sql.Tx) error {
		return insertPerformanceCheck(ctx, tx, check)
	})
}

func insertPerformanceCheck(ctx context.Context, db sqlExecer, check *PerformanceCheck) error {
	if check.ID == "" {
		check.ID = uuid.New().String()
	}

	query := `
		INSERT INTO performance_checks (id, site_id, strategy, source, status, error, lighthouse_version, runs, runs_detail,
			performance_score, accessibility_score, best_practices_score, seo_score,
			lcp_ms, cls, tbt_ms, fcp_ms, si_ms, tti_ms,
			audits, screenshot, filmstrip, triggered_by, checked_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24)
	`
	_, err := db.ExecContext(ctx, query,
		check.ID, check.SiteID, check.Strategy, check.Source, check.Status, check.Error,
		check.LighthouseVersion, check.Runs, nullableJSON(check.RunsDetail),
		check.PerformanceScore, check.AccessibilityScore, check.BestPracticesScore, check.SEOScore,
		check.LCPMs, check.CLS, check.TBTMs, check.FCPMs, check.SIMs, check.TTIMs,
		nullableJSON(check.Audits), check.Screenshot, nullableJSON(check.Filmstrip),
		check.TriggeredBy, check.CheckedAt,
	)
	if err != nil {
		return fmt.Errorf("insert pagespeed check: %w", err)
	}
	return nil
}

// * nullableJSON keeps an absent JSONB column NULL rather than storing the
// * four bytes "null". The performance_checks_error_has_no_data_check constraint
// * tests `audits IS NULL`, and a JSON null literal is not SQL NULL — an error
// * row built without audits would be rejected by the database on a technicality.
func nullableJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}

// * GetLatestPerformanceChecks returns the most recent SUCCESSFUL check per
// * strategy — the numbers the page renders.
// *
// * It was `ORDER BY checked_at DESC LIMIT 2` with no strategy filter (audit
// * finding F6): after a partial failure, both of the two newest rows could be
// * the same strategy, and the other tab silently showed the previous day's
// * check as current. ciphera.net already carried a 135/134 strategy asymmetry
// * that made this reachable in production.
func (c *Client) GetLatestPerformanceChecks(ctx context.Context, siteID string) ([]*PerformanceCheck, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT DISTINCT ON (strategy) ` + performanceCheckColumnsWithBlobs + `
		FROM performance_checks
		WHERE site_id = $1 AND status = '` + PerformanceStatusOK + `'
		ORDER BY strategy, checked_at DESC
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID)
	if err != nil {
		return nil, fmt.Errorf("get latest pagespeed checks: %w", err)
	}
	defer rows.Close()

	var checks []*PerformanceCheck
	for rows.Next() {
		var ch PerformanceCheck
		if err := rows.Scan(performanceCheckDestsWithBlobs(&ch)...); err != nil {
			return nil, fmt.Errorf("get latest pagespeed checks: %w", err)
		}
		checks = append(checks, &ch)
	}
	return checks, rows.Err()
}

// * GetLatestPerformanceAttempts returns the most recent check attempt per
// * strategy REGARDLESS of outcome — including error rows. This is what the
// * status line reads: "Check failed — {cause} · showing the last successful
// * run" is only sayable if the failure is retrievable.
func (c *Client) GetLatestPerformanceAttempts(ctx context.Context, siteID string) ([]*PerformanceAttempt, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT DISTINCT ON (strategy) id, strategy, source, status, error, lighthouse_version, runs, triggered_by, checked_at
		FROM performance_checks
		WHERE site_id = $1
		ORDER BY strategy, checked_at DESC
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID)
	if err != nil {
		return nil, fmt.Errorf("get latest pagespeed attempts: %w", err)
	}
	defer rows.Close()

	var attempts []*PerformanceAttempt
	for rows.Next() {
		var a PerformanceAttempt
		if err := rows.Scan(&a.ID, &a.Strategy, &a.Source, &a.Status, &a.Error,
			&a.LighthouseVersion, &a.Runs, &a.TriggeredBy, &a.CheckedAt); err != nil {
			return nil, fmt.Errorf("get latest pagespeed attempts: %w", err)
		}
		attempts = append(attempts, &a)
	}
	return attempts, rows.Err()
}

// * GetPerformanceHistory returns score history for a site and strategy over a
// * number of days. Error rows are excluded: they carry NULL scores, and a NULL
// * plotted as a point is either a gap the chart cannot express or a zero it
// * must not invent. The status line reports failures instead.
// * Excludes the blob columns for performance.
func (c *Client) GetPerformanceHistory(ctx context.Context, siteID, strategy string, days int) ([]*PerformanceCheck, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + performanceCheckColumns + `
		FROM performance_checks
		WHERE site_id = $1 AND strategy = $2 AND status = '` + PerformanceStatusOK + `'
			AND checked_at >= NOW() - ($3 || ' days')::interval
		ORDER BY checked_at ASC
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID, strategy, fmt.Sprintf("%d", days))
	if err != nil {
		return nil, fmt.Errorf("get pagespeed history: %w", err)
	}
	defer rows.Close()

	var checks []*PerformanceCheck
	for rows.Next() {
		var ch PerformanceCheck
		if err := rows.Scan(performanceCheckDests(&ch)...); err != nil {
			return nil, fmt.Errorf("get pagespeed history: %w", err)
		}
		checks = append(checks, &ch)
	}
	return checks, rows.Err()
}

// * GetPerformanceCheckByID returns a full pagespeed check including audits JSONB
func (c *Client) GetPerformanceCheckByID(ctx context.Context, checkID string) (*PerformanceCheck, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + performanceCheckColumnsWithBlobs + `
		FROM performance_checks
		WHERE id = $1
	`
	var ch PerformanceCheck
	err := c.getDB().QueryRowContext(ctx, query, checkID).Scan(performanceCheckDestsWithBlobs(&ch)...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get pagespeed check by id: %w", err)
	}
	return &ch, nil
}

// * GetRecentPerformanceScores returns the most recent SUCCESSFUL checks' category
// * scores measured on ONE engine, newest first, for median-gated alerting. Error
// * rows are excluded — their NULL scores would otherwise shrink the window silently.
// *
// * 🔑 Only checks with the given source AND Lighthouse version count. A new engine
// * re-prices an unchanged page (13.4.1 to 13.6.0 moved mobile scores by up to 40
// * points on 21-11-2026), so a median spanning the change compares two instruments
// * and would send "your score fell" or "recovered" emails about nothing the site
// * did. After an upgrade the window simply starts empty and alerts resume once the
// * new engine has enough checks of its own. `IS NOT DISTINCT FROM` keeps the rows
// * that carry no version (pre-cutover PSI) comparable only with each other.
func (c *Client) GetRecentPerformanceScores(ctx context.Context, siteID, strategy, source string, lighthouseVersion *string, limit int) ([]PerformanceScores, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT performance_score, accessibility_score, best_practices_score, seo_score, checked_at
		FROM performance_checks
		WHERE site_id = $1 AND strategy = $2 AND status = '` + PerformanceStatusOK + `'
		  AND source = $3 AND lighthouse_version IS NOT DISTINCT FROM $4
		ORDER BY checked_at DESC
		LIMIT $5
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID, strategy, source, lighthouseVersion, limit)
	if err != nil {
		return nil, fmt.Errorf("get recent pagespeed scores: %w", err)
	}
	defer rows.Close()

	var out []PerformanceScores
	for rows.Next() {
		var s PerformanceScores
		if err := rows.Scan(&s.PerformanceScore, &s.AccessibilityScore, &s.BestPracticesScore, &s.SEOScore, &s.CheckedAt); err != nil {
			return nil, fmt.Errorf("get recent pagespeed scores: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// * ClearOlderPerformanceImagery NULLs the screenshot and filmstrip of every check
// * for this (site, strategy) except the one just written (decision D3), and
// * returns how many rows it cleared.
// *
// * A filmstrip is ~120 KB of base64 JPEG and a screenshot ~25 KB; 830 rows had
// * reached 149 MB, and nothing reads either for a historical check.
// *
// * 🔑 THE `IS NOT NULL` GUARD IS WHAT MAKES THIS CHEAP TO REPEAT, and it is the
// * difference between a one-shot backfill and a permanent tax. It runs on every
// * check: the FIRST call for a site rewrites its whole history, every call
// * after that matches the single previous newest row. Without the guard the
// * same UPDATE rewrites every row for the site on every check, producing a dead
// * tuple per row per day for no change at all. TestPerformanceClearOlderImagery-
// * IsCheapToRepeat pins it via the returned count.
// *
// * ⚠️ THE FIRST CALL IS A BULK TOAST REWRITE AND IT CANNOT MAKE PARTIAL
// * PROGRESS. Postgres rolls a statement cancelled by ctx back whole, so a
// * timeout here means the backfill never lands and is re-attempted identically
// * on every subsequent check, forever. It therefore must NOT run under
// * FastQueryTimeout (3s), which is sized for single-row CRUD.
// *
// * Measured on the production fleet, 14-08-2026, on the largest untouched
// * population (139 rows / 32 MB of TOASTed imagery, EXPLAIN ANALYZE inside a
// * rolled-back transaction): **1782 ms**. That fits inside 3s, and ciphera.net's
// * ~135-row backfill did land — so this was a near miss rather than a live
// * failure. 59% of the old budget consumed on a shared CNPG primary is not a
// * margin worth keeping for a statement that has no user waiting on it.
// *
// * In practice the effective ceiling is the caller's store budget (15s), since
// * withTimeout returns a parent whose deadline is already sooner — that is the
// * intended behaviour, and 15s against a measured 1.8s is the margin that was
// * missing.
func (c *Client) ClearOlderPerformanceImagery(ctx context.Context, siteID, strategy, keepCheckID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
	defer cancel()

	query := `
		UPDATE performance_checks
		SET screenshot = NULL, filmstrip = NULL
		WHERE site_id = $1 AND strategy = $2 AND id <> $3
			AND (screenshot IS NOT NULL OR filmstrip IS NOT NULL)
	`
	result, err := c.getDB().ExecContext(ctx, query, siteID, strategy, keepCheckID)
	if err != nil {
		return 0, fmt.Errorf("clear older pagespeed imagery: %w", err)
	}
	cleared, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("clear older pagespeed imagery: %w", err)
	}
	return cleared, nil
}

// * PagePreview is the newest full-page capture for a site — the dashboard's
// * scroll-depth card renders it as stacked depth sheets (D6h2, 19-08-2026).
type PagePreview struct {
	Screenshot string    `json:"screenshot"` // * webp data URI
	Width      int       `json:"width"`
	Height     int       `json:"height"`
	Strategy   string    `json:"strategy"`
	CheckedAt  time.Time `json:"checked_at"`
}

// * GetLatestPagePreview returns the site's newest usable capture, preferring
// * desktop (wider capture — the sheets are landscape crops). Reads
// * site_captures — the capture's first-class home since migration 149; the
// * daily sweep fills it for every active site, and performance checks refresh
// * it opportunistically. Returns nil, nil when no capture exists: absence is
// * a state the card renders (its rails fallback), never an error.
func (c *Client) GetLatestPagePreview(ctx context.Context, siteID string) (*PagePreview, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT screenshot, width, height, strategy, captured_at
		FROM site_captures
		WHERE site_id = $1 AND status = 'ok' AND screenshot IS NOT NULL
		ORDER BY (strategy = 'desktop') DESC, captured_at DESC
		LIMIT 1
	`
	var p PagePreview
	var w, h *int
	err := c.getDB().QueryRowContext(ctx, query, siteID).Scan(&p.Screenshot, &w, &h, &p.Strategy, &p.CheckedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get latest page preview: %w", err)
	}
	if w != nil {
		p.Width = *w
	}
	if h != nil {
		p.Height = *h
	}
	return &p, nil
}

// * DeleteExpiredPerformanceChecks removes pagespeed checks older than the given cutoff for a site
func (c *Client) DeleteExpiredPerformanceChecks(ctx context.Context, siteID string, cutoff time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()

	query := `DELETE FROM performance_checks WHERE site_id = $1 AND checked_at < $2`
	result, err := c.getDB().ExecContext(ctx, query, siteID, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete expired pagespeed checks: %w", err)
	}
	return result.RowsAffected()
}

// * GetLastManualCheckTime returns the checked_at time of the most recent manual check for a site
func (c *Client) GetLastManualCheckTime(ctx context.Context, siteID string) (*time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT checked_at FROM performance_checks
		WHERE site_id = $1 AND triggered_by = 'manual'
		ORDER BY checked_at DESC
		LIMIT 1
	`
	var checkedAt time.Time
	err := c.getDB().QueryRowContext(ctx, query, siteID).Scan(&checkedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get last manual check time: %w", err)
	}
	return &checkedAt, nil
}

// * performanceConfigMinLead is how far ahead UpsertPerformanceConfigScheduled insists next_check_at is.
const performanceConfigMinLead = time.Hour

// * UpsertPerformanceConfigScheduled enables a site's performance checks on a schedule that is NOT due now, with the
// * row's created_at as given. UpsertPerformanceConfig sets next_check_at = NOW() on enabling, which makes the site due
// * at once for the real Checker (census pg-surfaces T6), and a NULL or past next_check_at is due too and renders as
// * "shortly". The demo generator keeps its own checks, so its config must read as a daily schedule with a next check
// * hours away, whatever happens to the fence around it.
// *
// * nextCheckAt must be at least an hour after the caller's clock (an earlier value is an error, not a clamp: a
// * generator that computed it wrong should hear so). A repeat rewrites enabled, frequency and next_check_at; the
// * row's created_at stays the first one.
func (c *Client) UpsertPerformanceConfigScheduled(ctx context.Context, siteID, frequency string, nextCheckAt, createdAt time.Time) error {
	if _, err := uuid.Parse(siteID); err != nil {
		return fmt.Errorf("upsert performance config scheduled: site id %q is not a uuid", siteID)
	}
	if createdAt.IsZero() {
		return errors.New("upsert performance config scheduled: created_at is required")
	}
	if earliest := time.Now().Add(performanceConfigMinLead); nextCheckAt.Before(earliest) {
		return fmt.Errorf("upsert performance config scheduled: next_check_at %s is less than %s ahead (a check that is due is run by the real checker)",
			nextCheckAt.UTC().Format(time.RFC3339), performanceConfigMinLead)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO performance_config (site_id, enabled, frequency, next_check_at, created_at, updated_at)
		VALUES ($1, true, $2, $3, $4, $4)
		ON CONFLICT (site_id) DO UPDATE SET
			enabled = true,
			frequency = EXCLUDED.frequency,
			next_check_at = EXCLUDED.next_check_at,
			updated_at = NOW()
	`, siteID, frequency, nextCheckAt, createdAt)
	if err != nil {
		return fmt.Errorf("upsert performance config scheduled: %w", err)
	}
	return nil
}
