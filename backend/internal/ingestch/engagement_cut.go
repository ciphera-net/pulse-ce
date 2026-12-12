package ingestch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── Engagement after the cut (Phase 4 step 7, design §4A.10 decision 1's finding, §4A.14) ────────
//
// Before the cut an engagement beacon was applied by Postgres' UPDATE, whose RETURNING gave the
// event's (site_id, timestamp): the key pulse.event_engagement is joined on. After the cut Postgres
// `events` holds no new event, and the beacon carries only the event id (tracker/script.js
// engagementPayload), so the key is RESOLVED by id here: first from a short Redis cache written by the
// eventbuffer's flush (EventKeyCache, every event it hands to ClickHouse), then from pulse.events by id
// inside the UUIDv7 id's own instant ± EventKeyMintSlack (LookupEventKeys). An id neither knows is
// tried against Postgres quarantined_events (the instant-path quarantine still lives there, and a
// restore carries the measures back), and is otherwise "missing": the engagement buffer retries it
// for its MissingGrace and then counts it not_found, exactly as an unknown id was before.

// EventKey is the part of an event's ClickHouse sort key a beacon does not carry.
type EventKey struct {
	SiteID string
	// TimestampMicros is the STORED timestamp: Postgres' rounding of the event's timestamp to the
	// microsecond (pgMicros), the value FromEvent writes. The engagement join is on the whole key,
	// so anything else would attach no measure.
	TimestampMicros int64
}

// Timestamp is the stored timestamp as a UTC time.
func (k EventKey) Timestamp() time.Time { return time.UnixMicro(k.TimestampMicros).UTC() }

// EventKeyOf is e's key exactly as FromEvent stores it.
func EventKeyOf(e *database.Event) EventKey {
	return EventKey{SiteID: e.SiteID, TimestampMicros: pgMicros(e.Timestamp)}
}

// EventKeyTTL is how long a resolved key stays in Redis. A beacon arrives while its page is open, so
// most arrive within minutes; a page open for longer resolves from ClickHouse. Redis is an LRU cache
// with no persistence (design §4A.1), so a key can also vanish early: a miss is never an error.
const EventKeyTTL = 6 * time.Hour

const eventKeyPrefix = "pulse:evkey:"

// eventKeyCacheTimeout bounds one cache round trip. The write runs on the eventbuffer's flush path
// (after the events are handed to the lane), so a slow Redis must not hold the flush.
const eventKeyCacheTimeout = 250 * time.Millisecond

// EventKeyCache is the Redis half of the resolution. A nil cache, or one with no Redis, is inert.
type EventKeyCache struct {
	rdb *redis.Client
}

// NewEventKeyCache returns a cache on rdb (nil: inert).
func NewEventKeyCache(rdb *redis.Client) *EventKeyCache { return &EventKeyCache{rdb: rdb} }

func (c *EventKeyCache) enabled() bool { return c != nil && c.rdb != nil }

// PutEvents records every event's key, in one pipelined round trip. Best effort: a failure is logged
// and counted, and the beacon then resolves from ClickHouse.
func (c *EventKeyCache) PutEvents(ctx context.Context, events []*database.Event) {
	if !c.enabled() || len(events) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventKeyCacheTimeout)
	defer cancel()
	pipe := c.rdb.Pipeline()
	for _, e := range events {
		if e == nil || e.ID == "" {
			continue
		}
		k := EventKeyOf(e)
		pipe.Set(ctx, eventKeyPrefix+e.ID, k.SiteID+"|"+strconv.FormatInt(k.TimestampMicros, 10), EventKeyTTL)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		metrics.IngestEventKeyCacheFailures.WithLabelValues("write").Inc()
		slog.Debug("event key cache: write failed", "error", err, "events", len(events))
	}
}

// Get returns the keys Redis holds for ids. A Redis failure returns what was read (nothing), never
// an error: the caller falls back to ClickHouse.
func (c *EventKeyCache) Get(ctx context.Context, ids []string) map[string]EventKey {
	out := make(map[string]EventKey, len(ids))
	if !c.enabled() || len(ids) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, eventKeyCacheTimeout)
	defer cancel()
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = eventKeyPrefix + id
	}
	vals, err := c.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		metrics.IngestEventKeyCacheFailures.WithLabelValues("read").Inc()
		slog.Debug("event key cache: read failed", "error", err, "ids", len(ids))
		return out
	}
	for i, v := range vals {
		s, ok := v.(string)
		if !ok {
			continue
		}
		site, micros, found := strings.Cut(s, "|")
		if !found {
			continue
		}
		us, err := strconv.ParseInt(micros, 10, 64)
		if err != nil {
			continue
		}
		out[ids[i]] = EventKey{SiteID: site, TimestampMicros: us}
	}
	return out
}

