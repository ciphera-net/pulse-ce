package performance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The pictures asked for at once, right after a site is added or its address changes (CaptureNow and runNow;
// an internal note, 3.1 and 6). The deliberate faults these tests are
// written against: an internal note

// nowStore is the sweep's store for these tests, safe for the drawing goroutine: every write is recorded as
// "ok <site>@<address>/<source>" or "failed <site>@<address>/<source>: <error>", and sent on wrote.
type nowStore struct {
	mu     sync.Mutex
	writes []string
	wrote  chan string
}

func newNowStore() *nowStore { return &nowStore{wrote: make(chan string, 64)} }

func (s *nowStore) record(line string) {
	s.mu.Lock()
	s.writes = append(s.writes, line)
	s.mu.Unlock()
	s.wrote <- line
}

func (s *nowStore) GetDueCaptureSites(context.Context, time.Time, time.Time, int) ([]database.DueCaptureSite, error) {
	return nil, nil
}

func (s *nowStore) StoreSiteCaptureOf(_ context.Context, siteID, host, _, _ string, _, _ int, source string) error {
	s.record("ok " + siteID + "@" + host + "/" + source)
	return nil
}

func (s *nowStore) RecordSiteCaptureFailureOf(_ context.Context, siteID, host, _, errText, source string) error {
	s.record("failed " + siteID + "@" + host + "/" + source + ": " + errText)
	return nil
}

func (s *nowStore) CountStaleActiveCaptures(context.Context, time.Time) (database.StaleCaptureCounts, error) {
	return database.StaleCaptureCounts{}, nil
}

// next waits for the store's next write.
func (s *nowStore) next(t *testing.T) string {
	t.Helper()
	select {
	case line := <-s.wrote:
		return line
	case <-time.After(10 * time.Second):
		t.Fatal("no write in 10 s")
		return ""
	}
}

// nowRunner is a runner whose renders each wait for the test's word: it records the address each render was asked
// for, and the most renders it ever had in flight at once.
type nowRunner struct {
	mu       sync.Mutex
	urls     []string
	inFlight int
	most     int
	started  chan string
	answer   chan int // one HTTP status per render
}

func newNowRunner(t *testing.T) (*nowRunner, *Runner) {
	t.Helper()
	nr := &nowRunner{started: make(chan string, 64), answer: make(chan int, 64)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ URL string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		nr.mu.Lock()
		nr.urls = append(nr.urls, body.URL)
		nr.inFlight++
		if nr.inFlight > nr.most {
			nr.most = nr.inFlight
		}
		nr.mu.Unlock()
		nr.started <- body.URL
		status, open := <-nr.answer
		if !open {
			status = http.StatusServiceUnavailable // the test has ended
		}
		nr.mu.Lock()
		nr.inFlight--
		nr.mu.Unlock()
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"lighthouseVersion":"13.6.0","screenshot":{"data":"data:image/webp;base64,SHOT","width":1350,"height":4000}}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":"capture produced no full-page screenshot"}`))
	}))
	t.Cleanup(func() {
		close(nr.answer)
		srv.Close()
	})
	return nr, NewRunner(srv.URL, "test-token")
}

func (nr *nowRunner) waitStarted(t *testing.T) string {
	t.Helper()
	select {
	case u := <-nr.started:
		return u
	case <-time.After(10 * time.Second):
		t.Fatal("no render started in 10 s")
		return ""
	}
}

// A site asked for at once is drawn as the sweep draws a due site: its address over https, stored as the sweep's
// with the address it rendered (so a site whose address changed meanwhile gets nothing written), and a render that
// fails is recorded as the sweep records one.
func TestCaptureNow_DrawsTheSiteItWasGivenAsTheSweepDraws(t *testing.T) {
	store := newNowStore()
	nr, runner := newNowRunner(t)
	cs := NewCaptureSweep(store, time.Hour, runner)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go cs.runNow(ctx)

	if !cs.CaptureNow("site-9", "new.example") {
		t.Fatal("CaptureNow did not take the site")
	}
	if u := nr.waitStarted(t); u != "https://new.example" {
		t.Errorf("the render was asked for %q; want https://new.example", u)
	}
	nr.answer <- http.StatusOK
	if got := store.next(t); got != "ok site-9@new.example/"+database.CaptureSourceSweep {
		t.Errorf("written: %q; want the picture stored as the sweep's, under the address it rendered", got)
	}

	if !cs.CaptureNow("site-8", "dead.example") {
		t.Fatal("CaptureNow did not take the second site")
	}
	nr.waitStarted(t)
	nr.answer <- http.StatusBadGateway
	if got := store.next(t); !strings.HasPrefix(got, "failed site-8@dead.example/"+database.CaptureSourceSweep+": ") ||
		!strings.Contains(got, "capture produced no full-page screenshot") {
		t.Errorf("written: %q; want the failure recorded as the sweep records one, with the runner's cause", got)
	}
}

