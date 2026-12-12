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

// The dittofeed_outbox and latency_probes data layer (migration 254; plan
// an internal note, "Phase 5 step 2 and Waves 2–3: the build").
//
// Every event pulse-backend tells Dittofeed about is written here first and deleted once Dittofeed accepted it, so it
// survives Dittofeed being down or restarting. Both replicas drain: a claim LEASES its rows (moves next_attempt_at
// out by DittofeedOutboxLease) instead of holding a transaction across the HTTP call, so a send that dies with its pod
// is retried by the other replica once the lease runs out, and Dittofeed's messageId makes that resend harmless.

// DittofeedOutboxLease is how long a claimed row stays out of every other claim: longer than one send can take.
const DittofeedOutboxLease = 30 * time.Second

// DittofeedTrack is one event as the outbox holds it. MessageID is the logical event's key (the type's Iris dedup
// key, or a probe's own id); properties carry ids, counts and times only, never a name, domain or address.
type DittofeedTrack struct {
	MessageID  string
	UserID     string
	Event      string
	Properties map[string]any
	OccurredAt time.Time
}

// DittofeedOutboxRow is a claimed row.
type DittofeedOutboxRow struct {
	ID int64
	DittofeedTrack
	Attempts int
}

type outboxExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// EnqueueDittofeedTrack writes one event, and reports whether it is new: the same message_id written again is a no-op
// (a producer that runs twice for one fact enqueues it once).
func (c *Client) EnqueueDittofeedTrack(ctx context.Context, t DittofeedTrack) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return enqueueDittofeedTrack(ctx, c.getDB(), t)
}

func enqueueDittofeedTrack(ctx context.Context, db outboxExecer, t DittofeedTrack) (bool, error) {
	if t.MessageID == "" || t.UserID == "" || t.Event == "" || t.OccurredAt.IsZero() {
		return false, errors.New("enqueue dittofeed track: message id, user id, event and occurred_at are required")
	}
	props := t.Properties
	if props == nil {
		props = map[string]any{}
	}
	raw, err := json.Marshal(props)
	if err != nil {
		return false, fmt.Errorf("enqueue dittofeed track: marshal properties: %w", err)
	}
	res, err := db.ExecContext(ctx, `
		INSERT INTO dittofeed_outbox (message_id, user_id, event, properties, occurred_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (message_id) DO NOTHING`,
		t.MessageID, t.UserID, t.Event, raw, t.OccurredAt.UTC())
	if err != nil {
		return false, fmt.Errorf("enqueue dittofeed track: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("enqueue dittofeed track: rows affected: %w", err)
	}
	return n == 1, nil
}

// ClaimDittofeedOutbox leases up to limit due rows, oldest first. A row another replica holds (locked or leased) is
// skipped, never waited on.
func (c *Client) ClaimDittofeedOutbox(ctx context.Context, limit int) ([]DittofeedOutboxRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		UPDATE dittofeed_outbox
		   SET next_attempt_at = NOW() + make_interval(secs => $2)
		 WHERE id IN (SELECT id FROM dittofeed_outbox
		               WHERE dead_lettered_at IS NULL AND next_attempt_at <= NOW()
		               ORDER BY next_attempt_at, id
		               LIMIT $1
		               FOR UPDATE SKIP LOCKED)
		RETURNING id, message_id, user_id, event, properties, occurred_at, attempts`,
		limit, DittofeedOutboxLease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim dittofeed outbox: %w", err)
	}
	defer rows.Close()
	var out []DittofeedOutboxRow
	for rows.Next() {
		var (
			r   DittofeedOutboxRow
			raw []byte
		)
		if err := rows.Scan(&r.ID, &r.MessageID, &r.UserID, &r.Event, &raw, &r.OccurredAt, &r.Attempts); err != nil {
			return nil, fmt.Errorf("claim dittofeed outbox: scan: %w", err)
		}
		if err := json.Unmarshal(raw, &r.Properties); err != nil {
			return nil, fmt.Errorf("claim dittofeed outbox: row %d properties: %w", r.ID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteDittofeedOutboxRows removes rows Dittofeed accepted.
func (c *Client) DeleteDittofeedOutboxRows(ctx context.Context, ids []int64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM dittofeed_outbox WHERE id = ANY($1)`, pq.Array(ids)); err != nil {
		return fmt.Errorf("delete dittofeed outbox rows: %w", err)
	}
	return nil
}