// EventKeyMintSlack bounds the ClickHouse lookup around a UUIDv7 id's own instant. The id is minted
// before the event's timestamp is taken; production measured timestamp − id instant within −58 ms …
// +590 ms over every v7 event (design §4A.12), so five minutes is generous and still a key range.
const EventKeyMintSlack = 5 * time.Minute

// eventKeyClusterGap splits a batch's ids into separate range reads when their instants are further
// apart than this, so one beacon for a page opened hours ago does not widen every other id's read.
const eventKeyClusterGap = 30 * time.Minute

// v7Instant returns the millisecond embedded in a UUIDv7, or false for any other id.
func v7Instant(id string) (time.Time, bool) {
	u, err := uuid.Parse(id)
	if err != nil || u.Version() != 7 || u.Variant() != uuid.RFC4122 {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(binary.BigEndian.Uint64(u[:8]) >> 16)).UTC(), true
}

// LookupEventKeys resolves ids from pulse.events by id inside each UUIDv7 id's instant ±
// EventKeyMintSlack, as the ingest identity: it is on the engagement lane's hot path, and the ingest
// identity holds SELECT on exactly the three columns it reads (id, site_id, timestamp). An id that
// is not a v7 is not looked up (every event since 10-10-2026 20:47 UTC has a v7 id; an older one has
// no beacon left to send). No FINAL: the key of a row never changes between its versions, and a
// deleted row is either masked (a lightweight delete) or leaves an unreachable engagement row (an
// orphan no read reaches, design §4A.10 decision 3).
func (w *Writer) LookupEventKeys(ctx context.Context, ids []string) (map[string]EventKey, error) {
	type idAt struct {
		id string
		at time.Time
	}
	var v7 []idAt
	for _, id := range ids {
		if at, ok := v7Instant(id); ok {
			v7 = append(v7, idAt{id, at})
		}
	}
	out := make(map[string]EventKey, len(v7))
	if len(v7) == 0 {
		return out, nil
	}
	sort.Slice(v7, func(i, j int) bool { return v7[i].at.Before(v7[j].at) })
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	for lo := 0; lo < len(v7); {
		hi := lo + 1
		for hi < len(v7) && v7[hi].at.Sub(v7[hi-1].at) <= eventKeyClusterGap {
			hi++
		}
		cluster := v7[lo:hi]
		clusterIDs := make([]string, len(cluster))
		for i, c := range cluster {
			clusterIDs[i] = c.id
		}
		rows, err := w.conn.Query(ctx, `
			-- cerberus-visibility-exempt: INGEST. Resolves an engagement beacon's event key, whatever its verdict.
			-- holds-visibility-exempt: INGEST. The same: a held session's events still receive their measures.
			SELECT DISTINCT toString(id), toString(site_id), timestamp FROM pulse.events
			WHERE id IN {ids:Array(UUID)}
			  AND timestamp >= {from:DateTime64(6, 'UTC')} AND timestamp < {until:DateTime64(6, 'UTC')}`,
			clickhouse.Named("ids", clusterIDs),
			clickhouse.Named("from", cluster[0].at.Add(-EventKeyMintSlack)),
			clickhouse.Named("until", cluster[len(cluster)-1].at.Add(EventKeyMintSlack)))
		if err != nil {
			return nil, fmt.Errorf("ingestch: look up event keys: %w", err)
		}
		for rows.Next() {
			var id, site string
			var ts time.Time
			if err := rows.Scan(&id, &site, &ts); err != nil {
				rows.Close()
				return nil, fmt.Errorf("ingestch: scan event key: %w", err)
			}
			out[id] = EventKey{SiteID: site, TimestampMicros: ts.UTC().UnixMicro()}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("ingestch: read event keys: %w", err)
		}
		lo = hi
	}
	return out, nil
}

// EventKeyLookup is the ClickHouse half of the resolution (Writer.LookupEventKeys).
type EventKeyLookup interface {
	LookupEventKeys(ctx context.Context, ids []string) (map[string]EventKey, error)
}

// QuarantinedEngagementApplier applies beacons to Postgres quarantined_events
// (database.Client.ApplyQuarantinedEngagementBatchTouched).
type QuarantinedEngagementApplier interface {
	ApplyQuarantinedEngagementBatchTouched(ctx context.Context, batch []database.EngagementUpdate) (quarantined int, missing []string, touched []database.EngagementTouch, err error)
}

