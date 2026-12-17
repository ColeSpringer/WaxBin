package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/fsnotify/fsnotify"
)

// hint appends the platform's advice for a failed arm (watchHint) to log attributes,
// when it has any. Scheduled rescans still cover the library regardless.
func hint(args ...any) []any {
	if watchHint != "" {
		return append(args, "hint", watchHint)
	}
	return args
}

var watchHint = hintFor(runtime.GOOS)

// hintFor names the usual cause of a failed arm on goos. inotify counts watches against a
// per-user limit, and a kqueue watch spends one of the process's descriptors. The rest
// have no such limit to name: on Windows a root's one watch is not a resource that runs
// out.
func hintFor(goos string) string {
	switch goos {
	case "linux", "android":
		return "on Linux, raise fs.inotify.max_user_watches (sysctl) if this is watch exhaustion"
	case "darwin", "ios", "dragonfly", "freebsd", "netbsd", "openbsd":
		return "each watched folder holds a descriptor open here and live watching takes at most three quarters of the open-file limit: raise the hard ulimit -n and kern.maxfilesperproc to watch more folders, and kern.maxfiles where the whole system ran out"
	}
	return ""
}

// descriptorsSpent reports the failure of a source that holds a descriptor per watch
// once the process, or the system, has none left.
func descriptorsSpent(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}

// descriptorBudget is the cap on watched folders where each holds a descriptor open: the
// cap asked for (0 for none) within three quarters of the open-file limit, which leaves
// the catalog the rest. A limit of 0 is one that could not be read.
func descriptorBudget(limit uint64, asked int) int {
	if limit == 0 {
		return asked
	}
	budget := max(min(limit/4*3, math.MaxInt), 1)
	if asked > 0 && uint64(asked) < budget {
		return asked
	}
	return int(budget)
}

// liveEventBuffer bounds the internal queue between the read loop and the event
// worker. It is generous so a burst (an album drop, a big move) is absorbed without
// the reader ever blocking on the worker's os.Stat / tree walk; on overflow the reader
// falls back to scheduling the directory directly rather than stalling.
const liveEventBuffer = 4096

// underRoot reports whether path is within root, using the single shared
// containment helper so the watcher matches scan/organize/config exactly.
func underRoot(root, path string) bool { return pathx.UnderRoot(root, path) }

// sourceConfig is what one root's event source is opened with: the root, the spawner its
// goroutines start under (nil starts them plainly), so a panic on one ends Run and not
// the process, and the host's Options.Ignore.
type sourceConfig struct {
	root   string
	spawn  func(name string, fn func())
	ignore func(path string) bool
}

// passOver reports whether the entry named name at path is one the live events pass over:
// the library trash, the litter a system leaves or a folder it keeps (fsx.PassedOver), or
// what ignore names.
func passOver(name, path string, ignore func(string) bool) bool {
	return model.IsTrashName(name) || fsx.PassedOver(name) || (ignore != nil && ignore(path))
}

// ignored reports whether path, at or below root, is passed over or lies below what is.
// Each part between root and path is asked, never root itself, as model.InTrash asks.
func ignored(root, path string, ignore func(string) bool) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return false
	}
	at := root
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		at = filepath.Join(at, part)
		if passOver(part, at, ignore) {
			return true
		}
	}
	return false
}

// liveLayer runs the live events of every root, a unit a root, each with its own source,
// read loop and worker. fsnotify holds its watcher's lock across inotify_add_watch, which
// waits on a mount that hangs, and its reader takes that lock for every event, so roots
// sharing a source would share one root's stall.
type liveLayer struct {
	w      *Watcher
	budget *watchBudget
	mu     sync.Mutex
	ctx    context.Context
	units  map[Root]*liveRoot
	// started says the set Run started with was followed, so a unit made since is for a
	// root that joined later.
	started bool
}

func newLiveLayer(w *Watcher) *liveLayer {
	return &liveLayer{w: w, budget: &watchBudget{max: watchCap(w.opts.MaxWatchDirs)}, units: map[Root]*liveRoot{}}
}

// start readies the layer for a run on ctx, whose end stops every unit.
func (l *liveLayer) start(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ctx, l.units, l.started = ctx, map[Root]*liveRoot{}, false
}

// follow starts a unit for each root of set without one, stops the unit of each root set
// no longer names, and ticks the rest. It touches no disk and waits on no unit, so the
// roots goroutine is never held up by a mount: a unit stopped mid-arm finishes alone.
func (l *liveLayer) follow(set []Root) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for r, u := range l.units {
		if !slices.Contains(set, r) {
			u.cancel()
			delete(l.units, r)
		}
	}
	for _, r := range set {
		if u := l.units[r]; u != nil {
			u.nudge()
			continue
		}
		ctx, cancel := context.WithCancel(l.ctx)
		u := l.newUnit(r, cancel)
		if !l.started {
			u.first = TriggerInitial
		}
		l.units[r] = u
		l.w.spawn("live root", func() { u.run(ctx) })
	}
	l.started = true
}

func (l *liveLayer) newUnit(r Root, cancel context.CancelFunc) *liveRoot {
	return &liveRoot{l: l, root: r, path: filepath.Clean(r.Path), first: TriggerFollow, cancel: cancel, tick: make(chan struct{}, 1)}
}

// serving reports whether a session serves r, whose ticks look at its reach.
func (l *liveLayer) serving(r Root) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.units[r]
	return u != nil && u.session.Load() != nil
}

// degraded reports whether some unit does not cover its root whole.
func (l *liveLayer) degraded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, u := range l.units {
		if u.degraded() {
			return true
		}
	}
	return false
}

// liveRoot is one root's live events. A session is one source serving the root, and a
// session that ran the process out of descriptors is tried again on a new source.
type liveRoot struct {
	l      *liveLayer
	root   Root
	path   string // root.Path, cleaned
	cancel context.CancelFunc
	tick   chan struct{}
	// first is what the root's catch-up rescan is owed for, and caughtUp that it was owed.
	first    Trigger
	caughtUp atomic.Bool
	// session is the watch serving the root now, nil while none does; begun says the
	// root's first arm ended, and partial that the session's watches do not cover the
	// root whole. Degraded reads them without the session's lock.
	session atomic.Pointer[liveWatch]
	begun   atomic.Bool
	partial atomic.Bool
}

