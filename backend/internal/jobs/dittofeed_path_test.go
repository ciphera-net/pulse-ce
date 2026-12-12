//go:build !community

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// 🔴 The routing decision: a moved type goes through Dittofeed only with its wave released and the bypass off; until
// the rules load the bypass counts as engaged (today's path); a type with no wave never moves.
func TestDittofeedRoutingDecides(t *testing.T) {
	released := func(flags ...string) *featurestest.Fake {
		f := featurestest.New()
		for _, fl := range flags {
			f.Set(fl, true)
		}
		return f
	}
	for _, tc := range []struct {
		name  string
		flags func() *featurestest.Fake
		typ   notifications.NotificationType
		want  bool
	}{
		{"wave 2 released", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SiteImportCompleted, true},
		{"wave 3 type, only wave 2 released", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.BillingPlanRenewed, false},
		{"wave 4 type, waves 2 and 3 released", func() *featurestest.Fake { return released(features.DittofeedRouteWave2, features.DittofeedRouteWave3) }, notifications.UptimeMonitorDown, false},
		{"nothing released", featurestest.New, notifications.SiteImportCompleted, false},
		{"released, bypass engaged", func() *featurestest.Fake {
			f := released(features.DittofeedRouteWave2)
			f.Set(features.DittofeedBypass, true)
			return f
		}, notifications.SiteImportCompleted, false},
		{"released, rules not loaded", func() *featurestest.Fake {
			f := released(features.DittofeedRouteWave2)
			f.SetReady(false)
			return f
		}, notifications.SiteImportCompleted, false},
		{"the weekly summary rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SummaryWeekly, true},
		{"the monthly summary rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SummaryMonthly, true},
		{"the monthly summary, nothing released", featurestest.New, notifications.SummaryMonthly, false},
		{"the monthly summary, released, bypass engaged", func() *featurestest.Fake {
			f := released(features.DittofeedRouteWave2)
			f.Set(features.DittofeedBypass, true)
			return f
		}, notifications.SummaryMonthly, false},
		{"the yearly summary rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SummaryYearly, true},
		{"the yearly summary, nothing released", featurestest.New, notifications.SummaryYearly, false},
		{"the yearly summary, released, bypass engaged", func() *featurestest.Fake {
			f := released(features.DittofeedRouteWave2)
			f.Set(features.DittofeedBypass, true)
			return f
		}, notifications.SummaryYearly, false},
		{"the daily summary rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SummaryDaily, true},
		{"the daily summary, nothing released", featurestest.New, notifications.SummaryDaily, false},
		{"a best day rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SiteBestDay, true},
		{"a milestone rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SiteVisitMilestone, true},
		{"a first performance report rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SitePerformanceFirstReport, true},
		{"a performance report rides wave 2", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.SitePerformanceReport, true},
		{"a performance report, nothing released", featurestest.New, notifications.SitePerformanceReport, false},
		{"a performance report, released, bypass engaged", func() *featurestest.Fake {
			f := released(features.DittofeedRouteWave2)
			f.Set(features.DittofeedBypass, true)
			return f
		}, notifications.SitePerformanceReport, false},
		{"a lifecycle type never moves", func() *featurestest.Fake {
			return released(features.DittofeedRouteWave2, features.DittofeedRouteWave3, features.DittofeedRouteWave4)
		}, notifications.LifecycleWelcomeNote, false},
		{"the plan ended rides wave 3 (09-11-2026)", func() *featurestest.Fake { return released(features.DittofeedRouteWave3) }, notifications.BillingPlanEnded, true},
		{"the payment method email rides wave 3", func() *featurestest.Fake { return released(features.DittofeedRouteWave3) }, notifications.BillingPaymentMethodUpdated, true},
		{"the payment method email, only wave 2 released", func() *featurestest.Fake { return released(features.DittofeedRouteWave2) }, notifications.BillingPaymentMethodUpdated, false},
		{"the payment method email, nothing released", featurestest.New, notifications.BillingPaymentMethodUpdated, false},
		{"the payment method email, wave 3 released, bypass engaged", func() *featurestest.Fake {
			f := released(features.DittofeedRouteWave3)
			f.Set(features.DittofeedBypass, true)
			return f
		}, notifications.BillingPaymentMethodUpdated, false},
		// * The routed sends have their own release: waves 2–4 released (production when they shipped) moves none.
		{"a routed send, waves 2-4 released", func() *featurestest.Fake {
			return released(features.DittofeedRouteWave2, features.DittofeedRouteWave3, features.DittofeedRouteWave4)
		}, database.SendInvoiceEmail, false},
		{"the invoice email, wave 5 released", func() *featurestest.Fake { return released(features.DittofeedRouteWave5) }, database.SendInvoiceEmail, true},
		{"the credit-note email, wave 5 released", func() *featurestest.Fake { return released(features.DittofeedRouteWave5) }, database.SendCreditNoteEmail, true},
		{"the dunning email, wave 5 released", func() *featurestest.Fake { return released(features.DittofeedRouteWave5) }, database.SendPaymentFailedEmail, true},
		{"the dunning email, wave 5 released, bypass engaged", func() *featurestest.Fake {
			f := released(features.DittofeedRouteWave5)
			f.Set(features.DittofeedBypass, true)
			return f
		}, database.SendPaymentFailedEmail, false},
	} {
		r := DittofeedRouting{Flags: tc.flags()}
		if got := r.RouteViaDittofeed(tc.typ); got != tc.want {
			t.Errorf("%s: RouteViaDittofeed(%s) = %v, want %v", tc.name, tc.typ, got, tc.want)
		}
	}
	r := DittofeedRouting{Flags: featurestest.New()}
	if !r.HasWave(notifications.SiteReportReady) || !r.HasWave(notifications.SummaryWeekly) || !r.HasWave(notifications.SummaryMonthly) || r.HasWave(notifications.LifecycleNoSite) {
		t.Error("HasWave: a moved type has a wave (the weekly summary too, since 08-11-2026, and the monthly); a lifecycle type has none")
	}
	if !r.HasWave(notifications.BillingPaymentMethodUpdated) {
		t.Error("HasWave: the payment method email moves, so the chokepoint counts it")
	}
	if !r.HasWave(notifications.TeamMemberJoinedViaLink) {
		t.Error("HasWave: the member joined email moves (every Pulse email goes through Dittofeed)")
	}
}

// Every wave a type is in has its release flag, and every type with a delivery-time switch is a moved type.
func TestEveryMovedTypeHasAReleaseFlag(t *testing.T) {
	for typ, wave := range messageWaves {
		if waveFlags[wave] == "" {
			t.Errorf("%s is in wave %d, which has no release flag", typ, wave)
		}
	}
	for typ := range messageSwitches {
		if _, ok := messageWaves[typ]; !ok {
			t.Errorf("%s has a delivery-time switch but no wave", typ)
		}
	}
}

func routedFixture(typ notifications.NotificationType) *deliverStore {
	return &deliverStore{routed: map[string]*database.DittofeedMessage{
		"key-1": {MessageID: "key-1", TypeKey: string(typ), OrgID: "org-1", Request: []byte(`{}`)},
	}}
}

func routed(id string) LifecycleMessage {
	return LifecycleMessage{Type: MessageTypeRouted, OrganizationID: "org-1", MessageID: id}
}

// A routed message comes back through the message path and is produced once, as its producer built it.
func TestDeliverRoutedMessage(t *testing.T) {
	s := routedFixture(notifications.SiteImportCompleted)
	d := deliver(t, s, featurestest.New(), deliverRules(), routed("key-1"))
	if !d.Produced || len(s.routedOut) != 1 || s.routedOut[0] != "key-1" {
		t.Fatalf("delivery %+v, produced %v: want key-1 produced once", d, s.routedOut)
	}
	if m := s.routed["key-1"]; m.DeliveredAt == nil || m.Outcome != database.DittofeedMessageProduced {
		t.Errorf("message %+v: want it claimed as produced", m)
	}
	// * A retried webhook: already delivered, produced nothing more.
	if d := deliver(t, s, featurestest.New(), deliverRules(), routed("key-1")); d.Produced || d.Skipped != SkipAlreadyDelivered || len(s.routedOut) != 1 {
		t.Errorf("second delivery %+v, produced %v: want skipped already_delivered", d, s.routedOut)
	}
	// * The safety net claimed it between the read and the claim: nothing produced here.
	lost := routedFixture(notifications.SiteImportCompleted)
	lost.claimLost = true
	if d := deliver(t, lost, featurestest.New(), deliverRules(), routed("key-1")); d.Produced || d.Skipped != SkipAlreadyDelivered || len(lost.routedOut) != 0 {
		t.Errorf("claim lost: %+v, produced %v", d, lost.routedOut)
	}
}

func TestDeliverRoutedMessageRefusesWhatIsNotItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    LifecycleMessage
	}{
		{"no message id", routed("")},
		{"no such message", routed("key-x")},
		{"another workspace's message", LifecycleMessage{Type: MessageTypeRouted, OrganizationID: "org-2", MessageID: "key-1"}},
		{"a lifecycle type with a message id", LifecycleMessage{Type: notifications.LifecycleDormant, OrganizationID: "org-1", MessageID: "key-1"}},
	} {
		s := routedFixture(notifications.SiteImportCompleted)
		if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(), tc.m, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
			t.Errorf("%s: err = %v, want ErrLifecycleBadRequest", tc.name, err)
		}
		if len(s.routedOut) != 0 || s.routed["key-1"].DeliveredAt != nil {
			t.Errorf("%s: a refused message was claimed or produced", tc.name)
		}
	}
}

// 🔴 Delivery asks the kill switches the producer asked: a type's own switch (with the umbrella) stops it and records
// it as skipped; a type its producer sends with no switch is delivered with none, as before it moved.
func TestDeliverRoutedMessageAsksTheProducersSwitches(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typ      notifications.NotificationType
		engaged  string
		produced bool
	}{
		{"its own switch", notifications.SiteImportCompleted, features.DataImportNotifyDisabled, false},
		{"the umbrella, for a type with a switch", notifications.SiteEventsRejected, features.CustomerEmailDisabled, false},
		{"another type's switch", notifications.SiteImportCompleted, features.PageDecayWatchDisabled, true},
		{"the umbrella, for a type sent with no switch (PageSpeed)", notifications.SitePagespeedDrop, features.CustomerEmailDisabled, true},
		{"the umbrella, for a billing email", notifications.BillingInvoiceSent, features.CustomerEmailDisabled, true},
		{"the umbrella, for the payment method email (a billing email, sent with no switch)", notifications.BillingPaymentMethodUpdated, features.CustomerEmailDisabled, true},
		{"the weekly summary's own switch", notifications.SummaryWeekly, features.WeeklySummaryDisabled, false},
		{"the umbrella, for the weekly summary", notifications.SummaryWeekly, features.CustomerEmailDisabled, false},
		{"the monthly summary's own switch", notifications.SummaryMonthly, features.MonthlySummaryDisabled, false},
		{"the umbrella, for the monthly summary", notifications.SummaryMonthly, features.CustomerEmailDisabled, false},
		{"the weekly summary's switch does not stop the monthly summary", notifications.SummaryMonthly, features.WeeklySummaryDisabled, true},
		{"the yearly summary's own switch", notifications.SummaryYearly, features.YearlySummaryDisabled, false},
		{"the umbrella, for the yearly summary", notifications.SummaryYearly, features.CustomerEmailDisabled, false},
		{"the monthly summary's switch does not stop the yearly summary", notifications.SummaryYearly, features.MonthlySummaryDisabled, true},
		{"the daily summary's own switch", notifications.SummaryDaily, features.DailySummaryDisabled, false},
		{"the umbrella, for the daily summary", notifications.SummaryDaily, features.CustomerEmailDisabled, false},
		{"the weekly summary's switch does not stop the daily summary", notifications.SummaryDaily, features.WeeklySummaryDisabled, true},
		{"the moments' own switch, for a best day", notifications.SiteBestDay, features.SiteMomentsDisabled, false},
		{"the moments' own switch, for a milestone", notifications.SiteVisitMilestone, features.SiteMomentsDisabled, false},
		{"the umbrella, for a milestone", notifications.SiteVisitMilestone, features.CustomerEmailDisabled, false},
		{"the daily summary's switch does not stop a best day", notifications.SiteBestDay, features.DailySummaryDisabled, true},
		{"the reports' own switch, for a first report", notifications.SitePerformanceFirstReport, features.PerformanceReportsDisabled, false},
		{"the reports' own switch, for a report", notifications.SitePerformanceReport, features.PerformanceReportsDisabled, false},
		{"the umbrella, for a report", notifications.SitePerformanceReport, features.CustomerEmailDisabled, false},
		{"the moments' switch does not stop a report", notifications.SitePerformanceReport, features.SiteMomentsDisabled, true},
		{"the data-deletion notice's own switch", notifications.AccountDataDeletionNotice, features.DataDeletionNoticeDisabled, false},
		{"the umbrella, for the data-deletion notice", notifications.AccountDataDeletionNotice, features.CustomerEmailDisabled, false},
		{"the inactivity rule's switch does not stop the data-deletion notice", notifications.AccountDataDeletionNotice, features.InactiveDeletionDisabled, true},
	} {
		flags := featurestest.New()
		flags.Set(tc.engaged, true)
		s := routedFixture(tc.typ)
		d := deliver(t, s, flags, deliverRules(), routed("key-1"))
		if d.Produced != tc.produced || (len(s.routedOut) == 1) != tc.produced {
			t.Errorf("%s: delivery %+v produced %v, want produced = %v", tc.name, d, s.routedOut, tc.produced)
		}
		if !tc.produced {
			if d.Skipped != SkipKillSwitch || s.routed["key-1"].Outcome != database.DittofeedMessageSkipped {
				t.Errorf("%s: delivery %+v, outcome %q: want skipped kill_switch, recorded as skipped", tc.name, d, s.routed["key-1"].Outcome)
			}
		}
	}
}

func TestDeliverRoutedMessageSurfacesAFailedProduce(t *testing.T) {
	s := routedFixture(notifications.SiteImportCompleted)
	s.produceErr = errors.New("iris refused it for good")
	if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(), routed("key-1"), deliverNow); err == nil {
		t.Error("a failed produce was answered as delivered")
	}
}

// The probe: measured from the instant in its message id, never produced; a bad probe is a malformed message.
func TestDeliverProbe(t *testing.T) {
	sent := deliverNow.Add(-3 * time.Second)
	before := e2eSamples(t)
	s := &deliverStore{}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: MessageTypeProbe, OrganizationID: ProbeUserID, MessageID: probeMessageID(sent)})
	if d.Produced || d.Skipped != SkipProbe {
		t.Fatalf("probe delivery %+v, want skipped probe", d)
	}
	if got := e2eSamples(t) - before; got != 1 {
		t.Errorf("the probe made %d latency observations, want 1", got)
	}
	afterGood := e2eSamples(t)
	for _, tc := range []struct {
		name string
		m    LifecycleMessage
	}{
		{"from a workspace", LifecycleMessage{Type: MessageTypeProbe, OrganizationID: "org-1", MessageID: probeMessageID(sent)}},
		{"not a probe id", LifecycleMessage{Type: MessageTypeProbe, OrganizationID: ProbeUserID, MessageID: "latency_probe:abc"}},
		{"another prefix", LifecycleMessage{Type: MessageTypeProbe, OrganizationID: ProbeUserID, MessageID: "billing:1"}},
		{"two days old", LifecycleMessage{Type: MessageTypeProbe, OrganizationID: ProbeUserID, MessageID: probeMessageID(deliverNow.Add(-48 * time.Hour))}},
		{"from the future", LifecycleMessage{Type: MessageTypeProbe, OrganizationID: ProbeUserID, MessageID: probeMessageID(deliverNow.Add(5 * time.Minute))}},
	} {
		if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(), tc.m, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
			t.Errorf("%s: err = %v, want ErrLifecycleBadRequest", tc.name, err)
		}
	}
	// * A clock a few seconds ahead of the sender's is not an error: the age counts as zero.
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: MessageTypeProbe, OrganizationID: ProbeUserID, MessageID: probeMessageID(deliverNow.Add(10 * time.Second))}); d.Skipped != SkipProbe {
		t.Errorf("a probe 10 s ahead: %+v", d)
	}
	if len(s.produced)+len(s.routedOut) != 0 {
		t.Error("a probe produced something")
	}
	if got := e2eSamples(t) - afterGood; got != 1 {
		t.Errorf("bad probes were measured: %d observations after the good one, want 1 (the clock-ahead probe)", got)
	}
}

// e2eSamples reads the latency histogram's sample count.
func e2eSamples(t *testing.T) uint64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.MessagesE2E.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func TestProbeMessageIDRoundTrip(t *testing.T) {
	at := time.Date(2026, 11, 6, 13, 0, 0, 123456789, time.UTC)
	got, ok := parseProbeMessageID(probeMessageID(at))
	if !ok || !got.Equal(at) {
		t.Errorf("round trip: %v %v, want %v", got, ok, at)
	}
}
