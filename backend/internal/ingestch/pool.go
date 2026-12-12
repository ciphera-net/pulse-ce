package ingestch

import "database/sql"

// Pool returns the Postgres pool for ONE call; never keep what it returns. In production it is the
// database client's GetDB method value (`db.GetDB`, not `db.GetDB()`): the client swaps its pool on
// every Vault credential rotation (about every 53 minutes) and closes the old one ten seconds later
// (database.Client.Reconnect). A *sql.DB captured at boot therefore fails every statement with
// `sql: database is closed` from the first rotation on, which is what happened in production on
// 11-10-2026: the spool, the accepted counter and the freshness row (whose acked_through reads the
// spool) of every pod stopped working about 53 minutes after its boot, and under the cut the readers'
// watermark would have frozen with them. TestPGStoresFollowAPoolSwap pins the stores;
// TestBootNeverHandsAPoolSnapshotToAComponent (cmd/server) pins the wiring.
type Pool func() *sql.DB