// nudge hands the unit a tick, unless one waits already.
func (u *liveRoot) nudge() {
	select {
	case u.tick <- struct{}{}:
	default:
	}
}

// degraded reports whether the root's first arm ended and no session serves it now, or
// the one that does covers it in part.
func (u *liveRoot) degraded() bool {
	return u.begun.Load() && (u.session.Load() == nil || u.partial.Load())
}

// catchUp owes the root its catch-up rescan, once: after its first arm ended, whatever it
// armed, or once no source serves it. An arm that hangs owes nothing, since the rescan
// would hang on the same mount.
func (u *liveRoot) catchUp() {
	if u.caughtUp.CompareAndSwap(false, true) {
		u.l.w.owe(u.root, u.first)
	}
}

// maxTops is the most folders armed again on one tick that are rescanned each; past it
// the root is rescanned whole once.
const maxTops = 64

// armedAgain asks for the rescans an arm outside a folder's own Create calls for, since
// what changed while a folder was unwatched raised no event: the root whole when the
// root itself was armed again or more than maxTops folders were, else each folder.
func (u *liveRoot) armedAgain(deb *debouncer, got rearms) {
	switch {
	case got.root || slices.Contains(got.tops, u.path):
		u.l.w.owe(u.root, TriggerFollow)
	case len(got.tops) > maxTops:
		u.l.w.owe(u.root, TriggerLive)
	default:
		for _, top := range got.tops {
			deb.schedule(top)
		}
	}
}

// ending is why a session ended.
type ending uint8

const (
	endStopped  ending = iota // the unit's context ended
	endSpent                  // the source ran the process out of descriptors
	endOverflow               // events were lost, so nothing it holds can be trusted
	endRestart                // its coverage was lost, its source ended, or its root moved
)

// run serves the root's events, session after session, each coalescing an event to its
// folder and issuing a debounced rescan of that folder. Coalescing to the folder rather
// than resolving a sidecar to its item handles a fresh album drop, where cover.jpg and
// track01.lrc events can arrive before track01.mp3 is cataloged: a folder rescan picks
// up whatever landed.
//
// A session whose source is gone or whose coverage was lost is closed and a new one
// opened at once; one that ends so again inside liveSteady waits on the retry delays
// first, as an open that fails does, and neither gives up. A session that lost events
// ends only once the overflows have stopped (serve), so the next opens at once. A session
// that ran the process out of descriptors is tried again a few times only: a library
// that needs more than the process may hold fails each try the same way, taking the
// process to its limit again.
func (u *liveRoot) run(ctx context.Context) {
	w := u.l.w
	var trigger Trigger // what the next session owes the root once it arms it
	spent, restarts, opens := 0, 0, 0
	unopened := false
	for {
		src, err := w.openSource(sourceConfig{root: u.path, spawn: w.spawn, ignore: w.opts.Ignore})
		if err != nil {
			u.begun.Store(true)
			u.catchUp()
			if !unopened {
				// What a restart owes cannot wait for an arm that may be long in coming,
				// and the session that opens at last owes the root after its arm.
				if trigger != "" {
					w.owe(u.root, trigger)
				}
				trigger = TriggerFollow
				w.log.Warn("watch: live events unavailable; they are tried again later", hint("root", u.path, "err", err)...)
				unopened = true
			}
			if !pause(ctx, w.retryDelay(opens)) {
				return
			}
			opens++
			continue
		}
		unopened, opens = false, 0
		began := time.Now()
		end, next := u.serve(ctx, src, trigger)
		trigger = next
		steady := time.Since(began) >= w.liveSteady
		switch end {
		case endStopped:
			return
		case endSpent:
			if steady {
				spent = 0
			}
			if spent == len(w.liveRetry) {
				w.log.Warn("watch: live events stay off; the open-file limit was reached at each try", hint("root", u.path)...)
				return
			}
			w.log.Info("watch: trying live events again", "root", u.path, "in", w.liveRetry[spent])
			if !pause(ctx, w.liveRetry[spent]) {
				return
			}
			spent++
		case endRestart:
			if steady {
				restarts = 0
			}
			if restarts > 0 && !pause(ctx, w.retryDelay(restarts-1)) {
				return
			}
			restarts++
		}
	}
}

// pause waits d, reporting false if ctx ended first.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// errCoverageLost is what a source sends when its watch on a root ended for good, with
// the root and the cause; a new session watches the root again.
var errCoverageLost = errors.New("watch: live coverage lost")

