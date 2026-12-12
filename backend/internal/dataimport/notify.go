package dataimport

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// * M13: tell the person who started an import when a PULL import completes, or when any import
// * stops (design an internal note §3.10c, PULSE-121).
// *
// * 🔑 PRODUCED INLINE, AFTER THE TRANSITION COMMITS (M13-c). Every terminal transition is a guarded
// * compare-and-swap that succeeds once, so the caller already knows, exactly once, that it happened:
// * there is nothing to discover and so no scan job and no NOT_BEFORE floor. An inline producer can
// * only ever see transitions from after it was deployed.
// *
// * 🔴 A NOTIFICATION NEVER FAILS THE IMPORT. Every method here is called after the statement that
// * made the transition has committed, returns nothing, and turns every failure into a log line and
// * the `error` outcome of pulse_data_import_notifications_total. The import is already where it is.

// notifyTimeout bounds one candidate: two reads and one produce. The produce spools to the outbox
// on a transient Iris failure, so this bounds the wait, not the delivery.
const notifyTimeout = 15 * time.Second

// ProduceFunc is the chokepoint's shape (database.Client.CreateAndFanoutEvent), so a test can see
// what would be handed to Iris without an Iris.
type ProduceFunc func(ctx context.Context, orgID string, typ notifications.NotificationType,
	payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) error

// Notifier is M13's producer. A nil *Notifier is valid and does nothing, which is what a Worker
// built without one (every test that is not about notifications) uses.
type Notifier struct {
	db *database.Client
	// flags carries the kill switches data-import-notify-disabled and the umbrella
	// customer-email-disabled (both fail closed). Every candidate asks them first; while either is
	// engaged, or before the rules have loaded, it is counted skipped_disabled and nothing is read or
	// sent. DATA_IMPORT_NOTIFY_MODE and its shadow mode are gone.
	flags features.Flags
	// frontendURL is FRONTEND_URL, so link_url is absolute: Iris puts it in the mail body as-is.
	frontendURL string
	produce     ProduceFunc
	now         func() time.Time
}

// NewNotifier returns the producer. flags carries its kill switches and is required; frontendURL
// is cfg.FrontendURL.
func NewNotifier(db *database.Client, flags features.Flags, frontendURL string) *Notifier {
	if flags == nil {
		// * A producer that sends and cannot be stopped is worse than a server that does not start.
		panic("dataimport: NewNotifier needs the feature flags that carry " + features.DataImportNotifyDisabled)
	}
	n := &Notifier{db: db, flags: flags, frontendURL: strings.TrimRight(frontendURL, "/"), now: time.Now}
	n.produce = func(ctx context.Context, orgID string, typ notifications.NotificationType,
		payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) error {
		_, _, err := db.CreateAndFanoutEvent(ctx, orgID, typ, payload, linkURL, linkLabelKey, opts)
		return err
	}
	return n
}

// ── M13-d: when each fires ───────────────────────────────────────────────────

// completedFires is M13-d's completion rows: a pull import's completion fires, an upload's does
// not (Q-M13-2: its own done screen is the receipt, and the tab is open by construction).
func completedFires(kind string) bool {
	return !sourceid.IsUploadKind(kind)
}

// stoppedFires is M13-d's stop rows: exactly the five causes C2 ships copy for, which is also the
// closed enum of Iris's pulse.site_import_stopped.v1 `code`. Everything else sends nothing:
// `expired` (Q-M13-3), `quota_waiting` (not a stop; it carries on by itself), a customer's cancel,
// delete or reset (an empty code), and any other §3.8 code an adapter might end an import with.
// A soft-deleted site's reconnect_required is refused later, once the site has been read.
func stoppedFires(code string) bool {
	switch code {
	case CodeUploadAbandoned, CodeReconnectRequired, CodeSourceUnavailable, CodeConnectorErased, CodeUserMetricsDisabled:
		return true
	}
	return false
}

// ── M13-e: dedup keys ────────────────────────────────────────────────────────

// CompletedDedupKey is once per import. Nothing time-varying: Iris's uq_events_dedup makes a
// retried produce harmless.
//
// ⚠️ PERMANENT. Changing how a key is spelled re-sends it to everybody who already had it.
func CompletedDedupKey(importID string) string {
	return "site_import_completed:" + importID
}

// StoppedDedupKey is once per import and cause. A revived upload that is abandoned again is not
// told twice, which is the point of leaving the time out of it.
//
// ⚠️ PERMANENT, like CompletedDedupKey.
func StoppedDedupKey(importID, code string) string {
	return "site_import_stopped:" + importID + ":" + code
}

// ── The producer ─────────────────────────────────────────────────────────────

