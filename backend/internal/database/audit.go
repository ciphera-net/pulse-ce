package database

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// * AuditLogEntry represents a single org audit log row (immutable, append-only)
type AuditLogEntry struct {
	ID           string          `json:"id"`
	OrgID        string          `json:"org_id"`
	ActorID      *string         `json:"actor_id,omitempty"`
	ActorEmail   *string         `json:"actor_email,omitempty"`
	Action       string          `json:"action"`
	ResourceType string          `json:"resource_type"`
	OccurredAt   time.Time       `json:"occurred_at"`
	Payload      json.RawMessage `json:"payload,omitempty"`
}

// * InsertAuditLog appends an audit log entry. actorID and actorEmail may be nil for system actions.
func (c *Client) InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// * Generate a short 12-char hex ID (6 bytes) to reduce collision risk
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		// * Fallback if crypto/rand fails - use first 6 bytes of UUID
		// * Note: UUIDs are 16 bytes, so taking first 6 bytes is safe and random enough for fallback
		u := uuid.New()
		copy(b, u[:6])
	}
	id := hex.EncodeToString(b)

	var payloadJSON []byte
	if payload != nil {
		var err error
		payloadJSON, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	var payloadArg interface{} = nil
	if len(payloadJSON) > 0 {
		payloadArg = payloadJSON
	}
	query := `
		INSERT INTO org_audit_log (id, org_id, actor_id, actor_email, action, resource_type, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`
	_, err := c.getDB().ExecContext(ctx, query, id, orgID, actorID, actorEmail, action, resourceType, payloadArg)
	return err
}

// * ListAuditLogFilter holds optional filters for listing audit log entries
type ListAuditLogFilter struct {
	Action    string
	LogID     string
	StartDate *time.Time
	EndDate   *time.Time
}

// * ListAuditLog returns paginated audit log entries for an org. total is the full count matching filters.
func (c *Client) ListAuditLog(ctx context.Context, orgID string, limit, offset int, filter *ListAuditLogFilter) ([]*AuditLogEntry, int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// * Build base WHERE and args for both count and list
	args := []interface{}{orgID}
	argIdx := 2
	where := "WHERE org_id = $1"
	if filter != nil {
		if filter.Action != "" {
			where += " AND action = $" + strconv.Itoa(argIdx)
			args = append(args, filter.Action)
			argIdx++
		}
		if filter.LogID != "" {
			where += " AND id = $" + strconv.Itoa(argIdx)
			args = append(args, filter.LogID)
			argIdx++
		}
		if filter.StartDate != nil {
			where += " AND occurred_at >= $" + strconv.Itoa(argIdx)
			args = append(args, *filter.StartDate)
			argIdx++
		}
		if filter.EndDate != nil {
			where += " AND occurred_at <= $" + strconv.Itoa(argIdx)
			args = append(args, *filter.EndDate)
			argIdx++
		}
	}

	// * Count total matching rows
	countQuery := "SELECT COUNT(*) FROM org_audit_log " + where
	var total int
	err := c.getDB().QueryRowContext(ctx, countQuery, args...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	// * List with limit/offset (args already have filter values; append limit, offset)
	listArgs := append(args, limit, offset)
	listQuery := `
		SELECT id, org_id, actor_id, actor_email, action, resource_type, occurred_at, payload
		FROM org_audit_log
		` + where + `
		ORDER BY occurred_at DESC
		LIMIT $` + strconv.Itoa(argIdx) + ` OFFSET $` + strconv.Itoa(argIdx+1)
	rows, err := c.getDB().QueryContext(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	entries := make([]*AuditLogEntry, 0)
	for rows.Next() {
		var e AuditLogEntry
		var actorID, actorEmail sql.NullString
		var payloadBytes []byte
		err := rows.Scan(&e.ID, &e.OrgID, &actorID, &actorEmail, &e.Action, &e.ResourceType, &e.OccurredAt, &payloadBytes)
		if err != nil {
			return nil, 0, err
		}
		if actorID.Valid {
			e.ActorID = &actorID.String
		}
		if actorEmail.Valid {
			e.ActorEmail = &actorEmail.String
		}
		if len(payloadBytes) > 0 {
			e.Payload = payloadBytes
		}
		entries = append(entries, &e)
	}
	return entries, total, rows.Err()
}
