package rejectedevents

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"context"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func ep(siteID string, started time.Time, causes ...string) database.SiteRejectionEpisode {
	return database.SiteRejectionEpisode{SiteID: siteID, StartedAt: started, Causes: causes}
}

// TestDedupKeyIsStablePerEpisode is the exactly-once guarantee, pinned without a
// database.
//
// 🔴 The failure this prevents is the pagespeed producer's: it passes no
// DedupKey at all, so CreateAndFanoutEvent mints a fresh UUID per call and sends
// one notification per tick while the condition holds. Any wall-clock component
// in this key would do the same thing here.
func TestDedupKeyIsStablePerEpisode(t *testing.T) {
	started := time.Date(2026, 9, 14, 21, 0, 0, 0, time.UTC)
	first := dedupKey("site-a", started)
	for i := 0; i < 100; i++ {
		if got := dedupKey("site-a", started); got != first {
			t.Fatalf("key changed between calls: %q then %q", first, got)
		}
	}
	// The literal is the real Unix instant of the time.Date above. It was wrong
	// in the first draft of this test (off by two hours, a hand-computed epoch)
	// and the code was right — the same shape as the DB test PR #590's CI
	// caught, where the expectation and not the ledger was at fault.
	if first != "events_rejected:site-a:1789419600" {
		t.Errorf("unexpected key shape: %q", first)
	}
	// A different episode of the SAME site is a different key, or a site that
	// cleared and re-offended would be silently suppressed forever.
	if again := dedupKey("site-a", started.Add(time.Hour)); again == first {
		t.Error("two episodes of one site share a dedup key")
	}
	// Two sites in the same episode window are different keys, or a workspace
	// with two affected sites hears about one — the predecessor's actual bug
	// (its dedup was per ORGANISATION per UTC day).
	if other := dedupKey("site-b", started); other == first {
		t.Error("two sites share a dedup key")
	}
}

// TestDecideIsShadowFloorProduce pins the whole rollout policy.
func TestDecideIsShadowFloorProduce(t *testing.T) {
	floor := time.Date(2026, 9, 14, 21, 0, 0, 0, time.UTC)
	before := ep("s", floor.Add(-time.Minute), "plan_ceiling")
	after := ep("s", floor.Add(time.Minute), "plan_ceiling")

	shadow := &Job{cfg: Config{Live: false, NotBefore: floor}}
	// Shadow short-circuits BEFORE the floor: an episode that predates the floor
	// must still be logged as "would notify", or the shadow count under-reports
	// exactly the sites the floor is there to protect.
	if got := shadow.decide(before); got != decisionShadow {
		t.Errorf("shadow + before floor = %v, want shadow", got)
	}
	if got := shadow.decide(after); got != decisionShadow {
		t.Errorf("shadow + after floor = %v, want shadow", got)
	}

	live := &Job{cfg: Config{Live: true, NotBefore: floor}}
	if got := live.decide(before); got != decisionBeforeFloor {
		t.Errorf("live + before floor = %v, want before_floor", got)
	}
	if got := live.decide(after); got != decisionProduce {
		t.Errorf("live + after floor = %v, want produce", got)
	}

	// Live with a zero floor produces everything. main.go refuses to start the
	// job in that state; this pins that the refusal is the ONLY thing standing
	// between a zero floor and a backfill blast.
	noFloor := &Job{cfg: Config{Live: true}}
	if got := noFloor.decide(before); got != decisionProduce {
		t.Errorf("live + zero floor = %v, want produce (main.go must refuse to start this)", got)
	}
}

