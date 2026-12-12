package dataimport

import (
	"fmt"
	"sort"
	"sync"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// Registry maps a data_imports.source value to its adapter. It is built once at boot and read
// by the worker and the revoker.
//
// 🔑 Registering an adapter is independent of any route gate. The ga4-import beta (M15, OPS-27) only
// closes the connect routes; an adapter must stay registered while imports of its source
// exist, or the worker cannot finish them and the revoker cannot revoke their credentials.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
}

// NewRegistry returns a registry holding these adapters.
func NewRegistry(adapters ...Adapter) *Registry {
	r := &Registry{adapters: map[string]Adapter{}}
	for _, a := range adapters {
		r.Register(a)
	}
	return r
}

// Register adds an adapter. Two adapters claiming one source is a wiring bug, so it panics at
// boot rather than letting the later one silently win.
//
// 🔑 THE REGISTRY HOLDS PULL ADAPTERS ONLY. An upload source (KindUploadAggregate, KindUploadRaw) has
// nothing for the worker to fetch or revoke: the customer's browser pushes its batches (design
// §3.12b M2-b), so registering one is a wiring bug too — it would give the worker a no-op FetchStep
// to call, and the revoker a source it can never have a credential for.
func (r *Registry) Register(a Adapter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	src := a.Source()
	if src == "" {
		panic("dataimport: an adapter must name its source")
	}
	if sourceid.IsUploadKind(string(a.Kind())) {
		panic(fmt.Sprintf("dataimport: %q is an upload source; the browser pushes its batches, so it has no pull adapter", src))
	}
	// 🔑 An adapter's own Kind() must agree with sourceid.KindOf(src), the static map the
	// GET .../data-imports/sources route reports on the wire (§3.10b M11-b). Checked only for a
	// KNOWN source id — an unregistered test double (e.g. "fake-xxxx") has no entry in that map and
	// is not this route's concern. Catching the mismatch here, at boot, means a future adapter wired
	// with the wrong Kind fails loudly instead of the route silently serving a kind that disagrees
	// with the adapter actually behind it.
	if want, known := sourceid.KindOf(src); known && string(a.Kind()) != want {
		panic(fmt.Sprintf("dataimport: %q registered with Kind() = %q, but sourceid.KindOf(%q) = %q; an adapter's own kind must agree with the static map the sources route reports", src, a.Kind(), src, want))
	}
	if _, dup := r.adapters[src]; dup {
		panic(fmt.Sprintf("dataimport: two adapters registered for source %q", src))
	}
	r.adapters[src] = a
}

// Get returns the adapter for a source.
func (r *Registry) Get(source string) (Adapter, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[source]
	return a, ok
}

// Sources lists the registered sources, sorted.
func (r *Registry) Sources() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.adapters))
	for s := range r.adapters {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
