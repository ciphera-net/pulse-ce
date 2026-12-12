package sitesightings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fakeStore is the recorder's store: it keeps what a flush hands it, and fails on demand.
type fakeStore struct {
	flushed  [][]database.ScriptSighting
	flushErr error
	// duringFlush runs while a flush is in the store: what a refusal arriving at that moment does.
	duringFlush func()
	purged      []time.Time
	purgeErr    error
}

func (s *fakeStore) FlushScriptSightings(_ context.Context, batch []database.ScriptSighting) error {
	if s.duringFlush != nil {
		s.duringFlush()
	}
	if s.flushErr != nil {
		return s.flushErr
	}
	s.flushed = append(s.flushed, append([]database.ScriptSighting(nil), batch...))
	return nil
}

func (s *fakeStore) DeleteStaleScriptSightings(_ context.Context, cutoff time.Time) (int64, error) {
	s.purged = append(s.purged, cutoff)
	return 3, s.purgeErr
}

func (s *fakeStore) rows() map[string]database.ScriptSighting {
	out := map[string]database.ScriptSighting{}
	for _, batch := range s.flushed {
		for _, r := range batch {
			out[r.SiteID+" "+r.Host] = r
		}
	}
	return out
}

// * Classify decides what a sighting stores. A public DNS name is kept as itself; a host on somebody's own machine or
// * network is kept under the one name LocalHost, whatever it was called; a public address written as numbers, and
// * anything that is not a DNS name, is not kept.
// *
// * 🔴 The local rows are the privacy half: a machine's name on a home network can carry a person's name, and none
// * may reach the table.
// *
// * MUTATION CHECK: keep a local host under its own name and every local row goes red; keep a numbered public
// * address and those rows go red; treat a privately managed suffix (github.io) as local and that row goes red.
func TestClassify(t *testing.T) {
	type want struct {
		host, kind string
		ok         bool
	}
	other := func(h string) want { return want{h, database.SightingKindOther, true} }
	local := want{LocalHost, database.SightingKindLocal, true}
	notKept := want{}

	for raw, w := range map[string]want{
		// A public DNS name, as itself.
		"example.org":            other("example.org"),
		"Staging.Example.ORG":    other("staging.example.org"),
		"example.org.":           other("example.org"),
		"  example.org ":         other("example.org"),
		"xn--mnchen-3ya.de":      other("xn--mnchen-3ya.de"),
		"my-site.github.io":      other("my-site.github.io"),
		"shop.example.co.uk":     other("shop.example.co.uk"),
		"preview-123.vercel.app": other("preview-123.vercel.app"),
		"gtm-msr.appspot.com":    other("gtm-msr.appspot.com"),
		"a.b.c.d.e.example.com":  other("a.b.c.d.e.example.com"),
		// Somebody's own machine or network: one name for all of them.
		"localhost":            local,
		"LOCALHOST":            local,
		"app.localhost":        local,
		"marias-macbook.local": local,
		"printer.lan":          local,
		"nas.home.arpa":        local,
		"wiki.internal":        local,
		"mysite.test":          local,
		"devbox":               local,
		"intranet":             local,
		"arpa":                 local,
		"127.0.0.1":            local,
		"10.0.0.7":             local,
		"192.168.1.20":         local,
		"172.16.4.4":           local,
		"169.254.10.10":        local,
		"::1":                  local,
		"fe80::1":              local,
		"fd12:3456:789a::1":    local,
		"0.0.0.0":              local,
		"home.arpa":            local,
		// A public address written as numbers, and the reverse names that spell one out: not kept.
		"7.113.0.203.in-addr.arpa": notKept,
		"in-addr.arpa":             notKept,
		"203.0.113.7":              notKept,
		"8.8.8.8":                  notKept,
		"2001:db8::1":              notKept,
		// Not a DNS name: not kept.
		"":                                notKept,
		"   ":                             notKept,
		"exa mple.org":                    notKept,
		"example..org":                    notKept,
		"-example.org":                    notKept,
		"example-.org":                    notKept,
		"exam_ple.org":                    notKept,
		"example.org/path":                notKept,
		"example.org:8080":                notKept,
		"<script>.example.org":            notKept,
		"münchen.de":                      notKept,
		strings.Repeat("a", 64) + ".org":  notKept,
		strings.Repeat("a.", 127) + "com": notKept, // 257 characters
		"fe80::1%eth0":                    notKept,
	} {
		host, kind, ok := Classify(raw)
		if host != w.host || kind != w.kind || ok != w.ok {
			t.Errorf("Classify(%q) = (%q, %q, %v), want (%q, %q, %v)", raw, host, kind, ok, w.host, w.kind, w.ok)
		}
	}
}

