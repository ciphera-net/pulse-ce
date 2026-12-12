package ingestch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The table's columns are exactly what the writer inserts, and every measure (and _version) is
// folded with max — the property that makes beacon order, concurrent pods and replays irrelevant.
// Mutation: any other function (any, anyLast, sum …) on any column fails here before it fails the
// equivalence suite.
func TestEngagementSchemaColumnsAndMaxFold(t *testing.T) {
	stmts := splitSQLStatements(engagementSchemaSQL)
	if len(stmts) != 1 {
		t.Fatalf("engagement_schema.sql has %d statements, want 1", len(stmts))
	}
	body := stmts[0][strings.Index(stmts[0], "(")+1 : strings.Index(stmts[0], "ENGINE")]
	var cols []string
	folds := map[string]string{}
	re := regexp.MustCompile(`^SimpleAggregateFunction\((\w+),`)
	for _, line := range strings.Split(body, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		cols = append(cols, f[0])
		if m := re.FindStringSubmatch(strings.Join(f[1:], " ")); m != nil {
			folds[f[0]] = m[1]
		}
	}
	if !reflect.DeepEqual(cols, engagementInsertColumns) {
		t.Fatalf("event_engagement columns\n%v\nwant the insert columns\n%v", cols, engagementInsertColumns)
	}
	for _, c := range []string{"duration", "scroll_depth", "visible_duration", "engaged_duration", "_version"} {
		if folds[c] != "max" {
			t.Errorf("%s is folded with %q, want max", c, folds[c])
		}
	}
	// The human-signal bits are a bitmask: max() would keep the larger number and drop bits the
	// other report set (4 against 1 keeps 4, losing the input bit). OR keeps both, in any order.
	if folds["human_signals"] != "groupBitOr" {
		t.Errorf("human_signals is folded with %q, want groupBitOr", folds["human_signals"])
	}
	for _, want := range []string{"ENGINE = AggregatingMergeTree", "PARTITION BY toYYYYMM(event_ts)", "ORDER BY (site_id, event_ts, event_id)"} {
		if !strings.Contains(stmts[0], want) {
			t.Errorf("engagement_schema.sql lacks %q", want)
		}
	}
	if n := len(engagementAppendArgs(EngagementRow{}, 1)); n != len(engagementInsertColumns) {
		t.Fatalf("engagementAppendArgs returns %d values for %d columns", n, len(engagementInsertColumns))
	}
}

func i16p(i int16) *int16 { return &i }

func engagementTouches() []database.EngagementTouch {
	ts := time.Date(2026, 10, 4, 1, 2, 3, 456_789_000, time.UTC)
	return []database.EngagementTouch{
		{EventID: "00000000-0000-4000-8000-0000000000a1", SiteID: "00000000-0000-4000-8000-000000000001", Timestamp: ts,
			Update: database.EngagementUpdate{Duration: 0.1 + 0.2, VisibleDuration: fp(1e-7), ScrollDepth: ip(100), HumanSignals: i16p(13)}},
		{EventID: "00000000-0000-4000-8000-0000000000a2", SiteID: "00000000-0000-4000-8000-000000000001", Timestamp: ts.Add(time.Microsecond),
			Quarantined: true, Update: database.EngagementUpdate{Duration: 86400, EngagedDuration: fp(0)}},
	}
}

// A spooled engagement batch comes back bit for bit: format 2, NULL stays NULL, 0 stays 0, a float
// keeps every bit, the timestamp its microsecond.
func TestEngagementPayloadRoundTrip(t *testing.T) {
	var rows []EngagementRow
	for _, tc := range engagementTouches() {
		rows = append(rows, FromEngagementTouch(tc))
	}
	b := NewEngagementBatch(rows, time.Unix(1_760_000_000, 7))
	payload, format, err := encodePayload(b)
	if err != nil || format != spoolFormatEngagement {
		t.Fatalf("format %d, %v", format, err)
	}
	back := &Batch{}
	if err := decodePayload(format, payload, back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back.Engagement, rows) || len(back.Rows) != 0 {
		t.Fatalf("round trip changed the rows:\n%+v\n%+v", back.Engagement, rows)
	}
	r := back.Engagement[1]
	if r.VisibleDuration != nil || r.ScrollDepth != nil || r.EngagedDuration == nil || *r.EngagedDuration != 0 || r.HumanSignals != nil {
		t.Fatalf("NULL/0 did not survive: %+v", r)
	}
	if hs := back.Engagement[0].HumanSignals; hs == nil || *hs != 13 {
		t.Fatalf("the hs bits did not survive: %v", hs)
	}
	if *back.Engagement[0].Duration != 0.1+0.2 || back.Engagement[0].EventTS() != engagementTouches()[0].Timestamp {
		t.Fatalf("a value lost bits: %+v", back.Engagement[0])
	}
	if b.Len() != 2 || !b.oldestCreatedAt().Equal(time.Unix(1_760_000_000, 7).UTC()) {
		t.Fatalf("Len %d, oldest %v", b.Len(), b.oldestCreatedAt())
	}
}

// A row spooled before human_signals existed replays as NULL ("no report carried hs"), never 0, which
// would read as a report with no input in it.
func TestEngagementPayloadSpooledBeforeHumanSignalsReplaysNull(t *testing.T) {
	var r EngagementRow
	old := `{"site_id":"00000000-0000-4000-8000-000000000001","event_id":"00000000-0000-4000-8000-0000000000a1","ts_us":1759539723456789,"duration":3,"scroll_depth":null,"visible_duration":null,"engaged_duration":2}`
	if err := json.Unmarshal([]byte(old), &r); err != nil {
		t.Fatal(err)
	}
	if r.HumanSignals != nil || r.EngagedDuration == nil || *r.EngagedDuration != 2 {
		t.Fatalf("an old spooled row decoded as %+v", r)
	}
}

