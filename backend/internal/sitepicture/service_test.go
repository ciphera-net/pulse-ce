package sitepicture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/redis/go-redis/v9"
)

// fakeDrawer stands in for the picture runner: it records what it was asked, answers each target from pics (or
// err), and, when hold is set, waits on it first.
type fakeDrawer struct {
	mu    sync.Mutex
	asked []string
	pics  map[string][]byte
	err   error
	hold  chan struct{}
}

func (d *fakeDrawer) Draw(ctx context.Context, target string) ([]byte, error) {
	d.mu.Lock()
	d.asked = append(d.asked, target)
	hold, err := d.hold, d.err
	pic := d.pics[target]
	d.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	if pic == nil {
		return nil, errors.New("no such page")
	}
	return pic, nil
}

func (d *fakeDrawer) calls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.asked...)
}

type spEnv struct {
	s      *Service
	mr     *miniredis.Miniredis
	flags  *featurestest.Fake
	drawer *fakeDrawer
	ctx    context.Context
}

// The drawer answers pictures as Runner does: in WebP's simple form (webp_test.go). Each site its own picture.
var homePic = simplePic

// newSP makes a service whose worker is NOT started: a test runs the queue with drain, so every step is in order.
func newSP(t *testing.T) *spEnv {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	flags := featurestest.New()
	drawer := &fakeDrawer{pics: map[string][]byte{
		"https://example.com/":     homePic,
		"https://www.onlywww.org/": simplePicture(300, 1),
		"https://other.org/":       simplePicture(200, 2),
	}}
	s := New(rdb, flags, drawer)
	if s == nil {
		t.Fatal("New returned nil with Redis, flags and a drawer")
	}
	return &spEnv{s: s, mr: mr, flags: flags, drawer: drawer, ctx: context.Background()}
}

// drain runs every queued job, in order, as the worker would.
func (e *spEnv) drain() {
	for {
		select {
		case j := <-e.s.jobs:
			e.s.draw(e.ctx, j)
		default:
			return
		}
	}
}

func (e *spEnv) fetch(door Door, who, ticket string) (State, []byte) {
	return e.s.Fetch(e.ctx, door, who, ticket)
}

func TestAPictureIsDrawnOnceAndShownToItsAsker(t *testing.T) {
	e := newSP(t)
	ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	if !validTicket(ticket) {
		t.Fatalf("Ask = %q, want a ticket", ticket)
	}
	// * Asked, not drawn yet: the page is told to ask again.
	if state, _ := e.fetch(DoorApp, "user-1", ticket); state != Drawing {
		t.Fatalf("before the draw: %v, want Drawing", state)
	}
	e.drain()
	state, pic := e.fetch(DoorApp, "user-1", ticket)
	if state != Ready || !bytes.Equal(pic, homePic) {
		t.Fatalf("after the draw: %v with %d bytes, want Ready with the picture", state, len(pic))
	}
	if got := e.drawer.calls(); len(got) != 1 || got[0] != "https://example.com/" {
		t.Errorf("drawn %v, want [https://example.com/]", got)
	}
}

// One render for everybody who looks at the same address within the half hour, being drawn or drawn.
func TestAPictureBeingDrawnOrDrawnIsSharedNotDrawnAgain(t *testing.T) {
	e := newSP(t)
	first := e.s.Ask(e.ctx, DoorPublic, "visitor-a", "example.com", "https://example.com/")
	second := e.s.Ask(e.ctx, DoorApp, "user-2", "example.com", "https://example.com/")
	if first == "" || second == "" || first == second {
		t.Fatalf("tickets %q and %q, want two different tickets", first, second)
	}
	e.drain()
	third := e.s.Ask(e.ctx, DoorApp, "user-3", "example.com", "https://example.com/")
	e.drain()
	for who, tk := range map[string]string{"": first, "user-2": second, "user-3": third} {
		door := DoorApp
		if who == "" {
			door = DoorPublic
		}
		if state, _ := e.fetch(door, who, tk); state != Ready {
			t.Errorf("ticket of %q: %v, want Ready", who, state)
		}
	}
	if got := e.drawer.calls(); len(got) != 1 {
		t.Errorf("drawn %d times, want once", len(got))
	}
}