// Completed is called after an import's completion has committed. It sends for a pull import only.
func (n *Notifier) Completed(ctx context.Context, imp *database.DataImport) {
	if n == nil || imp == nil || !completedFires(imp.Kind) {
		return
	}
	typ := notifications.SiteImportCompleted
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyTimeout)
	defer cancel()
	if imp.RangeStart == nil || imp.RangeEnd == nil {
		// * The schema requires both. A completed import always has a plan, so this is a bug upstream;
		// * say so rather than send a card with invented days.
		n.count(typ, "error")
		slog.Error("data import notification: a completed import has no range", "component", "dataimport",
			"import_id", imp.ID, "type", typ)
		return
	}
	n.send(ctx, imp, typ, CompletedDedupKey(imp.ID), "", func(site *database.DataImportNoticeSite) any {
		return notifications.SiteImportCompletedPayload{
			Domain:     site.Domain,
			Source:     imp.Source,
			SourceName: sourceid.DisplayName(imp.Source),
			RangeStart: imp.RangeStart.Format(time.DateOnly),
			RangeEnd:   imp.RangeEnd.Format(time.DateOnly),
		}
	})
}

// Stopped is called after an import has been failed with `code` and that has committed. It sends
// only for M13-d's five causes, and never for a soft-deleted site.
//
// imp is the row as the caller held it; for upload_abandoned its cursor is where the upload stopped
// (the sweep's guarded fail refuses a row a batch has moved since).
func (n *Notifier) Stopped(ctx context.Context, imp *database.DataImport, code string) {
	if n == nil || imp == nil || !stoppedFires(code) {
		return
	}
	typ := notifications.SiteImportStopped
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyTimeout)
	defer cancel()

	var part, parts *int
	if code == CodeUploadAbandoned {
		p, ps, err := uploadPart(imp)
		if err != nil {
			n.count(typ, "error")
			slog.Error("data import notification: cannot say where the upload stopped", "component", "dataimport",
				"import_id", imp.ID, "type", typ, "error", err)
			return
		}
		part, parts = &p, &ps
	}
	stoppedAt := n.now()
	if code == CodeUploadAbandoned {
		// * An upload stops when its last batch lands, not when the sweep notices a day later: the
		// * same instant the Import tab's own stopped sentence dates (pulse lib/import/messages.ts).
		stoppedAt = uploadStoppedAt(imp, stoppedAt)
	}
	n.send(ctx, imp, typ, StoppedDedupKey(imp.ID, code), code, func(site *database.DataImportNoticeSite) any {
		return notifications.SiteImportStoppedPayload{
			Domain:     site.Domain,
			Source:     imp.Source,
			SourceName: sourceid.DisplayName(imp.Source),
			Code:       code,
			StoppedOn:  stoppedAt.In(siteLocation(site.Timezone)).Format(time.DateOnly),
			Part:       part,
			Parts:      parts,
		}
	})
}

// StoppedByErasure notifies about each import an erasure just failed with connector_erased
// (SeverDataImportConnector's second result), after that erasure has committed. Each row is read
// again, so its starter is who they are NOW: nobody, when the erased person also started it.
func (n *Notifier) StoppedByErasure(ctx context.Context, importIDs []string) {
	if n == nil {
		return
	}
	for _, id := range importIDs {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyTimeout)
		imp, err := n.db.GetDataImport(readCtx, id)
		cancel()
		if err != nil || imp == nil {
			n.count(notifications.SiteImportStopped, "error")
			slog.Error("data import notification: cannot read an import the erasure stopped", "component", "dataimport",
				"import_id", id, "error", err)
			continue
		}
		n.Stopped(ctx, imp, CodeConnectorErased)
	}
}

