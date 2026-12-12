package dataimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * The connect side of a pull import (design §3.3 steps 1–4; PULSE-117, M10): a credential is
// * checked against its source, the customer picks the property it should import, and confirming it
// * plans the import. The optional interfaces below are what a pull adapter implements for that; the
// * Pull service is how the member routes reach them WITHOUT the credential ever leaving this
// * package (openCredential stays unexported: the worker, the revoker and Pull are its only callers).

// Property is one thing a connected credential can import from — a Matomo site, a GA4 property.
type Property struct {
	// ID is what data_imports.source_property_id stores (a Matomo idsite, "1").
	ID string
	// Name is the source's own name for it, shown in the picker and stored as source_property_name.
	Name string
	// URL is the address the source knows it by, for the picker and the hostname pre-selection.
	URL string
	// Timezone is the source's calendar for it (IANA), which its per-day numbers are bucketed in.
	Timezone string
	// Streams are the property's data streams an import may read (a GA4 property's WEB streams), which
	// the server resolves the property by and the confirm step chooses among; nil for a source with no
	// such notion.
	Streams []PropertyStream
}

// PropertyResolver is implemented by a pull adapter whose property the SERVER chooses (GA4, ruling
// 29-09-2026, replacing M5-c's picker): from what the credential can see and the Pulse site's domain,
// exactly one property, or a *TerminalError naming why none can be chosen. When an adapter implements
// it, every step that names a property (confirm, the previews) re-resolves it and refuses any other
// (CodePropertyMismatch): the client never chooses, it can only repeat the server's choice (D9).
type PropertyResolver interface {
	ResolveProperty(props []Property, siteDomain string) (*Property, error)
}

// CodePropertyMismatch: a step named a property other than the one the server resolves for the site.
const CodePropertyMismatch = "property_mismatch"

// PropertyStream is one data stream of a property (GA4's web stream: its numeric id, its name, and the
// address it measures).
type PropertyStream struct {
	ID   string
	Name string
	URL  string
}

// SelectionApplier is implemented by a pull adapter whose confirm step carries a choice beyond the
// property — GA4's streams and hostnames (M5-d). ApplySelection validates the choice against the
// property as the stored credential sees it NOW and against the site's stored domain, and returns the
// import's source options with it merged in; they are what the planner reads and what
// data_imports.source_options stores. An invalid choice is a *TerminalError naming it.
type SelectionApplier interface {
	ApplySelection(job Job, prop Property, siteDomain string, selection json.RawMessage) (json.RawMessage, error)
}

// HostnameShare is one hostname a property measured over a range, with its pageviews.
type HostnameShare struct {
	Host      string
	Pageviews int64
}

// HostnameReport is a property's hostnames over a range, most viewed first, and the pageviews of every
// hostname together (the share's denominator, which includes hostnames past the list's cap).
type HostnameReport struct {
	Hosts []HostnameShare
	Total int64
}

// HostnameLister is implemented by a pull adapter whose property can span hostnames the customer
// chooses among (GA4, M5-d): from and through are the plan's range, on the source's calendar.
type HostnameLister interface {
	ListHostnames(ctx context.Context, job Job, from, through string) (*HostnameReport, error)
}

// PropertyLister is implemented by a pull adapter whose connect ends with the customer choosing a
// property. job carries the decrypted credential and the import's source options.
type PropertyLister interface {
	ListProperties(ctx context.Context, job Job) ([]Property, error)
}

// KeyConnection is what a pasted key reached: the non-secret facts the import keeps (its
// source_options, e.g. the customer's base URL) and the properties the key can see, at least one.
type KeyConnection struct {
	Options    json.RawMessage
	Properties []Property
}

// KeyConnector is implemented by a KindAPIKey adapter: it checks a pasted key against the customer's
// own server BEFORE anything is stored, so every failure is shown on the connect form. It returns a
// *TerminalError naming what the customer must fix, or a KeyConnection. The key is never logged and
// never put in an error.
type KeyConnector interface {
	Connect(ctx context.Context, baseURL string, key []byte) (*KeyConnection, error)
}

// SourceDetail is a source's own message, carried inside a *TerminalError for the customer's
// "Details" disclosure — never as the sentence itself (design §3.10a). An adapter wraps a message in
// it only once it has cleaned it and knows it can name no secret (Matomo's own 401 text, M10-b).
type SourceDetail struct {
	Text string
}

func (d *SourceDetail) Error() string { return d.Text }

