package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// Analytics import: the shared core's data layer (migration 195, PULSE-83 M1).
// Design: an internal note §3.2–§3.3.
//
// 🔑 IMPORTED DATA IS A DIFFERENT INSTRUMENT, STORED APART. Nothing here writes `events`,
// `daily_stats`, `first_event_at` or `last_event_at`, and nothing that watches live traffic
// reads these tables.
//
// 🔑 THE CURSOR IS PERSISTED IN THE SAME TRANSACTION AS THE ROWS IT COVERS
// (ApplyDataImportStep), so a pod restart, a quota pause or a reconnect resumes and never
// restarts or wipes. Every mutation the worker makes is guarded on the state it read, so a
// cancel, an erasure or a second worker that raced it turns the late write into
// ErrDataImportStale instead of a resurrection.
//
// 🔑 NOTHING HERE REVOKES, AND NOTHING HERE CAN FORGET A CREDENTIAL UNREVOKED. Setting
// encrypted_credential to NULL, or deleting a row that holds one, queues the old value in
// data_import_revocations in the same transaction (migration 195's two triggers), and the worker
// revokes it from there. A statement in this file only ever NULLs; it never hands a credential
// back for its caller to revoke from memory, because a process killed between that commit and
// that revoke left a live grant nothing could find again.

// Data import statuses (migration 195's CHECK):
//
//	awaiting_property → pending → running ⇄ waiting → completed | failed
//
// and any of them → cancelled, which is how an import is deleted.
const (
	DataImportAwaitingProperty = "awaiting_property"
	DataImportPending          = "pending"
	DataImportRunning          = "running"
	DataImportWaiting          = "waiting"
	DataImportCompleted        = "completed"
	DataImportFailed           = "failed"
	DataImportCancelled        = "cancelled"
)

// The three error codes a statement in this package writes by itself. The rest of the
// vocabulary the UI maps to words (design §3.8) is internal/dataimport's, and reaches here as an
// argument.
const (
	DataImportErrConnectorErased = "connector_erased"
	DataImportErrExpired         = "expired"
	// * A soft-deleted site's import: its credential is revoked, so it can only resume if someone
	// * reconnects after a restore.
	DataImportErrReconnectRequired = "reconnect_required"
	// * An upload no batch reached for DataImportUploadAbandonAfter (design §3.12b M2-h). Unlike every
	// * other failure it is not final: the next accepted batch revives it (ApplyDataImportBatch).
	DataImportErrUploadAbandoned = "upload_abandoned"
)

// DataImportUploadAbandonAfter is how long an upload may go without an accepted batch before the
// worker fails it as upload_abandoned (design §3.12b M2-h): long enough for a slow connection, short
// enough to free the site's one import slot. It measures idleness, not duration — every batch moves
// progressed_at — so a large upload that keeps going is never abandoned.
const DataImportUploadAbandonAfter = 24 * time.Hour

// DataImportStallAfter is how long a live import may go without progressing before the health
// read counts it stalled (PulseDataImportStuck, reason no_progress).
const DataImportStallAfter = 6 * time.Hour

// dataImportOverdueAfter is how long a sweep's work may sit due before the health read calls the
// sweep broken: an expired connect still awaiting its property, an abandoned upload still live, a
// revocation still queued.
const dataImportOverdueAfter = 15 * time.Minute

// DataImportConnectTTL is how long a connected source may wait for its property to be
// confirmed. After it the worker cancels the import and revokes the credential: an abandoned
// connect must not hold a live credential, or block the site's next import, forever.
const DataImportConnectTTL = time.Hour

// DataImportCancelledRowsBatch is how many imported rows one DELETE removes when a cancelled
// import's history is purged. Each batch commits on its own, so deleting a multi-million-row
// import never holds one long lock on a table the read path uses.
const DataImportCancelledRowsBatch = 50000

// importUpsertChunk bounds the rows in one multi-row INSERT. The widest table
// (imported_acquisition) binds 13 parameters a row, far inside Postgres's 65,535.
const importUpsertChunk = 1000

// The status sets the statements below guard on, kept in one place so a new status cannot be
// added to one guard and forgotten in another.
const (
	// runnable: the worker may take a step.
	dataImportRunnableSQL = `('pending', 'running', 'waiting')`
	// live: not yet finished — the import may still hold a credential that works.
	dataImportLiveSQL = `('awaiting_property', 'pending', 'running', 'waiting')`
	// upload kinds: pushed by the customer's browser, never stepped by the worker (migration 197,
	// design §3.12b M2-b). Spelled from sourceid so the SQL and the Go cannot disagree.
	dataImportUploadKindsSQL = `('` + sourceid.KindUploadAggregate + `', '` + sourceid.KindUploadRaw + `')`
)

var (
	// ErrDataImportExists is returned when the site already has a non-cancelled import (v1 allows one).
	ErrDataImportExists = errors.New("the site already has an import")
	// ErrDataImportStale is returned when the import changed underneath the caller: its cursor
	// moved, or it stopped being in a state the operation applies to (cancelled, erased,
	// completed, expired). The caller's view is out of date; nothing was written.
	ErrDataImportStale = errors.New("the import changed underneath the caller")
	// ErrDataImportNativeOverlap guards the no-overlap invariant (design §3.1 principle 2): a plan
	// may only cover source days strictly before the site's first native pageview.
	ErrDataImportNativeOverlap = errors.New("the planned range reaches a day with native data")
	// ErrDataImportInvalidPlan is a plan that breaks the plan contract (checkDataImportPlan): a gap,
	// an overlap where steps must tile, a step out of range or out of calendar order, an unreadable
	// window, a step with no part. Wrapped with the reason.
	ErrDataImportInvalidPlan = errors.New("the plan does not cover its range as the contract requires")
	// ErrDataImportPlanTooLarge is an upload plan past DataImportMaxPlanSteps,
	// DataImportMaxPartsPerStep or DataImportMaxPlanParts.
	ErrDataImportPlanTooLarge = errors.New("the plan is too large")
	// ErrDataImportCountOutOfRange is a write whose count does not fit the imported_* column it
	// lands in (INT, at most 2,147,483,647; design §3.2): a batch's counts, folded together or
	// added to what earlier batches stored (M2-d), past what a count can hold. Nothing is written.
	ErrDataImportCountOutOfRange = errors.New("an imported count is larger than a count can be")
)

// DataImport is one row of data_imports, with its site's organization joined in (the audit
// log is per organization).
type DataImport struct {
	ID             string  `json:"id"`
	SiteID         string  `json:"site_id"`
	OrganizationID *string `json:"-"`
	Source         string  `json:"source"`
	// * How the import reaches its source (sourceid.Kind*): pulled by the worker, or pushed by the
	// * customer's browser (an upload). Set once at creation (migration 197).
	Kind   string `json:"kind"`
	Status string `json:"status"`
	// * NULLed by erasure (SeverDataImportConnector); the row itself is never deleted by it.
	ConnectedByUserID *string `json:"-"`
	// * Who started the import, any kind (migration 198, M13-f): the person its notifications are
	// * addressed to. NULL for an import from before 198 and after its starter's erasure.
	StartedByUserID *string `json:"-"`
	// * Customer-visible on the import row only. Never put it in an audit payload or a log line:
	// * for GA4 it is the Google account's address, which came from Google's API (Limited Use).
	SourceAccountLabel *string `json:"source_account_label"`
	// * AES-GCM under ENCRYPTION_KEY. Decrypted only by internal/dataimport, never logged.
	EncryptedCredential []byte          `json:"-"`
	SourcePropertyID    *string         `json:"source_property_id"`
	SourcePropertyName  *string         `json:"source_property_name"`
	SourceTimezone      *string         `json:"source_timezone"`
	SourceOptions       json.RawMessage `json:"-"`
	// * Days on the SOURCE's calendar, held at UTC midnight. Not site-local days.
	RangeStart    *time.Time `json:"range_start"`
	RangeEnd      *time.Time `json:"range_end"`
	NativeStartAt *time.Time `json:"-"`
	// * The ordered steps, opaque here: internal/dataimport owns their shape.
	Plan          []json.RawMessage `json:"-"`
	CursorStep    int               `json:"cursor_step"`
	CursorOffset  int64             `json:"-"`
	StepsTotal    *int              `json:"steps_total"`
	NextAttemptAt *time.Time        `json:"next_attempt_at"`
	ProgressedAt  *time.Time        `json:"-"`
	ExpiresAt     *time.Time        `json:"expires_at"`
	Attempts      int               `json:"-"`
	ErrorCode     *string           `json:"error_code"`
	Flags         json.RawMessage   `json:"flags"`
	CreatedAt     time.Time         `json:"created_at"`
	StartedAt     *time.Time        `json:"started_at"`
	FinishedAt    *time.Time        `json:"finished_at"`
}

// dataImportColumns / dataImportFrom are the shared select list for every DataImport read.
const dataImportColumns = `di.id, di.site_id, s.organization_id, di.source, di.kind, di.status, di.connected_by_user_id, di.started_by_user_id,
	di.source_account_label, di.encrypted_credential, di.source_property_id, di.source_property_name,
	di.source_timezone, di.source_options, di.range_start, di.range_end, di.native_start_at, di.plan_json,
	di.cursor_step, di.cursor_offset, di.steps_total, di.next_attempt_at, di.progressed_at, di.expires_at,
	di.attempts, di.error_code, di.flags, di.created_at, di.started_at, di.finished_at`

const dataImportFrom = ` FROM data_imports di JOIN sites s ON s.id = di.site_id`

