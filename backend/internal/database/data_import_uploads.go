package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// Uploaded imports: the storage half of the upload pipeline (PULSE-83 M2 / PULSE-107). Design:
// an internal note §3.12b.
//
// 🔑 THE BROWSER PARSES; PULSE RECEIVES ONLY PER-DAY AGGREGATES (ruling D9). An upload is
// created already planned (CreateUploadDataImport, straight to pending), then fed one batch per
// (step, part) by the customer's browser (ApplyDataImportBatch). The worker never steps it
// (ListDueDataImports excludes the upload kinds) and fails it as upload_abandoned when no batch has
// arrived for a day (AbandonUploadDataImport), keeping its rows.
//
// 🔑 THE CURSOR IS M1'S. cursor_step is the plan step and cursor_offset the part within it, advanced
// in the transaction that writes the batch's rows, so a batch applies EXACTLY ONCE however often the
// browser retries it or however many tabs send it at once. The last part completes the import in
// the same transaction (CompleteDataImport's own statement), so there is no second completion signal.

// Upload plan caps (design §3.12b M2-c). A plan past them is refused with ErrDataImportPlanTooLarge.
const (
	DataImportMaxPlanSteps    = 5000
	DataImportMaxPartsPerStep = 50
	DataImportMaxPlanParts    = 10000
)

// The cardinality cap (design §3.12b M2-k): at most this many distinct values are stored per day and
// dimension, and at most this many acquisition tuples per day, across every batch of an import. The
// rest are folded into a real DataImportOtherValue row, counted, never dropped.
const (
	DataImportMaxValuesPerDimensionDay = 1000
	DataImportMaxAcquisitionPerDay     = 1000
	// DataImportMaxEventsPerDay is the events table's cap (PULSE-120 M12-g, §3.12m12b.3): at most this
	// many source event names per day besides (other).
	DataImportMaxEventsPerDay = 1000
	// DataImportOtherValue is the (other) row a fold writes: the dimension's value, or the
	// acquisition tuple's referrer (its src_* empty). A source's own (other) row is the same row.
	DataImportOtherValue = "(other)"
)

// UploadStep is one step of an upload's plan: a contiguous day range on the source's calendar whose
// rows arrive in Parts batches. It is plan_json's element as stored, a bare JSON array of these:
// "start" and "end" are the keys parseStepWindow and setPartialImportThrough read, so a failed upload
// shows its fully uploaded days exactly as a failed pull import does.
type UploadStep struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Parts int    `json:"parts"`
}

// NewUploadDataImport is what an upload's create request fixes, all at once: the plan is final
// before the first batch, because the browser folds the whole file first (design §3.12b M2-c).
type NewUploadDataImport struct {
	SiteID string
	Source string
	// SourceTimezone is the calendar the file's days were counted in (M2-g).
	SourceTimezone string
	RangeStart     string // YYYY-MM-DD on the source's calendar
	RangeEnd       string // inclusive
	// NativeStartAt is the first counted native pageview's instant now, nil when there is none.
	NativeStartAt *time.Time
	Steps         []UploadStep
	// Upload is flags.upload: the browser's {fingerprint, totals, skipped, visits_are_visitors},
	// kept for display, audit and the fingerprint comparison, never trusted for anything else.
	Upload json.RawMessage
	// StartedByUserID is the member whose request created the upload (migration 198, M13-f): who its
	// notifications are addressed to. Nil stores NULL, which M13 reads as "the starter is gone".
	StartedByUserID *string
}