// serve arms the root on src and services its events until ctx ends or the session does,
// reporting why it ended and what the next session owes the root once it arms it. The
// first arm owes the root its catch-up, and a later session's arm what trigger says. The
// worker arms the tree while the read loop runs, so a long arm does not leave the events
// that arrive meanwhile to back the source up until the kernel drops them.
func (u *liveRoot) serve(ctx context.Context, src source, trigger Trigger) (ending, Trigger) {
	w := u.l.w
	unit := ctx
	// The session's own context ends with it, so a walk its worker is in then arms
	// nothing more on the closed source.
	ctx, cancel := context.WithCancel(ctx)
	lw := &liveWatch{src: src, log: w.log, root: u.path, ctx: ctx, share: u.l.budget.share(),
		check: w.rootCheck, byFolder: folderWrites, ignore: w.opts.Ignore}
	lw.look = func(ctx context.Context) error {
		// A root back whose watch held is owed its catch-up here, one armed again after its arm.
		back, err := w.look(ctx, u.root)
		if back && lw.watched(u.path) {
			w.owe(u.root, TriggerFollow)
		}
		return err
	}
	u.partial.Store(false)
	u.session.Store(lw)
	defer func() {
		cancel()
		u.session.CompareAndSwap(lw, nil)
		lw.end()
	}()

	deb := newDebouncer(w.opts.WriteSettle, func(dir string) {
		select {
		case w.reqs <- rescanReq{root: u.root, subPath: dir}:
		case <-unit.Done():
		}
	})
	deb.guard = w.guard
	if lw.byFolder {
		deb.look = func(dir string) uint64 { return folderLook(dir, w.opts.Ignore) }
	}
	defer deb.stop()

	// The worker takes the events off the read loop, since its stats and walks can stall
	// on a slow mount, and the arm, the ticks and the retries with them, since arming a
	// tree is the same walk. When it backs up, the read loop takes an event with no look
	// at the disk (spill), so reading from the source always stays fast.
	events := make(chan fsnotify.Event, liveEventBuffer)
	restart := make(chan Trigger, 1)
	worked := make(chan struct{})
	w.spawn("live worker", func() {
		defer close(worked)
		if u.arm(ctx, lw, trigger) {
			u.work(ctx, lw, deb, events, restart)
		}
	})

	end, next := endStopped, Trigger("")
	var quiet <-chan time.Time // fires once the overflows have stopped for RootInterval
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case next = <-restart:
			end = endRestart
			break loop
		case <-quiet:
			quiet = nil
			if w.restartOnOverflow {
				end, next = endOverflow, TriggerLive
				break loop
			}
			lw.setStale(false)
			u.mark(lw)
			w.owe(u.root, TriggerLive)
		case ev, ok := <-src.Events():
			if !ok {
				end, next = u.closed(lw)
				break loop
			}
			// One in the library trash, which the recursive watch on Windows reports and no
			// folder watch did, would have a rescan start below the trash folder and
			// re-catalog what it holds; one for the litter a system leaves, or what the host
			// ignores, would rescan a folder for nothing.
			if !underRoot(u.path, ev.Name) || ignored(u.path, ev.Name, w.opts.Ignore) {
				continue
			}
			select {
			case events <- ev:
			default:
				if lw.spill(deb, ev) {
					u.partial.Store(true)
				}
			}
		case ferr, ok := <-src.Errors():
			if !ok {
				end, next = u.closed(lw)
				break loop
			}
			switch {
			case descriptorsSpent(ferr):
				// A source reports here a shortage it met on its own, as a listing does.
				lw.stop("err", ferr)
				end, next = endSpent, TriggerFollow
				break loop
			case errors.Is(ferr, fsnotify.ErrEventOverflow):
				// What was lost can hide a folder removed and made again, whose watch stays on
				// the one that went, and a rescan now would come again with the copy's next
				// overflow. So the session serves on, said to be degraded, until the overflows
				// have stopped for RootInterval; then the root is rescanned, after a new
				// session arms it where a watch can go stale.
				if quiet == nil {
					w.log.Warn("watch: filesystem events were lost; the root is rescanned once they stop", "root", u.path, "err", ferr)
				}
				lw.setStale(true)
				u.mark(lw)
				quiet = time.After(w.opts.RootInterval)
				continue
			case errors.Is(ferr, errCoverageLost):
				w.log.Warn("watch: live coverage of the root was lost; its watch is opened again", "root", u.path, "err", ferr)
				end, next = endRestart, TriggerFollow
				break loop
			}
			w.log.Warn("watch: filesystem events error", "root", u.path, "err", ferr)
		}
	}
	// Stop the worker. A shutdown does not wait for it: on a hung mount its in-flight
	// stat or walk could block. It arms nothing more once the session's context ends, and
	// exits once it sees the closed channel.
	cancel()
	close(events)
	if unit.Err() != nil {
		return endStopped, ""
	}
	// A session that ended before its arm did still ends the root's first attempt, and owes
	// the root its catch-up then, since no arm may come soon to owe it after.
	u.begun.Store(true)
	u.catchUp()
	if end == endSpent {
		// The worker's last events still get their rescans, asked for now, since no later
		// session may come to owe the root its own.
		select {
		case <-worked:
		case <-unit.Done():
			return endStopped, ""
		}
		deb.flush()
	}
	return end, next
}

// closed is how a session ends whose source closed its streams: for want of descriptors
// when the session stopped it for that, and otherwise on its own, which a new session
// makes good.
func (u *liveRoot) closed(lw *liveWatch) (ending, Trigger) {
	if lw.stopped() {
		return endSpent, TriggerFollow
	}
	u.l.w.log.Warn("watch: live events ended; opening them again", "root", u.path)
	return endRestart, TriggerFollow
}

// arm arms the session's root, owes the rescan that follows the arm, so nothing changed
// before the watches were up goes unseen, and says how the arm went. It reports false
// when the session ended first.
func (u *liveRoot) arm(ctx context.Context, lw *liveWatch, trigger Trigger) bool {
	w := u.l.w
	// Read before the arm, so a volume mounted while it runs is still news to the first tick.
	lw.mounted = lw.readMounts()
	lw.armRoot(ctx)
	if ctx.Err() != nil {
		return false
	}
	u.begun.Store(true)
	if !u.caughtUp.Load() {
		u.catchUp()
	} else if trigger != "" && lw.watched(u.path) {
		w.owe(u.root, trigger)
	}
	switch {
	case lw.stopped():
		// The source is closed, which ends the session on the read loop.
	case lw.outOfReach():
		// The root is out of reach, so no watch failed: it is armed when a tick finds it back.
	case lw.total() == 0:
		w.log.Warn("watch: no filesystem watches could be armed; a retry arms them later", hint("root", u.path)...)
	case !lw.whole():
		w.log.Warn("watch: filesystem watch capacity reached; some directories are live-unwatched until a retry arms them",
			hint("root", u.path, "armed", lw.total())...)
	default:
		w.log.Info("watch: live filesystem events armed", "root", u.path, "dirs", lw.total())
	}
	return true
}

// mark keeps the unit's coverage mark from lw, reporting whether lw covers the root whole
// and whether it serves the root: a session that ended, its worker still draining events
// after a restart, leaves the mark to the session after it.
func (u *liveRoot) mark(lw *liveWatch) (whole, current bool) {
	if u.session.Load() != lw {
		return false, false
	}
	whole = lw.whole()
	u.partial.Store(!whole)
	return whole, true
}