func scanDataImport(scanner interface{ Scan(dest ...any) error }) (*DataImport, error) {
	var d DataImport
	var rangeStart, rangeEnd sql.NullTime
	var options, plan, flags []byte
	if err := scanner.Scan(
		&d.ID, &d.SiteID, &d.OrganizationID, &d.Source, &d.Kind, &d.Status, &d.ConnectedByUserID, &d.StartedByUserID,
		&d.SourceAccountLabel, &d.EncryptedCredential, &d.SourcePropertyID, &d.SourcePropertyName,
		&d.SourceTimezone, &options, &rangeStart, &rangeEnd, &d.NativeStartAt, &plan,
		&d.CursorStep, &d.CursorOffset, &d.StepsTotal, &d.NextAttemptAt, &d.ProgressedAt, &d.ExpiresAt,
		&d.Attempts, &d.ErrorCode, &flags, &d.CreatedAt, &d.StartedAt, &d.FinishedAt,
	); err != nil {
		return nil, err
	}
	if rangeStart.Valid {
		t := rangeStart.Time
		d.RangeStart = &t
	}
	if rangeEnd.Valid {
		t := rangeEnd.Time
		d.RangeEnd = &t
	}
	d.SourceOptions = json.RawMessage(options)
	d.Flags = json.RawMessage(flags)
	if len(plan) > 0 {
		if err := json.Unmarshal(plan, &d.Plan); err != nil {
			return nil, fmt.Errorf("decode plan_json of import %s: %w", d.ID, err)
		}
	}
	return &d, nil
}

