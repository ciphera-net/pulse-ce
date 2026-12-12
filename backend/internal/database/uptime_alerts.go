package database

// * A check's alerts (the Uptime module's phase 7; rulings R42, R46 and R47 of 09-12-2026; migration 325): who
// * gets its outage emails, and its Slack, Discord and webhook destinations, which Pulse sends to itself
// * (internal/uptime/alerts.go) from the outbox uptime_alert_deliveries. Addresses and a webhook's signing secret are
// * stored sealed (internal/encryption, the app key): this layer stores and returns the sealed bytes, never a key.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// * UptimeAlertKinds is every destination a check can post to, in the popup's order.
var UptimeAlertKinds = []string{"slack", "discord", "webhook"}

// * UptimeAlertEmails is every choice of who gets a check's outage emails (round 6's Alerts part).
var UptimeAlertEmails = []string{"team", "admins", "me", "off"}

// * UptimeAlertOffAfter is how many dead deliveries in a row switch a destination off (R47: "the last 20 sends failed").
const UptimeAlertOffAfter = 20

// * UptimeAlertTarget is one of a check's destinations, its address and secret still sealed.
type UptimeAlertTarget struct {
	ID            string
	MonitorID     string
	Kind          string
	AddressSealed []byte
	SecretSealed  []byte
	Enabled       bool
	OffReason     *string
	Failures      int
	LastStatus    *int
	LastError     *string
	LastSentAt    *time.Time
}

// * UptimeAlertTargetWrite is one kind's wanted state, as the popup saves it. Remove deletes the destination (its
// * deliveries with it). Otherwise Enabled says whether it posts; AddressSealed nil keeps the stored address (a
// * destination switched off keeps its address, so turning it on again needs no retyping), a new one replaces it and
// * forgets its failures. SecretSealed is a new webhook's signing secret, used only when the row is created: an edit
// * keeps the secret the receiver was set up with.
type UptimeAlertTargetWrite struct {
	Kind          string
	Remove        bool
	Enabled       bool
	AddressSealed []byte
	SecretSealed  []byte
}

// * GetUptimeAlertTargets is a check's destinations, in the popup's order.
func (c *Client) GetUptimeAlertTargets(ctx context.Context, monitorID string) ([]UptimeAlertTarget, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, monitor_id, kind, address_sealed, secret_sealed, enabled, off_reason, failures, last_status,
			last_error, last_sent_at
		FROM uptime_alert_targets
		WHERE monitor_id = $1
		ORDER BY array_position(ARRAY['slack', 'discord', 'webhook'], kind)
	`, monitorID)
	if err != nil {
		return nil, fmt.Errorf("get uptime alert targets: %w", err)
	}
	defer rows.Close()
	out := []UptimeAlertTarget{}
	for rows.Next() {
		var t UptimeAlertTarget
		if err := rows.Scan(&t.ID, &t.MonitorID, &t.Kind, &t.AddressSealed, &t.SecretSealed, &t.Enabled, &t.OffReason,
			&t.Failures, &t.LastStatus, &t.LastError, &t.LastSentAt); err != nil {
			return nil, fmt.Errorf("get uptime alert targets: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// * GetUptimeAlertsOff is, for each of a site's checks, the destinations Pulse switched off after failed sends: what
// * the check's line says (R47). Nothing sealed is read.
func (c *Client) GetUptimeAlertsOff(ctx context.Context, siteID string) (map[string][]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT t.monitor_id, t.kind
		FROM uptime_alert_targets t
		JOIN uptime_monitors m ON m.id = t.monitor_id
		WHERE m.site_id = $1 AND t.off_reason = 'failed'
		ORDER BY t.monitor_id, array_position(ARRAY['slack', 'discord', 'webhook'], t.kind)
	`, siteID)
	if err != nil {
		return nil, fmt.Errorf("get uptime alerts off: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var monitorID, kind string
		if err := rows.Scan(&monitorID, &kind); err != nil {
			return nil, fmt.Errorf("get uptime alerts off: %w", err)
		}
		out[monitorID] = append(out[monitorID], kind)
	}
	return out, rows.Err()
}