// R82: 20 an hour per person, 10 an hour per visitor, 500 a day; only pictures drawn because of the asker count.
func TestTheLimitsCountPicturesDrawnBecauseOfTheAsker(t *testing.T) {
	e := newSP(t)
	// * Different on each door, so the two cannot be swapped unseen.
	e.s.perPersonHour, e.s.perVisitorHour = 2, 1
	for _, host := range []string{"example.com", "other.org"} {
		if e.s.Ask(e.ctx, DoorApp, "user-1", host, "https://"+host+"/") == "" {
			t.Fatalf("a person's picture of %s, within their hour of two, was refused", host)
		}
	}
	if tk := e.s.Ask(e.ctx, DoorApp, "user-1", "third.net", "https://third.net/"); tk != "" {
		t.Error("a person past their hour got a new picture")
	}
	// * A picture that is being drawn costs nothing: another person shares both, and still has their whole hour.
	for _, host := range []string{"example.com", "other.org", "own-1.net", "own-2.net"} {
		if e.s.Ask(e.ctx, DoorApp, "user-3", host, "https://"+host+"/") == "" {
			t.Errorf("user-3 was refused %s: sharing two pictures used their hour", host)
		}
	}
	if e.s.Ask(e.ctx, DoorApp, "user-3", "own-3.net", "https://own-3.net/") != "" {
		t.Error("user-3 got a third picture of their own in an hour of two")
	}
	// * A visitor's hour is one here, and their own.
	if e.s.Ask(e.ctx, DoorPublic, "visitor-a", "v1.com", "https://v1.com/") == "" {
		t.Error("a visitor was refused because of a person's hour")
	}
	if e.s.Ask(e.ctx, DoorPublic, "visitor-a", "v2.com", "https://v2.com/") != "" {
		t.Error("a visitor past their hour got a new picture")
	}
	if e.s.Ask(e.ctx, DoorApp, "user-2", "onlywww.org", "https://www.onlywww.org/") == "" {
		t.Error("another person was refused because of user-1's hour")
	}
	// * The hour passes.
	e.mr.FastForward(61 * time.Minute)
	if e.s.Ask(e.ctx, DoorApp, "user-1", "fresh.net", "https://fresh.net/") == "" {
		t.Error("a new hour did not give the person a picture again")
	}
}

func TestTheDayHasFiveHundredPicturesForEveryone(t *testing.T) {
	e := newSP(t)
	e.s.perDay = 2
	for i, host := range []string{"a.com", "b.com"} {
		if e.s.Ask(e.ctx, DoorApp, "user-"+host, host, "https://"+host+"/") == "" {
			t.Fatalf("picture %d of the day was refused", i+1)
		}
	}
	if e.s.Ask(e.ctx, DoorPublic, "visitor-z", "c.com", "https://c.com/") != "" {
		t.Error("a third picture was drawn on a day of two")
	}
	if New(redis.NewClient(&redis.Options{Addr: e.mr.Addr()}), e.flags, e.drawer).perDay != 500 {
		t.Error("the day's limit is not 500 (R82)")
	}
	if fresh := New(redis.NewClient(&redis.Options{Addr: e.mr.Addr()}), e.flags, e.drawer); fresh.perPersonHour != 20 || fresh.perVisitorHour != 10 {
		t.Errorf("the hours are %d and %d, want 20 per person and 10 per visitor (R82)", fresh.perPersonHour, fresh.perVisitorHour)
	}
}

