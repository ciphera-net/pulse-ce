package database_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
)

// TestSiteActiveHoursReadsEachSitesHours: the statement the install-silent notifier measures quiet thresholds from
// (database.SiteActiveHoursClickHouseSQL), executed by the production client as the restricted dashboard user: each
// site's hours with an event, sorted and once each, a tombstoned row not counted, the span half-open, and a site with
// nothing in it absent. Self-skips without TEST_CLICKHOUSE_ADDR; named in
// ci/selectors/cdc-test-b/chdash-equivalence/internal/database/site-quiet-threshold.txt.
// MUTATION CHECKS: groupArray for groupUniqArray counts hour 00 twice; dropping `_deleted = 0` adds hour 02;
// `timestamp <= {to}` adds the hour at the span's end.
func TestSiteActiveHoursReadsEachSitesHours(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	ctx := context.Background()
	siteA, siteB, siteC := uuid.NewString(), uuid.NewString(), uuid.NewString()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	insert := func(site string, at time.Time, deleted uint8) {
		t.Helper()
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted)
			VALUES ({id:UUID}, {site:UUID}, {sess:String}, 'pageview', '/', 'desktop', {ts:DateTime64(6)}, false, 1, {del:UInt8})`,
			chdriver.Named("id", uuid.NewString()), chdriver.Named("site", site), chdriver.Named("sess", hexKey("sqh")),
			chdriver.Named("ts", chMicros(at)), chdriver.Named("del", deleted)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	insert(siteA, base.Add(10*time.Minute), 0)
	insert(siteA, base.Add(50*time.Minute), 0) // the same hour again: one hour
	insert(siteA, base.Add(2*time.Hour+5*time.Minute), 1)
	insert(siteA, base.Add(5*time.Hour+time.Minute), 0)
	insert(siteA, base.Add(48*time.Hour), 0) // at the span's end: outside [from, to)
	insert(siteB, base.Add(3*time.Hour+30*time.Minute), 0)

	got, err := cc.SiteActiveHours(ctx, []string{siteA, siteB, siteC}, base, base.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	utc := func(hs []time.Time) []time.Time {
		out := make([]time.Time, len(hs))
		for i, h := range hs {
			out[i] = h.UTC()
		}
		return out
	}
	if want := []time.Time{base, base.Add(5 * time.Hour)}; !reflect.DeepEqual(utc(got[siteA]), want) {
		t.Errorf("site A's hours = %v, want %v", got[siteA], want)
	}
	if want := []time.Time{base.Add(3 * time.Hour)}; !reflect.DeepEqual(utc(got[siteB]), want) {
		t.Errorf("site B's hours = %v, want %v", got[siteB], want)
	}
	if hs, ok := got[siteC]; ok {
		t.Errorf("a site with no event in the span is in the answer: %v", hs)
	}
	if empty, err := cc.SiteActiveHours(ctx, nil, base, base.Add(time.Hour)); err != nil || len(empty) != 0 {
		t.Errorf("no sites: %v, %v", empty, err)
	}
}
