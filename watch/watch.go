// Package watch runs a long-lived watcher that keeps the catalog in sync with the
// filesystem while WaxBin holds the write lock. Scheduled rescans are the
// first-class mechanism: filesystem events are unreliable on the target
// filesystems (WSL2, NFS, SMB, bind mounts) and the incremental fast-path is blind
// to a same-size, mtime-preserving change, so a periodic full-content rescan is the
// backstop. A root's scheduled rescan is due an interval after its last whole scan,
// whoever ran it, and a root out of reach is asked nothing until it is back. An
// optional live layer (fsnotify on Linux, one descriptor a folder over kqueue on macOS
// and the BSDs, one recursive watch per root on Windows) coalesces filesystem events
// into targeted directory rescans on top. Each root has an event source of its own, so
// a root whose mount hangs holds up no other; what the live layer cannot watch is left
// to the scheduled rescans and tried again later.
package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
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
	// Interval is how long after a root's last whole scan, the watcher's or another's
	// (Engine.Scanned), its scheduled fast-path rescan is due. Zero or negative turns the
	// scheduled rescans off.
	Interval time.Duration
	// RootInterval is how often the roots are read from the engine again and the live
	// layer follows them, and how often a root out of reach is looked at again and an ask
	// another filesystem mutator turned away is made again (default 30s, or Interval when
	// that is shorter). Refresh asks for a read at once.
	RootInterval time.Duration
	// FullRescanInterval runs a long-cadence full-content rescan (--force) that
	// re-hashes everything, catching a same-size/mtime-preserved change the fast-path
	// misses. Zero or negative DISABLES it (there is no defaulting here); the CLI
	// supplies the friendly 6h default via its flag, so `--full-interval 0` turns the
	// periodic full rescan off.
	FullRescanInterval time.Duration
	// SyncInterval is how often source sync runs after the start's (default Interval, or
	// 30s when the scheduled rescans are off).
	SyncInterval time.Duration
	// Live enables filesystem events beside the scheduled rescans.
	Live bool
	// MaxWatchDirs caps how many directories the live layer arms with folder
	// watches, every root's together. 0 means unlimited, though the kernel's own limit
	// still applies (an inotify exhaustion is detected and degrades gracefully). A
	// positive value bounds watch consumption on a very large library. The unwatched
	// remainder is left to the scheduled rescans when they are on; the watcher reports
	// Degraded, and the watches are tried again after 1m, 10m, 1h and hourly after. On
	// macOS and the BSDs a watched folder holds one descriptor open, and the walk stops
	// within three quarters of the open-file limit whatever the cap, leaving the catalog
	// the rest.
	// Should the process run out all the same (another part of it, or the whole system,
	// short of them), the watcher closes that root's source and tries again a few times
	// after a wait. Live events there come for a folder, not its files, so a pending rescan
	// waits for the folder's files to stop changing before it runs; a file rewritten in
	// place after that is the scheduled rescan's to find, or the full rescan's with those
	// off. On Windows one watch covers each root whole, so the cap has nothing to count and
	// is ignored.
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
	// its catch-up rescan or was found out of reach, and every SyncInterval after.
	SyncSources bool
	// Notify, when set, is called after each rescan cycle with a short summary, for a
	// CLI heartbeat. It must not block.
	Notify func(Activity)
	// Reach, when set, is told a root's reach when it is first known and each time it
	// changes, one word at a time and in the order they were found. It must not block or
	// wait on the watcher.
	Reach func(Reach)
}

// Trigger is what a rescan is asked for.
type Trigger string

const (
	// TriggerInitial is a root's catch-up as the watcher starts.
	TriggerInitial Trigger = "initial"
	// TriggerFollow is a root's catch-up as it joins the set, comes back in reach after an
	// ask was turned away for it, or is watched again after its live events stopped.
	TriggerFollow Trigger = "follow"
	// TriggerScheduled is a root whose last whole scan is an Interval old.
	TriggerScheduled Trigger = "scheduled"
	// TriggerFull is the full-content rescan, every FullRescanInterval.
	TriggerFull Trigger = "full"
	// TriggerLive is a folder whose events settled, or a root whose events were lost.
	TriggerLive Trigger = "live"
)

