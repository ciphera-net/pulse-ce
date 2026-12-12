package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// SetupLinkEmailsTotal counts the answers of POST /api/v1/sites/:id/setup-link (the setup link a person asks for on a
// phone; internal/api/setup_link_email.go), by outcome:
//
//   - sent:    Iris holds the event, so the email is on its way (202)
//   - limited: the person had asked for 5 in the hour (429)
//   - busy:    the limit store did not answer, so nothing was sent (503)
//   - failed:  Iris did not take the event, so nothing was sent (502)
//
// No site, team or person label: a label per person would be unbounded and a record of who asked.
var SetupLinkEmailsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_setup_link_emails_total",
	Help: "Answers of the setup link email route, by outcome (sent|limited|busy|failed)",
}, []string{"outcome"})

func init() {
	// Warmed at zero, so increase() sees the first of each.
	for _, o := range []string{"sent", "limited", "busy", "failed"} {
		SetupLinkEmailsTotal.WithLabelValues(o).Add(0)
	}
}