// FromEngagementTouch copies the bits, so a later merge into the buffer's update cannot change a row
// that is already formed.
func TestFromEngagementTouchCopiesHumanSignals(t *testing.T) {
	hs := int16(5)
	row := FromEngagementTouch(database.EngagementTouch{EventID: "e", SiteID: "s", Timestamp: time.Unix(1, 0),
		Update: database.EngagementUpdate{Duration: 1, HumanSignals: &hs}})
	hs = 7
	if row.HumanSignals == nil || *row.HumanSignals != 5 {
		t.Fatalf("human_signals %v, want a copy of 5", row.HumanSignals)
	}
	if args := engagementAppendArgs(row, 1); args[7] != row.HumanSignals {
		t.Fatalf("engagementAppendArgs puts %v at human_signals", args[7])
	}
}

func TestEngagementBatchVersionAndTokenAreFixedAtFormation(t *testing.T) {
	var rows []EngagementRow
	for _, tc := range engagementTouches() {
		rows = append(rows, FromEngagementTouch(tc))
	}
	at := time.Unix(1_760_000_000, 123)
	a, b := NewEngagementBatch(rows, at), NewEngagementBatch(rows, at)
	if a.Version != uint64(at.UnixNano()) || a.Token != b.Token {
		t.Fatalf("version %d / tokens %s %s", a.Version, a.Token, b.Token)
	}
	if c := NewEngagementBatch(rows, at.Add(1)); c.Token == a.Token {
		t.Fatal("a different version produced the same token")
	}
	if NewEngagementBatch(nil, at) != nil {
		t.Fatal("an empty batch is not nil")
	}
}

// The engagement lane is the step-2 lane with another payload: a failed insert spools the batch
// (format 2, its version kept), the drainer replays it, nothing is lost.
func TestLaneSpoolsAndDrainsEngagementBatches(t *testing.T) {
	ch, spool := &fakeCH{}, newMemSpool()
	ch.setFail(errors.New("clickhouse down"))
	lane := NewLane(TargetEngagement, ch, spool, LaneConfig{ProbeInterval: time.Hour, DrainPoll: 20 * time.Millisecond,
		RetryBase: 10 * time.Millisecond, RetryMax: 20 * time.Millisecond})
	lane.Start()
	lane.SubmitEngagement(engagementTouches())
	lane.SubmitEngagement(engagementTouches()[:1])
	waitFor(t, 2*time.Second, "both engagement batches spooled", func() bool { return spool.rows() == 3 })
	spool.mu.Lock()
	var versions []uint64
	for _, e := range spool.entries {
		versions = append(versions, e.b.Version)
		if len(e.b.Rows) != 0 || len(e.b.Engagement) == 0 {
			spool.mu.Unlock()
			t.Fatal("an engagement batch was spooled as an events batch")
		}
	}
	spool.mu.Unlock()
	ch.setFail(nil)
	waitFor(t, 3*time.Second, "the spool drained into ClickHouse", func() bool { return spool.count() == 0 && ch.rows() == 3 })
	lane.Stop()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	seen := map[uint64]bool{}
	for _, b := range ch.got {
		seen[b.Version] = true
	}
	for _, v := range versions {
		if !seen[v] {
			t.Fatalf("version %d was not replayed as formed", v)
		}
	}
}

// The writer refuses a target it has no schema for before touching ClickHouse.
func TestWriterRefusesAnUnknownTarget(t *testing.T) {
	w := &Writer{schemaApplied: map[string]bool{TargetShadow: true, TargetEngagement: true}}
	eb := NewEngagementBatch([]EngagementRow{FromEngagementTouch(engagementTouches()[0])}, time.Now())
	if err := w.Insert(context.Background(), "nope", eb); err == nil || !strings.Contains(err.Error(), "unknown insert target") {
		t.Fatalf("unknown target: %v", err)
	}
}

// Steps 3 and 4 meet in Writer.insert, which writes each target's dirty markers before its rows. A
// target with no entry in dirtyTables is refused there, so its every insert would fail and spool for
// good: every insert target must name its marker table. event_engagement names none (an empty entry)
// until the cut (design §4A.10: CDC marks the days an engagement change moves, from the Postgres
// UPDATE); the shadow's go to ds_dirty_shadow, never ds_dirty.
func TestEveryInsertTargetNamesItsDirtyMarkerTable(t *testing.T) {
	for target := range targetSchemas {
		if _, ok := dirtyTables[target]; !ok {
			t.Errorf("insert target %q has no dirtyTables entry: Writer.insert would refuse every batch", target)
		}
	}
	for target := range dirtyTables {
		if _, ok := targetSchemas[target]; !ok {
			t.Errorf("dirtyTables names %q, which is not an insert target", target)
		}
	}
	if got := dirtyTables[TargetEngagement]; got != "" {
		t.Errorf("event_engagement writes markers to %q before the cut; want none", got)
	}
	if got := dirtyTables[TargetShadow]; got != "ds_dirty_shadow" {
		t.Errorf("the shadow's markers go to %q; want ds_dirty_shadow", got)
	}
	if !strings.Contains(targetSchemas[TargetShadow], "ds_dirty_shadow") {
		t.Error("the shadow's schema does not create ds_dirty_shadow, the table its markers are written to")
	}
}
