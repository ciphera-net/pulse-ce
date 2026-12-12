-- Rollback for 158 — restores the measured pre-migration state verbatim.
-- The header of 158 records exactly what production held on 25-08-2026; the
-- Chargebee id prefixes are re-expanded from that record. Only the two grant
-- rows are touched; the real Solo subscription row was never modified.

UPDATE organization_billing
   SET grant_expires_on = NULL
 WHERE organization_id IN ('2c1f74ec-d850-4bfd-8156-1543e3621023',
                           'b5b0c685-ec79-4c35-ab51-78c4a83ed1fe')
   AND plan_id = 'pioneer'
   AND grant_expires_on = DATE '2027-04-27';

UPDATE organization_billing
   SET billing_customer_id = 'BTLiH9VHollYO19Zn',
       billing_subscription_id = 'BTca68VHolleO197M'
 WHERE organization_id = '2c1f74ec-d850-4bfd-8156-1543e3621023'
   AND billing_customer_id = ''
   AND billing_subscription_id = '';

DELETE FROM schema_migrations WHERE filename = '158_grant_metadata_backfill.sql';
