//go:build !community

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/lib/pq"
)

// BillingOffer is one row of billing_offers (migration 286): a price an operator agreed with one team. Prices are EUR
// cents with Belgian VAT included, the way the price list holds them; billing.ChargeForListPrice turns them into what
// each VAT case pays.
type BillingOffer struct {
	ID             string `json:"id"`
	OrganizationID string `json:"organization_id"`
	PlanID         string `json:"plan_id"`
	EventLimit     int64  `json:"event_limit"`
	Interval       string `json:"billing_interval"`
	// FirstPriceCents is the first period's price; RenewalPriceCents every period after it.
	FirstPriceCents   int64 `json:"first_price_cents"`
	RenewalPriceCents int64 `json:"renewal_price_cents"`
	// ListPriceCents is the price list's price for the plan, limit and interval when the offer was made; nil for a
	// custom offer: a size the list does not hold, or a site limit above the plan's (migration 287, ruling D11).
	ListPriceCents *int64 `json:"list_price_cents"`
	// SiteLimit is how many sites the team may have while the subscription created at this offer runs (ruling D12,
	// 03-12-2026); nil keeps the plan's own limit (plans.SiteLimit).
	SiteLimit *int `json:"site_limit"`
	// AcceptBy is the last day the offer can be accepted, inclusive (billing.IsOfferExpired).
	AcceptBy          billingstate.ChargeDate `json:"accept_by"`
	Status            string                  `json:"status"`
	CreatedBy         string                  `json:"created_by"`
	CreatedAt         time.Time               `json:"created_at"`
	WithdrawnBy       string                  `json:"withdrawn_by,omitempty"`
	WithdrawnAt       *time.Time              `json:"withdrawn_at,omitempty"`
	AcceptedAt        *time.Time              `json:"accepted_at,omitempty"`
	AcceptedPaymentID string                  `json:"accepted_payment_id,omitempty"`
}

// InvoiceReferenceCents is the price an agreed price's invoice is drawn against: the list price when the offer has one
// (ruling D3: the list price minus "Agreed discount"), else its renewal price, which stands in for the list price of a
// custom offer (ruling D11, 03-12-2026). A charge at the reference price is one ordinary line.
func (o *BillingOffer) InvoiceReferenceCents() int64 {
	if o.ListPriceCents != nil {
		return *o.ListPriceCents
	}
	return o.RenewalPriceCents
}

// EmailPayload is pulse.billing_offer.v1 for the offer as stored: the payload of billing_offer_made and
// billing_offer_ending (rulings D19 to D22, copy round 28). Prices are EUR cents with Belgian VAT included, AcceptBy the
// last day to accept as YYYY-MM-DD.
func (o *BillingOffer) EmailPayload() notifications.BillingOfferPayload {
	return notifications.BillingOfferPayload{
		PlanID:            o.PlanID,
		EventLimit:        o.EventLimit,
		SiteLimit:         o.SiteLimit,
		BillingInterval:   o.Interval,
		FirstPriceCents:   o.FirstPriceCents,
		RenewalPriceCents: o.RenewalPriceCents,
		Currency:          "EUR",
		AcceptBy:          o.AcceptBy.String(),
	}
}

// ErrOfferAlreadyOpen is CreateBillingOffer's answer when the team already has an open offer (one at a time).
var ErrOfferAlreadyOpen = errors.New("the team already has an open offer")

const billingOfferColumns = `id, organization_id, plan_id, event_limit, billing_interval, first_price_cents,
	renewal_price_cents, list_price_cents, accept_by, status, created_by, created_at, withdrawn_by, withdrawn_at,
	accepted_at, accepted_payment_id, site_limit`

func scanBillingOffer(scanFn func(...interface{}) error) (*BillingOffer, error) {
	var o BillingOffer
	var list, sites sql.NullInt64
	var withdrawnBy, acceptedPayment sql.NullString
	var withdrawnAt, acceptedAt sql.NullTime
	if err := scanFn(&o.ID, &o.OrganizationID, &o.PlanID, &o.EventLimit, &o.Interval, &o.FirstPriceCents,
		&o.RenewalPriceCents, &list, &o.AcceptBy, &o.Status, &o.CreatedBy, &o.CreatedAt, &withdrawnBy, &withdrawnAt,
		&acceptedAt, &acceptedPayment, &sites); err != nil {
		return nil, err
	}
	if list.Valid {
		v := list.Int64
		o.ListPriceCents = &v
	}
	if sites.Valid {
		v := int(sites.Int64)
		o.SiteLimit = &v
	}
	o.WithdrawnBy = withdrawnBy.String
	if withdrawnAt.Valid {
		o.WithdrawnAt = &withdrawnAt.Time
	}
	if acceptedAt.Valid {
		o.AcceptedAt = &acceptedAt.Time
	}
	o.AcceptedPaymentID = acceptedPayment.String
	return &o, nil
}

