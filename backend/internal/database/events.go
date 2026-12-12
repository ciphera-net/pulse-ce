package database

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// * JSONBMap is a map[string]string that implements sql.Scanner and driver.Valuer for JSONB columns.
type JSONBMap map[string]string

func (j JSONBMap) Value() (driver.Value, error) {
	if j == nil {
		return "{}", nil
	}
	return json.Marshal(j)
}

func (j *JSONBMap) Scan(src interface{}) error {
	if src == nil {
		*j = make(JSONBMap)
		return nil
	}
	var source []byte
	switch v := src.(type) {
	case []byte:
		source = v
	case string:
		source = []byte(v)
	default:
		return fmt.Errorf("unsupported type for JSONBMap: %T", src)
	}
	var m map[string]string
	if err := json.Unmarshal(source, &m); err != nil {
		return err
	}
	*j = m
	return nil
}

// * Event represents a pageview or custom goal event
type Event struct {
	ID        string `json:"id" db:"id"`
	SiteID    string `json:"site_id" db:"site_id"`
	SessionID string `json:"session_id" db:"session_id"`
	// * VisitorID (migration 163) is the monthly-rotating unique-visitor hash — the
	// * dedup unit for every multi-day "visitors" count, while SessionID (daily
	// * rotation) remains the visit unit. Nullable, and NULL means "pre-rollout row":
	// * the hash needs the client IP, which was never stored, so history can never be
	// * backfilled — read paths COALESCE to session_id instead. json:"-" for the same
	// * reason as the detection signals below: never serialised to a customer, an
	// * export, the admin UI or the additive-only Public Read API.
	VisitorID        *string   `json:"-" db:"visitor_id"`
	EventName        string    `json:"event_name" db:"event_name"`
	Path             string    `json:"path" db:"path"`
	RawPath          *string   `json:"raw_path,omitempty" db:"raw_path"`
	Excluded         bool      `json:"excluded" db:"excluded"`
	Referrer         *string   `json:"referrer" db:"referrer"`
	RawReferrer      *string   `json:"raw_referrer" db:"raw_referrer"`
	Country          *string   `json:"country" db:"country"`
	City             *string   `json:"city" db:"city"`
	Region           *string   `json:"region" db:"region"`
	Language         *string   `json:"language" db:"language"`
	Timezone         *string   `json:"timezone" db:"timezone"`
	DeviceType       string    `json:"device_type" db:"device_type"`
	ScreenResolution *string   `json:"screen_resolution" db:"screen_resolution"`
	Browser          *string   `json:"browser" db:"browser"`
	OS               *string   `json:"os" db:"os"`
	Timestamp        time.Time `json:"timestamp" db:"timestamp"`
	CreatedAt        time.Time `json:"created_at" db:"created_at"`
	Duration         *float64  `json:"duration" db:"duration"`
	UTMSource        *string   `json:"utm_source" db:"utm_source"`
	UTMMedium        *string   `json:"utm_medium" db:"utm_medium"`
	UTMCampaign      *string   `json:"utm_campaign" db:"utm_campaign"`
	UTMTerm          *string   `json:"utm_term" db:"utm_term"`
	UTMContent       *string   `json:"utm_content" db:"utm_content"`
	Properties       JSONBMap  `json:"properties,omitempty" db:"properties"`
	Revenue          *float64  `json:"revenue,omitempty" db:"revenue"`
	// * IsDatacenter (migration 116) is the network class recorded at ingest; the bot filter's replay
	// * and its pass over stored history read it (botfilter.Visit.Datacenter). HumanSignals (migration
	// * 126c) is the page's human-signal bits from the tracker, which rules 8 and 10 read. The other
	// * signal columns of the previous bot filter (detection_score, ua_class, asn_class,
	// * referrer_source, signal_rev, ja4_class) are no longer written. Both stay `json:"-"`: neither is
	// * ever serialised to a customer, an export, the admin UI or the Public Read API, which is
	// * additive-only for 24 months.
	IsDatacenter *bool `json:"-" db:"is_datacenter"`
	HumanSignals *int  `json:"-" db:"human_signals"`

	// * IsTest marks synthetic verification/E2E traffic. It is NEVER persisted
	// * (db:"-") — the event buffer drops these before the INSERT so test traffic
	// * cannot reach the dataset (which staging shares with production).
	IsTest bool `json:"-" db:"-"`
}

