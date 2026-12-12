package retention

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The retention sweeps' gauges, pushed to the Pushgateway by every -apply run, a failed one included.
// The run is a one-shot Job, so there is nothing for Prometheus to scrape: the Pushgateway holds the
// last run's values under job=pulse-retention, instance=sks-cronjob (the same grouping the
// daily-stats drift CronJob uses, deploy/daily-stats-drift-cronjob.yaml).
//
// ⚠️ The Pushgateway keeps the last pushed value of every series forever, so these gauges say what the
// last run found, never whether the sweep still runs. "It stopped" is
// kube_cronjob_status_last_successful_time's job, and the absence of a fresh last-success timestamp.
const (
	sweepPushJob      = "pulse-retention"
	sweepPushInstance = "sks-cronjob"
)

// sweepMetricsText renders one run as Prometheus text exposition (format 0.0.4).
//
//   - pulse_retention_sweep_deleted_rows{table,rule}: rows the run deleted. Every rule, 0 included; a
//     failed run reports what it deleted before it failed.
//   - pulse_retention_sweep_overdue_rows{table}: rows still past their period, by the compiled periods:
//     after the deletes when the run got that far (must be 0), else what the preview found.
//   - pulse_retention_sweep_table_rows{table} and _oldest_row_age_seconds{table}: from the same
//     measurement. An empty table's oldest row is 0 seconds old; its age counts from the row's clock.
//   - pulse_retention_sweep_held_rows{table}: from the same measurement, rows past their period that a
//     guard keeps (a held session, a live verdict, an operator's tombstone, a live claim link). Not a
//     fault; the measured size of what the privacy policy's "while ..." clauses keep.
//   - pulse_retention_sweep_clock_changes{table,change}: clocks the run started or cleared (claimed
//     applications whose grant ended, or whose plan runs again). Every change, 0 included.
//   - pulse_retention_sweep_run_ok: 1 when the run was sound, a brake refusal included (the brake
//     working is not a fault; _refused carries it); 0 when it failed or left rows past their period.
//   - pulse_retention_sweep_refused: 1 when the brake stopped the run.
//   - pulse_retention_sweep_last_success_timestamp_seconds: ONLY when an -apply run succeeded. Leaving
//     it out of a failed run's push is what keeps the last good run's value in place (the push is a
//     POST, which replaces only the series it carries).
//
// The table/measurement gauges are left out when the run measured nothing (it failed before the
// preview); the previous values then stay, and run_ok=0 says this run is not their source.
func sweepMetricsText(rep SweepReport, runErr error) string {
	var b strings.Builder
	head := func(name, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	}
	sample := func(name string, labels [][2]string, value string) {
		b.WriteString(name)
		if len(labels) > 0 {
			b.WriteByte('{')
			for i, l := range labels {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `%s="%s"`, l[0], escapeLabelValue(l[1]))
			}
			b.WriteByte('}')
		}
		b.WriteByte(' ')
		b.WriteString(value)
		b.WriteByte('\n')
	}
	itoa := func(n int64) string { return strconv.FormatInt(n, 10) }

	if len(rep.Deleted) > 0 {
		head("pulse_retention_sweep_deleted_rows", "Rows the last retention sweep run deleted, by table and rule.")
		for _, d := range rep.Deleted {
			sample("pulse_retention_sweep_deleted_rows", [][2]string{{"table", d.Table}, {"rule", d.Rule}}, itoa(d.Rows))
		}
	}
	if len(rep.Clocked) > 0 {
		head("pulse_retention_sweep_clock_changes", "Retention clocks the last retention sweep run started or cleared, by table and change.")
		for _, c := range rep.Clocked {
			sample("pulse_retention_sweep_clock_changes", [][2]string{{"table", c.Table}, {"change", c.Change}}, itoa(c.Rows))
		}
	}

	if states := rep.Latest(); len(states) > 0 {
		head("pulse_retention_sweep_overdue_rows", "Rows still past their ruled retention period, by the compiled periods; 0 after a sound run.")
		for _, st := range states {
			sample("pulse_retention_sweep_overdue_rows", [][2]string{{"table", st.Table}}, itoa(st.Overdue()))
		}
		head("pulse_retention_sweep_table_rows", "Rows in the table at the last retention sweep run's last measurement.")
		for _, st := range states {
			sample("pulse_retention_sweep_table_rows", [][2]string{{"table", st.Table}}, itoa(st.Rows))
		}
		head("pulse_retention_sweep_held_rows", "Rows past their ruled period that a guard keeps (a held session, a live verdict, a tombstone, a live claim link).")
		for _, st := range states {
			sample("pulse_retention_sweep_held_rows", [][2]string{{"table", st.Table}}, itoa(st.Held))
		}
		head("pulse_retention_sweep_oldest_row_age_seconds", "Age of the table's oldest row at the last measurement; 0 for an empty table.")
		for _, st := range states {
			var age int64
			if st.Oldest != nil {
				age = int64(rep.Now.Sub(*st.Oldest).Seconds())
			}
			sample("pulse_retention_sweep_oldest_row_age_seconds", [][2]string{{"table", st.Table}}, itoa(age))
		}
	}

	refused := errors.Is(runErr, ErrSweepRefused)
	ok := runErr == nil || refused
	head("pulse_retention_sweep_run_ok", "1 when the last retention sweep run was sound (a brake refusal included), 0 when it failed.")
	sample("pulse_retention_sweep_run_ok", nil, boolGauge(ok))
	head("pulse_retention_sweep_refused", "1 when the brake stopped the last retention sweep run before any delete.")
	sample("pulse_retention_sweep_refused", nil, boolGauge(refused))

	if runErr == nil && rep.Apply {
		head("pulse_retention_sweep_last_success_timestamp_seconds", "Unix time of the last retention sweep run that deleted everything past its period.")
		sample("pulse_retention_sweep_last_success_timestamp_seconds", nil, itoa(rep.Now.Unix()))
	}
	return b.String()
}

func boolGauge(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// escapeLabelValue escapes a label value for the text format: backslash, double quote and newline.
func escapeLabelValue(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

// sweepPushURL is the group the run pushes to: <gateway>/metrics/job/pulse-retention/instance/sks-cronjob.
func sweepPushURL(gatewayURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(gatewayURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("PUSHGATEWAY_URL %q is not an http(s) URL", gatewayURL)
	}
	return strings.TrimRight(u.String(), "/") + "/metrics/job/" + sweepPushJob + "/instance/" + sweepPushInstance, nil
}

// PushSweepMetrics POSTs one run's gauges to the Pushgateway at gatewayURL. POST, not PUT: a POST
// replaces only the series it carries, so a failed run, which carries no last-success timestamp, leaves
// the last good run's in place, and "no success for 30 hours" keeps counting from it. A PUT would
// delete it with the rest of the group.
func PushSweepMetrics(ctx context.Context, client *http.Client, gatewayURL string, rep SweepReport, runErr error) error {
	target, err := sweepPushURL(gatewayURL)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(sweepMetricsText(rep, runErr)))
	if err != nil {
		return fmt.Errorf("push retention sweep metrics: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("push retention sweep metrics: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("push retention sweep metrics: the Pushgateway answered %s", resp.Status)
	}
	return nil
}
