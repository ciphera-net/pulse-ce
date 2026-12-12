package installsilent

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"context"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return ts
}

// 🔴 THE ONE THAT MATTERS MOST. Two replicas run a full pass every hour; what
// stops the second one sending is Iris's UNIQUE INDEX on (product, dedup_key).
// That only holds while the key is stable across passes for one episode.
func TestDedupKeysAreStablePerEpisode(t *testing.T) {
	start := at(t, "2026-09-01T09:30:00Z")
	s1, s2 := silentDedupKey("site-a", start), silentDedupKey("site-a", start)
	if s1 != s2 {
		t.Fatalf("silent key is not stable: %q then %q", s1, s2)
	}
	if want := fmt.Sprintf("install_silent:site-a:%d", start.Unix()); s1 != want {
		t.Errorf("silent key = %q, want %q", s1, want)
	}
	// A year is the cheapest canary for a wall-clock component: the epoch
	// seconds of an instant carry no "2026", so any date-shaped substring means
	// something time-varying leaked into the key.
	for _, y := range []string{"2026", "2027"} {
		if strings.Contains(s1, y) {
			t.Errorf("dedup key contains what looks like a date (%q): %q", y, s1)
		}
	}
	r := recoveredDedupKey("site-a", start)
	if !strings.HasSuffix(r, fmt.Sprintf(":%d", start.Unix())) || !strings.HasPrefix(r, "install_recovered:") {
		t.Errorf("recovered key does not share the episode start: %q", r)
	}
	if r == s1 {
		t.Error("silent and recovered keys collide — the recovery would answer duplicate:true and never send")
	}
}

func TestDedupKeysDifferPerSiteAndPerEpisode(t *testing.T) {
	start := at(t, "2026-09-01T09:30:00Z")
	if silentDedupKey("site-a", start) == silentDedupKey("site-b", start) {
		t.Error("two sites share a key — one of them would never be told")
	}
	if silentDedupKey("site-a", start) == silentDedupKey("site-a", start.Add(time.Hour)) {
		t.Error("two episodes of one site share a key — the second silence would never be told")
	}
}

// The floor is what makes enabling the feature safe: episodes observed before
// it are a ledger, never a backlog of alarms.
func TestDecideHonoursShadowThenFloorThenProduces(t *testing.T) {
	floor := at(t, "2026-09-15T00:00:00Z")
	before := database.InstallSilenceEpisode{OpenedAt: floor.Add(-time.Hour)}
	after := database.InstallSilenceEpisode{OpenedAt: floor.Add(time.Hour)}

	shadow := New(nil, nil, Config{Live: false, NotBefore: floor})
	if got := shadow.decide(after); got != decisionShadow {
		t.Errorf("shadow mode produced a %v decision", got)
	}

	live := New(nil, nil, Config{Live: true, NotBefore: floor})
	if got := live.decide(before); got != decisionBeforeFloor {
		t.Errorf("an episode opened before the floor was not held back: %v", got)
	}
	if got := live.decide(after); got != decisionProduce {
		t.Errorf("an episode opened after the floor was not produced: %v", got)
	}

	// The floor reads opened_at, never started_at: a site quiet since before
	// the floor but first OBSERVED after it is genuinely news.
	oldStartNewOpen := database.InstallSilenceEpisode{StartedAt: floor.Add(-30 * 24 * time.Hour), OpenedAt: floor.Add(time.Minute)}
	if got := live.decide(oldStartNewOpen); got != decisionProduce {
		t.Errorf("the floor was applied to started_at instead of opened_at: %v", got)
	}

	noFloor := New(nil, nil, Config{Live: true})
	if got := noFloor.decide(before); got != decisionProduce {
		t.Errorf("a zero floor should not hold anything back: %v", got)
	}
}

// TestMeasuredThresholds: each measured site gets the threshold its hours give (database.QuietAfterHours); a site with
// no hour in the span is left out, so its stored threshold stands rather than being reset.
func TestMeasuredThresholds(t *testing.T) {
	last := time.Date(2026, 11, 10, 16, 0, 0, 0, time.UTC)
	every := func(n int) []time.Time {
		out := make([]time.Time, n)
		for i := range out {
			out[i] = last.Add(-time.Duration(n-1-i) * time.Hour)
		}
		return out
	}
	sites := []database.QuietRhythmSite{
		{ID: "busy", FirstEventAt: last.AddDate(0, -3, 0)},
		{ID: "new", FirstEventAt: last.Add(-48 * time.Hour)},
		{ID: "quiet-for-weeks", FirstEventAt: last.AddDate(0, -3, 0)},
	}
	got := measuredThresholds(sites, map[string][]time.Time{"busy": every(30 * 24), "new": every(48)})
	want := map[string]int{"busy": database.QuietAfterMinHours, "new": database.QuietAfterMaxHours}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("measured %v, want %v (a site with no hour in the span keeps its stored threshold)", got, want)
	}
}

// The wire shape is iris's pulse.site_install_silent.v1 / _recovered.v1 —
// closed objects — so the field names are a contract, not a convention.
func TestPayloadsMatchTheIrisSchemas(t *testing.T) {
	b, _ := json.Marshal(notifications.SiteInstallSilentPayload{SiteID: "s", LastEventAt: "2026-09-01T09:30:00Z", Domain: "example.com"})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"site_id", "last_event_at", "domain"} {
		if _, ok := m[k]; !ok {
			t.Errorf("silent payload lacks %q: %s", k, b)
		}
	}
	if len(m) != 3 {
		t.Errorf("silent payload carries an extra field the closed schema would reject: %s", b)
	}
	b, _ = json.Marshal(notifications.SiteInstallRecoveredPayload{SiteID: "s", SilentSeconds: 90})
	m = nil
	_ = json.Unmarshal(b, &m)
	if _, ok := m["silent_seconds"]; !ok {
		t.Errorf("recovered payload lacks silent_seconds: %s", b)
	}
	if _, ok := m["domain"]; ok {
		t.Errorf("an empty domain must be omitted, not sent as \"\": %s", b)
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
		{"own switch", func(f *featurestest.Fake) { f.Set(features.InstallSilentNotifyDisabled, true) }},
		{"umbrella", func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }},
		{"rules not loaded", func(f *featurestest.Fake) { f.SetReady(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			tc.set(flags)
			j := New(nil, nil, Config{Live: true, Flags: flags})
			metrics.InstallSilentLastSuccess.Set(0)
			j.tick(context.Background())
			if testutil.ToFloat64(metrics.InstallSilentLastSuccess) == 0 {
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