// work is the session's worker: it handles the events, the ticks and the retries of what
// a ceiling left unwatched, keeps the unit's coverage mark current, and asks the read
// loop for a new session once the root reaches another folder.
func (u *liveRoot) work(ctx context.Context, lw *liveWatch, deb *debouncer, events <-chan fsnotify.Event, restart chan<- Trigger) {
	w := u.l.w
	var retry <-chan time.Time
	tries := 0
	whole := lw.whole()
	for {
		if now, current := u.mark(lw); current {
			if now {
				if !whole {
					w.log.Info("watch: live filesystem events cover the root whole again", "root", u.path)
				}
				retry, tries = nil, 0
			} else if retry == nil && lw.ceiling() {
				// The retries are quiet: the ceiling was said once already.
				retry = time.After(w.retryDelay(tries))
				tries++
			}
			whole = now
		}
		select {
		case ev, ok := <-events:
			if !ok {
				return
			}
			lw.handle(deb, ev)
		case <-u.tick:
			if lw.over() {
				u.nudge() // the session ended, so the tick is the next one's
				return
			}
			if lw.stopped() {
				continue
			}
			if lw.retargeted(ctx) {
				w.log.Info("watch: library root reaches another folder now; watching it there", "root", u.path)
				select {
				case restart <- TriggerFollow:
				default:
				}
				continue
			}
			u.armedAgain(deb, lw.tick(ctx))
		case <-retry:
			if lw.over() {
				return
			}
			retry = nil
			u.armedAgain(deb, lw.retry(ctx))
		}
	}
}

// handle coalesces an event to its folder and schedules a debounced rescan. A newly
// created folder is armed too (and rescanned itself) so a moved-in subtree stays
// covered; a created link is not, since the scan follows no link below a root, and its
// parent's rescan counts it. A watched folder reported removed that still stands lost
// its watch and not its folder, as the folder source reports a volume ejected from under
// it; the next tick arms it again as it stands, unless a Create for a folder made there
// anew has. It runs on the worker, off the read loop, so its os.Lstat and addTree walk
// cannot stall the read.
func (lw *liveWatch) handle(deb *debouncer, ev fsnotify.Event) {
	if lw.settle(deb, ev) {
		if ev.Has(fsnotify.Remove) && (lw.isRoot(ev.Name) || isFolder(ev.Name)) {
			lw.recheckLater(ev.Name, recheckArm|recheckVolume)
		}
		return
	}
	if lw.isRoot(ev.Name) {
		return // the root's own rename or change: its parent lies outside the library
	}
	if ev.Has(fsnotify.Create) {
		if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
			lw.addTree(ev.Name, false)
			deb.schedule(ev.Name)
			return
		}
	}
	deb.schedule(filepath.Dir(ev.Name))
}

// settle applies the rules that need no look at the disk and reports whether they
// dealt with the event. A removed folder is rescanned itself, which a scan reads as
// gone and reconciles; its parent, a whole library for a first-level folder, has
// nothing new. A renamed folder is only forgotten: its old and new paths are
// reconciled together by the parent's rescan, as one move, where rescanning each alone
// would read its files as missing and then as new. A write Windows reports on a folder
// whose entries changed says nothing the entry's own event does not; the folder source
// reports nothing finer, so there the folder is rescanned.
func (lw *liveWatch) settle(deb *debouncer, ev fsnotify.Event) bool {
	switch {
	case ev.Has(fsnotify.Remove):
		if lw.forget(ev.Name) {
			deb.schedule(ev.Name)
			return true
		}
	case ev.Has(fsnotify.Rename):
		lw.forget(ev.Name)
	case ev.Has(fsnotify.Write):
		if !lw.watched(ev.Name) {
			return false
		}
		if lw.byFolder {
			deb.schedule(ev.Name)
		}
		return true
	}
	return false
}

// spill takes an event the worker had no room for. The rules that need no look at the
// disk apply and its folder is scheduled, and what does need a look waits for the next
// tick: a watched folder reported removed, which may stand still, and the folder an entry
// arrived in, which may hold a new folder (one look for a folder however many files
// arrive). It reports whether that was more than a tick takes, which leaves live coverage
// partial.
func (lw *liveWatch) spill(deb *debouncer, ev fsnotify.Event) bool {
	if lw.settle(deb, ev) {
		return ev.Has(fsnotify.Remove) && lw.recheckLater(ev.Name, recheckArm|recheckVolume)
	}
	if lw.isRoot(ev.Name) {
		return false
	}
	deb.schedule(filepath.Dir(ev.Name))
	return ev.Has(fsnotify.Create) && lw.recheckLater(filepath.Dir(ev.Name), recheckKids)
}

