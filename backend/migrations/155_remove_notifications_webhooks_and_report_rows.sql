-- Batch 3 of the pre-launch triage: the outbound-webhook surface and the
-- scheduled-report surface are removed from this service in the same release.
-- Three data consequences, all here, all idempotent.
--
-- 1) Strip 'webhooks.manage' from organization_roles.permissions. Same defect
--    class migrations 152/153 cleared for 'performance.manage' and
--    'privacy_scan.manage': internal/api/roles.go's validateRolePermissions
--    builds its allow-set from permissions.AllPermissions and rejects anything
--    outside it, while the roles UI round-trips the stored array on save. The
--    moment permissions.WebhooksManage leaves AllPermissions, every role still
--    carrying the string 400s on edit with
--      unknown permission: webhooks.manage
--    SeedBuiltinRoles put the string in the owner (full catalogue) and admin
--    (DefaultAdminPermissions) roles of every organization, so the affected set
--    is "most orgs". STRIP, THEN REMOVE, WITHIN ONE RELEASE: migrations run in
--    the NEW pod's initContainer while the OLD pod still serves (RollingUpdate,
--    maxUnavailable 0); the old catalogue accepts an array without the string,
--    the new catalogue needs it gone — this ordering has no broken window.
--    Same bounded residual as 153: the OLD image can re-seed the string into a
--    virgin org inside the rollout window (tens of seconds); the remedy is
--    re-running this statement, which is idempotent and scoped.
--
-- 2) Delete purpose='report' rows from report_schedules. The report scheduler,
--    generator and delivery path are removed in this release; a report row can
--    no longer be listed or fired (both reads filter purpose='alert') and the
--    create path rejects purpose!='alert'. Production holds zero such rows
--    (verified 24-08-2026); anywhere else they are dead configuration for a
--    feature that no longer exists. This establishes the table invariant the
--    code now assumes: every row is an alert channel. THE ROW DATA IS NOT
--    RECOVERABLE BY ROLLBACK — acceptable by decision, the feature is being
--    erased.
--    ⚠️ SECOND ROLLOUT-WINDOW RESIDUAL, same shape as statement 1's: while the
--    OLD pod still serves, its create handler defaults an omitted purpose to
--    'report', so a purpose='report' row can be written AFTER this DELETE ran
--    in the new pod's initContainer. Such a row is inert on the new image
--    (never listed, never fired, not counted by the alert cap) — the remedy is
--    re-running this statement, which is idempotent.
--
-- 3) NULL next_send_at, last_sent_at and last_error on the surviving alert
--    rows. Alert delivery is event-driven from the uptime checker and never
--    consults a clock; next_send_at was the old create path computing a "next
--    send" nothing would act on. last_sent_at/last_error are worse than dead:
--    until #360's purpose filter (24-08) the purpose-blind scheduler wrote
--    them on alert rows whenever it WRONGLY mailed one an analytics report —
--    so a surviving timestamp records the defect firing, and the alert-only
--    settings UI would render it as downtime-alert delivery evidence. All
--    three columns now have no writer (the scheduler and its two status
--    updaters are deleted in this release); the write path keeps them NULL.
--
-- NOT A TABLE DROP. notification_webhooks is deliberately KEPT: the org-delete
-- GDPR cleanup (DeleteWebhooksByOrganizationID) still writes to it, and it can
-- be dropped by a later migration once no rollback target reads it — the same
-- two-step order the privacy-scan removal used (153 strip → 154 drop).

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = array_remove(permissions, 'webhooks.manage')
 WHERE 'webhooks.manage' = ANY (permissions);

DELETE FROM report_schedules
 WHERE purpose = 'report';

UPDATE report_schedules
   SET next_send_at = NULL,
       last_sent_at = NULL,
       last_error   = NULL
 WHERE purpose = 'alert'
   AND (next_send_at IS NOT NULL OR last_sent_at IS NOT NULL OR last_error IS NOT NULL);
