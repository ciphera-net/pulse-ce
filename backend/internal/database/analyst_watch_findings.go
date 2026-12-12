package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// AnalystWatchFindingDays is how long a finding is kept (design §12, option A1, picked 14-11-2026).
const AnalystWatchFindingDays = 90

// AnalystWatchFinding is Analyst's explanation of a change its weekly watcher opened (migration 273). Answer is nil
// unless Outcome is "answered"; Outcome is "pending" until the question has run.
type AnalystWatchFinding struct {
	ID        string          `json:"id"`
	SiteID    string          `json:"site_id"`
	EpisodeID string          `json:"-"`
	Week      string          `json:"week"`
	Direction string          `json:"direction"`
	Visitors  int             `json:"visitors"`
	Usual     float64         `json:"usual"`
	Change    float64         `json:"change"`
	Question  string          `json:"question"`
	Answer    *string         `json:"answer"`
	Outcome   string          `json:"outcome"`
	Steps     json.RawMessage `json:"steps"`
	FollowUps []string        `json:"follow_ups,omitempty"`
	Tokens    int             `json:"-"`
	Attempts  int             `json:"-"`
	CreatedAt time.Time       `json:"created_at"`
}

// AnalystWatchExplanation is what one attempt at a finding's question returned.
type AnalystWatchExplanation struct {
	Outcome   string
	Answer    *string
	Steps     json.RawMessage
	FollowUps []string
	Tokens    int
}

const findingColumns = `id, site_id, episode_id, to_char(week, 'YYYY-MM-DD'), direction, visitors, usual, change, question,
	answer, outcome, steps, follow_ups, tokens, attempts, created_at`

func scanFinding(row interface{ Scan(...any) error }) (AnalystWatchFinding, error) {
	var f AnalystWatchFinding
	var steps, followUps []byte
	if err := row.Scan(&f.ID, &f.SiteID, &f.EpisodeID, &f.Week, &f.Direction, &f.Visitors, &f.Usual, &f.Change, &f.Question,
		&f.Answer, &f.Outcome, &steps, &followUps, &f.Tokens, &f.Attempts, &f.CreatedAt); err != nil {
		return f, err
	}
	f.Steps = json.RawMessage(steps)
	if len(followUps) > 0 {
		if err := json.Unmarshal(followUps, &f.FollowUps); err != nil {
			return f, fmt.Errorf("follow-ups: %w", err)
		}
	}
	return f, nil
}

// AnalystWatchEpisodeToNote is an episode the watcher opened that has no finding yet, with its site's domain and the
// figures of the week it opened in.
type AnalystWatchEpisodeToNote struct {
	EpisodeID string
	SiteID    string
	Domain    string
	Direction string
	Week      string
	Visitors  int
	Usual     float64
	Change    float64
}