// Activity summarizes one rescan cycle for a heartbeat consumer.
type Activity struct {
	Trigger Trigger // what the cycle was for
	Changed bool    // the cycle changed the catalog
}

// Request is one rescan the watcher asks of its engine.
type Request struct {
	LibraryPID model.PID
	SubPath    string // a folder under the root; empty for the whole library
	Force      bool   // read every file in full, past the fast path
	Trigger    Trigger
}

// Outcome is what one rescan did.
type Outcome struct {
	Changed bool // the rescan changed the catalog
	// OutOfReach says why the rescan found the library's root out of reach, nil when it
	// reached it (scan.Result.OutOfReach builds it). A root found standing empty, or not
	// readable, stays out of reach while its folder holds nothing and no whole scan has
	// reached it since, since a stat of it passes all the while.
	OutOfReach error
}

// Reach is a root's reach as the watcher found it.
type Reach struct {
	Root      Root
	Reachable bool
	Err       error // why the root is out of reach; nil when Reachable
}

// rank orders the triggers a root can be owed a rescan for, so one owed twice keeps the
// stronger; none ranks lowest.
func rank(trigger Trigger) int {
	switch trigger {
	case TriggerInitial:
		return 3
	case TriggerFollow:
		return 2
	case "":
		return 0
	}
	return 1
}

// stronger returns the stronger of two triggers, a when they rank alike.
func stronger(a, b Trigger) Trigger {
	if rank(b) > rank(a) {
		return b
	}
	return a
}

func (o *Options) withDefaults() {
	// The scheduled rescans and the full-content rescan are not defaulted: zero or negative
	// turns them off, and the CLI's flags carry their defaults.
	if o.RootInterval <= 0 {
		o.RootInterval = 30 * time.Second
		if o.Interval > 0 {
			o.RootInterval = min(o.RootInterval, o.Interval)
		}
	}
	if o.SyncInterval <= 0 {
		o.SyncInterval = 30 * time.Second
		if o.Interval > 0 {
			o.SyncInterval = o.Interval
		}
	}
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
	// forced (bypassing the fast-path), and says what it changed and whether it reached
	// the root. A held-lease conflict (jobs.IsLeaseHeld) means another filesystem mutator
	// holds the shared lease; the watcher takes that as busy and asks again later.
	Rescan(ctx context.Context, req Request) (Outcome, error)
	// Scanned returns when the library's last whole scan that reached its root ended,
	// the watcher's or another's, zero for none known. It is asked from several
	// goroutines and must not block.
	Scanned(libPID model.PID) time.Time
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
	// nudge holds Refresh's ask and kick a word that a root is owed a whole rescan or
	// the set changed, each one slot, so neither ever blocks its sender.
	nudge chan struct{}
	kick  chan struct{}
	// owed is the roots owed a whole rescan, with the trigger each is owed for, in the
	// order they were first owed.
	owedMu    sync.Mutex
	owed      map[Root]Trigger
	owedOrder []Root
	// startOwed is the roots Run started with whose catch-up has not run, and analyzeOwed
	// that an owed rescan changed the catalog since the last analyze pass. sched is each
	// root's scheduled rescan, and kept and keptDirs the whole and folder asks a busy
	// lease turned away, which the retry makes again. Only the main loop touches them.
	startOwed   map[Root]bool
	analyzeOwed bool
	sched       map[Root]*rootSched
	kept        map[Root]Trigger
	keptDirs    map[Root]map[string]bool
	// reach is each root's reach as last found. The Reach hook is told under reachMu, so
	// the words of two goroutines reach it in the order they were noted, and none after
	// Run returned (ended), which live units can outlive.
	reachMu sync.Mutex
	reach   map[Root]*rootReach
	ended   bool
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
	// rootCheck asks whether a root answers and holds anything; tests swap in a stat they
	// hold.
	rootCheck fsx.RootChecker
	// liveRetry is the wait before each new try at a root's live events, the last
	// repeating where the tries never end, and liveSteady how long a session has to hold
	// for the tries to start over.
	liveRetry  []time.Duration
	liveSteady time.Duration
}