func isFolder(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// source delivers filesystem events for the folders it is told about. fsnotify watches
// one folder per Add on Linux. On macOS and the BSDs the folder source does
// (live_folder.go), holding one descriptor a folder where fsnotify's kqueue backend holds
// one for each file too. On Windows each watch holds a handle open and NTFS refuses to
// rename a folder with an open handle below it, so one recursive watch per root is the
// source, and an Add under a watched root has nothing to do. Dropped names the folders of
// dirs the source holds no watch on, which it can let go without a word (inotify does on
// an unmount).
type source interface {
	Add(dir string) error
	Remove(dir string) error
	Dropped(dirs []string) []string
	Events() <-chan fsnotify.Event
	Errors() <-chan error
	Close() error
}

// liveWatch is one session's watches on one root. addTree runs from the session's start
// and its worker, and the read loop stops the session, so the set is mutex-guarded.
type liveWatch struct {
	src  source
	log  *slog.Logger
	root string // cleaned
	// ctx is the session's: once it ends a walk arms nothing more. Nil never ends.
	ctx context.Context
	// ignore is the host's Options.Ignore, asked of each folder a walk meets.
	ignore func(path string) bool
	// share is the session's part of the watch budget; nil has no cap.
	share *share
	mu    sync.Mutex
	armed map[string]bool
	// below holds the watched folders directly under each, so forgetting a folder
	// takes the folders below it without a walk over the whole set.
	below map[string]map[string]bool
	// unreachable says the root was out of reach when last tried, and reaches is the
	// folder it reached when armed ("" before), so a root that is a link pointed elsewhere
	// since is armed again. look checks the root through the watcher, which notes its
	// reach; without one check is asked alone.
	unreachable bool
	reaches     string
	check       fsx.RootChecker
	look        func(ctx context.Context) error
	// byFolder says the source reports a folder written in place of its files' events.
	byFolder bool
	// rearmed holds the folders armed again as they stood after their watch went, with
	// the volume each was on then, so one mounted there later is armed in its turn.
	// recheck holds the folders an event left for the next tick (recheckWant).
	rearmed map[string]string
	recheck map[string]recheckWant
	// mounted is the mount table as last read (nil before it is), so a tick sees a volume
	// mounted below the root since. Only the worker reads it once the session runs.
	mounted map[string]bool
	// spent says the source ran the process out of descriptors and was closed for it.
	spent bool
	// refused is the folder a ceiling last refused a watch (the inotify limit, or the top
	// of a walk), capped says the watch budget stopped a walk, and lost that the recheck
	// set was full; any of them leaves the root covered in part. warned says a ceiling
	// was said this session.
	refused string
	capped  bool
	lost    bool
	warned  bool
	// stale says events were lost to an overflow, so what the session holds may not match
	// the disk until the root is rescanned.
	stale bool
	// walk and volume replace the walk of a folder's tree and the read of its volume in a
	// test.
	walk   func(root string, fn fs.WalkDirFunc) error
	volume func(dir string) (string, bool)
	mounts func() ([]string, bool)
}

// armRoot arms the root's tree unless the root is armed. It reports how many folders it
// armed and whether it hit a ceiling, as addTree does. A root that is a link to a folder
// is armed as that folder, each watch spelled under the root, as the scan files its
// paths. A root that is not there, is not a folder, does not answer a stat in time, or
// that a scan found standing empty, is a library out of reach (a drive not mounted, say),
// not a failed watch, and is armed once a tick finds it back.
func (lw *liveWatch) armRoot(ctx context.Context) (int, bool) {
	root := lw.root
	if lw.watched(root) {
		return 0, false
	}
	err := lw.reach(ctx)
	if ctx.Err() != nil {
		// A check cut off by the watch stopping says nothing of the root.
		return 0, false
	}
	lw.mu.Lock()
	lw.unreachable = err != nil
	lw.mu.Unlock()
	if err != nil {
		return 0, false
	}
	added, _, exhausted := lw.addTree(root, true)
	if reached, err := lw.check.Resolve(ctx, root); err == nil {
		lw.mu.Lock()
		lw.reaches = reached
		lw.mu.Unlock()
	}
	return added, exhausted
}

// retargeted reports whether the armed root reaches another folder than it did when
// armed, as a link pointed elsewhere does, whose watches stay on the folder it left.
func (lw *liveWatch) retargeted(ctx context.Context) bool {
	lw.mu.Lock()
	was := lw.reaches
	lw.mu.Unlock()
	if was == "" {
		return false
	}
	now, err := lw.check.Resolve(ctx, lw.root)
	// Exact, not folded: a case-sensitive folder (NTFS allows them) holds both spellings.
	return err == nil && now != was
}

// reach checks the root, through the watcher when the session has one.
func (lw *liveWatch) reach(ctx context.Context) error {
	if lw.look != nil {
		return lw.look(ctx)
	}
	return lw.check.Check(ctx, lw.root)
}

// outOfReach reports whether the root was out of reach when last tried.
func (lw *liveWatch) outOfReach() bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.unreachable
}

// rearms is what an arm outside a folder's own Create armed again: the root itself, or
// the tops of the folders armed below it.
type rearms struct {
	root bool
	tops []string
}

func (r *rearms) add(o rearms) {
	r.root = r.root || o.root
	r.tops = append(r.tops, o.tops...)
}

// tick is the root's upkeep: what the source let go or an event left to the tick is armed
// again, the root is armed if its watch went or it is back within reach, and a root whose
// recheck set ran full is walked for what it missed. It reports what it armed.
func (lw *liveWatch) tick(ctx context.Context) rearms {
	got := lw.recover(ctx)
	got.add(lw.rootAgain(ctx))
	if lw.takeLost() && lw.watched(lw.root) {
		_, tops, _ := lw.addTree(lw.root, true)
		got.add(rearms{tops: tops})
	}
	return got
}

// rootAgain arms the root unless it is armed, reporting whether it did. An armed root is
// checked all the same, since one that stops answering can keep its watch (a network
// mount's does).
func (lw *liveWatch) rootAgain(ctx context.Context) rearms {
	if lw.watched(lw.root) {
		_ = lw.reach(ctx)
		return rearms{}
	}
	lw.armRoot(ctx)
	return rearms{root: lw.watched(lw.root)}
}

// retry tries again what a ceiling left unwatched, reporting what it armed. It asks first
// for the one folder refused, or whether the budget has room, so a retry while the
// ceiling holds costs a call; only then does it walk the root, past the folders held.
func (lw *liveWatch) retry(ctx context.Context) rearms {
	lw.mu.Lock()
	refused, capped := lw.refused, lw.capped
	lw.mu.Unlock()
	switch {
	case refused != "":
		if !lw.watched(refused) && !lw.probe(refused) {
			return rearms{}
		}
	case !capped || !lw.share.room():
		return rearms{}
	}
	lw.mu.Lock()
	lw.refused, lw.capped = "", false
	lw.mu.Unlock()
	if !lw.watched(lw.root) {
		return lw.rootAgain(ctx)
	}
	_, tops, _ := lw.addTree(lw.root, true)
	return rearms{tops: tops}
}

// probe asks for a watch on dir, the folder a ceiling refused, and reports whether a walk
// may follow: the watch was taken (and given back, for the walk to arm it with what is
// below it) or the folder is gone.
func (lw *liveWatch) probe(dir string) bool {
	if !lw.share.take() {
		return false
	}
	err := lw.src.Add(dir)
	lw.share.give(1)
	if err == nil {
		_ = lw.src.Remove(dir)
		return true
	}
	return errors.Is(err, fs.ErrNotExist)
}

// refuse notes the folder a ceiling refused, which the retry asks for first, and says so
// once a session.
func (lw *liveWatch) refuse(dir string, err error) {
	lw.mu.Lock()
	lw.refused = dir
	warned := lw.warned
	lw.warned = true
	lw.mu.Unlock()
	switch {
	case warned:
	case errors.Is(err, syscall.ENOSPC):
		lw.log.Warn("watch: inotify watch limit reached", hint("dir", dir)...)
	default:
		lw.log.Warn("watch: could not add directory watch", "dir", dir, "err", err)
	}
}

// whole reports whether the session's watches cover the root, as far as it knows: no
// ceiling left a folder unwatched, no event went unlooked-at, and none was lost.
func (lw *liveWatch) whole() bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.refused == "" && !lw.capped && !lw.lost && !lw.stale
}

func (lw *liveWatch) setStale(stale bool) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	lw.stale = stale
}

