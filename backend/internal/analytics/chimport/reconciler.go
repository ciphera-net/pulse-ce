package chimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Source is what the reconciler reads from Postgres. *database.Client implements it.
type Source interface {
	ImportMirrorReadContext(ctx context.Context) context.Context
	ListImportMirrorKeys(ctx context.Context) ([]database.ImportMirrorKey, error)
	ImportMirrorKeyOf(ctx context.Context, importID string) (*database.ImportMirrorKey, error)
	ReadImportedMirrorPage(ctx context.Context, table database.ImportedMirrorTable, importID, through string, cursor []string, limit int) (database.ImportedMirrorPage, error)
	CountImportedMirrorRows(ctx context.Context, importID, through string) (int64, error)
}

var _ Source = (*database.Client)(nil)

// Defaults (design §3.3 "The reconciler").
const (
	// DefaultInterval is the pass cadence: a newly visible import is served by ClickHouse one
	// interval plus its copy time after it becomes visible (a copy of DefaultLargeCopyRows or more
	// that meets the peak hour waits for the first pass after it, and a pod that has just started
	// copies nothing for DefaultStartDelay). Until then a request that merges the import is served
	// by Postgres before the ingest cut, and after it fails 503 (database.ErrImportedHistoryNotReady).
	DefaultInterval = 30 * time.Second
	// DefaultStartDelay keeps a cold pod from copying in its first minutes (the #965 lesson: no
	// heavy work on a pod that has just started).
	DefaultStartDelay = 2 * time.Minute
	// DefaultPageRows is one keyset page and one ClickHouse insert block. The writer profile caps
	// a query at 1e8 bytes; a page of the widest table measured well under it (as-built §).
	DefaultPageRows = 10000
	// DefaultRetireGrace is how long a retired generation stays readable before it is collected:
	// longer than any request (the dashboard's ClickHouse timeout is 30 s), so a request that bound
	// a generation just before a cancel finishes on the rows it started with.
	DefaultRetireGrace = 10 * time.Minute
	// DefaultCopyingTTL is how old a `copying` generation must be before it counts as a dead
	// attempt and is collected. A live copy is never that old: the pass that started it holds the
	// lock until it ends.
	DefaultCopyingTTL = time.Hour
	// DefaultDriftEvery is how often each ready generation is re-checked: its ClickHouse rows
	// against its recorded stamp, and Postgres against the same stamp (checkDrift).
	DefaultDriftEvery = 6 * time.Hour
	// DefaultLargeCopyRows is the size from which a copy waits out the 19:00–20:00 UTC peak.
	DefaultLargeCopyRows = 1_000_000
	// DefaultOrphanSweepEvery is how often a replica looks for generations whose rows outlived
	// their marker (Store.DataGenerations).
	DefaultOrphanSweepEvery = 6 * time.Hour

	lockName = "dataimport:mirror"
	lockTTL  = 60 * time.Second
)

// Config tunes a Reconciler. The zero value of each field takes its default.
type Config struct {
	Interval, StartDelay, RetireGrace, CopyingTTL, DriftEvery, OrphanSweepEvery time.Duration
	PageRows                                                                    int
	LargeCopyRows                                                               int64
	// OnlyImports, when non-empty, limits every step of a pass — the desired set, the
	// generations it retires, collects and checks, the orphans it sweeps — to these import ids.
	// Production leaves it empty; tests sharing one ClickHouse set it so one test's reconciler
	// never retires another's generations.
	OnlyImports []string
	// Now is the clock (tests). Nil is time.Now.
	Now func() time.Time
}

