package database

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// The iris_outbox data layer (Phase 2 spec §4.3, migration 170). Rows exist
// only when the two in-line produce attempts failed: retryable ones drain on
// a 30s ticker; terminal ones park as dead-letters for a human.

// IrisOutboxRow is one spooled produce request.
type IrisOutboxRow struct {
	ID       int64
	Request  json.RawMessage
	DedupKey string
	Attempts int
}

// SpoolIrisProduce parks a failed produce. deadCode non-nil marks it a
// dead-letter (terminal — never retried); nil leaves it retryable.
func (c *Client) SpoolIrisProduce(ctx context.Context, request json.RawMessage, dedupKey string, deadCode *string, lastError string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var le *string
	if lastError != "" {
		le = &lastError
	}
	var deadAt *time.Time
	if deadCode != nil {
		now := time.Now().UTC()
		deadAt = &now
	}
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO iris_outbox (request, dedup_key, dead_lettered_at, dead_letter_code, last_error)
		VALUES ($1, $2, $3, $4, $5)`,
		request, dedupKey, deadAt, deadCode, le)
	if err != nil {
		return fmt.Errorf("spool iris produce: %w", err)
	}
	return nil
}

// ListDueIrisOutbox returns retryable rows whose attempt has come around.
func (c *Client) ListDueIrisOutbox(ctx context.Context, limit int) ([]IrisOutboxRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, request, dedup_key, attempts FROM iris_outbox
		 WHERE dead_lettered_at IS NULL AND next_attempt_at <= NOW()
		 ORDER BY next_attempt_at LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list due iris outbox: %w", err)
	}
	defer rows.Close()
	var out []IrisOutboxRow
	for rows.Next() {
		var r IrisOutboxRow
		if err := rows.Scan(&r.ID, &r.Request, &r.DedupKey, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteIrisOutboxRow removes a drained row (the produce succeeded or
// answered duplicate:true — same thing, thanks to the dedup key).
func (c *Client) DeleteIrisOutboxRow(ctx context.Context, id int64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `DELETE FROM iris_outbox WHERE id = $1`, id)
	return err
}

// DeferIrisOutboxRow schedules the next retry: LEAST(2^attempts * 30s, 15m).
// The inner LEAST(attempts, 5) caps the EXPONENT, not just the result —
// retry-forever means attempts grows without bound, and POWER(2, ~1000) is
// +Inf, which turns the interval arithmetic into an error and the row into a
// 30s-spin (2^5×30s already exceeds the 15m ceiling, so 5 loses nothing).
// Retryable rows retry forever — the dedup key makes that free; staleness is
// the age alert's job, never a silent give-up tier.
func (c *Client) DeferIrisOutboxRow(ctx context.Context, id int64, lastError string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		UPDATE iris_outbox
		   SET attempts = attempts + 1,
		       next_attempt_at = NOW() + LEAST(POWER(2, LEAST(attempts, 5)) * interval '30 seconds', interval '15 minutes'),
		       last_error = $2
		 WHERE id = $1`, id, lastError)
	return err
}

// DeadLetterIrisOutboxRow parks a row terminally (Iris ruled the request a
// producer bug; retrying cannot fix it).
func (c *Client) DeadLetterIrisOutboxRow(ctx context.Context, id int64, code, lastError string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		UPDATE iris_outbox
		   SET dead_lettered_at = NOW(), dead_letter_code = $2, last_error = $3
		 WHERE id = $1 AND dead_lettered_at IS NULL`, id, code, lastError)
	return err
}

// IrisOutboxStats feeds the depth/age gauges — the "Iris was down and nothing
// was lost" receipt.
func (c *Client) IrisOutboxStats(ctx context.Context) (depth int, oldestAgeSeconds float64, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	err = c.getDB().QueryRowContext(ctx, `
		SELECT count(*),
		       COALESCE(EXTRACT(EPOCH FROM (NOW() - MIN(created_at))), 0)
		  FROM iris_outbox WHERE dead_lettered_at IS NULL`).Scan(&depth, &oldestAgeSeconds)
	if err != nil {
		return 0, 0, fmt.Errorf("iris outbox stats: %w", err)
	}
	return depth, oldestAgeSeconds, nil
}
