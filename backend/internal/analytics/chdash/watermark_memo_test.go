package chdash

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// PULSE-308: one read snapshot per request, and a memo of the newest CDC watermark seen. Every
// test here drives the watermark through the watermarkFunc seam (pingFunc's twin) against a client
// whose pool points at an address nothing listens on — no live ClickHouse, so these run in every
// `go test` pass. A statement that gets PAST the watermark gate fails on the dial instead, which is
// exactly how these tests tell "the gate passed" from "the gate went stale".

// fakeWatermark is a scripted pulse.cdc_state reader that counts its reads.
type fakeWatermark struct {
	mu    sync.Mutex
	value time.Time
	reads int
}

func (f *fakeWatermark) read(context.Context) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.value, nil
}

func (f *fakeWatermark) set(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.value = t
}

func (f *fakeWatermark) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func newMemoTestClient(t *testing.T, wm *fakeWatermark) *Client {
	t.Helper()
	c := Open(Config{
		Addr: []string{closedLocalAddr(t)}, Database: "default",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: time.Second,
	})
	t.Cleanup(func() { _ = c.Close() })
	c.watermarkFunc = wm.read
	return c
}

// TestWatermarkMemoSkipsTheRead: once a watermark at or past a snapshot has been seen, a second
// wait for that snapshot (or any earlier one) returns without reading pulse.cdc_state.
func TestWatermarkMemoSkipsTheRead(t *testing.T) {
	snap := time.Now().Add(-time.Minute)
	wm := &fakeWatermark{value: snap.Add(time.Millisecond)}
	c := newMemoTestClient(t, wm)

	if err := c.WaitForWatermark(context.Background(), snap, 100*time.Millisecond); err != nil {
		t.Fatalf("first wait: %v", err)
	}
	if got := wm.count(); got != 1 {
		t.Fatalf("first wait read the watermark %d times, want 1", got)
	}
	for _, s := range []time.Time{snap, snap.Add(-time.Hour)} {
		if err := c.WaitForWatermark(context.Background(), s, 100*time.Millisecond); err != nil {
			t.Fatalf("memo-covered wait for %v: %v", s, err)
		}
	}
	if got := wm.count(); got != 1 {
		t.Fatalf("memo-covered waits read the watermark (total %d reads), want no further read", got)
	}
}

// TestWatermarkMemoDropsOnRegression: a reading from a later-issued read that is LOWER than the
// memo means the watermark went backwards (a slot reset or a rebuild): the memo is dropped, and a
// wait it used to cover reads pulse.cdc_state again. Mutation: keep the memo on a lower newer
// reading (the old "never regress" rule) and the final wait is answered from the stale memo.
func TestWatermarkMemoDropsOnRegression(t *testing.T) {
	high := time.Now().Add(-time.Minute)
	low := high.Add(-30 * time.Second)
	wm := &fakeWatermark{value: high}
	c := newMemoTestClient(t, wm)

	if err := c.WaitForWatermark(context.Background(), high, 0); err != nil {
		t.Fatalf("seed wait: %v", err)
	}
	wm.set(low) // the slot was reset
	if err := c.WaitForWatermark(context.Background(), high.Add(time.Second), 0); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("wait past every watermark: err = %v, want ErrWatermarkStale", err)
	}
	reads := wm.count()
	// The memo held `high`, but a newer read saw `low`: the memo must no longer answer for `high`.
	if err := c.WaitForWatermark(context.Background(), high, 0); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("wait for the pre-reset watermark: err = %v, want ErrWatermarkStale (the memo survived a regression)", err)
	}
	if got := wm.count(); got != reads+1 {
		t.Fatalf("reads %d -> %d: the wait must read pulse.cdc_state again after a regression", reads, got)
	}
}