// ceiling reports whether a ceiling left part of the root unwatched, for the retry.
func (lw *liveWatch) ceiling() bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.refused != "" || lw.capped
}

// takeLost reports whether the recheck set ran full since it last asked.
func (lw *liveWatch) takeLost() bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	lost := lw.lost
	lw.lost = false
	return lost
}

// recover arms again the folders the source let go without a word, those events left to
// this tick, those a volume was mounted on since the last (the mount table says so), and
// those armed again after a lost watch that stand on another volume now, reporting what
// it armed.
func (lw *liveWatch) recover(ctx context.Context) rearms {
	lw.mu.Lock()
	armed := slices.Sorted(maps.Keys(lw.armed))
	lw.mu.Unlock()
	var got rearms
	var lost []string
	for _, dir := range lw.src.Dropped(armed) {
		// Sorted, so a folder below one let go comes after it, and the arm of that one
		// covers it. Names such as "Vault 2" sort between "Vault" and "Vault/Album", so it
		// is every earlier one that is asked.
		if slices.ContainsFunc(lost, func(top string) bool { return underRoot(top, dir) }) {
			continue
		}
		lost = append(lost, dir)
		got.add(lw.rearm(ctx, dir, true))
	}
	lw.mu.Lock()
	recheck := lw.recheck
	lw.recheck = nil
	lw.mu.Unlock()
	// Sorted, so a walk from a folder arms those below it before they are asked, and the
	// folders that lost a watch come before the looks for new ones, which would arm them
	// with no volume noted.
	dirs := slices.Sorted(maps.Keys(recheck))
	for _, dir := range dirs {
		if want := recheck[dir]; want&recheckArm != 0 && !lw.watched(dir) {
			got.add(lw.rearm(ctx, dir, want&recheckVolume != 0))
		}
	}
	for _, dir := range dirs {
		if recheck[dir]&recheckKids != 0 && lw.watched(dir) {
			got.add(lw.armKids(ctx, dir))
		}
	}
	if now := lw.readMounts(); now != nil {
		if lw.mounted != nil {
			for _, point := range slices.Sorted(maps.Keys(now)) {
				if lw.mounted[point] {
					continue
				}
				for _, dir := range lw.spellings(point) {
					if lw.watched(dir) {
						got.add(lw.rearm(ctx, dir, false))
					}
				}
			}
		}
		lw.mounted = now
	}
	lw.mu.Lock()
	rearmed := maps.Clone(lw.rearmed)
	lw.mu.Unlock()
	for dir, was := range rearmed {
		if now, ok := lw.volumeOf(ctx, dir); ok && now != was {
			got.add(lw.rearm(ctx, dir, false))
		}
	}
	return got
}

// rearm arms dir again after its watch went, the root through armRoot and any other folder
// as it stands, and reports what it armed. A folder that is gone is left as it is, so the
// Remove on its way still finds it watched and rescans it rather than the folder above.
// With remember, the volume it stands on is noted for recover.
func (lw *liveWatch) rearm(ctx context.Context, dir string, remember bool) rearms {
	// The volume is read before the arm, so one mounted while the arm runs is a change
	// the next tick sees rather than the volume taken for the one armed.
	var vol string
	var known bool
	if remember {
		vol, known = lw.volumeOf(ctx, dir)
	}
	var got rearms
	switch {
	case lw.isRoot(dir):
		lw.forget(dir)
		got = lw.rootAgain(ctx)
	case lw.check.Check(ctx, dir) == nil:
		lw.forget(dir)
		_, got.tops, _ = lw.addTree(dir, false)
	default:
		return rearms{}
	}
	if known && lw.watched(dir) {
		lw.mu.Lock()
		if lw.rearmed == nil {
			lw.rearmed = map[string]string{}
		}
		lw.rearmed[dir] = vol
		lw.mu.Unlock()
	}
	return got
}

// readMounts reads the mount table as a set, or nil where it cannot be read.
func (lw *liveWatch) readMounts() map[string]bool {
	list := fsx.MountPoints
	if lw.mounts != nil {
		list = lw.mounts
	}
	points, ok := list()
	if !ok {
		return nil
	}
	set := make(map[string]bool, len(points))
	for _, p := range points {
		set[p] = true
	}
	return set
}

// spellings names point, a folder as the mount table spells it with every link resolved,
// under the root, as the watch spells it, when it lies in the root.
func (lw *liveWatch) spellings(point string) []string {
	lw.mu.Lock()
	reached := lw.reaches
	lw.mu.Unlock()
	if reached == "" {
		reached = lw.root
	}
	if rel, err := filepath.Rel(reached, point); err == nil && underRoot(reached, point) {
		return []string{filepath.Join(lw.root, rel)}
	}
	return nil
}

func (lw *liveWatch) isRoot(dir string) bool { return dir == lw.root }

// recheckWant is what the next tick is to do with a folder an event left it.
type recheckWant uint8

const (
	recheckArm    recheckWant = 1 << iota // arm it, if it stands unwatched
	recheckVolume                         // note the volume it stands on as it is armed
	recheckKids                           // arm the folders in it that are not
)

// recheckLater leaves dir for the next tick (recover). It reports whether the set was
// full, at the most events the worker buffers, so a folder may go unarmed.
func (lw *liveWatch) recheckLater(dir string, want recheckWant) bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if _, held := lw.recheck[dir]; !held && len(lw.recheck) >= liveEventBuffer {
		lw.lost = true
		return true
	}
	if lw.recheck == nil {
		lw.recheck = map[string]recheckWant{}
	}
	lw.recheck[dir] |= want
	return false
}

// armKids arms the folders in dir that have no watch, which an overload kept the worker
// from seeing arrive, and reports what it armed.
func (lw *liveWatch) armKids(ctx context.Context, dir string) rearms {
	var got rearms
	if lw.check.Check(ctx, dir) != nil {
		return got
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return got
	}
	for _, e := range entries {
		if kid := filepath.Join(dir, e.Name()); e.IsDir() && !lw.watched(kid) {
			_, tops, _ := lw.addTree(kid, false)
			got.add(rearms{tops: tops})
		}
	}
	return got
}