// send asks the kill switches, then resolves the site and the audience and produces. It is the one
// place a candidate is counted, once, with the outcome decided about it.
func (n *Notifier) send(ctx context.Context, imp *database.DataImport, typ notifications.NotificationType,
	dedupKey, code string, payloadFor func(*database.DataImportNoticeSite) any) {
	log := slog.With("component", "dataimport", "import_id", imp.ID, "site_id", imp.SiteID,
		"source", imp.Source, "type", typ, "code", code, "dedup_key", dedupKey)

	// * First, before anything is read: an engaged switch (or rules not yet known) sends nothing. A
	// * notification is decided at the transition, so one stopped here is not sent later either, which
	// * is what stopping these emails means.
	if ok, engaged := features.MaySend(n.flags, features.DataImportNotifyDisabled); !ok {
		n.count(typ, "skipped_disabled")
		log.Info("data import notification skipped: a kill switch is engaged or not yet known", "switch", engaged)
		return
	}

	if imp.OrganizationID == nil {
		n.count(typ, "error")
		log.Error("data import notification: the import's site has no organization")
		return
	}
	site, err := n.db.GetDataImportNoticeSite(ctx, imp.SiteID)
	if err != nil || site == nil {
		n.count(typ, "error")
		log.Error("data import notification: cannot read the site", "error", err)
		return
	}
	if site.Deleted {
		// * M13-d: a soft-deleted site's reconnect_required was written by the delete itself, the
		// * deleter already knows, and "connect again" would be false. The Import tab the link opens
		// * is gone with the site, so no other cause is worth a message about it either.
		n.count(typ, "site_deleted")
		log.Info("data import notification: the site is deleted; nothing sent")
		return
	}

	recipients, fallback, err := n.audience(ctx, imp)
	if err != nil {
		n.count(typ, "error")
		log.Error("data import notification: cannot resolve the audience", "error", err)
		return
	}
	if len(recipients) == 0 {
		// * 🔴 NEVER produce with no recipients: the chokepoint reads an empty list as "fan out to the
		// * whole organization", which is the opposite of M13-f.
		n.count(typ, "no_audience")
		log.Warn("data import notification: nobody to tell (the starter is gone and no member holds integrations.manage)")
		return
	}

	payload, err := json.Marshal(payloadFor(site))
	if err != nil {
		n.count(typ, "error")
		log.Error("data import notification: cannot encode the payload", "error", err)
		return
	}
	link := n.ImportTabURL(imp.SiteID)

	subjects := make([]messaging.Subject, len(recipients))
	for i, r := range recipients {
		subjects[i] = messaging.Subject{SubjectType: "ciphera_user", SubjectRef: r}
	}
	label := "view_import"
	if err := n.produce(ctx, *imp.OrganizationID, typ, payload, &link, &label,
		messaging.ProduceOpts{DedupKey: dedupKey, SiteID: &imp.SiteID, Recipients: subjects}); err != nil {
		n.count(typ, "error")
		log.Error("data import notification: the produce was refused", "error", err)
		return
	}
	n.count(typ, "produced")
	log.Info("data import notification produced", "recipients", len(recipients), "starter_fallback", fallback)
}

// audience is M13-f: the person who started the import, while they can still act on the site's
// import; otherwise every live member whose role grants integrations.manage on the site. Reports
// whether it fell back.
//
// 🔑 THE STARTER MUST STILL BE ONE OF THOSE MEMBERS. Erasure NULLs started_by_user_id, but a
// starter can also leave the workspace, or lose the permission, without being erased; addressing
// them then would tell someone outside the site about it, or ask someone to act who cannot.
func (n *Notifier) audience(ctx context.Context, imp *database.DataImport) ([]string, bool, error) {
	managers, err := n.db.ListSiteMembersWithPermission(ctx, *imp.OrganizationID, imp.SiteID,
		string(permissions.IntegrationsManage))
	if err != nil {
		return nil, false, err
	}
	if imp.StartedByUserID != nil {
		for _, m := range managers {
			if strings.EqualFold(m, *imp.StartedByUserID) {
				return []string{m}, false, nil
			}
		}
	}
	return managers, true, nil
}

// ImportTabURL is M13-h's link: the site's Import tab (M11), absolute because Iris writes it into
// the mail body verbatim. /sites/:id/settings is the frontend's per-site settings entry: it makes
// the site active and routes ?tab= to /settings/site/<tab>.
func (n *Notifier) ImportTabURL(siteID string) string {
	return fmt.Sprintf("%s/sites/%s/settings?tab=import", n.frontendURL, siteID)
}

func (n *Notifier) count(typ notifications.NotificationType, outcome string) {
	metrics.DataImportNotifications.WithLabelValues(string(typ), outcome).Inc()
}

// uploadPart is where an abandoned upload stopped, counted the way the Import tab counts it: the
// 1-based STEP it reached and the steps its plan has. The tab reads only the status object, which
// carries steps_total and cursor.step and no per-step batch counts, so counting batches here would
// make the email and the tab name different numbers for the same upload. Clamped to [1, parts] so a
// card never says "part 0" or "part 39 of 38".
func uploadPart(imp *database.DataImport) (part, parts int, err error) {
	parts = len(imp.Plan)
	if parts == 0 {
		return 0, 0, fmt.Errorf("the plan has no steps")
	}
	return min(max(imp.CursorStep+1, 1), parts), parts, nil
}

// uploadStoppedAt is the last instant the upload moved: progressed_at, else started_at, else when
// it was created.
func uploadStoppedAt(imp *database.DataImport, fallback time.Time) time.Time {
	switch {
	case imp.ProgressedAt != nil:
		return *imp.ProgressedAt
	case imp.StartedAt != nil:
		return *imp.StartedAt
	case !imp.CreatedAt.IsZero():
		return imp.CreatedAt
	}
	return fallback
}

// siteLocation is the site's calendar; UTC when it has none this process can load (migration 114
// made UTC the column's default).
func siteLocation(tz string) *time.Location {
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}