// DetailOf is the SourceDetail err carries, or "".
func DetailOf(err error) string {
	var d *SourceDetail
	if errors.As(err, &d) {
		return d.Text
	}
	return ""
}

// ErrUnknownProperty is a confirm naming a property the credential cannot see.
var ErrUnknownProperty = errors.New("the credential cannot see that property")

// ErrNotAPullImport is an import whose source has no pull adapter here, or one that cannot list
// properties: nothing to confirm.
var ErrNotAPullImport = errors.New("the import's source has no pull adapter that lists properties")

// ErrSelectionUnsupported is a confirm carrying a selection (streams, hostnames) for a source whose
// adapter takes none.
var ErrSelectionUnsupported = errors.New("the import's source takes no selection beyond the property")

// Pull is the member routes' way into a connected pull import: list what its credential can see,
// and confirm one property, which plans the import. It opens the credential itself.
type Pull struct {
	db       *database.Client
	key      string
	registry *Registry
	now      func() time.Time
}

// NewPull returns the service. encryptionKey is ENCRYPTION_KEY.
func NewPull(db *database.Client, encryptionKey string, registry *Registry) *Pull {
	return &Pull{db: db, key: encryptionKey, registry: registry, now: time.Now}
}

// lister resolves an import's adapter as a PropertyLister.
func (p *Pull) lister(imp *database.DataImport) (Adapter, PropertyLister, error) {
	a, ok := p.registry.Get(imp.Source)
	if !ok {
		return nil, nil, ErrNotAPullImport
	}
	l, ok := a.(PropertyLister)
	if !ok || !a.Kind().holdsCredential() {
		return nil, nil, ErrNotAPullImport
	}
	return a, l, nil
}

// job is the Job an import's credential and options make, opened here.
func (p *Pull) job(imp *database.DataImport) (Job, error) {
	if len(imp.EncryptedCredential) == 0 {
		return Job{}, Terminal(CodeReconnectRequired, errors.New("no credential stored"))
	}
	credential, err := openCredential(p.key, imp.EncryptedCredential)
	if err != nil {
		// * The worker's rule: a credential that does not decrypt can only be replaced.
		return Job{}, Terminal(CodeReconnectRequired, err)
	}
	job := Job{ImportID: imp.ID, SiteID: imp.SiteID, Options: imp.SourceOptions, Flags: imp.Flags, Credential: credential}
	if imp.SourcePropertyID != nil {
		job.PropertyID = *imp.SourcePropertyID
	}
	if imp.SourceTimezone != nil {
		job.SourceTimezone = *imp.SourceTimezone
	}
	return job, nil
}

// Properties lists what an import's credential can see now.
func (p *Pull) Properties(ctx context.Context, imp *database.DataImport) ([]Property, error) {
	_, l, err := p.lister(imp)
	if err != nil {
		return nil, err
	}
	job, err := p.job(imp)
	if err != nil {
		return nil, err
	}
	return l.ListProperties(ctx, job)
}

// EventCount is one source event a property counted over a plan's range: its name as the import
// will key it (the source's label, cleaned) and how many times it fired.
type EventCount struct {
	SourceName string
	Count      int64
}

// EventLister is implemented by a pull adapter whose source reports events by name (PULSE-120 M12,
// §3.12m12b.5): the customer maps them on the confirm step, so the names are fetched before the
// import is planned. from and through are the plan's range, on the source's calendar. The order and
// length are the adapter's; Pull.EventsPreview sorts and caps them.
type EventLister interface {
	ListEventNames(ctx context.Context, job Job, from, through string) ([]EventCount, error)
}

// MaxPreviewEvents is the most source events a preview returns (§3.12m12b.5): the event map's own
// bound (upload.MaxEventMapEntries), so a whole preview always fits a map.
const MaxPreviewEvents = 10000

// plannedProperty is what confirming (or previewing) a property resolves: the adapter, the job for the
// property, the property, the plan and the native instant it was made against.
type plannedProperty struct {
	adapter  Adapter
	job      Job
	prop     *Property
	plan     *Plan
	nativeAt *time.Time
}

