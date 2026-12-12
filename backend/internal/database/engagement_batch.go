package database

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// EngagementUpdate is one engagement beacon's measures for one event (UpdateEventMetrics' inputs),
// or several beacons for the same event merged with Merge. Duration is required; a nil measure is
// "not reported" and never overwrites a value the row already has.
type EngagementUpdate struct {
	EventID         string
	Duration        float64
	VisibleDuration *float64
	ScrollDepth     *int
	EngagedDuration *float64
	// HumanSignals is the report's `hs` bits (tracker >= 1.11.0), nil when the report carried none.
	// Stored only in ClickHouse pulse.event_engagement (groupBitOr); Postgres never had the column.
	HumanSignals *int16
}

// Merge folds b into u with the same rule the UPDATE applies to the row: the larger value of each
// measure wins, and a measure only one side reported keeps that side's value. Every measure is
// monotonic on the client (time and maximum scroll only grow), so merging beacons in memory and
// writing once gives exactly the row that writing each beacon in turn, in any order, would. The
// human-signal bits only gain bits on the client, so they merge by OR, as pulse.event_engagement's
// groupBitOr does: the same property, for a bitmask.
func (u *EngagementUpdate) Merge(b EngagementUpdate) {
	if b.Duration > u.Duration {
		u.Duration = b.Duration
	}
	u.VisibleDuration = maxFloatPtr(u.VisibleDuration, b.VisibleDuration)
	u.EngagedDuration = maxFloatPtr(u.EngagedDuration, b.EngagedDuration)
	switch {
	case b.ScrollDepth == nil:
	case u.ScrollDepth == nil || *b.ScrollDepth > *u.ScrollDepth:
		v := *b.ScrollDepth
		u.ScrollDepth = &v
	}
	switch {
	case b.HumanSignals == nil:
	case u.HumanSignals == nil:
		v := *b.HumanSignals
		u.HumanSignals = &v
	default:
		v := *u.HumanSignals | *b.HumanSignals
		u.HumanSignals = &v
	}
}

func maxFloatPtr(a, b *float64) *float64 {
	switch {
	case b == nil:
		return a
	case a == nil || *b > *a:
		v := *b
		return &v
	default:
		return a
	}
}

// engagementBatchSet is UpdateEventMetrics' SET clause for a batch: the same GREATEST-only rule,
// reading each event's values from the unnest row u.
const engagementBatchSet = `
	SET duration = GREATEST(COALESCE(t.duration, 0), u.duration),
		visible_duration = CASE WHEN u.visible_duration IS NULL THEN t.visible_duration
		                        ELSE GREATEST(COALESCE(t.visible_duration, 0), u.visible_duration) END,
		scroll_depth = CASE WHEN u.scroll_depth IS NULL THEN t.scroll_depth
		                    ELSE GREATEST(COALESCE(t.scroll_depth, 0), u.scroll_depth) END,
		engaged_duration = CASE WHEN u.engaged_duration IS NULL THEN t.engaged_duration
		                        ELSE GREATEST(COALESCE(t.engaged_duration, 0), u.engaged_duration) END
	FROM unnest($1::uuid[], $2::double precision[], $3::double precision[], $4::smallint[], $5::double precision[])
		AS u(id, duration, visible_duration, scroll_depth, engaged_duration)
	WHERE t.id = u.id
	  -- 🔑 The redundant = ANY is what keeps this an index lookup: it gives the planner an indexable
	  -- array condition on each partition's (id, timestamp) primary key, instead of leaving it to
	  -- choose a join strategy against a function scan it estimates blind.
	  AND t.id = ANY($1::uuid[])
	RETURNING t.id::text, t.site_id::text, t.timestamp`

// ApplyEngagementBatch writes a batch of merged engagement updates — the batched form of
// UpdateEventMetrics, with the same rules: GREATEST per measure, `events` first and
// `quarantined_events` for whatever `events` does not hold, one transaction with
// synchronous_commit off (UpdateEventMetrics' comment has the trade-off). Each EventID must appear
// once (merge duplicates first). Returns how many rows each table took and the ids neither holds —
// an event the ingest buffer has not written yet, or one that was never stored.
//
// Retrying a batch after an error is safe: GREATEST makes every write idempotent.
func (c *Client) ApplyEngagementBatch(ctx context.Context, batch []EngagementUpdate) (applied, quarantined int, missing []string, err error) {
	applied, quarantined, missing, _, err = c.ApplyEngagementBatchTouched(ctx, batch)
	return applied, quarantined, missing, err
}

// EngagementTouch is one event row a committed engagement batch updated: the row's own key as
// Postgres stores it (site_id, timestamp to the microsecond, id), whether it lives in
// quarantined_events, and the merged update the batch applied to it. It is what the engagement
// dual write (Phase 4 step 4, internal/engagementbuffer → pulse.event_engagement) inserts: the key
// comes from the row, never from the id, so it is exact for v4 ids, v7 ids and client keys alike.
type EngagementTouch struct {
	EventID     string
	SiteID      string
	Timestamp   time.Time
	Quarantined bool
	Update      EngagementUpdate
}

// ApplyEngagementBatchTouched is ApplyEngagementBatch that also returns every row it updated, one
// EngagementTouch per row (an id two rows share yields two). touched is only meaningful when err is
// nil: it describes a committed transaction.
func (c *Client) ApplyEngagementBatchTouched(ctx context.Context, batch []EngagementUpdate) (applied, quarantined int, missing []string, touched []EngagementTouch, err error) {
	return c.applyEngagementBatchTouched(ctx, batch, engagementSteps)
}

