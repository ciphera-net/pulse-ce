package alerts

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// fakeSender is a controllable sender seam for deterministic delivery tests.
// When fail is true every Send returns an error; otherwise it succeeds.
// calls counts the total Send invocations.
type fakeSender struct {
	fail bool
	// delay simulates a slow Relay. Used by the FireAsync tests to prove the caller is
	// not blocked by the send.
	delay time.Duration
	calls int32
}

func (f *fakeSender) Send(_ context.Context, _ string, _ string, _ map[string]interface{}) error {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	atomic.AddInt32(&f.calls, 1)
	if f.fail {
		return errors.New("simulated relay send failure")
	}
	return nil
}

// count reads the call counter atomically — the FireAsync tests read it from a different
// goroutine than the one Send runs on.
func (f *fakeSender) count() int32 { return atomic.LoadInt32(&f.calls) }

// newTestAlerter builds an Alerter wired to the given fake sender with one recipient.
func newTestAlerter(s Sender) *Alerter {
	return &Alerter{
		sender:     s,
		recipients: []string{"dev@test.com"},
		state:      make(map[string]*alertState),
	}
}

// emailCounter reads the current value of pulse_billing_alert_emails_total{type,outcome}.
// Returns 0 when the series has not been observed yet.
func emailCounter(t *testing.T, alertType, outcome string) float64 {
	t.Helper()
	m := &dto.Metric{}
	c, err := metrics.BillingAlertEmails.GetMetricWithLabelValues(alertType, outcome)
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues(%q, %q): %v", alertType, outcome, err)
	}
	if err := c.(prometheus.Metric).Write(m); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	return m.GetCounter().GetValue()
}

// ---------------------------------------------------------------------------
// 0. FIX 3 warming regression: pulse_billing_alert_emails_total{type,outcome} is
//    pre-warmed to 0 for every static alert type × outcome by the package init, so
//    the increase()>0 PulseBillingAlertDeliveryFailing rule catches a first-ever
//    failure. Read off DefaultGatherer so an unwarmed cell is a genuine absence,
//    not a value silently created by the assertion (GetMetricWithLabelValues would
//    create it). A spot-check across representative types + all outcomes.
// ---------------------------------------------------------------------------

func TestAlertEmailsWarmedAtZero(t *testing.T) {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	present := map[string]float64{} // "type|outcome" -> value
	for _, mf := range mfs {
		if mf.GetName() != "pulse_billing_alert_emails_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var typ, outcome string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "type":
					typ = lp.GetValue()
				case "outcome":
					outcome = lp.GetValue()
				}
			}
			present[typ+"|"+outcome] = m.GetCounter().GetValue()
		}
	}

	// Every static type × every outcome must exist (warmed at 0 or already counted).
	for _, typ := range allAlertTypes {
		for _, oc := range alertEmailOutcomes {
			if _, ok := present[typ+"|"+oc]; !ok {
				t.Errorf("pulse_billing_alert_emails_total{type=%q,outcome=%q} not warmed (series absent)", typ, oc)
			}
		}
	}

	// A specifically untouched type must read exactly 0 (proves warming, not counting).
	if v, ok := present[PartitionDropFailed+"|failed"]; !ok || v != 0 {
		t.Errorf("expected warmed 0 for {type=%q,outcome=failed}; ok=%v v=%v", PartitionDropFailed, ok, v)
	}

	// The dynamic Peppol dedupe key must NOT appear as a metric type label — only the
	// static PeppolDispatchRequired does. Confirms FIX 1 kept the label bounded.
	for key := range present {
		if len(key) > len(PeppolDispatchRequired) && key[:len(PeppolDispatchRequired)+1] == PeppolDispatchRequired+":" {
			t.Errorf("dynamic dedupe key leaked into the metric type label: %q", key)
		}
	}
}

// ---------------------------------------------------------------------------
// 1. Nil safety
// ---------------------------------------------------------------------------

func TestFire_NilAlerter(t *testing.T) {
	var a *Alerter
	// Must not panic.
	a.Fire(Alert{Type: OrgPageviewCapReached, Severity: Error, Title: "test"})
}

func TestResolve_NilAlerter(t *testing.T) {
	var a *Alerter
	// Must not panic.
	a.Resolve(OrgPageviewCapReached, "recovered")
}