// * WriteUptimeAlerts saves a check's alerts as the popup holds them, in one transaction: who gets its emails
// * (alertEmailUser is the member 'me' names, nil otherwise) and each kind's destination. A destination switched off,
// * by its owner or by Pulse, retires its pending deliveries: they are never sent late.
func (c *Client) WriteUptimeAlerts(ctx context.Context, monitorID, alertEmail string, alertEmailUser *string, writes []UptimeAlertTargetWrite) error {
	if !slices.Contains(UptimeAlertEmails, alertEmail) || (alertEmail == "me") != (alertEmailUser != nil) {
		return fmt.Errorf("write uptime alerts: email %q with user %v", alertEmail, alertEmailUser != nil)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE uptime_monitors SET alert_email = $2, alert_email_user = $3, updated_at = now() WHERE id = $1
		`, monitorID, alertEmail, alertEmailUser)
		if err != nil {
			return fmt.Errorf("write uptime alerts: email: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("write uptime alerts: no check %s", monitorID)
		}
		for _, w := range writes {
			if !slices.Contains(UptimeAlertKinds, w.Kind) {
				return fmt.Errorf("write uptime alerts: kind %q", w.Kind)
			}
			if err := writeUptimeAlertTarget(ctx, tx, monitorID, w); err != nil {
				return fmt.Errorf("write uptime alerts: %s: %w", w.Kind, err)
			}
		}
		return nil
	})
}

func writeUptimeAlertTarget(ctx context.Context, tx *sql.Tx, monitorID string, w UptimeAlertTargetWrite) error {
	if w.Remove {
		_, err := tx.ExecContext(ctx, `DELETE FROM uptime_alert_targets WHERE monitor_id = $1 AND kind = $2`, monitorID, w.Kind)
		return err
	}
	if w.AddressSealed != nil {
		// * NULL for every kind but a webhook: lib/pq sends a nil []byte as an empty bytea, not NULL, so the secret
		// * travels as an interface that is nil unless there is one (the table's check: only a webhook has a secret).
		var secret any
		if w.Kind == "webhook" {
			if w.SecretSealed == nil {
				return errors.New("a webhook needs its signing secret")
			}
			secret = w.SecretSealed
		}
		// * A new address: a new receiver, so its failures and Pulse's switch-off are forgotten. The secret stays.
		_, err := tx.ExecContext(ctx, `
			INSERT INTO uptime_alert_targets (monitor_id, kind, address_sealed, secret_sealed, enabled)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (monitor_id, kind) DO UPDATE SET
				address_sealed = EXCLUDED.address_sealed,
				secret_sealed = COALESCE(uptime_alert_targets.secret_sealed, EXCLUDED.secret_sealed),
				enabled = EXCLUDED.enabled, off_reason = NULL, failures = 0, last_status = NULL, last_error = NULL,
				updated_at = now()
		`, monitorID, w.Kind, w.AddressSealed, secret, w.Enabled)
		if err != nil {
			return err
		}
	} else {
		// * The stored address kept. Turned on (again): Pulse's switch-off and its failures are forgotten (R47: "Edit
		// * the check to turn them on again").
		_, err := tx.ExecContext(ctx, `
			UPDATE uptime_alert_targets SET
				enabled = $3,
				off_reason = CASE WHEN $3 THEN NULL ELSE off_reason END,
				failures = CASE WHEN $3 AND NOT enabled THEN 0 ELSE failures END,
				updated_at = now()
			WHERE monitor_id = $1 AND kind = $2
		`, monitorID, w.Kind, w.Enabled)
		if err != nil {
			return err
		}
	}
	if !w.Enabled {
		_, err := tx.ExecContext(ctx, `
			UPDATE uptime_alert_deliveries d SET state = 'dead', last_error = 'switched off'
			FROM uptime_alert_targets t
			WHERE t.id = d.target_id AND t.monitor_id = $1 AND t.kind = $2 AND d.state = 'pending'
		`, monitorID, w.Kind)
		return err
	}
	return nil
}

// * EnqueueUptimeAlerts writes one delivery for each of the check's destinations that posts, for one outage event,
// * keyed like its email (dedupKey): a second confirmation inside one outage writes nothing new. Answers how many it
// * wrote.
func (c *Client) EnqueueUptimeAlerts(ctx context.Context, monitorID, event, dedupKey string, facts []byte) (int, error) {
	if event != "check.down" && event != "check.up" {
		return 0, fmt.Errorf("enqueue uptime alerts: event %q", event)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		INSERT INTO uptime_alert_deliveries (target_id, dedup_key, event, facts)
		SELECT id, $2, $3, $4 FROM uptime_alert_targets WHERE monitor_id = $1 AND enabled
		ON CONFLICT (target_id, dedup_key) DO NOTHING
	`, monitorID, dedupKey, event, facts)
	if err != nil {
		return 0, fmt.Errorf("enqueue uptime alerts: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// * UptimeAlertDelivery is one claimed delivery: what to send, where (still sealed) and how many tries it has had.
type UptimeAlertDelivery struct {
	ID            string
	TargetID      string
	MonitorID     string
	Kind          string
	Event         string
	DedupKey      string
	Facts         []byte
	Attempts      int
	AddressSealed []byte
	SecretSealed  []byte
	CreatedAt     time.Time
}

// * ClaimUptimeAlertDeliveries takes up to limit due deliveries of destinations that post, oldest first, counting the
// * try and moving each one's next try lease ahead, so another sender (or this one after a crash) leaves it alone until
// * the lease ends. SKIP LOCKED: two replicas never take one delivery.
func (c *Client) ClaimUptimeAlertDeliveries(ctx context.Context, limit int, lease time.Duration) ([]UptimeAlertDelivery, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		WITH due AS (
			SELECT d.id FROM uptime_alert_deliveries d
			JOIN uptime_alert_targets t ON t.id = d.target_id
			WHERE d.state = 'pending' AND d.next_attempt_at <= now() AND t.enabled
			ORDER BY d.next_attempt_at
			LIMIT $1
			FOR UPDATE OF d SKIP LOCKED
		)
		UPDATE uptime_alert_deliveries d
		SET attempts = d.attempts + 1, next_attempt_at = now() + make_interval(secs => $2)
		FROM due, uptime_alert_targets t
		WHERE d.id = due.id AND t.id = d.target_id
		RETURNING d.id, d.target_id, t.monitor_id, t.kind, d.event, d.dedup_key, d.facts, d.attempts,
			t.address_sealed, t.secret_sealed, d.created_at
	`, limit, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim uptime alert deliveries: %w", err)
	}
	defer rows.Close()
	out := []UptimeAlertDelivery{}
	for rows.Next() {
		var d UptimeAlertDelivery
		if err := rows.Scan(&d.ID, &d.TargetID, &d.MonitorID, &d.Kind, &d.Event, &d.DedupKey, &d.Facts, &d.Attempts,
			&d.AddressSealed, &d.SecretSealed, &d.CreatedAt); err != nil {
			return nil, fmt.Errorf("claim uptime alert deliveries: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// * UptimeAlertOutcome is what a send came to: Sent; or not, with RetryAt for another try or nil for the last.
type UptimeAlertOutcome struct {
	Sent    bool
	RetryAt *time.Time
	Status  *int
	Error   string
}

// * FinishUptimeAlertDelivery records a send's outcome on the delivery and its destination, in one transaction. A sent
// * delivery forgets the destination's failures; a dead one counts one more, and the UptimeAlertOffAfter-th in a row
// * switches the destination off (off_reason 'failed') and retires its other pending deliveries. Answers whether it
// * switched the destination off.
func (c *Client) FinishUptimeAlertDelivery(ctx context.Context, id string, o UptimeAlertOutcome) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var lastError *string
	if o.Error != "" {
		e := o.Error
		if len(e) > 300 {
			e = e[:300]
		}
		lastError = &e
	}
	switchedOff := false
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		var targetID string
		switch {
		case o.Sent:
			if err := tx.QueryRowContext(ctx, `
				UPDATE uptime_alert_deliveries SET state = 'sent', sent_at = now(), last_status = $2, last_error = NULL
				WHERE id = $1 AND state = 'pending' RETURNING target_id
			`, id, o.Status).Scan(&targetID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				UPDATE uptime_alert_targets SET failures = 0, last_status = $2, last_error = NULL, last_sent_at = now(),
					updated_at = now()
				WHERE id = $1
			`, targetID, o.Status)
			return err
		case o.RetryAt != nil:
			if err := tx.QueryRowContext(ctx, `
				UPDATE uptime_alert_deliveries SET next_attempt_at = $2, last_status = $3, last_error = $4
				WHERE id = $1 AND state = 'pending' RETURNING target_id
			`, id, *o.RetryAt, o.Status, lastError).Scan(&targetID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				UPDATE uptime_alert_targets SET last_status = $2, last_error = $3, updated_at = now() WHERE id = $1
			`, targetID, o.Status, lastError)
			return err
		default:
			if err := tx.QueryRowContext(ctx, `
				UPDATE uptime_alert_deliveries SET state = 'dead', last_status = $2, last_error = $3
				WHERE id = $1 AND state = 'pending' RETURNING target_id
			`, id, o.Status, lastError).Scan(&targetID); err != nil {
				return err
			}
			var failures int
			if err := tx.QueryRowContext(ctx, `
				UPDATE uptime_alert_targets SET failures = failures + 1, last_status = $2, last_error = $3,
					updated_at = now()
				WHERE id = $1 RETURNING failures
			`, targetID, o.Status, lastError).Scan(&failures); err != nil {
				return err
			}
			if failures < UptimeAlertOffAfter {
				return nil
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE uptime_alert_targets SET enabled = false, off_reason = 'failed', updated_at = now()
				WHERE id = $1 AND enabled
			`, targetID)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			switchedOff = n == 1
			_, err = tx.ExecContext(ctx, `
				UPDATE uptime_alert_deliveries SET state = 'dead', last_error = 'switched off'
				WHERE target_id = $1 AND state = 'pending'
			`, targetID)
			return err
		}
	})
	if errors.Is(err, sql.ErrNoRows) {
		// * The delivery was no longer pending: its destination was switched off or removed meanwhile.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("finish uptime alert delivery: %w", err)
	}
	return switchedOff, nil
}

// * ExpireUptimeAlertDeliveries drops the deliveries still waiting that were written before before, unsent: an outage
// * long over is never posted as news (after the kill switch was engaged for hours, or a sender that could not open an
// * address). Not counted against their destinations: nothing was tried. Answers how many.
func (c *Client) ExpireUptimeAlertDeliveries(ctx context.Context, before time.Time) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE uptime_alert_deliveries SET state = 'dead', last_error = 'expired'
		WHERE state = 'pending' AND created_at < $1
	`, before)
	if err != nil {
		return 0, fmt.Errorf("expire uptime alert deliveries: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// * PruneUptimeAlertDeliveries deletes sent and dead deliveries older than before; answers how many.
func (c *Client) PruneUptimeAlertDeliveries(ctx context.Context, before time.Time) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		DELETE FROM uptime_alert_deliveries WHERE state <> 'pending' AND created_at < $1
	`, before)
	if err != nil {
		return 0, fmt.Errorf("prune uptime alert deliveries: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