// CreateUploadDataImport creates an upload import straight in pending, planned, in ONE statement: it
// never sits in awaiting_property, holds no credential and has no connector. The plan is asserted
// with the same contract StoreDataImportPlan asserts (checkDataImportPlan, here with the steps
// required to TILE the range) plus the upload caps, and the range against the native boundary
// (checkNativeOverlap). Returns ErrDataImportExists when the site already has a non-cancelled
// import, ErrDataImportInvalidPlan / ErrDataImportPlanTooLarge for a refused plan, and
// ErrDataImportNativeOverlap for a range reaching a native day.
//
// next_attempt_at stays NULL for the life of the import: nothing schedules an upload. progressed_at
// starts now, so an upload no batch ever reaches is abandoned a day after it was created.
func (c *Client) CreateUploadDataImport(ctx context.Context, in NewUploadDataImport) (*DataImport, error) {
	kind, ok := sourceid.KindOf(in.Source)
	if !ok || !sourceid.IsUploadKind(kind) {
		return nil, fmt.Errorf("create upload import: %q is not an upload source", in.Source)
	}
	if err := checkUploadPlanSize(in.Steps); err != nil {
		return nil, fmt.Errorf("create upload import: %w", err)
	}
	steps := make([]json.RawMessage, len(in.Steps))
	for i, s := range in.Steps {
		b, err := json.Marshal(s)
		if err != nil {
			return nil, fmt.Errorf("create upload import: encode step %d: %w", i, err)
		}
		steps[i] = b
	}
	end, err := checkDataImportPlan(in.RangeStart, in.RangeEnd, steps, true)
	if err != nil {
		return nil, fmt.Errorf("create upload import: %w", err)
	}
	if err := checkNativeOverlap(in.SourceTimezone, in.NativeStartAt, end); err != nil {
		return nil, fmt.Errorf("create upload import: %w", err)
	}
	upload := in.Upload
	if len(upload) == 0 || !json.Valid(upload) {
		return nil, errors.New("create upload import: flags.upload must be a JSON object")
	}
	plan, err := json.Marshal(steps)
	if err != nil {
		return nil, fmt.Errorf("create upload import: encode plan: %w", err)
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var id string
	err = c.getDB().QueryRowContext(ctx, `
		INSERT INTO data_imports (site_id, source, kind, status, source_timezone, range_start, range_end,
		                          native_start_at, plan_json, steps_total, cursor_step, cursor_offset,
		                          progressed_at, flags, started_by_user_id)
		VALUES ($1, $2, $3, 'pending', $4, $5, $6, $7, $8, $9, 0, 0, now(), jsonb_build_object('upload', $10::jsonb), $11)
		RETURNING id`,
		in.SiteID, in.Source, kind, in.SourceTimezone, in.RangeStart, in.RangeEnd, in.NativeStartAt,
		plan, len(steps), []byte(upload), in.StartedByUserID,
	).Scan(&id)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == "data_imports_one_per_site" {
			return nil, ErrDataImportExists
		}
		return nil, fmt.Errorf("create upload import: %w", err)
	}
	return c.GetDataImport(ctx, id)
}

// checkUploadPlanSize refuses a step with no part (ErrDataImportInvalidPlan) and a plan past the
// caps (ErrDataImportPlanTooLarge).
func checkUploadPlanSize(steps []UploadStep) error {
	if len(steps) > DataImportMaxPlanSteps {
		return fmt.Errorf("%w: %d steps, at most %d", ErrDataImportPlanTooLarge, len(steps), DataImportMaxPlanSteps)
	}
	total := 0
	for i, s := range steps {
		if s.Parts < 1 {
			return fmt.Errorf("%w: step %d has %d parts, at least 1", ErrDataImportInvalidPlan, i, s.Parts)
		}
		if s.Parts > DataImportMaxPartsPerStep {
			return fmt.Errorf("%w: step %d has %d parts, at most %d", ErrDataImportPlanTooLarge, i, s.Parts, DataImportMaxPartsPerStep)
		}
		total += s.Parts
	}
	if total > DataImportMaxPlanParts {
		return fmt.Errorf("%w: %d parts, at most %d", ErrDataImportPlanTooLarge, total, DataImportMaxPlanParts)
	}
	return nil
}

// DecodeUploadSteps reads an upload import's plan back.
func DecodeUploadSteps(plan []json.RawMessage) ([]UploadStep, error) {
	out := make([]UploadStep, len(plan))
	for i, raw := range plan {
		if err := json.Unmarshal(raw, &out[i]); err != nil {
			return nil, fmt.Errorf("decode upload step %d: %w", i, err)
		}
	}
	return out, nil
}

