// Package messaging holds the shapes of a notification as Pulse produces it: who it is for, its type and payload,
// its dedup key, and the typed error a delivery service answers with. Moved out of internal/iris so that product code
// can produce a notification without depending on Iris (Community Edition plan, Phase 1): in Cloud, Iris delivers it;
// in the Community Edition, the edition's own mail sender does. The JSON tags are Iris's wire format, field for field
// (internal/iris keeps type aliases, so its client and its tests are unchanged).
package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// SubjectTypeUser is the subject_type pulse addresses recipients by: the
// session's ciphera-id user uuid. Resolved from pulse's own auth middleware,
// never from client input (§7.3).
const SubjectTypeUser = "ciphera_user"

// ProduceOpts carries the per-produce decisions the chokepoint cannot infer
// (spec §4.5): a natural dedup key when the producer has one, and the site
// scope when the event is about a site.
type ProduceOpts struct {
	DedupKey string
	SiteID   *string
	// Recipients addresses NAMED people instead of fanning out to the whole
	// organisation. Empty (the default, and what every producer before the
	// lifecycle nudge used) keeps the org fan-out.
	//
	// 🔴 Iris rejects a request carrying BOTH selectors with 400
	// malformed_request, so CreateAndFanoutEvent sets exactly one. It also
	// rejects NEITHER, which is why an empty slice must fall back to the
	// fan-out rather than silently sending an unaddressed event.
	//
	// It exists because "everyone in the workspace" and "the person who can
	// act on this" are different audiences. The lifecycle nudge asks somebody
	// to add a site; a `member` cannot, so telling them is noise addressed to
	// the wrong person.
	Recipients []Subject
}

// ── Wire shapes (§4.2 — field-for-field with iris/internal/api) ──────────────

// Subject is one recipient named the way a producer knows them.
type Subject struct {
	SubjectType string `json:"subject_type"`
	SubjectRef  string `json:"subject_ref"`
}

// CreateEventRequest is POST /internal/v1/events.
type CreateEventRequest struct {
	TypeKey      string          `json:"type_key"`
	Product      string          `json:"product"`
	OrgID        *string         `json:"org_id,omitempty"`
	SiteID       *string         `json:"site_id,omitempty"`
	ResourceType *string         `json:"resource_type,omitempty"`
	ResourceID   *string         `json:"resource_id,omitempty"`
	ActorRef     *string         `json:"actor_ref,omitempty"`
	Payload      json.RawMessage `json:"payload"`
	LinkURL      *string         `json:"link_url,omitempty"`
	LinkLabelKey *string         `json:"link_label_key,omitempty"`
	DedupKey     *string         `json:"dedup_key,omitempty"`
	Recipients   []Subject       `json:"recipients,omitempty"`
	FanOutOrg    bool            `json:"fan_out_org,omitempty"`
}

// CreateEventResponse is Iris's 200/201 body.
type CreateEventResponse struct {
	EventID            string `json:"event_id"`
	Duplicate          bool   `json:"duplicate"`
	RecipientsResolved int    `json:"recipients_resolved"`
	ReceiptsCreated    int    `json:"receipts_created"`
	ReceiptsSkipped    int    `json:"receipts_skipped"`
}

// ErrorBody is Iris's typed error, NESTED exactly as Iris writes it:
// {"error": {"code", "message", "terminal"}} (iris/internal/api/errors.go).
//
// 🔴 THE FIRST DRAFT VENDORED A FLAT SHAPE, and the cost was measured on the
// first live produce: a typed, terminal 422 failed to parse, was reported as
// ErrUnavailable, mis-taxonomised as TRANSIENT, spooled, and retried forever
// — the exact erasure-saga shape §4.3 forbids. This is why §4.2 says the
// structs are field-for-field with iris/internal/api and why the client
// tests' stubs now encode the REAL nested wire, never a hand-typed guess.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the inner object.
type ErrorDetail struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Terminal bool   `json:"terminal"`
}

// APIError is a non-2xx answer from Iris carrying its typed body.
type APIError struct {
	Status int
	Body   ErrorBody
}

func (e *APIError) Error() string {
	return fmt.Sprintf("iris: %d %s (%s, terminal=%t)", e.Status, e.Body.Error.Message, e.Body.Error.Code, e.Body.Error.Terminal)
}

// Terminal reports whether Iris ruled this failure permanent: retrying the
// identical request can never succeed, so the producer must dead-letter, not
// loop (the erasure-saga retry-forever shape must not be recreated).
func (e *APIError) Terminal() bool { return e.Body.Error.Terminal }

// Code returns Iris's error code.
func (e *APIError) Code() string { return e.Body.Error.Code }

// Message returns Iris's human-readable error text.
func (e *APIError) Message() string { return e.Body.Error.Message }

// LookupEventResponse is the answer to "is an event stored under this dedup key?" (Iris: GET
// /internal/v1/events/lookup, iris#125). Only Found is always set.
type LookupEventResponse struct {
	Found     bool       `json:"found"`
	EventID   string     `json:"event_id,omitempty"`
	TypeKey   string     `json:"type_key,omitempty"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	// DeliveriesPending (iris#144) is how many of the event's deliveries are still queued, deferred or retrying; 0 once
	// every one has settled (handed off, delivered, bounced, suppressed, given up on). Nil from an Iris older than that
	// change, which a caller waiting for 0 must read as "not known yet", never as 0.
	DeliveriesPending *int `json:"deliveries_pending,omitempty"`
}

// Producer is what the notification chokepoint (database.Client.CreateAndFanoutEvent) hands a notification to: in
// Cloud the Iris client, in the Community Edition its own sender (plan Phase 3). With none set, the chokepoint spools
// every notification to the outbox, as it does when the sender is unreachable, so nothing is lost before a sender
// exists.
type Producer interface {
	// Produce delivers one notification. A *APIError whose Terminal() is true is a producer bug and is never retried;
	// any other error is transient and the notification is spooled for a retry.
	Produce(ctx context.Context, req *CreateEventRequest) (*CreateEventResponse, error)
	// LookupEvent reports whether an event is already stored under dedupKey.
	LookupEvent(ctx context.Context, product, dedupKey string) (*LookupEventResponse, error)
}
