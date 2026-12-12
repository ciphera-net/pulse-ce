-- Ruled B1 backend half (§3.12, 25-08-2026): refuse a duplicate checkout while
-- a first payment is in flight.
--
-- The double-charge window this closes: between "customer clicked pay" and the
-- first-payment webhook, organization_billing still reads never-subscribed, so
-- the checkout guard (billing_subscription_id <> '' AND IsSubscribed) passed a
-- second checkout — N completed checkouts minted N Mollie subscriptions, the
-- activation upsert kept only the last id, and the earlier ones charged
-- forever with no local record (F-A20/F-B4). The checkout handler used to
-- DISCARD the Mollie payment id (billing_handlers.go:272), so there was no
-- server-side record at all between payment creation and the webhook.
--
-- These two columns are that record: the pending first-payment id and when it
-- was minted. Empty string is "nothing pending" (this schema's no-id
-- convention — scanBillingRow reads TEXT columns into plain Go strings, NULL
-- would error the scan). The marker is cleared by ApplySubscriptionActivation
-- (payment settled) and by the next checkout attempt once Mollie reports the
-- pending payment terminal — Mollie's own record adjudicates, never a clock.

SET lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS checkout_pending_payment_id TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS checkout_pending_at TIMESTAMPTZ;