// CaptureNow never waits, whatever the runner is doing, and the sites asked for at once are drawn ONE AT A TIME, in
// the order they were asked for: the runner serves one render at a time, and renders side by side would wait each
// other out and be recorded as failures of their sites.
func TestCaptureNow_NeverWaitsAndDrawsOneAtATime(t *testing.T) {
	store := newNowStore()
	nr, runner := newNowRunner(t)
	cs := NewCaptureSweep(store, time.Hour, runner)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go cs.runNow(ctx)

	if !cs.CaptureNow("site-1", "one.example") {
		t.Fatal("CaptureNow did not take site-1")
	}
	nr.waitStarted(t)
	// * The runner holds the first render: the next three are taken at once all the same.
	took := make(chan bool)
	go func() {
		ok := true
		for i := 2; i <= 4; i++ {
			ok = cs.CaptureNow(fmt.Sprintf("site-%d", i), fmt.Sprintf("n%d.example", i)) && ok
		}
		took <- ok
	}()
	select {
	case ok := <-took:
		if !ok {
			t.Fatal("CaptureNow refused a site while the queue had room")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CaptureNow waited for a render in flight")
	}
	for i := 1; i <= 4; i++ {
		if i > 1 {
			nr.waitStarted(t)
		}
		// * While one render is held, no other may start.
		select {
		case u := <-nr.started:
			t.Fatalf("a second render (%s) started while one was in flight", u)
		case <-time.After(150 * time.Millisecond):
		}
		nr.answer <- http.StatusOK
		store.next(t)
	}
	nr.mu.Lock()
	defer nr.mu.Unlock()
	if nr.most != 1 {
		t.Errorf("renders in flight at once: %d; want 1", nr.most)
	}
	if got := strings.Join(nr.urls, ","); got != "https://one.example,https://n2.example,https://n3.example,https://n4.example" {
		t.Errorf("renders in this order: %s; want the order the sites were asked for", got)
	}
}

// A full queue takes no more: the site is left to the sweep's next round, which draws it as any site without a
// picture, so nothing is written for it now (a failure written now would hold its picture back six hours).
func TestCaptureNow_AFullQueueLeavesTheSiteToTheSweep(t *testing.T) {
	store := newNowStore()
	nr, runner := newNowRunner(t)
	cs := NewCaptureSweep(store, time.Hour, runner)
	for i := 0; i < captureNowQueue; i++ {
		if !cs.CaptureNow(fmt.Sprintf("site-%d", i), fmt.Sprintf("n%d.example", i)) {
			t.Fatalf("CaptureNow refused site %d of a queue of %d", i, captureNowQueue)
		}
	}
	// * In a goroutine of its own, so a CaptureNow that waits for room fails here instead of hanging the test.
	extra := make(chan bool, 1)
	go func() { extra <- cs.CaptureNow("site-extra", "extra.example") }()
	select {
	case took := <-extra:
		if took {
			t.Fatalf("CaptureNow took an eleventh site into a queue of %d", captureNowQueue)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CaptureNow waited for room in a full queue; want it to leave the site to the sweep at once")
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go cs.runNow(ctx)
	for i := 0; i < captureNowQueue; i++ {
		nr.waitStarted(t)
		nr.answer <- http.StatusOK
		store.next(t)
	}
	select {
	case u := <-nr.started:
		t.Fatalf("a render (%s) started for the site the full queue left out", u)
	case <-time.After(200 * time.Millisecond):
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, w := range store.writes {
		if strings.Contains(w, "site-extra") {
			t.Errorf("written for the site the full queue left out: %q", w)
		}
	}
	if len(store.writes) != captureNowQueue {
		t.Errorf("%d writes; want one for each of the %d sites in the queue", len(store.writes), captureNowQueue)
	}
}

// When the process stops, the render in flight runs to its end and its picture is stored: a render cut short would
// be recorded as a failure of the site and hold its first picture back six hours. And no new render starts once the
// stop has come.
func TestCaptureNow_AStoppingProcessCostsTheSiteNothing(t *testing.T) {
	for round := 0; round < 20; round++ {
		store := newNowStore()
		nr, runner := newNowRunner(t)
		cs := NewCaptureSweep(store, time.Hour, runner)
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			cs.runNow(ctx)
			close(done)
		}()
		cs.CaptureNow("site-1", "one.example")
		nr.waitStarted(t)
		// * A second site waits in the queue; the process stops while the first is drawn.
		cs.CaptureNow("site-2", "two.example")
		stop()
		time.Sleep(20 * time.Millisecond)
		nr.answer <- http.StatusOK
		if got := store.next(t); got != "ok site-1@one.example/"+database.CaptureSourceSweep {
			t.Fatalf("round %d: written for the render the stop met: %q; want its picture stored", round, got)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the drawing did not end after the stop", round)
		}
		select {
		case u := <-nr.started:
			t.Fatalf("round %d: a render (%s) started after the stop", round, u)
		default:
		}
	}
}

// The sweep's Start draws the queue too: a server starts the sweep and nothing else, so a queue that only runNow
// draws would be drawn by nobody.
func TestCaptureNow_TheSweepsStartDrawsTheQueue(t *testing.T) {
	store := newNowStore()
	nr, runner := newNowRunner(t)
	cs := NewCaptureSweep(store, time.Hour, runner)
	ctx, stop := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		cs.Start(ctx)
		close(started)
	}()
	// * Start's own first round sets the sweep's gauges, which another test of this package reads: it ends here.
	defer func() {
		stop()
		<-started
	}()
	cs.CaptureNow("site-1", "one.example")
	if u := nr.waitStarted(t); u != "https://one.example" {
		t.Errorf("the render was asked for %q; want https://one.example", u)
	}
	nr.answer <- http.StatusOK
	if got := store.next(t); got != "ok site-1@one.example/"+database.CaptureSourceSweep {
		t.Errorf("written: %q; want the picture stored", got)
	}
}

// A sweep that was never made takes nothing, and says so.
func TestCaptureNow_ANilSweepTakesNothing(t *testing.T) {
	var cs *CaptureSweep
	if cs.CaptureNow("site-1", "one.example") {
		t.Error("a nil sweep took a site")
	}
}