// GetSiteDataImportByID returns the import with this id ON THIS SITE, whatever its status, or nil.
//
// 🔴 THE ONE LOOKUP A /sites/:id/data-imports/:importId HANDLER MAY USE (design §3.12b M2-f). The site
// check proves only that the caller may see :id; GetDataImport(:importId) would then read — and let
// the caller write — another organization's import. Scoped here, a foreign id is simply absent.
func (c *Client) GetSiteDataImportByID(ctx context.Context, importID, siteID string) (*DataImport, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	d, err := scanDataImport(c.getDB().QueryRowContext(ctx,
		`SELECT `+dataImportColumns+dataImportFrom+` WHERE di.id = $1 AND di.site_id = $2`, importID, siteID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get site data import by id: %w", err)
	}
	return d, nil
}

// FirstCountedPageviewAt is the instant of the site's first counted native pageview NOW (nil when it
// has none): where Pulse-measured history starts. firstCountedPageview's one definition, exported for
// the upload pipeline, which re-reads it on every batch — Pulse may have been installed mid-upload,
// or a released conviction may have moved it earlier since the plan was made.
func (c *Client) FirstCountedPageviewAt(ctx context.Context, siteID string) (*time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	first, err := c.firstCountedPageview(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("first counted pageview: %w", err)
	}
	if !first.Valid {
		return nil, nil
	}
	t := first.Time
	return &t, nil
}

// DataImportBatch is one uploaded batch, already validated and normalised by the upload pipeline.
type DataImportBatch struct {
	ImportID string
	// SiteID scopes the write: a batch names its import AND its site, and the guard checks both.
	SiteID string
	// Step and Part are the cursor the batch was built for. It applies only there.
	Step int
	Part int
	// Fingerprint must equal the one stored at create (flags.upload.fingerprint): the server, not only
	// the browser, refuses a different file's batches.
	Fingerprint string
	Rows        ImportedRows
	// Skipped is what the pipeline dropped from this batch, by reason; summed into flags.skipped with
	// the cardinality cap's folds, in the same transaction.
	Skipped map[string]int
}

// DataImportBatchResult is what an applied batch left.
type DataImportBatchResult struct {
	// Next is where the next batch starts ((step, part)); Step == StepsTotal once the plan is done.
	Next       DataImportCursor
	StepsTotal int
	// Status is running, or completed when this batch was the last.
	Status string
	// Folded counts rows the cardinality cap folded into (other), per table; they are counted under
	// SkipFoldedIntoOther rather than as applied.
	FoldedDimensions  int
	FoldedAcquisition int
	FoldedEvents      int
}

// SkipFoldedIntoOther is the flags.skipped reason under which the cardinality cap counts the rows it
// folded into (other): their counts are kept in the (other) row, but not under their own value.
const SkipFoldedIntoOther = "folded_into_other"

// ApplyDataImportBatch writes one uploaded batch and advances the cursor past it, in ONE transaction
// (design §3.12b M2-d, M2-i):
//
//   - the guard: the import is on this site, an upload, at exactly (Step, Part), under the stored
//     fingerprint, and pending, running — or failed as upload_abandoned, which the same statement
//     REVIVES to running with its error cleared (M2-j). Anything else is ErrDataImportStale and
//     nothing is written, so a batch retried, or sent by two tabs at once, applies exactly once;
//   - the cursor moves to (Step, Part+1), or (Step+1, 0) after the step's last part; the first batch
//     moves pending to running and sets started_at; progressed_at moves; next_attempt_at stays NULL;
//   - the cardinality cap folds what the import may not store into (other) (capUploadRows);
//   - the rows are upserted ADDITIVELY (upsertAdd) — monthly rows replace;
//   - the skip counts are summed into flags.skipped;
//   - after the plan's last part, CompleteDataImport's statement completes the import and sets
//     sites.import_through = range_end. Until then a revived upload keeps the partial import_through
//     it failed with, so the days it resumes are not shown before they are whole.
func (c *Client) ApplyDataImportBatch(ctx context.Context, b DataImportBatch) (*DataImportBatchResult, error) {
	rows, err := foldImportedRows(b.Rows)
	if err != nil {
		return nil, fmt.Errorf("apply data import batch: %w", err)
	}
	ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("apply data import batch: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res := &DataImportBatchResult{Status: DataImportRunning}
	var skippedRaw []byte
	// * Every SET expression reads the row as it was BEFORE this statement, so both CASEs test the
	// * old cursor against the old step's part count.
	err = tx.QueryRowContext(ctx, `
		UPDATE data_imports SET
			cursor_step   = CASE WHEN cursor_offset + 1 >= (plan_json -> cursor_step ->> 'parts')::int
			                     THEN cursor_step + 1 ELSE cursor_step END,
			cursor_offset = CASE WHEN cursor_offset + 1 >= (plan_json -> cursor_step ->> 'parts')::int
			                     THEN 0 ELSE cursor_offset + 1 END,
			status        = 'running',
			started_at    = COALESCE(started_at, now()),
			progressed_at = now(),
			error_code    = NULL,
			finished_at   = NULL
		WHERE id = $1 AND site_id = $2 AND kind IN `+dataImportUploadKindsSQL+`
		  AND cursor_step = $3 AND cursor_offset = $4 AND cursor_step < steps_total
		  AND flags -> 'upload' ->> 'fingerprint' = $5
		  AND (status IN ('pending', 'running') OR (status = 'failed' AND error_code = $6))
		RETURNING cursor_step, cursor_offset, steps_total, COALESCE(flags -> 'skipped', '{}'::jsonb)`,
		b.ImportID, b.SiteID, b.Step, b.Part, b.Fingerprint, DataImportErrUploadAbandoned,
	).Scan(&res.Next.Step, &res.Next.Offset, &res.StepsTotal, &skippedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDataImportStale
	}
	if err != nil {
		return nil, fmt.Errorf("apply data import batch: advance cursor: %w", err)
	}

	// * The cap reads what earlier batches stored. The UPDATE above holds this import's row lock
	// * until commit, and every batch takes it first, so no other batch writes this import meanwhile.
	rows, res.FoldedDimensions, res.FoldedAcquisition, err = capUploadRows(ctx, tx, b.ImportID, rows)
	if err != nil {
		return nil, fmt.Errorf("apply data import batch: %w", err)
	}
	rows.Events, res.FoldedEvents, err = capUploadEvents(ctx, tx, b.ImportID, rows.Events)
	if err != nil {
		return nil, fmt.Errorf("apply data import batch: %w", err)
	}
	if err := upsertImportedDaily(ctx, tx, b.ImportID, b.SiteID, rows.Daily, upsertAdd); err != nil {
		return nil, err
	}
	if err := upsertImportedMonthly(ctx, tx, b.ImportID, b.SiteID, rows.Monthly); err != nil {
		return nil, err
	}
	if err := upsertImportedAcquisition(ctx, tx, b.ImportID, b.SiteID, rows.Acquisition, upsertAdd); err != nil {
		return nil, err
	}
	if err := upsertImportedDimensions(ctx, tx, b.ImportID, b.SiteID, rows.Dimensions, upsertAdd); err != nil {
		return nil, err
	}
	if err := upsertImportedEvents(ctx, tx, b.ImportID, b.SiteID, rows.Events, upsertAdd); err != nil {
		return nil, err
	}

	add := map[string]int{}
	for k, v := range b.Skipped {
		if v > 0 {
			add[k] += v
		}
	}
	if n := res.FoldedDimensions + res.FoldedAcquisition + res.FoldedEvents; n > 0 {
		add[SkipFoldedIntoOther] += n
	}
	if len(add) > 0 {
		skipped := map[string]int{}
		if err := json.Unmarshal(skippedRaw, &skipped); err != nil {
			return nil, fmt.Errorf("apply data import batch: decode flags.skipped: %w", err)
		}
		for k, v := range add {
			skipped[k] += v
		}
		encoded, err := json.Marshal(skipped)
		if err != nil {
			return nil, fmt.Errorf("apply data import batch: encode flags.skipped: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE data_imports SET flags = jsonb_set(flags, '{skipped}', $2::jsonb) WHERE id = $1`,
			b.ImportID, encoded); err != nil {
			return nil, fmt.Errorf("apply data import batch: flags.skipped: %w", err)
		}
	}

	if res.Next.Step >= res.StepsTotal {
		if err := completeDataImportTx(ctx, tx, b.ImportID); err != nil {
			return nil, fmt.Errorf("apply data import batch: %w", err)
		}
		res.Status = DataImportCompleted
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("apply data import batch: commit: %w", err)
	}
	return res, nil
}

// capUploadRows enforces the cardinality cap (design §3.12b M2-k) against what the import already
// stores, so it holds across batches and not only within one: per (day, dimension) at most
// DataImportMaxValuesPerDimensionDay values besides (other), and per day at most
// DataImportMaxAcquisitionPerDay acquisition tuples besides the (other) one. A value already stored
// always stays itself (adding to it stores nothing new); new values are kept by visitors, then
// pageviews (or visits), then key, and the rest are folded into (other) and counted. rows must be
// folded (foldImportedRows): every key once. Returns the capped rows, folded again.
func capUploadRows(ctx context.Context, tx *sql.Tx, importID string, rows ImportedRows) (ImportedRows, int, int, error) {
	dims, foldedDims, err := capUploadDimensions(ctx, tx, importID, rows.Dimensions)
	if err != nil {
		return rows, 0, 0, err
	}
	acq, foldedAcq, err := capUploadAcquisition(ctx, tx, importID, rows.Acquisition)
	if err != nil {
		return rows, 0, 0, err
	}
	if foldedDims == 0 && foldedAcq == 0 {
		return rows, 0, 0, nil
	}
	rows.Dimensions, rows.Acquisition = dims, acq
	out, err := foldImportedRows(rows)
	if err != nil {
		return rows, 0, 0, err
	}
	return out, foldedDims, foldedAcq, nil
}

func capUploadDimensions(ctx context.Context, tx *sql.Tx, importID string, in []ImportedDimension) ([]ImportedDimension, int, error) {
	type group struct{ date, dimension string }
	named := map[group][]int{}
	var order []group
	for i, r := range in {
		if r.Value == DataImportOtherValue {
			continue
		}
		g := group{r.Date, r.Dimension}
		if _, ok := named[g]; !ok {
			order = append(order, g)
		}
		named[g] = append(named[g], i)
	}
	if len(named) == 0 {
		return in, 0, nil
	}

	// * How many values each touched (day, dimension) already stores, besides (other).
	dimsArg, datesArg := make([]string, len(order)), make([]string, len(order))
	for i, g := range order {
		dimsArg[i], datesArg[i] = g.dimension, g.date
	}
	stored := map[group]int{}
	rs, err := tx.QueryContext(ctx, `
		SELECT to_char(d.date, 'YYYY-MM-DD'), d.dimension, count(*)
		FROM imported_dimensions d
		JOIN unnest($2::text[], $3::date[]) AS k(dimension, date) ON d.dimension = k.dimension AND d.date = k.date
		WHERE d.import_id = $1 AND d.value <> $4
		GROUP BY 1, 2`, importID, pq.Array(dimsArg), pq.Array(datesArg), DataImportOtherValue)
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: count stored values: %w", err)
	}
	for rs.Next() {
		var g group
		var n int
		if err := rs.Scan(&g.date, &g.dimension, &n); err != nil {
			_ = rs.Close()
			return nil, 0, fmt.Errorf("cardinality cap: scan stored values: %w", err)
		}
		stored[g] = n
	}
	err = rs.Err()
	_ = rs.Close()
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: iterate stored values: %w", err)
	}

	// * Only a group that could pass the cap needs to know which of its values are already stored.
	var over []group
	for _, g := range order {
		if stored[g]+len(named[g]) > DataImportMaxValuesPerDimensionDay {
			over = append(over, g)
		}
	}
	if len(over) == 0 {
		return in, 0, nil
	}
	type key struct{ date, dimension, parent, value string }
	var kd, kt, kp, kv []string
	for _, g := range over {
		for _, i := range named[g] {
			kd, kt, kp, kv = append(kd, in[i].Dimension), append(kt, in[i].Date), append(kp, in[i].Parent), append(kv, in[i].Value)
		}
	}
	exists := map[key]bool{}
	rs, err = tx.QueryContext(ctx, `
		SELECT to_char(d.date, 'YYYY-MM-DD'), d.dimension, d.parent, d.value
		FROM imported_dimensions d
		JOIN unnest($2::text[], $3::date[], $4::text[], $5::text[]) AS k(dimension, date, parent, value)
		  ON d.dimension = k.dimension AND d.date = k.date AND d.parent = k.parent AND d.value = k.value
		WHERE d.import_id = $1`, importID, pq.Array(kd), pq.Array(kt), pq.Array(kp), pq.Array(kv))
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: stored keys: %w", err)
	}
	for rs.Next() {
		var k key
		if err := rs.Scan(&k.date, &k.dimension, &k.parent, &k.value); err != nil {
			_ = rs.Close()
			return nil, 0, fmt.Errorf("cardinality cap: scan stored keys: %w", err)
		}
		exists[k] = true
	}
	err = rs.Err()
	_ = rs.Close()
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: iterate stored keys: %w", err)
	}

	drop := map[int]bool{}
	var others []ImportedDimension
	folded := 0
	for _, g := range over {
		var fresh []int
		for _, i := range named[g] {
			r := in[i]
			if !exists[key{r.Date, r.Dimension, r.Parent, r.Value}] {
				fresh = append(fresh, i)
			}
		}
		room := max(DataImportMaxValuesPerDimensionDay-stored[g], 0)
		if len(fresh) <= room {
			continue
		}
		sort.SliceStable(fresh, func(a, b int) bool {
			x, y := in[fresh[a]], in[fresh[b]]
			if x.Visitors != y.Visitors {
				return x.Visitors > y.Visitors
			}
			if xp, yp := derefInt(x.Pageviews), derefInt(y.Pageviews); xp != yp {
				return xp > yp
			}
			if x.Value != y.Value {
				return x.Value < y.Value
			}
			return x.Parent < y.Parent
		})
		other := ImportedDimension{Date: g.date, Dimension: g.dimension, Value: DataImportOtherValue}
		for n, i := range fresh[room:] {
			r := in[i]
			if n == 0 {
				other.Visits, other.Pageviews = r.Visits, r.Pageviews
			} else {
				other.Visits, other.Pageviews = sumNullable(other.Visits, r.Visits), sumNullable(other.Pageviews, r.Pageviews)
			}
			other.Visitors += r.Visitors
			drop[i] = true
			folded++
		}
		others = append(others, other)
	}
	out := make([]ImportedDimension, 0, len(in)-len(drop)+len(others))
	for i, r := range in {
		if !drop[i] {
			out = append(out, r)
		}
	}
	return append(out, others...), folded, nil
}

