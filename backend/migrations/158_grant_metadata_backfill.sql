-- Billing/onboarding overhaul, ruled pick D2 (25-08-2026): make the two
-- production grant rows carry their grant metadata, and clear the owner org's
-- Chargebee-era ids.
--
-- MEASURED before writing (25-08-2026), prod organization_billing (3 rows):
--   2c1f74ec-d850-4bfd-8156-1543e3621023  pioneer/active/year
--       billing_customer_id='BTLiH9VH…' billing_subscription_id='BTca68VH…'
--       (Chargebee-era ids), grant_expires_on NULL
--   b5b0c685-ec79-4c35-ab51-78c4a83ed1fe  pioneer/active/year
--       ids already '', grant_expires_on NULL
--   e587c05e-…  solo/active/month — the one REAL Mollie subscription
--       (cst_…/sub_…, mandate on file). Untouched by everything below.
--
-- Why each statement exists:
--
-- (1) grant_expires_on backfill. Both grants end 2027-04-27 — a fact that
--     until now existed only in migration 142's comment, not in data. With it
--     NULL, the billing tab renders a grant as an ordinary paid plan (no
--     "Grant ends" tile, no grant sentence) and the frontend's grant
--     detection (grant_expires_on IS NOT NULL, ruled D2) can never engage.
--
-- (2) Chargebee-id clear. The ChangePlan and Cancel guards test only
--     `billing_subscription_id <> ''` (billing_handlers.go), so the non-empty
--     Chargebee ids pass them and are handed to Mollie, which 500s Change
--     Plan and aborts Cancel from the owner org. "No id" in this schema is
--     the EMPTY STRING, never NULL — scanBillingRow reads these two columns
--     straight into Go strings and a NULL would error the scan — so the
--     clear writes ''. Entitlement is unchanged by this: status='active' +
--     pageview_limit>0 resolves to the plan limit either way; an empty
--     subscription id only flips the basis to BasisGrant, which is the truth.
--
-- The WHERE clauses pin the exact measured rows AND fingerprint the exact
-- measured state, so the statements are no-ops everywhere but prod (staging
-- and local have neither row) and no-ops on re-run. A future REAL Mollie id
-- (cst_/sub_) can never match the BTL/BTc fingerprint.

SET lock_timeout = '5s';

UPDATE organization_billing
   SET grant_expires_on = DATE '2027-04-27',
       updated_at = NOW()
 WHERE organization_id IN ('2c1f74ec-d850-4bfd-8156-1543e3621023',
                           'b5b0c685-ec79-4c35-ab51-78c4a83ed1fe')
   AND plan_id = 'pioneer'
   AND grant_expires_on IS NULL;

UPDATE organization_billing
   SET billing_customer_id = '',
       billing_subscription_id = '',
       updated_at = NOW()
 WHERE organization_id = '2c1f74ec-d850-4bfd-8156-1543e3621023'
   AND billing_customer_id LIKE 'BTL%'
   AND billing_subscription_id LIKE 'BTc%';
