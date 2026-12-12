-- 172_drop_report_schedules_and_webhooks.sql — Phase 7 (design §13 row 7).
--
-- The two survivors. Migration 155 (pre-launch triage batch 3) removed the
-- scheduled-report and outbound-webhook FEATURES but deliberately kept both
-- tables: report_schedules because its purpose='alert' rows were still the
-- uptime alert-channel store, notification_webhooks because the org-delete
-- GDPR cleanup (DeleteWebhooksByOrganizationID) still wrote to it. Migration
-- 171 (Phase 2 R2) then dropped six of the eight legacy notification tables
-- and said so in its own header — "notification_webhooks and report_schedules
-- deliberately SURVIVE to Phase 7". This is Phase 7, and this is that drop.
--
-- BOTH REASONS FOR KEEPING THEM ARE GONE, and both went in THIS change-set,
-- code first, per the #264 cleanup order:
--   * report_schedules had no reader worth keeping. Its fire path (path 3,
--     reports.DeliverAlertToAll) was retired in R1 — the uptime checker
--     produces to Iris and nothing consults these rows; its write surface has
--     answered 410 since the same release; production held ZERO alert rows.
--     What remained was a GET that listed rows nobody could create and a
--     DELETE for rows nobody had. The handlers, the data layer, the four
--     routes and the whole internal/reports package are deleted here.
--   * notification_webhooks lost its last consumer. The org-delete handler's
--     DeleteWebhooksByOrganizationID call — the ONE surviving writer named in
--     155's closing paragraph, and the sole reason 171 spared the table — is
--     removed in the same change-set. Org notification erasure is the Iris
--     hop's job now and has been since R1; the call was deleting from a table
--     no producer had written to in weeks.
--
-- The permission goes with the routes. 'reports.manage' existed for exactly
-- the four /sites/:id/report-schedules routes and gated nothing else (grepped,
-- not assumed), so it leaves permissions.AllPermissions in this change-set and
-- the stored arrays are stripped below. UNLIKE 155's ordering constraint there
-- is no broken window to avoid: validateRolePermissions — the thing that 400'd
-- a role edit over an unknown string — was deleted with role editing itself in
-- batch 4 (see 156's note), so an orphan string can no longer break an edit.
-- The strip is data honesty, the same argument 156 made: stored arrays should
-- not carry capabilities the catalogue does not know. API keys resolve
-- permissions LIVE (api_keys stores role_id only), so this changes the
-- authority of every already-minted key the moment it runs — harmless here
-- because the routes the string gated no longer exist to authorise.
--
-- NOT RECOVERABLE BY ROLLBACK. The escape hatch is the M3 cold snapshot
-- schema notif_snapshot_31_08_2026 (spec §12.2, 8/8 count-identical — the six
-- 171 dropped plus these two), and behind it CNPG PITR. See the rollback file,
-- which refuses to fabricate empty tables.
--
-- Order: report_schedules first. It is the only one of the two carrying an FK
-- (report_schedules_site_id_fkey → sites) and neither is a parent, so nothing
-- else depends on either; the order is narrative, not forced.
--
-- IDEMPOTENT: the && predicate matches only rows still carrying the string,
-- the rebuild preserves the order of the survivors, and both drops are
-- IF EXISTS.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = COALESCE(
         (SELECT array_agg(p ORDER BY ord)
            FROM unnest(permissions) WITH ORDINALITY AS t(p, ord)
           WHERE p <> 'reports.manage'),
         '{}')
 WHERE 'reports.manage' = ANY (permissions);

DROP TABLE IF EXISTS report_schedules;
DROP TABLE IF EXISTS notification_webhooks;
