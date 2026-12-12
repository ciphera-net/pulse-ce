package alerts

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	cooldownDuration     = 1 * time.Hour
	defaultAlertFromAddr = "alerts@example.invalid"
)

// * Sender is the transport the Alerter mails through: one templated email to one recipient. Cloud passes its
// * relay client (cmd/server); the Community Edition has no transport until it has a mailer of its own, so its
// * alerts are counted as skipped. Tests substitute a fake to control send success/failure deterministically.
type Sender interface {
	Send(ctx context.Context, email, template string, data map[string]interface{}) error
}

// * alertState tracks per-alert-type firing state for cooldown and duration.
type alertState struct {
	lastFired time.Time
	firstSeen time.Time
}

// * Alerter sends internal developer alerts via email with cooldown deduplication.
//
// Delivery contract (Fire): the per-type 1h cooldown is committed to state ONLY
// after at least one recipient send succeeds. If every send fails, the state
// entry is rolled back under the mutex so the very next Fire retries delivery
// immediately rather than being silently swallowed for an hour. Each Fire
// records exactly one pulse_billing_alert_emails_total sample:
//   - skipped: the Alerter is unconfigured (nil, no recipients, or no sender)
//   - suppressed: a prior alert is still within its cooldown window
//   - sent: at least one recipient received the email
//   - failed: every recipient send errored (cooldown not burned)
//
// Resolve sends recovery emails and is instrumented into the same counter
// (sent/failed/skipped), but never touches the cooldown.
type Alerter struct {
	sender     Sender
	recipients []string
	fromAddr   string
	appURL     string
	env        string
	mu         sync.Mutex
	state      map[string]*alertState
}

// * New creates an Alerter from config. Returns nil-safe — callers can use Fire/Resolve without nil checks.
// * s is the mail transport; pass a nil interface (never a typed nil pointer) when there is none, so the
// * unconfigured guard in Fire/Resolve stays truthful.
func New(s Sender, cfg *config.Config) *Alerter {
	var recipients []string
	for _, email := range strings.Split(cfg.AlertEmails, ",") {
		email = strings.TrimSpace(email)
		if email != "" {
			recipients = append(recipients, email)
		}
	}

	// * Configurable from-address for alert emails (defaults to alerts@example.invalid)
	alertFrom := cfg.AlertFromAddress
	if alertFrom == "" {
		alertFrom = defaultAlertFromAddr
	}

	return &Alerter{
		sender:     s,
		recipients: recipients,
		fromAddr:   alertFrom,
		appURL:     cfg.FrontendURL,
		env:        cfg.Env,
		state:      make(map[string]*alertState),
	}
}

// * Fire sends an alert email to all recipients, subject to a 1-hour cooldown per alert type.
// * See the Alerter doc comment for the full delivery/cooldown contract.
func (a *Alerter) Fire(alert Alert) {
	if a == nil || len(a.recipients) == 0 || a.sender == nil {
		if a != nil {
			metrics.BillingAlertEmails.WithLabelValues(alert.Type, "skipped").Inc()
		}
		return
	}

	a.mu.Lock()

	var firstSeen *time.Time
	// UTC explicitly: firstSeen renders into alert mail with a literal "UTC"
	// suffix baked into the layout, which was only true while the pod's local
	// zone happened to be UTC. Make it true by construction (02-09 audit §3.10).
	now := time.Now().UTC()

	// The cooldown/state map keys on the dedupe key (DedupeKey when set, else Type),
	// so a caller can carry a finer-grained cooldown bucket than its alert type
	// without that dynamic value ever reaching the metric label (always alert.Type).
	key := alert.dedupeKey()

	// isNew records whether this Fire created the state entry, so an all-fail
	// send can roll it back to the exact prior state (absent vs. previous lastFired).
	var (
		isNew         bool
		prevLastFired time.Time
	)

	st, exists := a.state[key]
	if exists {
		// Cooldown check — suppress if fired recently
		if now.Sub(st.lastFired) < cooldownDuration {
			a.mu.Unlock()
			metrics.BillingAlertEmails.WithLabelValues(alert.Type, "suppressed").Inc()
			slog.Debug("alert suppressed (cooldown)", "type", alert.Type, "key", key)
			return
		}
		// Recurring alert — cooldown expired, fire again
		prevLastFired = st.lastFired
		st.lastFired = now
		fs := st.firstSeen
		firstSeen = &fs
		alert.Title = alert.Title + " (still failing)"
	} else {
		// First occurrence
		isNew = true
		a.state[key] = &alertState{
			lastFired: now,
			firstSeen: now,
		}
	}

	a.mu.Unlock()

	data := map[string]interface{}{
		"severity":      alert.Severity.String(),
		"title":         a.titleWithEnv(alert.Title),
		"details":       alert.Details,
		"environment":   a.env,
		"dashboard_url": a.appURL,
	}
	if firstSeen != nil {
		data["first_seen"] = firstSeen.Format("02 Jan 2006 15:04 UTC")
	}

	ctx := context.Background()
	anySent := false
	for _, to := range a.recipients {
		if err := a.sender.Send(ctx, to, "pulse_alert_fired", data); err != nil {
			slog.Error("failed to send alert email", "type", alert.Type, "to", to, "error", err)
			continue
		}
		anySent = true
	}

	if !anySent {
		// Every send failed — roll back the cooldown commit under the mutex so
		// the next Fire retries immediately instead of burning the 1h window.
		a.mu.Lock()
		if isNew {
			delete(a.state, key)
		} else if cur, ok := a.state[key]; ok {
			cur.lastFired = prevLastFired
		}
		a.mu.Unlock()
		metrics.BillingAlertEmails.WithLabelValues(alert.Type, "failed").Inc()
		return
	}

	metrics.BillingAlertEmails.WithLabelValues(alert.Type, "sent").Inc()
	slog.Info("alert fired", "type", alert.Type, "severity", alert.Severity.String(), "recipients", len(a.recipients))
}

