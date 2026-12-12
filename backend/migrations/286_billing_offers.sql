-- 286_billing_offers.sql — offers: a price agreed with one team (internal/billing/offer.go; plan
-- an internal note, rulings D1 to D4 of 02-12-2026).
--
-- An operator makes an offer in Warden for one team: a plan, an event limit and an interval, a FIRST price (the first
-- period) and a RENEWAL price (every period after it), both in EUR cents with Belgian VAT included, the way the price
-- list holds prices, and the last day it can be accepted. The team accepts it through the normal checkout: the first
-- payment charges the first price, and the Mollie subscription is created at the renewal price.
--
-- list_price_cents is the price list's price for the same plan, limit and interval WHEN THE OFFER WAS MADE (NULL for a
-- size the list does not hold). It is kept on the row because the offer shows it ("then €290 a year") and the invoice
-- draws the agreed price as that list price minus a discount (ruling D3); a later change to the price list must not
-- change an offer already made.
--
-- 🔑 One open offer per team (the partial unique index). status moves open → accepted (the first payment's webhook) or
-- open → withdrawn (an operator in Warden), never back. A withdrawn offer that was paid for in the window between the
-- checkout and the webhook is still accepted: money moved for it.
--
-- organization_billing.agreed_offer_id names the accepted offer whose renewal price the team's current subscription
-- was created at. NULL is the price list. Written by the first payment (the offer, or NULL for a list-price checkout),
-- cleared by any plan change and when the subscription ends, read by the resume path, the billing page, the renewal email and Warden's Billing view.
--
-- invoices.discount_net_cents is the discount line's net amount (negative) on an invoice drawn as the list price minus
-- a discount; amount_cents stays the invoice's whole net, so the list line's net is amount_cents - discount_net_cents.
-- It is stored so the Odoo retry worker (odoosync.JobFromMirror) rebuilds both lines from the row alone.
--
-- 🔑 NO FOREIGN KEY from billing_offers to organizations, as organization_billing has none: a deleted team's offers
-- are harmless (ids, prices, dates; no person). organization_billing.agreed_offer_id DOES reference billing_offers:
-- offers are never deleted, and a dangling agreement would price a renewal from nothing.
--
-- LOCK: the new table locks nothing else. The two ADD COLUMNs take ACCESS EXCLUSIVE on organization_billing and
-- invoices for a catalog-only change (nullable, no default: no rewrite); the foreign key's check reads
-- organization_billing (one row per team, all NULL here). lock_timeout makes a blocked statement fail instead of
-- queueing behind a long transaction and stalling the billing reads behind it.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT, UPDATE
-- and DELETE from pulse_owner's default privileges on public tables, as for 283's table. No grant of its own.
--
-- ROLLBACK: rollback/286_rollback_billing_offers.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS billing_offers (
    id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id     UUID        NOT NULL,
    plan_id             TEXT        NOT NULL,
    event_limit         BIGINT      NOT NULL CHECK (event_limit > 0),
    billing_interval    TEXT        NOT NULL CHECK (billing_interval IN ('month', 'year')),
    first_price_cents   BIGINT      NOT NULL CHECK (first_price_cents > 0),
    renewal_price_cents BIGINT      NOT NULL CHECK (renewal_price_cents > 0),
    list_price_cents    BIGINT      CHECK (list_price_cents IS NULL OR list_price_cents > 0),
    accept_by           DATE        NOT NULL,
    status              TEXT        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'accepted', 'withdrawn')),
    created_by          UUID        NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    withdrawn_by        UUID,
    withdrawn_at        TIMESTAMPTZ,
    accepted_at         TIMESTAMPTZ,
    accepted_payment_id TEXT,
    CONSTRAINT billing_offers_withdrawn_stamped CHECK ((status = 'withdrawn') = (withdrawn_at IS NOT NULL)),
    CONSTRAINT billing_offers_accepted_stamped CHECK ((status = 'accepted') = (accepted_at IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS billing_offers_one_open_per_team ON billing_offers (organization_id) WHERE status = 'open';
CREATE INDEX IF NOT EXISTS billing_offers_by_team ON billing_offers (organization_id, created_at DESC);

DO $$
BEGIN
    IF obj_description('public.billing_offers'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE billing_offers IS
            'Offers an operator made one team in Warden: a plan, size and interval at a first-period price and a renewal price (EUR cents, Belgian VAT included), with the list price when the offer was made. At most one open offer per team.';
    END IF;
END
$$;

ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS agreed_offer_id UUID
    REFERENCES billing_offers (id) ON DELETE SET NULL;

ALTER TABLE invoices ADD COLUMN IF NOT EXISTS discount_net_cents INTEGER
    CHECK (discount_net_cents IS NULL OR discount_net_cents < 0);
