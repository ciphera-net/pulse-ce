package botfiltersettle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestStatus(t *testing.T) (*RedisStatus, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewRedisStatus(rdb), mr
}

// * The page shows the newest pass and the newest success separately: a failed pass replaces the first
// * and leaves the second, so "the loop is failing since X" stays readable.
func TestRedisStatusKeepsTheLastSuccessThroughAFailure(t *testing.T) {
	ctx := context.Background()
	s, mr := newTestStatus(t)

	st, err := s.Read(ctx)
	if err != nil || st.Last != nil || st.LastSuccess != nil {
		t.Fatalf("an empty store reads as no pass: %+v %v", st, err)
	}

	ok := PassReport{At: t0, OK: true, Visits: 4178, Added: 289, TookMS: 920}
	if err := s.Save(ctx, ok); err != nil {
		t.Fatal(err)
	}
	failed := PassReport{At: t0.Add(5 * time.Minute), OK: false, Error: strings.Repeat("x", 1000)}
	if err := s.Save(ctx, failed); err != nil {
		t.Fatal(err)
	}
	st, err = s.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Last == nil || st.Last.OK || !st.Last.At.Equal(failed.At) || len(st.Last.Error) != maxErrorLen {
		t.Fatalf("last must be the failed pass with its error cut to %d: %+v", maxErrorLen, st.Last)
	}
	if st.LastSuccess == nil || !st.LastSuccess.At.Equal(ok.At) || st.LastSuccess.Added != 289 {
		t.Fatalf("last success must survive a failure: %+v", st.LastSuccess)
	}
	if ttl := mr.TTL(statusKeyLast); ttl <= 0 || ttl > statusTTL {
		t.Fatalf("reports expire: ttl %v", ttl)
	}
}

type recordingStore struct {
	got []PassReport
	err error
}

func (r *recordingStore) Save(_ context.Context, p PassReport) error {
	r.got = append(r.got, p)
	return r.err
}

func (r *recordingStore) Read(context.Context) (Status, error) { return Status{}, nil }

func TestReportCarriesThePassOutcome(t *testing.T) {
	rec := &recordingStore{err: errors.New("redis down")}
	s := &Settler{Status: rec, now: func() time.Time { return t0 }}
	s.report(context.Background(), t0, Stats{Visits: 10, Added: 2, Exempt: 1}, nil)
	s.report(context.Background(), t0, Stats{}, errors.New("read visits: code 241"))
	if len(rec.got) != 2 {
		t.Fatalf("a failed save must not stop later reports: %+v", rec.got)
	}
	if !rec.got[0].OK || rec.got[0].Visits != 10 || rec.got[0].Added != 2 || rec.got[0].Exempt != 1 || rec.got[0].Error != "" {
		t.Errorf("ok pass: %+v", rec.got[0])
	}
	if rec.got[1].OK || rec.got[1].Error != "read visits: code 241" {
		t.Errorf("failed pass: %+v", rec.got[1])
	}
	(&Settler{now: time.Now}).report(context.Background(), t0, Stats{}, nil) // no store: nothing to do, no panic
}
