package database

import (
	"context"
	"fmt"
)

// pageRulesReprocessLockNamespace is this lock's advisory-lock namespace (the first argument to
// the two-int32 pg_advisory_lock form). Distinct from orgProvisioningLockNamespace (4207) and
// every cerberus sweep namespace — see internal/cerberus/sweeplock.go — so none of them can ever
// collide on the same (namespace, hashtext) pair.
const pageRulesReprocessLockNamespace = 4208

// TryPageRulesReprocessLock takes a per-site, non-blocking Postgres advisory lock for the
// page-rule reprocessor + rollup rebuild (design §3.3, PULSE-128), so a manual page-rule edit and
// the path-cardinality job's newly learned parent can never run two reprocess passes over the
// same site's events at once.
//
// 🔑 SAME REASONING AS TrySweepLock (internal/database/sweeplock.go), not
// internal/distributed.Lock: reprocessing a site's whole retention window can run long and its
// duration is not knowable in advance, so a Redis lease with a TTL is a guess that can expire out
// from under a slow site. An advisory lock has no lease to outrun — it is held until released or
// until the backend disconnects, so a crashed holder frees it immediately and a slow holder simply
// keeps it, never doubly held.
//
// Non-blocking (pg_try_advisory_lock, not pg_advisory_lock): the caller — a request handler or the
// hourly learning job — must not block waiting for a concurrent reprocess of the SAME site;
// (false, nil) with a no-op release means "another reprocess of this site is already running,
// skip this one", which is the ordinary case, not an error.
func (c *Client) TryPageRulesReprocessLock(ctx context.Context, siteID string) (release func(), acquired bool, err error) {
	conn, err := c.getDB().Conn(ctx)
	if err != nil {
		return func() {}, false, fmt.Errorf("page rules reprocess lock %s: connection: %w", siteID, err)
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1, hashtext($2))`, pageRulesReprocessLockNamespace, siteID).Scan(&got); err != nil {
		_ = conn.Close()
		return func() {}, false, fmt.Errorf("page rules reprocess lock %s: %w", siteID, err)
	}
	if !got {
		_ = conn.Close()
		return func() {}, false, nil
	}
	return func() {
		// * WithoutCancel: the caller's context may already be done by the time the reprocess
		// * finishes — a request that returned, a shutdown — and the unlock must still run. A lock
		// * that is never released silences every future reprocess of this site until the backend
		// * disconnects on its own.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1, hashtext($2))`, pageRulesReprocessLockNamespace, siteID)
		_ = conn.Close()
	}, true, nil
}
