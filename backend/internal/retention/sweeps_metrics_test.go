package retention

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// sweepMetricsFixture is a run that deleted 120 rows of 44 deleted teams, as the first production run
// will (measured 19-10-2026).
func sweepMetricsFixture() SweepReport {
	now := time.Date(2026, time.October, 20, 3, 55, 0, 0, time.UTC)
	oldestBefore := time.Date(2026, time.February, 5, 11, 45, 25, 0, time.UTC)
	oldestAfter := time.Date(2026, time.February, 5, 12, 9, 32, 0, time.UTC)
	return SweepReport{
		Apply: true, Now: now, Cutoffs: sweepCutoffsAt(now),
		Before: []SweepTableState{{Table: sweepTableOrgAuditLog, Rows: 544, Teams: 44, Oldest: &oldestBefore,
			Due: []SweepRuleRows{{Rule: ruleDeletedTeam, Rows: 120}, {Rule: ruleAge, Rows: 0}}}},
		Deleted: []SweepDeleted{
			{Table: sweepTableOrgAuditLog, Rule: ruleDeletedTeam, Rows: 120, Teams: 44},
			{Table: sweepTableOrgAuditLog, Rule: ruleAge, Rows: 0},
		},
		After: []SweepTableState{{Table: sweepTableOrgAuditLog, Rows: 424, Oldest: &oldestAfter,
			Due: []SweepRuleRows{{Rule: ruleDeletedTeam, Rows: 0}, {Rule: ruleAge, Rows: 0}}}},
	}
}

// parseSweepMetrics parses the pushed body exactly as the Pushgateway's own parser does, so a body it
// would refuse fails here, and returns every sample as "name{label=value,...}" -> value.
func parseSweepMetrics(t *testing.T, text string) map[string]float64 {
	t.Helper()
	p := expfmt.NewTextParser(model.LegacyValidation)
	families, err := p.TextToMetricFamilies(strings.NewReader(text))
	if err != nil {
		t.Fatalf("the pushed body is not valid text exposition: %v\n%s", err, text)
	}
	out := map[string]float64{}
	for name, mf := range families {
		if mf.GetType() != dto.MetricType_GAUGE {
			t.Errorf("%s is a %s, want a gauge", name, mf.GetType())
		}
		for _, m := range mf.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			sort.Strings(labels)
			out[name+"{"+strings.Join(labels, ",")+"}"] = m.GetGauge().GetValue()
		}
	}
	return out
}