// volumeOf reads the volume dir stands on, once a bounded stat finds it there.
func (lw *liveWatch) volumeOf(ctx context.Context, dir string) (string, bool) {
	if lw.check.Check(ctx, dir) != nil {
		return "", false
	}
	if lw.volume != nil {
		return lw.volume(dir)
	}
	return fsx.Volume(dir)
}

// forget drops a watched folder that is gone, and the watched folders below it: a move
// takes them along, as does a Recycle Bin delete, which arrives as a removal, and a
// removal from the bottom up has emptied them already. The count follows the tree, so
// the cap leaves room for the folders that arrive later. It reports whether dir was a
// watched folder.
func (lw *liveWatch) forget(dir string) bool {
	lw.mu.Lock()
	if !lw.armed[dir] {
		lw.mu.Unlock()
		return false
	}
	gone := lw.drop(dir, nil)
	lw.unlink(dir)
	lw.mu.Unlock()
	lw.share.give(len(gone))
	lw.unwatch(gone)
	return true
}

// drop forgets dir and every watched folder below it, under the lock, adding those
// watched to gone for the caller to unwatch once it lets the lock go.
func (lw *liveWatch) drop(dir string, gone []string) []string {
	for kid := range lw.below[dir] {
		gone = lw.drop(kid, gone)
	}
	delete(lw.below, dir)
	delete(lw.rearmed, dir)
	if lw.armed[dir] {
		delete(lw.armed, dir)
		gone = append(gone, dir)
	}
	return gone
}

// unlink takes dir out of its parent's list of watched folders, under the lock.
func (lw *liveWatch) unlink(dir string) {
	if parent := filepath.Dir(dir); parent != dir {
		delete(lw.below[parent], dir)
		if len(lw.below[parent]) == 0 {
			delete(lw.below, parent)
		}
	}
}

// unwatch removes the source's watches on dirs, off the lock: a source can wait on its
// reader, the reader on the read loop, and the read loop on the lock.
func (lw *liveWatch) unwatch(dirs []string) {
	for _, dir := range dirs {
		_ = lw.src.Remove(dir) // the kernel may have dropped it already
	}
}

func (lw *liveWatch) total() int {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return len(lw.armed)
}

// watched reports whether dir is a watched folder.
func (lw *liveWatch) watched(dir string) bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.armed[dir]
}

// addTree watches dir and every folder below it that is not watched yet, skipping the
// folders passed over (passOver), unreadable subtrees and links; dir itself is followed
// when it is a link only for a root (root), so a folder swapped for a link since its
// event is left unwatched. It stops once the watch budget is spent or the kernel refuses
// a watch (an inotify exhaustion surfaces as ENOSPC), leaving the rest to the scheduled
// rescans and the retry rather than warning once per remaining folder, and returns how
// many it armed, the tops of what it armed (each folder it armed whose parent it did
// not), and whether it hit a ceiling. A source that finds the process out of descriptors
// ends the session instead (stop), and no walk arms anything after. Once the session's
// context ends the walk arms nothing, so a worker that wakes from an add on a hung mount
// says nothing to a closed source.
func (lw *liveWatch) addTree(dir string, root bool) (added int, tops []string, exhausted bool) {
	dir = filepath.Clean(dir)
	if lw.stopped() {
		return 0, nil, true
	}
	fresh := map[string]bool{}
	walk := filepath.WalkDir
	if root {
		walk = fsx.WalkRoot
	}
	if lw.walk != nil {
		walk = lw.walk
	}
	_ = walk(dir, func(path string, d fs.DirEntry, err error) error {
		if lw.over() {
			return fs.SkipAll
		}
		if descriptorsSpent(err) {
			lw.stop("dir", path)
			added, tops, exhausted = 0, nil, true
			return fs.SkipAll
		}
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		// The folders above it were asked as the walk passed them, or come from an event
		// the read loop asked of; the root is never asked.
		if path != lw.root && passOver(d.Name(), path, lw.ignore) {
			return fs.SkipDir
		}
		if lw.watched(path) {
			return nil // held already: only what is below it may be new
		}
		if !lw.share.take() {
			lw.mu.Lock()
			lw.capped = true
			lw.mu.Unlock()
			exhausted = true
			return fs.SkipAll
		}
		aerr := lw.src.Add(path)
		if aerr != nil || lw.over() {
			lw.share.give(1)
		}
		if lw.over() {
			return fs.SkipAll
		}
		if aerr != nil {
			// A resource-limit failure means further adds will also fail: stop and leave
			// the rest to the retry rather than warn once per remaining directory.
			switch {
			case descriptorsSpent(aerr):
				lw.stop("dir", path)
				added, tops = 0, nil
			case errors.Is(aerr, syscall.ENOSPC):
				lw.refuse(path, aerr)
			case path == dir && errors.Is(aerr, fs.ErrNotExist):
				return fs.SkipAll // the top went before its watch, which its removal says
			case path != lw.root:
				// A folder that cannot be watched, as one a system keeps unreadable (Finder's
				// .Trashes), costs itself alone.
				lw.log.Warn("watch: could not add directory watch", "dir", path, "err", aerr)
				return nil
			default:
				// Nothing below a root whose own watch is refused is worth asking, a Windows
				// root's one watch above all; the retry asks again.
				lw.refuse(path, aerr)
			}
			exhausted = true
			return fs.SkipAll
		}
		// Walks run one at a time on the worker; the read loop may meanwhile forget a
		// folder (spill) or stop the session, which this is the one to heed.
		lw.mu.Lock()
		if lw.spent {
			lw.mu.Unlock()
			lw.share.give(1)
			return fs.SkipAll
		}
		if lw.armed == nil {
			lw.armed, lw.below = map[string]bool{}, map[string]map[string]bool{}
		}
		lw.armed[path] = true
		parent := filepath.Dir(path)
		if parent != path {
			if lw.below[parent] == nil {
				lw.below[parent] = map[string]bool{}
			}
			lw.below[parent][path] = true
		}
		lw.mu.Unlock()
		added++
		if path == dir || !fresh[parent] {
			tops = append(tops, path)
		}
		fresh[path] = true
		return nil
	})
	return added, tops, exhausted
}

// over reports whether the unit's context ended.
func (lw *liveWatch) over() bool { return lw.ctx != nil && lw.ctx.Err() != nil }