func capUploadAcquisition(ctx context.Context, tx *sql.Tx, importID string, in []ImportedAcquisition) ([]ImportedAcquisition, int, error) {
	named := map[string][]int{}
	var order []string
	for i, r := range in {
		if r.Referrer == DataImportOtherValue {
			continue
		}
		if _, ok := named[r.Date]; !ok {
			order = append(order, r.Date)
		}
		named[r.Date] = append(named[r.Date], i)
	}
	if len(named) == 0 {
		return in, 0, nil
	}
	stored := map[string]int{}
	rs, err := tx.QueryContext(ctx, `
		SELECT to_char(date, 'YYYY-MM-DD'), count(*) FROM imported_acquisition
		WHERE import_id = $1 AND date = ANY($2::date[]) AND referrer <> $3
		GROUP BY 1`, importID, pq.Array(order), DataImportOtherValue)
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: count stored tuples: %w", err)
	}
	for rs.Next() {
		var d string
		var n int
		if err := rs.Scan(&d, &n); err != nil {
			_ = rs.Close()
			return nil, 0, fmt.Errorf("cardinality cap: scan stored tuples: %w", err)
		}
		stored[d] = n
	}
	err = rs.Err()
	_ = rs.Close()
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: iterate stored tuples: %w", err)
	}
	var over []string
	for _, d := range order {
		if stored[d]+len(named[d]) > DataImportMaxAcquisitionPerDay {
			over = append(over, d)
		}
	}
	if len(over) == 0 {
		return in, 0, nil
	}
	type key struct{ date, source, medium, campaign, referrer string }
	var kd, ks, km, kc, kr []string
	for _, d := range over {
		for _, i := range named[d] {
			r := in[i]
			kd, ks, km, kc, kr = append(kd, r.Date), append(ks, r.SrcSource), append(km, r.SrcMedium),
				append(kc, r.SrcCampaign), append(kr, r.Referrer)
		}
	}
	exists := map[key]bool{}
	rs, err = tx.QueryContext(ctx, `
		SELECT to_char(a.date, 'YYYY-MM-DD'), a.src_source, a.src_medium, a.src_campaign, a.referrer
		FROM imported_acquisition a
		JOIN unnest($2::date[], $3::text[], $4::text[], $5::text[], $6::text[])
		     AS k(date, src_source, src_medium, src_campaign, referrer)
		  ON a.date = k.date AND a.src_source = k.src_source AND a.src_medium = k.src_medium
		 AND a.src_campaign = k.src_campaign AND a.referrer = k.referrer
		WHERE a.import_id = $1`, importID, pq.Array(kd), pq.Array(ks), pq.Array(km), pq.Array(kc), pq.Array(kr))
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: stored tuples: %w", err)
	}
	for rs.Next() {
		var k key
		if err := rs.Scan(&k.date, &k.source, &k.medium, &k.campaign, &k.referrer); err != nil {
			_ = rs.Close()
			return nil, 0, fmt.Errorf("cardinality cap: scan stored tuples: %w", err)
		}
		exists[k] = true
	}
	err = rs.Err()
	_ = rs.Close()
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: iterate stored tuples: %w", err)
	}

	drop := map[int]bool{}
	var others []ImportedAcquisition
	folded := 0
	for _, d := range over {
		var fresh []int
		for _, i := range named[d] {
			r := in[i]
			if !exists[key{r.Date, r.SrcSource, r.SrcMedium, r.SrcCampaign, r.Referrer}] {
				fresh = append(fresh, i)
			}
		}
		room := max(DataImportMaxAcquisitionPerDay-stored[d], 0)
		if len(fresh) <= room {
			continue
		}
		sort.SliceStable(fresh, func(a, b int) bool {
			x, y := in[fresh[a]], in[fresh[b]]
			if x.Visitors != y.Visitors {
				return x.Visitors > y.Visitors
			}
			if x.Visits != y.Visits {
				return x.Visits > y.Visits
			}
			if x.Referrer != y.Referrer {
				return x.Referrer < y.Referrer
			}
			if x.SrcSource != y.SrcSource {
				return x.SrcSource < y.SrcSource
			}
			if x.SrcMedium != y.SrcMedium {
				return x.SrcMedium < y.SrcMedium
			}
			return x.SrcCampaign < y.SrcCampaign
		})
		other := ImportedAcquisition{Date: d, Referrer: DataImportOtherValue}
		for _, i := range fresh[room:] {
			r := in[i]
			other.Visitors += r.Visitors
			other.Visits += r.Visits
			other.Pageviews += r.Pageviews
			drop[i] = true
			folded++
		}
		others = append(others, other)
	}
	out := make([]ImportedAcquisition, 0, len(in)-len(drop)+len(others))
	for i, r := range in {
		if !drop[i] {
			out = append(out, r)
		}
	}
	return append(out, others...), folded, nil
}

