//go:build community

package ceauth

import (
	"context"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// oneShot keeps short-lived values that are taken once: a passkey ceremony's state between its two calls, and the
// marks of spent re-check tokens. In Redis when the server has one (several API processes then agree); otherwise in
// this process, which is right for the one API process a Community Edition install runs.
type oneShot struct {
	rdb redis.Cmdable
	mu  sync.Mutex
	mem map[string]oneShotEntry
	now func() time.Time
}

type oneShotEntry struct {
	value []byte
	until time.Time
}

func newOneShot(rdb redis.Cmdable) *oneShot {
	return &oneShot{rdb: rdb, mem: map[string]oneShotEntry{}, now: time.Now}
}

// put stores value under key for ttl.
func (o *oneShot) put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if o.rdb != nil {
		return o.rdb.Set(ctx, key, value, ttl).Err()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sweepLocked()
	o.mem[key] = oneShotEntry{value: value, until: o.now().Add(ttl)}
	return nil
}

// take answers the value under key and removes it in the same step, so two requests cannot both use it. A missing
// or expired key answers ok=false.
func (o *oneShot) take(ctx context.Context, key string) (value []byte, ok bool, err error) {
	if o.rdb != nil {
		v, err := o.rdb.GetDel(ctx, key).Bytes()
		if err == redis.Nil {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return v, true, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	e, found := o.mem[key]
	delete(o.mem, key)
	if !found || !o.now().Before(e.until) {
		return nil, false, nil
	}
	return e.value, true, nil
}

// claim stores key for ttl only if it is not there yet, and answers whether this call stored it: the first spender
// of a token wins, every later one is refused.
func (o *oneShot) claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if o.rdb != nil {
		return o.rdb.SetNX(ctx, key, "1", ttl).Result()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sweepLocked()
	if e, found := o.mem[key]; found && o.now().Before(e.until) {
		return false, nil
	}
	o.mem[key] = oneShotEntry{value: []byte("1"), until: o.now().Add(ttl)}
	return true, nil
}

// sweepLocked drops expired entries, so the map holds at most what the last few minutes put in it.
func (o *oneShot) sweepLocked() {
	now := o.now()
	for k, e := range o.mem {
		if !now.Before(e.until) {
			delete(o.mem, k)
		}
	}
}