// TestWatermarkMemoOrdersReadingsByIssueNotCompletion: two concurrent waits can complete in either
// order, and around a slot reset a read issued BEFORE it can return AFTER one issued after it.
// Readings are ordered by when their read was issued, and either order of a regression drops the
// memo. Mutations: order by completion (treat every reading as the newest) and case
// "pre-reset read lands last" re-arms the stale value; drop the older-but-higher branch and the
// same case keeps a memo it must not.
func TestWatermarkMemoOrdersReadingsByIssueNotCompletion(t *testing.T) {
	base := time.Now()
	t1, t2 := base.Add(-2*time.Second), base.Add(-time.Second) // t1 issued before t2
	high := base.Add(-time.Minute)
	low := high.Add(-30 * time.Second)
	newClient := func() *Client { return newMemoTestClient(t, &fakeWatermark{}) }

	t.Run("pre-reset read lands last", func(t *testing.T) {
		c := newClient()
		c.observeWatermark(low, t2)  // issued after the reset, completed first
		c.observeWatermark(high, t1) // issued before the reset, completed last
		if c.watermarkCovers(high) || c.watermarkCovers(low) {
			t.Fatal("an older read's higher value re-armed the memo after a newer read saw the watermark lower")
		}
	})
	t.Run("pre-reset read lands first", func(t *testing.T) {
		c := newClient()
		c.observeWatermark(high, t1)
		c.observeWatermark(low, t2)
		if c.watermarkCovers(high) || c.watermarkCovers(low) {
			t.Fatal("a newer read's lower value did not drop the memo")
		}
	})
	t.Run("an older read's lower value is old news", func(t *testing.T) {
		c := newClient()
		c.observeWatermark(high, t2)
		c.observeWatermark(low, t1)
		if !c.watermarkCovers(high) {
			t.Fatal("a late, older, lower reading displaced a newer observation")
		}
	})
	t.Run("a newer higher reading advances", func(t *testing.T) {
		c := newClient()
		c.observeWatermark(low, t1)
		c.observeWatermark(high, t2)
		if !c.watermarkCovers(high) {
			t.Fatal("a newer, higher reading did not advance the memo")
		}
	})
}

// TestWatermarkMemoExpires: past the trust window (counted from when its read was issued) the memo
// answers nothing and the next wait reads again; a regression seen then drops it, and the next
// reading starts a fresh memo.
func TestWatermarkMemoExpires(t *testing.T) {
	high := time.Now().Add(-time.Minute)
	low := high.Add(-30 * time.Second)
	wm := &fakeWatermark{value: high}
	c := newMemoTestClient(t, wm)
	c.watermarkMemoTTL = 20 * time.Millisecond

	if err := c.WaitForWatermark(context.Background(), high, 0); err != nil {
		t.Fatalf("seed wait: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	wm.set(low)
	if err := c.WaitForWatermark(context.Background(), high, 0); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("wait after the trust window: err = %v, want ErrWatermarkStale (memo must not be trusted)", err)
	}
	if got := wm.count(); got != 2 {
		t.Fatalf("reads = %d, want 2 (seed + post-expiry)", got)
	}
	c.watermarkMemoTTL = watermarkMemoTrust
	if err := c.WaitForWatermark(context.Background(), low, 0); err != nil {
		t.Fatalf("wait at the new watermark: %v", err)
	}
	if err := c.WaitForWatermark(context.Background(), low, 0); err != nil {
		t.Fatalf("memo-covered wait at the new watermark: %v", err)
	}
	if got := wm.count(); got != 3 {
		t.Fatalf("reads = %d, want 3 (the fresh memo answers the last wait)", got)
	}
}

// TestWatermarkStaleStillTimesOut: with no reading ever reaching the snapshot, the wait polls
// until its budget and returns ErrWatermarkStale — the memo changes nothing here.
func TestWatermarkStaleStillTimesOut(t *testing.T) {
	snap := time.Now()
	wm := &fakeWatermark{value: snap.Add(-time.Second)}
	c := newMemoTestClient(t, wm)

	start := time.Now()
	err := c.WaitForWatermark(context.Background(), snap, 150*time.Millisecond)
	if !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("err = %v, want ErrWatermarkStale", err)
	}
	if el := time.Since(start); el < 150*time.Millisecond {
		t.Fatalf("returned after %v, before its 150 ms budget", el)
	}
	if got := wm.count(); got < 2 {
		t.Fatalf("polled %d times, want >= 2", got)
	}
}