// planFor is Confirm's and EventsPreview's shared first half: the property looked up again with the
// stored credential — never taken from the request — and planned inside the site's history window
// and before its first counted pageview. Nothing is stored.
//
// selection is the confirm step's choice beyond the property (SelectionApplier), nil for none. A
// property the adapter marks Unavailable is refused here with its own code, before anything is planned.
func (p *Pull) planFor(ctx context.Context, imp *database.DataImport, site *database.Site, propertyID string, selection json.RawMessage) (*plannedProperty, error) {
	a, l, err := p.lister(imp)
	if err != nil {
		return nil, err
	}
	if imp.Status != database.DataImportAwaitingProperty {
		return nil, database.ErrDataImportStale
	}
	job, err := p.job(imp)
	if err != nil {
		return nil, err
	}
	props, err := l.ListProperties(ctx, job)
	if err != nil {
		return nil, err
	}
	var prop *Property
	for i := range props {
		if props[i].ID == propertyID {
			prop = &props[i]
			break
		}
	}
	if prop == nil {
		return nil, ErrUnknownProperty
	}
	if r, ok := a.(PropertyResolver); ok {
		resolved, err := r.ResolveProperty(props, site.Domain)
		if err != nil {
			return nil, err
		}
		if resolved.ID != prop.ID {
			return nil, Terminal(CodePropertyMismatch, errors.New("the property is not the one the server resolves for the site"))
		}
	}
	job.PropertyID, job.SourceTimezone = prop.ID, prop.Timezone
	if selection != nil {
		sa, ok := a.(SelectionApplier)
		if !ok {
			return nil, ErrSelectionUnsupported
		}
		options, err := sa.ApplySelection(job, *prop, site.Domain, selection)
		if err != nil {
			return nil, err
		}
		job.Options = options
	}

	nativeAt, err := p.db.FirstCountedPageviewAt(ctx, site.ID)
	if err != nil {
		return nil, fmt.Errorf("confirm: first counted pageview: %w", err)
	}
	plan, err := a.Plan(ctx, PlanRequest{
		Job:           job,
		HistoryFloor:  database.RetentionFloorDay(site, p.now()),
		NativeStartAt: nativeAt,
	})
	if err != nil {
		return nil, err
	}
	return &plannedProperty{adapter: a, job: job, prop: prop, plan: plan, nativeAt: nativeAt}, nil
}

// EventsPreview lists the source events a property counted over the range confirming it would plan
// (§3.12m12b.5), most counted first (then by name), at most MaxPreviewEvents: what the confirm step's
// mapping lists. It runs Confirm's guards and planner, so it fails exactly as Confirm would, and it
// stores nothing. ErrNotAPullImport when the source reports no events by name.
func (p *Pull) EventsPreview(ctx context.Context, imp *database.DataImport, site *database.Site, propertyID string) ([]EventCount, error) {
	if a, ok := p.registry.Get(imp.Source); !ok {
		return nil, ErrNotAPullImport
	} else if _, ok := a.(EventLister); !ok {
		return nil, ErrNotAPullImport
	}
	pl, err := p.planFor(ctx, imp, site, propertyID, nil)
	if err != nil {
		return nil, err
	}
	events, err := pl.adapter.(EventLister).ListEventNames(ctx, pl.job, pl.plan.RangeStart, pl.plan.RangeEnd)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].Count != events[j].Count {
			return events[i].Count > events[j].Count
		}
		return events[i].SourceName < events[j].SourceName
	})
	if len(events) > MaxPreviewEvents {
		events = events[:MaxPreviewEvents]
	}
	if events == nil {
		events = []EventCount{}
	}
	return events, nil
}

// Confirm fixes the property of an import awaiting one and plans it (design §3.3 "Planning"): the
// property is looked up again with the stored credential — never taken from the request — the
// adapter plans the range inside the site's history window and before its first counted pageview,
// and StoreDataImportPlan stores the plan and moves the import to pending, asserting the plan
// contract and the no-overlap invariant again. eventMap is the validated event map to store as
// flags.event_map (PULSE-120 M12), nil for an import that reads no events. Returns the planned
// import and the property.
//
// Errors: ErrNotAPullImport; ErrUnknownProperty; an adapter's *TerminalError (no_data_in_range,
// reconnect_required, …); database.ErrDataImportStale when the import is no longer awaiting a
// property (confirmed meanwhile, expired, cancelled); database.ErrDataImportNativeOverlap and
// ErrDataImportInvalidPlan from the store's assertions; any other error is the source being
// unreachable or a bug.
func (p *Pull) Confirm(ctx context.Context, imp *database.DataImport, site *database.Site, propertyID string, eventMap json.RawMessage) (*database.DataImport, *Property, error) {
	return p.ConfirmSelected(ctx, imp, site, propertyID, eventMap, nil)
}