// capUploadEvents is the events table's cardinality cap (PULSE-120 M12-g, §3.12m12b.3) against what
// the import already stores, so it holds across batches: per day at most DataImportMaxEventsPerDay
// source names besides (other). The browser's capGroup applies the same rule before sending; this is
// the server's re-check (D9). A name already stored stays itself; new names are kept by count, then
// visitors, then name, and the rest fold into the day's (other) row, counted. in must be folded.
func capUploadEvents(ctx context.Context, tx *sql.Tx, importID string, in []ImportedEvent) ([]ImportedEvent, int, error) {
	dates := map[string]int{}
	var order []string
	for _, r := range in {
		if r.SourceName == DataImportOtherValue {
			continue
		}
		if _, ok := dates[r.Date]; !ok {
			order = append(order, r.Date)
		}
		dates[r.Date]++
	}
	if len(order) == 0 {
		return in, 0, nil
	}
	stored := map[string]int{}
	rs, err := tx.QueryContext(ctx, `
		SELECT to_char(date, 'YYYY-MM-DD'), count(*) FROM imported_events
		WHERE import_id = $1 AND date = ANY($2::date[]) AND source_name <> $3
		GROUP BY 1`, importID, pq.Array(order), DataImportOtherValue)
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: count stored events: %w", err)
	}
	for rs.Next() {
		var d string
		var n int
		if err := rs.Scan(&d, &n); err != nil {
			_ = rs.Close()
			return nil, 0, fmt.Errorf("cardinality cap: scan stored events: %w", err)
		}
		stored[d] = n
	}
	err = rs.Err()
	_ = rs.Close()
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: iterate stored events: %w", err)
	}
	var over []string
	for _, d := range order {
		if stored[d]+dates[d] > DataImportMaxEventsPerDay {
			over = append(over, d)
		}
	}
	if len(over) == 0 {
		return in, 0, nil
	}
	var kd, ks []string
	for _, r := range in {
		if r.SourceName != DataImportOtherValue {
			kd, ks = append(kd, r.Date), append(ks, r.SourceName)
		}
	}
	type key struct{ date, source string }
	exists := map[key]bool{}
	rs, err = tx.QueryContext(ctx, `
		SELECT to_char(e.date, 'YYYY-MM-DD'), e.source_name FROM imported_events e
		JOIN unnest($2::date[], $3::text[]) AS k(date, source_name) ON e.date = k.date AND e.source_name = k.source_name
		WHERE e.import_id = $1`, importID, pq.Array(kd), pq.Array(ks))
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: stored events: %w", err)
	}
	for rs.Next() {
		var k key
		if err := rs.Scan(&k.date, &k.source); err != nil {
			_ = rs.Close()
			return nil, 0, fmt.Errorf("cardinality cap: scan stored events: %w", err)
		}
		exists[k] = true
	}
	err = rs.Err()
	_ = rs.Close()
	if err != nil {
		return nil, 0, fmt.Errorf("cardinality cap: iterate stored events: %w", err)
	}
	out, folded := capEvents(in, func(d string) int { return stored[d] }, func(d, source string) bool { return exists[key{d, source}] })
	return out, folded, nil
}

