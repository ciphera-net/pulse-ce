-- Rollback for 155 — put 'webhooks.manage' back on the roles SeedBuiltinRoles
-- gave it to.
--
-- ⚠️ ONLY MEANINGFUL ALONGSIDE A CODE ROLLBACK. Applied against the image that
-- removed the webhook surface, this RESTORES a defect: editing any affected
-- role 400s with
--   unknown permission: webhooks.manage
-- because that image's permission catalogue no longer contains the string. Run
-- it only when rolling the service back to an image that still ships
-- permissions.WebhooksManage — that is the state it recreates.
--
-- Scoped the way the seed scoped it: the owner role gets the full catalogue and
-- the admin role gets the default admin set, both of which carried this
-- permission. A custom role that an operator granted it to individually is NOT
-- restored — this script cannot tell such a role apart from one that never had
-- it, and inventing the grant back would be a privilege escalation written by a
-- rollback script. Those are recoverable from the pre-155 backup if it matters.
--
-- ⚠️ THE DELETED purpose='report' ROWS ARE NOT RESTORED — a DELETE cannot be
-- reversed by a script (production held zero such rows when 155 shipped). The
-- NULLed next_send_at values are likewise not recomputed: the image being
-- rolled back to recomputes next_send_at on the next create/update, and its
-- scheduler (with the #360 purpose filter) reads only purpose='report' rows,
-- of which there are none.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = array_append(permissions, 'webhooks.manage')
 WHERE is_builtin
   AND slug IN ('owner', 'admin')
   AND NOT ('webhooks.manage' = ANY (permissions));

DELETE FROM schema_migrations WHERE filename = '155_remove_notifications_webhooks_and_report_rows.sql';