// ConfirmSelected is Confirm with the confirm step's selection beyond the property (GA4's streams and
// hostnames, M5-d), applied by the adapter's SelectionApplier before planning and stored with the
// import's source options. nil is Confirm. ErrSelectionUnsupported when the adapter takes none.
func (p *Pull) ConfirmSelected(ctx context.Context, imp *database.DataImport, site *database.Site, propertyID string,
	eventMap, selection json.RawMessage) (*database.DataImport, *Property, error) {
	pl, err := p.planFor(ctx, imp, site, propertyID, selection)
	if err != nil {
		return nil, nil, err
	}
	record, err := pl.plan.Record(pl.job, pl.prop.Name, pl.nativeAt)
	if err != nil {
		return nil, nil, err
	}
	record.EventMap = eventMap
	if err := p.db.StoreDataImportPlan(ctx, imp.ID, record); err != nil {
		return nil, nil, err
	}
	planned, err := p.db.GetSiteDataImportByID(ctx, imp.ID, site.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("confirm: reload: %w", err)
	}
	if planned == nil {
		return nil, nil, database.ErrDataImportStale
	}
	return planned, pl.prop, nil
}

// ResolveProperty is the property the server chooses for the site (PropertyResolver): what the import's
// credential can see now, resolved against the site's domain. ErrNotAPullImport when the source's
// adapter does not choose.
func (p *Pull) ResolveProperty(ctx context.Context, imp *database.DataImport, site *database.Site) (*Property, error) {
	a, l, err := p.lister(imp)
	if err != nil {
		return nil, err
	}
	r, ok := a.(PropertyResolver)
	if !ok {
		return nil, ErrNotAPullImport
	}
	if imp.Status != database.DataImportAwaitingProperty {
		return nil, database.ErrDataImportStale
	}
	job, err := p.job(imp)
	if err != nil {
		return nil, err
	}
	props, err := l.ListProperties(ctx, job)
	if err != nil {
		return nil, err
	}
	return r.ResolveProperty(props, site.Domain)
}

// PreviewTotals are a source's own figures over a planned range (the confirm screen's "In the
// property"): unique visitors, visits, pageviews and the events the import can bring.
type PreviewTotals struct {
	Visitors, Visits, Pageviews, Events int64
}

// PreviewTotaler is implemented by a pull adapter that can total a range before it is imported (GA4).
type PreviewTotaler interface {
	PreviewTotals(ctx context.Context, job Job, from, through string) (*PreviewTotals, error)
}

// PlanPreview is what confirming would plan, without storing it: the adapter's own Plan (the same code
// Confirm runs, so the two cannot disagree), the first counted pageview it was clipped against, and the
// source's totals over the range.
type PlanPreview struct {
	Plan          *Plan
	NativeStartAt *time.Time
	Totals        *PreviewTotals
}

// PlanPreview runs Confirm's guards and planner with the selection and totals the range (the confirm
// screen, before Start). It is READ-ONLY: nothing is stored and the import's state does not change.
// ErrNotAPullImport when the adapter cannot total a range.
func (p *Pull) PlanPreview(ctx context.Context, imp *database.DataImport, site *database.Site, propertyID string,
	selection json.RawMessage) (*PlanPreview, error) {
	if a, ok := p.registry.Get(imp.Source); !ok {
		return nil, ErrNotAPullImport
	} else if _, ok := a.(PreviewTotaler); !ok {
		return nil, ErrNotAPullImport
	}
	pl, err := p.planFor(ctx, imp, site, propertyID, selection)
	if err != nil {
		return nil, err
	}
	totals, err := pl.adapter.(PreviewTotaler).PreviewTotals(ctx, pl.job, pl.plan.RangeStart, pl.plan.RangeEnd)
	if err != nil {
		return nil, err
	}
	return &PlanPreview{Plan: pl.plan, NativeStartAt: pl.nativeAt, Totals: totals}, nil
}

// Hostnames lists the hostnames a property measured over the range confirming it would plan (M5-d):
// Confirm's guards and planner, then the adapter's HostnameLister. Nothing is stored.
// ErrNotAPullImport when the source has no hostnames to choose among.
func (p *Pull) Hostnames(ctx context.Context, imp *database.DataImport, site *database.Site, propertyID string) (*HostnameReport, error) {
	if a, ok := p.registry.Get(imp.Source); !ok {
		return nil, ErrNotAPullImport
	} else if _, ok := a.(HostnameLister); !ok {
		return nil, ErrNotAPullImport
	}
	pl, err := p.planFor(ctx, imp, site, propertyID, nil)
	if err != nil {
		return nil, err
	}
	return pl.adapter.(HostnameLister).ListHostnames(ctx, pl.job, pl.plan.RangeStart, pl.plan.RangeEnd)
}
