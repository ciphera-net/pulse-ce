package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// * StepPropertyFilter represents a property filter on an event step
type StepPropertyFilter struct {
	Key      string `json:"key"`
	Operator string `json:"operator"` // "is", "is_not", "contains", "not_contains"
	Value    string `json:"value"`
}

// * FunnelStep represents a single step in a funnel
type FunnelStep struct {
	Order           int                  `json:"order"`
	Name            string               `json:"name"`
	Value           string               `json:"value"`
	Type            string               `json:"type"`                       // e.g. "exact", "contains", "regex"
	Category        string               `json:"category,omitempty"`         // "page" (default) or "event"
	PropertyFilters []StepPropertyFilter `json:"property_filters,omitempty"` // only for event category
}

// GetCategory returns the step category, defaulting to "page" for existing steps.
func (s FunnelStep) GetCategory() string {
	if s.Category == "" {
		return "page"
	}
	return s.Category
}

// FunnelVisitCondition is one condition a visit must meet to count in a funnel (migration 291): the dashboard
// filter's own shape, every condition of a funnel to hold. Its keys are the wire's and the stored column's.
type FunnelVisitCondition struct {
	Dimension string   `json:"dimension"`
	Operator  string   `json:"operator"`
	Values    []string `json:"values"`
}

// MaxFunnelVisitConditions is how many conditions one funnel's visits may have (the editor offers as many).
const MaxFunnelVisitConditions = 10

// * Funnel represents a funnel configuration
type Funnel struct {
	ID          string       `json:"id" db:"id"`
	SiteID      string       `json:"site_id" db:"site_id"`
	Name        string       `json:"name" db:"name"`
	Description string       `json:"description" db:"description"`
	Steps       []FunnelStep `json:"steps" db:"steps"`
	// Visits are the conditions a visit must meet to count in this funnel (migration 291): every count of the
	// funnel keeps only the visits that meet all of them, on top of the page's filters (PageFilters.FunnelVisits).
	// Empty: every visit. Always an array on the wire, never null.
	Visits    []FunnelVisitCondition `json:"visits" db:"visits"`
	CreatedAt time.Time              `json:"created_at" db:"created_at"`
	UpdatedAt time.Time              `json:"updated_at" db:"updated_at"`
	// DefinitionChangedAt is when the steps were created or last changed (migration 239): a stored
	// funnel_daily day is served for this funnel only if it was computed at or after it
	// (funnels_rollup_read.go). Not on the wire.
	DefinitionChangedAt time.Time `json:"-" db:"definition_changed_at"`
}

// funnelColumns is every column a Funnel is scanned from, in scanFunnel's order.
const funnelColumns = `id, site_id, name, description, steps, created_at, updated_at, definition_changed_at, visits`

// scanFunnel scans one row of funnelColumns.
func scanFunnel(r rowScanner) (*Funnel, error) {
	var f Funnel
	var stepsJSON, visitsJSON []byte
	if err := r.Scan(&f.ID, &f.SiteID, &f.Name, &f.Description, &stepsJSON, &f.CreatedAt, &f.UpdatedAt, &f.DefinitionChangedAt, &visitsJSON); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(stepsJSON, &f.Steps); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(visitsJSON, &f.Visits); err != nil {
		return nil, err
	}
	if f.Visits == nil {
		f.Visits = []FunnelVisitCondition{}
	}
	return &f, nil
}

// VisitFilters are the funnel's visits as the readers' filter type (PageFilters.FunnelVisits): nil for every visit.
func (f *Funnel) VisitFilters() []DimensionFilter {
	return VisitFiltersOf(f.Visits)
}

// VisitFiltersOf is VisitFilters for visits not yet saved (the editor's preview): nil for every visit.
func VisitFiltersOf(v []FunnelVisitCondition) []DimensionFilter {
	if len(v) == 0 {
		return nil
	}
	out := make([]DimensionFilter, len(v))
	for i, c := range v {
		out[i] = DimensionFilter{Dimension: c.Dimension, Operator: c.Operator, Values: append([]string(nil), c.Values...)}
	}
	return out
}

// visitsJSON is the stored form of a funnel's visits: '[]' for every visit, never null.
func visitsJSON(v []FunnelVisitCondition) ([]byte, error) {
	if v == nil {
		v = []FunnelVisitCondition{}
	}
	return json.Marshal(v)
}

// funnelVisitsDefineTheSameFunnel reports whether two sets of visits keep the same visits: the same conditions in
// the same order (the editor keeps the order it shows), each with the same field, operator and values.
func funnelVisitsDefineTheSameFunnel(a, b []FunnelVisitCondition) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Dimension != y.Dimension || x.Operator != y.Operator || len(x.Values) != len(y.Values) {
			return false
		}
		for j := range x.Values {
			if x.Values[j] != y.Values[j] {
				return false
			}
		}
	}
	return true
}