// CreateBillingOffer stores an open offer and returns it as stored. The caller validates the prices
// (billing.CheckOfferPrice) and the team's state; the database refuses a second open offer for the same team, which
// comes back as ErrOfferAlreadyOpen.
func (c *Client) CreateBillingOffer(ctx context.Context, o BillingOffer) (*BillingOffer, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var list, sites any
	if o.ListPriceCents != nil {
		list = *o.ListPriceCents
	}
	if o.SiteLimit != nil {
		sites = *o.SiteLimit
	}
	row := c.getDB().QueryRowContext(ctx, `
		INSERT INTO billing_offers (organization_id, plan_id, event_limit, billing_interval, first_price_cents,
			renewal_price_cents, list_price_cents, accept_by, status, created_by, site_limit)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'open', $9, $10)
		RETURNING `+billingOfferColumns,
		o.OrganizationID, o.PlanID, o.EventLimit, o.Interval, o.FirstPriceCents, o.RenewalPriceCents, list,
		o.AcceptBy, o.CreatedBy, sites)
	stored, err := scanBillingOffer(row.Scan)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, ErrOfferAlreadyOpen
		}
		return nil, fmt.Errorf("create billing offer: %w", err)
	}
	return stored, nil
}

// GetBillingOffer returns one offer by id, nil when there is none.
func (c *Client) GetBillingOffer(ctx context.Context, offerID string) (*BillingOffer, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	o, err := scanBillingOffer(c.getDB().QueryRowContext(ctx,
		`SELECT `+billingOfferColumns+` FROM billing_offers WHERE id = $1`, offerID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get billing offer: %w", err)
	}
	return o, nil
}

// GetOpenBillingOffer returns the team's open offer, nil when it has none. Whether its last day has passed is the
// caller's question (billing.IsOfferExpired), so an operator still sees an expired open offer to withdraw.
func (c *Client) GetOpenBillingOffer(ctx context.Context, orgID string) (*BillingOffer, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	o, err := scanBillingOffer(c.getDB().QueryRowContext(ctx,
		`SELECT `+billingOfferColumns+` FROM billing_offers WHERE organization_id = $1 AND status = 'open'`, orgID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get open billing offer: %w", err)
	}
	return o, nil
}

// ListBillingOffers returns every offer made to a team, newest first.
func (c *Client) ListBillingOffers(ctx context.Context, orgID string) ([]BillingOffer, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx,
		`SELECT `+billingOfferColumns+` FROM billing_offers WHERE organization_id = $1 ORDER BY created_at DESC, id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list billing offers: %w", err)
	}
	defer rows.Close()
	out := []BillingOffer{}
	for rows.Next() {
		o, err := scanBillingOffer(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan billing offer: %w", err)
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// WithdrawBillingOffer moves the team's open offer to withdrawn and reports whether it did: false when the offer is not
// this team's or is no longer open (accepted, or withdrawn already).
func (c *Client) WithdrawBillingOffer(ctx context.Context, orgID, offerID, operatorID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE billing_offers SET status = 'withdrawn', withdrawn_by = $3, withdrawn_at = NOW()
		WHERE id = $1 AND organization_id = $2 AND status = 'open'`, offerID, orgID, operatorID)
	if err != nil {
		return false, fmt.Errorf("withdraw billing offer: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("withdraw billing offer: rows affected: %w", err)
	}
	return n == 1, nil
}

// setAgreedOfferTx writes organization_billing.agreed_offer_id: the offer whose renewal price the current subscription
// was created at, or NULL ("") for the price list.
func setAgreedOfferTx(ctx context.Context, q dbtx, orgID, offerID string) error {
	var v any
	if offerID != "" {
		v = offerID
	}
	if _, err := q.ExecContext(ctx,
		`UPDATE organization_billing SET agreed_offer_id = $2, updated_at = NOW() WHERE organization_id = $1`,
		orgID, v); err != nil {
		return fmt.Errorf("set agreed offer: %w", err)
	}
	return nil
}

// acceptBillingOfferTx marks the offer accepted by a first payment. A withdrawn offer is accepted too: money moved for
// it between the checkout and the webhook, so the team gets what it paid for. An offer accepted already keeps its first
// acceptance. The offer must be the team's; anything else is an error, since money moved against an offer we cannot
// tie to the paying team.
func acceptBillingOfferTx(ctx context.Context, q dbtx, orgID, offerID, paymentID string) error {
	var status string
	err := q.QueryRowContext(ctx,
		`SELECT status FROM billing_offers WHERE id = $1 AND organization_id = $2 FOR UPDATE`, offerID, orgID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("accept billing offer: offer %s is not the paying team's", offerID)
	}
	if err != nil {
		return fmt.Errorf("accept billing offer: %w", err)
	}
	if status == "accepted" {
		return nil
	}
	var payment any
	if paymentID != "" {
		payment = paymentID
	}
	if _, err := q.ExecContext(ctx, `
		UPDATE billing_offers
		SET status = 'accepted', accepted_at = NOW(), accepted_payment_id = $2, withdrawn_by = NULL, withdrawn_at = NULL
		WHERE id = $1`, offerID, payment); err != nil {
		return fmt.Errorf("accept billing offer: %w", err)
	}
	return nil
}