// EngagementApplier is the engagement buffer's applier after the cut (engagementbuffer.Applier and
// TouchApplier): it resolves each beacon's event key instead of updating Postgres `events`, and the
// buffer hands the resolved touches to the engagement lane (pulse.event_engagement), which is then
// the only write of an event's measures. Postgres `events` receives nothing.
type EngagementApplier struct {
	Cache       *EventKeyCache
	Lookup      EventKeyLookup
	Quarantined QuarantinedEngagementApplier
}

// ApplyEngagementBatch implements engagementbuffer.Applier.
func (a *EngagementApplier) ApplyEngagementBatch(ctx context.Context, batch []database.EngagementUpdate) (applied, quarantined int, missing []string, err error) {
	applied, quarantined, missing, _, err = a.ApplyEngagementBatchTouched(ctx, batch)
	return applied, quarantined, missing, err
}

// ApplyEngagementBatchTouched resolves the batch: an id known to Redis or to pulse.events is a touch
// of that event (applied); an id quarantined_events holds is applied there and is a quarantined
// touch; any other id is missing. A ClickHouse lookup failure fails the whole batch (the buffer keeps
// it and retries with backoff): during a ClickHouse outage the ids Redis knows still resolve, so only
// beacons for events older than EventKeyTTL wait.
func (a *EngagementApplier) ApplyEngagementBatchTouched(ctx context.Context, batch []database.EngagementUpdate) (applied, quarantined int, missing []string, touched []database.EngagementTouch, err error) {
	if len(batch) == 0 {
		return 0, 0, nil, nil, nil
	}
	pending := make([]database.EngagementUpdate, 0, len(batch))
	ids := make([]string, 0, len(batch))
	for _, u := range batch {
		id, perr := uuid.Parse(u.EventID)
		if perr != nil {
			missing = append(missing, u.EventID)
			continue
		}
		u.EventID = id.String()
		pending = append(pending, u)
		ids = append(ids, u.EventID)
	}
	keys := a.Cache.Get(ctx, ids)
	var unresolved []string
	for _, id := range ids {
		if _, ok := keys[id]; !ok {
			unresolved = append(unresolved, id)
		}
	}
	cacheHits := len(ids) - len(unresolved)
	if len(unresolved) > 0 && a.Lookup != nil {
		found, lerr := a.Lookup.LookupEventKeys(ctx, unresolved)
		if lerr != nil {
			return 0, 0, nil, nil, lerr
		}
		for id, k := range found {
			keys[id] = k
		}
	}
	metrics.IngestEventKeyResolutions.WithLabelValues("cache").Add(float64(cacheHits))
	metrics.IngestEventKeyResolutions.WithLabelValues("clickhouse").Add(float64(len(keys) - cacheHits))

	var rest []database.EngagementUpdate
	for _, u := range pending {
		k, ok := keys[u.EventID]
		if !ok {
			rest = append(rest, u)
			continue
		}
		touched = append(touched, database.EngagementTouch{
			EventID: u.EventID, SiteID: k.SiteID, Timestamp: k.Timestamp(), Update: u,
		})
		applied++
	}
	if len(rest) > 0 {
		if a.Quarantined == nil {
			return 0, 0, nil, nil, errors.New("ingestch: engagement applier has no quarantined_events fallback")
		}
		q, gone, qt, qerr := a.Quarantined.ApplyQuarantinedEngagementBatchTouched(ctx, rest)
		if qerr != nil {
			return 0, 0, nil, nil, qerr
		}
		quarantined = q
		missing = append(missing, gone...)
		touched = append(touched, qt...)
	}
	return applied, quarantined, missing, touched, nil
}

// MaxInsertRows is the most event rows, and the most engagement rows, one InsertRows call takes.
//
// THE BOUND IS THE WRITER IDENTITY'S MEMORY BUDGET. pulse_backend_writer's profile allows one query
// 100 MB (max_memory_usage = 100000000 with MAX 100000000, so a statement cannot raise it: Infra's
// clickhouse.yaml, and cdc-test.yml creates the same profile) and gives the user one budget shared by
// every statement of both pods (rollups, rewrites, deletions, resets). Each of a call's two
// inserts is one query, and a query over its budget is refused by the server, not slowed down, so a
// caller that never chunked would find the limit on its first production-sized day instead of in a test.
// MEASURED 20-10-2026 on 25.8.33.6 under that profile: a chunk of 4,000 generated rows (1.5 MiB on the
// wire) peaked at 2.2 MiB in the INSERT statement and 8.4 MiB in the async flush that writes it, and its
// 4,000 measures at 4.3 MiB in theirs, while one insert of 100,000 such rows was refused (code 241,
// "would use 96.09 MiB, maximum: 95.37 MiB"). A chunk at the cap is under a tenth of the per-query
// budget, which leaves room for rows several times the test's and for the user's other statements.
// TestInsertRowsTakesAFullChunkUnderTheWriterBudget sends a full chunk through the restricted writer.
const MaxInsertRows = 4000

