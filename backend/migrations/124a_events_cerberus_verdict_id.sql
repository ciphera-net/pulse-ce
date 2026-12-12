-- Storage inversion, part 1 of 2: the column a conviction is recorded IN, rather than the deletion
-- a conviction currently IS.
--
-- WHY NOT `events.excluded`. The obvious move is to set the boolean that already means "hidden
-- from statistics". It would have been an outage. `excluded` was added by migration 085 for PAGE
-- RULES and means "the customer configured this path to be excluded". internal/pagerules/reprocess
-- runs `UPDATE events SET path=$1, raw_path=$2, excluded=$3 …` over every event in the site's
-- retention window, in 1,000-row batches, writing FALSE in both of its branches — and it is
-- triggered in a goroutine whenever a customer edits their page rules or toggles
-- auto_group_dynamic_paths. So a customer changing a page rule would silently clear every Cerberus
-- conviction on their own site: a third attacker-pullable off-switch, one layer below the rate cap.
-- Guarded by TestPageRulesReprocessCannotChangeConvictionState.
--
-- And NOT a second boolean either. A parallel `cerberus_excluded` is a denormalised copy of the FK
-- that can disagree with it — the same bug class, one field over.
--
-- `cerberus_verdict_id IS NOT NULL` is therefore the SOLE conviction predicate, and product reads
-- become `WHERE excluded = false AND cerberus_verdict_id IS NULL`.
--
-- ONE ALTER PER FILE. cmd/migrate globs the directory, sorts, and runs each file inside one
-- transaction, calling os.Exit(1) on any error, WITH NO RETRY ANYWHERE. `events` is partitioned 14
-- ways, so an ALTER takes ACCESS EXCLUSIVE on the parent and every partition; splitting the files
-- means a lock timeout costs ONE COLUMN and the retry is "run migrate again", instead of costing
-- the deploy.
--
-- The column is nullable with no default, which makes this metadata-only: no table rewrite, no
-- scan. Adding it changes nothing about how anything behaves — every row is NULL, so the filters
-- added alongside it are no-ops until something marks a row, and nothing marks a row until
-- CERBERUS_MARK_DONT_DELETE is turned on. That ordering is deliberate: the filters ship, soak, and
-- are proven inert BEFORE the writer that gives them teeth.

SET lock_timeout = '5s';

ALTER TABLE events ADD COLUMN IF NOT EXISTS cerberus_verdict_id UUID;