// DeferDittofeedOutboxRows schedules the next attempt after a failure that can pass: 1, 2, 4 … seconds, capped at a
// minute (the exponent is capped too, so attempts can grow without bound). Rows retry until delivered; staleness is
// the oldest-row alert's job.
func (c *Client) DeferDittofeedOutboxRows(ctx context.Context, ids []int64, lastError string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE dittofeed_outbox
		   SET attempts = attempts + 1,
		       next_attempt_at = NOW() + LEAST(POWER(2, LEAST(attempts, 6)) * interval '1 second', interval '60 seconds'),
		       last_error = NULLIF($2, '')
		 WHERE id = ANY($1)`, pq.Array(ids), lastError); err != nil {
		return fmt.Errorf("defer dittofeed outbox rows: %w", err)
	}
	return nil
}

// DeadLetterDittofeedOutboxRows parks rows Dittofeed refused for good (a 4xx: a producer bug), where a human looks.
func (c *Client) DeadLetterDittofeedOutboxRows(ctx context.Context, ids []int64, lastError string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE dittofeed_outbox
		   SET dead_lettered_at = NOW(), attempts = attempts + 1, last_error = NULLIF($2, '')
		 WHERE id = ANY($1) AND dead_lettered_at IS NULL`, pq.Array(ids), lastError); err != nil {
		return fmt.Errorf("dead-letter dittofeed outbox rows: %w", err)
	}
	return nil
}

// DittofeedOutboxStats feeds the gauges: rows waiting, the oldest one's age, and dead letters.
func (c *Client) DittofeedOutboxStats(ctx context.Context) (depth int, oldestAgeSeconds float64, deadLetters int, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	err = c.getDB().QueryRowContext(ctx, `
		SELECT count(*) FILTER (WHERE dead_lettered_at IS NULL),
		       COALESCE(EXTRACT(EPOCH FROM (NOW() - MIN(created_at) FILTER (WHERE dead_lettered_at IS NULL))), 0),
		       count(*) FILTER (WHERE dead_lettered_at IS NOT NULL)
		  FROM dittofeed_outbox`).Scan(&depth, &oldestAgeSeconds, &deadLetters)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("dittofeed outbox stats: %w", err)
	}
	return depth, oldestAgeSeconds, deadLetters, nil
}

// LatencyProbeEvent is the latency probe's Dittofeed event: the "Probe: latency" journey's entry key.
const LatencyProbeEvent = "latency_probe"

// DittofeedMessage is a message routed through Dittofeed: the Iris request its producer built, kept here so Dittofeed
// never holds a name, and what became of it.
type DittofeedMessage struct {
	MessageID   string
	TypeKey     string
	OrgID       string
	Request     json.RawMessage
	CreatedAt   time.Time
	DeliveredAt *time.Time
	Outcome     string
}

// Message outcomes (dittofeed_messages.outcome).
const (
	DittofeedMessageProduced = "produced" // the message path produced it to Iris
	DittofeedMessageSkipped  = "skipped"  // a kill switch was engaged when it came back, or what it says no longer held
	DittofeedMessageFallback = "fallback" // still undelivered after the bound: produced directly
	// Iris already held the dedup key when the message was first routed: recorded delivered, no journey started.
	DittofeedMessageAlreadyInIris = "already_in_iris"
)