// TestEveryArmWaitsForTheRequestSnapshot: every ClickHouse arm in this package takes its snapshot
// from the request (database.ReadSnapshotAt), not from its own time.Now(). The request's snapshot
// is a fixed instant a minute ago and the watermark sits just past it, so an arm that honours the
// request snapshot passes the gate at once and fails later on the dial; an arm that took its own
// time.Now() would find the watermark a minute behind and return ErrWatermarkStale.
//
// Mutation: restore any one arm's `time.Now()` snapshot and its case fails.
func TestEveryArmWaitsForTheRequestSnapshot(t *testing.T) {
	snap := time.Now().Add(-time.Minute)
	day := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	steps := []database.FunnelStep{{Order: 1, Name: "a", Value: "/a", Type: "exact"}, {Order: 2, Name: "b", Value: "/b", Type: "exact"}}
	live := [2]database.VisitorLiveRange{{From: day, To: day.Add(24 * time.Hour)}}
	rawPlan := database.VisitorStatePlan{Raw: live[:1]}
	const budget = 150 * time.Millisecond
	const site = "00000000-0000-0000-0000-000000000001"

	cases := map[string]func(ctx context.Context, c *Client) error{
		"visitors.state.Total": func(ctx context.Context, c *Client) error {
			_, err := c.VisitorStateArms(5*time.Second, budget).Total(ctx, site, "UTC", rawPlan)
			return err
		},
		"visitors.state.Page": func(ctx context.Context, c *Client) error {
			_, err := c.VisitorStateArms(5*time.Second, budget).Page(ctx, site, "UTC", rawPlan, "pageviews", "DESC", 10, 0)
			return err
		},
		"visitors.state.RawRecency": func(ctx context.Context, c *Client) error {
			_, err := c.VisitorStateArms(5*time.Second, budget).RawRecency(ctx, site, live[0], true, 10)
			return err
		},
		"visitors.state.VisitsByKeys": func(ctx context.Context, c *Client) error {
			_, err := c.VisitorStateArms(5*time.Second, budget).VisitsByKeys(ctx, site, "UTC", rawPlan, []string{"k"})
			return err
		},
		"visitors.ActiveKeys": func(ctx context.Context, c *Client) error {
			_, err := c.VisitorCHArms(5*time.Second, budget).ActiveKeys(ctx, site, []string{"s"}, day)
			return err
		},
		"funnels.DayStats": func(ctx context.Context, c *Client) error {
			_, err := c.FunnelCHArms(5*time.Second, budget).DayStats(ctx, site, steps, day, day.Add(24*time.Hour), database.PageFilters{})
			return err
		},
		"funnels.ExitPages": func(ctx context.Context, c *Client) error {
			_, err := c.FunnelCHArms(5*time.Second, budget).ExitPages(ctx, site, steps, day, day.Add(24*time.Hour), database.PageFilters{}, 0)
			return err
		},
		"funnels.Breakdown": func(ctx context.Context, c *Client) error {
			_, err := c.FunnelCHArms(5*time.Second, budget).Breakdown(ctx, site, steps, 0, "channel", day, day.Add(24*time.Hour), database.PageFilters{})
			return err
		},
		"funnels.Trends": func(ctx context.Context, c *Client) error {
			_, err := c.FunnelCHArms(5*time.Second, budget).Trends(ctx, site, steps, day, day.Add(24*time.Hour), "UTC", database.PageFilters{})
			return err
		},
		"journeys": func(ctx context.Context, c *Client) error {
			return c.JourneyCHArm(5*time.Second, budget)(ctx, site, day, day.Add(24*time.Hour), func(database.JourneyEventRow) error { return nil })
		},
		"site_list": func(ctx context.Context, c *Client) error {
			_, err := c.SiteListVisitors(ctx, []SiteListSite{{SiteID: site, Timezone: "UTC", Loc: time.UTC, Start: day, End: day.Add(24*time.Hour - time.Nanosecond)}}, false, "", budget)
			return err
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			wm := &fakeWatermark{value: snap.Add(time.Millisecond)}
			c := newMemoTestClient(t, wm)
			ctx := database.WithReadSnapshot(context.Background(), snap)
			err := run(ctx, c)
			if errors.Is(err, ErrWatermarkStale) {
				t.Fatalf("arm went stale: it did not wait for the request snapshot %v", snap)
			}
			if err == nil {
				t.Fatal("arm returned nil against an unreachable server: the statement never ran")
			}
			if wm.count() == 0 {
				t.Fatal("arm never consulted the watermark")
			}
		})
	}
}

// TestArmsOfOneRequestReadTheWatermarkOnce: three arms run in series under one request snapshot
// (a roster page's total -> recency walk -> keyed visits, all over the raw part of per-day state's
// plan) read pulse.cdc_state once between them. Before PULSE-308 each arm took its own snapshot and
// waited again.
func TestArmsOfOneRequestReadTheWatermarkOnce(t *testing.T) {
	snap := time.Now().Add(-time.Minute)
	wm := &fakeWatermark{value: snap.Add(time.Millisecond)}
	c := newMemoTestClient(t, wm)
	ctx := database.WithReadSnapshot(context.Background(), snap)
	day := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	raw := database.VisitorLiveRange{From: day, To: day.Add(24 * time.Hour)}
	plan := database.VisitorStatePlan{Raw: []database.VisitorLiveRange{raw}}
	arms := c.VisitorStateArms(5*time.Second, 150*time.Millisecond)

	_, _ = arms.Total(ctx, "s", "UTC", plan)
	_, _ = arms.RawRecency(ctx, "s", raw, true, 10)
	_, _ = arms.VisitsByKeys(ctx, "s", "UTC", plan, []string{"k"})
	if got := wm.count(); got != 1 {
		t.Fatalf("three arms of one request read the watermark %d times, want 1", got)
	}
}
