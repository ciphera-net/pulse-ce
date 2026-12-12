package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The Phase 2 chokepoint (spec §4.5). CreateAndFanoutEvent stays THE one
// entry point every producer calls — enforce-at-the-chokepoint, the recorded
// rule — but its body now PRODUCES TO IRIS instead of writing pulse's own
// notification tables. The local event-insert/fan-out/dispatcher machinery it
// used to drive is DELETED in this release, not bypassed, so no half-alive
// second path survives to drift.
//
// Failure semantics (§4.3/§4.4 — no new loss mode):
//   - Iris answers          → done (duplicate:true is SUCCESS: the original
//     call's fan-out already committed; a producer's own retry must not read
//     its own success as a failure).
//   - transient failure     → the full request spools into iris_outbox
//     (pulse's own DB — the same durability today's local write had) and the
//     30s drainer delivers it when Iris returns. Loss: none; cost: latency.
//     The caller gets (eventID="", 0, nil): a spooled produce is DEFERRED
//     SUCCESS, not an error.
//   - terminal failure      → a producer BUG by Iris's own taxonomy. Logged
//     at ERROR, counted (the paging alert keys on it), parked as a
//     dead-letter for a human, and returned as an error.
//   - pulse's own DB down   → the spool write fails too; identical to
//     today's loss mode (nothing to spool into). Returned as an error.
//
// 🔑 THE FREE COMMUNITY EDITION SENDS NO EMAIL (ruled 10-12-2026; the
// pre-launch batch, B3). Its build has no sender and never will, so a
// notification stops at produceToIris, its payload checked, and is never
// spooled: an outbox nobody drains would only grow. Cloud and the paid edition
// (edition.PaidFeatures) are unchanged.

// SetIrisProducer wires the producer client at boot. Cloud's config refuses to
// boot without Iris (R1 onward), so Cloud always sets one, and the paid
// Community Edition sets its own sender; the free one sets none (its
// notifications are dropped, produceToIris). Pass a nil interface, never a typed
// nil pointer, for "no sender".
func (c *Client) SetIrisProducer(p messaging.Producer) { c.irisProducer = p }

// errNoProducer is the transient error a notification is spooled with when no
// sender is set: the Community Edition before it has a sender of its own.
var errNoProducer = errors.New("no notification sender configured")

// CreateAndFanoutEvent produces one event to Iris — to the whole organisation
// by default, or to named people when opts.Recipients is set.
//
// opts.Recipients: an audience of "everyone in the workspace" is right for a
// site event and wrong for anything asking ONE person to do something. The
// lifecycle nudge asks somebody to add a site, which a `member` cannot do.
// Exactly one selector goes on the wire because Iris 400s on both and on
// neither.
//
// opts.DedupKey: producers with a natural idempotency key (uptime episodes,
// billing periods) pass it; the rest pass "" and a UUID is minted HERE —
// once per logical event, BEFORE the first attempt, reused across every
// retry including the outbox's. That ordering is the entire safety argument
// for retrying a side-effecting call (§4.3), pinned by
// TestDedupKeyMintedOncePerLogicalEvent.
func (c *Client) CreateAndFanoutEvent(
	ctx context.Context,
	organizationID string,
	typ notifications.NotificationType,
	payload json.RawMessage,
	linkURL *string,
	linkLabelKey *string,
	opts messaging.ProduceOpts,
) (string, int, error) {
	// Producer-side payload validation survives the repoint: a malformed
	// payload caught here is a compile-adjacent error at the source, cheaper
	// and closer than Iris's schema 400 — which remains the authority.
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", 0, fmt.Errorf("invalid payload: %w", err)
	}
	if payload == nil {
		payload = json.RawMessage(`{}`)
	}

	dedupKey := opts.DedupKey
	if dedupKey == "" {
		dedupKey = uuid.NewString()
	}
	req := &messaging.CreateEventRequest{
		TypeKey:      string(typ),
		Product:      "pulse",
		OrgID:        &organizationID,
		SiteID:       opts.SiteID,
		Payload:      payload,
		LinkURL:      linkURL,
		LinkLabelKey: linkLabelKey,
		DedupKey:     &dedupKey,
	}
	if len(opts.Recipients) > 0 {
		req.Recipients = opts.Recipients
	} else {
		req.FanOutOrg = true
	}

	// * Through Dittofeed (plan "Phase 5 step 2 and Waves 2–3: the build"): a type whose wave is released goes to
	// * the outbox with its exact request stored here, and its journey hands the dedup key back to the message path,
	// * which produces this same request (ProduceRoutedMessage). The decision is taken once, here: one owner per
	// * message. A failed store wrote nothing (one transaction), so the message is produced directly instead. A
	// * message whose dedup key Iris already holds starts no journey at all (alreadyInIris).
	if r := c.dittofeedRouter; r != nil && r.HasWave(typ) {
		if !r.RouteViaDittofeed(typ) {
			metrics.MessagesRouted.WithLabelValues(string(typ), "iris").Inc()
		} else if c.routeViaDittofeed(ctx, typ, organizationID, req, dedupKey) {
			return "", 0, nil
		}
	}
	return c.produceToIris(ctx, typ, organizationID, req, dedupKey)
}