// R91: of the day's pictures, a share is kept for signed-in people. The public door draws at most perDayPublic of the
// day, and a signed-in person is held to the whole day alone, so the sign-up page's visitors (whose limit is per
// address, cheap to multiply) can never spend the day. A refusal by the share counts nothing, and a picture that
// exists or is being drawn is still shared past it at no cost. 400 of the 500 are the public door's.
//
// MUTATION CHECK: drop the share's check from askScript and the second visitor's picture is drawn; send every asker
// as "app" and the same; hold the signed-in door to the share and the people are refused; count the share before its
// check passes and the refused visitor is refused again once the share is raised.
func TestPartOfTheDayIsKeptForSignedInPeople(t *testing.T) {
	e := newSP(t)
	e.s.perDay, e.s.perDayPublic, e.s.perVisitorHour = 3, 1, 1
	// A fixed instant, so the day's keys cannot change between two asks at midnight.
	noon := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return noon }
	day, share := keyLimit+"day:2026-12-10", keyLimit+"day-public:2026-12-10"

	if e.s.Ask(e.ctx, DoorPublic, "visitor-a", "a.com", "https://a.com/") == "" {
		t.Fatal("the public door's one picture of the day was refused")
	}
	if e.s.Ask(e.ctx, DoorPublic, "visitor-b", "b.com", "https://b.com/") != "" {
		t.Error("a second visitor's picture was drawn past the public door's share of one")
	}
	if e.s.Ask(e.ctx, DoorPublic, "visitor-c", "a.com", "https://a.com/") == "" {
		t.Error("a picture being drawn was not shared with a visitor past the share")
	}
	for _, host := range []string{"c.com", "d.com"} {
		if e.s.Ask(e.ctx, DoorApp, "user-"+host, host, "https://"+host+"/") == "" {
			t.Errorf("a signed-in person was refused %s: the rest of the day is theirs", host)
		}
	}
	if e.s.Ask(e.ctx, DoorApp, "user-e", "e.com", "https://e.com/") != "" {
		t.Error("a signed-in person got a picture past the day of three")
	}
	if got, _ := e.mr.Get(day); got != "3" {
		t.Errorf("the day counted %q, want 3", got)
	}
	if got, _ := e.mr.Get(share); got != "1" {
		t.Errorf("the public door's share counted %q, want 1: only the visitor's picture", got)
	}
	if ttl := e.mr.TTL(share); ttl <= 0 || ttl > 25*time.Hour {
		t.Errorf("the share's count lives %s, want about a day", ttl)
	}

	// * The refusal counted nothing: with room in the day and the share, the same visitor (an hour of one) draws.
	e.s.perDay, e.s.perDayPublic = 10, 2
	if e.s.Ask(e.ctx, DoorPublic, "visitor-b", "b.com", "https://b.com/") == "" {
		t.Error("the ask the share refused used the visitor's hour or the share")
	}
	if got, _ := e.mr.Get(share); got != "2" {
		t.Errorf("the public door's share counted %q, want 2", got)
	}

	fresh := New(redis.NewClient(&redis.Options{Addr: e.mr.Addr()}), e.flags, e.drawer)
	if fresh.perDay != 500 || fresh.perDayPublic != 400 {
		t.Errorf("the day is %d and the public door's share %d, want 500 and 400 (100 kept for signed-in people)", fresh.perDay, fresh.perDayPublic)
	}
}

// A replica's queue holds 10; past it no picture is made, and nobody is left waiting for one.
func TestAFullQueueMakesNoPictureAndLeavesNoMark(t *testing.T) {
	e := newSP(t)
	for i := 0; i < queueSize; i++ {
		host := string(rune('a'+i)) + ".com"
		if e.s.Ask(e.ctx, DoorApp, "user-1", host, "https://"+host+"/") == "" {
			t.Fatalf("job %d of %d was refused", i+1, queueSize)
		}
	}
	if tk := e.s.Ask(e.ctx, DoorApp, "user-2", "late.com", "https://late.com/"); tk != "" {
		t.Error("an eleventh job got a ticket")
	}
	if e.mr.Exists(keyDrawing + hostKey("late.com")) {
		t.Error("the refused job left its drawing mark: a later asker would wait for a picture that never comes")
	}
}

// A full queue refuses only a picture that would have to be drawn: one that is kept, or being drawn, needs no place in
// it and is still shared.
func TestAFullQueueStillSharesAPicture(t *testing.T) {
	e := newSP(t)
	kept := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	e.drain()
	for i := 0; i < queueSize; i++ {
		host := string(rune('a'+i)) + ".com"
		if e.s.Ask(e.ctx, DoorApp, "user-q"+host, host, "https://"+host+"/") == "" {
			t.Fatalf("job %d of %d was refused", i+1, queueSize)
		}
	}
	if e.s.Ask(e.ctx, DoorApp, "user-2", "late.com", "https://late.com/") != "" {
		t.Fatal("a new picture was queued past a full queue")
	}
	for name, host := range map[string]string{"kept": "example.com", "being drawn": "a.com"} {
		tk := e.s.Ask(e.ctx, DoorApp, "user-2", host, "https://"+host+"/")
		if tk == "" {
			t.Errorf("a picture %s was refused because the queue is full", name)
		}
	}
	if state, _ := e.fetch(DoorApp, "user-1", kept); state != Ready {
		t.Errorf("the kept picture: %v, want Ready", state)
	}
}

// When another ask took the queue's last place between an ask's check and its hand-off, the job's mark goes at once:
// nobody waits for a picture that will not come.
func TestAJobThatFindsTheQueueFullLeavesNoMark(t *testing.T) {
	e := newSP(t)
	for i := 0; i < queueSize; i++ {
		e.s.jobs <- job{hostKey: hostKey(string(rune('a'+i)) + ".com")}
	}
	hk := hostKey("late.com")
	e.mr.Set(keyDrawing+hk, "1")
	if e.s.enqueue(e.ctx, job{hostKey: hk, target: "https://late.com/", door: DoorApp, at: time.Now()}) {
		t.Fatal("a job was handed to a full queue")
	}
	if e.mr.Exists(keyDrawing + hk) {
		t.Error("the job that found the queue full left its drawing mark")
	}
	// * With room, the job is queued and its mark stays.
	<-e.s.jobs
	e.mr.Set(keyDrawing+hk, "1")
	if !e.s.enqueue(e.ctx, job{hostKey: hk, target: "https://late.com/", door: DoorApp, at: time.Now()}) || !e.mr.Exists(keyDrawing+hk) {
		t.Error("a job with room was not queued, or lost its mark")
	}
}

