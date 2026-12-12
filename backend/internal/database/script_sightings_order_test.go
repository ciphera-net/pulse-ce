package database

import (
	"fmt"
	"testing"
	"time"
)

// * The order FlushScriptSightings takes its rows' locks in: by site, then host, whatever order the batch came in
// * (it comes from a map), on a copy, so the caller's batch is what it was. Two replicas flushing the same rows then
// * lock them in one order (TestFlushScriptSightingsLocksItsRowsInOneOrder holds it against Postgres).
// *
// * MUTATION CHECK: sort by host before site, or return the batch as it came, and this goes red.
func TestSightingsAreFlushedInLockOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	var batch []ScriptSighting
	for _, site := range []string{"site-c", "site-a", "site-b"} {
		for _, host := range []string{"z.example", "a.example", "m.example"} {
			batch = append(batch, ScriptSighting{SiteID: site, Host: host, Kind: SightingKindOther, FirstSeenAt: t0, LastSeenAt: t0, Events: 1})
		}
	}
	before := fmt.Sprint(batch)

	got := sightingsInLockOrder(batch)
	var order []string
	for _, s := range got {
		order = append(order, s.SiteID+"/"+s.Host)
	}
	want := "[site-a/a.example site-a/m.example site-a/z.example site-b/a.example site-b/m.example site-b/z.example site-c/a.example site-c/m.example site-c/z.example]"
	if fmt.Sprint(order) != want {
		t.Errorf("lock order %v, want %s", order, want)
	}
	if fmt.Sprint(batch) != before {
		t.Error("the caller's batch was reordered in place")
	}
}
