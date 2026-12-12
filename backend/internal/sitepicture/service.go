package sitepicture

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/redis/go-redis/v9"
)

// Door is where a look was asked: the two doors of the site look-up.
type Door string

const (
	// DoorApp is a signed-in person adding a site (POST /api/v1/sites/lookup): a ticket is theirs alone.
	DoorApp Door = "app"
	// DoorPublic is a visitor of the sign-up page (POST /api/tools/site-lookup): a ticket is its holder's. It is not
	// tied to the visitor's address, which a dual-stack browser can change between two requests (the design, 3.1).
	DoorPublic Door = "public"
)

// State is what a ticket answers.
type State int

const (
	// None: there is no picture and none is coming (or the ticket is not the asker's, or it has expired).
	None State = iota
	// Drawing: the picture is being drawn; ask again in a moment.
	Drawing
	// Ready: here is the picture.
	Ready
)

// Drawer draws one picture (Runner in production). It answers the picture in WebP's simple form (webp.go).
type Drawer interface {
	Draw(ctx context.Context, targetURL string) ([]byte, error)
}

const (
	// A picture lives 30 minutes (R82), and so does a ticket to it.
	pictureTTL = 30 * time.Minute
	ticketTTL  = pictureTTL
	// The mark that a picture is being drawn: longer than a job's wait in the queue plus its draw, so a replica that
	// dies mid-draw leaves a mark that lapses by itself and its tickets then answer None.
	drawingTTL = 2 * time.Minute
	// One replica's queue (the design, 3.1). Past it, no picture: the page keeps the site's icon and name.
	queueSize = 10
	// A job that waited longer than this is dropped: its asker has moved on.
	queueWait = 60 * time.Second
	// One draw, the runner's busy retries included.
	drawBudget = 45 * time.Second
	// A ticket answers with its picture this many times at most: a page reads it once, so a ticket handed round
	// cannot be used to pull the same 128 KiB out of the shared Redis again and again (the review's L3).
	servesPerTicket = 3
	// The bytes of every picture kept, counted in half-hour buckets: the current one and the last hold every picture
	// still alive. Past this budget no new picture is drawn, so pictures can never crowd the shared Redis, which
	// drops other services' keys when it fills (the review's M2). Real use is a few dozen pictures of about 40 KB a
	// day; 16 MiB is about 128 pictures at the size limit.
	byteBudget = 16 << 20
	byteBucket = 30 * time.Minute

	// Of the day's pictures, this many are kept for signed-in people (R91): the public door draws at most the rest.
	// Real use is a few dozen pictures a day, so the share only matters on a day somebody empties the public door.
	dayKeptForSignedIn = 100

	keyPicture = "site-picture:host:"
	keyDrawing = "site-picture:drawing:"
	keyTicket  = "site-picture:ticket:"
	keyServed  = "site-picture:served:"
	keyBytes   = "site-picture:bytes:"
	keyLimit   = "site-picture:limit:"
)

// askScript decides an ask in one step, so two replicas and two askers can never both draw or both slip past a limit
// (the review's L1 and L2). In order: an asker past their hour gets nothing, not even a picture that exists, so the
// answer never says whether somebody looked at the address lately; a picture that exists or is being drawn is shared
// at no cost, a full queue or not; then this replica's queue, the day's limit, the public door's share of the day
// (asked of any asker who is not signed in) and the byte budget; and only for a picture that will be drawn are the
// asker's hour and the day counted (and the public door's share, for its askers), and the drawing mark set.
//
//	KEYS: 1 the picture, 2 the drawing mark, 3 the asker's hour, 4 the day, 5 this half hour's bytes, 6 the last's,
//	      7 the public door's day
//	ARGV: 1 the hour's limit, 2 the day's limit, 3 the mark's life in seconds, 4 the byte budget, 5 "1" when this
//	      replica's queue has room, 6 the asker's kind ("app" for a signed-in person), 7 the public door's day limit
var askScript = redis.NewScript(`
if tonumber(redis.call("GET", KEYS[3]) or "0") >= tonumber(ARGV[1]) then return "limited" end
if redis.call("EXISTS", KEYS[1]) == 1 then return "reused" end
if redis.call("EXISTS", KEYS[2]) == 1 then return "shared" end
if ARGV[5] ~= "1" then return "full" end
if tonumber(redis.call("GET", KEYS[4]) or "0") >= tonumber(ARGV[2]) then return "limited" end
local public = ARGV[6] ~= "app"
if public and tonumber(redis.call("GET", KEYS[7]) or "0") >= tonumber(ARGV[7]) then return "limited" end
local bytes = tonumber(redis.call("GET", KEYS[5]) or "0") + tonumber(redis.call("GET", KEYS[6]) or "0")
if bytes >= tonumber(ARGV[4]) then return "full" end
if redis.call("INCR", KEYS[3]) == 1 then redis.call("EXPIRE", KEYS[3], 3600) end
if redis.call("INCR", KEYS[4]) == 1 then redis.call("EXPIRE", KEYS[4], 90000) end
if public then
  if redis.call("INCR", KEYS[7]) == 1 then redis.call("EXPIRE", KEYS[7], 90000) end
end
redis.call("SET", KEYS[2], "1", "EX", tonumber(ARGV[3]))
return "asked"
`)