// * GetFunnelsBySiteID returns all funnels for a site
func (c *Client) GetFunnelsBySiteID(ctx context.Context, siteID string) ([]*Funnel, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + funnelColumns + `
		FROM funnels
		WHERE site_id = $1
		ORDER BY name ASC
		LIMIT 100
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID)
	if err != nil {
		return nil, fmt.Errorf("get funnels by site id: %w", err)
	}
	defer rows.Close()

	var funnels []*Funnel
	for rows.Next() {
		f, err := scanFunnel(rows)
		if err != nil {
			return nil, fmt.Errorf("get funnels by site id: %w", err)
		}
		funnels = append(funnels, f)
	}
	return funnels, rows.Err()
}

// ListFunnelsTx is GetFunnelsBySiteID run against a caller-owned transaction
// instead of the pool — the PULSE-182 funnels rollup writer
// (internal/aggregator/funnels_rollup.go) needs this because the lanes
// contract requires every writer statement to go through the ONE transaction
// the shared RollupWriter loop opened (its own resource bounds and advisory
// lock apply only to that connection), never a second pool connection of its
// own. No query timeout wrapper here, unlike GetFunnelsBySiteID: the caller's
// transaction already carries its own SET LOCAL statement_timeout.
func ListFunnelsTx(ctx context.Context, tx *sql.Tx, siteID string) ([]*Funnel, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+funnelColumns+`
		FROM funnels
		WHERE site_id = $1
		ORDER BY name ASC
		LIMIT 100
	`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list funnels tx: %w", err)
	}
	defer rows.Close()

	var funnels []*Funnel
	for rows.Next() {
		f, err := scanFunnel(rows)
		if err != nil {
			return nil, fmt.Errorf("list funnels tx: %w", err)
		}
		funnels = append(funnels, f)
	}
	return funnels, rows.Err()
}

// * GetFunnelByID returns a funnel by ID (and verifies site_id if provided)
func (c *Client) GetFunnelByID(ctx context.Context, funnelID, siteID string) (*Funnel, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + funnelColumns + `
		FROM funnels
		WHERE id = $1 AND site_id = $2
	`
	f, err := scanFunnel(c.getDB().QueryRowContext(ctx, query, funnelID, siteID))
	if err != nil {
		return nil, fmt.Errorf("get funnel by id: %w", err)
	}
	return f, nil
}

// * MaxFunnelSteps is the maximum number of steps allowed in a funnel (Fix 9.1: Prevent excessive CTEs)
const MaxFunnelSteps = 8

// * CreateFunnel creates a new funnel that counts every visit.
func (c *Client) CreateFunnel(ctx context.Context, siteID, name, description string, steps []FunnelStep) (*Funnel, error) {
	return c.CreateFunnelWithVisits(ctx, siteID, name, description, steps, nil)
}

// CreateFunnelWithVisits creates a new funnel that counts only the visits meeting every condition of visits (nil or
// empty: every visit). The handler validates the conditions (internal/api, validateFunnelVisits).
func (c *Client) CreateFunnelWithVisits(ctx context.Context, siteID, name, description string, steps []FunnelStep, visits []FunnelVisitCondition) (*Funnel, error) {
	if len(steps) < 1 {
		return nil, errors.New("funnel must have at least one step")
	}
	// * Fix 9.1: Limit funnel steps to prevent performance issues with CTE queries
	if len(steps) > MaxFunnelSteps {
		return nil, fmt.Errorf("funnel cannot have more than %d steps", MaxFunnelSteps)
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if len(visits) > MaxFunnelVisitConditions {
		return nil, fmt.Errorf("a funnel's visits cannot have more than %d conditions", MaxFunnelVisitConditions)
	}
	id := uuid.New().String()
	stepsJSON, err := json.Marshal(steps)
	if err != nil {
		return nil, fmt.Errorf("create funnel: %w", err)
	}
	vJSON, err := visitsJSON(visits)
	if err != nil {
		return nil, fmt.Errorf("create funnel: %w", err)
	}

	// * Its definition_changed_at is its creation instant (the column's default), so every day stored before it is
	// * one the rollup writer's definition tier rewrites for this funnel alone (PUL-97; until then the readers'
	// * per-funnel floor reads those days live). Nothing is marked dirty here: a dirty day rewrites every funnel.
	tx, err := c.primaryDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("create funnel: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query := `
		INSERT INTO funnels (id, site_id, name, description, steps, visits)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING ` + funnelColumns
	f, err := scanFunnel(tx.QueryRowContext(ctx, query, id, siteID, name, description, stepsJSON, vJSON))
	if err != nil {
		return nil, fmt.Errorf("create funnel: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create funnel: %w", err)
	}
	return f, nil
}

// funnelStepsDefineTheSameFunnel reports whether two step lists measure the same thing: the same
// number of steps and, step by step, the same category, match type, value and property filters.
// A step's display name and its stored Order (the handlers renumber it) do not change a count.
func funnelStepsDefineTheSameFunnel(a, b []FunnelStep) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.GetCategory() != y.GetCategory() || x.Type != y.Type || x.Value != y.Value {
			return false
		}
		if len(x.PropertyFilters) != len(y.PropertyFilters) {
			return false
		}
		for j := range x.PropertyFilters {
			if x.PropertyFilters[j] != y.PropertyFilters[j] {
				return false
			}
		}
	}
	return true
}

// * UpdateFunnel updates a funnel's name, description and steps, and keeps its visits as they are.
func (c *Client) UpdateFunnel(ctx context.Context, funnelID, siteID, name, description string, steps []FunnelStep) (*Funnel, error) {
	return c.updateFunnel(ctx, funnelID, siteID, name, description, steps, nil)
}

// UpdateFunnelWithVisits updates a funnel and sets its visits (nil or empty: every visit). A change to the visits is a
// change of the funnel's definition, as a change to its steps is.
func (c *Client) UpdateFunnelWithVisits(ctx context.Context, funnelID, siteID, name, description string, steps []FunnelStep, visits []FunnelVisitCondition) (*Funnel, error) {
	if visits == nil {
		visits = []FunnelVisitCondition{}
	}
	return c.updateFunnel(ctx, funnelID, siteID, name, description, steps, &visits)
}

// updateFunnel is both: visits nil keeps the stored visits (a caller that knows nothing of them, such as today's
// Funnels page without the beta, can never clear them), a pointer sets them.
func (c *Client) updateFunnel(ctx context.Context, funnelID, siteID, name, description string, steps []FunnelStep, visits *[]FunnelVisitCondition) (*Funnel, error) {
	if len(steps) < 1 {
		return nil, errors.New("funnel must have at least one step")
	}
	// * Fix 9.1: Limit funnel steps to prevent performance issues with CTE queries
	if len(steps) > MaxFunnelSteps {
		return nil, fmt.Errorf("funnel cannot have more than %d steps", MaxFunnelSteps)
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	stepsJSON, err := json.Marshal(steps)
	if err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}

	// * A step change and the request to recompute the site's stored days commit together; a
	// * rename or a description edit changes no count and requests nothing. FOR NO KEY UPDATE, not
	// * FOR UPDATE: the rollup writer's funnel_daily inserts take FOR KEY SHARE on this row (their
	// * foreign key), which NO KEY UPDATE does not block.
	tx, err := c.primaryDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var oldStepsJSON, oldVisitsJSON []byte
	if err := tx.QueryRowContext(ctx, `SELECT steps, visits FROM funnels WHERE id = $1 AND site_id = $2 FOR NO KEY UPDATE`,
		funnelID, siteID).Scan(&oldStepsJSON, &oldVisitsJSON); err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}
	var oldSteps []FunnelStep
	if err := json.Unmarshal(oldStepsJSON, &oldSteps); err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}
	var oldVisits []FunnelVisitCondition
	if err := json.Unmarshal(oldVisitsJSON, &oldVisits); err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}
	newVisits := oldVisits
	if visits != nil {
		newVisits = *visits
	}
	if len(newVisits) > MaxFunnelVisitConditions {
		return nil, fmt.Errorf("a funnel's visits cannot have more than %d conditions", MaxFunnelVisitConditions)
	}
	vJSON, err := visitsJSON(newVisits)
	if err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}
	definitionChanged := !funnelStepsDefineTheSameFunnel(oldSteps, steps) || !funnelVisitsDefineTheSameFunnel(oldVisits, newVisits)

	query := `
		UPDATE funnels SET name = $3, description = $4, steps = $5, visits = $7, updated_at = NOW(),
		       definition_changed_at = CASE WHEN $6 THEN NOW() ELSE definition_changed_at END
		WHERE id = $1 AND site_id = $2
		RETURNING ` + funnelColumns
	f, err := scanFunnel(tx.QueryRowContext(ctx, query, funnelID, siteID, name, description, stepsJSON, definitionChanged, vJSON))
	if err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("update funnel: %w", err)
	}
	return f, nil
}

// * DeleteFunnel deletes a funnel
func (c *Client) DeleteFunnel(ctx context.Context, funnelID, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `DELETE FROM funnels WHERE id = $1 AND site_id = $2`
	result, err := c.getDB().ExecContext(ctx, query, funnelID, siteID)
	if err != nil {
		return fmt.Errorf("delete funnel: %w", err)
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return errors.New("funnel not found")
	}
	return nil
}
