package features

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/prometheus/client_golang/prometheus"
)

// The kill switches and how each fails, written out longhand on purpose. It is NOT derived from
// the table in killswitch.go: a test that ranged over that table would assert only that it equals
// itself and pass with a name misspelled or a mode flipped. A serving surface fails open; whatever
// sends fails closed.
var wantKillSwitches = map[string]bool{
	"mcp-disabled":                       FailOpen,
	"barry-disabled":                     FailClosed,
	"data-import-disabled":               FailOpen,
	"dashboard-warmer-disabled":          FailOpen,
	"report-schedules-disabled":          FailClosed,
	"customer-email-disabled":            FailClosed,
	"install-silent-notify-disabled":     FailClosed,
	"page-decay-watch-disabled":          FailClosed,
	"analyst-watch-disabled":             FailClosed,
	"rejected-events-notify-disabled":    FailClosed,
	"lifecycle-nudge-disabled":           FailClosed,
	"lifecycle-first-data-disabled":      FailClosed,
	"lifecycle-install-stalled-disabled": FailClosed,
	"lifecycle-dormant-disabled":         FailClosed,
	"data-import-notify-disabled":        FailClosed,
	"weekly-summary-disabled":            FailClosed,
	"monthly-summary-disabled":           FailClosed,
	"yearly-summary-disabled":            FailClosed,
	"daily-summary-disabled":             FailClosed,
	"site-moments-disabled":              FailClosed,
	"performance-reports-disabled":       FailClosed,
	"plan-emails-disabled":               FailClosed,
	"integration-emails-disabled":        FailClosed,
	"lifecycle-welcome-disabled":         FailClosed,
	"monitor-still-down-disabled":        FailClosed,
	"uptime-alerts-disabled":             FailClosed,
	"goal-first-conversion-disabled":     FailClosed,
	"inactive-deletion-disabled":         FailClosed,
	"data-deletion-notice-disabled":      FailClosed,
	"lifecycle-feed-disabled":            FailClosed,
	"dittofeed-bypass":                   FailClosed,
	"spool-replay-disabled":              FailClosed,
	"site-scan-disabled":                 FailClosed,
	"site-lookup-disabled":               FailClosed,
	"site-key-disabled":                  FailOpen,
	"site-picture-disabled":              FailClosed,
	"install-reminder-looks-disabled":    FailClosed,
	"wordpress-connect-disabled":         FailOpen,
}

