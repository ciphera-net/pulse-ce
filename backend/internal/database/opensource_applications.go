package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The opensource_applications data layer (migration 175). Three operations:
// an anonymous submission writes one, Warden lists them by status, and an
// operator decides one exactly once.

// ErrApplicationNotFound is returned when no application carries the given id.
//
// It is kept separate from ErrApplicationAlreadyDecided because a decide that
// finds nothing to update has TWO very different causes, and collapsing them
// would let a broken lookup present as a business rule: "already decided" reads
// as the system working, while "no such application" is somebody holding a
// stale id — or a query that no longer matches anything.
var ErrApplicationNotFound = errors.New("opensource application not found")

// ErrApplicationAlreadyDecided is returned when the row exists but is no longer
// pending. The decide UPDATE is guarded on status = 'pending' in SQL, so this
// is decided by the database rather than by a read-then-write in Go: two
// operators clicking at once cannot both win, and the loser is told which of
// them did.
var ErrApplicationAlreadyDecided = errors.New("opensource application has already been decided")

// OpenSourceApplication is one row of opensource_applications.
//
// DecidedBy/DecidedAt/DecisionNote/OrganizationID are pointers, not zero-valued
// strings, because "not decided yet" and "decided with an empty note" are
// different facts and a sentinel "" cannot tell them apart. The JSON encodes
// null for each, which is what Warden renders as absent.
type OpenSourceApplication struct {
	ID string `json:"id"`
	// Kind is which programme the application is for: "opensource",
	// "startups" (migration 179) or "nonprofit" (migration 284). One table, three front doors; this is what
	// tells Warden which grant-only plan an approval leads to.
	Kind           string     `json:"kind"`
	ProjectName    string     `json:"project_name"`
	ProjectURL     string     `json:"project_url"`
	ContactEmail   string     `json:"contact_email"`
	Description    string     `json:"description"`
	Status         string     `json:"status"`
	DecidedBy      *string    `json:"decided_by"`
	DecidedAt      *time.Time `json:"decided_at"`
	DecisionNote   *string    `json:"decision_note"`
	OrganizationID *string    `json:"organization_id"`
	// ClaimExpiresAt/ClaimedAt surface the claim leg's state so the operator
	// queue can tell an approval that finished from one still waiting on the
	// applicant. claim_token_hash is deliberately NOT here: the struct is the
	// wire shape of every admin response, and the hash — while not the
	// capability itself — exists only to be compared against, never shown.
	ClaimExpiresAt *time.Time `json:"claim_expires_at"`
	ClaimedAt      *time.Time `json:"claimed_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

// openSourceApplicationColumns is the single column list both reads use, in the
// order scanOpenSourceApplication expects. One list means the list handler and
// the decide handler cannot drift into scanning different shapes.
const openSourceApplicationColumns = `
	id, kind, project_name, project_url, contact_email, description, status,
	decided_by, decided_at, decision_note, organization_id,
	claim_expires_at, claimed_at, created_at`

// scanOpenSourceApplication hydrates one row selected with
// openSourceApplicationColumns. rowScanner is the package's existing
// *sql.Row/*sql.Rows subset (sites.go).
func scanOpenSourceApplication(s rowScanner) (OpenSourceApplication, error) {
	var a OpenSourceApplication
	var decidedBy, decisionNote, orgID sql.NullString
	var decidedAt, claimExpiresAt, claimedAt sql.NullTime
	if err := s.Scan(
		&a.ID, &a.Kind, &a.ProjectName, &a.ProjectURL, &a.ContactEmail, &a.Description, &a.Status,
		&decidedBy, &decidedAt, &decisionNote, &orgID, &claimExpiresAt, &claimedAt, &a.CreatedAt,
	); err != nil {
		return OpenSourceApplication{}, err
	}
	if decidedBy.Valid {
		a.DecidedBy = &decidedBy.String
	}
	if decidedAt.Valid {
		t := decidedAt.Time
		a.DecidedAt = &t
	}
	if decisionNote.Valid {
		a.DecisionNote = &decisionNote.String
	}
	if orgID.Valid {
		a.OrganizationID = &orgID.String
	}
	if claimExpiresAt.Valid {
		t := claimExpiresAt.Time
		a.ClaimExpiresAt = &t
	}
	if claimedAt.Valid {
		t := claimedAt.Time
		a.ClaimedAt = &t
	}
	return a, nil
}

// NewOpenSourceApplication is a submission from the public form. Every field is
// already trimmed and length-checked by the handler; the table's CHECKs are the
// second writer's backstop, not this struct's.
type NewOpenSourceApplication struct {
	// Kind is validated by the handler against the same closed set the
	// column's CHECK enumerates; the CHECK is the second writer's backstop.
	Kind         string
	ProjectName  string
	ProjectURL   string
	ContactEmail string
	Description  string
}

// CreateOpenSourceApplication inserts a pending application and returns its id.
//
// status/created_at are left to the column defaults so there is exactly one
// place that decides what a new application looks like.
func (c *Client) CreateOpenSourceApplication(ctx context.Context, in NewOpenSourceApplication) (string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// An empty Kind means the open-source programme — the shape every caller
	// had before migration 179 added the column. Defaulted HERE rather than
	// relying on the column default, because this INSERT names the column
	// explicitly and Postgres applies a DEFAULT only to an omitted one; an
	// explicit '' would trip the CHECK and fail every pre-existing caller.
	if in.Kind == "" {
		in.Kind = "opensource"
	}

	var id string
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO opensource_applications (kind, project_name, project_url, contact_email, description)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id`,
		in.Kind, in.ProjectName, in.ProjectURL, in.ContactEmail, in.Description,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("create opensource application: %w", err)
	}
	return id, nil
}