func wantSamples(t *testing.T, got map[string]float64, want map[string]float64) {
	t.Helper()
	for k, v := range want {
		if g, ok := got[k]; !ok {
			t.Errorf("missing sample %s (want %v)", k, v)
		} else if g != v {
			t.Errorf("%s = %v, want %v", k, g, v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("pushed %d samples, want %d: %v", len(got), len(want), got)
	}
}

// TestSweepMetricsForASuccessfulApply: every gauge, from the verify pass, and the last-success stamp.
func TestSweepMetricsForASuccessfulApply(t *testing.T) {
	rep := sweepMetricsFixture()
	got := parseSweepMetrics(t, sweepMetricsText(rep, nil))
	wantSamples(t, got, map[string]float64{
		"pulse_retention_sweep_deleted_rows{rule=deleted_team,table=org_audit_log}": 120,
		"pulse_retention_sweep_deleted_rows{rule=age,table=org_audit_log}":          0,
		"pulse_retention_sweep_overdue_rows{table=org_audit_log}":                   0,
		"pulse_retention_sweep_table_rows{table=org_audit_log}":                     424,
		"pulse_retention_sweep_held_rows{table=org_audit_log}":                      0,
		"pulse_retention_sweep_oldest_row_age_seconds{table=org_audit_log}":         float64(int64(rep.Now.Sub(*rep.After[0].Oldest).Seconds())),
		"pulse_retention_sweep_run_ok{}":                                            1,
		"pulse_retention_sweep_refused{}":                                           0,
		"pulse_retention_sweep_last_success_timestamp_seconds{}":                    float64(rep.Now.Unix()),
	})
}

// TestSweepMetricsLeaveTheLastSuccessOutOfAFailedRun: a failed run says so (run_ok 0), reports what it
// measured before failing (the preview's overdue, not a zero), and carries NO last-success stamp, so the
// POST leaves the last good run's stamp in place.
func TestSweepMetricsLeaveTheLastSuccessOutOfAFailedRun(t *testing.T) {
	rep := sweepMetricsFixture()
	rep.After = nil
	rep.Deleted[0].Rows, rep.Deleted[0].Teams = 50, 20 // failed part-way through the deleted teams
	got := parseSweepMetrics(t, sweepMetricsText(rep, errors.New("canceling statement due to lock timeout")))
	wantSamples(t, got, map[string]float64{
		"pulse_retention_sweep_deleted_rows{rule=deleted_team,table=org_audit_log}": 50,
		"pulse_retention_sweep_deleted_rows{rule=age,table=org_audit_log}":          0,
		"pulse_retention_sweep_overdue_rows{table=org_audit_log}":                   120,
		"pulse_retention_sweep_table_rows{table=org_audit_log}":                     544,
		"pulse_retention_sweep_held_rows{table=org_audit_log}":                      0,
		"pulse_retention_sweep_oldest_row_age_seconds{table=org_audit_log}":         float64(int64(rep.Now.Sub(*rep.Before[0].Oldest).Seconds())),
		"pulse_retention_sweep_run_ok{}":                                            0,
		"pulse_retention_sweep_refused{}":                                           0,
	})

	// Rows left past their period after the deletes are a failed run too.
	rep = sweepMetricsFixture()
	rep.After[0].Due[1].Rows = 3
	got = parseSweepMetrics(t, sweepMetricsText(rep, fmt.Errorf("%w: 3 rows of org_audit_log", ErrSweepOverdue)))
	if got["pulse_retention_sweep_run_ok{}"] != 0 || got["pulse_retention_sweep_overdue_rows{table=org_audit_log}"] != 3 {
		t.Errorf("overdue after the deletes: run_ok %v, overdue %v; want 0 and 3",
			got["pulse_retention_sweep_run_ok{}"], got["pulse_retention_sweep_overdue_rows{table=org_audit_log}"])
	}
	if _, ok := got["pulse_retention_sweep_last_success_timestamp_seconds{}"]; ok {
		t.Error("a run that left rows past their period pushed a last-success stamp")
	}
}

// TestSweepMetricsForTheLedgersAndApplications: the held rows and the clock changes, per table, from the
// verify pass, the shape of a run over the bot-filter ledgers and the applications.
func TestSweepMetricsForTheLedgersAndApplications(t *testing.T) {
	now := time.Date(2026, time.October, 20, 3, 55, 0, 0, time.UTC)
	rep := SweepReport{
		Apply: true, Now: now, Cutoffs: sweepCutoffsAt(now),
		Clocked: []SweepClockChange{
			{Table: sweepTableApplications, Change: clockStart, Rows: 1},
			{Table: sweepTableApplications, Change: clockClear, Rows: 0},
		},
		Deleted: []SweepDeleted{
			{Table: sweepTableDecisions, Rule: ruleSitePeriod, Rows: 40},
			{Table: sweepTableVerdicts, Rule: ruleSiteless, Rows: 0},
		},
		After: []SweepTableState{
			{Table: sweepTableApplications, Rows: 2, Held: 0, Clocks: []SweepRuleRows{{Rule: clockStart}, {Rule: clockClear}}},
			{Table: sweepTableDecisions, Rows: 22161, Held: 7},
			{Table: sweepTableVerdicts, Rows: 3477, Held: 3},
		},
	}
	got := parseSweepMetrics(t, sweepMetricsText(rep, nil))
	for k, v := range map[string]float64{
		"pulse_retention_sweep_clock_changes{change=start,table=opensource_applications}": 1,
		"pulse_retention_sweep_clock_changes{change=clear,table=opensource_applications}": 0,
		"pulse_retention_sweep_held_rows{table=cerberus_decisions}":                       7,
		"pulse_retention_sweep_held_rows{table=cerberus_verdicts}":                        3,
		"pulse_retention_sweep_held_rows{table=opensource_applications}":                  0,
		"pulse_retention_sweep_deleted_rows{rule=site_period,table=cerberus_decisions}":   40,
		"pulse_retention_sweep_overdue_rows{table=cerberus_verdicts}":                     0,
		"pulse_retention_sweep_run_ok{}":                                                  1,
	} {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %v (present %v), want %v", k, g, ok, v)
		}
	}
	// A run with no table that has clocks pushes no clock_changes family at all.
	plain := sweepMetricsText(sweepMetricsFixture(), nil)
	if strings.Contains(plain, "pulse_retention_sweep_clock_changes") {
		t.Error("a run with no clocks pushed a clock_changes family")
	}
}

// TestSweepMetricsForARefusedRun: the brake working is a sound run (run_ok 1) that deleted nothing and
// is not a success.
func TestSweepMetricsForARefusedRun(t *testing.T) {
	rep := sweepMetricsFixture()
	rep.After = nil
	rep.Deleted[0].Rows, rep.Deleted[0].Teams = 0, 0
	rep.Refused = "the run would delete 2412 rows in total, more than 2000"
	got := parseSweepMetrics(t, sweepMetricsText(rep, fmt.Errorf("%w: %s", ErrSweepRefused, rep.Refused)))
	if got["pulse_retention_sweep_refused{}"] != 1 || got["pulse_retention_sweep_run_ok{}"] != 1 {
		t.Errorf("refused %v, run_ok %v; want 1 and 1", got["pulse_retention_sweep_refused{}"], got["pulse_retention_sweep_run_ok{}"])
	}
	if got["pulse_retention_sweep_deleted_rows{rule=deleted_team,table=org_audit_log}"] != 0 {
		t.Error("a refused run reports deleted rows")
	}
	if _, ok := got["pulse_retention_sweep_last_success_timestamp_seconds{}"]; ok {
		t.Error("a refused run pushed a last-success stamp")
	}
}

// TestSweepMetricsForARunThatCouldNotStart: nothing measured, so only run_ok=0 and refused=0. The
// measurement gauges are left out rather than pushed as zeros that would read "nothing overdue".
func TestSweepMetricsForARunThatCouldNotStart(t *testing.T) {
	got := parseSweepMetrics(t, sweepMetricsText(SweepReport{Apply: true, Now: time.Now()}, errors.New("RETENTION_DATABASE_URL is not set")))
	wantSamples(t, got, map[string]float64{"pulse_retention_sweep_run_ok{}": 0, "pulse_retention_sweep_refused{}": 0})
}

// TestSweepMetricsEscapeLabelValues: a label value with a quote, a backslash or a newline still parses.
func TestSweepMetricsEscapeLabelValues(t *testing.T) {
	rep := SweepReport{Apply: true, Now: time.Now(), Deleted: []SweepDeleted{{Table: "odd\"name\\with\nnewline", Rule: ruleAge, Rows: 1}}}
	got := parseSweepMetrics(t, sweepMetricsText(rep, nil))
	if got["pulse_retention_sweep_deleted_rows{rule=age,table=odd\"name\\with\nnewline}"] != 1 {
		t.Errorf("escaped label did not round-trip: %v", got)
	}
}

// TestPushSweepMetricsPostsToThePulseRetentionGroup: a POST (not a PUT, which would delete the last good
// run's stamp with the rest of the group) of the rendered body to the job's group, and a non-2xx answer
// is an error.
func TestPushSweepMetricsPostsToThePulseRetentionGroup(t *testing.T) {
	rep := sweepMetricsFixture()
	var method, path, contentType, body string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method, path, contentType, body = r.Method, r.URL.Path, r.Header.Get("Content-Type"), string(b)
		w.WriteHeader(status)
	}))
	defer srv.Close()

	if err := PushSweepMetrics(context.Background(), srv.Client(), srv.URL+"/", rep, nil); err != nil {
		t.Fatalf("push: %v", err)
	}
	if method != http.MethodPost {
		t.Errorf("method = %s, want POST", method)
	}
	if path != "/metrics/job/pulse-retention/instance/sks-cronjob" {
		t.Errorf("path = %s, want /metrics/job/pulse-retention/instance/sks-cronjob", path)
	}
	if !strings.HasPrefix(contentType, "text/plain; version=0.0.4") {
		t.Errorf("content type = %q, want text/plain; version=0.0.4", contentType)
	}
	if body != sweepMetricsText(rep, nil) {
		t.Errorf("pushed body differs from the rendered gauges:\n%s", body)
	}

	status = http.StatusBadRequest
	if err := PushSweepMetrics(context.Background(), srv.Client(), srv.URL, rep, nil); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("push answered 400: err = %v, want an error naming the status", err)
	}
	if err := PushSweepMetrics(context.Background(), srv.Client(), "pushgateway:9091", rep, nil); err == nil {
		t.Error("push to a URL with no scheme: want an error")
	}
}
