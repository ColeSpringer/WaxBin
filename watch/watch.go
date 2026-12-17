// Package watch runs a long-lived watcher that keeps the catalog in sync with the
// filesystem while WaxBin holds the write lock. Scheduled rescans are the
// first-class mechanism: filesystem events are unreliable on the target
// filesystems (WSL2, NFS, SMB, bind mounts) and the incremental fast-path is blind
// to a same-size, mtime-preserving change, so a periodic full-content rescan is the
// backstop. An optional live layer (fsnotify on Linux, one descriptor a folder over
// kqueue on macOS and the BSDs, one recursive watch per root on Windows) coalesces
// filesystem events into targeted directory rescans on top. Each root has an event
// source of its own, so a root whose mount hangs holds up no other; what the live layer
// cannot watch is left to the scheduled rescans and tried again later.
package watch

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/jobs"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// Options configures a Watcher.
type Options struct {
	// Interval is the scheduled fast-path rescan cadence (default 30s).
	Interval time.Duration
	// RootInterval is how often the roots are read from the engine again and the live
	// layer follows them (default 30s, or Interval when that is shorter). Refresh asks
	// for a read at once.
	RootInterval time.Duration
	// FullRescanInterval runs a long-cadence full-content rescan (--force) that
	// re-hashes everything, catching a same-size/mtime-preserved change the fast-path
	// misses. Zero or negative DISABLES it (there is no defaulting here); the CLI
	// supplies the friendly 6h default via its flag, so `--full-interval 0` turns the
	// periodic full rescan off.
	FullRescanInterval time.Duration
	// Live enables filesystem events on top of scheduled rescans.
	Live bool
	// MaxWatchDirs caps how many directories the live layer arms with folder
	// watches, every root's together. 0 means unlimited, though the kernel's own limit
	// still applies (an inotify exhaustion is detected and degrades gracefully). A
	// positive value bounds watch consumption on a very large library. The unwatched
	// remainder stays covered by scheduled rescans, the watcher reports Degraded, and
	// the watches are tried again after 1m, 10m, 1h and hourly after. On macOS and the
	// BSDs a watched folder holds one descriptor open, and the walk stops within three
	// quarters of the open-file limit whatever the cap, leaving the catalog the rest.
	// Should the process run out all the same (another part of it, or the whole system,
	// short of them), the watcher closes that root's source and tries again a few times
	// after a wait. Live events there come for a folder, not its files, so a pending rescan waits
	// for the folder's files to stop changing before it runs; a file rewritten in place
	// after that is the scheduled rescan's to find. On Windows one watch covers each
	// root whole, so the cap has nothing to count and is ignored.
	MaxWatchDirs int
	// WriteSettle is how long a directory must be event-quiet before a live rescan
	// fires, so a multi-file album drop coalesces into one directory rescan (default 2s).
	WriteSettle time.Duration
	// Ignore, when set, names paths whose live events are dropped, with everything below
	// them, and whose folders take no watch: a host's own files in a root, say. It is asked
	// with full paths, never a root's own, from several goroutines at once, and must not
	// touch the disk. The litter a system leaves (Finder's .DS_Store, AppleDouble "._"
	// files, Synology's @eaDir, netatalk's .AppleDouble, Thumbs.db) and the folders it keeps
	// (recycle bins such as #recycle and $RECYCLE.BIN, snapshots, lost+found) are passed
	// over without it. Scheduled rescans do not ask it.
	Ignore func(path string) bool
	// Analyze runs the analyze pass after a rescan that changed something, once for the
	// roots caught up together.
	Analyze bool
	// SyncSources runs podcast/source sync once every root the watcher started with has had
	// its catch-up rescan, and on each scheduled or full cycle.
	SyncSources bool
	// Notify, when set, is called after each rescan cycle with a short summary, for a
	// CLI heartbeat. It must not block.
	Notify func(Activity)
}

// Activity summarizes one rescan cycle for a heartbeat consumer.
type Activity struct {
	// Trigger is what the cycle was for: initial (a root's catch-up as the watcher
	// starts), follow (a root's catch-up as it joins the set or comes back), scheduled,
	// full, or live (a folder's events settled, or a root whose events were lost).
	Trigger string
	Changed bool // the cycle changed the catalog
}

const (
	triggerInitial = "initial"
	triggerFollow  = "follow"
	triggerLive    = "live"
)

