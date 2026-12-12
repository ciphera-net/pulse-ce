package dataimport_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * The revocation queue's drain (design §3.2, review finding 26-09-2026). The paths that QUEUE a
// * credential — every terminal transition and every delete — are pinned where they live
// * (internal/database, internal/api, internal/retention); this pins what the drain does with a
// * queued one. Each fake has a source name of its own, so a drain here never claims another
// * test's row in a shared database.

// queue puts one sealed credential on the revocation queue directly, as a trigger would.
func queue(t *testing.T, db *database.Client, source string, sealed []byte) (id, importID string) {
	t.Helper()
	importID = uuid.NewString()
	if err := db.DB().QueryRow(`INSERT INTO data_import_revocations (import_id, source, encrypted_credential)
		VALUES ($1, $2, $3) RETURNING id`, importID, source, sealed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM data_import_revocations WHERE id = $1`, id) })
	return id, importID
}

func sealed(t *testing.T, plaintext string) []byte {
	t.Helper()
	b, err := dataimport.SealCredential(dataimporttest.Key, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type queued struct {
	attempts int
	next     time.Time
}

// row reads one queue row; ok is false once it is gone.
func row(t *testing.T, db *database.Client, id string) (q queued, ok bool) {
	t.Helper()
	err := db.DB().QueryRow(`SELECT attempts, next_attempt_at FROM data_import_revocations WHERE id = $1`, id).
		Scan(&q.attempts, &q.next)
	if err != nil {
		return q, false
	}
	return q, true
}

func makeDue(t *testing.T, db *database.Client, id string) {
	t.Helper()
	if _, err := db.DB().Exec(`UPDATE data_import_revocations SET next_attempt_at = now() - interval '1 second' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

// 🔴 THE REVIEW'S MAJOR FINDING. The terminal write commits and the process dies before anything
// reaches the source (a rollout, an OOM kill). Before the queue, that write had already NULLed
// the credential and only the dead process held a copy: a live refresh token that no row, metric
// or log could ever find again. Now the same commit queues it, and whichever worker runs next
// revokes it.
func TestDataImportACrashAfterTheTerminalWriteStillRevokes(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	fake := &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8]}
	imp := dataimporttest.SeedLiveImport(t, db, fake.Name, site.ID, nil, "grant-crash")

	// What the dead worker got done: the terminal write, and nothing after it.
	if err := db.FailDataImport(ctx, imp.ID, dataimport.CodeSourceUnavailable); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetDataImport(ctx, imp.ID); got.EncryptedCredential != nil {
		t.Fatal("a failed import must not hold its credential")
	}
	if q := dataimporttest.Queued(t, db, imp.ID); len(q) != 1 || q[0] != "grant-crash" {
		t.Fatalf("the terminal write must queue the credential it forgot, queued %v", q)
	}

	// A fresh process: nothing in memory, only the queue.
	if n := fake.Drain(db); n != 1 {
		t.Fatalf("the drain settled %d revocations, want 1", n)
	}
	if revoked := fake.Revoked(); len(revoked) != 1 || string(revoked[0]) != "grant-crash" {
		t.Fatalf("revoked %d credentials, want the dead worker's one, decrypted", len(revoked))
	}
	if q := dataimporttest.Queued(t, db, imp.ID); len(q) != 0 {
		t.Fatalf("a revoked credential must leave the queue, %d left", len(q))
	}
	if n := fake.Drain(db); n != 0 || len(fake.Revoked()) != 1 {
		t.Fatalf("a second drain reached the source again (%d settled, %d revokes)", n, len(fake.Revoked()))
	}
}

// A revoke this process cuts short (shutdown, a lost lock) is not the source's answer: the row
// keeps its lease, nothing is counted, and the next claim after the lease revokes it.
func TestDataImportARevokeCutShortIsRetriedAfterItsLease(t *testing.T) {
	db := dbtesting.OpenDB(t)
	fake := &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8]}
	id, _ := queue(t, db, fake.Name, sealed(t, "grant-lease"))

	ctx, stop := context.WithCancel(context.Background())
	fake.RevokeErr = func(rctx context.Context, _ []byte) error {
		stop() // the pod is told to stop while the request is in flight
		<-rctx.Done()
		return rctx.Err()
	}
	if n := fake.Revoker(db).Drain(ctx, time.Now().Add(time.Minute)); n != 0 {
		t.Fatalf("a revoke cut short by shutdown counted as settled (%d)", n)
	}
	q, ok := row(t, db, id)
	if !ok || q.attempts != 0 || !q.next.After(time.Now().Add(time.Minute)) {
		t.Fatalf("a cut-short revoke must keep its row, uncounted, under its lease: ok=%v %+v", ok, q)
	}
	if n := fake.Drain(db); n != 0 {
		t.Fatalf("a leased row was claimed again before its lease ran out (%d)", n)
	}

	fake.RevokeErr = nil
	makeDue(t, db, id) // the lease runs out
	if n := fake.Drain(db); n != 1 || len(fake.Revoked()) != 1 {
		t.Fatalf("after the lease: settled %d, revoked %d, want 1 and 1", n, len(fake.Revoked()))
	}
	if _, ok := row(t, db, id); ok {
		t.Fatal("the revoked row is still queued")
	}
}