// ApplyQuarantinedEngagementBatchTouched is ApplyEngagementBatchTouched for quarantined_events only.
// After the ingest cut (Phase 4 step 7, INGEST_TARGET=clickhouse) Postgres `events` holds no new event:
// the engagement buffer resolves each beacon's event in ClickHouse (ingestch.EngagementApplier), and
// only the ids it cannot resolve come here, because the instant-path quarantine still lives in Postgres
// and a restore carries a quarantined row's measures back with it. Nothing is written to `events`.
func (c *Client) ApplyQuarantinedEngagementBatchTouched(ctx context.Context, batch []EngagementUpdate) (quarantined int, missing []string, touched []EngagementTouch, err error) {
	_, quarantined, missing, touched, err = c.applyEngagementBatchTouched(ctx, batch, engagementSteps[1:])
	return quarantined, missing, touched, err
}

// engagementSteps are the tables a beacon is applied to, in order: the first that holds the id wins.
var engagementSteps = []struct{ table, stmt string }{
	{"events", `UPDATE events t` + engagementBatchSet},
	{"quarantined_events", `UPDATE quarantined_events t` + engagementBatchSet},
}

func (c *Client) applyEngagementBatchTouched(ctx context.Context, batch []EngagementUpdate, steps []struct{ table, stmt string }) (applied, quarantined int, missing []string, touched []EngagementTouch, err error) {
	if len(batch) == 0 {
		return 0, 0, nil, nil, nil
	}
	// * After the ingest cut a beacon's event is in ClickHouse and its measures go to
	// * pulse.event_engagement (ingestch.EngagementApplier, which calls the quarantined-only form
	// * here). The events step is refused, never run against the frozen table: an engagement buffer
	// * still applying through this Client after the cut is a miswired process.
	if steps[0].table == "events" && PostgresEventsRetired() {
		return 0, 0, nil, nil, fmt.Errorf("engagement batch: %w", ErrPostgresEventsRetired)
	}
	ctx, cancel := withTimeout(ctx, IngestQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, nil, nil, fmt.Errorf("engagement batch begin: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit = off"); err != nil {
		return 0, 0, nil, nil, fmt.Errorf("engagement batch set local synchronous_commit: %w", err)
	}

	// RETURNING gives ids in Postgres's canonical text form; compare in that form. An id that does
	// not parse can match no row, and must not fail the whole batch on every retry either.
	pending := make([]EngagementUpdate, 0, len(batch))
	for _, u := range batch {
		id, err := uuid.Parse(u.EventID)
		if err != nil {
			missing = append(missing, u.EventID)
			continue
		}
		u.EventID = id.String()
		pending = append(pending, u)
	}
	found := make(map[string]bool, len(batch))
	byID := make(map[string]EngagementUpdate, len(pending))
	for _, u := range pending {
		byID[u.EventID] = u
	}
	// Two explicit statements, never a table name spliced into SQL (the presence-writer guard in
	// internal/aggregator reads literals and cannot tell which table a spliced UPDATE targets).
	for _, step := range steps {
		table := step.table
		if len(pending) == 0 {
			break
		}
		n := len(pending)
		ids := make([]string, n)
		durations := make([]float64, n)
		visible := make([]*float64, n)
		scroll := make([]*int64, n)
		engaged := make([]*float64, n)
		for i, u := range pending {
			ids[i], durations[i], visible[i], engaged[i] = u.EventID, u.Duration, u.VisibleDuration, u.EngagedDuration
			if u.ScrollDepth != nil {
				v := int64(*u.ScrollDepth)
				scroll[i] = &v
			}
		}
		rows, err := tx.QueryContext(ctx, step.stmt,
			pq.Array(ids), pq.Array(durations), pq.Array(visible), pq.Array(scroll), pq.Array(engaged))
		if err != nil {
			return 0, 0, nil, nil, fmt.Errorf("engagement batch: write %s: %w", table, err)
		}
		hit := 0
		for rows.Next() {
			var id, siteID string
			var ts time.Time
			if err := rows.Scan(&id, &siteID, &ts); err != nil {
				rows.Close()
				return 0, 0, nil, nil, fmt.Errorf("engagement batch scan %s: %w", table, err)
			}
			if !found[id] {
				found[id] = true
				hit++
			}
			touched = append(touched, EngagementTouch{EventID: id, SiteID: siteID, Timestamp: ts.UTC(),
				Quarantined: table == "quarantined_events", Update: byID[id]})
		}
		if err := rows.Close(); err != nil {
			return 0, 0, nil, nil, fmt.Errorf("engagement batch close %s: %w", table, err)
		}
		if err := rows.Err(); err != nil {
			return 0, 0, nil, nil, fmt.Errorf("engagement batch rows %s: %w", table, err)
		}
		if table == "events" {
			applied = hit
		} else {
			quarantined = hit
		}
		next := pending[:0:0]
		for _, u := range pending {
			if !found[u.EventID] {
				next = append(next, u)
			}
		}
		pending = next
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, nil, nil, fmt.Errorf("engagement batch commit: %w", err)
	}
	for _, u := range pending {
		missing = append(missing, u.EventID)
	}
	return applied, quarantined, missing, touched, nil
}