// rank orders the triggers a root can be owed a rescan for, so one owed twice keeps the
// stronger.
func rank(trigger string) int {
	switch trigger {
	case triggerInitial:
		return 3
	case triggerFollow:
		return 2
	}
	return 1
}

func (o *Options) withDefaults() {
	if o.Interval <= 0 {
		o.Interval = 30 * time.Second
	}
	if o.RootInterval <= 0 {
		o.RootInterval = min(30*time.Second, o.Interval)
	}
	// FullRescanInterval is intentionally NOT defaulted: 0/negative means "disabled",
	// so an explicit `--full-interval 0` can turn off the periodic full rescan. The CLI
	// flag carries the 6h default.
	if o.WriteSettle <= 0 {
		o.WriteSettle = 2 * time.Second
	}
}

// Root is one watched library root.
type Root struct {
	LibraryPID model.PID
	Path       string
}

// Engine is the set of operations the watcher drives. The facade injects it so the
// watch package need not import the facade (which imports scan/jobs and would cycle).
type Engine interface {
	// Rescan runs a scan of one library, optionally scoped to a sub-path, optionally
	// forced (bypassing the fast-path). It reports whether the catalog changed. A
	// held-lease conflict (jobs.IsLeaseHeld) means another filesystem mutator holds the
	// shared lease; the watcher treats that as "busy" and retries on the next cycle.
	Rescan(ctx context.Context, libPID model.PID, subPath string, force bool) (changed bool, err error)
	// Analyze runs the analyze pass (loudness/peaks/fingerprint). Best-effort.
	Analyze(ctx context.Context) error
	// SyncSources runs podcast/source acquisition (feed sync, downloads, retention).
	// Best-effort; a nil implementation is fine when the deployment has no sources.
	SyncSources(ctx context.Context) error
	// Roots returns the roots to watch as of now. The watcher asks as it starts and
	// every RootInterval after (Refresh asks at once), so a root registered, relocated
	// or removed while it runs is followed without a restart. An empty set leaves the
	// watcher idle until a root appears. An error as it starts is Run's answer; after
	// that an error keeps the current set, except CodeNotFound, which says the scope the
	// watcher was given is gone, and stops it.
	Roots(ctx context.Context) ([]Root, error)
}

// Watcher keeps the catalog in sync with the roots its engine reports until its context
// is canceled.
type Watcher struct {
	engine Engine
	opts   Options
	log    *slog.Logger
	// roots is the set as last read from the engine, guarded since the live layer reads
	// it too; refreshMu serializes the reads, the roots goroutine's and the ticks'.
	rootsMu   sync.RWMutex
	roots     []Root
	refreshMu sync.Mutex
	// nudge holds Refresh's ask and kick a word that a root is owed a whole rescan, each
	// one slot, so neither ever blocks its sender.
	nudge chan struct{}
	kick  chan struct{}
	// owed is the roots owed a whole rescan, with the trigger each is owed for, in the
	// order they were first owed.
	owedMu    sync.Mutex
	owed      map[Root]string
	owedOrder []Root
	// startOwed is the roots Run started with whose catch-up has not run, and analyzeOwed
	// that an owed rescan changed the catalog since the last analyze pass; only the main
	// loop touches them.
	startOwed   map[Root]bool
	analyzeOwed bool
	// halted is what ends Run when the watcher stops itself, and cancel ends Run's
	// context.
	haltMu sync.Mutex
	halted error
	cancel context.CancelFunc
	// reqs carries the live layer's folder rescans to the main loop, and live is that
	// layer, nil without Live.
	reqs chan rescanReq
	live *liveLayer
	// openSource opens a root's event source; tests swap in one they feed.
	openSource func(sourceConfig) (source, error)
	// restartOnOverflow says an overflow can leave the source's watches stale, so the
	// root's session is restarted after one (overflowRestarts); tests set it.
	restartOnOverflow bool
	// rootCheck asks whether a root answers; tests swap in a stat they hold.
	rootCheck fsx.RootChecker
	// liveRetry is the wait before each new try at a root's live events, the last
	// repeating where the tries never end, and liveSteady how long a session has to hold
	// for the tries to start over.
	liveRetry  []time.Duration
	liveSteady time.Duration
}

