package database

import (
	"database/sql"
	"log/slog"
)

// * BeginDrain releases this process's idle Postgres connections the moment shutdown starts
// * (SIGTERM), and keeps every pool from holding idle connections afterwards.
// *
// * postgres-main has 97 usable connections shared by every service (INFRA-52). A rollout overlaps
// * a terminating pod with two new ones (maxSurge 1, and Kubernetes does not count a terminating
// * pod), and each pod kept its idle pool open until the process exited, after the HTTP drain and
// * the final flushes. So the overlap added a whole pod's pool on top of the two new ones and filled
// * the server: 92 and 97 backends measured during two rollouts on 08-11-2026, with CI tasks lost to
// * refused connections. With the idle pool released here, a terminating pod holds only the
// * connections in use; a query during the drain opens a connection and closes it when it is done.
// *
// * Safe to call more than once; only the first call releases anything.
func (c *Client) BeginDrain() {
	if !c.draining.CompareAndSwap(false, true) {
		return
	}
	released := 0
	for _, db := range []*sql.DB{c.dbPtr.Load(), c.writerPtr.Load(), c.replicaPtr.Load()} {
		if db == nil {
			continue
		}
		released += db.Stats().Idle
		// * database/sql closes the idle connections above the new limit at once; for n <= 0 it
		// * keeps none.
		db.SetMaxIdleConns(0)
	}
	slog.Info("database pools: idle connections released for shutdown", "released", released)
}

// * applyDrain keeps a pool opened during the drain (a credential rotation's new pools) from
// * holding idle connections. A no-op before BeginDrain.
func (c *Client) applyDrain(db *sql.DB) {
	if db != nil && c.draining.Load() {
		db.SetMaxIdleConns(0)
	}
}