// CapImportedEvents is the events cap for rows that have nothing stored to count against — a pulled
// step, whose days are whole in one step (dataimport.Adapter): at most DataImportMaxEventsPerDay
// source names per day besides (other), the rest folded into (other) by the same ranking. Returns
// the capped rows and how many source names it folded.
func CapImportedEvents(in []ImportedEvent) ([]ImportedEvent, int) {
	return capEvents(in, func(string) int { return 0 }, func(string, string) bool { return false })
}

// capEvents is the one ranking both caps share: per day, the names over the room left (the cap less
// what storedOn says the day already holds) fold into the day's (other) row, least counted first to
// go; a name already stored (exists) is never folded, because adding to it stores nothing new.
func capEvents(in []ImportedEvent, storedOn func(date string) int, exists func(date, source string) bool) ([]ImportedEvent, int) {
	fresh := map[string][]int{}
	var order []string
	for i, r := range in {
		if r.SourceName == DataImportOtherValue || exists(r.Date, r.SourceName) {
			continue
		}
		if _, ok := fresh[r.Date]; !ok {
			order = append(order, r.Date)
		}
		fresh[r.Date] = append(fresh[r.Date], i)
	}
	drop := map[int]bool{}
	var others []ImportedEvent
	folded := 0
	for _, d := range order {
		idx := fresh[d]
		room := max(DataImportMaxEventsPerDay-storedOn(d), 0)
		if len(idx) <= room {
			continue
		}
		sort.SliceStable(idx, func(a, b int) bool {
			x, y := in[idx[a]], in[idx[b]]
			if x.Count != y.Count {
				return x.Count > y.Count
			}
			if xv, yv := derefInt(x.Visitors), derefInt(y.Visitors); xv != yv {
				return xv > yv
			}
			return x.SourceName < y.SourceName
		})
		other := ImportedEvent{Date: d, Name: DataImportOtherValue, SourceName: DataImportOtherValue}
		for n, i := range idx[room:] {
			r := in[i]
			if n == 0 {
				other.Visitors = r.Visitors
			} else {
				other.Visitors = sumNullable(other.Visitors, r.Visitors)
			}
			other.Count += r.Count
			drop[i] = true
			folded++
		}
		others = append(others, other)
	}
	if folded == 0 {
		return in, 0
	}
	out := make([]ImportedEvent, 0, len(in)-len(drop)+len(others))
	for i, r := range in {
		if !drop[i] {
			out = append(out, r)
		}
	}
	// * Folded again: the day's own (other) row, if it had one, and the fold's become one row.
	rows, err := foldImportedRows(ImportedRows{Events: append(out, others...)})
	if err != nil {
		// * Unreachable: every (other) row carries the name (other).
		panic(err)
	}
	return rows.Events, folded
}

func derefInt(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}
