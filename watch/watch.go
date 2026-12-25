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
	"fmt"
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
	// another filesystem mutator turned away, or the store failed, is made again (default
	// 30s, or Interval when that is shorter). Refresh asks for a read at once.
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
	// Reach, when set, is told a root's reach when it is first known and each time it, or
	// the reason a root is out of reach, changes, one word at a time and in the order they
	// were found. It runs on the goroutine that found the word, a caller of Report's among
	// them, so it must not block, wait on the watcher, call Report or take a lock held
	// around such a call.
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
	Trigger Trigger // what the cycle was for, the strongest of it (Request.Trigger)
	Changed bool    // the cycle changed the catalog
}

// Request is one rescan the watcher asks of its engine.
type Request struct {
	LibraryPID model.PID
	SubPath    string // a folder under the root; empty for the whole library
	Force      bool   // read every file in full, past the fast path
	// Triggers is everything the rescan is asked for, strongest first (initial, follow,
	// full, scheduled, live), and Trigger the first of them. A catch-up a busy lease put off
	// is asked again beside what came since: {initial, live} is a start's catch-up of a root
	// whose files changed after it was first asked.
	Trigger  Trigger
	Triggers []Trigger
}

// Outcome is what one rescan did.
type Outcome struct {
	Changed bool // the rescan changed the catalog
	// Skipped says the engine ran no scan, one of its own covering everything
	// Request.Triggers names (Engine.Rescan). The ask counts as answered, and the rest of
	// the outcome says nothing.
	Skipped bool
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
	// Reason and Err say why the root is out of reach, Err in words; both are empty when
	// Reachable.
	Reason model.RootReason
	Err    error
}

// triggerOrder is every trigger, the strongest first.
var triggerOrder = [...]Trigger{TriggerInitial, TriggerFollow, TriggerFull, TriggerScheduled, TriggerLive}

// triggers is a set of triggers, a bit each in triggerOrder's order.
type triggers uint8

func setOf(asks ...Trigger) triggers {
	var set triggers
	for i, t := range triggerOrder {
		if slices.Contains(asks, t) {
			set |= 1 << i
		}
	}
	return set
}

// list is the set's triggers, the strongest first.
func (s triggers) list() []Trigger {
	var out []Trigger
	for i, t := range triggerOrder {
		if s&(1<<i) != 0 {
			out = append(out, t)
		}
	}
	return out
}

func (s triggers) has(t Trigger) bool { return s&setOf(t) != 0 }