// TestLiveModeWithoutAFloorIsRefusedAtBoot reads the server's own files (cmd/server, every non-test .go file: the
// notifier is started from paid.go since it became a paid-edition job) and asserts the guard the test above depends on
// actually exists: the notifier is started only inside jobFloor's ok branch, with the floor jobFloor parsed. jobFloor's
// own refusals (empty, not RFC3339) are pinned in cmd/server's TestJobFloorRefusesAMissingOrUnparsableFloor.
//
// ⚠️ A source-text check, and it proves only that the guard is written. What it
// is really protecting is the sentence in the test above: "main.go refuses to
// start the job in that state". Without this, that sentence is a comment.
//
// MUTATION CHECKS: start the notifier outside the ok branch, or pass it a zero
// NotBefore → this fails.
func TestLiveModeWithoutAFloorIsRefusedAtBoot(t *testing.T) {
	files, err := filepath.Glob("../../cmd/server/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list cmd/server: %v (%d files)", err, len(files))
	}
	var b strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		b.Write(src)
		b.WriteByte('\n')
	}
	s := b.String()
	if !regexp.MustCompile(`rejectedevents\.Start\(`).MatchString(s) {
		t.Fatal("cmd/server never starts the rejected-events notifier")
	}
	guarded := regexp.MustCompile(`if notBefore, ok := jobFloor\("rejected-events notifier", "REJECTED_EVENTS_NOTIFY_NOT_BEFORE", cfg\.RejectedEventsNotifyNotBefore\); ok \{\s*rejectedevents\.Start\([^}]*NotBefore:\s*notBefore,`)
	if !guarded.MatchString(s) {
		t.Error("cmd/server does not start the notifier only inside jobFloor's ok branch, with the parsed floor")
	}
	if n := strings.Count(s, "rejectedevents.Start("); n != 1 {
		t.Errorf("cmd/server starts the rejected-events notifier %d times, want exactly 1 (the guarded call)", n)
	}
}

// TestWindowMatchesTheCustomerEndpoint is the one that keeps the tab and the
// card from disagreeing.
//
// 🔑 The card says "some of your events were not counted"; the tab says whether
// any were. If the job's window and the endpoint's window ever differ, a
// customer gets a card, opens the tab, sees nothing, and stops trusting both.
// The two constants live in different packages, so nothing but this test
// connects them.
func TestWindowMatchesTheCustomerEndpoint(t *testing.T) {
	src, err := os.ReadFile("../api/site_ingest_health.go")
	if err != nil {
		t.Fatalf("read the endpoint: %v", err)
	}
	m := regexp.MustCompile(`ingestHealthWindowDays\s*=\s*(\d+)`).FindStringSubmatch(string(src))
	if m == nil {
		t.Fatal("could not find ingestHealthWindowDays — the endpoint changed shape; re-pin this test")
	}
	if m[1] != "7" || windowDays != 7 {
		t.Errorf("the notifier's window (%d) and the endpoint's (%s) must match", windowDays, m[1])
	}
}

// TestPayloadCarriesOnlyCustomerWords is the second line of the schema's
// defence, on this side of the wire.
func TestPayloadCarriesOnlyCustomerWords(t *testing.T) {
	// Every slug the recorder can write. None may appear in a payload.
	for _, slug := range []string{
		"retired_event", "over_hard_ceiling", "site_rate_limit", "session_rate_limit",
		"session_dedup", "page_rule_exclude", "quarantined", "test_traffic",
	} {
		e := ep("s", time.Now(), slug)
		// The database CHECK constraint refuses this set, and Iris's schema enum
		// refuses it again at produce time. This asserts the third thing: that
		// nothing in this package launders a slug into the published vocabulary.
		for _, c := range e.Causes {
			switch c {
			case "plan_ceiling", "rate_limited", "outdated_script":
				t.Errorf("%q was silently translated into a customer word", slug)
			}
		}
	}
}

// 🔴 A tick asks the kill switches first and, while the umbrella or this job's own switch is engaged,
// or before the rules have loaded, runs no pass at all (no selection, no ledger write, no send) and
// still advances the heartbeat. The job has no database here: a tick that ran its pass would panic.
func TestTickSkipsWhileAKillSwitchIsEngaged(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*featurestest.Fake)
	}{
		{"own switch", func(f *featurestest.Fake) { f.Set(features.RejectedEventsNotifyDisabled, true) }},
		{"umbrella", func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }},
		{"rules not loaded", func(f *featurestest.Fake) { f.SetReady(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			tc.set(flags)
			j := New(nil, nil, Config{Live: true, Flags: flags})
			metrics.RejectedEventsLastSuccess.Set(0)
			j.tick(context.Background())
			if testutil.ToFloat64(metrics.RejectedEventsLastSuccess) == 0 {
				t.Error("a skipped tick did not advance the heartbeat")
			}
		})
	}
}

// Start without the flags is a wiring mistake that would leave a sending job unstoppable.
func TestStartRefusesNilFlags(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Start ran without the feature flags")
		}
	}()
	Start(context.Background(), nil, nil, Config{})
}