// * Note merges what it is told about one site and host into one row (its events counted, its window widened), and
// * Flush hands the store each row once.
// *
// * MUTATION CHECK: start a new entry on every Note and the events go red; never move `last` and the window goes red.
func TestNoteMergesAndFlushWritesOnce(t *testing.T) {
	store := &fakeStore{}
	r := New(store, time.Hour)
	clock := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return clock }

	r.Note("site-1", "example.org")
	clock = clock.Add(2 * time.Second)
	r.Note("site-1", "EXAMPLE.org.")
	r.Note("site-1", "marias-macbook.local")
	r.Note("site-2", "example.org")
	clock = clock.Add(3 * time.Second)
	r.Note("site-1", "example.org")

	if r.Pending() != 3 {
		t.Fatalf("%d host(s) pending, want 3", r.Pending())
	}
	r.Flush(context.Background())
	if r.Pending() != 0 || len(store.flushed) != 1 {
		t.Fatalf("after a flush: %d pending, %d batch(es) written", r.Pending(), len(store.flushed))
	}
	rows := store.rows()
	first := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if got := rows["site-1 example.org"]; got.Events != 3 || got.Kind != database.SightingKindOther || !got.FirstSeenAt.Equal(first) || !got.LastSeenAt.Equal(first.Add(5*time.Second)) {
		t.Errorf("site-1 example.org: %+v, want 3 events from 12:00:00 to 12:00:05", got)
	}
	if got := rows["site-1 "+LocalHost]; got.Events != 1 || got.Kind != database.SightingKindLocal {
		t.Errorf("site-1's local page: %+v, want 1 event of kind local under %q", got, LocalHost)
	}
	if got := rows["site-2 example.org"]; got.Events != 1 {
		t.Errorf("site-2 example.org: %+v, want 1 event", got)
	}
	for k := range rows {
		if strings.Contains(k, "marias") {
			t.Errorf("a machine's own name reached the store: %q", k)
		}
	}

	// * Nothing pending: the store is not called at all.
	r.Flush(context.Background())
	if len(store.flushed) != 1 {
		t.Errorf("an empty flush called the store")
	}
}

// * The bounds, because the host is whatever a request says. Between two flushes one site holds at most
// * maxPendingPerSite hosts, so a flood naming one site stops there and every other site is still recorded; and the
// * recorder holds at most maxPending in all. A host that is already pending is still counted when a bound is full.
// *
// * MUTATION CHECK: drop the per-site bound and the flooded site holds every host (red), and with the total bound
// * the other site is turned away (red); drop the total bound and the last count goes red.
func TestTheBoundsHoldAFloodToOneSite(t *testing.T) {
	store := &fakeStore{}
	r := New(store, time.Hour)
	turnedAway := testutil.ToFloat64(metrics.IngestScriptSightings.WithLabelValues(outcomeTurnedAway))

	// * A flood naming one site with a new host each time.
	for i := 0; i < maxPending+500; i++ {
		r.Note("site-flooded", fmt.Sprintf("host-%d.example.org", i))
	}
	if r.Pending() != maxPendingPerSite {
		t.Fatalf("a flood naming one site left %d host(s) pending, want its share of %d", r.Pending(), maxPendingPerSite)
	}
	// * Another site is recorded as if nothing had happened, and a host the flooded site already holds still counts.
	r.Note("site-quiet", "example.org")
	r.Note("site-flooded", "host-0.example.org")
	r.Flush(context.Background())
	rows := store.rows()
	if got := rows["site-quiet example.org"]; got.Events != 1 {
		t.Errorf("the other site was not recorded during the flood: %+v", got)
	}
	if got := rows["site-flooded host-0.example.org"]; got.Events != 2 {
		t.Errorf("a host already pending was not counted while the site's share was full: %+v", got)
	}
	if got := testutil.ToFloat64(metrics.IngestScriptSightings.WithLabelValues(outcomeTurnedAway)) - turnedAway; got != float64(maxPending+500-maxPendingPerSite) {
		t.Errorf("turned away %v sighting(s), want %d", got, maxPending+500-maxPendingPerSite)
	}

	// * The total: many sites, one host each.
	r = New(&fakeStore{}, time.Hour)
	for i := 0; i < maxPending+500; i++ {
		r.Note(fmt.Sprintf("site-%d", i), "example.org")
	}
	if r.Pending() != maxPending {
		t.Errorf("%d host(s) pending, want the bound of %d", r.Pending(), maxPending)
	}
}