// FireAsync sends an alert without blocking the caller.
//
// WHY THIS EXISTS. Fire() sends to every recipient in a plain synchronous loop, using
// context.Background(), so it has no request-timeout protection. On an HTTP request path
// that puts an outbound mail-relay round trip inside the response: a slow Relay becomes a
// slow Mollie webhook, and a webhook Mollie times out is a webhook Mollie RETRIES —
// producing more load, and more alerts, exactly when the mail path is already struggling.
//
// Use this from request handlers. Use Fire() from background workers, where blocking is
// harmless and the synchronous path keeps their logs ordered.
//
// The alert may be lost if the process exits before the goroutine runs. That is the right
// trade on this path: these alerts are the SECOND channel for conditions Prometheus also
// watches (PulseBillingStateDivergence, PulseBillingChargeback), so the cost of losing one
// during a shutdown is far below the cost of stalling a payment webhook. Cooldown and
// metric accounting are unaffected — Fire() is already mutex-guarded and safe to call
// concurrently.
func (a *Alerter) FireAsync(alert Alert) {
	if a == nil {
		return
	}
	go a.Fire(alert)
}

// * Resolve clears alert state and sends a recovery notification. Its argument is
// the state KEY — the same value Fire keyed on: an alert type for the common case,
// or a DedupeKey for alerts that set one. The metric label uses that key as the
// `type` label (Resolve has no separate static Type; callers that dedupe on a
// dynamic key must not Resolve, to keep the metric bounded).
//
// Symmetry note: the only DedupeKey-using alert today is PeppolDispatchRequired
// (per-invoice key). Peppol dispatch is a standing reminder with NO recovery event
// — a human sends the invoice via Peppol out-of-band — so it is never Resolved, and
// its dynamic per-invoice key therefore never reaches this metric-labelled path.
func (a *Alerter) Resolve(alertType string, details string) {
	if a == nil || len(a.recipients) == 0 || a.sender == nil {
		if a != nil {
			metrics.BillingAlertEmails.WithLabelValues(alertType, "skipped").Inc()
		}
		return
	}

	a.mu.Lock()

	st, exists := a.state[alertType]
	if !exists {
		a.mu.Unlock()
		return
	}

	firstSeen := st.firstSeen
	delete(a.state, alertType)

	a.mu.Unlock()

	title := a.titleWithEnv(alertTypeToTitle(alertType) + " — Resolved")

	data := map[string]interface{}{
		"title":         title,
		"details":       details,
		"environment":   a.env,
		"first_seen":    firstSeen.Format("02 Jan 2006 15:04 UTC"),
		"dashboard_url": a.appURL,
	}

	ctx := context.Background()
	anySent := false
	for _, to := range a.recipients {
		if err := a.sender.Send(ctx, to, "pulse_alert_resolved", data); err != nil {
			slog.Error("failed to send alert recovery email", "type", alertType, "to", to, "error", err)
			continue
		}
		anySent = true
	}

	if anySent {
		metrics.BillingAlertEmails.WithLabelValues(alertType, "sent").Inc()
	} else {
		metrics.BillingAlertEmails.WithLabelValues(alertType, "failed").Inc()
	}

	duration := time.Since(firstSeen)
	slog.Info("alert resolved", "type", alertType, "duration", duration.String())
}

// titleWithEnv prefixes an alert title with the environment, e.g.
// "[staging] Mollie fee invoice filing stuck".
//
// WHY THE TITLE AND NOT JUST THE FOOTER. The environment was already being sent
// to Relay and already rendered by the `pulse_alert_fired` template — but only
// in the FOOTER, below the "View dashboard" call to action. Twice now a staging
// billing failure has been read as a production one:
//
//   - the Odoo staging-key incident, where an untagged alert turned out to be
//     staging's own Odoo with a dead key;
//   - 03-08-2026, "Mollie fee invoice filing stuck … manual filing in Odoo may
//     be required" — which was staging's worker against a staging Odoo database
//     that no longer exists, on a Mollie TEST key, while production was healthy.
//     Diagnosing that took comparing two secrets by fingerprint to prove the two
//     environments do not share an Odoo.
//
// The title is what becomes the mail SUBJECT (`"[{{.severity}}] {{.title}}"`),
// the HTML `<h1>`, and the first line of the plain-text part — so putting it
// here makes the environment impossible to miss on every delivery path at once,
// with no template change and nothing new to plumb.
//
// The prefix is applied to production too, deliberately. If only non-production
// were tagged, the SIGNAL WOULD BE AN ABSENCE — and an absence is exactly what
// gets misread under pressure. A missing prefix should look wrong.
func (a *Alerter) titleWithEnv(title string) string {
	if a.env == "" {
		return title
	}
	return "[" + a.env + "] " + title
}

// * alertTypeToTitle converts an alert type constant to a title-cased readable string.
func alertTypeToTitle(t string) string {
	words := strings.Split(t, "_")
	// Known abbreviations that should stay uppercase
	abbrevs := map[string]string{"db": "DB", "gsc": "GSC", "ssl": "SSL"}
	for i, w := range words {
		if upper, ok := abbrevs[w]; ok {
			words[i] = upper
		} else if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}
