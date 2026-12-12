-- Rollback for 141 — remove next_charge_on.
--
-- SAFE TO RUN WHILE 142 IS UNAPPLIED, which is the expected case: 141 and 142 ship
-- one release apart precisely so this window exists. If 143 (drop current_period_end)
-- HAS been applied, roll THAT back first — otherwise the code you roll back to has
-- no schedule column at all to read, and every subscription reads as having no
-- scheduled charge.
--
-- WHAT IS LOST, stated plainly: the calendar date Mollie says it will next charge
-- each subscription. It is a materialized cache of Mollie's own answer, not a source
-- of truth, so nothing is destroyed that cannot be re-read — the reconciler
-- repopulates it from the provider on its next pass, and a renewal webhook writes it
-- for the org it processes. Rolling back does mean the code reverts to deriving the
-- schedule locally again, which is the 15-08-2026 defect; that is the cost of the
-- rollback, not a side effect of this file.
--
-- `current_period_end` is untouched by 141 and therefore still carries its
-- pre-15-08 values, so the reverted code has the column it expects.

SET lock_timeout = '5s';

DROP INDEX IF EXISTS idx_organization_billing_next_charge_on;

ALTER TABLE organization_billing
    DROP COLUMN IF EXISTS next_charge_on;