// NewEventID mints an event id: a UUIDv7, whose first 48 bits are the minting instant in Unix
// milliseconds. Phase 4 of the two-engine split (an internal note
// §4.1) looks events up by id in ClickHouse, where pulse.events is ordered (site_id, timestamp, id):
// with the instant inside the id, a lookup by id is a primary-key range read on (site_id, the id's
// millisecond onward) instead of a scan of the site's whole history — the identity anchor and the
// engagement table both need that. The id stays opaque everywhere else (the tracker echoes it as a
// string); a client idempotency key that parses as any UUID is still honoured as the id
// (resolveEventID), so an id may be v4 and readers must not assume v7.
func NewEventID() string {
	return uuid.Must(uuid.NewV7()).String()
}

// * CreateEvent creates a new event.
//
// * The column list and the argument list are both generated from the event-column registry
// * (eventcols.go), so they cannot drift apart. Before that, this INSERT and the async buffer's
// * wrote DIFFERENT column sets — this one omitted created_at, the buffer omitted revenue — and
// * which columns a visitor's event carried depended on whether the buffer was enabled.
//
// * After the ingest cut (PostgresEventsRetired) it refuses: the event buffer hands every accepted
// * event to the ClickHouse lane, and this synchronous write is reached only without a buffer, which
// * cmd/server always starts. Writing the frozen table instead would hide the event from every reader.
func (c *Client) CreateEvent(ctx context.Context, event *Event) error {
	if PostgresEventsRetired() {
		return fmt.Errorf("create event: %w", ErrPostgresEventsRetired)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// * The caller's ID is authoritative. This used to overwrite it with a fresh UUID, which
	// * silently discarded the client's idempotency key: a retried request created a second row
	// * instead of colliding with the first. Only ever reached when the async buffer is
	// * disabled, which is why it went unnoticed.
	if event.ID == "" {
		event.ID = NewEventID()
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}

	query := EventInsertSQL("events", nil, OwnerIngest)
	if _, err := c.getDB().ExecContext(ctx, query, EventBindArgs(event, nil, OwnerIngest)...); err != nil {
		return fmt.Errorf("create event: %w", err)
	}
	return nil
}

// * BlockedEvent represents a blocked event for audit logging
type BlockedEvent struct {
	SiteID       string
	Reason       string
	Score        int
	IPHash       string
	UserAgent    string
	ScreenWidth  int
	ScreenHeight int
	Referrer     string
	Path         string
	Country      string
	Language     string
	Timezone     string
}

// * CreateBlockedEvent logs a blocked event for auditing
func (c *Client) CreateBlockedEvent(ctx context.Context, event *BlockedEvent) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO blocked_events (site_id, reason, score, ip_hash, user_agent, screen_width, screen_height, referrer, path, country, language, timezone)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`, event.SiteID, event.Reason, event.Score, event.IPHash, event.UserAgent,
		event.ScreenWidth, event.ScreenHeight, event.Referrer, event.Path,
		event.Country, event.Language, event.Timezone)
	if err != nil {
		return fmt.Errorf("create blocked event: %w", err)
	}
	return nil
}

// * UpdateEventMetrics records a beacon: wall-clock duration, visible duration, scroll depth and
// * (script >= v1.2.0) engaged duration for an event.
// * Falls back to quarantined_events if the event was already quarantined, enabling
// * post-quarantine reconciliation when heartbeat data arrives after quarantine.
// *
// * 🔑 Every column is written with GREATEST, never assigned. A page sends many beacons (an
// * early one, heartbeats, the final one on hide/navigation) and they can arrive out of order —
// * sendBeacon and a keepalive fetch race, and a frozen tab flushes a stale timer late. Each of
// * the four measures is monotonic on the client (time and max scroll only grow), so the largest
// * value seen is the truest one and a late, smaller beacon must not roll a row backwards. Before
// * 04-09-2026 this was a plain assignment, and a stale beacon could overwrite a fresher one.
// * NULL stays NULL: a beacon that omits a measure (an older script has no engaged_duration)
// * never turns an absent measurement into a zero.
// *
// * 🔴 ACCEPTED TRADE-OFF (04-10-2026 disk-saturation audit, L9/D5, approved): this UPDATE
// * commits with `SET LOCAL synchronous_commit = off`, scoped to this call's own short
// * transaction only. Every beacon used to be one autocommit statement that waited for its own WAL
// * flush; under a saturated data volume that wait reached 5–12 ms (against a healthy 0.47 ms) and
// * queued behind reads, which is what cost two real beacon-loss windows (≤0.055% of beacons over
// * 9h). With synchronous_commit off, the server reports success as soon as the WAL record is in
// * memory — a crash before the next WAL-writer flush (default wal_writer_delay × 3 ≈ 0.6s) can
// * lose the LATEST engagement update(s) written in that window. It can never corrupt a row, and it
// * never touches pageview, visitor or visit counts — those are separate INSERTs on separate
// * connections, unaffected by this function. A lost update just leaves duration/visible_duration/
// * scroll_depth/engaged_duration at their last successfully-committed value (possibly NULL),
// * exactly like a beacon that never arrived at all.
// *
// * SET LOCAL, never SET and never a session- or server-wide default: its scope is this
// * transaction alone and Postgres reverts it automatically at COMMIT or ROLLBACK, so the pooled
// * connection is handed back to the next caller with synchronous_commit at its normal "on".
// * TestUpdateEventMetricsSynchronousCommitDoesNotLeakToTheNextCaller pins this on a
// * single-connection pool; dropping LOCAL fails it.
// *
// * Both UPDATEs (the primary and the quarantined-table fallback) run inside that one
// * transaction, sharing the one SET LOCAL, so this never costs more than one BEGIN/COMMIT pair —
// * never two. Measured locally (no WAL contention): the extra BEGIN/SET LOCAL/COMMIT round trips
// * cost well under a millisecond per call, dwarfed by the 5–12 ms WAL-flush wait this removes
// * under the disk pressure that motivated the change.
//
// * No production path calls it (the engagement buffer applies beacons in batches, and after the
// * ingest cut through ingestch.EngagementApplier); it is the beacon-by-beacon reference the batch is
// * tested against. After the cut it refuses rather than update the frozen table.
func (c *Client) UpdateEventMetrics(ctx context.Context, eventID string, duration float64, visibleDuration *float64, scrollDepth *int, engagedDuration *float64) error {
	if PostgresEventsRetired() {
		return fmt.Errorf("update event metrics: %w", ErrPostgresEventsRetired)
	}
	ctx, cancel := withTimeout(ctx, IngestQueryTimeout)
	defer cancel()

	const set = `
		SET duration = GREATEST(COALESCE(duration, 0), $1),
			visible_duration = CASE WHEN $2::double precision IS NULL THEN visible_duration
			                        ELSE GREATEST(COALESCE(visible_duration, 0), $2::double precision) END,
			scroll_depth = CASE WHEN $3::smallint IS NULL THEN scroll_depth
			                    ELSE GREATEST(COALESCE(scroll_depth, 0), $3::smallint) END,
			engaged_duration = CASE WHEN $4::double precision IS NULL THEN engaged_duration
			                        ELSE GREATEST(COALESCE(engaged_duration, 0), $4::double precision) END
		WHERE id = $5`

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("update event metrics begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit = off"); err != nil {
		return fmt.Errorf("update event metrics set local synchronous_commit: %w", err)
	}

	result, err := tx.ExecContext(ctx, `UPDATE events`+set, duration, visibleDuration, scrollDepth, engagedDuration, eventID)
	if err != nil {
		return fmt.Errorf("update event metrics: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE quarantined_events`+set, duration, visibleDuration, scrollDepth, engagedDuration, eventID); err != nil {
			return fmt.Errorf("update quarantined event metrics: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("update event metrics commit: %w", err)
	}
	return nil
}