// ---------------------------------------------------------------------------
// 2. No recipients — should exit early without panic or state change, and
//    count as skipped (unconfigured no-op path).
// ---------------------------------------------------------------------------

func TestFire_NoRecipients(t *testing.T) {
	a := &Alerter{
		sender:     &fakeSender{},
		recipients: nil,
		state:      make(map[string]*alertState),
	}
	before := emailCounter(t, OrgPageviewCapReached, "skipped")
	a.Fire(Alert{Type: OrgPageviewCapReached, Severity: Error, Title: "test"})

	a.mu.Lock()
	if _, ok := a.state[OrgPageviewCapReached]; ok {
		a.mu.Unlock()
		t.Fatal("expected no state entry when recipients is empty")
	}
	a.mu.Unlock()

	if got := emailCounter(t, OrgPageviewCapReached, "skipped") - before; got != 1 {
		t.Fatalf("expected skipped counter to increment by 1, got %v", got)
	}
}

func TestResolve_NoRecipients(t *testing.T) {
	a := &Alerter{
		sender:     &fakeSender{},
		recipients: nil,
		state:      make(map[string]*alertState),
	}
	a.Resolve(OrgPageviewCapReached, "recovered")
}

// ---------------------------------------------------------------------------
// 3. Cooldown suppression: fired 30 min ago (within 1h), Fire() should NOT
//    update lastFired and should count as suppressed.
// ---------------------------------------------------------------------------