// StoreDittofeedMessage records a routed message and writes its outbox row in one transaction: the event is the type
// key, the user the workspace, the message id the dedup key. A message already stored writes nothing: its outbox row
// may already be sent and deleted, and a second row would start a second journey run for it (measured 06-11-2026: both
// replicas produce some facts, and the late copy's run came back `duplicate`). It reports whether the message is new.
func (c *Client) StoreDittofeedMessage(ctx context.Context, messageID, typeKey, orgID string, request json.RawMessage, occurredAt time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("store dittofeed message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO dittofeed_messages (message_id, type_key, org_id, request)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (message_id) DO NOTHING`, messageID, typeKey, orgID, []byte(request))
	if err != nil {
		return false, fmt.Errorf("store dittofeed message: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store dittofeed message: rows affected: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	if _, err := enqueueDittofeedTrack(ctx, tx, DittofeedTrack{
		MessageID: messageID, UserID: orgID, Event: typeKey, OccurredAt: occurredAt,
	}); err != nil {
		return false, fmt.Errorf("store dittofeed message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store dittofeed message: commit: %w", err)
	}
	return n == 1, nil
}

// DittofeedMessageOutcome reads what is stored under messageID: whether a row exists, and its outcome ("" while it is
// undelivered). The chokepoint reads it before asking Iris, so a repeat of a stored fact costs no call.
func (c *Client) DittofeedMessageOutcome(ctx context.Context, messageID string) (bool, string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var outcome sql.NullString
	err := c.getDB().QueryRowContext(ctx, `SELECT outcome FROM dittofeed_messages WHERE message_id = $1`, messageID).
		Scan(&outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("dittofeed message outcome: %w", err)
	}
	return true, outcome.String, nil
}

// RecordDittofeedMessageInIris records a message whose dedup key Iris already held when it was first routed: stored
// delivered, outcome already_in_iris, and NO outbox row, so no journey runs for it. Its repeats find the row and ask
// nobody until the purge (30 days), after which one more lookup records it again. A row already there (a replica got
// there first, routed or recorded) is kept. It reports whether the row is new.
func (c *Client) RecordDittofeedMessageInIris(ctx context.Context, messageID, typeKey, orgID string, request json.RawMessage) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		INSERT INTO dittofeed_messages (message_id, type_key, org_id, request, delivered_at, outcome)
		VALUES ($1, $2, $3, $4, NOW(), $5)
		ON CONFLICT (message_id) DO NOTHING`, messageID, typeKey, orgID, []byte(request), DittofeedMessageAlreadyInIris)
	if err != nil {
		return false, fmt.Errorf("record dittofeed message already in iris: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record dittofeed message already in iris: rows affected: %w", err)
	}
	return n == 1, nil
}

// ErrNoSuchDittofeedMessage is the answer for a message id nothing was routed under (or one already purged).
var ErrNoSuchDittofeedMessage = errors.New("no such dittofeed message")

// GetDittofeedMessage reads one routed message.
func (c *Client) GetDittofeedMessage(ctx context.Context, messageID string) (*DittofeedMessage, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var (
		m         DittofeedMessage
		raw       []byte
		delivered sql.NullTime
		outcome   sql.NullString
	)
	err := c.getDB().QueryRowContext(ctx, `
		SELECT message_id, type_key, org_id, request, created_at, delivered_at, outcome
		  FROM dittofeed_messages WHERE message_id = $1`, messageID).
		Scan(&m.MessageID, &m.TypeKey, &m.OrgID, &raw, &m.CreatedAt, &delivered, &outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSuchDittofeedMessage
	}
	if err != nil {
		return nil, fmt.Errorf("get dittofeed message: %w", err)
	}
	m.Request = raw
	if delivered.Valid {
		t := delivered.Time
		m.DeliveredAt = &t
	}
	m.Outcome = outcome.String
	return &m, nil
}

// ClaimDittofeedMessage marks a message delivered with an outcome, and reports whether THIS call did: only one of the
// message path and the safety net can claim a message, so it is produced at most once from here (Iris's dedup key is
// the backstop). Claim first, then produce.
func (c *Client) ClaimDittofeedMessage(ctx context.Context, messageID, outcome string, at time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE dittofeed_messages SET delivered_at = $3, outcome = $2
		 WHERE message_id = $1 AND delivered_at IS NULL`, messageID, outcome, at.UTC())
	if err != nil {
		return false, fmt.Errorf("claim dittofeed message: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim dittofeed message: rows affected: %w", err)
	}
	return n == 1, nil
}

// ListUndeliveredDittofeedMessages lists messages created before cutoff that nothing has delivered yet, oldest first.
func (c *Client) ListUndeliveredDittofeedMessages(ctx context.Context, cutoff time.Time, limit int) ([]DittofeedMessage, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT message_id, type_key, org_id, request, created_at
		  FROM dittofeed_messages
		 WHERE delivered_at IS NULL AND created_at < $1
		 ORDER BY created_at LIMIT $2`, cutoff.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("list undelivered dittofeed messages: %w", err)
	}
	defer rows.Close()
	var out []DittofeedMessage
	for rows.Next() {
		var (
			m   DittofeedMessage
			raw []byte
		)
		if err := rows.Scan(&m.MessageID, &m.TypeKey, &m.OrgID, &raw, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("list undelivered dittofeed messages: scan: %w", err)
		}
		m.Request = raw
		out = append(out, m)
	}
	return out, rows.Err()
}

// DittofeedMessagesStats feeds the gauges: messages not yet delivered, and the oldest one's age.
func (c *Client) DittofeedMessagesStats(ctx context.Context) (undelivered int, oldestAgeSeconds float64, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	err = c.getDB().QueryRowContext(ctx, `
		SELECT count(*), COALESCE(EXTRACT(EPOCH FROM (NOW() - MIN(created_at))), 0)
		  FROM dittofeed_messages WHERE delivered_at IS NULL`).Scan(&undelivered, &oldestAgeSeconds)
	if err != nil {
		return 0, 0, fmt.Errorf("dittofeed messages stats: %w", err)
	}
	return undelivered, oldestAgeSeconds, nil
}

// PurgeDittofeedMessages deletes messages delivered before cutoff.
func (c *Client) PurgeDittofeedMessages(ctx context.Context, cutoff time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM dittofeed_messages WHERE delivered_at < $1`, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("purge dittofeed messages: %w", err)
	}
	return res.RowsAffected()
}
