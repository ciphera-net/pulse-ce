package eventstore

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// HoldsTable is pulse.conviction_holds: one row per held (site_id, session_id), versioned by _version, a
// deletion written as a row with _deleted = 1 (ReplacingMergeTree, read with FINAL). A var only so a test can
// name another table.
var HoldsTable = "pulse.conviction_holds"

// DeleteSiteHolds takes every live hold of a site off ClickHouse, whatever wrote it: the bot filter's rules
// and an operator's manual hold (written only here, never in Postgres) and the previous filter's copies (which
// the holds mirror also carries from Postgres). A site reset and a deleted site call it: until 26-11-2026 a
// reset deleted the Postgres holds alone and left the bot filter's in place, where the Settings page's and
// Warden's counts (which read holds, not events) kept them as visits filtered.
//
// A deletion here is a TOMBSTONE, the table's own deletion: the live row again at _deleted = 1, at a version
// one second ahead of this pod's clock in nanoseconds. That is above a hold the end-of-visit loop wrote up to
// now (botfiltersettle.Settler.write versions its rows with its pass clock in nanoseconds) and above the holds
// mirror's WAL positions, so FINAL keeps the tombstone. It needs only SELECT and INSERT on the table, which the
// write identity holds; a lightweight DELETE would need ALTER DELETE, which it does not.
//
// Idempotent: a second call finds nothing live and writes nothing. A hold written after a call (the
// end-of-visit loop judging a visit it read before the reset) stays until the next call, which is why the
// reset runs it in both phases. No dirty markers: the holds of a reset site hid rows the reset deleted, and a
// deleted site has no per-day state left to build.
func (s *Store) DeleteSiteHolds(ctx context.Context, siteID string, lock SiteLock) (n uint64, err error) {
	err = lock.run(ctx, func(ctx context.Context) error {
		n, err = s.deleteSiteHolds(ctx, siteID)
		return err
	})
	return n, err
}

func (s *Store) deleteSiteHolds(ctx context.Context, siteID string) (uint64, error) {
	args := []any{clickhouse.Named("site_id", siteID)}
	var n uint64
	if err := s.queryRow(ctx, []any{&n}, `
		SELECT count() FROM `+HoldsTable+` FINAL WHERE site_id = {site_id:UUID} AND _deleted = 0`, args...); err != nil {
		return 0, fmt.Errorf("eventstore: count %s holds of %s: %w", HoldsTable, siteID, err)
	}
	if n == 0 {
		return 0, nil
	}
	version := uint64(s.now().Add(time.Second).UnixNano())
	if err := s.exec(ctx, `
		INSERT INTO `+HoldsTable+` (site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted)
		SELECT site_id, session_id, verdict_id, first_at, last_at, held_since, {version:UInt64}, 1
		FROM `+HoldsTable+` FINAL WHERE site_id = {site_id:UUID} AND _deleted = 0`,
		append(args, clickhouse.Named("version", version))...); err != nil {
		return 0, fmt.Errorf("eventstore: tombstone %s holds of %s: %w", HoldsTable, siteID, err)
	}
	return n, nil
}
