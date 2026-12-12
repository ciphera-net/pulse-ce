-- 167: per-user erasure tombstones (P6 item 2, 28-08-2026).
--
-- The sibling of migration 162's `deleted_organizations`, for the same reason
-- and against the same mechanism.
--
-- 🔴 WHY THIS MUST LAND BEFORE THE ERASURE ENDPOINT, NOT WITH IT. Pulse has no
-- users table and no user FK anywhere — user cleanup is app-layer by
-- construction. `EnsureMembership` RE-CREATES an organization_members row from
-- any still-valid session JWT whenever the lookup misses, and ciphera-id issues
-- 15-minute access tokens against 30-day refresh tokens. So a cascade that
-- deletes a membership without a durable "this user is gone" fact watches the
-- row grow back minutes later, from a token that is still perfectly valid.
--
-- That is not hypothetical: it is exactly what happened to ORGANIZATIONS on
-- 25-08-2026 (F-D3), where 14 orphaned mirror org ids accumulated and 9 of them
-- were manufactured by the same day's own deletions. Migration 162 fixed it for
-- orgs. This is the identical hole on the user axis, closed before the endpoint
-- that would fall into it exists.
--
-- The tombstone is written FIRST by the erase handler, which also closes the
-- race DURING the erase itself, and makes a repeated erase call an idempotent
-- no-op rather than a second pass over already-deleted rows.
--
-- ⚠️ NOT a record of the person. The row is an opaque ciphera-id uuid that,
-- after erasure, refers to an account that no longer exists anywhere — it
-- identifies nobody and cannot be resolved back to one. It is retained
-- indefinitely on purpose: the day it is dropped, the resurrection hole reopens
-- for any refresh token still inside its 30-day window, and the honest
-- expiry for that is "never", because a token minted before erasure could in
-- principle be replayed long after.
--
-- ROLLBACK. rollback/167_user_erase_tombstones.sql drops the table. 🔴 Doing so
-- re-arms the resurrection race — do not roll back while the erase endpoint is
-- deployed.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS deleted_users (
    user_id    UUID PRIMARY KEY, -- ciphera-id user id (no cross-DB FK, as everywhere)
    deleted_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE deleted_users IS
    'Durable "this ciphera-id user is erased" fact. Consulted by EnsureMembership so a still-valid session JWT cannot re-create an organization_members row after a GDPR erasure. Sibling of deleted_organizations (migration 162).';