func TestFire_CooldownSuppression(t *testing.T) {
	fs := &fakeSender{}
	a := newTestAlerter(fs)

	thirtyMinAgo := time.Now().Add(-30 * time.Minute)
	a.state[OrgPageviewCapReached] = &alertState{
		lastFired: thirtyMinAgo,
		firstSeen: thirtyMinAgo,
	}

	before := emailCounter(t, OrgPageviewCapReached, "suppressed")
	a.Fire(Alert{Type: OrgPageviewCapReached, Severity: Error, Title: "test"})

	a.mu.Lock()
	st := a.state[OrgPageviewCapReached]
	a.mu.Unlock()

	if st == nil {
		t.Fatal("state should still exist after suppressed fire")
	}
	if !st.lastFired.Equal(thirtyMinAgo) {
		t.Fatalf("lastFired should not have been updated during cooldown; got %v, want %v", st.lastFired, thirtyMinAgo)
	}
	if atomic.LoadInt32(&fs.calls) != 0 {
		t.Fatal("no send should occur during cooldown suppression")
	}
	if got := emailCounter(t, OrgPageviewCapReached, "suppressed") - before; got != 1 {
		t.Fatalf("expected suppressed counter to increment by 1, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// 4. Cooldown expired: fired 2 hours ago, successful Fire() updates lastFired.
// ---------------------------------------------------------------------------

func TestFire_CooldownExpired(t *testing.T) {
	a := newTestAlerter(&fakeSender{})

	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	a.state[OrgPageviewCapReached] = &alertState{
		lastFired: twoHoursAgo,
		firstSeen: twoHoursAgo,
	}

	a.Fire(Alert{Type: OrgPageviewCapReached, Severity: Error, Title: "test"})

	a.mu.Lock()
	defer a.mu.Unlock()

	st := a.state[OrgPageviewCapReached]
	if st == nil {
		t.Fatal("state should still exist after expired-cooldown fire")
	}
	if st.lastFired.Equal(twoHoursAgo) {
		t.Fatal("lastFired should have been updated after cooldown expired")
	}
	if time.Since(st.lastFired) > 5*time.Second {
		t.Fatalf("lastFired should be approximately now; got %v", st.lastFired)
	}
}

// ---------------------------------------------------------------------------
// 5. First fire (successful send) creates state entry and counts as sent.
// ---------------------------------------------------------------------------

func TestFire_CreatesState(t *testing.T) {
	a := newTestAlerter(&fakeSender{})

	before := emailCounter(t, BunnySyncFailed, "sent")
	a.Fire(Alert{Type: BunnySyncFailed, Severity: Warning, Title: "sync down"})

	a.mu.Lock()
	defer a.mu.Unlock()

	st, ok := a.state[BunnySyncFailed]
	if !ok {
		t.Fatal("expected state entry to be created on first successful fire")
	}
	if time.Since(st.lastFired) > 5*time.Second {
		t.Fatalf("lastFired should be approximately now; got %v", st.lastFired)
	}
	if time.Since(st.firstSeen) > 5*time.Second {
		t.Fatalf("firstSeen should be approximately now; got %v", st.firstSeen)
	}
	if got := emailCounter(t, BunnySyncFailed, "sent") - before; got != 1 {
		t.Fatalf("expected sent counter to increment by 1, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// 5a2. DedupeKey: the cooldown/state map keys on DedupeKey while the metric label
//      stays the static Type. Two alerts sharing a Type but carrying different
//      DedupeKeys cool down INDEPENDENTLY (each fires + sends), and both samples
//      land on the SAME `type` metric cell — so a dynamic dedupe bucket never
//      inflates metric cardinality.
// ---------------------------------------------------------------------------

func TestFire_DedupeKeyIndependentCooldownStaticMetricLabel(t *testing.T) {
	fs := &fakeSender{}
	a := newTestAlerter(fs)

	// Two Peppol-style alerts: same static Type, distinct per-invoice DedupeKeys.
	const staticType = PeppolDispatchRequired
	before := emailCounter(t, staticType, "sent")

	a.Fire(Alert{Type: staticType, DedupeKey: staticType + ":INV-1", Severity: Warning, Title: "peppol 1"})
	a.Fire(Alert{Type: staticType, DedupeKey: staticType + ":INV-2", Severity: Warning, Title: "peppol 2"})

	// Both fired (distinct cooldown buckets) → two sends, two "sent" samples on the
	// single static `type` cell.
	if got := atomic.LoadInt32(&fs.calls); got != 2 {
		t.Fatalf("distinct DedupeKeys must each send; got %d sends, want 2", got)
	}
	if got := emailCounter(t, staticType, "sent") - before; got != 2 {
		t.Fatalf("both sends must land on the static type=%q metric cell; got +%v want +2", staticType, got)
	}

	// State is keyed by DedupeKey, not Type: two independent entries, and NO bare-Type
	// entry (the dynamic key must not leak into a Type bucket).
	a.mu.Lock()
	_, k1 := a.state[staticType+":INV-1"]
	_, k2 := a.state[staticType+":INV-2"]
	_, bare := a.state[staticType]
	a.mu.Unlock()
	if !k1 || !k2 {
		t.Fatalf("each DedupeKey must own a state entry; INV-1=%v INV-2=%v", k1, k2)
	}
	if bare {
		t.Fatal("no state entry should exist under the bare Type when a DedupeKey is set")
	}

	// A repeat of INV-1 within the cooldown window IS suppressed (same bucket), while
	// INV-2's bucket is untouched — proving the buckets are independent.
	suppBefore := emailCounter(t, staticType, "suppressed")
	a.Fire(Alert{Type: staticType, DedupeKey: staticType + ":INV-1", Severity: Warning, Title: "peppol 1 again"})
	if got := emailCounter(t, staticType, "suppressed") - suppBefore; got != 1 {
		t.Fatalf("a repeat within cooldown for the same DedupeKey must suppress on the static type cell; got +%v want +1", got)
	}
	if got := atomic.LoadInt32(&fs.calls); got != 2 {
		t.Fatalf("suppressed repeat must not send; total sends still want 2, got %d", got)
	}
}

// ---------------------------------------------------------------------------
// 5b. Failed send does NOT burn cooldown: first Fire fails (state rolled back),
//     a second Fire attempts delivery again. Successful send then commits.
// ---------------------------------------------------------------------------

func TestFire_FailedSendDoesNotBurnCooldown(t *testing.T) {
	failing := &fakeSender{fail: true}
	a := newTestAlerter(failing)

	before := emailCounter(t, Chargeback, "failed")
	a.Fire(Alert{Type: Chargeback, Severity: Error, Title: "payment failed"})

	// All sends failed → state must be rolled back to absent.
	a.mu.Lock()
	if _, ok := a.state[Chargeback]; ok {
		a.mu.Unlock()
		t.Fatal("failed send must not leave a state entry (cooldown must not be burned)")
	}
	a.mu.Unlock()

	if atomic.LoadInt32(&failing.calls) != 1 {
		t.Fatalf("expected exactly 1 send attempt, got %d", failing.calls)
	}
	if got := emailCounter(t, Chargeback, "failed") - before; got != 1 {
		t.Fatalf("expected failed counter to increment by 1, got %v", got)
	}

	// Second Fire must retry delivery immediately (no cooldown suppression),
	// and on success create the state entry.
	a.sender = &fakeSender{}
	sentBefore := emailCounter(t, Chargeback, "sent")
	a.Fire(Alert{Type: Chargeback, Severity: Error, Title: "payment failed"})

	a.mu.Lock()
	_, ok := a.state[Chargeback]
	a.mu.Unlock()
	if !ok {
		t.Fatal("second Fire after a failed send should attempt delivery and commit on success")
	}
	if got := emailCounter(t, Chargeback, "sent") - sentBefore; got != 1 {
		t.Fatalf("expected sent counter to increment by 1 on retry, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// 5c. Failed send on a recurring alert rolls back lastFired to its prior value
//     (cooldown window preserved, not extended by the failed attempt).
// ---------------------------------------------------------------------------

func TestFire_FailedSendRollsBackRecurring(t *testing.T) {
	failing := &fakeSender{fail: true}
	a := newTestAlerter(failing)

	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	a.state[BillingWebhookFailed] = &alertState{
		lastFired: twoHoursAgo,
		firstSeen: twoHoursAgo,
	}

	a.Fire(Alert{Type: BillingWebhookFailed, Severity: Error, Title: "webhook failed"})

	a.mu.Lock()
	st := a.state[BillingWebhookFailed]
	a.mu.Unlock()
	if st == nil {
		t.Fatal("recurring alert state should survive a failed send")
	}
	if !st.lastFired.Equal(twoHoursAgo) {
		t.Fatalf("lastFired should be rolled back to prior value after all-fail; got %v want %v", st.lastFired, twoHoursAgo)
	}
}

// ---------------------------------------------------------------------------
// 5d. Unconfigured Alerter (nil sender) counts as skipped.
// ---------------------------------------------------------------------------

func TestFire_UnconfiguredSenderSkipped(t *testing.T) {
	a := &Alerter{
		sender:     nil,
		recipients: []string{"dev@test.com"},
		state:      make(map[string]*alertState),
	}
	before := emailCounter(t, GSCSyncFailed, "skipped")
	a.Fire(Alert{Type: GSCSyncFailed, Severity: Warning, Title: "gsc down"})

	if got := emailCounter(t, GSCSyncFailed, "skipped") - before; got != 1 {
		t.Fatalf("expected skipped counter to increment by 1 when sender is nil, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// 6. Resolve deletes state and counts a sent recovery email.
// ---------------------------------------------------------------------------

func TestResolve_DeletesState(t *testing.T) {
	a := newTestAlerter(&fakeSender{})

	now := time.Now()
	a.state[BunnyDecryptFailed] = &alertState{
		lastFired: now,
		firstSeen: now,
	}

	before := emailCounter(t, BunnyDecryptFailed, "sent")
	a.Resolve(BunnyDecryptFailed, "recovered")

	a.mu.Lock()
	defer a.mu.Unlock()

	if _, ok := a.state[BunnyDecryptFailed]; ok {
		t.Fatal("expected state to be deleted after Resolve")
	}
	if got := emailCounter(t, BunnyDecryptFailed, "sent") - before; got != 1 {
		t.Fatalf("expected Resolve sent counter to increment by 1, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// 7. Resolve no-op on unknown type — should not create state
// ---------------------------------------------------------------------------

func TestResolve_NoOpUnknownType(t *testing.T) {
	a := newTestAlerter(&fakeSender{})

	a.Resolve("nonexistent_alert", "nothing to resolve")

	a.mu.Lock()
	defer a.mu.Unlock()

	if _, ok := a.state["nonexistent_alert"]; ok {
		t.Fatal("Resolve should not create state for an unknown alert type")
	}
	if len(a.state) != 0 {
		t.Fatal("state map should remain empty")
	}
}

// ---------------------------------------------------------------------------
// 8. Severity.String()
// ---------------------------------------------------------------------------

func TestSeverity_String(t *testing.T) {
	tests := []struct {
		sev  Severity
		want string
	}{
		{Info, "INFO"},
		{Warning, "WARNING"},
		{Error, "ERROR"},
		{Critical, "CRITICAL"},
	}
	for _, tc := range tests {
		if got := tc.sev.String(); got != tc.want {
			t.Errorf("Severity(%d).String() = %q; want %q", tc.sev, got, tc.want)
		}
	}
}

func TestSeverity_String_Unknown(t *testing.T) {
	if got := Severity(99).String(); got != "UNKNOWN" {
		t.Errorf("Severity(99).String() = %q; want %q", got, "UNKNOWN")
	}
}

// ---------------------------------------------------------------------------
// 9. Severity.Color()
// ---------------------------------------------------------------------------

func TestSeverity_Color(t *testing.T) {
	tests := []struct {
		sev  Severity
		want string
	}{
		{Info, "#3B82F6"},
		{Warning, "#EAB308"},
		{Error, "#FD5E0F"},
		{Critical, "#EF4444"},
	}
	for _, tc := range tests {
		if got := tc.sev.Color(); got != tc.want {
			t.Errorf("Severity(%d).Color() = %q; want %q", tc.sev, got, tc.want)
		}
	}
}

func TestSeverity_Color_Unknown(t *testing.T) {
	if got := Severity(99).Color(); got != "#737373" {
		t.Errorf("Severity(99).Color() = %q; want %q", got, "#737373")
	}
}

// ---------------------------------------------------------------------------
// 10. Concurrent safety — fire and resolve from many goroutines
// ---------------------------------------------------------------------------

func TestFire_ConcurrentSafety(t *testing.T) {
	a := newTestAlerter(&fakeSender{})

	types := []string{
		OrgPageviewCapReached,
		BunnyDecryptFailed,
		BunnySyncFailed,
		GSCSyncFailed,
		UptimeMonitorDown,
		DBConnectionFailed,
		PartitionCreationFailed,
	}

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			typ := types[idx%len(types)]
			a.Fire(Alert{Type: typ, Severity: Error, Title: "concurrent test"})
		}(i)
	}
	wg.Wait()
	// Reaching here without a data-race panic means the test passes.
}

func TestResolve_ConcurrentSafety(t *testing.T) {
	a := newTestAlerter(&fakeSender{})

	now := time.Now()
	types := []string{
		OrgPageviewCapReached,
		BunnySyncFailed,
		GSCSyncFailed,
		UptimeMonitorDown,
	}
	for _, typ := range types {
		a.state[typ] = &alertState{lastFired: now, firstSeen: now}
	}

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			typ := types[idx%len(types)]
			a.Resolve(typ, "concurrent resolve")
		}(i)
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// Environment in the alert title.
//
// Regression guard for a class that has now bitten twice: a STAGING billing
// failure read as a production one. The environment was always being sent and
// always rendered — but only in the mail FOOTER, below the call to action,
// where it was missed. These assert it is in the TITLE, which becomes the mail
// subject, the HTML <h1> and the first line of the plain-text part.
// ---------------------------------------------------------------------------

// capturingSender records the data map of the last Send, which the plain
// fakeSender deliberately discards.
type capturingSender struct {
	mu   sync.Mutex
	last map[string]interface{}
	n    int
}

func (c *capturingSender) Send(_ context.Context, _ string, _ string, data map[string]interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	c.last = data
	return nil
}

func (c *capturingSender) title(t *testing.T) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		t.Fatal("no alert was sent")
	}
	s, _ := c.last["title"].(string)
	return s
}

func TestFire_TitleCarriesEnvironment(t *testing.T) {
	s := &capturingSender{}
	a := newTestAlerter(s)
	a.env = "staging"

	a.Fire(Alert{Type: "t_env_1", Severity: Error, Title: "Mollie fee invoice filing stuck"})

	got := s.title(t)
	if got != "[staging] Mollie fee invoice filing stuck" {
		t.Fatalf("title = %q, want the environment prefixed", got)
	}
}

// Production is prefixed too, on purpose: if only non-production were tagged,
// the signal would be an ABSENCE, and an absence is what gets misread at 00:34.
func TestFire_ProductionIsAlsoPrefixed(t *testing.T) {
	s := &capturingSender{}
	a := newTestAlerter(s)
	a.env = "production"

	a.Fire(Alert{Type: "t_env_2", Severity: Error, Title: "Something broke"})

	if got := s.title(t); got != "[production] Something broke" {
		t.Fatalf("title = %q, want production prefixed too", got)
	}
}

// The recurrence path mutates Title (" (still failing)"). The environment must
// survive that — the alert that was misread was a recurrence.
func TestFire_EnvironmentSurvivesStillFailingSuffix(t *testing.T) {
	s := &capturingSender{}
	a := newTestAlerter(s)
	a.env = "staging"

	// Pre-seed an expired cooldown so the next Fire takes the recurrence path
	// (the same technique as TestFire_CooldownExpired).
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	a.state["t_env_3"] = &alertState{lastFired: twoHoursAgo, firstSeen: twoHoursAgo}

	a.Fire(Alert{Type: "t_env_3", Severity: Error, Title: "Stuck"})

	got := s.title(t)
	if !strings.HasPrefix(got, "[staging] ") {
		t.Fatalf("recurrence title = %q, want it still environment-prefixed", got)
	}
	if !strings.Contains(got, "still failing") {
		t.Fatalf("recurrence title = %q, want the still-failing marker retained", got)
	}
}

func TestResolve_TitleCarriesEnvironment(t *testing.T) {
	s := &capturingSender{}
	a := newTestAlerter(s)
	a.env = "staging"

	a.Fire(Alert{Type: "t_env_4", Severity: Error, Title: "Stuck"})
	a.Resolve("t_env_4", "recovered")

	if got := s.title(t); !strings.HasPrefix(got, "[staging] ") {
		t.Fatalf("resolved title = %q, want the environment prefixed", got)
	}
}

// An unset env must not produce a stray "[] " prefix.
func TestFire_EmptyEnvironmentAddsNoPrefix(t *testing.T) {
	s := &capturingSender{}
	a := newTestAlerter(s)
	a.env = ""

	a.Fire(Alert{Type: "t_env_5", Severity: Error, Title: "Stuck"})

	if got := s.title(t); got != "Stuck" {
		t.Fatalf("title = %q, want no prefix when env is unset", got)
	}
}

// ---------------------------------------------------------------------------
// 11. FireAsync — must not block the caller (the webhook-path guarantee)
// ---------------------------------------------------------------------------

// TestFireAsync_DoesNotBlockCaller is the regression test for the reason FireAsync exists.
//
// Fire() sends to each recipient synchronously with context.Background(), so on an HTTP
// path a slow Relay becomes a slow response — and a Mollie webhook that times out is one
// Mollie RETRIES, adding load exactly when the mail path is already struggling.
//
// The sender here blocks for far longer than any reasonable handler budget. If FireAsync
// ever reverts to a synchronous send, this test takes that long and fails on the elapsed
// assertion rather than hanging forever.
//
// MUTATION-VERIFIED: changing FireAsync's body to a direct `a.Fire(alert)` makes this fail
// with an elapsed time of ~2s against the 250ms bound.
func TestFireAsync_DoesNotBlockCaller(t *testing.T) {
	const senderDelay = 2 * time.Second

	blocking := &fakeSender{delay: senderDelay}
	a := newTestAlerter(blocking)

	start := time.Now()
	a.FireAsync(Alert{Type: Chargeback, Severity: Critical, Title: "async test"})
	elapsed := time.Since(start)

	if elapsed > 250*time.Millisecond {
		t.Fatalf("FireAsync blocked the caller for %v; it must return immediately", elapsed)
	}

	// The send must still actually happen — non-blocking is not the same as dropped.
	deadline := time.Now().Add(senderDelay + 3*time.Second)
	for time.Now().Before(deadline) {
		if blocking.count() > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("FireAsync returned but the alert was never sent")
}

// TestFireAsync_NilReceiverIsSafe mirrors Fire's nil-safety contract: callers hold a
// *Alerter that may be nil when alerting is unconfigured, and must not have to check.
func TestFireAsync_NilReceiverIsSafe(t *testing.T) {
	var a *Alerter
	a.FireAsync(Alert{Type: Chargeback, Severity: Critical, Title: "nil test"})
}