// keepScript keeps a drawn picture and counts its bytes in the current half hour's bucket, in one step.
//
//	KEYS: 1 the picture, 2 this half hour's bytes
//	ARGV: 1 the picture, 2 its life in seconds, 3 the bucket's life in seconds
var keepScript = redis.NewScript(`
redis.call("SET", KEYS[1], ARGV[1], "EX", tonumber(ARGV[2]))
redis.call("INCRBY", KEYS[2], string.len(ARGV[1]))
redis.call("EXPIRE", KEYS[2], tonumber(ARGV[3]))
return 1
`)

// Service is one replica's half of the pictures (its queue and its worker); Redis holds what every replica shares
// (the pictures, the marks, the tickets, the limits). A nil *Service is valid and makes no picture.
type Service struct {
	rdb    *redis.Client
	flags  features.Flags
	drawer Drawer
	jobs   chan job
	now    func() time.Time

	// The limits (ruling R82, 05-12-2026), on pictures DRAWN because of an asker: a picture that exists or is
	// being drawn is shared at no cost. Fields, so a test can lower them.
	perPersonHour  int64
	perVisitorHour int64
	perDay         int64
	// perDayPublic is the share of perDay the public door may draw (R91, 10-12-2026): the rest of the day is kept for
	// signed-in people, so visitors of the sign-up page, whose limit is per address and so cheap to multiply, can
	// never spend the whole day (the review's L2). A signed-in person is held to perDay alone.
	perDayPublic int64
	bytes        int64
}

type job struct {
	hostKey string
	target  string
	door    Door
	at      time.Time
}

type ticketRecord struct {
	Host string `json:"h"`
	Door Door   `json:"d"`
	// Who is the keyed hash of the person's id on the signed-in door, and empty on the public one.
	Who string `json:"w,omitempty"`
}

// New returns a Service, or nil (no pictures, never an error) when Redis, the flags or the drawer is missing.
// Run is its worker.
func New(rdb *redis.Client, flags features.Flags, drawer Drawer) *Service {
	if rdb == nil || flags == nil || drawer == nil {
		slog.Warn("site pictures are OFF: no Redis, flags or picture runner")
		return nil
	}
	return &Service{
		rdb:            rdb,
		flags:          flags,
		drawer:         drawer,
		jobs:           make(chan job, queueSize),
		now:            time.Now,
		perPersonHour:  20,
		perVisitorHour: 10,
		perDay:         500,
		perDayPublic:   500 - dayKeptForSignedIn,
		bytes:          byteBudget,
	}
}

// Run is the worker: it draws this replica's queued pictures one at a time, the runner's own lane, until ctx ends.
// It blocks; main runs it in a goroutine of its own (`go sitePictures.Run(workerCtx)`).
func (s *Service) Run(ctx context.Context) {
	if s == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-s.jobs:
			s.draw(ctx, j)
		}
	}
}

// paused: the switch of the pictures, or the look-up's own (a picture is part of a look), engaged. Both fail
// closed: a picture loads a stranger's page from our servers, which cannot be undone once it has run.
func (s *Service) paused() bool {
	return s.flags.Disabled(features.SitePictureDisabled, features.FailClosed) ||
		s.flags.Disabled(features.SiteLookupDisabled, features.FailClosed)
}