func TestKillSwitchTableIsTheAgreedSet(t *testing.T) {
	got := map[string]bool{}
	for _, k := range KillSwitches() {
		if _, dup := got[k.Flag]; dup {
			t.Errorf("%s is listed twice", k.Flag)
		}
		got[k.Flag] = k.FailClosed
	}
	if !reflect.DeepEqual(got, wantKillSwitches) {
		t.Errorf("kill switches = %v, want %v", got, wantKillSwitches)
	}
	for flag := range wantKillSwitches {
		if !IsKillSwitch(flag) {
			t.Errorf("IsKillSwitch(%q) is false", flag)
		}
	}
	// * A beta is not a kill switch: it never reads "engaged", and it is listed to browsers.
	for _, flag := range []string{GA4Import, "monthly-summary", YearlySummary, DailySummary, SiteMoments, MonitoringOnByDefault, "everyone", ""} {
		if IsKillSwitch(flag) {
			t.Errorf("IsKillSwitch(%q) is true", flag)
		}
	}
	// * The constants carry the names the Unleash flags are created under.
	for name, flag := range map[string]string{
		"MCPDisabled": MCPDisabled, "DataImportDisabled": DataImportDisabled, "DashboardWarmerDisabled": DashboardWarmerDisabled,
		"ReportSchedulesDisabled": ReportSchedulesDisabled, "CustomerEmailDisabled": CustomerEmailDisabled,
		"InstallSilentNotifyDisabled": InstallSilentNotifyDisabled, "PageDecayWatchDisabled": PageDecayWatchDisabled,
		"AnalystWatchDisabled":         AnalystWatchDisabled,
		"RejectedEventsNotifyDisabled": RejectedEventsNotifyDisabled, "LifecycleNudgeDisabled": LifecycleNudgeDisabled,
		"LifecycleFirstDataDisabled": LifecycleFirstDataDisabled, "LifecycleInstallStalledDisabled": LifecycleInstallStalledDisabled,
		"LifecycleDormantDisabled": LifecycleDormantDisabled, "DataImportNotifyDisabled": DataImportNotifyDisabled,
		"LifecycleFeedDisabled": LifecycleFeedDisabled, "WeeklySummaryDisabled": WeeklySummaryDisabled,
		"MonthlySummaryDisabled":       MonthlySummaryDisabled,
		"YearlySummaryDisabled":        YearlySummaryDisabled,
		"DailySummaryDisabled":         DailySummaryDisabled,
		"SiteMomentsDisabled":          SiteMomentsDisabled,
		"PerformanceReportsDisabled":   PerformanceReportsDisabled,
		"PlanEmailsDisabled":           PlanEmailsDisabled,
		"IntegrationEmailsDisabled":    IntegrationEmailsDisabled,
		"LifecycleWelcomeDisabled":     LifecycleWelcomeDisabled,
		"MonitorStillDownDisabled":     MonitorStillDownDisabled,
		"UptimeAlertsDisabled":         UptimeAlertsDisabled,
		"GoalFirstConversionDisabled":  GoalFirstConversionDisabled,
		"InactiveDeletionDisabled":     InactiveDeletionDisabled,
		"DataDeletionNoticeDisabled":   DataDeletionNoticeDisabled,
		"DittofeedBypass":              DittofeedBypass,
		"SpoolReplayDisabled":          SpoolReplayDisabled,
		"SiteScanDisabled":             SiteScanDisabled,
		"SiteLookupDisabled":           SiteLookupDisabled,
		"SiteKeyDisabled":              SiteKeyDisabled,
		"SitePictureDisabled":          SitePictureDisabled,
		"InstallReminderLooksDisabled": InstallReminderLooksDisabled,
		"WordPressConnectDisabled":     WordPressConnectDisabled,
	} {
		if _, ok := wantKillSwitches[flag]; !ok {
			t.Errorf("%s = %q is not one of the agreed kill switches", name, flag)
		}
	}
	if GA4Import != "ga4-import" {
		t.Errorf("GA4Import = %q, want ga4-import", GA4Import)
	}
	if YearlySummary != "yearly-summary" {
		t.Errorf("YearlySummary = %q, want yearly-summary", YearlySummary)
	}
	if DailySummary != "daily-summary" {
		t.Errorf("DailySummary = %q, want daily-summary", DailySummary)
	}
	if SiteMoments != "site-moments" {
		t.Errorf("SiteMoments = %q, want site-moments", SiteMoments)
	}
	if MonitoringOnByDefault != "monitoring-on-by-default" {
		t.Errorf("MonitoringOnByDefault = %q, want monitoring-on-by-default", MonitoringOnByDefault)
	}
}

// KillSwitches hands out a copy: a caller cannot change what the gauge reports.
func TestKillSwitchesReturnsACopy(t *testing.T) {
	a := KillSwitches()
	a[0].Flag = "tampered"
	if KillSwitches()[0].Flag == "tampered" {
		t.Fatal("KillSwitches shares its table with its caller")
	}
}

