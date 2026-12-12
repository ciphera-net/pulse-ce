package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// * What the checker saw on a check (migration 310; the Uptime module's phase 2, rulings R17, R23, R24): kept for
// * the check that opens an incident, so the incident popup can show the request's steps as a timeline and the answer
// * behind "Show the raw answer". internal/uptime/seen.go measures and captures it.

// * UptimeCheckStep is one step of a check's request: its name (dns, connect, tls, wait, download), how long it took in
// * milliseconds, and whether it is where the request failed (then Ms is how long it ran until it did).
type UptimeCheckStep struct {
	Step   string `json:"step"`
	Ms     int    `json:"ms"`
	Failed bool   `json:"failed,omitempty"`
}

// * UptimeCheckSeen is what the checker saw on one check: the request's steps as far as they went and, when an answer
// * came back, its status line, its headers (names in lower case, Set-Cookie left out) and the first 2 KB of its body,
// * BodyCut when there was more. StatusLine, Headers and Body are nil when nothing came back.
type UptimeCheckSeen struct {
	CheckID    string            `json:"check_id"`
	Steps      []UptimeCheckStep `json:"steps"`
	StatusLine *string           `json:"status_line"`
	Headers    [][2]string       `json:"headers"`
	Body       *string           `json:"body"`
	BodyCut    bool              `json:"body_cut"`
	// * Picture is the page the checker got, as the lighthouse runner rendered it once the incident opened (migration
	// * 312): a WebP data URI with its size, nil until it is taken and for a check that got no answer.
	Picture       *string `json:"picture"`
	PictureWidth  *int    `json:"picture_width"`
	PictureHeight *int    `json:"picture_height"`
}

// * InsertUptimeCheckSeen keeps what the checker saw on the check checkID. The checker calls it after the check's own
// * insert, for the check that opens an incident only, and logs a failure: a check is never lost for want of its
// * details. A second call for the same check changes nothing.
func (c *Client) InsertUptimeCheckSeen(ctx context.Context, checkID string, seen *UptimeCheckSeen) error {
	if seen == nil {
		return nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	steps := seen.Steps
	if steps == nil {
		steps = []UptimeCheckStep{}
	}
	stepsJSON, err := json.Marshal(steps)
	if err != nil {
		return fmt.Errorf("insert uptime check seen: steps: %w", err)
	}
	var headersJSON []byte
	if seen.Headers != nil {
		if headersJSON, err = json.Marshal(seen.Headers); err != nil {
			return fmt.Errorf("insert uptime check seen: headers: %w", err)
		}
	}
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO uptime_check_seen (check_id, steps, status_line, headers, body, body_cut)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (check_id) DO NOTHING
	`, checkID, stepsJSON, seen.StatusLine, nullableJSON(headersJSON), seen.Body, seen.BodyCut); err != nil {
		return fmt.Errorf("insert uptime check seen: %w", err)
	}
	return nil
}

// * GetUptimeCheckSeen is what the checker saw on the check checkID of the site's monitor monitorID, or nil when
// * nothing was kept for it: an up check, a check that opened no incident, or one made before migration 310.
func (c *Client) GetUptimeCheckSeen(ctx context.Context, siteID, monitorID, checkID string) (*UptimeCheckSeen, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var (
		seen        UptimeCheckSeen
		stepsJSON   []byte
		headersJSON []byte
	)
	err := c.getDB().QueryRowContext(ctx, `
		SELECT s.check_id, s.steps, s.status_line, s.headers, s.body, s.body_cut, s.picture, s.picture_width, s.picture_height
		FROM uptime_check_seen s
		JOIN uptime_checks c ON c.id = s.check_id
		JOIN uptime_monitors m ON m.id = c.monitor_id
		WHERE s.check_id = $1 AND m.id = $2 AND m.site_id = $3
	`, checkID, monitorID, siteID).Scan(&seen.CheckID, &stepsJSON, &seen.StatusLine, &headersJSON, &seen.Body, &seen.BodyCut,
		&seen.Picture, &seen.PictureWidth, &seen.PictureHeight)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get uptime check seen: %w", err)
	}
	if err := json.Unmarshal(stepsJSON, &seen.Steps); err != nil {
		return nil, fmt.Errorf("get uptime check seen: steps: %w", err)
	}
	if headersJSON != nil {
		if err := json.Unmarshal(headersJSON, &seen.Headers); err != nil {
			return nil, fmt.Errorf("get uptime check seen: headers: %w", err)
		}
	}
	return &seen, nil
}

// * MaxUptimePictureLen is the longest picture kept, in characters of its data URI (the table holds the same bound,
// * migration 312): a page taller than that is not kept rather than stored at any size.
const MaxUptimePictureLen = 3_000_000

// * SetUptimeCheckPicture puts the picture of the page the checker got on the check's row of what it saw (migration
// * 312). It changes nothing for a check with no such row.
func (c *Client) SetUptimeCheckPicture(ctx context.Context, checkID, picture string, width, height int) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE uptime_check_seen SET picture = $2, picture_width = $3, picture_height = $4, picture_at = NOW()
		WHERE check_id = $1
	`, checkID, picture, width, height); err != nil {
		return fmt.Errorf("set uptime check picture: %w", err)
	}
	return nil
}

// * UptimePictureTakenSince says whether a picture was taken for any check of the monitor since the instant: the
// * pictures' pace (at most one an hour for a check, performance.IncidentPictures), so a check that goes down and up
// * every few minutes does not keep the runner busy.
func (c *Client) UptimePictureTakenSince(ctx context.Context, monitorID string, since time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var taken bool
	if err := c.getDB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM uptime_check_seen s JOIN uptime_checks c ON c.id = s.check_id
			WHERE c.monitor_id = $1 AND s.picture_at >= $2
		)
	`, monitorID, since).Scan(&taken); err != nil {
		return false, fmt.Errorf("uptime picture taken since: %w", err)
	}
	return taken, nil
}