func (c Config) withDefaults() Config {
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.StartDelay < 0 {
		c.StartDelay = 0
	}
	if c.RetireGrace <= 0 {
		c.RetireGrace = DefaultRetireGrace
	}
	if c.CopyingTTL <= 0 {
		c.CopyingTTL = DefaultCopyingTTL
	}
	if c.DriftEvery <= 0 {
		c.DriftEvery = DefaultDriftEvery
	}
	if c.OrphanSweepEvery <= 0 {
		c.OrphanSweepEvery = DefaultOrphanSweepEvery
	}
	if c.PageRows <= 0 {
		c.PageRows = DefaultPageRows
	}
	if c.LargeCopyRows <= 0 {
		c.LargeCopyRows = DefaultLargeCopyRows
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// Reconciler keeps pulse_imported.* equal to Postgres's visible imports. One runs in every replica
// (CH_IMPORT_MIRROR=on); a Redis lock lets one of them work at a time, and an idle pass takes no
// lock at all (the import worker's rule: an idle tick at this cadence on two replicas would log
// thousands of acquire/release lines a day for nothing).
type Reconciler struct {
	src   Source
	store *Store
	lock  *distributed.Lock
	cfg   Config

	// firstUnready remembers when this replica first saw each visible key without a ready
	// generation, for pulse_import_mirror_unready_seconds.
	mu           sync.Mutex
	firstUnready map[database.ImportMirrorKey]time.Time
	// lastSweep is this replica's last orphan sweep (zero: due at the first pass).
	lastSweep time.Time

	// Test seams: afterFirstPage runs after a copy's first page is inserted (a write between
	// pages); beforeReady runs just before the ready marker is written. only is
	// Config.OnlyImports as a set.
	afterFirstPage func()
	beforeReady    func()
	only           map[string]bool
}

// NewReconciler builds a reconciler. A nil lock is single-instance mode (tests, redis-less
// development), the convention every other worker follows.
func NewReconciler(src Source, store *Store, lock *distributed.Lock, cfg Config) *Reconciler {
	r := &Reconciler{src: src, store: store, lock: lock, cfg: cfg.withDefaults(), firstUnready: map[database.ImportMirrorKey]time.Time{}}
	if len(cfg.OnlyImports) > 0 {
		r.only = map[string]bool{}
		for _, id := range cfg.OnlyImports {
			r.only[id] = true
		}
	}
	return r
}

// Start runs passes every Interval after StartDelay, until ctx ends.
func (r *Reconciler) Start(ctx context.Context) {
	slog.Info("imported history mirror started", "component", "chimport", "interval", r.cfg.Interval, "start_delay", r.cfg.StartDelay)
	select {
	case <-ctx.Done():
		return
	case <-time.After(r.cfg.StartDelay):
	}
	t := time.NewTicker(r.cfg.Interval)
	defer t.Stop()
	for {
		if err := r.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Error("imported history mirror: pass failed", "component", "chimport", "error", err)
		}
		select {
		case <-ctx.Done():
			slog.Info("imported history mirror stopped", "component", "chimport")
			return
		case <-t.C:
		}
	}
}

// Tick is one pass: look (every replica, no lock), and work (one replica, under the lock) only
// when the look found something to do.
func (r *Reconciler) Tick(ctx context.Context) error {
	st, err := r.look(ctx)
	if err != nil {
		r.failed()
		return err
	}
	if !st.workDue(r.cfg) && !r.sweepDue(st.now) {
		r.report(st)
		metrics.ImportMirrorReconcileLastSuccess.SetToCurrentTime()
		return nil
	}
	if r.lock == nil {
		return r.workAndReport(ctx)
	}
	owner, err := r.lock.Acquire(ctx, lockName, lockTTL)
	if err != nil {
		return fmt.Errorf("acquire %s: %w", lockName, err)
	}
	if owner == "" {
		return nil // another replica works this pass
	}
	workCtx, stop := context.WithCancel(ctx)
	defer stop()
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		t := time.NewTicker(lockTTL / 3)
		defer t.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-t.C:
				if err := r.lock.Extend(workCtx, lockName, owner, lockTTL); err != nil {
					if workCtx.Err() != nil {
						return
					}
					// * Another replica may hold it now. Stop: a copy in flight ends without its
					// * ready marker and is collected as a dead attempt.
					slog.Error("imported history mirror: lost the lock; stopping this pass", "component", "chimport", "error", err)
					stop()
					return
				}
			}
		}
	}()
	err = r.workAndReport(workCtx)
	stop()
	<-renewed
	releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if rerr := r.lock.Release(releaseCtx, lockName, owner); rerr != nil {
		slog.Error("imported history mirror: failed to release the lock", "component", "chimport", "error", rerr)
	}
	return err
}

func (r *Reconciler) workAndReport(ctx context.Context) error {
	err := r.work(ctx)
	if err != nil {
		r.failed()
	}
	if st, lerr := r.look(ctx); lerr == nil {
		r.report(st)
	}
	if err == nil {
		metrics.ImportMirrorReconcileLastSuccess.SetToCurrentTime()
	}
	return err
}

// state is one look at both sides.
type state struct {
	now     time.Time
	desired []database.ImportMirrorKey
	gens    []Generation
}

