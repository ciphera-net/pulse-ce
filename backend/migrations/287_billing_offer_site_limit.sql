-- 287_billing_offer_site_limit.sql — an offer can carry a team's own site limit (step 7 of
-- an internal note: custom sizes; ruling D12 of 03-12-2026: it comes
-- with the offer).
--
-- site_limit NULL keeps the plan's own limit (plans.SiteLimit). A number is how many sites the team may have while the
-- subscription created at this offer runs: organization_billing.agreed_offer_id names that offer, and it is cleared by
-- any plan change and when the subscription ends (migration 286), so the team falls back to its plan's limit at exactly
-- those moments. Read when a site is added (api/sites.go) and sent to the dashboard (GET /api/billing/subscription,
-- site_limit).
--
-- An offer with a site limit above its plan's, like one on a size the price list does not hold, is a CUSTOM offer: it
-- stores no list_price_cents, and its renewal price stands in for one on the invoice (ruling D11).
--
-- LOCK: ADD COLUMN of a nullable column with no default is a catalog-only change; its CHECK is validated against the
-- existing rows (a handful, all NULL). lock_timeout makes a blocked statement fail instead of queueing behind a long
-- transaction.
--
-- ROLLBACK: rollback/287_rollback_billing_offer_site_limit.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE billing_offers ADD COLUMN IF NOT EXISTS site_limit INTEGER
    CHECK (site_limit IS NULL OR site_limit > 0);
