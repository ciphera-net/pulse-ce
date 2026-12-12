package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// SummaryLines counts the weekly and monthly summaries' lines (copy round 24, C24-4 A; jobs.SummaryLinesReader), per
// site of a workspace in the summary-lines beta: stated (the line went in the email), none (the site had nothing true
// to say on it), error (its read failed and the summary went out without it).
var SummaryLines = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_summary_lines_total",
	Help: "Lines under a site in the weekly and monthly summaries, by summary, line and outcome: stated, none, error",
}, []string{"summary", "line", "outcome"})

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for summary, lines := range map[string][]string{
		"weekly":  {"search", "kept_out", "funnel"},
		"monthly": {"uptime", "took_off"},
	} {
		for _, line := range lines {
			for _, outcome := range []string{"stated", "none", "error"} {
				SummaryLines.WithLabelValues(summary, line, outcome)
			}
		}
	}
}
