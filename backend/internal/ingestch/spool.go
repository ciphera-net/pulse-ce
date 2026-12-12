package ingestch

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"
)

// Spool is where a batch waits while ClickHouse cannot take it: ingest_spool in Postgres (migration
// 232), written ONLY when an insert failed and empty in steady state (design §4A.1 — Redis is an LRU
// cache with no persistence and pods have no disk, so Postgres is the one durable store we run).
//
// 🔑 NO POSTGRES TRANSACTION OR CONNECTION IS HELD WHILE CLICKHOUSE IS CALLED. A drainer takes a
// LEASE (Claim: one committed UPDATE setting claimed_until/claimed_by), inserts with no Postgres
// connection in hand, and then deletes by id (one statement) — or releases the lease after a failed
// insert. The spool shares the primary pool with the eventbuffer's flush, so a slow ClickHouse must
// never pin connections there. A lease that expires (a drainer stalled or killed mid-insert) is taken
// by the next claimer; a batch inserted twice that way carries the same key and version both times,
// so FINAL still returns each row once.
//
// A row is written once, leased and released any number of times, and deleted once, only after
// ClickHouse acknowledged its rows. Nothing else ever updates one.
type Spool interface {
	// Put stores b for target. An error means b is NOT stored.
	Put(ctx context.Context, target string, b *Batch) error
	// Claim leases up to maxBatches of target's oldest unleased (or lease-expired) batches, by spool
	// id, holding at most maxRows rows (always at least one batch), for lease, to owner. The lease is
	// committed before Claim returns. Empty when there is nothing to claim.
	Claim(ctx context.Context, target, owner string, maxBatches, maxRows int, lease time.Duration) ([]SpooledBatch, error)
	// Delete removes the named rows: call it only after ClickHouse acknowledged them.
	Delete(ctx context.Context, spoolIDs []int64) error
	// Release ends owner's lease on the named rows early, so the next drain can take them at once.
	Release(ctx context.Context, owner string, spoolIDs []int64) error
	// Stats reports target's spool: batches, rows, and the oldest spooled_at (zero when empty).
	Stats(ctx context.Context, target string) (SpoolStats, error)
	// OldestVersion is the smallest batch_version in target's spool, leased or not (0 when empty):
	// every pod's freshness row stays below it until the batch is drained (step 3's watermark).
	OldestVersion(ctx context.Context, target string) (uint64, error)
}

// SpoolStats is a snapshot of one target's spool.
type SpoolStats struct {
	Batches int
	Rows    int
	Oldest  time.Time
}

// SpooledBatch is one leased ingest_spool row.
type SpooledBatch struct {
	SpoolID int64
	Batch   *Batch
	// DecodeErr is set (and Batch nil) when the payload cannot be read by this binary: the row stays
	// spooled, is never deleted, and the staleness alert names it.
	DecodeErr error
}

// PGSpool is the Postgres ingest_spool.
type PGSpool struct {
	pool Pool
	// spooledBy names this process on every row it writes and every lease it takes (the pod name in
	// production), for forensics only.
	spooledBy string
}

// NewPGSpool returns the spool on pool (the primary: a spool write is a write), resolved per call.
func NewPGSpool(pool Pool, spooledBy string) *PGSpool {
	return &PGSpool{pool: pool, spooledBy: spooledBy}
}

func (s *PGSpool) leaseOwner(owner string) string { return s.spooledBy + "/" + owner }