// DittofeedRouter decides at the chokepoint whether a type's message goes through Dittofeed. HasWave is whether the
// type moves at all (only those are counted by route); RouteViaDittofeed whether it moves now (its wave released,
// the bypass not engaged). Nil sends everything straight to Iris.
type DittofeedRouter interface {
	HasWave(typ notifications.NotificationType) bool
	RouteViaDittofeed(typ notifications.NotificationType) bool
}

// SetDittofeedRouter wires the router at boot (only when Dittofeed is configured).
func (c *Client) SetDittofeedRouter(r DittofeedRouter) { c.dittofeedRouter = r }

func (c *Client) routeViaDittofeed(ctx context.Context, typ notifications.NotificationType, organizationID string, req *messaging.CreateEventRequest, dedupKey string) bool {
	raw, err := json.Marshal(req)
	if err == nil && c.alreadyInIris(ctx, typ, organizationID, req.Product, dedupKey, raw) {
		metrics.MessagesRouted.WithLabelValues(string(typ), "already_in_iris").Inc()
		return true
	}
	fresh := false
	if err == nil {
		fresh, err = c.StoreDittofeedMessage(ctx, dedupKey, string(typ), organizationID, raw, time.Now())
	}
	if err != nil {
		metrics.MessagesRouted.WithLabelValues(string(typ), "direct_after_route_failure").Inc()
		slog.Error("dittofeed route failed; producing directly", "type", typ, "org_id", organizationID,
			"dedup_key", dedupKey, "error", err)
		return false
	}
	if !fresh {
		// * Already stored: in flight or delivered. It wrote no outbox row, so it starts no journey and sends nothing.
		metrics.MessagesRouted.WithLabelValues(string(typ), "repeat").Inc()
		return true
	}
	metrics.MessagesRouted.WithLabelValues(string(typ), "dittofeed").Inc()
	return true
}

// alreadyInIris reports whether Iris already holds this message's dedup key, in which case no journey may start for
// it: the message path's produce would come back `duplicate` and send nothing, while Dittofeed records a send. That
// is every STANDING fact (a notifier re-producing the same key on each pass) the first time its type is routed, and
// again once its row is purged (30 days after delivery). Measured 06-11-2026: two facts emailed on 29-10 and 31-10
// each started a run when Wave 2 was released, and each run's produce was an Iris duplicate.
//
// Only a message with no row asks Iris; a stored one settles here. Every failure answers false, which routes the
// message as before this check existed: the worst case is the old behaviour, a run whose produce Iris drops.
func (c *Client) alreadyInIris(ctx context.Context, typ notifications.NotificationType, organizationID, product, dedupKey string, raw json.RawMessage) bool {
	stored, outcome, err := c.DittofeedMessageOutcome(ctx, dedupKey)
	if err != nil {
		return false
	}
	if stored {
		return outcome == DittofeedMessageAlreadyInIris
	}
	if c.irisProducer == nil {
		return false
	}
	ref, err := c.irisProducer.LookupEvent(ctx, product, dedupKey)
	if err != nil {
		metrics.DittofeedIrisLookups.WithLabelValues("error").Inc()
		slog.Warn("iris lookup failed; routing through dittofeed", "type", typ, "dedup_key", dedupKey, "error", err)
		return false
	}
	if !ref.Found {
		metrics.DittofeedIrisLookups.WithLabelValues("not_found").Inc()
		return false
	}
	metrics.DittofeedIrisLookups.WithLabelValues("found").Inc()
	if _, err := c.RecordDittofeedMessageInIris(ctx, dedupKey, string(typ), organizationID, raw); err != nil {
		// Iris holds the message either way; without the row, the next repeat asks again.
		slog.Error("recording a message iris already holds failed", "type", typ, "dedup_key", dedupKey, "error", err)
	}
	return true
}