func revocationCount(t *testing.T, outcome string) float64 {
	t.Helper()
	return counterValue(t, metrics.DataImportRevocations.WithLabelValues(outcome))
}

// A source that refuses transiently is asked again with a growing backoff, and after ten
// refusals the revocation is given up: counted abandoned, which is what the alert fires on.
func TestDataImportARefusedRevokeBacksOffThenIsAbandoned(t *testing.T) {
	db := dbtesting.OpenDB(t)
	fake := &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8],
		RevokeErr: func(context.Context, []byte) error { return errors.New("source answered 503") }}
	id, _ := queue(t, db, fake.Name, sealed(t, "grant-refused"))
	retried, abandoned := revocationCount(t, "retried"), revocationCount(t, "abandoned")

	fake.Drain(db)
	q, ok := row(t, db, id)
	if !ok || q.attempts != 1 || q.next.Before(time.Now().Add(50*time.Second)) || q.next.After(time.Now().Add(70*time.Second)) {
		t.Fatalf("after one refusal: ok=%v %+v, want attempts 1 and ~1 min out", ok, q)
	}
	makeDue(t, db, id)
	fake.Drain(db)
	if q, _ := row(t, db, id); q.attempts != 2 || q.next.Before(time.Now().Add(110*time.Second)) {
		t.Fatalf("after two refusals: %+v, want attempts 2 and ~2 min out", q)
	}
	for i := 3; i <= 10; i++ {
		makeDue(t, db, id)
		fake.Drain(db)
	}
	if _, ok := row(t, db, id); ok {
		t.Fatal("the tenth refusal must give the revocation up")
	}
	if got := revocationCount(t, "retried") - retried; got != 9 {
		t.Fatalf("retried moved by %v, want 9", got)
	}
	if got := revocationCount(t, "abandoned") - abandoned; got != 1 {
		t.Fatalf("abandoned moved by %v, want 1", got)
	}
	if len(fake.Revoked()) != 0 {
		t.Fatal("a refused revoke was recorded as revoked")
	}
}

// When retrying can never help — the source says so, or the credential does not decrypt — the
// revocation is given up at once rather than retried for five hours.
func TestDataImportAnUnrevocableCredentialIsAbandonedAtOnce(t *testing.T) {
	db := dbtesting.OpenDB(t)
	for name, tc := range map[string]struct {
		sealed    func(t *testing.T) []byte
		revokeErr error
	}{
		"terminal":      {sealed: func(t *testing.T) []byte { return sealed(t, "grant-terminal") }, revokeErr: dataimport.Terminal("", errors.New("client credentials rejected"))},
		"undecryptable": {sealed: func(*testing.T) []byte { return []byte("not sealed under this key") }},
	} {
		t.Run(name, func(t *testing.T) {
			var calls int
			fake := &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8],
				RevokeErr: func(context.Context, []byte) error { calls++; return tc.revokeErr }}
			id, _ := queue(t, db, fake.Name, tc.sealed(t))
			abandoned := revocationCount(t, "abandoned")

			if n := fake.Drain(db); n != 1 {
				t.Fatalf("settled %d, want 1", n)
			}
			if _, ok := row(t, db, id); ok {
				t.Fatal("an unrevocable credential must leave the queue at once")
			}
			if got := revocationCount(t, "abandoned") - abandoned; got != 1 {
				t.Fatalf("abandoned moved by %v, want 1", got)
			}
			if name == "undecryptable" && calls != 0 {
				t.Fatal("a credential that does not decrypt reached the source")
			}
		})
	}
}

// A drain claims only the sources its registry can revoke: another source's row stays queued
// (and goes overdue, which the stuck alert names) instead of being dropped as unrevocable.
func TestDataImportADrainClaimsOnlyItsOwnSources(t *testing.T) {
	db := dbtesting.OpenDB(t)
	mine := &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8]}
	other := "unregistered-" + uuid.NewString()[:8]
	_, _ = queue(t, db, mine.Name, sealed(t, "grant-mine"))
	otherID, _ := queue(t, db, other, sealed(t, "grant-other"))

	if n := dataimport.NewRevoker(db, dataimporttest.Key, dataimport.NewRegistry()).Drain(context.Background(), time.Now().Add(time.Minute)); n != 0 {
		t.Fatalf("a revoker with no adapters settled %d", n)
	}
	if n := mine.Drain(db); n != 1 || len(mine.Revoked()) != 1 || string(mine.Revoked()[0]) != "grant-mine" {
		t.Fatalf("settled %d, revoked %v; want only its own source's credential", n, mine.Revoked())
	}
	if q, ok := row(t, db, otherID); !ok || q.attempts != 0 {
		t.Fatalf("another source's revocation was touched: ok=%v %+v", ok, q)
	}
}

// A nil registry resolves nothing; a drain over it is a no-op, never a panic.
func TestDataImportADrainWithNoRegistryIsANoOp(t *testing.T) {
	if n := dataimport.NewRevoker(nil, dataimporttest.Key, nil).Drain(context.Background(), time.Now().Add(time.Minute)); n != 0 {
		t.Fatalf("settled %d", n)
	}
}