func TestAJobThatWaitedTooLongIsDropped(t *testing.T) {
	e := newSP(t)
	ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	start := time.Now()
	e.s.now = func() time.Time { return start.Add(queueWait + time.Second) }
	e.drain()
	if len(e.drawer.calls()) != 0 {
		t.Error("a job that waited past its minute was drawn")
	}
	if state, _ := e.fetch(DoorApp, "user-1", ticket); state != None {
		t.Errorf("its ticket answers %v, want None", state)
	}
}

func TestTheSwitchesStopEveryPicture(t *testing.T) {
	for _, flag := range []string{features.SitePictureDisabled, features.SiteLookupDisabled} {
		e := newSP(t)
		ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
		e.drain()
		e.flags.Set(flag, true)
		if tk := e.s.Ask(e.ctx, DoorApp, "user-1", "other.org", "https://other.org/"); tk != "" {
			t.Errorf("%s engaged: Ask gave a ticket", flag)
		}
		if state, _ := e.fetch(DoorApp, "user-1", ticket); state != None {
			t.Errorf("%s engaged: a kept picture answers %v, want None", flag, state)
		}
		e.flags.Set(flag, false)
		// * Engaged while a job waits: nothing is loaded.
		queued := e.s.Ask(e.ctx, DoorApp, "user-1", "other.org", "https://other.org/")
		e.flags.Set(flag, true)
		e.drain()
		if got := e.drawer.calls(); len(got) != 1 {
			t.Errorf("%s engaged while a job waited: drawn %v, want only the first picture", flag, got)
		}
		e.flags.Set(flag, false)
		if state, _ := e.fetch(DoorApp, "user-1", queued); state != None {
			t.Errorf("%s: the dropped job's ticket answers %v, want None", flag, state)
		}
	}
	// * Fail closed: until the rules load, no picture.
	e := newSP(t)
	e.flags.SetReady(false)
	if e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/") != "" {
		t.Error("a picture was asked before the rules loaded")
	}
}

// The signed-in door's ticket is the person's alone; the public door's is its holder's (the design, 3.1).
func TestATicketOpensOnlyItsOwnPicture(t *testing.T) {
	e := newSP(t)
	app := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	pub := e.s.Ask(e.ctx, DoorPublic, "visitor-a", "example.com", "https://example.com/")
	e.drain()
	for _, c := range []struct {
		name        string
		door        Door
		who, ticket string
		want        State
	}{
		{"the person", DoorApp, "user-1", app, Ready},
		{"another person", DoorApp, "user-2", app, None},
		{"nobody", DoorApp, "", app, None},
		{"the app ticket at the public door", DoorPublic, "", app, None},
		{"the public ticket at the app door", DoorApp, "user-1", pub, None},
		{"the public ticket from anywhere", DoorPublic, "", pub, Ready},
		{"a made-up ticket", DoorApp, "user-1", "AAAAAAAAAAAAAAAAAAAAAA", None},
		{"a ticket too short", DoorApp, "user-1", app[:21], None},
		{"a ticket too long", DoorApp, "user-1", app + "A", None},
		{"a ticket of other characters", DoorApp, "user-1", strings.Repeat("%", 22), None},
		{"no ticket", DoorApp, "user-1", "", None},
	} {
		if state, _ := e.fetch(c.door, c.who, c.ticket); state != c.want {
			t.Errorf("%s: %v, want %v", c.name, state, c.want)
		}
	}
}

func TestAPictureAndItsTicketLiveHalfAnHour(t *testing.T) {
	e := newSP(t)
	ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	e.drain()
	e.mr.FastForward(29 * time.Minute)
	if state, _ := e.fetch(DoorApp, "user-1", ticket); state != Ready {
		t.Fatalf("after 29 minutes: %v, want Ready", state)
	}
	e.mr.FastForward(2 * time.Minute)
	if state, _ := e.fetch(DoorApp, "user-1", ticket); state != None {
		t.Errorf("after 31 minutes: %v, want None", state)
	}
	if e.mr.Exists(keyPicture + hostKey("example.com")) {
		t.Error("the picture outlived its 30 minutes")
	}
}