// Ask is a look's request for a picture of host, made after the look found it and the page asked for one. target
// is the home page the look reached ("https://<host that answered>/"). It answers the ticket the page asks with,
// or "" when no picture will come: a switch is engaged, a limit or the byte budget is reached, this replica's queue
// is full, or the store did not answer. who is the person's id (DoorApp) or the visitor's hashed address
// (DoorPublic), for the limits; neither is stored with a picture.
func (s *Service) Ask(ctx context.Context, door Door, who, host, target string) string {
	if s == nil || host == "" || target == "" || who == "" {
		return ""
	}
	if s.paused() {
		return s.refuse(door, "paused")
	}
	hk := hostKey(host)
	perHour := s.perVisitorHour
	if door == DoorApp {
		perHour = s.perPersonHour
	}
	now := s.now().UTC()
	bucket := now.Unix() / int64(byteBucket/time.Second)
	day := now.Format("2006-01-02")
	keys := []string{
		keyPicture + hk,
		keyDrawing + hk,
		keyLimit + string(door) + "-hour:" + privacy.HashIdentifier(string(door)+":"+who),
		keyLimit + "day:" + day,
		keyBytes + strconv.FormatInt(bucket, 10),
		keyBytes + strconv.FormatInt(bucket-1, 10),
		keyLimit + "day-public:" + day,
	}
	// A full queue is refused before anything is counted (the review's L2): a draw that cannot be queued costs nobody.
	room := "0"
	if len(s.jobs) < cap(s.jobs) {
		room = "1"
	}
	// The asker's kind for the day's share: only the signed-in door is "app"; anything else is held to the public share.
	kind := "public"
	if door == DoorApp {
		kind = "app"
	}
	decision, err := askScript.Run(ctx, s.rdb, keys, perHour, s.perDay, int(drawingTTL/time.Second), s.bytes, room,
		kind, s.perDayPublic).Text()
	if err != nil {
		slog.Error("site picture: the store did not answer", "error", err)
		return s.refuse(door, "busy")
	}
	switch decision {
	case "reused", "shared":
		return s.issue(ctx, door, who, hk, decision)
	case "asked":
	default: // limited, full
		return s.refuse(door, decision)
	}
	if !s.enqueue(ctx, job{hostKey: hk, target: target, door: door, at: s.now()}) {
		return s.refuse(door, "full")
	}
	return s.issue(ctx, door, who, hk, "asked")
}

// enqueue hands a job to this replica's worker. When the queue filled since the ask saw room in it (another ask on
// this replica took the last place), the job's drawing mark goes at once, so nobody waits for a picture that will not
// come, and enqueue answers false.
func (s *Service) enqueue(ctx context.Context, j job) bool {
	select {
	case s.jobs <- j:
		return true
	default:
		s.rdb.Del(context.WithoutCancel(ctx), keyDrawing+j.hostKey)
		return false
	}
}

// issue makes a ticket to host hk's picture for who at door, and counts outcome. "" when the store did not keep it.
func (s *Service) issue(ctx context.Context, door Door, who, hk, outcome string) string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return s.refuse(door, "busy")
	}
	ticket := base64.RawURLEncoding.EncodeToString(raw)
	rec, _ := json.Marshal(ticketRecord{Host: hk, Door: door, Who: whoFor(door, who)})
	if err := s.rdb.Set(ctx, keyTicket+ticketKey(ticket), rec, ticketTTL).Err(); err != nil {
		return s.refuse(door, "busy")
	}
	s.count(door, outcome)
	return ticket
}

func (s *Service) refuse(door Door, outcome string) string {
	s.count(door, outcome)
	return ""
}

// Fetch answers a ticket for who at door: Ready with the picture, Drawing, or None. A ticket made at the other door,
// or for another person on the signed-in door, answers None, as does one that never existed or has expired, one that
// has already answered with its picture servesPerTicket times, and every ticket while a switch is engaged.
func (s *Service) Fetch(ctx context.Context, door Door, who, ticket string) (State, []byte) {
	state, pic := s.fetch(ctx, door, who, ticket)
	metrics.SitePictureFetchTotal.WithLabelValues(string(door), map[State]string{None: "none", Drawing: "drawing", Ready: "ready"}[state]).Inc()
	return state, pic
}