// engaged gathers pulse_feature_kill_switch_engaged from the default registry, which is what
// /metrics serves, as flag → value.
func engaged(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, mf := range families {
		if mf.GetName() != "pulse_feature_kill_switch_engaged" {
			continue
		}
		for _, m := range mf.GetMetric() {
			if len(m.GetLabel()) != 1 || m.GetLabel()[0].GetName() != "flag" {
				t.Fatalf("labels %v, want exactly flag", m.GetLabel())
			}
			out[m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
		}
	}
	return out
}

// want is engaged's expected shape: every kill switch present, the named ones at 1, the rest at 0.
func want(on ...string) map[string]float64 {
	out := map[string]float64{}
	for flag := range wantKillSwitches {
		out[flag] = 0
	}
	for _, flag := range on {
		out[flag] = 1
	}
	return out
}

func failClosedSwitches() []string {
	var out []string
	for flag, closed := range wantKillSwitches {
		if closed {
			out = append(out, flag)
		}
	}
	sort.Strings(out)
	return out
}

// 🔑 The gauge reads what the code sees: a fail-closed switch is engaged while the rules have never
// loaded, a fail-open one is not, and once they have it is Unleash's own answer for every switch.
func TestKillSwitchGaugeFollowsTheFlagsThisProcessRuns(t *testing.T) {
	gate, release := holdUntil(t)
	srv, _ := newFakeUnleash(t, killRules, gate)
	f := start(t, srv.URL+"/api")

	// * Rules not loaded: exactly the fail-closed switches read 1.
	if got, w := engaged(t), want(failClosedSwitches()...); !reflect.DeepEqual(got, w) {
		t.Errorf("before the rules load: %v, want %v", got, w)
	}

	release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !f.WaitReady(ctx) {
		t.Fatal("the client never loaded its rules")
	}
	// * Loaded: mcp-disabled is on in Unleash, customer-email-disabled is off, the rest do not exist
	// * there. Nothing is engaged by being fail-closed any more.
	if got, w := engaged(t), want("mcp-disabled"); !reflect.DeepEqual(got, w) {
		t.Errorf("after the rules load: %v, want %v", got, w)
	}

	// * A closed client is released: the gauge never reads it again.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got, w := engaged(t), want(); !reflect.DeepEqual(got, w) {
		t.Errorf("after Close: %v, want %v", got, w)
	}
}

// With no Unleash (local development) each switch shows its fail mode, as Off answers it: the
// fail-closed ones engaged, so the gauge says what the jobs do (nothing sends). The series exist
// either way: an alert written against an absent series matches nothing.
func TestKillSwitchGaugeWithoutUnleashShowsEachFailMode(t *testing.T) {
	f, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	var closed []string
	for _, k := range KillSwitches() {
		if k.FailClosed {
			closed = append(closed, k.Flag)
		}
	}
	if got, w := engaged(t), want(closed...); !reflect.DeepEqual(got, w) {
		t.Errorf("Off: %v, want %v", got, w)
	}
	unbind(f)
	if got, w := engaged(t), want(); !reflect.DeepEqual(got, w) {
		t.Errorf("nothing bound: %v, want %v", got, w)
	}
}

// TestEveryKillSwitchSaysWhatEngagingItStops: the operator's page (Warden's Switches and betas) shows each switch with
// its sentence, so every switch has one, and it reads as the house rules for public text ask: whole sentences, no
// dashes, straight quotes, none of the words the humanizer pass removes.
//
// MUST FAIL ON: a switch added without a sentence; a sentence with an em or en dash, a spaced hyphen standing in for
// one, or a curly quote; a fragment (no capital letter, no full stop); two switches sharing one sentence; a sentence
// grown into a paragraph.
func TestEveryKillSwitchSaysWhatEngagingItStops(t *testing.T) {
	banned := []string{"seamless", "robust", "leverage", "actually", "utilize", "effortless", "delve"}
	seen := map[string]string{}
	for _, k := range KillSwitches() {
		s := k.Stops
		if strings.TrimSpace(s) == "" {
			t.Errorf("%s says nothing about what engaging it stops", k.Flag)
			continue
		}
		if s != strings.TrimSpace(s) || strings.Contains(s, "  ") {
			t.Errorf("%s: stray spaces in %q", k.Flag, s)
		}
		if first := []rune(s)[0]; !unicode.IsUpper(first) {
			t.Errorf("%s: %q does not start a sentence", k.Flag, s)
		}
		if !strings.HasSuffix(s, ".") {
			t.Errorf("%s: %q does not end with a full stop", k.Flag, s)
		}
		if strings.ContainsAny(s, "—–‘’“”") || strings.Contains(s, " - ") {
			t.Errorf("%s: %q has a dash or a curly quote", k.Flag, s)
		}
		lower := strings.ToLower(s)
		for _, w := range banned {
			if strings.Contains(lower, w) {
				t.Errorf("%s: %q uses %q", k.Flag, s, w)
			}
		}
		if n := len([]rune(s)); n > 240 {
			t.Errorf("%s: %d characters; one or two plain sentences, please", k.Flag, n)
		}
		if other, dup := seen[s]; dup {
			t.Errorf("%s and %s share one sentence", other, k.Flag)
		}
		seen[s] = k.Flag
	}
}
