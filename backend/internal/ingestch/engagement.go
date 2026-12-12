package ingestch

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TargetEngagement is the table step 4 writes: pulse.event_engagement (engagement_schema.sql). Like
// TargetShadow it is also the ingest_spool.target value and the `target` metric label.
const TargetEngagement = "event_engagement"

// EngagementRow is one flush's merged measures for one event row (database.EngagementTouch, which is
// what the flush's Postgres UPDATE applied to that row), in the shape pulse.event_engagement stores.
// The JSON form is the ingest_spool payload (format 2); the timestamp travels as integer microseconds
// and every float as Go's shortest exact text, so a spooled row is replayed bit for bit.
type EngagementRow struct {
	SiteID          string   `json:"site_id"`
	EventID         string   `json:"event_id"`
	EventTSMicros   int64    `json:"ts_us"`
	Duration        *float64 `json:"duration"`
	ScrollDepth     *int16   `json:"scroll_depth"`
	VisibleDuration *float64 `json:"visible_duration"`
	EngagedDuration *float64 `json:"engaged_duration"`
	// HumanSignals is the flush's OR of the reports' `hs` bits (tracker >= 1.11.0); nil when no
	// report carried them. A row spooled before the field existed replays as nil, which is what it
	// carried.
	HumanSignals *int16 `json:"human_signals"`
}

// EventTS is the event's timestamp as a UTC time.
func (r EngagementRow) EventTS() time.Time { return time.UnixMicro(r.EventTSMicros).UTC() }

// FromEngagementTouch converts one row a committed engagement flush updated.
func FromEngagementTouch(t database.EngagementTouch) EngagementRow {
	d := t.Update.Duration
	r := EngagementRow{
		SiteID:          t.SiteID,
		EventID:         t.EventID,
		EventTSMicros:   t.Timestamp.UTC().UnixMicro(),
		Duration:        &d,
		VisibleDuration: copyFloat(t.Update.VisibleDuration),
		EngagedDuration: copyFloat(t.Update.EngagedDuration),
	}
	if t.Update.ScrollDepth != nil {
		v := int16(*t.Update.ScrollDepth)
		r.ScrollDepth = &v
	}
	if t.Update.HumanSignals != nil {
		v := *t.Update.HumanSignals
		r.HumanSignals = &v
	}
	return r
}

func copyFloat(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// NewEngagementBatch forms a batch of engagement rows at instant now. A batch with no rows is nil.
// Version and token are fixed here, once, as for an events batch (NewBatch).
func NewEngagementBatch(rows []EngagementRow, now time.Time) *Batch {
	if len(rows) == 0 {
		return nil
	}
	v := uint64(now.UnixNano())
	return &Batch{Version: v, Token: engagementToken(v, rows), Engagement: rows}
}

func engagementToken(version uint64, rows []EngagementRow) string {
	h := sha256.New()
	var v [8]byte
	binary.BigEndian.PutUint64(v[:], version)
	h.Write(v[:])
	h.Write([]byte("engagement"))
	for _, r := range rows {
		h.Write([]byte{'\n'})
		h.Write([]byte(r.SiteID))
		h.Write([]byte(r.EventID))
		binary.BigEndian.PutUint64(v[:], uint64(r.EventTSMicros))
		h.Write(v[:])
	}
	return "ingest-" + hex.EncodeToString(h.Sum(nil))[:40]
}

// engagementAppendArgs returns r's values in engagementInsertColumns order.
func engagementAppendArgs(r EngagementRow, version uint64) []any {
	return []any{r.SiteID, r.EventTS(), r.EventID, r.Duration, r.ScrollDepth, r.VisibleDuration, r.EngagedDuration, r.HumanSignals, version}
}

// engagementInsertColumns is engagement_schema.sql's column list, in table order
// (TestEngagementSchemaColumnsMatchInsertColumns holds them equal).
var engagementInsertColumns = []string{
	"site_id", "event_ts", "event_id", "duration", "scroll_depth", "visible_duration", "engaged_duration", "human_signals", "_version",
}