// ErrInsertTooLarge is InsertRows' refusal of a call over MaxInsertRows, whole and before any byte is
// sent. Test for it with errors.Is.
var ErrInsertTooLarge = errors.New("ingestch: too many rows in one InsertRows call")

// InsertRows writes generated rows as the WRITER identity (pulse_backend_writer, CLICKHOUSE_WRITER_*),
// with no DDL. The events go into pulse.events, then their measures
// into pulse.event_engagement, and each insert is ACKNOWLEDGED before its ds_dirty markers are written,
// stamped with this pod's clock after the acknowledgement plus markerSkew (1 s): markerPolicy's
// after-rule. No marker is ever written before the rows it covers. The Writer's Cut flag plays no part:
// the policy is passed explicitly, so a Writer opened without Cut writes the same markers.
//
// THE ORDER IS THE POINT, AND Writer.Insert(TargetEvents, ...) HAS THE OTHER ONE. The lane's insert
// writes its markers BEFORE its rows, at the batch's version. That is sound only because the events lane
// holds the ingest watermark below every batch it has not acknowledged yet, and a caller outside the lane
// holds nothing back: a per-day state build that consumed such a marker before the rows landed would
// build the day without them and then read clean at the watermark, with no later marker to correct it.
// A silent undercount. A marker written after the rows can only be consumed by a build that started
// after they were visible. An out-of-lane writer therefore goes through InsertRows, never
// Insert(TargetEvents).
//
// Every row carries the call's instant in nanoseconds as its _version, never a future one. The same rows
// written again, by a retry or a re-run, land at a higher version and FINAL keeps one row per key. A call
// that fails part way (its events landed and its measures did not, or its rows landed and their markers
// did not) is therefore retried WHOLE by its caller: the same keys land again, and the markers are
// written again.
//
// rows may be empty: an engagement-only call raises the measures of rows written earlier and writes its
// own markers. pulse.event_engagement keeps the maximum of each measure per event, so a measure only
// grows: a replay with smaller values changes nothing, and nil (not reported) never erases one. A measure
// joins its event on (site_id, the event's STORED timestamp to the microsecond, event id) alone, and one
// whose key matches no event attaches nothing, silently.
//
// At most MaxInsertRows rows of each kind per call: more is refused whole with ErrInsertTooLarge before
// anything is sent. Chunking is the caller's job.
func (w *Writer) InsertRows(ctx context.Context, rows []Row, eng []EngagementRow) error {
	if len(rows) > MaxInsertRows || len(eng) > MaxInsertRows {
		return fmt.Errorf("%w: %d event rows and %d engagement rows, at most %d of each (the writer identity's profile refuses a query over 100 MB; the caller chunks)",
			ErrInsertTooLarge, len(rows), len(eng), MaxInsertRows)
	}
	return w.writeRows(ctx, "insert", rows, eng)
}

// writeRows is InsertRows' order: the events insert and its markers, then the engagement insert and its markers, both batches taking
// the call's one instant. applySchema is false: the writer identity holds no CREATE TABLE on
// pulse.event_engagement, and a CREATE TABLE IF NOT EXISTS is refused to it even for a table that
// exists. op names the caller in an error.
func (w *Writer) writeRows(ctx context.Context, op string, rows []Row, eng []EngagementRow) error {
	if len(rows) == 0 && len(eng) == 0 {
		return nil
	}
	now := w.now()
	after := markerPolicy{table: "ds_dirty", after: true}
	if len(rows) > 0 {
		if err := w.insertWith(ctx, TargetEvents, after, false, []*Batch{NewBatch(rows, now)}); err != nil {
			return fmt.Errorf("ingestch: %s events: %w", op, err)
		}
	}
	if len(eng) > 0 {
		if err := w.insertWith(ctx, TargetEngagement, after, false, []*Batch{NewEngagementBatch(eng, now)}); err != nil {
			return fmt.Errorf("ingestch: %s engagement: %w", op, err)
		}
	}
	return nil
}