// strongest is the set's strongest trigger, "" for an empty set.
func (s triggers) strongest() Trigger {
	if s == 0 {
		return ""
	}
	return s.list()[0]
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
	// holds the shared lease; the watcher takes that as busy and asks again later. One the
	// store or the disk failed (waxerr.CodeIO) is asked again later too, and one that ended
	// early otherwise, canceled on request, say, is not.
	//
	// An engine whose own scan covers everything req.Triggers names may run none and answer
	// Outcome.Skipped, which answers the ask. That scan should begin after the ask: what
	// changed before the ask in a folder an earlier scan had read already is found by
	// neither. What it finds of the root is the engine's to Report. The folders a busy
	// lease put off are not among a whole ask's Triggers, and are asked for all the same.
	Rescan(ctx context.Context, req Request) (Outcome, error)
	// Scanned returns when the library's last whole scan that reached its root, the
	// watcher's or another's, began and ended, zero for none known. It is asked from
	// several goroutines and must not block.
	Scanned(libPID model.PID) (began, ended time.Time)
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
	// owed is the roots owed a whole rescan, with what each is owed for, in the order they
	// were first owed.
	owedMu    sync.Mutex
	owed      map[Root]triggers
	owedOrder []Root
	// startOwed is the roots Run started with whose catch-up has not run, and analyzeOwed
	// that an owed rescan changed the catalog since the last analyze pass. sched is each
	// root's scheduled rescan, and kept and keptDirs the whole and folder asks a busy
	// lease turned away or the store failed, which the retry makes again. Only the main
	// loop touches them.
	startOwed   map[Root]bool
	analyzeOwed bool
	sched       map[Root]*rootSched
	kept        map[Root]triggers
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
// scan ended, the watcher's or another's (or the root was first seen), and next when it is
// next looked at.
type rootSched struct {
	last, next time.Time
}

// rootReach is what the watcher knows of a root's reach. told says its reach is known, and
// reason why it is out of reach, "" while it is not. held is when the scan began that found
// it out of reach for what a stat cannot see, which keeps it so while its folder holds
// nothing (look), zero for none. missed is when an ask was last turned away while it was
// out of reach, zero for none: a whole scan begun since answers that, and the root is owed
// it once back otherwise. gen counts the scans' words, so a check that began before one
// says nothing over it.
type rootReach struct {
	told         bool
	reason       model.RootReason
	held, missed time.Time
	gen          uint64
}

// New builds a watcher over an engine, which says what roots to watch.
func New(engine Engine, opts Options, log *slog.Logger) *Watcher {
	opts.withDefaults()
	if log == nil {
		log = slog.Default()
	}
	w := &Watcher{engine: engine, opts: opts, log: log, openSource: newSource, restartOnOverflow: overflowRestarts,
		nudge: make(chan struct{}, 1), kick: make(chan struct{}, 1), reqs: make(chan rescanReq, 128),
		owed: map[Root]triggers{}, sched: map[Root]*rootSched{}, kept: map[Root]triggers{}, keptDirs: map[Root]map[string]bool{}, reach: map[Root]*rootReach{},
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

// Report tells the watcher whether a scan it did not ask for, such as a host's own, reached
// root: subPath is the folder it read, "" for the whole library, outOfReach why it found the
// root out of reach, nil when it reached it, and began when it began. That is taken as an
// ask's answer is: a root out of reach is looked at every RootInterval, and one back is owed
// what it missed that the scan did not read. What the scan changed is the host's to
// analyze. A root the watcher does not hold, as one relocated since it last read its roots,
// is passed over. The Reach hook runs before Report returns, so Report may be called from
// any goroutine but not from inside that hook.
func (w *Watcher) Report(root Root, subPath string, outOfReach error, began time.Time) {
	w.noteScan(root, subPath, outOfReach, began)
	if outOfReach != nil {
		w.wake() // the main loop times the looks at a root out of reach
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
	// Together, so a scan reported meanwhile (Report) is noted in the reach this run keeps.
	w.reachMu.Lock()
	w.setRoots(roots)
	w.reach, w.ended = map[Root]*rootReach{}, false
	w.reachMu.Unlock()
	if len(roots) == 0 {
		w.log.Info("watch: no library roots yet; waiting for one to be added")
	}
	w.startOwed, w.analyzeOwed = make(map[Root]bool, len(roots)), false
	for _, r := range roots {
		w.startOwed[r] = true
	}
	w.sched, w.kept, w.keptDirs = map[Root]*rootSched{}, map[Root]triggers{}, map[Root]map[string]bool{}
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

// owe marks root as owed a whole rescan for asks, if any, and wakes the main loop, never
// blocking. A root owed already is rescanned once, for everything it is owed.
func (w *Watcher) owe(root Root, asks ...Trigger) {
	set := setOf(asks...)
	if set == 0 {
		return
	}
	w.owedMu.Lock()
	if w.owed[root] == 0 {
		w.owedOrder = append(w.owedOrder, root)
	}
	w.owed[root] |= set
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
func (w *Watcher) takeOwed(root Root) triggers {
	w.owedMu.Lock()
	defer w.owedMu.Unlock()
	owed := w.owed[root]
	if owed != 0 {
		delete(w.owed, root)
		w.owedOrder = slices.DeleteFunc(w.owedOrder, func(r Root) bool { return r == root })
	}
	return owed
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
		owed := w.takeOwed(root)
		if owed != 0 && slices.Contains(w.rootSet(), root) {
			if out, a, asks := w.whole(ctx, root, "", owed); a.ran() {
				w.caughtUp(asks, out)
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

// askResult is how an ask went: the scan ran to its end, whatever it found; it was cut
// short, on request or by what the next try would meet again; the store or the disk failed
// it; a scan of the engine's own covers it; another filesystem mutator held the lease; the
// root was out of reach; or the watch was ending.
type askResult uint8

const (
	askRan askResult = iota
	askCut
	askFailed
	askSkipped
	askBusy
	askRefused
	askStopped
)

// ran reports whether a scan ran, if only in part, so what it changed counts.
func (a askResult) ran() bool { return a <= askFailed }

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
		if _, ended := w.engine.Scanned(r.LibraryPID); ended.After(s.last) {
			s.last = ended
		}
		if now.Sub(s.last) < w.opts.Interval {
			s.next = s.last.Add(w.opts.Interval)
			continue
		}
		out, a, asks := w.whole(ctx, r, TriggerScheduled, w.takeOwed(r))
		switch {
		case a == askBusy:
			s.next = time.Now().Add(w.opts.RootInterval)
		case !a.ran():
		case asks.strongest() == TriggerScheduled:
			ran, changed = true, changed || out.Changed
		default:
			w.caughtUp(asks, out)
		}
	}
	w.analyze(ctx, changed || w.analyzeOwed)
	if ran {
		w.notify(TriggerScheduled, changed)
	}
}

// caughtUp notes a root's owed rescan that ran, for asks: the analyze pass it calls for, as
// a full-content one always does, waits for the owed set to drain.
func (w *Watcher) caughtUp(asks triggers, out Outcome) {
	w.analyzeOwed = w.analyzeOwed || out.Changed || asks.has(TriggerFull)
	w.notify(asks.strongest(), out.Changed)
}

// rescanFull asks a forced rescan of every root, which is also the rescan any of them was
// owed, then runs analyze.
func (w *Watcher) rescanFull(ctx context.Context) {
	forced, ran, changed := false, false, false
	for _, r := range w.rootSet() {
		if ctx.Err() != nil {
			return
		}
		out, a, asks := w.whole(ctx, r, TriggerFull, w.takeOwed(r))
		switch {
		case !a.ran():
			continue
		case asks.strongest() == TriggerFull:
			ran, changed = true, changed || out.Changed
		default:
			w.notify(asks.strongest(), out.Changed)
		}
		forced = true
	}
	if ran {
		w.notify(TriggerFull, changed)
	}
	w.analyze(ctx, forced || w.analyzeOwed)
}

// whole asks a whole rescan of root once a look finds it in reach: for own, the pass's
// trigger ("" for the owed roots' pass), and for owed, what the root was owed, which the
// caller took. A root out of reach is turned away: what it was owed is dropped, it no
// longer holds up the start's sync, and it is owed follow once it is back. The ask names
// own, what the root was owed or kept for, and follow for a root the look finds back, reads
// every file when full is among them, and whole returns them.
//
// An ask another mutator turned away, or the store failed, is kept for the retry, all but
// the scheduled rescan, which comes due again by itself. One that ran to its end answers
// the root's kept folder asks too, which one cut short or skipped leaves to the retry. The
// next scheduled rescan is an Interval after any ask but a busy one.
func (w *Watcher) whole(ctx context.Context, root Root, own Trigger, owed triggers) (Outcome, askResult, triggers) {
	back, err := w.look(ctx, root)
	s := w.schedOf(root)
	switch {
	case ctx.Err() != nil:
		return Outcome{}, askStopped, 0
	case err != nil && w.refuse(root):
		delete(w.startOwed, root)
		s.next = time.Now().Add(w.opts.Interval)
		return Outcome{}, askRefused, 0
	case back:
		owed |= setOf(TriggerFollow)
	}
	asks := owed | w.kept[root] | setOf(own)
	out, a := w.ask(ctx, root, Request{LibraryPID: root.LibraryPID, Force: asks.has(TriggerFull), Trigger: asks.strongest(), Triggers: asks.list()})
	switch a {
	case askRan:
		s.last = time.Now()
		delete(w.startOwed, root)
		delete(w.kept, root)
		delete(w.keptDirs, root)
	case askCut, askSkipped:
		delete(w.startOwed, root)
		delete(w.kept, root)
	case askFailed, askBusy:
		w.keep(root, asks&^setOf(TriggerScheduled))
	}
	if a != askBusy {
		s.next = time.Now().Add(w.opts.Interval)
	}
	return out, a, asks
}

// rescanOne rescans a single directory (a coalesced live event) and runs analyze if
// it changed something. A root out of reach is asked nothing, and caught up whole once
// it is back; an ask another mutator turned away is kept for the retry, and one the store
// failed has the root asked whole then, so many folders are one ask a try.
func (w *Watcher) rescanOne(ctx context.Context, r rescanReq) {
	if !slices.Contains(w.rootSet(), r.root) {
		return
	}
	if !w.inReach(r.root) && w.refuse(r.root) {
		return
	}
	out, a := w.ask(ctx, r.root, Request{LibraryPID: r.root.LibraryPID, SubPath: r.subPath,
		Trigger: TriggerLive, Triggers: []Trigger{TriggerLive}})
	switch a {
	case askBusy:
		w.keepDir(r)
	case askFailed:
		w.keep(r.root, setOf(TriggerLive))
	}
	if a.ran() {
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
	case err == nil && out.Skipped:
		return Outcome{}, askSkipped
	case err == nil:
		w.noteScan(root, req.SubPath, out.OutOfReach, begun)
		return out, askRan
	case jobs.IsLeaseHeld(err):
		// Another filesystem mutator (organize/import) holds the shared lease; ask again
		// later rather than racing it.
		w.log.Debug("watch: rescan skipped, filesystem mutator busy", "library", req.LibraryPID, "sub", req.SubPath)
		return Outcome{}, askBusy
	case ctx.Err() != nil:
		return out, askStopped
	case waxerr.Is(err, waxerr.CodeCanceled):
		return out, askCut
	}
	w.log.Warn("watch: rescan error", "library", req.LibraryPID, "sub", req.SubPath, "err", err)
	if waxerr.Is(err, waxerr.CodeIO) {
		return out, askFailed
	}
	return out, askCut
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

// keep holds asks of root for the retry, beside what it is kept for already.
func (w *Watcher) keep(root Root, asks triggers) {
	if asks != 0 {
		w.kept[root] |= asks
	}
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
		w.keep(r.root, setOf(TriggerLive))
	}
}

// retrying says the retry has something to do: an ask kept for it, or a root out of reach
// that no live session looks at.
func (w *Watcher) retrying() bool {
	return len(w.kept) > 0 || len(w.keptDirs) > 0 || len(w.heldRoots()) > 0
}

// retry looks again at the roots out of reach that no live session looks at, each on a
// goroutine of its own that the main loop does not wait for, since a root whose server
// stopped answering takes its whole check bound; a root back is owed what it missed. Then
// it makes again the asks kept for it.
func (w *Watcher) retry(ctx context.Context) {
	for _, r := range w.heldRoots() {
		w.spawn("reach", func() {
			if back, _ := w.look(ctx, r); back {
				w.owe(r, TriggerFollow)
			}
		})
	}
	for r, asks := range w.kept {
		w.owe(r, asks.list()...)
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
		if st := w.reach[r]; st != nil && st.reason != "" {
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
// at at. gen is the count of scans' words a check saw as it began, and read is when the
// last whole scan known to have reached the root began.
type reachWord struct {
	err  error
	scan bool
	at   time.Time
	gen  uint64
	read time.Time
}

// look checks root, bounded, and notes what it found, reporting whether the root came
// back in reach owed what it missed (noteReach). A root a scan found standing empty, or
// not readable, stays out of reach while its folder holds nothing and no whole scan begun
// since reached it (Engine.Scanned): an empty mount point passes a stat. A check the
// watch's end cut off says nothing.
func (w *Watcher) look(ctx context.Context, root Root) (back bool, err error) {
	w.reachMu.Lock()
	var gen uint64
	var held time.Time
	if st := w.reach[root]; st != nil {
		gen, held = st.gen, st.held
	}
	w.reachMu.Unlock()
	err = w.rootCheck.Check(ctx, root.Path)
	read, _ := w.engine.Scanned(root.LibraryPID)
	if err == nil && !held.IsZero() && !read.After(held) {
		err = w.rootCheck.Holds(ctx, root.Path)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return w.noteReach(root, reachWord{err: err, gen: gen, read: read}), err
}

// noteReach notes a finding of root's reach and tells the Reach hook, under the lock so
// two goroutines' words keep their order, when the reach is first known or it or its
// reason changed; the log says an outage once, whatever its reasons. A scan's word
// outranks a check that began before it. A scan that found the root out of reach for a
// reason a stat cannot see holds it so (look). It reports whether the root came back in
// reach with an ask turned away that no whole scan begun since has answered, which it is
// owed.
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
	reason := fsx.ReasonOf(word.err)
	switch {
	case word.scan:
		st.gen++
		st.held = time.Time{}
		if reason == model.RootEmpty || reason == model.RootUnreadable {
			st.held = word.at
		}
		if reason != "" && word.at.After(st.missed) {
			st.missed = word.at
		}
	case word.gen != st.gen:
		return false
	case reason == "":
		st.held = time.Time{}
	}
	if st.told && st.reason == reason {
		return false
	}
	away := st.reason != ""
	st.told, st.reason = true, reason
	switch {
	case reason == "" && away:
		back, st.missed = !st.missed.IsZero() && !word.read.After(st.missed), time.Time{}
		w.log.Info("watch: library root is reachable again", "root", root.Path)
	case reason != "" && !away:
		level := slog.LevelWarn
		if word.scan {
			level = slog.LevelInfo // the scan warned of it already
		}
		w.log.Log(context.Background(), level, "watch: library root is not reachable; it is caught up once it is back", "root", root.Path, "err", word.err)
	}
	if w.opts.Reach != nil {
		w.opts.Reach(Reach{Root: root, Reachable: reason == "", Reason: reason, Err: word.err})
	}
	return back
}

// noteScan notes what a scan of root, or of subPath in it, that began at began says of its
// reach, and owes a root it finds back what it did not read: a folder's scan read only the
// folder, and a whole one may have passed a folder before what an ask turned away since
// was for.
func (w *Watcher) noteScan(root Root, subPath string, outOfReach error, began time.Time) {
	word := reachWord{err: outOfReach, scan: true, at: began}
	if subPath == "" {
		word.read = began
	}
	if w.noteReach(root, word) {
		w.owe(root, TriggerFollow)
	}
}

// refuse turns an ask away for root, out of reach, so the root is owed a catch-up once
// back. It turns none away, and reports false, when a scan reported meanwhile (Report) has
// put the root in reach since the caller looked.
func (w *Watcher) refuse(root Root) bool {
	w.reachMu.Lock()
	defer w.reachMu.Unlock()
	st := w.reach[root]
	if st == nil || !slices.Contains(w.rootSet(), root) {
		return true // it left the set
	}
	if st.reason == "" {
		return false
	}
	st.missed = time.Now()
	return true
}

// inReach reports whether root was in reach as last found, or is not known yet.
func (w *Watcher) inReach(root Root) bool {
	w.reachMu.Lock()
	defer w.reachMu.Unlock()
	st := w.reach[root]
	return st == nil || st.reason == ""
}