// rootSched is when a root's scheduled rescan is looked at: last is when its last whole
// ask ended (or the root was first seen), and next when it is next looked at.
type rootSched struct {
	last, next time.Time
}

// rootReach is what the watcher knows of a root's reach. away is when the root went out
// of reach (for a scan's word, when its ask began), and held says the scan that found it
// so saw what a stat cannot, which holds it out of reach while its folder holds nothing
// (look); gen counts the scans' words, so a check that began before one says nothing over
// it. missed says an ask was turned away while the root was out of reach, which it is
// owed once back.
type rootReach struct {
	told, reachable bool
	away            time.Time
	held            bool
	gen             uint64
	missed          bool
}

// New builds a watcher over an engine, which says what roots to watch.
func New(engine Engine, opts Options, log *slog.Logger) *Watcher {
	opts.withDefaults()
	if log == nil {
		log = slog.Default()
	}
	w := &Watcher{engine: engine, opts: opts, log: log, openSource: newSource, restartOnOverflow: overflowRestarts,
		nudge: make(chan struct{}, 1), kick: make(chan struct{}, 1), reqs: make(chan rescanReq, 128),
		sched: map[Root]*rootSched{}, kept: map[Root]Trigger{}, keptDirs: map[Root]map[string]bool{}, reach: map[Root]*rootReach{},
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
// scheduled rescans, when on, cover what they miss, so it is never fatal. A root still
// arming does not count.
func (w *Watcher) Degraded() bool { return w.live != nil && w.live.degraded() }

// Run drives the watcher until ctx is canceled, returning a CodeCanceled error on a
// clean shutdown. It reads its roots first, returning the error of a read that fails;
// with none it idles until one appears. Each root gets a catch-up rescan, then a
// scheduled fast-path rescan an Interval after each of its whole scans and the
// full-content rescans, and (when Live is set) coalesced filesystem events are
// serviced between them. A root out of reach is asked nothing until it is back. Run
// returns CodeNotFound when the engine says its scope is gone, and CodeInternal when one
// of its own goroutines panicked.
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
	w.sched, w.kept, w.keptDirs = map[Root]*rootSched{}, map[Root]Trigger{}, map[Root]map[string]bool{}
	w.reachMu.Lock()
	w.reach, w.ended = map[Root]*rootReach{}, false
	w.reachMu.Unlock()
	defer func() {
		w.reachMu.Lock()
		w.ended = true
		w.reachMu.Unlock()
	}()
	w.wake() // with no roots to catch up, the start's sync is due at once
	// Live events are debounced per root and their folder rescans sent here (reqs), so
	// every rescan runs on this one loop: two at once would conflict on the shared
	// filesystem-mutator lease. With them a root's catch-up waits for its arm (the
	// unit owes it), since a rescan before the arm leaves a gap no event covers.
	if w.live == nil {
		for _, r := range roots {
			w.owe(r, TriggerInitial)
		}
	} else {
		w.live.start(ctx)
		w.live.follow(roots)
	}
	w.spawn("roots", func() { w.followRoots(ctx) })

	var fullC, syncC, retryC <-chan time.Time
	if w.opts.FullRescanInterval > 0 {
		full := time.NewTicker(w.opts.FullRescanInterval)
		defer full.Stop()
		fullC = full.C
	}
	var syncTick *time.Ticker
	if w.opts.SyncSources {
		syncTick = time.NewTicker(w.opts.SyncInterval)
		defer syncTick.Stop()
		syncC = syncTick.C
	}
	due := time.NewTimer(time.Hour)
	defer due.Stop()

	// Source sync waits for every start root's catch-up, or its own first tick.
	synced := false
	for {
		dueC := w.armDue(due)
		if retryC == nil && w.retrying() {
			retryC = time.After(w.opts.RootInterval)
		}
		select {
		case <-ctx.Done():
			return w.stopped()
		case <-dueC:
			w.refreshRoots(ctx, false)
			w.rescanDue(ctx)
		case <-fullC:
			w.log.Info("watch: full-content rescan")
			w.refreshRoots(ctx, false)
			w.rescanFull(ctx)
		case <-syncC:
			w.syncSources(ctx)
			synced = true
		case <-retryC:
			retryC = nil
			w.retry(ctx)
		case r := <-w.reqs:
			w.rescanOne(ctx, r)
		case <-w.kick:
			if w.rescanOwed(ctx) {
				w.analyze(ctx, w.analyzeOwed)
				if !synced && w.startCaughtUp() {
					w.syncSources(ctx)
					synced = true
					if syncTick != nil {
						syncTick.Reset(w.opts.SyncInterval)
					}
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
				w.owe(r, TriggerFollow)
			}
		}
	}
	if len(roots) == 0 && len(old) > 0 {
		w.log.Info("watch: no library roots left; waiting for one to be added")
	}
	if changed {
		w.reachMu.Lock()
		for r := range w.reach {
			if !slices.Contains(roots, r) {
				delete(w.reach, r)
			}
		}
		w.reachMu.Unlock()
		w.wake() // the main loop times the new set's scheduled rescans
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
func (w *Watcher) owe(root Root, trigger Trigger) {
	w.owedMu.Lock()
	if have, ok := w.owed[root]; !ok {
		if w.owed == nil {
			w.owed = map[Root]Trigger{}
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
func (w *Watcher) takeOwed(root Root) (Trigger, bool) {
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
		trigger, ok := w.takeOwed(root)
		if ok && slices.Contains(w.rootSet(), root) {
			if out, a, asked := w.whole(ctx, root, trigger, false, trigger); a == askRan {
				w.analyzeOwed = w.analyzeOwed || out.Changed
				w.notify(asked, out.Changed)
			}
		} else {
			delete(w.startOwed, root)
		}
	}
	w.owedMu.Lock()
	more := len(w.owedOrder) > 0
	w.owedMu.Unlock()
	if more {
		w.wake()
	}
	return !more
}

// rescanReq is a coalesced live rescan of one directory under a root.
type rescanReq struct {
	root    Root
	subPath string
}

// askResult is how an ask went: the scan ran (whatever it found), another filesystem
// mutator held the lease, the root was out of reach, or the watch was ending.
type askResult uint8

const (
	askRan askResult = iota
	askBusy
	askRefused
	askStopped
)

// rescanDue asks the scheduled rescan of each root whose last whole scan, the watcher's
// or another's (Engine.Scanned), is an Interval old, then analyzes what the pass changed.
// A root whose ask another mutator turned away is looked at again a RootInterval later,
// when that mutator's own scan may have answered for it.
func (w *Watcher) rescanDue(ctx context.Context) {
	ran, changed := false, false
	for _, r := range w.rootSet() {
		if ctx.Err() != nil {
			return
		}
		s := w.schedOf(r)
		now := time.Now()
		if now.Before(s.next) {
			continue
		}
		if t := w.engine.Scanned(r.LibraryPID); t.After(s.last) {
			s.last = t
		}
		if now.Sub(s.last) < w.opts.Interval {
			s.next = s.last.Add(w.opts.Interval)
			continue
		}
		owed, _ := w.takeOwed(r)
		out, a, asked := w.whole(ctx, r, TriggerScheduled, false, owed)
		switch {
		case a == askRan && asked == TriggerScheduled:
			ran, changed = true, changed || out.Changed
		case a == askRan:
			w.analyzeOwed = w.analyzeOwed || out.Changed
			w.notify(asked, out.Changed)
		case a == askBusy:
			s.next = time.Now().Add(w.opts.RootInterval)
		}
	}
	w.analyze(ctx, changed || w.analyzeOwed)
	if ran {
		w.notify(TriggerScheduled, changed)
	}
}

// rescanFull asks a forced rescan of every root, which is also the rescan any of them was
// owed, then runs analyze.
func (w *Watcher) rescanFull(ctx context.Context) {
	forced, ran, changed := false, false, false
	for _, r := range w.rootSet() {
		if ctx.Err() != nil {
			return
		}
		owed, _ := w.takeOwed(r)
		out, a, asked := w.whole(ctx, r, TriggerFull, true, owed)
		switch {
		case a != askRan:
			continue
		case asked == TriggerFull:
			ran, changed = true, changed || out.Changed
		default:
			w.notify(asked, out.Changed)
		}
		forced = true
	}
	if ran {
		w.notify(TriggerFull, changed)
	}
	w.analyze(ctx, forced || w.analyzeOwed)
}

// whole asks a whole rescan of root for trigger once a look finds it in reach; owed is
// what the root was owed, which the caller took and the ask answers too. A root out of
// reach is turned away: what it was owed is dropped, it no longer holds up the start's
// sync, and it is owed follow once it is back. The ask carries the strongest of trigger,
// what the root was owed or kept for, and follow for a root the look finds back, and
// returns it. An ask another mutator turned away keeps what the root was owed, and that
// follow, for the retry. Every ask that ran stamps the root, whatever it was for, so its
// next scheduled rescan is an Interval after it.
func (w *Watcher) whole(ctx context.Context, root Root, trigger Trigger, force bool, owed Trigger) (Outcome, askResult, Trigger) {
	back, err := w.look(ctx, root)
	switch {
	case ctx.Err() != nil:
		return Outcome{}, askStopped, trigger
	case err != nil:
		w.refuse(root)
		delete(w.startOwed, root)
		w.schedOf(root).next = time.Now().Add(w.opts.Interval)
		return Outcome{}, askRefused, trigger
	case back:
		trigger = stronger(trigger, TriggerFollow)
	}
	trigger = stronger(stronger(trigger, owed), w.kept[root])
	out, a := w.ask(ctx, root, Request{LibraryPID: root.LibraryPID, Force: force, Trigger: trigger})
	switch a {
	case askBusy:
		if back {
			owed = stronger(owed, TriggerFollow)
		}
		if owed != "" {
			w.keep(root, owed)
		}
	case askRan:
		s := w.schedOf(root)
		s.last = time.Now()
		s.next = s.last.Add(w.opts.Interval)
		delete(w.startOwed, root)
		delete(w.kept, root)
		delete(w.keptDirs, root)
	}
	return out, a, trigger
}

// rescanOne rescans a single directory (a coalesced live event) and runs analyze if
// it changed something. A root out of reach is asked nothing, and caught up whole once
// it is back; an ask another mutator turned away is kept for the retry.
func (w *Watcher) rescanOne(ctx context.Context, r rescanReq) {
	if !slices.Contains(w.rootSet(), r.root) {
		return
	}
	if !w.inReach(r.root) {
		w.refuse(r.root)
		return
	}
	out, a := w.ask(ctx, r.root, Request{LibraryPID: r.root.LibraryPID, SubPath: r.subPath, Trigger: TriggerLive})
	switch a {
	case askBusy:
		w.keepDir(r)
	case askRan:
		w.analyze(ctx, out.Changed)
		w.notify(TriggerLive, out.Changed)
	}
}

// notify delivers a heartbeat to the optional consumer, ignoring a nil callback.
func (w *Watcher) notify(trigger Trigger, changed bool) {
	if w.opts.Notify != nil {
		w.opts.Notify(Activity{Trigger: trigger, Changed: changed})
	}
}

// ask runs one Engine.Rescan and notes the reach its scan found. A busy lease, another
// filesystem mutator's, comes back as busy, and any other error is a warning, so a
// transient failure never stops the watcher. A rescan that stopped early, canceled or
// failed, still says what it changed before it stopped, so the schedulers still run for
// that.
func (w *Watcher) ask(ctx context.Context, root Root, req Request) (Outcome, askResult) {
	if ctx.Err() != nil {
		return Outcome{}, askStopped
	}
	begun := time.Now()
	out, err := w.engine.Rescan(ctx, req)
	switch {
	case err == nil:
		// A folder's rescan that finds the root back owes it what it missed; a whole one has
		// just read it.
		if w.noteReach(root, reachWord{err: out.OutOfReach, scan: true, at: begun}) && req.SubPath != "" {
			w.owe(root, TriggerFollow)
		}
	case jobs.IsLeaseHeld(err):
		// Another filesystem mutator (organize/import) holds the shared lease; ask again
		// later rather than racing it.
		w.log.Debug("watch: rescan skipped, filesystem mutator busy", "library", req.LibraryPID, "sub", req.SubPath)
		return Outcome{}, askBusy
	case ctx.Err() != nil:
		return out, askStopped
	case !waxerr.Is(err, waxerr.CodeCanceled):
		w.log.Warn("watch: rescan error", "library", req.LibraryPID, "sub", req.SubPath, "err", err)
	}
	return out, askRan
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

// schedOf returns root's scheduled rescan, stamping a root seen for the first time.
func (w *Watcher) schedOf(root Root) *rootSched {
	s := w.sched[root]
	if s == nil {
		now := time.Now()
		s = &rootSched{last: now, next: now.Add(w.opts.Interval)}
		w.sched[root] = s
	}
	return s
}

// armDue sets due for the earliest look at a root's scheduled rescan and returns its
// channel, nil with the scheduled rescans off or no root. What the main loop keeps for a
// root that left the set goes with it.
func (w *Watcher) armDue(due *time.Timer) <-chan time.Time {
	set := w.rootSet()
	for r := range w.sched {
		if !slices.Contains(set, r) {
			delete(w.sched, r)
		}
	}
	for r := range w.kept {
		if !slices.Contains(set, r) {
			delete(w.kept, r)
		}
	}
	for r := range w.keptDirs {
		if !slices.Contains(set, r) {
			delete(w.keptDirs, r)
		}
	}
	if w.opts.Interval <= 0 || len(set) == 0 {
		due.Stop()
		return nil
	}
	var at time.Time
	for i, r := range set {
		if s := w.schedOf(r); i == 0 || s.next.Before(at) {
			at = s.next
		}
	}
	due.Reset(time.Until(at))
	return due.C
}

// keep holds a whole ask a busy lease turned away for the retry, as the stronger of what
// the root is kept for already.
func (w *Watcher) keep(root Root, trigger Trigger) {
	w.kept[root] = stronger(w.kept[root], trigger)
}

// maxKeptDirs is the most folder asks of one root a busy lease can leave for the retry;
// past it the root is kept whole.
const maxKeptDirs = 128

// keepDir holds a folder ask a busy lease turned away for the retry, once.
func (w *Watcher) keepDir(r rescanReq) {
	dirs := w.keptDirs[r.root]
	if dirs == nil {
		dirs = map[string]bool{}
		w.keptDirs[r.root] = dirs
	}
	dirs[r.subPath] = true
	if len(dirs) > maxKeptDirs {
		delete(w.keptDirs, r.root)
		w.keep(r.root, TriggerLive)
	}
}

// retrying says the retry has something to do: an ask a busy lease turned away, or a
// root out of reach that no live session looks at.
func (w *Watcher) retrying() bool {
	return len(w.kept) > 0 || len(w.keptDirs) > 0 || len(w.heldRoots()) > 0
}

// retry looks again at the roots out of reach that no live session looks at, each on a
// goroutine of its own that the main loop does not wait for, since a root whose server
// stopped answering takes its whole check bound; a root back is owed what it missed. Then
// it makes again the asks a busy lease turned away.
func (w *Watcher) retry(ctx context.Context) {
	for _, r := range w.heldRoots() {
		w.spawn("reach", func() {
			if back, _ := w.look(ctx, r); back {
				w.owe(r, TriggerFollow)
			}
		})
	}
	for r, trigger := range w.kept {
		w.owe(r, trigger)
	}
	clear(w.kept)
	dirs := w.keptDirs
	w.keptDirs = map[Root]map[string]bool{}
	for root, set := range dirs {
		for _, dir := range slices.Sorted(maps.Keys(set)) {
			w.rescanOne(ctx, rescanReq{root: root, subPath: dir})
		}
	}
}

// heldRoots returns the roots of the set found out of reach that no live session looks
// at on its ticks.
func (w *Watcher) heldRoots() []Root {
	set := w.rootSet()
	var held []Root
	w.reachMu.Lock()
	for _, r := range set {
		if st := w.reach[r]; st != nil && st.told && !st.reachable {
			held = append(held, r)
		}
	}
	w.reachMu.Unlock()
	if w.live != nil {
		held = slices.DeleteFunc(held, w.live.serving)
	}
	return held
}

// reachWord is one finding of a root's reach: a check's, or a scan's (scan), which began
// at at. gen is the count of scans' words a check saw as it began, and answered says a
// whole scan reached the root since it went out of reach, answering what it missed.
type reachWord struct {
	err      error
	scan     bool
	at       time.Time
	gen      uint64
	answered bool
}

// look checks root, bounded, and notes what it found, reporting whether the root came
// back in reach with an ask turned away while it was not, which no whole scan has
// answered since it went (Engine.Scanned). A root a scan found standing empty, or not
// readable, stays out of reach while its folder holds nothing and no such scan reached
// it: an empty mount point passes a stat. A check the watch's end cut off says nothing.
func (w *Watcher) look(ctx context.Context, root Root) (back bool, err error) {
	w.reachMu.Lock()
	var gen uint64
	var away time.Time
	held := false
	if st := w.reach[root]; st != nil {
		gen, held = st.gen, st.held
		if st.told && !st.reachable {
			away = st.away
		}
	}
	w.reachMu.Unlock()
	err = w.rootCheck.Check(ctx, root.Path)
	answered := !away.IsZero() && w.engine.Scanned(root.LibraryPID).After(away)
	if err == nil && held && !answered {
		err = w.rootCheck.Holds(ctx, root.Path)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return w.noteReach(root, reachWord{err: err, gen: gen, answered: answered}), err
}

// noteReach notes a finding of root's reach and tells the Reach hook, under the lock so
// two goroutines' words keep their order, when the reach is first known or changed. A
// scan's word outranks a check that began before it. A scan that found the root out of
// reach for a reason a stat cannot see holds it so (look). It reports whether the root
// came back in reach with an ask turned away while it was not, which it is owed.
func (w *Watcher) noteReach(root Root, word reachWord) (back bool) {
	w.reachMu.Lock()
	defer w.reachMu.Unlock()
	if w.ended || !slices.Contains(w.rootSet(), root) {
		return false // a watch that ended, or a root that left the set
	}
	st := w.reach[root]
	if st == nil {
		st = &rootReach{}
		w.reach[root] = st
	}
	switch {
	case word.scan:
		st.gen++
		st.held = word.err != nil && !errors.Is(word.err, fs.ErrNotExist) && !errors.Is(word.err, fsx.ErrUnverified)
		if word.err != nil {
			st.missed = true
		}
	case word.gen != st.gen:
		return false
	case word.err == nil:
		st.held = false
	}
	reachable := word.err == nil
	if st.told && st.reachable == reachable {
		return false
	}
	away := st.told && !st.reachable
	st.told, st.reachable = true, reachable
	if reachable {
		back, st.missed, st.away = away && st.missed && !word.answered, false, time.Time{}
		if away {
			w.log.Info("watch: library root is reachable again", "root", root.Path)
		}
	} else {
		st.away = word.at
		if st.away.IsZero() {
			st.away = time.Now()
		}
		level := slog.LevelWarn
		if word.scan {
			level = slog.LevelInfo // the scan warned of it already
		}
		w.log.Log(context.Background(), level, "watch: library root is not reachable; it is caught up once it is back", "root", root.Path, "err", word.err)
	}
	if w.opts.Reach != nil {
		w.opts.Reach(Reach{Root: root, Reachable: reachable, Err: word.err})
	}
	return back
}

// refuse notes that an ask was turned away for root, out of reach, so it is owed a
// catch-up once back.
func (w *Watcher) refuse(root Root) {
	w.reachMu.Lock()
	defer w.reachMu.Unlock()
	if st := w.reach[root]; st != nil {
		st.missed = true
	}
}

// inReach reports whether root was in reach as last found, or is not known yet.
func (w *Watcher) inReach(root Root) bool {
	w.reachMu.Lock()
	defer w.reachMu.Unlock()
	st := w.reach[root]
	return st == nil || !st.told || st.reachable
}