func (s *Service) fetch(ctx context.Context, door Door, who, ticket string) (State, []byte) {
	if s == nil || !validTicket(ticket) || s.paused() {
		return None, nil
	}
	tk := ticketKey(ticket)
	raw, err := s.rdb.Get(ctx, keyTicket+tk).Bytes()
	if err != nil {
		return None, nil
	}
	var rec ticketRecord
	if json.Unmarshal(raw, &rec) != nil || rec.Door != door || rec.Who != whoFor(door, who) || rec.Host == "" {
		return None, nil
	}
	// The mark first, then the picture. draw keeps the picture before it lifts the mark, so a mark read as gone means
	// that a picture drawn by then is already kept, and the read after it finds it. Read the other way round, a draw
	// that ended between the two reads answered None for a picture that existed.
	n, err := s.rdb.Exists(ctx, keyDrawing+rec.Host).Result()
	drawing := err == nil && n > 0
	if pic, err := s.rdb.Get(ctx, keyPicture+rec.Host).Bytes(); err == nil && isSimpleWebP(pic) {
		served, err := s.rdb.Incr(ctx, keyServed+tk).Result()
		if err != nil {
			return None, nil
		}
		if served == 1 {
			s.rdb.Expire(ctx, keyServed+tk, ticketTTL)
		}
		if served > servesPerTicket {
			return None, nil
		}
		return Ready, pic
	}
	if drawing {
		return Drawing, nil
	}
	return None, nil
}

// draw is the worker's one job: draw, keep for 30 minutes, then lift the mark (in that order, so a ticket never
// reads "no picture and none coming" between the two: fetch reads the mark before the picture).
func (s *Service) draw(ctx context.Context, j job) {
	bg := context.WithoutCancel(ctx)
	defer s.rdb.Del(bg, keyDrawing+j.hostKey)
	if s.now().Sub(j.at) > queueWait {
		s.count(j.door, "late")
		return
	}
	// A switch engaged while the job waited: nothing is loaded.
	if s.paused() {
		s.count(j.door, "paused")
		return
	}
	dctx, cancel := context.WithTimeout(ctx, drawBudget)
	started := s.now()
	pic, err := s.drawer.Draw(dctx, j.target)
	cancel()
	metrics.SitePictureDrawSeconds.Observe(s.now().Sub(started).Seconds())
	switch {
	case errors.Is(err, ErrNotAPage):
		s.count(j.door, "not_a_page")
		return
	case errors.Is(err, ErrRefused):
		s.count(j.door, "refused")
		return
	case errors.Is(err, ErrBusy):
		s.count(j.door, "runner_busy")
		return
	case err != nil:
		// The error names the runner, never the site (client.go); the site's address is not logged.
		slog.Warn("site picture: the draw failed", "error", err)
		s.count(j.door, "failed")
		return
	}
	// Only what this package serves: a screenshot's frame in WebP's simple form, within the size limit (webp.go).
	if len(pic) > MaxPictureBytes || !isSimpleWebP(pic) {
		s.count(j.door, "failed")
		return
	}
	bucket := s.now().UTC().Unix() / int64(byteBucket/time.Second)
	keys := []string{keyPicture + j.hostKey, keyBytes + strconv.FormatInt(bucket, 10)}
	if err := keepScript.Run(bg, s.rdb, keys, pic, int(pictureTTL/time.Second), int(2*byteBucket/time.Second)).Err(); err != nil {
		slog.Error("site picture: keeping the picture failed", "error", err)
		s.count(j.door, "failed")
		return
	}
	s.count(j.door, "made")
}

func (s *Service) count(door Door, outcome string) {
	metrics.SitePictureTotal.WithLabelValues(string(door), outcome).Inc()
}

// whoFor is who a ticket is tied to: the keyed hash of the person on the signed-in door, nobody on the public one.
// Keyed (privacy.HashIdentifier), so the store does not link a person to an address in a form anybody can read back
// (the review's L4).
func whoFor(door Door, who string) string {
	if door == DoorApp && who != "" {
		return privacy.HashIdentifier("site-picture:" + who)
	}
	return ""
}

// hostKey is a host's name in the store: its keyed hash (privacy.HashIdentifier), so no address sits in Redis in
// clear, and a plain hash of a guessed domain does not find it (the review's L4).
func hostKey(host string) string {
	return privacy.HashIdentifier("site-picture-host:" + host)
}

// ticketKey is a ticket's name in the store: its SHA-256, so the store holds no usable ticket.
func ticketKey(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}

// validTicket: 16 random bytes in unpadded base64url, 22 characters, and nothing else.
func validTicket(t string) bool {
	if len(t) != 22 {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