// A draw that fails leaves no picture and no mark, so every ticket to it answers None at once.
func TestAFailedDrawLeavesNothing(t *testing.T) {
	for name, err := range map[string]error{"not a page": ErrNotAPage, "refused": ErrRefused, "busy": ErrBusy, "failed": errors.New("boom")} {
		e := newSP(t)
		e.drawer.err = err
		ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
		e.drain()
		if state, _ := e.fetch(DoorApp, "user-1", ticket); state != None {
			t.Errorf("%s: %v, want None", name, state)
		}
		if e.mr.Exists(keyDrawing+hostKey("example.com")) || e.mr.Exists(keyPicture+hostKey("example.com")) {
			t.Errorf("%s: the failed draw left a mark or a picture", name)
		}
	}
	// * A drawer that answers anything but the simple form within the limit (a bug, or a forgery past the client) is
	// not kept either: the worker checks again what it keeps.
	for name, pic := range map[string][]byte{
		"not a WebP":      []byte("<html>not a picture</html>"),
		"Chrome's form":   chromePic,
		"a lossless WebP": riff(webpChunk{"VP8L", bytes.Repeat([]byte{0x2f}, 64)}),
		"past the limit":  simplePicture(MaxPictureBytes, 3),
		"a byte too many": append(append([]byte(nil), simplePic...), 0),
	} {
		e := newSP(t)
		e.drawer.pics["https://example.com/"] = pic
		ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
		e.drain()
		if state, _ := e.fetch(DoorApp, "user-1", ticket); state != None {
			t.Errorf("a draw that is %s: %v, want None", name, state)
		}
		if e.mr.Exists(keyPicture + hostKey("example.com")) {
			t.Errorf("a draw that is %s was kept", name)
		}
	}
}

// A picture in the store that is not the simple form (written by an older build, or by hand) is never served.
func TestOnlyTheSimpleFormIsServed(t *testing.T) {
	e := newSP(t)
	ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	e.drain()
	e.mr.Set(keyPicture+hostKey("example.com"), string(chromePic))
	if state, pic := e.fetch(DoorApp, "user-1", ticket); state == Ready || pic != nil {
		t.Errorf("Chrome's form in the store: %v with %d bytes, want nothing served", state, len(pic))
	}
}

// An asker past their hour gets nothing, not even a picture that is being drawn or kept: so the answer never tells
// them whether somebody looked at an address lately (the review's L1).
func TestAnAskerPastTheirHourLearnsNothing(t *testing.T) {
	e := newSP(t)
	e.s.perPersonHour, e.s.perVisitorHour = 1, 1
	if e.s.Ask(e.ctx, DoorApp, "user-2", "example.com", "https://example.com/") == "" {
		t.Fatal("the first picture was refused")
	}
	if e.s.Ask(e.ctx, DoorApp, "user-1", "other.org", "https://other.org/") == "" ||
		e.s.Ask(e.ctx, DoorPublic, "visitor-a", "own.net", "https://own.net/") == "" {
		t.Fatal("a person's or a visitor's one picture of the hour was refused")
	}
	// * Being drawn, then kept: both askers past their hour get nothing on either door.
	for _, when := range []string{"being drawn", "kept"} {
		if when == "kept" {
			e.drain()
		}
		if tk := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/"); tk != "" {
			t.Errorf("a person past their hour got a ticket to a picture %s", when)
		}
		if tk := e.s.Ask(e.ctx, DoorPublic, "visitor-a", "example.com", "https://example.com/"); tk != "" {
			t.Errorf("a visitor past their hour got a ticket to a picture %s", when)
		}
	}
	// * Within their hour, the same ask is answered with the picture.
	tk := e.s.Ask(e.ctx, DoorPublic, "visitor-b", "example.com", "https://example.com/")
	if state, _ := e.fetch(DoorPublic, "", tk); state != Ready {
		t.Errorf("a visitor within their hour: %v, want Ready", state)
	}
}