func (r *Reconciler) look(ctx context.Context) (state, error) {
	st := state{now: r.cfg.Now()}
	if err := r.store.EnsureSchema(ctx); err != nil {
		return st, err
	}
	desired, err := r.src.ListImportMirrorKeys(r.src.ImportMirrorReadContext(ctx))
	if err != nil {
		return st, err
	}
	gens, err := r.store.Generations(ctx)
	if err != nil {
		return st, err
	}
	if r.only != nil {
		var d []database.ImportMirrorKey
		for _, k := range desired {
			if r.only[k.ImportID] {
				d = append(d, k)
			}
		}
		var g []Generation
		for _, x := range gens {
			if r.only[x.ImportID] {
				g = append(g, x)
			}
		}
		desired, gens = d, g
	}
	st.desired, st.gens = desired, gens
	return st, nil
}

// readyFor returns the newest ready generation whose triple is k, if any.
func (st state) readyFor(k database.ImportMirrorKey) (Generation, bool) {
	var best Generation
	found := false
	for _, g := range st.gens {
		if g.State == StateReady && sameKey(g.Key(), k) && (!found || g.CopiedAt.After(best.CopiedAt)) {
			best, found = g, true
		}
	}
	return best, found
}

func sameKey(a, b database.ImportMirrorKey) bool {
	return a.ImportID == b.ImportID && a.Through == b.Through && a.Version == b.Version
}

func (st state) isDesired(k database.ImportMirrorKey) bool {
	for _, d := range st.desired {
		if sameKey(d, k) {
			return true
		}
	}
	return false
}

// workDue says whether a pass has anything to do: a visible key with no ready generation, a
// generation to retire or collect, or a drift check due.
func (st state) workDue(cfg Config) bool {
	for _, k := range st.desired {
		if _, ok := st.readyFor(k); !ok {
			return true
		}
	}
	for _, g := range st.gens {
		switch g.State {
		case StateReady, StateCopying:
			if g.State == StateCopying {
				if st.now.Sub(g.CopiedAt) >= cfg.CopyingTTL {
					return true // a dead attempt
				}
				continue
			}
			if !st.isDesired(g.Key()) {
				return true
			}
			if best, _ := st.readyFor(g.Key()); best.Gen != g.Gen {
				return true // a duplicate ready generation
			}
			if driftDue(g, st.now, cfg) {
				return true
			}
		case StateRetired:
			if st.now.Sub(g.UpdatedAt) >= cfg.RetireGrace {
				return true
			}
		}
	}
	return false
}

func driftDue(g Generation, now time.Time, cfg Config) bool {
	if inPeak(now) && int64(g.Rows) >= cfg.LargeCopyRows {
		return false // a large re-read waits out the peak hour, like a large copy
	}
	last := g.CheckedAt
	if last.Before(g.CopiedAt) {
		last = g.CopiedAt
	}
	return now.Sub(last) >= cfg.DriftEvery
}