// * A failed flush loses nothing: the batch failed as a whole (one transaction), so its rows are put back, merged
// * with whatever arrived for the same host while the flush was in the store, and the next flush writes them once.
// *
// * MUTATION CHECK: discard the batch on failure and the pending count goes red; put it back over what arrived
// * meanwhile instead of merging (overwrite its events) and the count of events goes red.
func TestAFailedFlushKeepsItsSightings(t *testing.T) {
	store := &fakeStore{flushErr: errors.New("connection refused")}
	r := New(store, time.Hour)
	clock := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return clock }
	failures := testutil.ToFloat64(metrics.IngestScriptSightingFlushFailures)

	r.Note("site-1", "example.org")
	r.Note("site-1", "example.org")
	// * While the failing flush is in the store, the same host is refused once more, four seconds later.
	store.duringFlush = func() {
		clock = clock.Add(4 * time.Second)
		r.Note("site-1", "example.org")
	}
	r.Flush(context.Background())
	store.duringFlush = nil
	if r.Pending() != 1 {
		t.Fatalf("after a failed flush %d host(s) are pending, want the 1 that failed", r.Pending())
	}
	if got := testutil.ToFloat64(metrics.IngestScriptSightingFlushFailures) - failures; got != 1 {
		t.Errorf("flush failures rose by %v, want 1", got)
	}

	// * One more arrives while the batch waits for the next flush.
	clock = clock.Add(6 * time.Second)
	r.Note("site-1", "example.org")
	store.flushErr = nil
	r.Flush(context.Background())

	got := store.rows()["site-1 example.org"]
	first := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if got.Events != 4 || !got.FirstSeenAt.Equal(first) || !got.LastSeenAt.Equal(first.Add(10*time.Second)) {
		t.Errorf("after the retry: %+v, want 4 events (2 that failed, 1 during the flush, 1 after) from 12:00:00 to 12:00:10", got)
	}
	if len(store.flushed) != 1 || r.Pending() != 0 {
		t.Errorf("%d batch(es) written and %d pending, want 1 and 0", len(store.flushed), r.Pending())
	}
}

// * The recorder deletes the rows not seen for Retention itself, and a purge that fails is counted with every other
// * retention sweep, under the table's name.
// *
// * MUTATION CHECK: purge with a cutoff of now and the cutoff goes red; drop the failure counter and its count
// * goes red.
func TestPurgeDeletesRowsNotSeenForRetention(t *testing.T) {
	store := &fakeStore{}
	r := New(store, time.Hour)
	clock := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return clock }

	r.purge(context.Background())
	if len(store.purged) != 1 || !store.purged[0].Equal(clock.Add(-Retention)) {
		t.Fatalf("purged with cutoff(s) %v, want one at %v", store.purged, clock.Add(-Retention))
	}
	if Retention != 30*24*time.Hour {
		t.Errorf("Retention = %v; the table's comment and the docs say 30 days", Retention)
	}

	failures := testutil.ToFloat64(metrics.RetentionPurgeFailures.WithLabelValues("site_script_sightings"))
	store.purgeErr = errors.New("connection refused")
	r.purge(context.Background())
	if got := testutil.ToFloat64(metrics.RetentionPurgeFailures.WithLabelValues("site_script_sightings")) - failures; got != 1 {
		t.Errorf("a failed purge raised the retention failure counter by %v, want 1", got)
	}
}

// * A recorder that is not wired is a no-op, not a panic: nil itself, or without a store. And a host that is not
// * kept is counted, never pending.
// *
// * MUTATION CHECK: drop the nil guards and this panics; let a host that is not kept through and Pending goes red.
func TestAnUnwiredRecorderAndAHostThatIsNotKept(t *testing.T) {
	var none *Recorder
	none.Note("site-1", "example.org")
	none.Flush(context.Background())
	if none.Pending() != 0 {
		t.Error("a nil recorder reports something pending")
	}
	unwired := New(nil, time.Hour)
	unwired.Note("site-1", "example.org")
	unwired.Flush(context.Background())
	if unwired.Pending() != 0 {
		t.Error("a recorder without a store kept a sighting")
	}

	notKept := testutil.ToFloat64(metrics.IngestScriptSightings.WithLabelValues(outcomeNotKept))
	r := New(&fakeStore{}, time.Hour)
	r.Note("site-1", "203.0.113.7")
	r.Note("site-1", "")
	r.Note("", "example.org")
	if r.Pending() != 0 {
		t.Errorf("%d host(s) pending, want none: a numbered public address, an empty host and an empty site", r.Pending())
	}
	if got := testutil.ToFloat64(metrics.IngestScriptSightings.WithLabelValues(outcomeNotKept)) - notKept; got != 2 {
		t.Errorf("not_kept rose by %v, want 2 (the address and the empty host; an empty site is not a sighting at all)", got)
	}
}