// Only a picture that will be drawn is counted (the review's L2): an ask refused by the day, the byte budget or a full
// queue costs neither the asker's hour nor the day.
func TestARefusedAskCountsNothing(t *testing.T) {
	// * Refused by the day.
	e := newSP(t)
	e.s.perPersonHour, e.s.perDay = 2, 1
	if e.s.Ask(e.ctx, DoorApp, "user-1", "a.com", "https://a.com/") == "" {
		t.Fatal("the day's one picture was refused")
	}
	if e.s.Ask(e.ctx, DoorApp, "user-1", "b.com", "https://b.com/") != "" {
		t.Fatal("a second picture was drawn on a day of one")
	}
	e.s.perDay = 10
	if e.s.Ask(e.ctx, DoorApp, "user-1", "c.com", "https://c.com/") == "" {
		t.Error("the ask the day refused used the person's hour")
	}
	if e.s.Ask(e.ctx, DoorApp, "user-1", "d.com", "https://d.com/") != "" {
		t.Error("the person's hour of two no longer counts")
	}

	// * Refused by the byte budget: one kept picture fills a budget of one byte.
	e = newSP(t)
	e.s.perPersonHour, e.s.perDay, e.s.bytes = 1, 2, 1
	if e.s.Ask(e.ctx, DoorApp, "user-0", "example.com", "https://example.com/") == "" {
		t.Fatal("the first picture was refused")
	}
	e.drain()
	if e.s.Ask(e.ctx, DoorApp, "user-1", "other.org", "https://other.org/") != "" {
		t.Fatal("a new picture was drawn past the byte budget")
	}
	e.s.bytes = byteBudget
	if e.s.Ask(e.ctx, DoorApp, "user-1", "other.org", "https://other.org/") == "" {
		t.Error("the ask the byte budget refused used the person's hour or the day")
	}

	// * Refused by a full queue: nothing is counted before the queue is seen to have room.
	e = newSP(t)
	e.s.perPersonHour, e.s.perDay = 1, queueSize+1
	for i := 0; i < queueSize; i++ {
		host := string(rune('a'+i)) + ".com"
		if e.s.Ask(e.ctx, DoorApp, "user-q"+host, host, "https://"+host+"/") == "" {
			t.Fatalf("job %d of %d was refused", i+1, queueSize)
		}
	}
	if e.s.Ask(e.ctx, DoorApp, "user-x", "late.com", "https://late.com/") != "" {
		t.Fatal("an eleventh job got a ticket")
	}
	e.drain()
	if e.s.Ask(e.ctx, DoorApp, "user-x", "late.com", "https://late.com/") == "" {
		t.Error("the ask the full queue refused used the person's hour or the day")
	}
}

// A ticket answers with its picture three times at most (the review's L3). Each ticket has its own three, and the
// answers while the picture is drawn do not count.
func TestATicketShowsItsPictureThreeTimes(t *testing.T) {
	if servesPerTicket != 3 {
		t.Fatalf("a ticket serves %d times, want 3", servesPerTicket)
	}
	e := newSP(t)
	ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	for i := 0; i < 5; i++ {
		if state, _ := e.fetch(DoorApp, "user-1", ticket); state != Drawing {
			t.Fatalf("ask %d before the draw: %v, want Drawing", i+1, state)
		}
	}
	e.drain()
	for i := 0; i < servesPerTicket; i++ {
		if state, pic := e.fetch(DoorApp, "user-1", ticket); state != Ready || !bytes.Equal(pic, homePic) {
			t.Fatalf("serve %d: %v, want Ready with the picture", i+1, state)
		}
	}
	if state, pic := e.fetch(DoorApp, "user-1", ticket); state != None || pic != nil {
		t.Errorf("a fourth serve: %v with %d bytes, want None", state, len(pic))
	}
	// * Another ticket to the same picture has its own three.
	other := e.s.Ask(e.ctx, DoorApp, "user-2", "example.com", "https://example.com/")
	if state, _ := e.fetch(DoorApp, "user-2", other); state != Ready {
		t.Errorf("another ticket to the picture: %v, want Ready", state)
	}
	// * The count goes with the ticket.
	if ttl := e.mr.TTL(keyServed + ticketKey(ticket)); ttl <= 0 || ttl > ticketTTL {
		t.Errorf("the serve count lives %v, want at most the ticket's %v", ttl, ticketTTL)
	}
}