// ProduceRoutedMessage produces a routed message's stored request to Iris, exactly as its producer would have:
// same payload, link, recipients and dedup key, through the same spool and dead-letter handling. It never routes
// again. The message path and the safety net call it after claiming the message. A routed SEND (dittofeed_sends.go)
// is not an event: the sender registered for its key sends it instead.
func (c *Client) ProduceRoutedMessage(ctx context.Context, m *DittofeedMessage) error {
	if send := c.routedSenders[notifications.NotificationType(m.TypeKey)]; send != nil {
		return send(ctx, m)
	}
	var req messaging.CreateEventRequest
	if err := json.Unmarshal(m.Request, &req); err != nil {
		return fmt.Errorf("produce routed message %s: decode request: %w", m.MessageID, err)
	}
	dedupKey := m.MessageID
	if req.DedupKey == nil || *req.DedupKey != dedupKey {
		return fmt.Errorf("produce routed message %s: the stored request carries another dedup key", m.MessageID)
	}
	_, _, err := c.produceToIris(ctx, notifications.NotificationType(m.TypeKey), m.OrgID, &req, dedupKey)
	return err
}

// produceToIris is the chokepoint's Iris half: produce, else spool (transient) or dead-letter (terminal). In the free
// Community Edition, which sends no email, it drops the notification: an answer of (eventID="", 0, nil), as a spooled
// produce answers, and nothing written.
func (c *Client) produceToIris(ctx context.Context, typ notifications.NotificationType, organizationID string, req *messaging.CreateEventRequest, dedupKey string) (string, int, error) {
	if !edition.PaidFeatures {
		return "", 0, nil
	}
	var (
		resp *messaging.CreateEventResponse
		err  = errNoProducer
	)
	if c.irisProducer != nil {
		resp, err = c.irisProducer.Produce(ctx, req)
	}
	if err == nil {
		if resp.Duplicate {
			metrics.IrisProduceTotal.WithLabelValues("duplicate").Inc()
		} else {
			metrics.IrisProduceTotal.WithLabelValues("ok").Inc()
		}
		return resp.EventID, resp.ReceiptsCreated, nil
	}

	raw, mErr := json.Marshal(req)
	if mErr != nil {
		return "", 0, fmt.Errorf("marshal produce request for spool: %w", mErr)
	}
	// The spool write must survive the very failure modes that route here: a
	// caller context that timed out or was cancelled is often WHY the produce
	// failed, and a spool on that same context would fail with it — turning
	// "deferred" into "lost".
	spoolCtx := context.WithoutCancel(ctx)

	var apiErr *messaging.APIError
	if errors.As(err, &apiErr) && apiErr.Terminal() {
		// A terminal answer is a PRODUCER BUG (bad type, bad payload, retired
		// type). Never retried; parked for a human; paged via the alert on
		// this counter.
		metrics.IrisProduceTotal.WithLabelValues("terminal").Inc()
		code := apiErr.Code()
		if spoolErr := c.SpoolIrisProduce(spoolCtx, raw, dedupKey, &code, err.Error()); spoolErr != nil {
			slog.Error("iris produce terminal AND dead-letter spool failed",
				"type", typ, "dedup_key", dedupKey, "error", err, "spool_error", spoolErr)
		}
		slog.Error("iris produce refused terminally — this is a producer bug",
			"type", typ, "org_id", organizationID, "code", code, "dedup_key", dedupKey, "error", err)
		return "", 0, err
	}

	// Transient: spool retryable. Success-deferred, not failure.
	metrics.IrisProduceTotal.WithLabelValues("transient").Inc()
	if spoolErr := c.SpoolIrisProduce(spoolCtx, raw, dedupKey, nil, err.Error()); spoolErr != nil {
		// BOTH stores unreachable — today's loss mode (§4.4 row 2), surfaced.
		slog.Error("iris produce failed AND outbox spool failed — this notification is lost",
			"type", typ, "org_id", organizationID, "dedup_key", dedupKey,
			"produce_error", err, "spool_error", spoolErr)
		return "", 0, fmt.Errorf("iris produce failed and outbox unavailable: %w", spoolErr)
	}
	slog.Info("iris unavailable; produce spooled to outbox",
		"type", typ, "org_id", organizationID, "dedup_key", dedupKey)
	return "", 0, nil
}