// New builds a watcher over an engine, which says what roots to watch.
func New(engine Engine, opts Options, log *slog.Logger) *Watcher {
	opts.withDefaults()
	if log == nil {
		log = slog.Default()
	}
	w := &Watcher{engine: engine, opts: opts, log: log, openSource: newSource, restartOnOverflow: overflowRestarts,
		nudge: make(chan struct{}, 1), kick: make(chan struct{}, 1), reqs: make(chan rescanReq, 128),
		liveRetry: []time.Duration{time.Minute, 10 * time.Minute, time.Hour}, liveSteady: time.Hour}
	if opts.Live {
		w.live = newLiveLayer(w)
	}
	return w
}

// retryDelay is the wait before try n+1 of something that keeps failing, the last of
// liveRetry repeating.
func (w *Watcher) retryDelay(n int) time.Duration {
	return w.liveRetry[min(n, len(w.liveRetry)-1)]
}

// Refresh asks the watcher to read its roots again and follow them now rather than at
// the next RootInterval. It never blocks, asks made while one waits count once, and one
// made before Run is taken as it starts.
func (w *Watcher) Refresh() {
	select {
	case w.nudge <- struct{}{}:
	default:
	}
}

// Degraded reports whether the live events cover some root in part or not at all: its
// first arm ended, and no event source serves it or its watches miss part of it. The
// scheduled rescans cover what they miss, so it is never fatal. A root still arming does
// not count.
func (w *Watcher) Degraded() bool { return w.live != nil && w.live.degraded() }

// Run drives the watcher until ctx is canceled, returning a CodeCanceled error on a
// clean shutdown. It reads its roots first, returning the error of a read that fails;
// with none it idles until one appears. Each root gets a catch-up rescan, then the
// scheduled fast-path and full-content rescans tick, and (when Live is set) coalesced
// filesystem events are serviced between them. Run returns CodeNotFound when the
// engine says its scope is gone, and CodeInternal when one of its own goroutines
// panicked.
func (w *Watcher) Run(ctx context.Context) error {
	// The goroutines run on this context, so they end with Run however Run ends.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.haltMu.Lock()
	w.halted, w.cancel = nil, cancel
	w.haltMu.Unlock()

	roots, err := w.engine.Roots(ctx)
	if err != nil {
		return err
	}
	w.setRoots(roots)
	if len(roots) == 0 {
		w.log.Info("watch: no library roots yet; waiting for one to be added")
	}
	w.startOwed, w.analyzeOwed = make(map[Root]bool, len(roots)), false
	for _, r := range roots {
		w.startOwed[r] = true
	}
	w.wake() // with no roots to catch up, the start's sync is due at once
	// Live events are debounced per root and their folder rescans sent here (reqs), so
	// every rescan runs on this one loop: two at once would conflict on the shared
	// filesystem-mutator lease. With them a root's catch-up waits for its arm (the
	// unit owes it), since a rescan before the arm leaves a gap no event covers.
	if w.live == nil {
		for _, r := range roots {
			w.owe(r, triggerInitial)
		}
	} else {
		w.live.start(ctx)
		w.live.follow(roots)
	}
	w.spawn("roots", func() { w.followRoots(ctx) })

	interval := time.NewTicker(w.opts.Interval)
	defer interval.Stop()
	var fullC <-chan time.Time
	if w.opts.FullRescanInterval > 0 {
		full := time.NewTicker(w.opts.FullRescanInterval)
		defer full.Stop()
		fullC = full.C
	}

	// Source sync waits for every start root's catch-up, or the first scheduled tick.
	synced := false
	for {
		select {
		case <-ctx.Done():
			return w.stopped()
		case <-interval.C:
			w.refreshRoots(ctx, false)
			w.rescanAll(ctx, false, "scheduled")
			synced = true
		case <-fullC:
			w.log.Info("watch: full-content rescan")
			w.refreshRoots(ctx, false)
			w.rescanAll(ctx, true, "full")
			synced = true
		case r := <-w.reqs:
			w.rescanOne(ctx, r)
		case <-w.kick:
			if w.rescanOwed(ctx) {
				w.analyze(ctx, w.analyzeOwed)
				if !synced && w.startCaughtUp() {
					w.syncSources(ctx)
					synced = true
				}
			}
		}
	}
}

// spawn starts fn on a goroutine of its own under guard.
func (w *Watcher) spawn(name string, fn func()) { go w.guard(name, fn)() }

// guard wraps fn so that a panic in it is logged with its stack and ends Run with
// CodeInternal, rather than taking the process down from a goroutine no host's recover
// can reach.
func (w *Watcher) guard(name string, fn func()) func() {
	return func() {
		defer func() {
			if p := recover(); p != nil {
				w.log.Error("watch: panic", "in", name, "panic", p, "stack", string(debug.Stack()))
				w.halt(waxerr.New(waxerr.CodeInternal, "watch."+name, fmt.Sprintf("panic: %v", p)))
			}
		}()
		fn()
	}
}