// Pictures can never crowd the shared Redis: past the byte budget in the current and the last half hour, no new
// picture is drawn until the older half hour is out of the count. A picture that exists is still shared (the review's
// M2).
func TestTheByteBudgetHoldsTheLiveHalfHours(t *testing.T) {
	e := newSP(t)
	if e.s.bytes != 16<<20 || MaxPictureBytes != 128<<10 {
		t.Fatalf("a budget of %d and a cap of %d, want 16 MiB and 128 KiB", e.s.bytes, MaxPictureBytes)
	}
	// * The last minute of a half hour, so the next ask falls in the next.
	start := time.Date(2026, 12, 5, 10, 29, 0, 0, time.UTC)
	now := start
	e.s.now = func() time.Time { return now }
	e.s.bytes = int64(len(homePic))
	ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	e.drain()
	bucket := keyBytes + strconv.FormatInt(start.Unix()/int64(byteBucket/time.Second), 10)
	if got, _ := e.mr.Get(bucket); got != strconv.Itoa(len(homePic)) {
		t.Fatalf("the half hour counts %q bytes, want the picture's %d", got, len(homePic))
	}
	if ttl := e.mr.TTL(bucket); ttl <= 0 || ttl > 2*byteBucket {
		t.Errorf("the half hour's counter lives %v, want at most the hour its pictures can live", ttl)
	}
	if e.s.Ask(e.ctx, DoorApp, "user-2", "other.org", "https://other.org/") != "" {
		t.Error("a new picture was drawn with the budget spent")
	}
	if tk := e.s.Ask(e.ctx, DoorApp, "user-3", "example.com", "https://example.com/"); tk == "" {
		t.Error("a picture that exists was not shared with the budget spent")
	}
	if state, _ := e.fetch(DoorApp, "user-1", ticket); state != Ready {
		t.Errorf("the kept picture: %v, want Ready", state)
	}
	// * The next half hour: the last one still counts, its pictures are alive.
	now = start.Add(time.Minute)
	e.mr.FastForward(time.Minute)
	if e.s.Ask(e.ctx, DoorApp, "user-2", "other.org", "https://other.org/") != "" {
		t.Error("the last half hour's bytes were not counted")
	}
	// * The half hour after: the first is out of the count, though its counter is still in the store.
	now = start.Add(31 * time.Minute)
	e.mr.FastForward(30 * time.Minute)
	if !e.mr.Exists(bucket) {
		t.Fatal("the counter lapsed: this step would not show that only two half hours are read")
	}
	if e.s.Ask(e.ctx, DoorApp, "user-2", "other.org", "https://other.org/") == "" {
		t.Error("an older half hour still counted against the budget")
	}
}

// Neither an address nor a person sits in the store in a form a guess can find, and the two are never linked in clear
// (the review's L4). The host's key is keyed, so it is not the plain SHA-256 that names the look-up's cache entry; a
// ticket names the person only by a keyed hash.
func TestTheStoreLinksNoPersonToAnAddress(t *testing.T) {
	privacy.SetHMACKey([]byte("a test key"))
	t.Cleanup(func() { privacy.SetHMACKey(nil) })
	e := newSP(t)
	e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	e.s.Ask(e.ctx, DoorPublic, "visitor-a", "example.com", "https://example.com/")
	e.drain()
	plain := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	guesses := []string{"example.com", "user-1", "visitor-a", plain("example.com"), plain("site-picture-host:example.com"),
		plain("user-1"), plain("site-picture:user-1"), plain("app:user-1"), plain("visitor-a"), plain("public:visitor-a")}
	for _, k := range e.mr.Keys() {
		v, _ := e.mr.Get(k)
		for _, g := range guesses {
			if strings.Contains(k, g) || strings.Contains(v, g) {
				t.Errorf("key %q or its value holds %q", k, g)
			}
		}
	}
}

// No address and no usable ticket sit in the store in clear: hosts and tickets are kept as their hashes.
func TestTheStoreHoldsNoAddressAndNoTicket(t *testing.T) {
	e := newSP(t)
	tickets := []string{
		e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/"),
		e.s.Ask(e.ctx, DoorPublic, "visitor-a", "example.com", "https://example.com/"),
	}
	e.drain()
	for _, k := range e.mr.Keys() {
		if strings.Contains(k, "example") {
			t.Errorf("key %q names the address", k)
		}
		for _, tk := range tickets {
			if strings.Contains(k, tk) {
				t.Errorf("key %q holds a ticket in clear", k)
			}
		}
		if strings.HasPrefix(k, keyTicket) {
			v, _ := e.mr.Get(k)
			if strings.Contains(v, "example") || strings.Contains(v, "visitor-a") {
				t.Errorf("ticket record %q names the address or a visitor", v)
			}
		}
	}
}

// A store that does not answer makes no picture and opens none, and is never a way past the limits.
func TestAStoreThatDoesNotAnswerMakesNoPicture(t *testing.T) {
	e := newSP(t)
	ticket := e.s.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	e.drain()
	e.mr.Close()
	if tk := e.s.Ask(e.ctx, DoorApp, "user-1", "other.org", "https://other.org/"); tk != "" {
		t.Error("a ticket was given with the store down")
	}
	if state, _ := e.fetch(DoorApp, "user-1", ticket); state != None {
		t.Errorf("with the store down: %v, want None", state)
	}
}

