package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// commandRecorder is a redis.Hook that records every command's key(s) so a test can assert
// exactly what Redis traffic one call produced — the vehicle for pinning "the freshness check
// transfers only the companion key" (PULSE-235 round-2 review finding 2), since miniredis alone
// cannot distinguish "read one small key" from "read and discard a large one."
type commandRecorder struct {
	mu   sync.Mutex
	cmds []string
}

func (r *commandRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cmds = nil
}

func (r *commandRecorder) commands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.cmds))
	copy(out, r.cmds)
	return out
}

func (r *commandRecorder) DialHook(next redis.DialHook) redis.DialHook { return next }

func (r *commandRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (r *commandRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		parts := make([]string, 0, len(cmd.Args()))
		for _, a := range cmd.Args() {
			parts = append(parts, fmt.Sprint(a))
		}
		r.mu.Lock()
		r.cmds = append(r.cmds, strings.Join(parts, " "))
		r.mu.Unlock()
		return next(ctx, cmd)
	}
}

// TestDashboardBuildDurationTransfersOnlyTheCompanionAndAsofKeys is the core PULSE-235 round-2
// pin for finding 2, updated for round 3's self-describing companion (see
// TestDashboardBuildDurationDiscardsAStaleCompanionFromAnOldStyleWriter below for why a second key
// is now read): DashboardBuildDuration, called on every warmer tick for every registered key, must
// issue exactly ONE Redis command — an MGET of the small asof and buildDurationKey companion keys
// — and must NEVER touch the data key at all, which can hold the full dashboard payload (every
// breakdown card, every daily stat) just to learn one int64.
//
// MUTATION CHECK: revert DashboardBuildDuration to decode the full payload at the DATA key (its
// pre-round-2 shape) — this fails two ways: the recorded command targets the data key instead of
// the asof/companion pair, and (independently) more than one command is issued once
// GetDashboard-style decoding is added back.
func TestDashboardBuildDurationTransfersOnlyTheCompanionAndAsofKeys(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-companion", "2026-10-03", "2026-10-03", "hour"

	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		BuildDuration: 17500 * time.Millisecond,
	}, DashboardRangeOpen)

	rec := &commandRecorder{}
	c.client.AddHook(rec)

	d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, "")
	if !ok || d != 17500*time.Millisecond {
		t.Fatalf("DashboardBuildDuration = (%v, %v), want (17.5s, true)", d, ok)
	}

	cmds := rec.commands()
	if len(cmds) != 1 {
		t.Fatalf("DashboardBuildDuration issued %d Redis commands, want exactly 1: %v", len(cmds), cmds)
	}

	dataKey := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
	wantCmd := fmt.Sprintf("mget %s %s", asofKey(dataKey), buildDurationKey(dataKey))
	if cmds[0] != wantCmd {
		t.Fatalf("DashboardBuildDuration's only command = %q, want %q (an MGET of the asof and companion keys, never the data key %q)",
			cmds[0], wantCmd, dataKey)
	}
}

// TestDashboardBuildDurationDiscardsAStaleCompanionFromAnOldStyleWriter is the PULSE-235 round-3
// pin for finding 2: during a rolling deploy, a pod still running the PRE-round-3 two-key CAS
// script (data + asof only) can win a legitimate compare-and-set — it offers a genuinely newer
// SnapshotAt — and advance the data and asof keys without ever touching the buildDuration
// companion. The companion then describes a payload that is no longer there. DashboardBuildDuration
// must notice the mismatch between the companion's embedded asof and the asof key's CURRENT value
// and report "unmeasured", never the orphaned duration.
//
// MUTATION CHECK: delete the asof-match check (return the decoded duration unconditionally once
// the companion parses) — this test fails, reporting the stale 12s instead of (0, false).
func TestDashboardBuildDurationDiscardsAStaleCompanionFromAnOldStyleWriter(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-old-writer", "2026-10-03", "2026-10-03", "hour"

	t1 := time.Now()
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt:    t1,
		BuildDuration: 12 * time.Second,
	}, DashboardRangeOpen)

	if d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, ""); !ok || d != 12*time.Second {
		t.Fatalf("setup: DashboardBuildDuration = (%v, %v), want (12s, true)", d, ok)
	}

	// Simulate an OLD POD's pre-round-3 2-key write: a newer snapshot, written directly to the
	// data and asof keys with client.Set calls (exactly what the old 2-key CAS script did), never
	// touching the companion key at all.
	dataKey := buildDashboardCacheKey(siteID, start, end, interval, 10, "")
	t2 := t1.Add(time.Second)
	newPayload, err := json.Marshal(&DashboardCachedData{SnapshotAt: t2})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := c.client.Set(ctx, dataKey, newPayload, time.Minute).Err(); err != nil {
		t.Fatalf("simulate old-pod data write: %v", err)
	}
	if err := c.client.Set(ctx, asofKey(dataKey), strconv.FormatInt(t2.UnixNano(), 10), time.Minute).Err(); err != nil {
		t.Fatalf("simulate old-pod asof write: %v", err)
	}

	d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, "")
	if ok || d != 0 {
		t.Fatalf("DashboardBuildDuration after an old-style 2-key write with a newer asof = (%v, %v), want (0, false) — the stale companion must be discarded, not reported as the new entry's build time", d, ok)
	}
}