func (c *Client) queryDataImports(ctx context.Context, what, query string, args ...any) ([]*DataImport, error) {
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	var out []*DataImport
	for rows.Next() {
		d, err := scanDataImport(rows)
		if err != nil {
			return nil, fmt.Errorf("%s: scan: %w", what, err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: iterate: %w", what, err)
	}
	return out, nil
}

// NewDataImport is what a connect callback knows when it creates an import.
type NewDataImport struct {
	SiteID string
	Source string
	// Kind is the source's kind (sourceid.Kind*). A known source's kind is sourceid.KindOf's and may
	// be left empty (a different one is refused); a source id sourceid does not know — a test's fake
	// adapter — must say its own.
	Kind              string
	ConnectedByUserID *string
	// StartedByUserID is who started the import (M13-f). Nil means the connector: on the connect
	// path the person who authorised the source is the person who started the import.
	StartedByUserID     *string
	SourceAccountLabel  *string
	EncryptedCredential []byte
	// SourceOptions are the source's non-secret facts kept from the connect (source_options): a
	// Matomo import's base URL. nil stores the column's default, {}.
	SourceOptions json.RawMessage
}

// CreateDataImport records a connected source as an import in awaiting_property, expiring
// DataImportConnectTTL from now. Returns ErrDataImportExists when the site already has a
// non-cancelled import (the partial unique index data_imports_one_per_site). An import with no
// credential stores NULL, never an empty value.
//
// It is the CONNECT path, for the pull kinds only. An upload never waits for a property: it is
// created already planned and pending, by CreateUploadDataImport (design §3.12b M2-h).
func (c *Client) CreateDataImport(ctx context.Context, in NewDataImport) (*DataImport, error) {
	kind, err := resolveDataImportKind(in.Source, in.Kind)
	if err != nil {
		return nil, fmt.Errorf("create data import: %w", err)
	}
	if sourceid.IsUploadKind(kind) {
		return nil, fmt.Errorf("create data import: %q is an upload source; it is created by CreateUploadDataImport", in.Source)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// * lib/pq sends an empty []byte as '' rather than NULL; the schema refuses '' because the
	// * revocation triggers would queue it (data_imports_credential_not_empty).
	var credential any
	if len(in.EncryptedCredential) > 0 {
		credential = in.EncryptedCredential
	}
	var options any
	if len(in.SourceOptions) > 0 {
		options = []byte(in.SourceOptions)
	}

	startedBy := in.StartedByUserID
	if startedBy == nil {
		startedBy = in.ConnectedByUserID
	}

	var id string
	err = c.getDB().QueryRowContext(ctx, `
		INSERT INTO data_imports (site_id, source, kind, status, connected_by_user_id, started_by_user_id,
		                          source_account_label, encrypted_credential, source_options, expires_at)
		VALUES ($1, $2, $7, 'awaiting_property', $3, $9, $4, $5, COALESCE($8::jsonb, '{}'::jsonb),
		        now() + make_interval(secs => $6))
		RETURNING id`,
		in.SiteID, in.Source, in.ConnectedByUserID, in.SourceAccountLabel, credential,
		DataImportConnectTTL.Seconds(), kind, options, startedBy,
	).Scan(&id)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == "data_imports_one_per_site" {
			return nil, ErrDataImportExists
		}
		return nil, fmt.Errorf("create data import: %w", err)
	}
	return c.GetDataImport(ctx, id)
}

// resolveDataImportKind is the kind an import of `source` is stored with: sourceid.KindOf's for a
// known source (a caller naming a different one is refused), the caller's own for an id sourceid does
// not know (a test's fake adapter), and never a guess.
func resolveDataImportKind(source, kind string) (string, error) {
	if known, ok := sourceid.KindOf(source); ok {
		if kind != "" && kind != known {
			return "", fmt.Errorf("source %q is of kind %q, not %q", source, known, kind)
		}
		return known, nil
	}
	switch kind {
	case sourceid.KindOAuth, sourceid.KindAPIKey, sourceid.KindUploadAggregate, sourceid.KindUploadRaw:
		return kind, nil
	case "":
		return "", fmt.Errorf("source %q has no known kind; the caller must name it", source)
	}
	return "", fmt.Errorf("unknown import kind %q", kind)
}

// GetDataImport returns one import, or nil when there is none.
//
// 🔴 It has no site filter. A handler serving /sites/:id/… must use GetSiteDataImportByID instead:
// the site check proves only that the caller may see :id, so an unscoped lookup by an id taken
// from the request would read another organization's import (an IDOR).
func (c *Client) GetDataImport(ctx context.Context, id string) (*DataImport, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	d, err := scanDataImport(c.getDB().QueryRowContext(ctx,
		`SELECT `+dataImportColumns+dataImportFrom+` WHERE di.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get data import: %w", err)
	}
	return d, nil
}

// GetSiteDataImport returns the site's non-cancelled import (v1 allows one), or nil.
func (c *Client) GetSiteDataImport(ctx context.Context, siteID string) (*DataImport, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	d, err := scanDataImport(c.getDB().QueryRowContext(ctx,
		`SELECT `+dataImportColumns+dataImportFrom+` WHERE di.site_id = $1 AND di.status <> 'cancelled'`, siteID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get site data import: %w", err)
	}
	return d, nil
}

// DataImportPlan is what confirming a property fixes: the source's range, its calendar and
// the ordered steps that cover it.
type DataImportPlan struct {
	PropertyID     string
	PropertyName   string
	SourceTimezone string
	SourceOptions  json.RawMessage
	RangeStart     string // YYYY-MM-DD on the source's calendar
	RangeEnd       string // inclusive
	// NativeStartAt is the first native human pageview's instant when the plan was made, nil
	// when the site has none yet.
	NativeStartAt *time.Time
	Steps         []json.RawMessage
	// EventMap is the confirmed event map (PULSE-120 M12, §3.12m12b.5), stored as flags.event_map:
	// {source_name: pulse_name | null}, already validated. nil stores nothing, and the import reads no
	// events — every import confirmed before M12, and one whose customer sent no map.
	EventMap json.RawMessage
}

// dataImportStepWindow is the one part of a plan step this package reads: the days, on the
// source's calendar, the step covers — dataimport.Step's "start" and "end". Everything else in a
// step is internal/dataimport's. setPartialImportThrough reads the same "start" key in SQL.
type dataImportStepWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

func parseStepWindow(raw json.RawMessage) (start, end time.Time, err error) {
	var w dataImportStepWindow
	if err := json.Unmarshal(raw, &w); err != nil {
		return start, end, fmt.Errorf("decode: %w", err)
	}
	if start, err = time.Parse(dayLayout, w.Start); err != nil {
		return start, end, fmt.Errorf("start %q: %w", w.Start, err)
	}
	if end, err = time.Parse(dayLayout, w.End); err != nil {
		return start, end, fmt.Errorf("end %q: %w", w.End, err)
	}
	if end.Before(start) {
		return start, end, fmt.Errorf("window %s..%s is empty", w.Start, w.End)
	}
	return start, end, nil
}

// StoreDataImportPlan fixes the plan of an import still awaiting its property and moves it to
// pending, where the worker picks it up. Returns ErrDataImportStale when the import is not
// awaiting a property or its connect window has expired (the sweep is about to revoke the
// credential it would run on), and ErrDataImportNativeOverlap when the range reaches the day of
// the first native pageview — which the planner makes impossible by construction, so this is
// the assertion, not the rule.
//
// It also asserts the plan contract dataimport.Plan documents: the steps cover the range with no
// gap, every window inside it, in calendar order (no step starts before the one ahead of it).
// What a FAILED import shows depends on it — see setPartialImportThrough. The contract and the
// native-overlap assertion are checkDataImportPlan and checkNativeOverlap, which an upload's create
// (CreateUploadDataImport) runs too: one definition for both paths.
func (c *Client) StoreDataImportPlan(ctx context.Context, importID string, p DataImportPlan) error {
	end, err := checkDataImportPlan(p.RangeStart, p.RangeEnd, p.Steps, false)
	if err != nil {
		return fmt.Errorf("store data import plan: %w", err)
	}
	if err := checkNativeOverlap(p.SourceTimezone, p.NativeStartAt, end); err != nil {
		return fmt.Errorf("store data import plan: %w", err)
	}
	options := p.SourceOptions
	if len(options) == 0 {
		options = json.RawMessage(`{}`)
	}
	plan, err := json.Marshal(p.Steps)
	if err != nil {
		return fmt.Errorf("store data import plan: encode steps: %w", err)
	}
	var eventMap any
	if p.EventMap != nil {
		if !json.Valid(p.EventMap) || len(p.EventMap) == 0 || p.EventMap[0] != '{' {
			return errors.New("store data import plan: the event map must be a JSON object")
		}
		eventMap = string(p.EventMap)
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE data_imports SET
			status = 'pending', source_property_id = $2, source_property_name = $3, source_timezone = $4,
			source_options = $5, range_start = $6, range_end = $7, native_start_at = $8,
			plan_json = $9, steps_total = $10, cursor_step = 0, cursor_offset = 0,
			next_attempt_at = now(), progressed_at = now(), expires_at = NULL, attempts = 0, error_code = NULL,
			flags = CASE WHEN $11::jsonb IS NULL THEN flags ELSE jsonb_set(flags, '{event_map}', $11::jsonb) END
		WHERE id = $1 AND status = 'awaiting_property' AND expires_at > now()`,
		importID, p.PropertyID, p.PropertyName, p.SourceTimezone, []byte(options),
		p.RangeStart, p.RangeEnd, p.NativeStartAt, plan, len(p.Steps), eventMap)
	if err != nil {
		return fmt.Errorf("store data import plan: %w", err)
	}
	return oneRowOrStale(res, "store data import plan")
}

// checkDataImportPlan is the plan contract every import's plan meets, whichever path stores it:
// at least one step; every step's window ("start"/"end") readable and inside [rangeStart, rangeEnd];
// the steps in calendar order (none starts before the one ahead of it); no day of the range left
// uncovered. Returns the range's last day. Every refusal wraps ErrDataImportInvalidPlan.
//
// exclusive additionally refuses two steps covering one day, so the steps TILE the range: each
// starts the day after the one ahead of it ends. An upload's steps are contiguous day ranges and a
// row belongs to exactly one of them (design §3.12b M2-c); a connected source's plan may repeat a
// window, one step per report (every report of January, then every report of February).
func checkDataImportPlan(rangeStart, rangeEnd string, steps []json.RawMessage, exclusive bool) (time.Time, error) {
	var end time.Time
	if len(steps) == 0 {
		return end, fmt.Errorf("%w: a plan needs at least one step", ErrDataImportInvalidPlan)
	}
	start, err := time.Parse(dayLayout, rangeStart)
	if err != nil {
		return end, fmt.Errorf("%w: range start: %v", ErrDataImportInvalidPlan, err)
	}
	if end, err = time.Parse(dayLayout, rangeEnd); err != nil {
		return end, fmt.Errorf("%w: range end: %v", ErrDataImportInvalidPlan, err)
	}
	if end.Before(start) {
		return end, fmt.Errorf("%w: range %s..%s is empty", ErrDataImportInvalidPlan, rangeStart, rangeEnd)
	}
	// * covered is the last day the steps so far reach without a gap from the range's start.
	covered := start.AddDate(0, 0, -1)
	var prevStart time.Time
	for i, raw := range steps {
		s, e, err := parseStepWindow(raw)
		if err != nil {
			return end, fmt.Errorf("%w: step %d: %v", ErrDataImportInvalidPlan, i, err)
		}
		if s.Before(start) || e.After(end) {
			return end, fmt.Errorf("%w: step %d covers %s..%s, outside the range %s..%s", ErrDataImportInvalidPlan,
				i, s.Format(dayLayout), e.Format(dayLayout), rangeStart, rangeEnd)
		}
		if i > 0 && s.Before(prevStart) {
			return end, fmt.Errorf("%w: step %d starts %s, before step %d: steps must run in calendar order",
				ErrDataImportInvalidPlan, i, s.Format(dayLayout), i-1)
		}
		if s.After(covered.AddDate(0, 0, 1)) {
			return end, fmt.Errorf("%w: no step covers %s", ErrDataImportInvalidPlan, covered.AddDate(0, 0, 1).Format(dayLayout))
		}
		if exclusive && !s.After(covered) {
			return end, fmt.Errorf("%w: step %d starts %s, a day step %d already covers: the steps must not overlap",
				ErrDataImportInvalidPlan, i, s.Format(dayLayout), i-1)
		}
		if e.After(covered) {
			covered = e
		}
		prevStart = s
	}
	if covered.Before(end) {
		return end, fmt.Errorf("%w: no step covers %s", ErrDataImportInvalidPlan, covered.AddDate(0, 0, 1).Format(dayLayout))
	}
	return end, nil
}

// checkNativeOverlap asserts the no-overlap invariant (design §3.1 principle 2) on the SOURCE's
// calendar, because the range is on it too: the range must end strictly before the day of the
// site's first native pageview. nativeStartAt nil = no native pageview yet.
func checkNativeOverlap(sourceTimezone string, nativeStartAt *time.Time, end time.Time) error {
	if sourceTimezone == "" {
		return fmt.Errorf("%w: the source's timezone is required", ErrDataImportInvalidPlan)
	}
	loc, err := time.LoadLocation(sourceTimezone)
	if err != nil {
		return fmt.Errorf("%w: source timezone %q: %v", ErrDataImportInvalidPlan, sourceTimezone, err)
	}
	if nativeStartAt != nil {
		y, m, d := nativeStartAt.In(loc).Date()
		if !time.Date(y, m, d, 0, 0, 0, 0, time.UTC).After(end) {
			return ErrDataImportNativeOverlap
		}
	}
	return nil
}

// ListDueDataImports returns the imports the worker should step now, under the fairness rule
// (design §3.3). It is new code, not an inherited shape — every other syncer loops over all
// due rows in order:
//
//   - at most `limit` imports across the estate (the worker passes 3);
//   - at most ONE per organization, and it is the organization's HEAD: an import already
//     started (running or waiting) before a queued one, then the oldest queued. A second site's
//     import therefore waits behind the first even while the first is paused on a quota;
//   - the oldest next_attempt_at first, re-evaluated on every call.
//
// An org-less site is its own organization. Soft-deleted sites are skipped: SoftDeleteSite
// forgot their credential (queued for revocation) and failed their import.
//
// 🔴 UPLOADS ARE NEVER A HEAD (design §3.12b M2-b). The customer's browser pushes an upload's
// batches, so the worker has nothing to step — and an upload is `running` for as long as the
// customer takes to upload, so it would sort ahead of every queued sibling and, never being due
// (its next_attempt_at stays NULL), hold its organization's one turn away from them for the whole
// upload. The kind filter is in the HEAD's selection, not only in the due filter, for that reason.
func (c *Client) ListDueDataImports(ctx context.Context, limit int) ([]*DataImport, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.queryDataImports(ctx, "list due data imports", `
		WITH head AS (
			SELECT DISTINCT ON (COALESCE(s.organization_id, s.id)) di.id
			FROM data_imports di JOIN sites s ON s.id = di.site_id
			WHERE di.status IN `+dataImportRunnableSQL+` AND s.deleted_at IS NULL
			  AND di.kind NOT IN `+dataImportUploadKindsSQL+`
			ORDER BY COALESCE(s.organization_id, s.id), (di.status = 'pending'), di.created_at, di.id
		)
		SELECT `+dataImportColumns+dataImportFrom+`
		WHERE di.id IN (SELECT id FROM head) AND di.next_attempt_at <= now()
		ORDER BY di.next_attempt_at, di.created_at, di.id
		LIMIT $1`, limit)
}

// ListExpiredAwaitingDataImports returns connects whose property was never confirmed within
// DataImportConnectTTL: the worker revokes their credential and cancels them.
func (c *Client) ListExpiredAwaitingDataImports(ctx context.Context, limit int) ([]*DataImport, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.queryDataImports(ctx, "list expired data imports",
		`SELECT `+dataImportColumns+dataImportFrom+`
		 WHERE di.status = 'awaiting_property' AND di.expires_at <= now()
		 ORDER BY di.expires_at, di.id
		 LIMIT $1`, limit)
}

// ListAbandonedUploadDataImports returns uploads no batch has reached for
// DataImportUploadAbandonAfter (design §3.12b M2-h). The worker fails each with upload_abandoned from
// its ALWAYS-ON section, whatever the data-import-disabled kill switch says: a customer who closed the tab must not
// hold the site's one import slot for ever. Their rows are kept, and the next batch revives them.
func (c *Client) ListAbandonedUploadDataImports(ctx context.Context, limit int) ([]*DataImport, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.queryDataImports(ctx, "list abandoned uploads",
		`SELECT `+dataImportColumns+dataImportFrom+`
		 WHERE `+abandonedUploadWhere("di.", "$1")+`
		 ORDER BY COALESCE(di.progressed_at, di.created_at), di.id
		 LIMIT $2`, DataImportUploadAbandonAfter.Seconds(), limit)
}

// ImportedDaily is one imported_daily row. Date is on the source's calendar.
type ImportedDaily struct {
	Date                 string
	Visitors             int
	Visits               int
	Pageviews            int
	SrcBounces           *int
	SrcEngagementSeconds *int64
}

// ImportedMonthly is one imported_monthly row: the source's month-level unique count.
type ImportedMonthly struct {
	Month     string // the first day of the month
	Visitors  int
	FullMonth bool
}

// ImportedAcquisition is one imported_acquisition row.
type ImportedAcquisition struct {
	Date            string
	Referrer        string
	UTMSource       *string
	UTMMedium       *string
	UTMCampaign     *string
	SrcSource       string
	SrcMedium       string
	SrcCampaign     string
	SrcChannelGroup string
	Visitors        int
	Visits          int
	Pageviews       int
}

// ImportedDimension is one imported_dimensions row. Visits and Pageviews are nil where the
// source does not measure them for this dimension — absent, never zero.
type ImportedDimension struct {
	Date      string
	Dimension string
	Parent    string
	Value     string
	Visitors  int
	Visits    *int
	Pageviews *int
}

// ImportedDimensionNames is migration 195's CHECK on imported_dimensions.dimension.
var ImportedDimensionNames = []string{
	"page", "entry_page", "exit_page", "country", "region", "city",
	"device", "browser", "os", "language", "screen_resolution",
}

// ImportedEvent is one imported_events row (migration 201, PULSE-120 M12): how many times the source
// counted one of its events on one day. Name is the Pulse event name the customer mapped it to (or
// DataImportOtherValue, the cap's bucket); SourceName is the source's own label, the key. Visitors is
// nil where the source has no per-event unique count — absent, never zero.
type ImportedEvent struct {
	Date       string
	Name       string
	SourceName string
	Visitors   *int
	Count      int
}

// ImportedRows is one step's worth of mapped rows, for all five tables.
type ImportedRows struct {
	Daily       []ImportedDaily
	Monthly     []ImportedMonthly
	Acquisition []ImportedAcquisition
	Dimensions  []ImportedDimension
	Events      []ImportedEvent
}

// DataImportStepResult is one fetched page, applied atomically with its cursor advance.
type DataImportStepResult struct {
	ImportID string
	// Step and Offset are the cursor the page was fetched AT. The apply is refused
	// (ErrDataImportStale) unless the import is still there, so a replayed page, or a page
	// fetched by a worker that lost its lock, can never advance the cursor twice.
	Step   int
	Offset int64
	// Returned is how many SOURCE rows the page consumed at Offset (the mapped rows may be
	// fewer, once folded). The next page starts at Offset+Returned.
	Returned int64
	// Exhausted means the step has nothing past this page: the cursor moves to the next step
	// and its offset to 0, in the same statement.
	Exhausted bool
	// Report keys the flags (sampled / other_row / thresholded). Flags are sticky: once a
	// report was sampled anywhere, it stays recorded as sampled.
	Report string
	Flags  map[string]bool
	Rows   ImportedRows
}

// DataImportCursor is where an import resumes.
type DataImportCursor struct {
	Step   int
	Offset int64
}

// ApplyDataImportStep upserts a page of imported rows on their primary keys AND advances the
// cursor, in ONE transaction. Either both land or neither does, so a crash at any point
// resumes from a cursor that exactly describes the rows stored.
//
// Idempotent on replay in both senses: the cursor guard refuses a page applied twice at the
// same cursor (ErrDataImportStale, nothing written), and the rows are upserts, so a page that
// overlaps rows already stored rewrites them rather than adding to them.
//
// ⚠️ An upsert REPLACES, so two pages of one step carrying the same key leave the second's
// values. Rows sharing a key inside ONE result are summed (a mapping that folds two source
// values into one Pulse value is legitimate), but an adapter must not spread one key across
// pages; see dataimport.Adapter.
//
// 🔴 The step advance and the offset reset are ONE statement. With the reset missing, a large
// step's leftover offset makes the next step look finished before it fetches anything.
func (c *Client) ApplyDataImportStep(ctx context.Context, r DataImportStepResult) (DataImportCursor, error) {
	var cur DataImportCursor
	if r.Returned < 0 {
		return cur, fmt.Errorf("apply data import step: negative row count %d", r.Returned)
	}
	rows, err := foldImportedRows(r.Rows)
	if err != nil {
		return cur, fmt.Errorf("apply data import step: %w", err)
	}
	// * Only raised flags are written, and `||` merges them in: a later clean page can never
	// * clear what an earlier sampled one recorded.
	raised := map[string]bool{}
	for k, v := range r.Flags {
		if v {
			raised[k] = true
		}
	}
	var flagsArg any
	if len(raised) > 0 && r.Report != "" {
		b, err := json.Marshal(raised)
		if err != nil {
			return cur, fmt.Errorf("apply data import step: encode flags: %w", err)
		}
		flagsArg = string(b)
	}

	// * A page is up to 100,000 source rows; the whole write is one transaction, so it gets the
	// * background budget rather than a dashboard query's.
	ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return cur, fmt.Errorf("apply data import step: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var siteID string
	err = tx.QueryRowContext(ctx, `
		UPDATE data_imports SET
			cursor_step     = CASE WHEN $4 THEN cursor_step + 1 ELSE cursor_step END,
			cursor_offset   = CASE WHEN $4 THEN 0 ELSE cursor_offset + $5 END,
			status          = 'running',
			started_at      = COALESCE(started_at, now()),
			next_attempt_at = now(),
			progressed_at   = now(),
			attempts        = 0,
			error_code      = NULL,
			flags           = CASE WHEN $6::jsonb IS NULL THEN flags
			                       ELSE jsonb_set(flags, ARRAY[$7::text],
			                                      COALESCE(flags -> $7::text, '{}'::jsonb) || $6::jsonb)
			                  END
		WHERE id = $1 AND cursor_step = $2 AND cursor_offset = $3 AND cursor_step < steps_total
		  AND status IN `+dataImportRunnableSQL+`
		RETURNING cursor_step, cursor_offset, site_id`,
		r.ImportID, r.Step, r.Offset, r.Exhausted, r.Returned, flagsArg, r.Report,
	).Scan(&cur.Step, &cur.Offset, &siteID)
	if errors.Is(err, sql.ErrNoRows) {
		return DataImportCursor{}, ErrDataImportStale
	}
	if err != nil {
		return DataImportCursor{}, fmt.Errorf("apply data import step: advance cursor: %w", err)
	}

	// * site_id comes from the import row, never from the caller. The composite foreign key would
	// * refuse a mismatch anyway; taking it from the row means there is none to refuse.
	if err := upsertImportedDaily(ctx, tx, r.ImportID, siteID, rows.Daily, upsertReplace); err != nil {
		return DataImportCursor{}, err
	}
	if err := upsertImportedMonthly(ctx, tx, r.ImportID, siteID, rows.Monthly); err != nil {
		return DataImportCursor{}, err
	}
	if err := upsertImportedAcquisition(ctx, tx, r.ImportID, siteID, rows.Acquisition, upsertReplace); err != nil {
		return DataImportCursor{}, err
	}
	if err := upsertImportedDimensions(ctx, tx, r.ImportID, siteID, rows.Dimensions, upsertReplace); err != nil {
		return DataImportCursor{}, err
	}
	if err := upsertImportedEvents(ctx, tx, r.ImportID, siteID, rows.Events, upsertReplace); err != nil {
		return DataImportCursor{}, err
	}
	if err := tx.Commit(); err != nil {
		return DataImportCursor{}, fmt.Errorf("apply data import step: commit: %w", err)
	}
	return cur, nil
}

// SplitDataImportStep replaces the step at the cursor with smaller steps — a sampled month
// becomes its weeks — and restarts the cursor at the first of them. The plan, steps_total and
// the offset reset change in ONE transaction, so a crash mid-split resumes from a
// well-defined plan. step/offset are the cursor the sampled page was fetched at. Returns the
// new steps_total, or ErrDataImportStale when the cursor is no longer there.
//
// The replacements must lie inside the replaced step's window, in calendar order: a split
// narrows what a step covers and never reaches days the plan did not promise.
func (c *Client) SplitDataImportStep(ctx context.Context, importID string, step int, offset int64, replacement []json.RawMessage) (int, error) {
	if len(replacement) == 0 {
		return 0, errors.New("split data import step: no replacement steps")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("split data import step: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var raw []byte
	var cursorStep int
	var cursorOffset int64
	var status string
	err = tx.QueryRowContext(ctx,
		`SELECT plan_json, cursor_step, cursor_offset, status FROM data_imports WHERE id = $1 FOR UPDATE`, importID,
	).Scan(&raw, &cursorStep, &cursorOffset, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrDataImportStale
	}
	if err != nil {
		return 0, fmt.Errorf("split data import step: read plan: %w", err)
	}
	if cursorStep != step || cursorOffset != offset || !isRunnableStatus(status) {
		return 0, ErrDataImportStale
	}
	var plan []json.RawMessage
	if err := json.Unmarshal(raw, &plan); err != nil {
		return 0, fmt.Errorf("split data import step: decode plan: %w", err)
	}
	if step < 0 || step >= len(plan) {
		return 0, fmt.Errorf("split data import step: step %d outside a plan of %d", step, len(plan))
	}
	outerStart, outerEnd, err := parseStepWindow(plan[step])
	if err != nil {
		return 0, fmt.Errorf("split data import step: step %d: %w", step, err)
	}
	var prevStart time.Time
	for i, raw := range replacement {
		s, e, err := parseStepWindow(raw)
		if err != nil {
			return 0, fmt.Errorf("split data import step: replacement %d: %w", i, err)
		}
		if s.Before(outerStart) || e.After(outerEnd) || (i > 0 && s.Before(prevStart)) {
			return 0, fmt.Errorf("split data import step: replacement %d (%s..%s) must lie inside %s..%s, in calendar order",
				i, s.Format(dayLayout), e.Format(dayLayout), outerStart.Format(dayLayout), outerEnd.Format(dayLayout))
		}
		prevStart = s
	}
	next := make([]json.RawMessage, 0, len(plan)-1+len(replacement))
	next = append(next, plan[:step]...)
	next = append(next, replacement...)
	next = append(next, plan[step+1:]...)
	encoded, err := json.Marshal(next)
	if err != nil {
		return 0, fmt.Errorf("split data import step: encode plan: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE data_imports SET
			plan_json = $2, steps_total = $3, cursor_offset = 0, status = 'running',
			started_at = COALESCE(started_at, now()), next_attempt_at = now(), progressed_at = now()
		WHERE id = $1`, importID, encoded, len(next)); err != nil {
		return 0, fmt.Errorf("split data import step: write plan: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("split data import step: commit: %w", err)
	}
	return len(next), nil
}

// MarkDataImportWaiting pauses a runnable import until `until` without counting a failure:
// the source's quota (code quota_waiting, which the UI renders as "paused until …"), or an
// operator problem the worker cannot resolve (code ""). Attempts reset: a quota answer is a
// successful conversation with the source.
func (c *Client) MarkDataImportWaiting(ctx context.Context, importID string, until time.Time, code string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE data_imports SET status = 'waiting', next_attempt_at = $2, error_code = NULLIF($3, ''), attempts = 0
		WHERE id = $1 AND status IN `+dataImportRunnableSQL, importID, until, code)
	if err != nil {
		return fmt.Errorf("mark data import waiting: %w", err)
	}
	return oneRowOrStale(res, "mark data import waiting")
}

// RecordDataImportRetry counts a transient failure and schedules the next attempt `after` from
// now. Returns the consecutive-failure count, so the caller can give up at its limit.
func (c *Client) RecordDataImportRetry(ctx context.Context, importID string, after time.Duration) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var attempts int
	err := c.getDB().QueryRowContext(ctx, `
		UPDATE data_imports SET attempts = attempts + 1, next_attempt_at = now() + make_interval(secs => $2)
		WHERE id = $1 AND status IN `+dataImportRunnableSQL+`
		RETURNING attempts`, importID, after.Seconds()).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrDataImportStale
	}
	if err != nil {
		return 0, fmt.Errorf("record data import retry: %w", err)
	}
	return attempts, nil
}

// UpdateDataImportCredential stores a credential the source rotated or refreshed. Only while
// the import still holds one: a credential that a cancel, a delete or an erasure has already
// NULLed must not be written back. A rotation is not queued for revocation (see migration 195):
// the old and new values belong to one grant, which the import is still using.
func (c *Client) UpdateDataImportCredential(ctx context.Context, importID string, sealed []byte) error {
	if len(sealed) == 0 {
		return errors.New("update data import credential: an empty credential")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE data_imports SET encrypted_credential = $2
		WHERE id = $1 AND status IN `+dataImportRunnableSQL+` AND encrypted_credential IS NOT NULL`,
		importID, sealed)
	if err != nil {
		return fmt.Errorf("update data import credential: %w", err)
	}
	return oneRowOrStale(res, "update data import credential")
}

// FailDataImport stops a live import with a §3.8 code and forgets its credential, which the
// trigger queues for revocation in this same transaction. The rows already imported are KEPT:
// sites.import_through moves to the last fully imported day (setPartialImportThrough), so they
// stay visible, labelled partial, and a retry resumes from the cursor.
func (c *Client) FailDataImport(ctx context.Context, importID, code string) error {
	return c.failDataImport(ctx, importID, code, `status IN `+dataImportLiveSQL)
}

// AbandonUploadDataImport is FailDataImport with upload_abandoned for an upload that is still
// abandoned when the statement runs: it re-checks the ListAbandonedUploadDataImports predicate under
// the row lock, so a batch that landed between the sweep's listing and this statement leaves the
// upload running (ErrDataImportStale) rather than failed a moment after it moved.
func (c *Client) AbandonUploadDataImport(ctx context.Context, importID string) error {
	return c.failDataImport(ctx, importID, DataImportErrUploadAbandoned, abandonedUploadWhere("", "$3"),
		DataImportUploadAbandonAfter.Seconds())
}

// abandonedUploadWhere is the one definition of an abandoned upload, as a predicate on data_imports
// (its columns prefixed by `alias`, "" or "di."): an upload kind, pending or running, and no batch
// accepted for the window (in seconds, bound at `param`) — measured from created_at until the first
// batch sets progressed_at. The listing, the conditional fail, the work gate and the health read all
// take it from here.
func abandonedUploadWhere(alias, param string) string {
	return alias + `kind IN ` + dataImportUploadKindsSQL + ` AND ` + alias + `status IN ('pending', 'running')
		AND COALESCE(` + alias + `progressed_at, ` + alias + `created_at) < now() - make_interval(secs => ` + param + `)`
}

// failDataImport fails the import matched by `guard` (a predicate on data_imports whose arguments,
// if any, start at $3) with `code`, keeping its rows. See FailDataImport.
func (c *Client) failDataImport(ctx context.Context, importID, code, guard string, guardArgs ...any) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("fail data import: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var siteID string
	err = tx.QueryRowContext(ctx, `
		UPDATE data_imports SET
			status = 'failed', error_code = $2, finished_at = now(), next_attempt_at = NULL,
			expires_at = NULL, encrypted_credential = NULL
		WHERE id = $1 AND `+guard+`
		RETURNING site_id`, append([]any{importID, code}, guardArgs...)...).Scan(&siteID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDataImportStale
	}
	if err != nil {
		return fmt.Errorf("fail data import: %w", err)
	}
	if err := setPartialImportThrough(ctx, tx, importID, siteID); err != nil {
		return fmt.Errorf("fail data import: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("fail data import: commit: %w", err)
	}
	return nil
}

// CompleteDataImport finishes an import whose cursor has passed its last step: completed,
// its credential forgotten (and queued for revocation), and sites.import_through = range_end in
// the same transaction, so the whole history becomes visible at once. Returns
// ErrDataImportStale when the import is not runnable or has steps left.
func (c *Client) CompleteDataImport(ctx context.Context, importID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("complete data import: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := completeDataImportTx(ctx, tx, importID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("complete data import: commit: %w", err)
	}
	return nil
}

// completeDataImportTx is CompleteDataImport in the caller's transaction: ApplyDataImportBatch
// completes an upload in the same transaction that applies its last part.
func completeDataImportTx(ctx context.Context, tx *sql.Tx, importID string) error {
	var siteID string
	var rangeEnd sql.NullTime
	err := tx.QueryRowContext(ctx, `
		UPDATE data_imports SET
			status = 'completed', finished_at = now(), next_attempt_at = NULL, error_code = NULL,
			attempts = 0, encrypted_credential = NULL
		WHERE id = $1 AND status IN `+dataImportRunnableSQL+` AND cursor_step >= steps_total
		RETURNING site_id, range_end`, importID).Scan(&siteID, &rangeEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDataImportStale
	}
	if err != nil {
		return fmt.Errorf("complete data import: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sites SET import_through = $2 WHERE id = $1`, siteID, rangeEnd); err != nil {
		return fmt.Errorf("complete data import: import_through: %w", err)
	}
	return nil
}

// CancelledDataImport is what a cancel took away.
type CancelledDataImport struct {
	ImportID       string
	SiteID         string
	OrganizationID *string
	Source         string
}

// CancelDataImport is how an import is deleted (Cancel, Delete, and /sites/:id/reset, which
// runs the same statement inside its own transaction — see ResetSiteData):
// status cancelled, its credential and account label forgotten, and sites.import_through
// cleared, in ONE transaction, so the data disappears from every surface at once. The
// credential is queued for revocation by the same transaction; a cancel that lost a race
// (ErrDataImportStale) forgets and queues nothing. The rows themselves go afterwards, in
// batches (DeleteCancelledDataImportRows). code is "" for a customer's own cancel.
func (c *Client) CancelDataImport(ctx context.Context, importID, code string) (*CancelledDataImport, error) {
	return c.cancelDataImport(ctx, importID, code, `status <> 'cancelled'`)
}

// ExpireDataImport cancels a connect whose property was never confirmed, with code expired.
// It re-checks the expiry under the row lock, so a property confirmed a moment before the sweep
// reached it is left alone (ErrDataImportStale) rather than cancelled out from under its owner.
func (c *Client) ExpireDataImport(ctx context.Context, importID string) (*CancelledDataImport, error) {
	return c.cancelDataImport(ctx, importID, DataImportErrExpired,
		`status = 'awaiting_property' AND expires_at <= now()`)
}

func (c *Client) cancelDataImport(ctx context.Context, importID, code, guard string) (*CancelledDataImport, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("cancel data import: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	out, err := cancelDataImportTx(ctx, tx, `di.id = $1 AND `+guard, importID, code)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("cancel data import: commit: %w", err)
	}
	return out, nil
}

// cancelDataImportTx is the cancel itself, in the caller's transaction: the import matched by
// `where` (a predicate on data_imports di whose one argument is $1; it must match at most one row)
// goes cancelled with `code` ($2), its credential and account label forgotten — the trigger queues
// the credential for revocation in this same transaction — and its site's import_through cleared.
// ErrDataImportStale when nothing matched, and then nothing was written.
func cancelDataImportTx(ctx context.Context, tx *sql.Tx, where string, arg any, code string) (*CancelledDataImport, error) {
	var out CancelledDataImport
	err := tx.QueryRowContext(ctx, `
		UPDATE data_imports di SET
			status = 'cancelled', error_code = NULLIF($2, ''), finished_at = COALESCE(di.finished_at, now()),
			next_attempt_at = NULL, expires_at = NULL, encrypted_credential = NULL, source_account_label = NULL
		WHERE `+where+`
		RETURNING di.id, di.site_id, di.source, (SELECT organization_id FROM sites WHERE id = di.site_id)`,
		arg, code,
	).Scan(&out.ImportID, &out.SiteID, &out.Source, &out.OrganizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDataImportStale
	}
	if err != nil {
		return nil, fmt.Errorf("cancel data import: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sites SET import_through = NULL WHERE id = $1`, out.SiteID); err != nil {
		return nil, fmt.Errorf("cancel data import: import_through: %w", err)
	}
	return &out, nil
}

// importedTables are the children DeleteCancelledDataImportRows empties. Every one leads its
// primary key with import_id, so each batch is an index range, not a scan.
//
// 🔴 HAND-KEPT: a table missing here keeps a cancelled import's rows forever, and nothing else notices
// (M12's survey trap). TestDataImportPurgeCoversEveryImportedTable reads the catalogue to hold it.
var importedTables = []string{"imported_dimensions", "imported_acquisition", "imported_daily", "imported_monthly", "imported_events"}

// DeleteCancelledDataImportRows deletes the imported rows of cancelled imports in batches of
// batchSize, each batch its own statement (mirroring the retention purgers), until none are
// left or ctx ends. Returns how many rows it deleted. The data_imports row itself stays: it is
// the record that the import existed and was cancelled, and holds no credential or label.
//
// An import whose four tables are found empty is stamped rows_purged_at and never listed again.
// That is final, because nothing writes rows to a cancelled import (ApplyDataImportStep is
// guarded on a runnable status), and it keeps the tick's listing in proportion to the cancels
// still being purged rather than to every cancel there has ever been.
func (c *Client) DeleteCancelledDataImportRows(ctx context.Context, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = DataImportCancelledRowsBatch
	}
	listCtx, cancel := withTimeout(ctx, FastQueryTimeout)
	rows, err := c.getDB().QueryContext(listCtx, `
		SELECT id FROM data_imports
		WHERE status = 'cancelled' AND rows_purged_at IS NULL
		ORDER BY finished_at NULLS FIRST, id
		LIMIT 20`)
	if err != nil {
		cancel()
		return 0, fmt.Errorf("delete cancelled import rows: list: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			cancel()
			return 0, fmt.Errorf("delete cancelled import rows: scan: %w", err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	cancel()
	if err != nil {
		return 0, fmt.Errorf("delete cancelled import rows: iterate: %w", err)
	}

	var total int64
	for _, id := range ids {
		// * Every table's loop below either drains its table for this import or returns.
		for _, table := range importedTables {
			// * The table name is from the fixed list above, never from input.
			query := `DELETE FROM ` + table + ` WHERE ctid = ANY(ARRAY(
				SELECT ctid FROM ` + table + ` WHERE import_id = $1 LIMIT $2))`
			for {
				if err := ctx.Err(); err != nil {
					return total, err
				}
				// * Timeout per batch, not for the whole loop: a large import legitimately takes
				// * many batches, and a loop-wide deadline would cut it off at the same point every run.
				batchCtx, cancelBatch := withTimeout(ctx, SlowQueryTimeout)
				res, err := c.getDB().ExecContext(batchCtx, query, id, batchSize)
				cancelBatch()
				if err != nil {
					return total, fmt.Errorf("delete cancelled import rows: %s: %w", table, err)
				}
				n, err := res.RowsAffected()
				if err != nil {
					return total, fmt.Errorf("delete cancelled import rows: %s: rows affected: %w", table, err)
				}
				total += n
				if n < int64(batchSize) {
					break
				}
			}
		}
		stampCtx, cancelStamp := withTimeout(ctx, FastQueryTimeout)
		_, err := c.getDB().ExecContext(stampCtx,
			`UPDATE data_imports SET rows_purged_at = now() WHERE id = $1 AND status = 'cancelled'`, id)
		cancelStamp()
		if err != nil {
			return total, fmt.Errorf("delete cancelled import rows: stamp purged: %w", err)
		}
	}
	return total, nil
}

// SeverDataImportConnector detaches every import the erased user connected from them: it NULLs
// connected_by_user_id and source_account_label, NULLs the credential — which queues it for
// revocation at its source in this same transaction — and fails an import that was still live
// with connector_erased. In the same transaction it NULLs started_by_user_id (migration 198)
// wherever the erased user started an import, WITHOUT failing it: a starter holds no credential,
// so an upload they started carries on for whoever holds the file.
//
// Returns how many rows it detached the person from, and the ids of the imports THIS call failed
// with connector_erased, for M13's notification (§3.10c M13-d), which the caller produces after
// this commits. A repeat erase fails nothing, so a retried erasure names no import twice.
//
// 🔴 IT NEVER DELETES THE ROW, AND THAT IS THE DELIBERATE OPPOSITE OF
// DeleteGSCConnectionsByConnector. A gsc_connections row owns no history — the site's
// gsc_daily/gsc_data aggregates are keyed by site and survive its deletion — so severing a GSC
// connection deletes the whole row. A data_imports row OWNS its history: every imported_* row
// hangs off it with ON DELETE CASCADE, so deleting it would destroy the organization's
// imported analytics because one member left. The imported rows are ORGANIZATION data; only
// the person is removed. A failed import keeps its rows visible (sites.import_through) and can
// be reconnected by someone else.
//
// Rows with a NULL connector and starter are untouched, and a repeat erase matches nothing:
// idempotent.
func (c *Client) SeverDataImportConnector(ctx context.Context, userID string) (int64, []string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("sever data import connector: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// * Every CASE reads the row's status BEFORE this update: SET expressions see the old row.
	// * RETURNING sees the NEW row, so the pre-update status — the one that says whether THIS call
	// * failed the import, rather than finding it already failed — comes from the locked CTE.
	rows, err := tx.QueryContext(ctx, `
		WITH target AS (
			SELECT id, status AS old_status FROM data_imports WHERE connected_by_user_id = $1 FOR UPDATE
		)
		UPDATE data_imports SET
			connected_by_user_id = NULL,
			started_by_user_id   = CASE WHEN started_by_user_id = $1 THEN NULL ELSE started_by_user_id END,
			source_account_label = NULL,
			encrypted_credential = NULL,
			status          = CASE WHEN status IN `+dataImportLiveSQL+` THEN 'failed' ELSE status END,
			error_code      = CASE WHEN status IN `+dataImportLiveSQL+` THEN $2 ELSE error_code END,
			finished_at     = CASE WHEN status IN `+dataImportLiveSQL+` THEN now() ELSE finished_at END,
			next_attempt_at = CASE WHEN status IN `+dataImportLiveSQL+` THEN NULL ELSE next_attempt_at END,
			expires_at      = CASE WHEN status IN `+dataImportLiveSQL+` THEN NULL ELSE expires_at END
		FROM target
		WHERE data_imports.id = target.id
		RETURNING data_imports.id, data_imports.site_id, data_imports.status,
		          target.old_status IN `+dataImportLiveSQL, userID, DataImportErrConnectorErased)
	if err != nil {
		return 0, nil, fmt.Errorf("sever data import connector: %w", err)
	}
	type failed struct{ importID, siteID string }
	var n int64
	var toMark []failed
	var erased []string
	for rows.Next() {
		var id, siteID, status string
		var wasLive bool
		if err := rows.Scan(&id, &siteID, &status, &wasLive); err != nil {
			_ = rows.Close()
			return 0, nil, fmt.Errorf("sever data import connector: scan: %w", err)
		}
		n++
		if status == DataImportFailed {
			toMark = append(toMark, failed{id, siteID})
		}
		if wasLive {
			erased = append(erased, id)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, nil, fmt.Errorf("sever data import connector: iterate: %w", err)
	}
	for _, f := range toMark {
		if err := setPartialImportThrough(ctx, tx, f.importID, f.siteID); err != nil {
			return 0, nil, fmt.Errorf("sever data import connector: %w", err)
		}
	}
	// * The imports the person started but did not connect — every upload, and a pull import someone
	// * else connected. Only the person goes; status, error_code and the rows are untouched.
	res, err := tx.ExecContext(ctx,
		`UPDATE data_imports SET started_by_user_id = NULL WHERE started_by_user_id = $1`, userID)
	if err != nil {
		return 0, nil, fmt.Errorf("sever data import connector: forget the starter: %w", err)
	}
	started, err := res.RowsAffected()
	if err != nil {
		return 0, nil, fmt.Errorf("sever data import connector: forget the starter: rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, fmt.Errorf("sever data import connector: commit: %w", err)
	}
	return n + started, erased, nil
}

// releaseSiteDataImportCredentials forgets the credentials held by these sites' imports — the
// trigger queues each one for revocation in the caller's transaction — and fails the imports
// that were still live with `code`: they cannot run on a credential about to be revoked. Rows
// are kept. SoftDeleteSite calls it, because a soft delete keeps the rows (a restore can undo
// it) and a site nobody can see must not hold a working grant for seven days. A HARD delete
// needs nothing: the cascade deletes the rows and the delete trigger queues what they held.
func releaseSiteDataImportCredentials(ctx context.Context, tx *sql.Tx, siteIDs []string, code string) (int64, error) {
	if len(siteIDs) == 0 {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx, `
		UPDATE data_imports SET
			encrypted_credential = NULL,
			status          = CASE WHEN status IN `+dataImportLiveSQL+` THEN 'failed' ELSE status END,
			error_code      = CASE WHEN status IN `+dataImportLiveSQL+` THEN $2 ELSE error_code END,
			finished_at     = CASE WHEN status IN `+dataImportLiveSQL+` THEN now() ELSE finished_at END,
			next_attempt_at = CASE WHEN status IN `+dataImportLiveSQL+` THEN NULL ELSE next_attempt_at END,
			expires_at      = CASE WHEN status IN `+dataImportLiveSQL+` THEN NULL ELSE expires_at END
		WHERE site_id = ANY($1::uuid[]) AND encrypted_credential IS NOT NULL
		RETURNING id, site_id, status`, pq.Array(siteIDs), code)
	if err != nil {
		return 0, fmt.Errorf("release data import credentials: %w", err)
	}
	type failed struct{ importID, siteID string }
	var n int64
	var toMark []failed
	for rows.Next() {
		var id, siteID, status string
		if err := rows.Scan(&id, &siteID, &status); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("release data import credentials: scan: %w", err)
		}
		n++
		if status == DataImportFailed {
			toMark = append(toMark, failed{id, siteID})
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, fmt.Errorf("release data import credentials: iterate: %w", err)
	}
	for _, f := range toMark {
		if err := setPartialImportThrough(ctx, tx, f.importID, f.siteID); err != nil {
			return 0, fmt.Errorf("release data import credentials: %w", err)
		}
	}
	return n, nil
}

// DataImportRevocation is one queued revoke: a credential Pulse no longer holds anywhere but in
// data_import_revocations, still valid at its source until the worker revokes it.
type DataImportRevocation struct {
	ID       string
	ImportID string
	Source   string
	// * Sealed exactly as the import row held it. Opened only by internal/dataimport.
	EncryptedCredential []byte
	// Attempts counts the revokes the source has already refused, transiently.
	Attempts  int
	CreatedAt time.Time
}

// ClaimDataImportRevocations leases up to limit due revocations of the given sources: each is
// moved `lease` into the future, so no other claim takes it while this one revokes, and a
// worker that dies mid-revoke leaves it due again when the lease runs out — retried, never lost.
// FOR UPDATE SKIP LOCKED lets two claimants share the queue without waiting on each other.
//
// Only sources a caller can revoke are claimed. A revocation whose source has no adapter in this
// build stays queued and goes overdue (GetDataImportHealth), which is an operator's problem to
// see, not a credential to drop quietly.
func (c *Client) ClaimDataImportRevocations(ctx context.Context, sources []string, limit int, lease time.Duration) ([]DataImportRevocation, error) {
	if len(sources) == 0 || limit <= 0 {
		return nil, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		UPDATE data_import_revocations SET next_attempt_at = now() + make_interval(secs => $3)
		WHERE id IN (
			SELECT id FROM data_import_revocations
			WHERE next_attempt_at <= now() AND source = ANY($1)
			ORDER BY next_attempt_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED)
		RETURNING id, import_id, source, encrypted_credential, attempts, created_at`,
		pq.Array(sources), limit, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim data import revocations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []DataImportRevocation
	for rows.Next() {
		var r DataImportRevocation
		if err := rows.Scan(&r.ID, &r.ImportID, &r.Source, &r.EncryptedCredential, &r.Attempts, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("claim data import revocations: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim data import revocations: iterate: %w", err)
	}
	return out, nil
}

// DeleteDataImportRevocation removes a settled revocation: revoked at the source, or given up on.
// The row is the last copy of the credential, so this is what finally forgets it.
func (c *Client) DeleteDataImportRevocation(ctx context.Context, id string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM data_import_revocations WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete data import revocation: %w", err)
	}
	return nil
}

// RetryDataImportRevocation counts a transient refusal and makes the revocation due again after
// `after`.
func (c *Client) RetryDataImportRevocation(ctx context.Context, id string, after time.Duration) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE data_import_revocations SET attempts = attempts + 1, next_attempt_at = now() + make_interval(secs => $2)
		WHERE id = $1`, id, after.Seconds()); err != nil {
		return fmt.Errorf("retry data import revocation: %w", err)
	}
	return nil
}

// DataImportHealth is what the worker's gauges report, read from the tables rather than from
// the worker's memory so every replica reports the same truth whichever holds the lock.
type DataImportHealth struct {
	// Active is imports that are pending, running or waiting.
	Active int
	// ExpiryOverdue is connects still awaiting a property 15 minutes after they expired: the
	// sweep that should have revoked them is not running.
	ExpiryOverdue int
	// Stalled is PULL imports pending, running or waiting that have not progressed (plan stored,
	// page applied, step split) for DataImportStallAfter — counted per import, so one stuck import is
	// seen beside siblings that keep progressing. An upload is not counted: it moves only when the
	// customer's browser sends a batch, so an idle one is a customer who walked away, not an
	// operator's page, and the worker fails it as upload_abandoned after
	// DataImportUploadAbandonAfter (design §3.12b M2-h).
	Stalled int
	// RevocationsOverdue is queued revocations due for 15 minutes that nobody has attempted:
	// nothing is draining the queue, and every one of them is a grant still live at its source.
	RevocationsOverdue int
	// AbandonOverdue is uploads still pending or running 15 minutes past their abandonment point
	// (abandonedUploadWhere over DataImportUploadAbandonAfter + 15 minutes): the always-on sweep that
	// fails an idle upload as upload_abandoned is not running, so each one holds its site's one
	// import slot for ever. The Stalled exclusion stands — an idle upload is not a page, a sweep that
	// stopped failing idle uploads is (design §3.12b build amendments, 27-09-2026).
	AbandonOverdue int
}

// DataImportWorkDue reports whether a worker tick has anything to do right now: an expired
// connect to sweep, an abandoned upload to fail, a queued revocation of a registered source that is
// due, and — only when imports run — a due pull import on a live site or a cancelled import whose
// rows are not yet purged.
//
// 🔑 IT MIRRORS THE QUERIES THAT DO THE WORK, predicate for predicate (ListExpiredAwaiting…,
// ListAbandonedUploadDataImports, ClaimDataImportRevocations, ListDueDataImports,
// DeleteCancelledDataImportRows). A looser gate
// takes the lock for work the tick then cannot do — every ten seconds, for as long as the row
// exists — and a stricter one leaves work undone. A revocation of a source with no adapter
// registered is NOT work: nothing in this process can revoke it.
func (c *Client) DataImportWorkDue(ctx context.Context, sources []string, imports bool) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var due bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM data_imports
			         WHERE status = 'awaiting_property' AND expires_at <= now())
			OR EXISTS (SELECT 1 FROM data_imports WHERE `+abandonedUploadWhere("", "$3")+`)
			OR EXISTS (SELECT 1 FROM data_import_revocations
			            WHERE next_attempt_at <= now() AND source = ANY($1))
			OR ($2 AND EXISTS (SELECT 1 FROM data_imports di JOIN sites s ON s.id = di.site_id
			                    WHERE di.status IN `+dataImportRunnableSQL+`
			                      AND di.kind NOT IN `+dataImportUploadKindsSQL+`
			                      AND s.deleted_at IS NULL AND di.next_attempt_at <= now()))
			OR ($2 AND EXISTS (SELECT 1 FROM data_imports
			                    WHERE status = 'cancelled' AND rows_purged_at IS NULL))`,
		pq.Array(sources), imports, DataImportUploadAbandonAfter.Seconds(),
	).Scan(&due)
	if err != nil {
		return false, fmt.Errorf("data import work due: %w", err)
	}
	return due, nil
}

// GetDataImportHealth counts what the PulseDataImportStuck rule reads. Each count is its own
// subquery so each can use its partial index (data_imports_live, data_import_revocations_due).
func (c *Client) GetDataImportHealth(ctx context.Context) (DataImportHealth, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var h DataImportHealth
	err := c.getDB().QueryRowContext(ctx, `
		SELECT
			(SELECT count(*) FROM data_imports WHERE status IN `+dataImportRunnableSQL+`),
			(SELECT count(*) FROM data_imports
			  WHERE status = 'awaiting_property' AND expires_at < now() - make_interval(secs => $1)),
			(SELECT count(*) FROM data_imports
			  WHERE status IN `+dataImportRunnableSQL+` AND kind NOT IN `+dataImportUploadKindsSQL+`
			    AND COALESCE(progressed_at, created_at) < now() - make_interval(secs => $2)),
			(SELECT count(*) FROM data_import_revocations WHERE next_attempt_at < now() - make_interval(secs => $1)),
			(SELECT count(*) FROM data_imports WHERE `+abandonedUploadWhere("", "$3")+`)`,
		dataImportOverdueAfter.Seconds(), DataImportStallAfter.Seconds(),
		(DataImportUploadAbandonAfter+dataImportOverdueAfter).Seconds(),
	).Scan(&h.Active, &h.ExpiryOverdue, &h.Stalled, &h.RevocationsOverdue, &h.AbandonOverdue)
	if err != nil {
		return h, fmt.Errorf("get data import health: %w", err)
	}
	return h, nil
}

// setPartialImportThrough makes a failed import's rows visible, labelled partial, through the
// last day it FULLY imported (design §3.3: failed keeps its rows). A day is fully imported when
// no step still ahead of the cursor covers it, and the plan covers the range without a gap
// (StoreDataImportPlan), so the bound is the day before the earliest start among those steps,
// or range_end when none is left. NULL when no day is whole or nothing reached the headline
// table, which is exactly "no visible import".
//
// 🔑 THE PLAN, NOT THE HEADLINE TABLE, DECIDES. max(imported_daily.date) claimed any day the
// daily report had reached, even when the same chunk's other reports (pages, countries, …) had
// not run yet — partial history presented as a trustworthy prefix. Reading the steps still ahead
// makes the bound correct whatever order a plan runs in; the calendar-order contract is what
// makes it USEFUL, since a plan that runs every chunk's daily report first leaves no whole day
// behind a failure. A step with no readable start is taken to cover the whole range.
func setPartialImportThrough(ctx context.Context, tx *sql.Tx, importID, siteID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE sites SET import_through = (
			SELECT CASE
				WHEN NOT EXISTS (SELECT 1 FROM imported_daily WHERE import_id = di.id) THEN NULL
				WHEN r.first_open IS NULL THEN di.range_end
				WHEN r.first_open <= di.range_start THEN NULL
				ELSE r.first_open - 1
			END
			FROM data_imports di
			CROSS JOIN LATERAL (
				SELECT min(COALESCE(
					CASE WHEN s.step->>'start' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' THEN (s.step->>'start')::date END,
					di.range_start)) AS first_open
				FROM jsonb_array_elements(COALESCE(di.plan_json, '[]'::jsonb)) WITH ORDINALITY AS s(step, n)
				WHERE s.n > di.cursor_step) r
			WHERE di.id = $2)
		WHERE id = $1`, siteID, importID); err != nil {
		return fmt.Errorf("partial import_through: %w", err)
	}
	return nil
}

func isRunnableStatus(s string) bool {
	return s == DataImportPending || s == DataImportRunning || s == DataImportWaiting
}

func oneRowOrStale(res sql.Result, what string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: rows affected: %w", what, err)
	}
	if n == 0 {
		return ErrDataImportStale
	}
	return nil
}

// foldImportedRows validates a result and sums rows that share a primary key, so one multi-row
// upsert never touches the same key twice (Postgres refuses that outright). A nullable count
// stays NULL if any contributor lacks it: a partial sum presented as a count would be an
// undercount nobody could see.
func foldImportedRows(in ImportedRows) (ImportedRows, error) {
	var out ImportedRows

	dailyAt := map[string]int{}
	for _, r := range in.Daily {
		if i, ok := dailyAt[r.Date]; ok {
			d := &out.Daily[i]
			d.Visitors += r.Visitors
			d.Visits += r.Visits
			d.Pageviews += r.Pageviews
			d.SrcBounces = sumNullable(d.SrcBounces, r.SrcBounces)
			d.SrcEngagementSeconds = sumNullable(d.SrcEngagementSeconds, r.SrcEngagementSeconds)
			continue
		}
		dailyAt[r.Date] = len(out.Daily)
		out.Daily = append(out.Daily, r)
	}

	monthlyAt := map[string]int{}
	for _, r := range in.Monthly {
		if i, ok := monthlyAt[r.Month]; ok {
			m := &out.Monthly[i]
			m.Visitors += r.Visitors
			m.FullMonth = m.FullMonth && r.FullMonth
			continue
		}
		monthlyAt[r.Month] = len(out.Monthly)
		out.Monthly = append(out.Monthly, r)
	}

	type acqKey struct{ date, source, medium, campaign, referrer string }
	acqAt := map[acqKey]int{}
	for _, r := range in.Acquisition {
		k := acqKey{r.Date, r.SrcSource, r.SrcMedium, r.SrcCampaign, r.Referrer}
		if i, ok := acqAt[k]; ok {
			a := &out.Acquisition[i]
			a.Visitors += r.Visitors
			a.Visits += r.Visits
			a.Pageviews += r.Pageviews
			continue
		}
		acqAt[k] = len(out.Acquisition)
		out.Acquisition = append(out.Acquisition, r)
	}

	type dimKey struct{ dimension, date, parent, value string }
	dimAt := map[dimKey]int{}
	for _, r := range in.Dimensions {
		if !isImportedDimension(r.Dimension) {
			return ImportedRows{}, fmt.Errorf("unknown imported dimension %q", r.Dimension)
		}
		k := dimKey{r.Dimension, r.Date, r.Parent, r.Value}
		if i, ok := dimAt[k]; ok {
			d := &out.Dimensions[i]
			d.Visitors += r.Visitors
			d.Visits = sumNullable(d.Visits, r.Visits)
			d.Pageviews = sumNullable(d.Pageviews, r.Pageviews)
			continue
		}
		dimAt[k] = len(out.Dimensions)
		out.Dimensions = append(out.Dimensions, r)
	}

	// * Keyed by the SOURCE name (migration 201's primary key): two source events mapped to one Pulse
	// * name stay two rows, and the read sums them by name.
	type eventKey struct{ date, source string }
	eventAt := map[eventKey]int{}
	for _, r := range in.Events {
		k := eventKey{r.Date, r.SourceName}
		if i, ok := eventAt[k]; ok {
			e := &out.Events[i]
			if e.Name != r.Name {
				return ImportedRows{}, fmt.Errorf("imported event %q on %s is mapped to both %q and %q", r.SourceName, r.Date, e.Name, r.Name)
			}
			e.Count += r.Count
			e.Visitors = sumNullable(e.Visitors, r.Visitors)
			continue
		}
		eventAt[k] = len(out.Events)
		out.Events = append(out.Events, r)
	}
	return out, nil
}

func isImportedDimension(name string) bool {
	for _, d := range ImportedDimensionNames {
		if d == name {
			return true
		}
	}
	return false
}

func sumNullable[T int | int64](a, b *T) *T {
	if a == nil || b == nil {
		return nil
	}
	s := *a + *b
	return &s
}

// upsertRows writes rows as multi-row INSERT … ON CONFLICT DO UPDATE statements of at most
// importUpsertChunk rows. $1/$2 are the import and site ids every row shares; each row binds
// `width` more parameters, in `args(i)`'s order.
func upsertRows(ctx context.Context, tx *sql.Tx, table, head, conflict string, importID, siteID string,
	n, width int, args func(i int) []any) error {
	for start := 0; start < n; start += importUpsertChunk {
		end := min(start+importUpsertChunk, n)
		var b strings.Builder
		params := make([]any, 0, 2+(end-start)*width)
		params = append(params, importID, siteID)
		b.WriteString(`INSERT INTO ` + table + ` ` + head + ` VALUES `)
		for i := start; i < end; i++ {
			if i > start {
				b.WriteString(", ")
			}
			b.WriteString("($1, $2")
			for j := 0; j < width; j++ {
				fmt.Fprintf(&b, ", $%d", len(params)+j+1)
			}
			b.WriteString(")")
			params = append(params, args(i)...)
		}
		b.WriteString(` ON CONFLICT ` + conflict)
		if _, err := tx.ExecContext(ctx, b.String(), params...); err != nil {
			// * 22003 numeric_value_out_of_range: a count past its INT column, as inserted or as
			// * added to the stored one. The input's fault, never a server fault (PULSE-107 red team:
			// * it surfaced as a 500 on every retry of the batch).
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "22003" {
				return fmt.Errorf("upsert %s: %w: %w", table, ErrDataImportCountOutOfRange, err)
			}
			return fmt.Errorf("upsert %s: %w", table, err)
		}
	}
	return nil
}

// upsertMode is how an upsert treats a key already stored.
type upsertMode int

const (
	// upsertReplace overwrites the stored counts: a pulled page replayed, or re-fetched, carries the
	// whole truth for its keys (ApplyDataImportStep).
	upsertReplace upsertMode = iota
	// upsertAdd adds to them (ApplyDataImportBatch). Server-side normalisation can merge two keys the
	// browser sent apart — `www.google.com` and `google.com`, a trailing slash, a page-rule group —
	// and they can arrive in different batches, where a replace would keep only the last. The cursor
	// guard applies each batch exactly once, so adding counts nothing twice (design §3.12b M2-d). A
	// nullable count stays NULL once either side lacks it, as foldImportedRows does within a batch.
	upsertAdd
)

func upsertImportedDaily(ctx context.Context, tx *sql.Tx, importID, siteID string, rows []ImportedDaily, mode upsertMode) error {
	set := `visitors = EXCLUDED.visitors, visits = EXCLUDED.visits,
			pageviews = EXCLUDED.pageviews, src_bounces = EXCLUDED.src_bounces,
			src_engagement_seconds = EXCLUDED.src_engagement_seconds`
	if mode == upsertAdd {
		set = `visitors = imported_daily.visitors + EXCLUDED.visitors, visits = imported_daily.visits + EXCLUDED.visits,
			pageviews = imported_daily.pageviews + EXCLUDED.pageviews,
			src_bounces = imported_daily.src_bounces + EXCLUDED.src_bounces,
			src_engagement_seconds = imported_daily.src_engagement_seconds + EXCLUDED.src_engagement_seconds`
	}
	return upsertRows(ctx, tx, "imported_daily",
		`(import_id, site_id, date, visitors, visits, pageviews, src_bounces, src_engagement_seconds)`,
		`(import_id, date) DO UPDATE SET `+set,
		importID, siteID, len(rows), 6, func(i int) []any {
			r := rows[i]
			return []any{r.Date, r.Visitors, r.Visits, r.Pageviews, r.SrcBounces, r.SrcEngagementSeconds}
		})
}

// upsertImportedMonthly always REPLACES: a month's unique count cannot be summed, and its key (the
// month) is never merged by normalisation (design §3.12b M2-r).
func upsertImportedMonthly(ctx context.Context, tx *sql.Tx, importID, siteID string, rows []ImportedMonthly) error {
	return upsertRows(ctx, tx, "imported_monthly",
		`(import_id, site_id, month, visitors, full_month)`,
		`(import_id, month) DO UPDATE SET visitors = EXCLUDED.visitors, full_month = EXCLUDED.full_month`,
		importID, siteID, len(rows), 3, func(i int) []any {
			r := rows[i]
			return []any{r.Month, r.Visitors, r.FullMonth}
		})
}

func upsertImportedAcquisition(ctx context.Context, tx *sql.Tx, importID, siteID string, rows []ImportedAcquisition, mode upsertMode) error {
	set := `utm_source = EXCLUDED.utm_source, utm_medium = EXCLUDED.utm_medium,
			utm_campaign = EXCLUDED.utm_campaign, src_channel_group = EXCLUDED.src_channel_group,
			visitors = EXCLUDED.visitors, visits = EXCLUDED.visits, pageviews = EXCLUDED.pageviews`
	if mode == upsertAdd {
		// * The tags are not in the key: the first batch's stay, as foldImportedRows keeps the first
		// * row's within a batch.
		set = `utm_source = COALESCE(imported_acquisition.utm_source, EXCLUDED.utm_source),
			utm_medium = COALESCE(imported_acquisition.utm_medium, EXCLUDED.utm_medium),
			utm_campaign = COALESCE(imported_acquisition.utm_campaign, EXCLUDED.utm_campaign),
			visitors = imported_acquisition.visitors + EXCLUDED.visitors,
			visits = imported_acquisition.visits + EXCLUDED.visits,
			pageviews = imported_acquisition.pageviews + EXCLUDED.pageviews`
	}
	return upsertRows(ctx, tx, "imported_acquisition",
		`(import_id, site_id, date, referrer, utm_source, utm_medium, utm_campaign,
		  src_source, src_medium, src_campaign, src_channel_group, visitors, visits, pageviews)`,
		`(import_id, date, src_source, src_medium, src_campaign, referrer) DO UPDATE SET `+set,
		importID, siteID, len(rows), 12, func(i int) []any {
			r := rows[i]
			return []any{r.Date, r.Referrer, r.UTMSource, r.UTMMedium, r.UTMCampaign,
				r.SrcSource, r.SrcMedium, r.SrcCampaign, r.SrcChannelGroup, r.Visitors, r.Visits, r.Pageviews}
		})
}

func upsertImportedDimensions(ctx context.Context, tx *sql.Tx, importID, siteID string, rows []ImportedDimension, mode upsertMode) error {
	set := `visitors = EXCLUDED.visitors, visits = EXCLUDED.visits, pageviews = EXCLUDED.pageviews`
	if mode == upsertAdd {
		set = `visitors = imported_dimensions.visitors + EXCLUDED.visitors,
			visits = imported_dimensions.visits + EXCLUDED.visits,
			pageviews = imported_dimensions.pageviews + EXCLUDED.pageviews`
	}
	return upsertRows(ctx, tx, "imported_dimensions",
		`(import_id, site_id, date, dimension, parent, value, visitors, visits, pageviews)`,
		`(import_id, dimension, date, parent, value) DO UPDATE SET `+set,
		importID, siteID, len(rows), 7, func(i int) []any {
			r := rows[i]
			return []any{r.Date, r.Dimension, r.Parent, r.Value, r.Visitors, r.Visits, r.Pageviews}
		})
}

func upsertImportedEvents(ctx context.Context, tx *sql.Tx, importID, siteID string, rows []ImportedEvent, mode upsertMode) error {
	set := `name = EXCLUDED.name, visitors = EXCLUDED.visitors, count = EXCLUDED.count`
	if mode == upsertAdd {
		// * The name is not in the key: a source name maps to one Pulse name for the life of an import
		// * (M12-d), so the stored one stays, as the first row's does within a batch.
		set = `visitors = imported_events.visitors + EXCLUDED.visitors, count = imported_events.count + EXCLUDED.count`
	}
	return upsertRows(ctx, tx, "imported_events",
		`(import_id, site_id, date, name, source_name, visitors, count)`,
		`(import_id, date, source_name) DO UPDATE SET `+set,
		importID, siteID, len(rows), 5, func(i int) []any {
			r := rows[i]
			return []any{r.Date, r.Name, r.SourceName, r.Visitors, r.Count}
		})
}
