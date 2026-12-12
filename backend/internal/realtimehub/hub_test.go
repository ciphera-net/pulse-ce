package realtimehub

import (
	"testing"
	"time"
)

// * 🔴 Redis Pub/Sub is GLOBAL across logical databases — SELECT does not scope it — so the
// * prod=db0 / staging=db1 split that separates every KEY in this estate does not separate
// * CHANNELS. Without the environment prefix, a staging pageview would tick production's
// * dashboards. This asserts the namespacing rather than trusting the comment on it.
func TestChannelsAreNamespacedByEnvironment(t *testing.T) {
	prod := New(nil, "production")
	stg := New(nil, "staging")
	if prod.Channel("site-1") == stg.Channel("site-1") {
		t.Fatalf("production and staging share a channel: %s", prod.Channel("site-1"))
	}
	if prod.Pattern() == stg.Pattern() {
		t.Fatalf("production and staging share a subscribe pattern: %s", prod.Pattern())
	}
	// * A blank env must still be distinct rather than collapsing to the bare prefix,
	// * or a misconfigured pod joins everyone's stream.
	if New(nil, "").Channel("s") == prod.Channel("s") {
		t.Fatal("an unset environment collided with production")
	}
}

func TestSubscribeReceivesASignal(t *testing.T) {
	h := New(nil, "test")
	h.SetDebounceForTest(5 * time.Millisecond)
	ch, cancel := h.Subscribe("site-1")
	defer cancel()

	h.NotifyLocalForTest("site-1")
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("listener never received the signal")
	}
}

// * A signal for one site must not wake another site's dashboards.
func TestSignalIsScopedToItsSite(t *testing.T) {
	h := New(nil, "test")
	h.SetDebounceForTest(5 * time.Millisecond)
	other, cancel := h.Subscribe("site-2")
	defer cancel()

	h.NotifyLocalForTest("site-1")
	select {
	case <-other:
		t.Fatal("site-2 was woken by site-1's event")
	case <-time.After(80 * time.Millisecond):
	}
}

// * The debounce is what keeps a burst of pageviews from becoming a burst of refetches,
// * and it is also what lets the ~1s eventbuffer flush land before the browser asks again.
func TestBurstIsCoalescedIntoOneSignal(t *testing.T) {
	h := New(nil, "test")
	h.SetDebounceForTest(30 * time.Millisecond)
	ch, cancel := h.Subscribe("site-1")
	defer cancel()

	for i := 0; i < 50; i++ {
		h.NotifyLocalForTest("site-1")
	}
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("no signal after a burst")
	}
	// * Exactly one, not fifty: the buffer holds one and the timer coalesced the rest.
	select {
	case <-ch:
		t.Fatal("a 50-event burst produced more than one refetch signal")
	case <-time.After(120 * time.Millisecond):
	}
}

// * Cancel must actually deregister. A pod that keeps a channel per dead tab leaks one
// * entry per closed browser, and nothing in production would surface it until memory did.
func TestCancelDeregistersTheListener(t *testing.T) {
	h := New(nil, "test")
	ch, cancel := h.Subscribe("site-1")
	if got := h.Listeners("site-1"); got != 1 {
		t.Fatalf("expected 1 listener, got %d", got)
	}
	cancel()
	if got := h.Listeners("site-1"); got != 0 {
		t.Fatalf("listener survived cancel: %d remain", got)
	}
	if _, open := <-ch; open {
		t.Fatal("cancel must close the listener channel")
	}
	cancel() // * idempotent: a double cancel must not panic on a closed channel
}
