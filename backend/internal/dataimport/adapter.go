// Package dataimport is the shared core of importing history from another analytics tool
// (PULSE-83; design an internal note §3.3, §3.12).
//
// The worker, the cursor, pacing, credential handling and provenance live here and are shared.
// A source adapter (GA4, Plausible, Umami, Fathom, Simple Analytics, Matomo — none yet, M1 is
// the core) only TRANSLATES: it plans a range into steps and maps each page of the source's
// rows onto the four imported_* tables.
package dataimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// Kind is how an adapter reaches its source (§3.12, split by D6's two upload shapes). The values are
// data_imports.kind's, spelled once in sourceid next to the ids (migration 197).
type Kind string

const (
	// KindOAuth holds a refresh token while the import is live (GA4).
	KindOAuth Kind = sourceid.KindOAuth
	// KindAPIKey holds a pasted key, and a customer base URL through internal/safehttp only (Matomo).
	KindAPIKey Kind = sourceid.KindAPIKey
	// KindUploadAggregate maps a per-day aggregate file row to row (Plausible, Fathom). The
	// customer's browser parses the file and pushes batches (D9): the worker never steps one, and no
	// upload source is registered in the pull-adapter Registry.
	KindUploadAggregate Kind = sourceid.KindUploadAggregate
	// KindUploadRaw folds per-pageview rows into per-day aggregates during the streaming parse
	// (Umami, Simple Analytics). Raw rows are never written anywhere; pushed like KindUploadAggregate.
	KindUploadRaw Kind = sourceid.KindUploadRaw
)

// holdsCredential reports whether imports of this kind carry a credential the worker needs.
func (k Kind) holdsCredential() bool {
	return k == KindOAuth || k == KindAPIKey
}

// Error codes the UI maps to a sentence (design §3.8). Stable: add, never rename.
const (
	CodeDenied              = "denied"
	CodeNoRefreshToken      = "no_refresh_token"
	CodeNoProperties        = "no_properties"
	CodeNoWebStream         = "no_web_stream"
	CodeNoDataInRange       = "no_data_in_range"
	CodeReconnectRequired   = database.DataImportErrReconnectRequired
	CodeUserMetricsDisabled = "user_metrics_disabled"
	CodeQuotaWaiting        = "quota_waiting"
	CodeSourceUnavailable   = "source_unavailable"
	CodeConnectorErased     = database.DataImportErrConnectorErased
	CodeExpired             = database.DataImportErrExpired
	CodeNativeOverlap       = "native_overlap"
	// CodeUploadAbandoned: no batch of an upload arrived for DataImportUploadAbandonAfter. Its rows
	// are kept (partial), and the next accepted batch revives it (design §3.12b M2-h, M2-j).
	CodeUploadAbandoned = database.DataImportErrUploadAbandoned
)

// Audit actions (design §3.9), all written with resource_type "integration" and the source in
// the payload. 🔴 The source account's address is NEVER in a payload: it came from the
// source's API (Google Limited Use), and Warden operators can read the audit log.
const (
	AuditConnected   = "data_import_connected"
	AuditReconnected = "data_import_reconnected"
	AuditStarted     = "data_import_started"
	AuditCompleted   = "data_import_completed"
	AuditFailed      = "data_import_failed"
	AuditCancelled   = "data_import_cancelled"
	AuditExpired     = "data_import_expired"

	// AuditResourceType is the resource_type every import audit row carries.
	AuditResourceType = "integration"
)

// Step is one entry of an import's plan: a report over a chunk of the source's calendar.
//
// 🔑 Start and End are the one part of a step the database reads (the JSON keys "start" and
// "end"): StoreDataImportPlan and SplitDataImportStep validate them, and a failed import's
// visible history is bounded by the earliest Start among the steps it had not finished. Rename
// either tag and a failure stops showing any partial history.
type Step struct {
	// Report names the report shape (e.g. "daily", "pages"); flags are recorded under it.
	Report string `json:"report"`
	// Start and End are inclusive days on the source's calendar (YYYY-MM-DD).
	Start string `json:"start"`
	End   string `json:"end"`
	// Params is adapter-specific and opaque to the core.
	Params json.RawMessage `json:"params,omitempty"`
}

// Job is what an adapter is told about the import it serves.
type Job struct {
	ImportID       string
	SiteID         string
	PropertyID     string
	SourceTimezone string
	Options        json.RawMessage
	// Flags is the import's data_imports.flags as stored: an adapter reads what the confirm step
	// recorded there (flags.event_map, PULSE-120 M12), never what a step raised.
	Flags json.RawMessage
	// Credential is decrypted, for KindOAuth and KindAPIKey only. 🔴 Never log it, and never
	// put it (or a response that echoes it) in an error: the worker logs adapter errors.
	Credential []byte
}

// PlanRequest is what the confirm step knows when it asks an adapter for a plan.
type PlanRequest struct {
	Job Job
	// HistoryFloor is the earliest day the site's history window allows (ruling D3), or
	// "" when the site keeps everything.
	HistoryFloor string
	// NativeStartAt is the site's first native human pageview, nil when there is none. The plan
	// must end strictly before its day on the source's calendar; StoreDataImportPlan asserts it.
	NativeStartAt *time.Time
}