// work is one pass under the lock: retire, copy, collect, check. Each step re-reads what it needs.
func (r *Reconciler) work(ctx context.Context) error {
	st, err := r.look(ctx)
	if err != nil {
		return err
	}
	var errs []error

	// 1. Retire every ready generation whose triple is no longer the visible one (an import
	// cancelled, a bound moved, a version bumped, a site deleted), every ready duplicate of a
	// triple, and every `copying` generation older than CopyingTTL — a dead attempt. A younger
	// `copying` row is left alone even though this pass holds the lock: a replica that lost the
	// lock mid-copy stops within one renewal period, and nothing reads a `copying` row anyway.
	for _, g := range st.gens {
		retire := false
		switch g.State {
		case StateCopying:
			retire = st.now.Sub(g.CopiedAt) >= r.cfg.CopyingTTL
		case StateReady:
			best, _ := st.readyFor(g.Key())
			retire = !st.isDesired(g.Key()) || best.Gen != g.Gen
		}
		if retire {
			g.State = StateRetired
			if _, err := r.store.PutGeneration(ctx, g, false, r.cfg.Now()); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// 2. Copy every visible key that has no ready generation.
	for _, k := range st.desired {
		if _, ok := st.readyFor(k); ok {
			continue
		}
		if err := r.copy(ctx, k); err != nil {
			if ctx.Err() != nil {
				return errors.Join(append(errs, err)...)
			}
			errs = append(errs, err)
		}
	}

	// 3. Collect: retired generations past their grace lose their rows, then their marker.
	st, err = r.look(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, g := range st.gens {
		if g.State != StateRetired || st.now.Sub(g.UpdatedAt) < r.cfg.RetireGrace {
			continue
		}
		if err := r.store.DropGeneration(ctx, g.Gen); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := r.store.PutGeneration(ctx, g, true, r.cfg.Now()); err != nil {
			errs = append(errs, err)
		}
	}

	// 4. Orphans: rows of a generation with no marker at all (the marker table was dropped) are
	// read by nothing and collected by nothing else.
	if r.sweepDue(st.now) {
		if err := r.sweepOrphans(ctx); err != nil {
			errs = append(errs, err)
		} else {
			r.mu.Lock()
			r.lastSweep = st.now
			r.mu.Unlock()
		}
	}

	// 5. Drift: re-check each ready generation against ClickHouse and Postgres on its cadence.
	for _, g := range st.gens {
		if g.State != StateReady || !driftDue(g, st.now, r.cfg) || !st.isDesired(g.Key()) {
			continue
		}
		if err := r.checkDrift(ctx, g); err != nil {
			if ctx.Err() != nil {
				return errors.Join(append(errs, err)...)
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// errKeyChanged ends a copy or a check whose import key moved while it read: a write touched an
// exposed row (or the import stopped being visible), so the pages may disagree with each other.
var errKeyChanged = errors.New("chimport: the import's key changed while it was read")

// copy copies key k into a new generation and marks it ready when, and only when, the key is
// unchanged from before the first page to after the last AND ClickHouse holds exactly the rows the
// pages carried. Anything else leaves a `copying` row nothing reads, retired and collected by later
// passes.
func (r *Reconciler) copy(ctx context.Context, k database.ImportMirrorKey) error {
	pgCtx := r.src.ImportMirrorReadContext(ctx)
	before, err := r.src.ImportMirrorKeyOf(pgCtx, k.ImportID)
	if err != nil {
		metrics.ImportMirrorCopyTotal.WithLabelValues("failed").Inc()
		return err
	}
	if before == nil || !sameKey(*before, k) {
		metrics.ImportMirrorCopyTotal.WithLabelValues("key_changed").Inc()
		return nil // the next pass sees the new key
	}
	if inPeak(r.cfg.Now()) {
		n, err := r.src.CountImportedMirrorRows(pgCtx, k.ImportID, k.Through)
		if err != nil {
			metrics.ImportMirrorCopyTotal.WithLabelValues("failed").Inc()
			return err
		}
		if n >= r.cfg.LargeCopyRows {
			metrics.ImportMirrorCopyTotal.WithLabelValues("deferred").Inc()
			slog.Info("imported history mirror: large copy deferred past the peak hour", "component", "chimport",
				"import_id", k.ImportID, "rows", n)
			return nil
		}
	}
	started := time.Now()
	gen := Generation{
		ImportID: k.ImportID, SiteID: k.SiteID, Through: k.Through, Version: k.Version,
		Gen: uuid.NewString(), State: StateCopying, CopiedAt: r.cfg.Now().UTC(),
	}
	if gen, err = r.store.PutGeneration(ctx, gen, false, r.cfg.Now()); err != nil {
		metrics.ImportMirrorCopyTotal.WithLabelValues("failed").Inc()
		return err
	}
	stamp, err := r.stream(pgCtx, k, func(t database.ImportedMirrorTable, rows []database.ImportedMirrorRow) error {
		return r.store.InsertRows(ctx, t, k, gen.Gen, rows)
	})
	if errors.Is(err, errKeyChanged) {
		metrics.ImportMirrorCopyTotal.WithLabelValues("key_changed").Inc()
		return nil
	}
	if err != nil {
		metrics.ImportMirrorCopyTotal.WithLabelValues("failed").Inc()
		return fmt.Errorf("copy import %s: %w", k.ImportID, err)
	}
	got, err := r.store.StampOf(ctx, k.ImportID, gen.Gen)
	if err != nil {
		metrics.ImportMirrorCopyTotal.WithLabelValues("failed").Inc()
		return err
	}
	if d := stamp.FirstDifference(got, false); d != "" {
		metrics.ImportMirrorCopyTotal.WithLabelValues("mismatch").Inc()
		return fmt.Errorf("copy import %s: ClickHouse does not hold the rows copied (%s)", k.ImportID, d)
	}
	if r.beforeReady != nil {
		r.beforeReady()
	}
	gen.State, gen.Stamp, gen.Rows = StateReady, stamp, uint64(stamp.TotalRows())
	gen.CheckedAt = gen.CopiedAt
	if _, err := r.store.PutGeneration(ctx, gen, false, r.cfg.Now()); err != nil {
		metrics.ImportMirrorCopyTotal.WithLabelValues("failed").Inc()
		return err
	}
	metrics.ImportMirrorCopyTotal.WithLabelValues("ok").Inc()
	metrics.ImportMirrorCopyRowsTotal.Add(float64(gen.Rows))
	metrics.ImportMirrorCopySeconds.Observe(time.Since(started).Seconds())
	slog.Info("imported history mirror: generation ready", "component", "chimport", "import_id", k.ImportID,
		"through", k.Through, "version", k.Version, "gen", gen.Gen, "rows", gen.Rows, "seconds", time.Since(started).Seconds())
	return nil
}

// stream reads every exposed row of k, table by table in keyset pages, hands each page to sink (nil
// for the drift check, which only stamps), and returns the stamp of everything read. It re-reads
// the key after the last page: errKeyChanged when it moved, so a caller never trusts pages that
// may have read two states.
func (r *Reconciler) stream(pgCtx context.Context, k database.ImportMirrorKey, sink func(database.ImportedMirrorTable, []database.ImportedMirrorRow) error) (database.ImportedMirrorStamp, error) {
	stamp := database.ImportedMirrorStamp{}.WithAllTables()
	first := true
	for _, t := range database.ImportedMirrorTables {
		var cursor []string
		for {
			page, err := r.src.ReadImportedMirrorPage(pgCtx, t, k.ImportID, k.Through, cursor, r.cfg.PageRows)
			if err != nil {
				return nil, err
			}
			for _, row := range page.Rows {
				stamp.Add(t, row)
			}
			if sink != nil {
				if err := sink(t, page.Rows); err != nil {
					return nil, err
				}
				if first && len(page.Rows) > 0 && r.afterFirstPage != nil {
					first = false
					r.afterFirstPage()
				}
			}
			if page.Done {
				break
			}
			cursor = page.Cursor
		}
	}
	after, err := r.src.ImportMirrorKeyOf(pgCtx, k.ImportID)
	if err != nil {
		return nil, err
	}
	if after == nil || !sameKey(*after, k) {
		return nil, errKeyChanged
	}
	return stamp, nil
}

// Drift sides (pulse_import_mirror_drift_total{side}).
const (
	driftSideClickHouse = "clickhouse"
	driftSidePostgres   = "postgres"
)

// checkDrift re-verifies a ready generation against both sides of the copy, and retires it when
// either no longer equals what was copied. Equal on both: g's checked_at moves.
//
//  1. ClickHouse: the generation's own rows are re-stamped (Store.StampOf — the same per-table
//     count and sum read copy() ran before marking it ready, bounded to the generation's partition)
//     and compared with the stamp it recorded. A difference means rows of a served generation were
//     deleted, added or altered in pulse_imported by something other than the reconciler (a
//     hand-run ALTER TABLE … DELETE, a restore, a server fault): nothing on the read path can see
//     it, since a request only checks that the generation is ready. Checked first: it is the cheap
//     read, and a generation that fails it is retired without reading Postgres.
//  2. Postgres: the stamp is recomputed from Postgres, bracketed by its key like a copy, and
//     compared with the recorded one, content hash included. Unequal while the key is unchanged: a
//     write bypassed migration 229's triggers (a session under session_replication_role = replica,
//     a disabled trigger, a hand-run restore).
//
// Either difference is counted (pulse_import_mirror_drift_total{side}), logged at ERROR, and g is
// retired at once, so every read that merges it misses (mirror_not_ready: Postgres serves it before
// the ingest cut, a 503 after it) until the next pass, which finds the visible key with no ready
// generation, re-copies it.
func (r *Reconciler) checkDrift(ctx context.Context, g Generation) error {
	got, err := r.store.StampOf(ctx, g.ImportID, g.Gen)
	if err != nil {
		return err
	}
	if d := g.Stamp.FirstDifference(got, false); d != "" {
		return r.retireDrifted(ctx, g, driftSideClickHouse, d,
			"imported history mirror: a ready generation's ClickHouse rows no longer equal what was copied — rows were removed or altered in pulse_imported outside the reconciler; retiring it")
	}
	stamp, err := r.stream(r.src.ImportMirrorReadContext(ctx), g.Key(), nil)
	if errors.Is(err, errKeyChanged) {
		return nil // the key moved: retired and re-copied by the next pass
	}
	if err != nil {
		return err
	}
	if d := stamp.FirstDifference(g.Stamp, true); d != "" {
		return r.retireDrifted(ctx, g, driftSidePostgres, d,
			"imported history mirror: a ready generation no longer equals Postgres although its key is unchanged — a write bypassed the mirror_version triggers; retiring it")
	}
	g.CheckedAt = r.cfg.Now().UTC()
	_, err = r.store.PutGeneration(ctx, g, false, r.cfg.Now())
	return err
}

// retireDrifted counts, logs and retires a generation a drift check found unequal on side.
func (r *Reconciler) retireDrifted(ctx context.Context, g Generation, side, firstDifference, msg string) error {
	metrics.ImportMirrorDriftTotal.WithLabelValues(side).Inc()
	slog.Error(msg, "component", "chimport", "side", side, "import_id", g.ImportID, "site_id", g.SiteID,
		"gen", g.Gen, "first_difference", firstDifference)
	g.State = StateRetired
	_, err := r.store.PutGeneration(ctx, g, false, r.cfg.Now())
	return err
}

// failed is what a failed pass leaves for the next: the schema applied again (a table may have been
// dropped, alone or with the whole pulse_imported database) and an orphan sweep due (a dropped marker table
// leaves rows no marker names).
func (r *Reconciler) failed() {
	r.store.ResetSchema()
	r.mu.Lock()
	r.lastSweep = time.Time{}
	r.mu.Unlock()
}

func (r *Reconciler) sweepDue(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Sub(r.lastSweep) >= r.cfg.OrphanSweepEvery
}

// sweepOrphans drops every data generation that has no marker row in any version.
func (r *Reconciler) sweepOrphans(ctx context.Context) error {
	data, err := r.store.DataGenerations(ctx)
	if err != nil {
		return err
	}
	marked, err := r.store.MarkedGenerations(ctx)
	if err != nil {
		return err
	}
	for g, importID := range data {
		if marked[g] || (r.only != nil && !r.only[importID]) {
			continue
		}
		slog.Warn("imported history mirror: dropping a generation with rows and no marker", "component", "chimport", "gen", g)
		if err := r.store.DropGeneration(ctx, g); err != nil {
			return err
		}
	}
	return nil
}

// inPeak reports whether t is inside the 19:00–20:00 UTC peak (the estate's no-heavy-work hour).
func inPeak(t time.Time) bool {
	return t.UTC().Hour() == 19
}

// report publishes the gauges from one look.
func (r *Reconciler) report(st state) {
	counts := map[string]int{StateCopying: 0, StateReady: 0, StateRetired: 0}
	var gcPending time.Duration
	for _, g := range st.gens {
		counts[g.State]++
		if g.State == StateRetired {
			if over := st.now.Sub(g.UpdatedAt) - r.cfg.RetireGrace; over > gcPending {
				gcPending = over
			}
		}
	}
	for s, n := range counts {
		metrics.ImportMirrorGenerations.WithLabelValues(s).Set(float64(n))
	}
	metrics.ImportMirrorGCPendingSeconds.Set(gcPending.Seconds())

	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[database.ImportMirrorKey]bool{}
	var oldest time.Duration
	for _, k := range st.desired {
		if _, ok := st.readyFor(k); ok {
			continue
		}
		key := database.ImportMirrorKey{ImportID: k.ImportID, Through: k.Through, Version: k.Version}
		seen[key] = true
		first, ok := r.firstUnready[key]
		if !ok {
			first = st.now
			r.firstUnready[key] = first
		}
		if age := st.now.Sub(first); age > oldest {
			oldest = age
		}
	}
	for k := range r.firstUnready {
		if !seen[k] {
			delete(r.firstUnready, k)
		}
	}
	metrics.ImportMirrorUnreadySeconds.Set(oldest.Seconds())
}

// SortedStates is a debugging aid for tests: every generation's (import, through, version, state).
func SortedStates(gens []Generation) []string {
	out := make([]string, 0, len(gens))
	for _, g := range gens {
		out = append(out, fmt.Sprintf("%s|%s|%d|%s", g.ImportID, g.Through, g.Version, g.State))
	}
	sort.Strings(out)
	return out
}
