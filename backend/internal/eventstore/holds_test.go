package eventstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// Verdict ids for the three kinds of hold a site carries in pulse.conviction_holds: a bot filter rule's, an
// operator's manual hold (botfilter/manual, the real id) and one of the previous filter's, as the holds mirror
// copies them. The store reads no verdict id, so the rule's and the previous filter's are arbitrary UUIDs.
const (
	ruleVerdict     = "c3a4b5d6-0000-5000-8000-000000000001"
	manualVerdict   = "8e09bf90-46ca-5ceb-b6bc-d53219309ef3"
	previousVerdict = "1f2e3d4c-0000-4000-8000-000000000002"
)

func seedHold(t *testing.T, site, session, verdict string, version uint64, deleted uint8) {
	t.Helper()
	first := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	if err := adminConn(t).Exec(context.Background(), `
		INSERT INTO pulse.conviction_holds (site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted)
		VALUES ({site:UUID}, {session:String}, {verdict:UUID}, {first:DateTime64(6, 'UTC')}, {last:DateTime64(6, 'UTC')},
		        {held:DateTime64(6, 'UTC')}, {version:UInt64}, {deleted:UInt8})`,
		clickhouse.Named("site", site), clickhouse.Named("session", session), clickhouse.Named("verdict", verdict),
		clickhouse.Named("first", first), clickhouse.Named("last", first.Add(time.Minute)),
		clickhouse.Named("held", first.Add(31*time.Minute)), clickhouse.Named("version", version),
		clickhouse.Named("deleted", deleted)); err != nil {
		t.Fatalf("seed hold: %v", err)
	}
}

// liveHolds is the site's holds as every reader sees them: FINAL, not deleted.
func liveHolds(t *testing.T, site string) map[string]string {
	t.Helper()
	rows, err := adminConn(t).Query(context.Background(), `
		SELECT session_id, toString(verdict_id) FROM pulse.conviction_holds FINAL
		WHERE site_id = {site:UUID} AND _deleted = 0`, clickhouse.Named("site", site))
	if err != nil {
		t.Fatalf("read holds: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var s, v string
		if err := rows.Scan(&s, &v); err != nil {
			t.Fatal(err)
		}
		out[s] = v
	}
	return out
}

// A site's holds go, every writer's, as the write identity (whose grants are SELECT and INSERT on the table,
// so a lightweight DELETE would be refused here first); another site's stay; a released session is not
// counted; a second call writes nothing; a hold written after the tombstones stays until the next call. The
// rule's hold is written at the store's own clock: a tombstone at the clock instead of one second past it
// would tie with it, and the hold would stay live.
func TestDeleteSiteHoldsTakesEveryWritersHoldOfTheSite(t *testing.T) {
	ctx := context.Background()
	s := writerStore(t)
	now := time.Now().UTC()
	eventstore.SetClock(s, func() time.Time { return now })
	site, other := newSite(t), newSite(t)
	at := uint64(now.UnixNano())

	ruleSession, manualSession, previousSession, goneSession := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedHold(t, site, ruleSession, ruleVerdict, at, 0)                    // the loop wrote it at this instant
	seedHold(t, site, manualSession, manualVerdict, at-10, 0)             // an operator, earlier
	seedHold(t, site, previousSession, previousVerdict, 4_000_000_000, 0) // a WAL position, the mirror's domain
	seedHold(t, site, goneSession, ruleVerdict, 100, 0)
	seedHold(t, site, goneSession, ruleVerdict, 200, 1) // already released
	otherSession := uuid.NewString()
	seedHold(t, other, otherSession, ruleVerdict, at, 0)

	n, err := s.DeleteSiteHolds(ctx, site, noLock)
	if err != nil {
		t.Fatalf("DeleteSiteHolds: %v", err)
	}
	if n != 3 {
		t.Errorf("counted %d live holds, want 3 (the released session is not live)", n)
	}
	if got := liveHolds(t, site); len(got) != 0 {
		t.Fatalf("holds still live after the deletion: %v", got)
	}
	if got := liveHolds(t, other); got[otherSession] != ruleVerdict || len(got) != 1 {
		t.Fatalf("another site's holds: %v; want its one hold untouched", got)
	}

	if n, err := s.DeleteSiteHolds(ctx, site, noLock); err != nil || n != 0 {
		t.Fatalf("a second call = %d, %v; want 0, nil", n, err)
	}

	// The end-of-visit loop holds a visit after the tombstones (it read the visit before the reset): its
	// version is its own later clock, so the hold is live until the next call takes it.
	late := uuid.NewString()
	seedHold(t, site, late, ruleVerdict, uint64(now.Add(5*time.Second).UnixNano()), 0)
	if got := liveHolds(t, site); got[late] == "" {
		t.Fatalf("a hold written after the tombstones is not live: %v", got)
	}
	eventstore.SetClock(s, func() time.Time { return now.Add(10 * time.Second) })
	if n, err := s.DeleteSiteHolds(ctx, site, noLock); err != nil || n != 1 {
		t.Fatalf("the next call = %d, %v; want 1, nil", n, err)
	}
	if got := liveHolds(t, site); len(got) != 0 {
		t.Fatalf("holds still live after the next call: %v", got)
	}
}

// A deleted site's holds go with its events, as its engagement does, whatever wrote them.
func TestDeleteSiteEventsTakesTheSitesHolds(t *testing.T) {
	ctx := context.Background()
	s := writerStore(t)
	gone, kept := newSite(t), newSite(t)
	at := uint64(time.Now().UnixNano())
	seedHold(t, gone, uuid.NewString(), ruleVerdict, at, 0)
	seedHold(t, gone, uuid.NewString(), previousVerdict, 4_000_000_000, 0)
	keptSession := uuid.NewString()
	seedHold(t, kept, keptSession, manualVerdict, at, 0)

	// No events at all: the holds still go (a site whose events an earlier pass already removed).
	if _, err := s.DeleteSiteEvents(ctx, gone, noLock); err != nil {
		t.Fatalf("DeleteSiteEvents: %v", err)
	}
	if got := liveHolds(t, gone); len(got) != 0 {
		t.Fatalf("a deleted site's holds are still live: %v", got)
	}
	if got := liveHolds(t, kept); got[keptSession] != manualVerdict {
		t.Fatalf("another site's hold: %v", got)
	}
}