// * GetRealtimeVisitorsCount gets the count of unique sessions in the last 5 minutes
// * This provides a more accurate "real-time" count while remaining privacy-friendly
// CHRealtimeSurface is the read router's surface for the "visitors right now" count
// (CH_READ_REALTIME, PUL-17): GetRealtimeVisitorsCountRouted's ClickHouse arm is
// chdash.Client.RealtimeVisitorsCH.
const CHRealtimeSurface = "realtime"

// GetRealtimeVisitorsCountRouted is GetRealtimeVisitorsCount behind the read router: chArm when ctx
// is tagged CHRealtimeSurface and the surface is on (no Postgres fallback), the Postgres leaf
// otherwise (counted as ineligible when ctx is marked so).
func (c *Client) GetRealtimeVisitorsCountRouted(ctx context.Context, siteID string, chArm func(context.Context) (int, error)) (int, error) {
	return routeRead(ctx, func(ctx context.Context) (int, error) {
		return c.GetRealtimeVisitorsCount(ctx, siteID)
	}, chArm)
}

func (c *Client) GetRealtimeVisitorsCount(ctx context.Context, siteID string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		-- cerberus-visibility-exempt: DELETER. It removes rows rather than counting them.
		SELECT COUNT(DISTINCT session_id)
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + ` AND event_name = 'pageview' AND timestamp > NOW() - INTERVAL '5 minutes'
	`

	var count int
	err := c.getDB().QueryRowContext(ctx, query, siteID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("get realtime visitors count: %w", err)
	}

	return count, nil
}