func TestNothingIsAskedWithoutAnAddressOrAnAsker(t *testing.T) {
	e := newSP(t)
	for _, c := range [][3]string{{"", "example.com", "https://example.com/"}, {"user-1", "", "https://example.com/"}, {"user-1", "example.com", ""}} {
		if tk := e.s.Ask(e.ctx, DoorApp, c[0], c[1], c[2]); tk != "" {
			t.Errorf("Ask(%q, %q, %q) gave a ticket", c[0], c[1], c[2])
		}
	}
	var none *Service
	if none.Ask(e.ctx, DoorApp, "user-1", "example.com", "https://example.com/") != "" {
		t.Error("a nil service gave a ticket")
	}
	if state, _ := none.Fetch(e.ctx, DoorApp, "user-1", "AAAAAAAAAAAAAAAAAAAAAA"); state != None {
		t.Error("a nil service answered a ticket")
	}
	if New(nil, e.flags, e.drawer) != nil || New(redis.NewClient(&redis.Options{Addr: e.mr.Addr()}), nil, e.drawer) != nil ||
		New(redis.NewClient(&redis.Options{Addr: e.mr.Addr()}), e.flags, nil) != nil {
		t.Error("New made a service without Redis, flags or a drawer")
	}
}

// The worker started by Start draws on its own, one at a time.
func TestTheWorkerDrawsQueuedPictures(t *testing.T) {
	e := newSP(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.drawer.hold = make(chan struct{})
	go e.s.Run(ctx)
	a := e.s.Ask(ctx, DoorApp, "user-1", "example.com", "https://example.com/")
	b := e.s.Ask(ctx, DoorApp, "user-1", "other.org", "https://other.org/")
	close(e.drawer.hold)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sa, _ := e.fetch(DoorApp, "user-1", a)
		sb, _ := e.fetch(DoorApp, "user-1", b)
		if sa == Ready && sb == Ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the worker did not draw both pictures within 5 s")
}

// finishBetweenReads finishes a draw exactly between fetch's two reads: once armed with a host's key, right after the
// first command that reads that host's picture or drawing mark, it does what draw does when a picture is made (the
// picture kept, then the mark lifted), through a client of its own.
type finishBetweenReads struct {
	raw  *redis.Client
	mu   sync.Mutex
	hk   string
	pic  []byte
	done bool
}

func (h *finishBetweenReads) arm(hk string, pic []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hk, h.pic = hk, pic
}

func (h *finishBetweenReads) fired() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.done
}

func (h *finishBetweenReads) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *finishBetweenReads) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *finishBetweenReads) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		h.mu.Lock()
		hk, pic, armed := h.hk, h.pic, h.hk != "" && !h.done
		if armed && len(cmd.Args()) > 1 {
			if key, _ := cmd.Args()[1].(string); key == keyPicture+hk || key == keyDrawing+hk {
				h.done = true
			} else {
				armed = false
			}
		} else {
			armed = false
		}
		h.mu.Unlock()
		if armed {
			h.raw.Set(ctx, keyPicture+hk, pic, pictureTTL)
			h.raw.Del(ctx, keyDrawing+hk)
		}
		return err
	}
}

// draw keeps the picture and only then lifts the drawing mark, so a ticket never reads "no picture and none coming"
// while its picture exists, provided fetch reads the mark first. Read the other way round, a draw that ends between
// the two reads answered None for a picture that existed, and the page dropped it (seen in CI, 05-12-2026: one run
// in about six of the API's picture test).
func TestADrawThatEndsBetweenTheTwoReadsAnswersItsPicture(t *testing.T) {
	mr := miniredis.RunT(t)
	hook := &finishBetweenReads{raw: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	rdb.AddHook(hook)
	s := New(rdb, featurestest.New(), &fakeDrawer{pics: map[string][]byte{"https://example.com/": homePic}})
	ctx := context.Background()
	ticket := s.Ask(ctx, DoorPublic, "visitor-a", "example.com", "https://example.com/")
	if !validTicket(ticket) {
		t.Fatalf("Ask = %q, want a ticket", ticket)
	}
	if !mr.Exists(keyDrawing + hostKey("example.com")) {
		t.Fatal("no drawing mark after the ask: the test would prove nothing")
	}
	hook.arm(hostKey("example.com"), homePic)
	state, pic := s.Fetch(ctx, DoorPublic, "visitor-a", ticket)
	if !hook.fired() {
		t.Fatal("the draw did not end between the reads: the test proves nothing")
	}
	if state != Ready || !bytes.Equal(pic, homePic) {
		t.Fatalf("a draw that ended between the reads: %v with %d bytes, want Ready with the picture", state, len(pic))
	}
}