// Put inserts one batch as one row.
func (s *PGSpool) Put(ctx context.Context, target string, b *Batch) error {
	payload, format, err := encodePayload(b)
	if err != nil {
		return fmt.Errorf("ingest_spool: encode payload: %w", err)
	}
	_, err = s.pool().ExecContext(ctx, `
		INSERT INTO ingest_spool (target, format, batch_version, dedup_token, row_count, oldest_created_at, payload, spooled_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		target, format, int64(b.Version), b.Token, b.Len(), b.oldestCreatedAt(), payload, s.spooledBy)
	if err != nil {
		return fmt.Errorf("ingest_spool: insert: %w", err)
	}
	return nil
}

// Claim is one autocommitted statement: the oldest claimable rows are locked (SKIP LOCKED, so two
// claimers never wait on each other or take the same row) and leased on Postgres' clock. ORDER BY id
// is spool order (a bigserial), so batches drain in the order they were spooled. Rows past maxRows
// are released again at once.
func (s *PGSpool) Claim(ctx context.Context, target, owner string, maxBatches, maxRows int, lease time.Duration) ([]SpooledBatch, error) {
	who := s.leaseOwner(owner)
	// 🔴 A MATERIALIZED CTE, not `WHERE id IN (SELECT … LIMIT n FOR UPDATE SKIP LOCKED)`: the planner
	// may rescan such a subquery, and each rescan skips the rows it has just locked and LIMITs afresh,
	// so the UPDATE leased more than n rows (caught by TestIngestDrainIsOldestFirst: 3 batches in one
	// insert for a limit of 2). The CTE is evaluated exactly once.
	rows, err := s.pool().QueryContext(ctx, `
		WITH c AS MATERIALIZED (
		     SELECT id FROM ingest_spool
		      WHERE target = $1 AND (claimed_until IS NULL OR claimed_until < now())
		      ORDER BY id
		      LIMIT $2
		        FOR UPDATE SKIP LOCKED)
		UPDATE ingest_spool s
		   SET claimed_until = now() + $3 * interval '1 millisecond', claimed_by = $4
		  FROM c
		 WHERE s.id = c.id
		RETURNING s.id, s.format, s.batch_version, s.dedup_token, s.row_count, s.payload`,
		target, maxBatches, lease.Milliseconds(), who)
	if err != nil {
		return nil, fmt.Errorf("ingest_spool: claim: %w", err)
	}
	type claimed struct {
		id, version   int64
		format, count int
		token         string
		payload       []byte
	}
	var got []claimed
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.id, &c.format, &c.version, &c.token, &c.count, &c.payload); err != nil {
			rows.Close()
			return nil, fmt.Errorf("ingest_spool: scan claim: %w", err)
		}
		got = append(got, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("ingest_spool: iterate claim: %w", err)
	}
	rows.Close()
	sort.Slice(got, func(i, j int) bool { return got[i].id < got[j].id }) // RETURNING has no order

	var out []SpooledBatch
	var excess []int64
	total := 0
	for _, c := range got {
		if len(out) > 0 && total+c.count > maxRows {
			excess = append(excess, c.id)
			continue
		}
		total += c.count
		sb := SpooledBatch{SpoolID: c.id}
		decoded := &Batch{Version: uint64(c.version), Token: c.token}
		if err := decodePayload(c.format, c.payload, decoded); err != nil {
			sb.DecodeErr = fmt.Errorf("spool row %d: %w", c.id, err)
		} else {
			sb.Batch = decoded
		}
		out = append(out, sb)
	}
	if len(excess) > 0 {
		if err := s.Release(ctx, owner, excess); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Delete removes acknowledged rows, whoever holds their lease now: their rows are in ClickHouse.
func (s *PGSpool) Delete(ctx context.Context, spoolIDs []int64) error {
	if len(spoolIDs) == 0 {
		return nil
	}
	if _, err := s.pool().ExecContext(ctx, `DELETE FROM ingest_spool WHERE id = ANY($1)`, pq.Array(spoolIDs)); err != nil {
		return fmt.Errorf("ingest_spool: delete acknowledged: %w", err)
	}
	return nil
}

// Release clears owner's lease; a lease another claimer has since taken is left alone.
func (s *PGSpool) Release(ctx context.Context, owner string, spoolIDs []int64) error {
	if len(spoolIDs) == 0 {
		return nil
	}
	if _, err := s.pool().ExecContext(ctx, `
		UPDATE ingest_spool SET claimed_until = NULL, claimed_by = NULL
		 WHERE id = ANY($1) AND claimed_by = $2`, pq.Array(spoolIDs), s.leaseOwner(owner)); err != nil {
		return fmt.Errorf("ingest_spool: release: %w", err)
	}
	return nil
}

// Stats reads the spool's size and age. The table is empty in steady state, so this is a scan of
// nothing; during an outage it is a scan of a few thousand narrow rows at most.
func (s *PGSpool) Stats(ctx context.Context, target string) (SpoolStats, error) {
	var st SpoolStats
	var oldest sql.NullTime
	if err := s.pool().QueryRowContext(ctx, `
		SELECT count(*), COALESCE(sum(row_count), 0), min(spooled_at)
		  FROM ingest_spool WHERE target = $1`, target).Scan(&st.Batches, &st.Rows, &oldest); err != nil {
		return SpoolStats{}, fmt.Errorf("ingest_spool: stats: %w", err)
	}
	if oldest.Valid {
		st.Oldest = oldest.Time
	}
	return st, nil
}

// OldestVersion reads the smallest spooled version for target. Empty in steady state.
func (s *PGSpool) OldestVersion(ctx context.Context, target string) (uint64, error) {
	var v sql.NullInt64
	if err := s.pool().QueryRowContext(ctx, `SELECT min(batch_version) FROM ingest_spool WHERE target = $1`, target).Scan(&v); err != nil {
		return 0, fmt.Errorf("ingest_spool: oldest version: %w", err)
	}
	if !v.Valid {
		return 0, nil
	}
	return uint64(v.Int64), nil
}