// AnalystWatchEpisodesToNote returns the episodes opened at or after since that have no finding, were not held by the
// fleet check, and belong to a live site, oldest first: the explanations still to write. The work is derived from
// the tables on every pass (level-triggered), so a pass that stopped between recording an episode and noting its
// finding loses nothing.
func (c *Client) AnalystWatchEpisodesToNote(ctx context.Context, since time.Time) ([]AnalystWatchEpisodeToNote, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT e.id, e.site_id, s.domain, e.direction, to_char(e.opened_week, 'YYYY-MM-DD'), v.visitors, v.usual, v.change
		FROM analyst_watch_episodes e
		JOIN sites s ON s.id = e.site_id AND s.deleted_at IS NULL
		JOIN analyst_watch_verdicts v ON v.site_id = e.site_id AND v.week = e.opened_week AND v.judged
		LEFT JOIN analyst_watch_findings f ON f.episode_id = e.id
		WHERE f.id IS NULL AND e.opened_at >= $1 AND e.closed_reason IS DISTINCT FROM 'fleet_hold'
		ORDER BY e.opened_at ASC`, since)
	if err != nil {
		return nil, fmt.Errorf("analyst watch episodes to note: %w", err)
	}
	defer rows.Close()
	var out []AnalystWatchEpisodeToNote
	for rows.Next() {
		var e AnalystWatchEpisodeToNote
		if err := rows.Scan(&e.EpisodeID, &e.SiteID, &e.Domain, &e.Direction, &e.Week, &e.Visitors, &e.Usual, &e.Change); err != nil {
			return nil, fmt.Errorf("analyst watch episodes to note: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EnsureAnalystWatchFinding writes a pending finding for an episode, once: a second call for the same episode
// changes nothing and returns false. The episode is the dedup key (one explanation per change).
func (c *Client) EnsureAnalystWatchFinding(ctx context.Context, f AnalystWatchFinding) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		INSERT INTO analyst_watch_findings (site_id, episode_id, week, direction, visitors, usual, change, question)
		VALUES ($1, $2, $3::date, $4, $5, $6, $7, $8)
		ON CONFLICT (episode_id) DO NOTHING`,
		f.SiteID, f.EpisodeID, f.Week, f.Direction, f.Visitors, f.Usual, f.Change, f.Question)
	if err != nil {
		return false, fmt.Errorf("ensure analyst watch finding for episode %s: %w", f.EpisodeID, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// AnalystWatchFindingsToExplain returns the findings still to explain, oldest first: pending ones, and failed ones
// below maxAttempts. A withheld finding is never explained.
func (c *Client) AnalystWatchFindingsToExplain(ctx context.Context, maxAttempts int) ([]AnalystWatchFinding, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+findingColumns+`
		FROM analyst_watch_findings
		WHERE withheld_at IS NULL
		  AND (outcome = 'pending' OR (outcome = 'error' AND attempts < $1))
		ORDER BY created_at ASC`, maxAttempts)
	if err != nil {
		return nil, fmt.Errorf("analyst watch findings to explain: %w", err)
	}
	defer rows.Close()
	var out []AnalystWatchFinding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("analyst watch findings to explain: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SaveAnalystWatchExplanation records one attempt at a finding's question. It changes only a finding still waiting
// for one (pending or failed, not withheld), so a late attempt can never overwrite an answer or a hold.
func (c *Client) SaveAnalystWatchExplanation(ctx context.Context, id string, e AnalystWatchExplanation) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	steps := e.Steps
	if len(steps) == 0 {
		steps = json.RawMessage("[]")
	}
	followUps := []byte("[]")
	if len(e.FollowUps) > 0 {
		b, err := json.Marshal(e.FollowUps)
		if err != nil {
			return false, fmt.Errorf("save analyst watch explanation: %w", err)
		}
		followUps = b
	}
	answer := e.Answer
	if e.Outcome != "answered" {
		answer = nil
	}
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE analyst_watch_findings
		   SET outcome = $2, answer = $3, steps = $4, follow_ups = $5, tokens = tokens + $6,
		       attempts = attempts + 1, updated_at = now()
		 WHERE id = $1 AND withheld_at IS NULL AND outcome IN ('pending', 'error')`,
		id, e.Outcome, answer, []byte(steps), followUps, e.Tokens)
	if err != nil {
		return false, fmt.Errorf("save analyst watch explanation %s: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// AnalystWatchFindings returns a site's findings since a moment, newest first, without the withheld ones: the list
// on the Analyst page (A1). Steps are left out (the list shows none); one finding is read whole with
// AnalystWatchFindingByID.
func (c *Client) AnalystWatchFindings(ctx context.Context, siteID string, since time.Time) ([]AnalystWatchFinding, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+findingColumns+`
		FROM analyst_watch_findings
		WHERE site_id = $1 AND created_at >= $2 AND withheld_at IS NULL
		ORDER BY created_at DESC`, siteID, since)
	if err != nil {
		return nil, fmt.Errorf("analyst watch findings: %w", err)
	}
	defer rows.Close()
	var out []AnalystWatchFinding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("analyst watch findings: %w", err)
		}
		f.Steps = nil
		out = append(out, f)
	}
	return out, rows.Err()
}

// AnalystWatchFindingByID returns one of a site's findings, or nil when there is none: another site's, withheld, or
// older than since.
func (c *Client) AnalystWatchFindingByID(ctx context.Context, siteID, id string, since time.Time) (*AnalystWatchFinding, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	f, err := scanFinding(c.getDB().QueryRowContext(ctx, `
		SELECT `+findingColumns+`
		FROM analyst_watch_findings
		WHERE id = $1 AND site_id = $2 AND created_at >= $3 AND withheld_at IS NULL`, id, siteID, since))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("analyst watch finding %s: %w", id, err)
	}
	return &f, nil
}

// AnalystWatchFindingsForWeek returns a week's findings for some sites, oldest first, without the withheld ones: what a
// workspace's Monday summary states (options round B4). Steps are left out: the email carries only measured figures.
func (c *Client) AnalystWatchFindingsForWeek(ctx context.Context, siteIDs []string, week string) ([]AnalystWatchFinding, error) {
	if len(siteIDs) == 0 {
		return nil, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+findingColumns+`
		FROM analyst_watch_findings
		WHERE site_id = ANY($1::uuid[]) AND week = $2::date AND withheld_at IS NULL
		ORDER BY created_at, id`, pq.Array(siteIDs), week)
	if err != nil {
		return nil, fmt.Errorf("analyst watch findings for week %s: %w", week, err)
	}
	defer rows.Close()
	var out []AnalystWatchFinding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, fmt.Errorf("analyst watch findings for week %s: %w", week, err)
		}
		f.Steps = nil
		out = append(out, f)
	}
	return out, rows.Err()
}

// PurgeAnalystWatchFindings deletes findings created before the cutoff and returns how many went.
func (c *Client) PurgeAnalystWatchFindings(ctx context.Context, before time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, "DELETE FROM analyst_watch_findings WHERE created_at < $1", before)
	if err != nil {
		return 0, fmt.Errorf("purge analyst watch findings: %w", err)
	}
	return res.RowsAffected()
}