// halt ends Run with err, or with the error that ended it first.
func (w *Watcher) halt(err error) {
	w.haltMu.Lock()
	if w.halted == nil {
		w.halted = err
	}
	cancel := w.cancel
	w.haltMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// stopped is Run's answer once its context ended: the error the watcher stopped itself
// with, else a clean stop.
func (w *Watcher) stopped() error {
	w.haltMu.Lock()
	defer w.haltMu.Unlock()
	if w.halted != nil {
		return w.halted
	}
	return waxerr.New(waxerr.CodeCanceled, "watch.Run", "watch canceled")
}

// followRoots reads the roots again every RootInterval, and at once when Refresh asks,
// and hands every read to the live layer, whose tick it is. It runs beside the rescans,
// so a root that joins is followed without waiting for one to finish.
func (w *Watcher) followRoots(ctx context.Context) {
	tick := time.NewTicker(w.opts.RootInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-w.nudge:
		}
		w.refreshRoots(ctx, true)
	}
}

// refreshRoots reads the roots from the engine and swaps them in, owing each root new to
// the set its catch-up rescan (its live unit owes it, with Live). The live layer follows
// the set when always says so or it changed. A read that fails keeps the current set; a
// scope that is gone, a watcher given one library since removed, ends Run.
func (w *Watcher) refreshRoots(ctx context.Context, always bool) {
	w.refreshMu.Lock()
	defer w.refreshMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	roots, err := w.engine.Roots(ctx)
	switch {
	case waxerr.Is(err, waxerr.CodeNotFound):
		w.log.Warn("watch: the watched library is gone; stopping", "err", err)
		w.halt(err)
		return
	case err != nil:
		if ctx.Err() == nil {
			w.log.Warn("watch: roots unreadable, keeping the current set", "err", err)
		}
		return
	}
	old := w.setRoots(roots)
	changed := len(roots) != len(old)
	for _, r := range roots {
		if !slices.Contains(old, r) {
			changed = true
			w.log.Info("watch: following a root", "library", r.LibraryPID, "root", r.Path)
			if w.live == nil {
				w.owe(r, triggerFollow)
			}
		}
	}
	if len(roots) == 0 && len(old) > 0 {
		w.log.Info("watch: no library roots left; waiting for one to be added")
	}
	if w.live != nil && (always || changed) {
		w.live.follow(roots)
	}
}

// setRoots swaps in a new root set and returns the one it replaced.
func (w *Watcher) setRoots(roots []Root) []Root {
	w.rootsMu.Lock()
	defer w.rootsMu.Unlock()
	old := w.roots
	w.roots = roots
	return old
}

// rootSet returns a copy of the current roots, for a caller that iterates them off the
// lock.
func (w *Watcher) rootSet() []Root {
	w.rootsMu.RLock()
	defer w.rootsMu.RUnlock()
	return slices.Clone(w.roots)
}

// owe marks root as owed a whole rescan for trigger and wakes the main loop, never
// blocking. A root owed already is rescanned once, for the stronger trigger.
func (w *Watcher) owe(root Root, trigger string) {
	w.owedMu.Lock()
	if have, ok := w.owed[root]; !ok {
		if w.owed == nil {
			w.owed = map[Root]string{}
		}
		w.owed[root] = trigger
		w.owedOrder = append(w.owedOrder, root)
	} else if rank(trigger) > rank(have) {
		w.owed[root] = trigger
	}
	w.owedMu.Unlock()
	w.wake()
}

func (w *Watcher) wake() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// takeOwed takes root out of the owed set, returning what it was owed for, if anything.
func (w *Watcher) takeOwed(root Root) (string, bool) {
	w.owedMu.Lock()
	defer w.owedMu.Unlock()
	trigger, ok := w.owed[root]
	if ok {
		delete(w.owed, root)
		w.owedOrder = slices.DeleteFunc(w.owedOrder, func(r Root) bool { return r == root })
	}
	return trigger, ok
}

