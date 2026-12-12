// * Package realtimehub carries the "something changed, refetch" signal from the pod that
// * ingested an event to the dashboards watching that site — wherever they are connected.
// *
// * WHY A HUB AT ALL. pulse-backend runs two replicas behind one Service. A visitor's
// * beacon lands on whichever pod the load balancer picks, and a dashboard's WebSocket is
// * held by whichever pod it happened to connect to. Those are independent draws, so a
// * purely in-process notification reaches the right browser roughly half the time — which
// * is worse than not having it, because the failure is intermittent and looks like flaky
// * infrastructure rather than a missing design.
// *
// * WHAT TRAVELS. A site id, and nothing else. The payload is never the data: the browser
// * refetches over HTTP and reads the same endpoints every other period reads. That keeps
// * one source of truth for numbers and means a lost message costs freshness, never
// * correctness.
// *
// * 🔴 CHANNELS ARE NAMESPACED BY ENVIRONMENT. Redis Pub/Sub is GLOBAL across logical
// * databases — SELECT does not scope it — so the prod=db0 / staging=db1 split that
// * separates every key in this estate does NOT separate channels. Without the prefix,
// * staging traffic would tick production's dashboards.
package realtimehub

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// * defaultDebounce coalesces a burst AND, more importantly, lets the write land.
// *
// * 🔴 Events reach Postgres through internal/eventbuffer, which flushes every ~1 second,
// * while the signal below is published synchronously at ingest. Firing immediately would
// * tell the browser to refetch BEFORE the row it is announcing exists, so the dashboard
// * would redraw the state it already had and the new visit would appear only on the next
// * unrelated tick. That is the same asynchronous-write race that broke the identity
// * anchor for a day (pulse-backend 4f788d6); it is cheaper to wait a second than to
// * rediscover it.
const defaultDebounce = 1100 * time.Millisecond

// * listenerBuffer is 1 because the signal is level, not edge: a listener that already has
// * an unread tick pending will refetch and see everything that happened. Dropping a
// * second tick onto a full buffer therefore loses nothing.
const listenerBuffer = 1

// Hub fans a per-site change signal out to the live dashboards connected to THIS pod,
// and publishes this pod's own ingest events to every other pod.
type Hub struct {
	rdb      *redis.Client
	prefix   string
	debounce time.Duration

	mu    sync.RWMutex
	sites map[string]map[chan struct{}]struct{}

	timersMu sync.Mutex
	timers   map[string]*time.Timer
}

// New builds a hub. env namespaces the pub/sub channel; pass cfg.Env.
func New(rdb *redis.Client, env string) *Hub {
	env = strings.TrimSpace(strings.ToLower(env))
	if env == "" {
		env = "unknown"
	}
	return &Hub{
		rdb:      rdb,
		prefix:   "pulse:rt:" + env + ":",
		debounce: defaultDebounce,
		sites:    make(map[string]map[chan struct{}]struct{}),
		timers:   make(map[string]*time.Timer),
	}
}

// Channel is the pub/sub channel for one site. Exported so a test can assert the
// environment namespacing rather than trust the comment above it.
func (h *Hub) Channel(siteID string) string { return h.prefix + siteID }

// Pattern is what a pod subscribes to: every site in THIS environment.
func (h *Hub) Pattern() string { return h.prefix + "*" }

// Publish announces that a site has new data. Best-effort by design: the signal is a hint
// to refetch, so a failed publish costs one tab a second of freshness, never a wrong number.
func (h *Hub) Publish(ctx context.Context, siteID string) {
	if h == nil || h.rdb == nil || siteID == "" {
		return
	}
	if err := h.rdb.Publish(ctx, h.Channel(siteID), "1").Err(); err != nil {
		slog.Debug("realtime publish failed", "siteID", siteID, "error", err)
	}
}

// Subscribe registers a listener for one site and returns it with its own cancel. The
// caller MUST call cancel, or the connection's channel stays in the map after the browser
// has gone and the pod leaks one entry per dead tab.
func (h *Hub) Subscribe(siteID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, listenerBuffer)
	h.mu.Lock()
	if h.sites[siteID] == nil {
		h.sites[siteID] = make(map[chan struct{}]struct{})
	}
	h.sites[siteID][ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			if set := h.sites[siteID]; set != nil {
				delete(set, ch)
				if len(set) == 0 {
					delete(h.sites, siteID)
				}
			}
			h.mu.Unlock()
			close(ch)
		})
	}
}

// Listeners reports how many live connections this pod holds for a site (tests, metrics).
func (h *Hub) Listeners(siteID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.sites[siteID])
}

// Run subscribes this pod to every site's channel in this environment and fans each
// message out locally. One subscription per POD, never one per browser: Redis connections
// then scale with replicas rather than with viewers.
func (h *Hub) Run(ctx context.Context) {
	if h == nil || h.rdb == nil {
		return
	}
	sub := h.rdb.PSubscribe(ctx, h.Pattern())
	defer func() { _ = sub.Close() }()

	slog.Info("realtime hub subscribed", "pattern", h.Pattern())
	ch := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			siteID := strings.TrimPrefix(msg.Channel, h.prefix)
			if siteID == "" || siteID == msg.Channel {
				continue // not ours
			}
			h.scheduleNotify(siteID)
		}
	}
}

// scheduleNotify debounces per site: the first message starts a timer and later messages
// inside that window are absorbed. Leading-edge firing is deliberately NOT used — see the
// eventbuffer note on defaultDebounce.
func (h *Hub) scheduleNotify(siteID string) {
	h.timersMu.Lock()
	defer h.timersMu.Unlock()
	if _, pending := h.timers[siteID]; pending {
		return
	}
	h.timers[siteID] = time.AfterFunc(h.debounce, func() {
		h.timersMu.Lock()
		delete(h.timers, siteID)
		h.timersMu.Unlock()
		h.notify(siteID)
	})
}

func (h *Hub) notify(siteID string) {
	h.mu.RLock()
	listeners := make([]chan struct{}, 0, len(h.sites[siteID]))
	for ch := range h.sites[siteID] {
		listeners = append(listeners, ch)
	}
	h.mu.RUnlock()

	for _, ch := range listeners {
		select {
		case ch <- struct{}{}:
		default:
			// * Already has an unread tick. See listenerBuffer: the signal is level,
			// * so the pending one covers this too.
		}
	}
}

// NotifyLocalForTest delivers a signal without going through Redis, so a test can exercise
// the fan-out and debounce without a broker.
func (h *Hub) NotifyLocalForTest(siteID string) { h.scheduleNotify(siteID) }

// SetDebounceForTest shortens the window so a test does not sleep for a real second.
func (h *Hub) SetDebounceForTest(d time.Duration) { h.debounce = d }