// Plan is an adapter's answer: the range it will import and the ordered steps covering it.
//
// 🔴 THE STEPS RUN IN CALENDAR ORDER: every step inside [RangeStart, RangeEnd], and no step
// starting before the one ahead of it (StoreDataImportPlan refuses a plan that breaks either).
// Order them chunk by chunk — every report of January, then every report of February — never
// report by report. A failed import keeps its rows visible, labelled partial, through the last
// day NO unfinished step covers (sites.import_through; database.setPartialImportThrough), so a
// month-major plan that fails in May still shows January to April, while a report-major plan
// that fails anywhere shows nothing at all. Correctness never depends on the order — a day some
// unfinished step still covers is never claimed — but usefulness does.
type Plan struct {
	SourceTimezone string
	RangeStart     string
	RangeEnd       string
	Steps          []Step
	// HistoryClipped: the source holds data before RangeStart that the site's history window (D3) keeps
	// out — the confirm screen's history-window sentence. Only an adapter that can tell sets it.
	HistoryClipped bool
}

// StepResult is one page of a step.
type StepResult struct {
	// Rows are already mapped onto the four imported_* tables.
	Rows database.ImportedRows
	// Returned is how many SOURCE rows the page consumed at the offset it was fetched at; the
	// next page starts at offset+Returned. It must be positive unless Exhausted.
	Returned int64
	// Exhausted means the step has nothing past this page.
	Exhausted bool
	// Split, when non-empty, replaces the step with these smaller ones and discards this page:
	// the source sampled the chunk (§3.3). Decide it on the FIRST page — rows already stored
	// from earlier pages of the step stay until the smaller steps rewrite their keys. The
	// replacements must lie inside the step's window, in calendar order.
	Split []Step
	// Flags raised for this page's report (sampled, other_row, thresholded). Sticky.
	Flags map[string]bool
	// Credential, when non-nil, is a refreshed or rotated credential for the worker to seal
	// and store in place of the old one.
	Credential []byte
}

// Adapter translates one source. Implementations live in internal/dataimport/source/<name>.
//
// ⚠️ Rows are upserted on their primary keys, so a replayed page is idempotent — which means a
// LATER page carrying a key an earlier page of the same step already wrote REPLACES it. Keys
// that repeat inside one page are summed; an adapter whose mapping folds source values into
// one Pulse key across pages must fold them itself (fetch the step whole, or order the report
// so a key never straddles a page).
type Adapter interface {
	// Source is the value stored in data_imports.source ("ga4", …).
	Source() string
	Kind() Kind
	// Plan turns a confirmed property into a range and ordered steps.
	Plan(ctx context.Context, req PlanRequest) (*Plan, error)
	// FetchStep fetches one page of a step at offset and maps it. Return Wait(...) to pause on a
	// quota, Terminal(code, err) when only the customer can fix it; any other error is
	// transient and retried with backoff.
	FetchStep(ctx context.Context, job Job, step Step, offset int64) (*StepResult, error)
	// Revoke invalidates a credential at the source, where the source supports it. It is called
	// from the revocation queue, at least once and possibly more (a worker that dies after the
	// source answered retries), so it must be idempotent: a credential the source already
	// considers dead — revoked before, expired, rejected with invalid_grant — is success, nil.
	// Return Terminal(...) when retrying can never help and the grant may still be live (it is
	// given up and alerted on); any other error is retried with backoff for about five hours.
	Revoke(ctx context.Context, credential []byte) error
}

// WaitError pauses an import until Until without counting a failure: a 429, a quota under its
// floor, the daily quota spent (§3.3 pacing).
type WaitError struct {
	Until  time.Time
	Reason string
}

func (e *WaitError) Error() string {
	return fmt.Sprintf("source asked to wait until %s: %s", e.Until.UTC().Format(time.RFC3339), e.Reason)
}

// Wait returns a *WaitError.
func Wait(until time.Time, reason string) error {
	return &WaitError{Until: until, Reason: reason}
}

// TerminalError stops an import until the customer acts. Code is one of the §3.8 codes.
type TerminalError struct {
	Code string
	Err  error
}

func (e *TerminalError) Error() string {
	if e.Err == nil {
		return e.Code
	}
	return e.Code + ": " + e.Err.Error()
}

func (e *TerminalError) Unwrap() error { return e.Err }

// Terminal returns a *TerminalError.
func Terminal(code string, err error) error {
	return &TerminalError{Code: code, Err: err}
}

// EncodeSteps turns a plan's steps into the opaque form data_imports.plan_json stores.
func EncodeSteps(steps []Step) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(steps))
	for i, s := range steps {
		b, err := json.Marshal(s)
		if err != nil {
			return nil, fmt.Errorf("encode step %d: %w", i, err)
		}
		out[i] = b
	}
	return out, nil
}

// DecodeSteps is EncodeSteps' inverse.
func DecodeSteps(raw []json.RawMessage) ([]Step, error) {
	out := make([]Step, len(raw))
	for i, r := range raw {
		if err := json.Unmarshal(r, &out[i]); err != nil {
			return nil, fmt.Errorf("decode step %d: %w", i, err)
		}
	}
	return out, nil
}

// Record turns an adapter's plan into what StoreDataImportPlan stores.
func (p *Plan) Record(job Job, propertyName string, nativeStartAt *time.Time) (database.DataImportPlan, error) {
	if p == nil || len(p.Steps) == 0 {
		return database.DataImportPlan{}, errors.New("an import plan needs at least one step")
	}
	steps, err := EncodeSteps(p.Steps)
	if err != nil {
		return database.DataImportPlan{}, err
	}
	return database.DataImportPlan{
		PropertyID:     job.PropertyID,
		PropertyName:   propertyName,
		SourceTimezone: p.SourceTimezone,
		SourceOptions:  job.Options,
		RangeStart:     p.RangeStart,
		RangeEnd:       p.RangeEnd,
		NativeStartAt:  nativeStartAt,
		Steps:          steps,
	}, nil
}