// stop ends the session once the process is out of descriptors, saying so once with
// where it showed. The walk stops at descriptorBudget before the source can take them
// all, so a shortage here is mostly another's, and a catalog that cannot open a file is
// worse off than one that waits for its scheduled rescans. Closing the source gives back
// what it holds and ends the read loop.
func (lw *liveWatch) stop(where ...any) {
	lw.mu.Lock()
	already := lw.spent
	lw.spent = true
	held := len(lw.armed)
	lw.armed, lw.below = nil, nil
	lw.mu.Unlock()
	lw.share.give(held)
	if already {
		return
	}
	lw.log.Warn("watch: open-file limit reached; live events stop",
		hint(append([]any{"root", lw.root}, where...)...)...)
	_ = lw.src.Close()
}

func (lw *liveWatch) stopped() bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.spent
}

// end closes the session: its share of the budget goes back and its source is closed.
// It takes no lock of the session's, so a panic that left one held cannot stop it.
func (lw *liveWatch) end() {
	lw.share.close()
	_ = lw.src.Close()
}

// watchBudget is how many folder watches every root's live events may hold together: the
// cap asked for, within the descriptor budget where a watch holds a descriptor. A max of
// 0 is no cap. Its lock is held for arithmetic alone.
type watchBudget struct {
	max  int
	mu   sync.Mutex
	used int
}

// share is one session's part of a watchBudget: the watches it took and still holds.
type share struct {
	b      *watchBudget
	held   int
	closed bool
}

func (b *watchBudget) share() *share { return &share{b: b} }

// take reserves a watch, unless the budget is spent or the share closed.
func (s *share) take() bool {
	if s == nil {
		return true
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.closed || (s.b.max > 0 && s.b.used >= s.b.max) {
		return false
	}
	s.b.used++
	s.held++
	return true
}

// room reports whether the budget has a watch to hand out.
func (s *share) room() bool {
	if s == nil {
		return true
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return !s.closed && (s.b.max <= 0 || s.b.used < s.b.max)
}

// give hands back n of the watches the share holds.
func (s *share) give(n int) {
	if s == nil {
		return
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	n = min(n, s.held)
	s.b.used -= n
	s.held -= n
}

// close hands back every watch the share holds and takes no more.
func (s *share) close() {
	if s == nil {
		return
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	s.b.used -= s.held
	s.held, s.closed = 0, true
}

// debouncer coalesces bursts of schedule(dir) calls into one fn(dir) invocation per
// directory once the directory has been quiet for the settle window, so a
// multi-file drop into one folder yields a single directory rescan.
//
// Each schedule bumps a per-directory generation and arms a fresh timer; a timer's
// callback fires fn only if it is still the latest generation for that directory.
// This closes the reschedule race a plain Timer.Reset has: a timer that already
// fired but whose callback had not yet taken the lock would otherwise be rescheduled
// and fire a duplicate. Filtering by generation makes exactly the newest timer fire.
//
// With look set (a source that reports folders, not files) a pending folder is looked at
// every half settle and fires once two looks in a row agree, so a file still being
// copied in holds its folder open; a quiet one fires at the settle as before. The look
// runs on the timer's goroutine.
type debouncer struct {
	settle  time.Duration
	fn      func(string)
	look    func(dir string) uint64
	guard   func(name string, fn func()) func() // wraps each timer's callback, when set
	mu      sync.Mutex
	timers  map[string]*time.Timer
	gen     map[string]uint64
	stopped bool
}

func newDebouncer(settle time.Duration, fn func(string)) *debouncer {
	return &debouncer{settle: settle, fn: fn, timers: map[string]*time.Timer{}, gen: map[string]uint64{}}
}

func (d *debouncer) schedule(dir string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if t, ok := d.timers[dir]; ok {
		t.Stop() // best-effort; a late fire is filtered by the generation check below
	}
	d.gen[dir]++
	d.arm(dir, d.gen[dir], 0, false)
}

// arm sets dir's timer for generation g, under the lock; last is the look before, when
// looked says there was one.
func (d *debouncer) arm(dir string, g, last uint64, looked bool) {
	wait := d.settle
	if d.look != nil {
		wait /= 2
	}
	fire := func() {
		if d.look != nil {
			d.mu.Lock()
			current := !d.stopped && d.gen[dir] == g
			d.mu.Unlock()
			if !current {
				return
			}
			if now := d.look(dir); !looked || now != last {
				d.mu.Lock()
				if !d.stopped && d.gen[dir] == g {
					d.arm(dir, g, now, true)
				}
				d.mu.Unlock()
				return
			}
		}
		d.mu.Lock()
		latest := !d.stopped && d.gen[dir] == g
		if latest {
			delete(d.timers, dir)
			delete(d.gen, dir)
		}
		d.mu.Unlock()
		if latest {
			d.fn(dir)
		}
	}
	if d.guard != nil {
		fire = d.guard("debouncer", fire)
	}
	d.timers[dir] = time.AfterFunc(wait, fire)
}

// folderLook fingerprints a folder's entries by name, size and modification time, past
// those passed over.
func folderLook(dir string, ignore func(string) bool) uint64 {
	h := fnv.New64a()
	entries, err := os.ReadDir(dir)
	if err != nil {
		h.Write([]byte(err.Error()))
		return h.Sum64()
	}
	var b [16]byte
	for _, e := range entries {
		if passOver(e.Name(), filepath.Join(dir, e.Name()), ignore) {
			continue
		}
		h.Write([]byte(e.Name()))
		h.Write([]byte{0})
		if info, err := e.Info(); err == nil {
			binary.LittleEndian.PutUint64(b[:8], uint64(info.Size()))
			binary.LittleEndian.PutUint64(b[8:], uint64(info.ModTime().UnixNano()))
			h.Write(b[:])
		}
	}
	return h.Sum64()
}

// flush fires every pending rescan now rather than at its settle.
func (d *debouncer) flush() {
	d.mu.Lock()
	dirs := slices.Sorted(maps.Keys(d.timers))
	for _, t := range d.timers {
		t.Stop()
	}
	d.timers = map[string]*time.Timer{}
	d.gen = map[string]uint64{}
	d.mu.Unlock()
	for _, dir := range dirs {
		d.fn(dir)
	}
}

func (d *debouncer) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = true
	for _, t := range d.timers {
		t.Stop()
	}
	d.timers = map[string]*time.Timer{}
	d.gen = map[string]uint64{}
}