// * DeleteEventsBySiteID deletes all events for a site in batches to avoid
// * long table locks on the partitioned events table (which cannot have FK
// * constraints). Call this BEFORE deleting the site row itself.
// *
// * Each batch keeps the site's convicted-session holds in step in its OWN transaction
// * (deleteEventsBatch), so a delete that stops half way — a crash, a cancelled request —
// * leaves holds exactly equal to the marks that remain. Deleting the holds once after the loop
// * (the first version of this, review of pulse-backend#1112) left holds for events already gone
// * whenever the loop did not finish.
//
// * 🔑 AFTER THE INGEST CUT IT DELETES NOTHING, and touches no Postgres `events` row (Phase 4 §4A.15).
// * The site's events are in ClickHouse, and deleting the site row records their deletion
// * (migration 240's trigger writes event_deletions in DeleteSite's own statement; the
// * EventDeletionWorker finishes it on pulse.events). The rows Postgres `events` still holds from
// * before the cut go with the site row by the foreign key's cascade until the table is dropped,
// * as they already do for an organisation delete or an account erasure. Batching them away here
// * was the last reason a site deletion wrote the frozen table.
func (c *Client) DeleteEventsBySiteID(ctx context.Context, siteID string) (int64, error) {
	if PostgresEventsRetired() {
		return 0, nil
	}
	batchSize := deleteEventsBySiteIDBatchSize
	var totalDeleted int64

	for {
		rowsDeleted, err := c.deleteEventsBatch(ctx, siteID, nil, batchSize)
		if err != nil {
			return totalDeleted, fmt.Errorf("delete events by site id batch: %w", err)
		}

		totalDeleted += rowsDeleted
		deleteEventsBySiteIDAfterBatch()

		if rowsDeleted < int64(batchSize) {
			break
		}

		select {
		case <-ctx.Done():
			return totalDeleted, ctx.Err()
		default:
		}
	}

	return totalDeleted, nil
}

// * deleteEventsBySiteIDBatchSize and deleteEventsBySiteIDAfterBatch exist for one internal test
// * (TestDeleteEventsBySiteIDKeepsHoldsPerBatch), which makes a batch smaller than a session and
// * stops the loop after its first batch — the state a crash leaves. Production never changes them.
var (
	deleteEventsBySiteIDBatchSize  = 1000
	deleteEventsBySiteIDAfterBatch = func() {}
)

// * deleteEventsBatch deletes one batch (at most batchSize rows) of a site's events — all of
// * them, or only those older than *before when it is set. Shared by PurgeExpiredEventsBatch and
// * DeleteEventsBySiteID.
//
// * After the ingest cut it refuses (ErrPostgresEventsRetired): retention deletes from ClickHouse
// * (retention.Purger, eventstore) and a site deletion deletes nothing here (DeleteEventsBySiteID), so
// * a call that still arrives is a path that would act on the frozen table.
func (c *Client) deleteEventsBatch(ctx context.Context, siteID string, before *time.Time, batchSize int) (int64, error) {
	if PostgresEventsRetired() {
		return 0, fmt.Errorf("delete events batch: %w", ErrPostgresEventsRetired)
	}
	where, args := "site_id = $1", []any{siteID, batchSize}
	if before != nil {
		where, args = "site_id = $1 AND timestamp < $3", append(args, *before)
	}

	result, err := c.getDB().ExecContext(ctx, fmt.Sprintf(`
	-- cerberus-visibility-exempt: DELETER. It removes rows rather than counting them.
		DELETE FROM events
		WHERE id IN (
			SELECT id FROM events
			WHERE %s
			LIMIT $2
		)
	`, where), args...)
	if err != nil {
		return 0, err
	}
	rowsDeleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected: %w", err)
	}
	return rowsDeleted, nil
}