// ErrRequestedEventNoRecipients refuses a requested event without named recipients: it goes to the person who asked,
// never to the team (an empty list would be an org fan-out).
var ErrRequestedEventNoRecipients = errors.New("a requested event names its recipients")

// ErrRequestedEventNoProducer refuses a requested event when this build or configuration has no notification producer
// (a Community Edition without a mail sender): nothing can take it, so the caller answers "not sent" now.
var ErrRequestedEventNoProducer = errors.New("no notification producer is configured")

// ProduceRequestedEvent produces one event a person asked for at that moment (the setup link a person asks for on a
// phone, notifications.IdentitySetupLink) and reports what happened: the event id once Iris holds the event, an error
// otherwise. It is CreateAndFanoutEvent's sibling for that one shape of message, and differs from it in exactly three
// ways, each because a person is waiting for the answer:
//
//   - It never spools. CreateAndFanoutEvent turns a transient Iris failure into a deferred success (an outbox row, then
//     (eventID="", 0, nil)). Here that would tell the person the email is on its way while Iris is down, and the outbox
//     would send it whenever Iris returned, perhaps after the person, told to try again, had asked a second time. The
//     caller answers the failure instead, and the person can ask again.
//   - It never routes through Dittofeed: there is nothing to time, the person asked now.
//   - It names its recipients, always (ErrRequestedEventNoRecipients): an empty list would be the team's fan-out.
//
// What it keeps: the payload is validated here first, the dedup key is minted once before the first attempt (Produce
// retries in line with it, so a retry never sends twice), and the outcome is counted on pulse_iris_produce_total like
// every produce, so a terminal refusal (a producer bug) pages as it does there. No outbox row is written in any case.
func (c *Client) ProduceRequestedEvent(
	ctx context.Context,
	organizationID string,
	typ notifications.NotificationType,
	payload json.RawMessage,
	linkURL string,
	opts messaging.ProduceOpts,
) (string, error) {
	if len(opts.Recipients) == 0 {
		return "", ErrRequestedEventNoRecipients
	}
	if c.irisProducer == nil {
		return "", ErrRequestedEventNoProducer
	}
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", fmt.Errorf("invalid payload: %w", err)
	}
	dedupKey := opts.DedupKey
	if dedupKey == "" {
		dedupKey = uuid.NewString()
	}
	req := &messaging.CreateEventRequest{
		TypeKey:    string(typ),
		Product:    "pulse",
		OrgID:      &organizationID,
		SiteID:     opts.SiteID,
		Payload:    payload,
		DedupKey:   &dedupKey,
		Recipients: opts.Recipients,
	}
	if linkURL != "" {
		req.LinkURL = &linkURL
	}
	resp, err := c.irisProducer.Produce(ctx, req)
	if err != nil {
		var apiErr *messaging.APIError
		if errors.As(err, &apiErr) && apiErr.Terminal() {
			metrics.IrisProduceTotal.WithLabelValues("terminal").Inc()
			slog.Error("iris refused a requested event terminally: this is a producer bug",
				"type", typ, "org_id", organizationID, "code", apiErr.Code(), "dedup_key", dedupKey, "error", err)
		} else {
			metrics.IrisProduceTotal.WithLabelValues("transient").Inc()
		}
		return "", err
	}
	if resp.Duplicate {
		metrics.IrisProduceTotal.WithLabelValues("duplicate").Inc()
	} else {
		metrics.IrisProduceTotal.WithLabelValues("ok").Inc()
	}
	return resp.EventID, nil
}

// R2 (migration 171): DeleteEventsByOrganizationID is gone with its table.