// rescanOwed rescans the root owed longest, whole, and reports whether none is owed now.
// One root a kick, so a live rescan or a tick waits for one root's rescan, not every
// owed root's. A root that left the set since is passed over. The analyze pass waits for
// the owed set to drain, so roots caught up together are measured in one pass.
func (w *Watcher) rescanOwed(ctx context.Context) (drained bool) {
	w.owedMu.Lock()
	var root Root
	found := len(w.owedOrder) > 0
	if found {
		root = w.owedOrder[0]
	}
	w.owedMu.Unlock()
	if found {
		if trigger, ok := w.takeOwed(root); ok && slices.Contains(w.rootSet(), root) {
			changed, _ := w.rescan(ctx, root.LibraryPID, "", false)
			w.analyzeOwed = w.analyzeOwed || changed
			w.notify(trigger, changed)
		}
		delete(w.startOwed, root)
	}
	w.owedMu.Lock()
	more := len(w.owedOrder) > 0
	w.owedMu.Unlock()
	if more {
		w.wake()
	}
	return !more
}

// rescanReq is a coalesced live rescan of one directory under a library.
type rescanReq struct {
	libPID  model.PID
	subPath string
}

// rescanAll rescans every root, which is also the rescan any of them was owed, then runs
// analyze if anything changed or a forced pass ran, and source sync.
func (w *Watcher) rescanAll(ctx context.Context, force bool, trigger string) {
	if ctx.Err() != nil {
		return
	}
	changed := false
	for _, r := range w.rootSet() {
		w.takeOwed(r)
		delete(w.startOwed, r)
		c, _ := w.rescan(ctx, r.LibraryPID, "", force)
		changed = changed || c
	}
	w.analyze(ctx, changed || force || w.analyzeOwed)
	w.syncSources(ctx)
	w.notify(trigger, changed)
}

// rescanOne rescans a single directory (a coalesced live event) and runs analyze if
// it changed something.
func (w *Watcher) rescanOne(ctx context.Context, r rescanReq) {
	changed, _ := w.rescan(ctx, r.libPID, r.subPath, false)
	w.analyze(ctx, changed)
	w.notify(triggerLive, changed)
}

// notify delivers a heartbeat to the optional consumer, ignoring a nil callback.
func (w *Watcher) notify(trigger string, changed bool) {
	if w.opts.Notify != nil {
		w.opts.Notify(Activity{Trigger: trigger, Changed: changed})
	}
}

// rescan runs one Engine.Rescan, mapping a busy (held-lease) result to a skip and any
// other error to a warning, so a transient failure never stops the watcher. A rescan that
// stopped early, canceled or failed, reports what it changed before it stopped, so the
// schedulers still run for that.
func (w *Watcher) rescan(ctx context.Context, libPID model.PID, subPath string, force bool) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	changed, err := w.engine.Rescan(ctx, libPID, subPath, force)
	switch {
	case err == nil:
		return changed, nil
	case jobs.IsLeaseHeld(err):
		// Another filesystem mutator (organize/import) holds the shared lease; skip and
		// retry next cycle rather than racing it.
		w.log.Debug("watch: rescan skipped, filesystem mutator busy", "library", libPID, "sub", subPath)
		return false, nil
	case waxerr.Is(err, waxerr.CodeCanceled):
		return changed, err
	default:
		w.log.Warn("watch: rescan error", "library", libPID, "sub", subPath, "err", err)
		return changed, err
	}
}

// analyze runs the analyze pass when a rescan changed something (new or changed files to
// measure). A pass measures the whole catalog, so it is also the one an owed rescan
// waits for.
func (w *Watcher) analyze(ctx context.Context, changed bool) {
	if ctx.Err() != nil || !w.opts.Analyze || !changed {
		return
	}
	w.analyzeOwed = false
	if err := w.engine.Analyze(ctx); err != nil && !waxerr.Is(err, waxerr.CodeCanceled) {
		w.log.Warn("watch: analyze error", "err", err)
	}
}

// startCaughtUp reports whether every root Run started with has had its catch-up rescan,
// passing over those that left the set since.
func (w *Watcher) startCaughtUp() bool {
	if len(w.startOwed) > 0 {
		set := w.rootSet()
		for r := range w.startOwed {
			if !slices.Contains(set, r) {
				delete(w.startOwed, r)
			}
		}
	}
	return len(w.startOwed) == 0
}

// syncSources runs source sync when it is on.
func (w *Watcher) syncSources(ctx context.Context) {
	if ctx.Err() != nil || !w.opts.SyncSources {
		return
	}
	if err := w.engine.SyncSources(ctx); err != nil && !waxerr.Is(err, waxerr.CodeCanceled) {
		w.log.Warn("watch: source sync error", "err", err)
	}
}