// ListOpenSourceApplications returns applications newest first, capped at
// limit. A non-empty status narrows to that one state; "" returns EVERYTHING.
//
// The unfiltered read is load-bearing, not a convenience: Warden fetches the
// whole queue ONCE and slices it into tabs client-side, so its header counts
// agree with every tab. This function used to require a status and the handler
// defaulted the absent param to "pending" — which meant the moment the last
// pending application was decided, the operator surface showed "no
// applications yet" while approved rows sat in the table (02-09-2026, found
// live on the first real grant). A default that silently narrows is a filter
// the caller never sent.
func (c *Client) ListOpenSourceApplications(ctx context.Context, status string, limit int) ([]OpenSourceApplication, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+openSourceApplicationColumns+`
		  FROM opensource_applications
		 WHERE ($1 = '' OR status = $1)
		 ORDER BY created_at DESC, id DESC
		 LIMIT $2`, status, limit)
	if err != nil {
		return nil, fmt.Errorf("list opensource applications: %w", err)
	}
	defer rows.Close()

	// Non-nil so the handler serialises [] rather than null on an empty queue.
	out := []OpenSourceApplication{}
	for rows.Next() {
		a, err := scanOpenSourceApplication(rows)
		if err != nil {
			return nil, fmt.Errorf("scan opensource application: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DecideOpenSourceApplication records a terminal decision on a PENDING
// application and returns the row as it now stands.
//
// 🔴 THE `status = 'pending'` PREDICATE IS THE WHOLE CONCURRENCY STORY. A
// read-then-write would let two operators — or one operator's double-click —
// both observe "pending" and both write, with the second silently overwriting
// the first's decision and its attribution. Here the database decides, and the
// loser is distinguished from a bad id by a second lookup rather than by an
// assumption.
//
// orgID nil LEAVES an already-attached organisation in place instead of
// clearing it: the decide body carries the org only when the operator knows it,
// and "the caller did not mention it" must not mean "detach it".
func (c *Client) DecideOpenSourceApplication(
	ctx context.Context, id, decision string, note *string, orgID *string, actorID string,
) (OpenSourceApplication, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	row := c.getDB().QueryRowContext(ctx, `
		UPDATE opensource_applications
		   SET status          = $2,
		       decision_note   = $3,
		       organization_id = COALESCE($4, organization_id),
		       decided_by      = $5,
		       decided_at      = NOW()
		 WHERE id = $1 AND status = 'pending'
		RETURNING `+openSourceApplicationColumns, id, decision, note, orgID, actorID)

	app, err := scanOpenSourceApplication(row)
	if err == nil {
		return app, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return OpenSourceApplication{}, fmt.Errorf("decide opensource application: %w", err)
	}

	// Nothing was updated. Say WHICH of the two reasons it was.
	var status string
	if lookupErr := c.getDB().QueryRowContext(ctx,
		`SELECT status FROM opensource_applications WHERE id = $1`, id).Scan(&status); lookupErr != nil {
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return OpenSourceApplication{}, ErrApplicationNotFound
		}
		return OpenSourceApplication{}, fmt.Errorf("decide opensource application: %w", lookupErr)
	}
	return OpenSourceApplication{}, ErrApplicationAlreadyDecided
}

// GetOpenSourceApplication reads one application by id. Used by the decide
// handler's tests and available to any future read-one surface.
func (c *Client) GetOpenSourceApplication(ctx context.Context, id string) (OpenSourceApplication, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	row := c.getDB().QueryRowContext(ctx,
		`SELECT `+openSourceApplicationColumns+` FROM opensource_applications WHERE id = $1`, id)
	app, err := scanOpenSourceApplication(row)
	if errors.Is(err, sql.ErrNoRows) {
		return OpenSourceApplication{}, ErrApplicationNotFound
	}
	if err != nil {
		return OpenSourceApplication{}, fmt.Errorf("get opensource application: %w", err)
	}
	return app, nil
}

// CountOpenSourceApplicationsByEmailSince counts applications from one contact
// address after a cutoff. It exists for exactly one caller: the applicant
// confirmation email, which is sent only for the FIRST application an address
// makes per day. The form is anonymous, so "email whatever address was typed
// in" is a backscatter vector — the captcha prices abuse per attempt, and this
// count caps what a paid-for attempt can make us send to a victim at one
// fixed-content mail a day.
func (c *Client) CountOpenSourceApplicationsByEmailSince(
	ctx context.Context, contactEmail string, since time.Time,
) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var n int
	err := c.getDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM opensource_applications
		WHERE contact_email = $1 AND created_at >= $2
	`, contactEmail, since).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting opensource applications by email: %w", err)
	}
	return n, nil
}

// ErrClaimNotFound: no approved application carries this token hash.
var ErrClaimNotFound = errors.New("opensource claim token not found")

// ErrClaimExpired: the token existed but its window has passed.
var ErrClaimExpired = errors.New("opensource claim token expired")

// ErrClaimAlreadyUsed: the token was already claimed. Kept apart from the
// other two for the same reason decide keeps 404 and 409 apart — "already
// used" is the system working, the others are the caller holding a bad link.
var ErrClaimAlreadyUsed = errors.New("opensource claim token already used")

// SetOpenSourceClaimToken stores the (hashed) claim token on an APPROVED,
// still-unclaimed application. Predicated in SQL so approve's 409 discipline
// carries over: a token can only ever be attached once.
func (c *Client) SetOpenSourceClaimToken(
	ctx context.Context, id, tokenHash string, expiresAt time.Time,
) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		UPDATE opensource_applications
		SET claim_token_hash = $2, claim_expires_at = $3
		WHERE id = $1 AND status = 'approved' AND claim_token_hash IS NULL
	`, id, tokenHash, expiresAt)
	if err != nil {
		return fmt.Errorf("setting opensource claim token: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("setting opensource claim token: no eligible row for %s", id)
	}
	return nil
}

// ErrApplicationNotApproved: a claim-token operation was attempted on an
// application that is not in the approved state. Distinct from the other
// claim errors because it names the operator's mistake precisely: a pending
// application has nothing to claim yet, a denied one never will.
var ErrApplicationNotApproved = errors.New("opensource application is not approved")

// ResetOpenSourceClaimToken OVERWRITES the claim token on an APPROVED,
// still-UNCLAIMED application — the operator resend path. The overwrite is the
// point: the previously mailed link must die the instant a new one exists, so
// a lost or forwarded old mail cannot race the new one.
//
// Deliberately does NOT require a hash to already exist. An approval whose
// original mint failed (the decide handler logs and falls back to the reply
// flow) has an approved row with no token, and this is precisely the repair
// path for it.
//
// SetOpenSourceClaimToken above keeps its mint-once predicate untouched: the
// approve path must never silently replace a token, only this explicit
// operator action may. The claimed_at IS NULL guard carries the claim leg's
// single-use discipline over — once a workspace has claimed, the token story
// is closed and no new capability may be minted for the application.
func (c *Client) ResetOpenSourceClaimToken(
	ctx context.Context, id, tokenHash string, expiresAt time.Time,
) (OpenSourceApplication, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	row := c.getDB().QueryRowContext(ctx, `
		UPDATE opensource_applications
		SET claim_token_hash = $2, claim_expires_at = $3
		WHERE id = $1 AND status = 'approved' AND claimed_at IS NULL
		RETURNING `+openSourceApplicationColumns, id, tokenHash, expiresAt)

	app, err := scanOpenSourceApplication(row)
	if err == nil {
		return app, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return OpenSourceApplication{}, fmt.Errorf("resetting opensource claim token: %w", err)
	}

	// Nothing was updated. Say WHICH guard refused — the callers turn each
	// into a different status code, and "no such application" must never wear
	// a business rule's clothes (see ErrApplicationNotFound above).
	var status string
	var claimed sql.NullTime
	lookupErr := c.getDB().QueryRowContext(ctx,
		`SELECT status, claimed_at FROM opensource_applications WHERE id = $1`, id).Scan(&status, &claimed)
	switch {
	case errors.Is(lookupErr, sql.ErrNoRows):
		return OpenSourceApplication{}, ErrApplicationNotFound
	case lookupErr != nil:
		return OpenSourceApplication{}, fmt.Errorf("resetting opensource claim token: %w", lookupErr)
	case claimed.Valid:
		return OpenSourceApplication{}, ErrClaimAlreadyUsed
	default:
		return OpenSourceApplication{}, ErrApplicationNotApproved
	}
}

// ClaimOpenSourceApplication burns the token and attaches the organisation,
// atomically. The UPDATE's own predicate is the single-use latch — two
// concurrent claims cannot both win — and the loser is told exactly why via
// the disambiguating lookup, never left guessing against a generic failure.
func (c *Client) ClaimOpenSourceApplication(
	ctx context.Context, tokenHash, orgID string,
) (OpenSourceApplication, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	row := c.getDB().QueryRowContext(ctx, `
		UPDATE opensource_applications
		SET claimed_at = NOW(), organization_id = $2
		WHERE claim_token_hash = $1
		  AND status = 'approved'
		  AND claimed_at IS NULL
		  AND claim_expires_at > NOW()
		RETURNING `+openSourceApplicationColumns, tokenHash, orgID)

	app, err := scanOpenSourceApplication(row)
	if err == nil {
		return app, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return OpenSourceApplication{}, fmt.Errorf("claiming opensource application: %w", err)
	}

	// Disambiguate the miss.
	var claimed sql.NullTime
	var expires sql.NullTime
	lookupErr := c.getDB().QueryRowContext(ctx, `
		SELECT claimed_at, claim_expires_at FROM opensource_applications
		WHERE claim_token_hash = $1
	`, tokenHash).Scan(&claimed, &expires)
	switch {
	case errors.Is(lookupErr, sql.ErrNoRows):
		return OpenSourceApplication{}, ErrClaimNotFound
	case lookupErr != nil:
		return OpenSourceApplication{}, fmt.Errorf("disambiguating opensource claim: %w", lookupErr)
	case claimed.Valid:
		return OpenSourceApplication{}, ErrClaimAlreadyUsed
	default:
		return OpenSourceApplication{}, ErrClaimExpired
	}
}