// TestDashboardCacheCASKeepsPayloadAndCompanionConsistentUnderConcurrentWriters pins
// setDashboardIfNewerScript's atomicity claim end to end: a write whose SnapshotAt is OLDER than
// what is already cached is refused and touches NEITHER the payload nor the companion key — never
// a split where one updates and the other does not. Simulates two "concurrent" writers (a slower
// build that started earlier, racing a faster one that started later and finished first) by
// writing the newer snapshot FIRST, then offering the older one.
//
// MUTATION CHECK: have SetDashboard write the companion key OUTSIDE the Lua script (a second,
// separate client.Set call after the Eval) — the CAS rejection below would still refuse the data
// key but the companion key would be overwritten unconditionally, and the final assertion
// (companion still reports the WINNING 20s build) would fail.
func TestDashboardCacheCASKeepsPayloadAndCompanionConsistentUnderConcurrentWriters(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-race", "2026-10-03", "2026-10-03", "hour"

	newer := time.Now()
	older := newer.Add(-5 * time.Second)

	// The faster build (started later, finished first) wins the race and writes first.
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt:    newer,
		BuildDuration: 20 * time.Second,
	}, DashboardRangeOpen)

	// The slower build (started earlier) finishes second but carries an OLDER snapshot — the CAS
	// must refuse this write entirely.
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt:    older,
		BuildDuration: 5 * time.Second,
	}, DashboardRangeOpen)

	cached, found := c.GetDashboard(ctx, siteID, start, end, interval, 10, "")
	if !found {
		t.Fatal("entry disappeared")
	}
	if !cached.SnapshotAt.Equal(newer) {
		t.Fatalf("payload SnapshotAt = %v, want the WINNING newer snapshot %v (the older write must have been refused)", cached.SnapshotAt, newer)
	}

	d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, "")
	if !ok || d != 20*time.Second {
		t.Fatalf("DashboardBuildDuration = (%v, %v), want (20s, true) — the companion key must agree with the WINNING payload, never the refused 5s write", d, ok)
	}
}

// TestDashboardCacheCASClearsCompanionWhenTheWinningWriteIsUnmeasured pins the other half of CAS
// consistency: an ACCEPTED write (newer snapshot) whose own build time is unmeasured must CLEAR a
// previous entry's companion key, not leave its real number sitting there looking current for the
// brand new (and differently-measured, or unmeasured) entry that just replaced it.
//
// MUTATION CHECK: have the Lua script skip the companion key entirely when ARGV[4]==” (never DEL)
// instead of deleting it — DashboardBuildDuration below would wrongly report the STALE 12s from
// the first write instead of (0, false).
func TestDashboardCacheCASClearsCompanionWhenTheWinningWriteIsUnmeasured(t *testing.T) {
	c, _ := newTestDashboardCache(t)
	ctx := context.Background()
	const siteID, start, end, interval = "site-clears", "2026-10-03", "2026-10-03", "hour"

	t1 := time.Now()
	t2 := t1.Add(time.Second)

	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt:    t1,
		BuildDuration: 12 * time.Second,
	}, DashboardRangeOpen)

	if d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, ""); !ok || d != 12*time.Second {
		t.Fatalf("setup: DashboardBuildDuration = (%v, %v), want (12s, true)", d, ok)
	}

	// A newer write that could not measure its own build time (BuildDuration left zero).
	c.SetDashboard(ctx, siteID, start, end, interval, 10, "", &DashboardCachedData{
		SnapshotAt: t2,
	}, DashboardRangeOpen)

	d, ok := c.DashboardBuildDuration(ctx, siteID, start, end, interval, 10, "")
	if ok || d != 0 {
		t.Fatalf("DashboardBuildDuration after an unmeasured winning write = (%v, %v), want (0, false) — the stale 12s companion must be cleared, not left behind", d, ok)
	}
}
