package watch

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/colespringer/waxbin/waxerr"
	"github.com/fsnotify/fsnotify"
)

// rootSources opens a fake source for each root a live layer asks for, so a test can tell
// the roots apart; make, when set, builds the next source for a root, and wait, when set,
// is waited on before a root's source opens.
type rootSources struct {
	mu     sync.Mutex
	byRoot map[string][]source
	make   func(root string) source
	wait   func(root string)
}

func (o *rootSources) open(cfg sourceConfig) (source, error) {
	if o.wait != nil {
		o.wait(cfg.root)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var src source = newFakeSource()
	if o.make != nil {
		src = o.make(cfg.root)
	}
	if o.byRoot == nil {
		o.byRoot = map[string][]source{}
	}
	o.byRoot[cfg.root] = append(o.byRoot[cfg.root], src)
	return src, nil
}

// last is the source opened last for root, or nil.
func (o *rootSources) last(root string) source {
	o.mu.Lock()
	defer o.mu.Unlock()
	list := o.byRoot[root]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

// fakeOf is the fake under the source opened last for root, or nil.
func (o *rootSources) fakeOf(root string) *fakeSource {
	switch src := o.last(root).(type) {
	case *fakeSource:
		return src
	case *heldSource:
		return src.fakeSource
	case *spentSource:
		return src.fakeSource
	}
	return nil
}

// heldSource is a fake whose Add of one folder waits until let is closed, as an add on a
// mount that hangs does.
type heldSource struct {
	*fakeSource
	dir     string
	holding chan struct{}
	let     chan struct{}
}

func (h *heldSource) Add(dir string) error {
	if dir == h.dir {
		close(h.holding)
		<-h.let
	}
	return h.fakeSource.Add(dir)
}

// TestARootWhoseAddHangsHoldsUpNoOtherRoot: each root has its own source, so one whose
// add waits on a dead mount holds up no other: another root's events still schedule, a
// root added meanwhile is armed, and Refresh returns. The held root, once dropped from
// the set, is let go without a wait, and its walk arms nothing after its add returns.
func TestARootWhoseAddHangsHoldsUpNoOtherRoot(t *testing.T) {
	t.Parallel()
	held, other, third := t.TempDir(), t.TempDir(), t.TempDir()
	below := filepath.Join(held, "Album")
	mkdirs(t, below)
	hs := &heldSource{fakeSource: newFakeSource(), dir: held, holding: make(chan struct{}), let: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-hs.let:
		default:
			close(hs.let)
		}
	})
	srcs := &rootSources{make: func(root string) source {
		if root == held {
			return hs
		}
		return newFakeSource()
	}}
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "H", Path: held}, {LibraryPID: "O", Path: other}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Live: true, WriteSettle: 10 * time.Millisecond,
	})
	w.openSource = srcs.open
	running(t, w)
	<-hs.holding
	waitFor(t, "the other root was never armed", func() bool {
		f := srcs.fakeOf(other)
		return f != nil && f.told(other, false) == 1
	})

	srcs.fakeOf(other).events <- fsnotify.Event{Name: filepath.Join(other, "a.mp3"), Op: fsnotify.Create}
	waitFor(t, "the other root's event was never rescanned", func() bool {
		return slices.Contains(eng.rescanList(), rescanCall{libPID: "O", subPath: other, trigger: TriggerLive})
	})

	eng.setRoots(Root{LibraryPID: "H", Path: held}, Root{LibraryPID: "O", Path: other}, Root{LibraryPID: "T", Path: third})
	refreshed := make(chan struct{})
	go func() { w.Refresh(); close(refreshed) }()
	select {
	case <-refreshed:
	case <-time.After(3 * time.Second):
		t.Fatal("Refresh waited on the root whose add hangs")
	}
	waitFor(t, "a root added while another hung was never armed", func() bool {
		f := srcs.fakeOf(third)
		return f != nil && f.told(third, false) == 1
	})

	eng.setRoots(Root{LibraryPID: "O", Path: other}, Root{LibraryPID: "T", Path: third})
	w.Refresh()
	waitFor(t, "the held root was not let go", func() bool { return unitFor(w, Root{LibraryPID: "H", Path: held}) == nil })
	close(hs.let)
	waitFor(t, "the held root's source was never closed", hs.closed)
	if n := hs.told(below, false); n != 0 {
		t.Errorf("the held root's walk armed %s %d times after its root left the set", below, n)
	}
}

// TestDegradedIsNotSaidOfARootStillArming: a root whose first arm has not ended, its
// source still opening or its walk still adding, is not degraded yet, nor is a root armed
// whole; one no source serves is.
func TestDegradedIsNotSaidOfARootStillArming(t *testing.T) {
	t.Parallel()
	slow, whole := t.TempDir(), t.TempDir()
	opening, openLet := make(chan struct{}), make(chan struct{})
	hs := &heldSource{fakeSource: newFakeSource(), dir: slow, holding: make(chan struct{}), let: make(chan struct{})}
	t.Cleanup(func() {
		for _, c := range []chan struct{}{openLet, hs.let} {
			select {
			case <-c:
			default:
				close(c)
			}
		}
	})
	srcs := &rootSources{
		make: func(root string) source {
			if root == slow {
				return hs
			}
			return newFakeSource()
		},
		wait: func(root string) {
			if root == slow {
				close(opening)
				<-openLet
			}
		},
	}
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "S", Path: slow}, {LibraryPID: "W", Path: whole}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Live: true,
	})
	w.openSource = srcs.open
	running(t, w)
	<-opening
	waitFor(t, "the whole root was never armed", func() bool { return armedOnce(w, Root{LibraryPID: "W", Path: whole}) })
	if w.Degraded() {
		t.Fatal("degraded while one root's source is still opening and the other is whole")
	}
	close(openLet)
	<-hs.holding
	if w.Degraded() {
		t.Fatal("degraded while one root is still adding its watches")
	}
	close(hs.let)
	waitFor(t, "the slow root never finished arming", func() bool { return armedOnce(w, Root{LibraryPID: "S", Path: slow}) })
	if w.Degraded() {
		t.Fatal("degraded with both roots armed whole")
	}

	gone := t.TempDir()
	w.openSource = func(sourceConfig) (source, error) { return nil, syscall.EMFILE }
	eng.setRoots(Root{LibraryPID: "S", Path: slow}, Root{LibraryPID: "W", Path: whole}, Root{LibraryPID: "G", Path: gone})
	w.Refresh()
	waitFor(t, "a root no source serves left the watcher undegraded", w.Degraded)
}

// TestARootOutOfDescriptorsGivesBackOnlyItsOwn: a root whose arm runs the process out of
// descriptors ends its own session and gives back its own watches; another root keeps its
// source, and its arms find the room the first gave back.
func TestARootOutOfDescriptorsGivesBackOnlyItsOwn(t *testing.T) {
	t.Parallel()
	spentRoot, _ := spentTree(t)
	keep := t.TempDir()
	srcs := &rootSources{make: func(root string) source {
		if root == spentRoot {
			// Its second add runs out, before the cap of 3 can refuse it whatever arms first.
			return &spentSource{fakeSource: newFakeSource(), failFrom: 2, err: syscall.EMFILE}
		}
		return newFakeSource()
	}}
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "S", Path: spentRoot}, {LibraryPID: "K", Path: keep}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Live: true, MaxWatchDirs: 3,
	})
	w.liveRetry = []time.Duration{time.Hour}
	w.openSource = srcs.open
	running(t, w)
	waitFor(t, "the spent root's session never ended", func() bool {
		f := srcs.fakeOf(spentRoot)
		return f != nil && f.closed()
	})
	waitFor(t, "the other root was never armed", func() bool {
		f := srcs.fakeOf(keep)
		return f != nil && f.told(keep, false) == 1
	})
	if srcs.fakeOf(keep).closed() {
		t.Fatal("the other root's source was closed with the spent one's")
	}
	waitFor(t, "the spent root's watches were not given back", func() bool { return budgetUsed(w.live.budget) == 1 })
	for _, name := range []string{"x", "y"} {
		mkdirs(t, filepath.Join(keep, name))
		srcs.fakeOf(keep).events <- fsnotify.Event{Name: filepath.Join(keep, name), Op: fsnotify.Create}
	}
	waitFor(t, "the other root could not arm into the room given back", func() bool {
		f := srcs.fakeOf(keep)
		return f.told(filepath.Join(keep, "x"), false) == 1 && f.told(filepath.Join(keep, "y"), false) == 1
	})
}

// TestTheWatchBudgetIsSharedAndGivenBack: the cap counts every root's watches together,
// and a root that leaves the set gives its watches back.
func TestTheWatchBudgetIsSharedAndGivenBack(t *testing.T) {
	t.Parallel()
	if watchCap(3) != 3 {
		t.Skip("one watch covers a root here, so there is no folder cap")
	}
	first, second := t.TempDir(), t.TempDir()
	mkdirs(t, filepath.Join(first, "a"), filepath.Join(second, "b"))
	srcs := &rootSources{}
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "F", Path: first}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Live: true, MaxWatchDirs: 3,
	})
	w.openSource = srcs.open
	running(t, w)
	waitFor(t, "the first root was never armed", func() bool { return budgetUsed(w.live.budget) == 2 })
	eng.setRoots(Root{LibraryPID: "F", Path: first}, Root{LibraryPID: "S", Path: second})
	w.Refresh()
	waitFor(t, "the second root never armed what the cap left", func() bool {
		f := srcs.fakeOf(second)
		return f != nil && f.told(second, false) == 1
	})
	waitFor(t, "a capped root was not said to be degraded", w.Degraded)
	if n := budgetUsed(w.live.budget); n != 3 {
		t.Fatalf("watches held = %d, want the cap of 3", n)
	}
	eng.setRoots(Root{LibraryPID: "S", Path: second})
	w.Refresh()
	waitFor(t, "the root that left kept its watches", func() bool { return budgetUsed(w.live.budget) == 1 })
}

// TestAPanicInALiveWorkerEndsRun: a panic on a root's event worker ends Run with
// CodeInternal, though it left the session's lock held, and Degraded still answers.
func TestAPanicInALiveWorkerEndsRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ps := &panicSource{fakeSource: newFakeSource()}
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Live: true,
	})
	w.openSource = func(sourceConfig) (source, error) { return ps, nil }
	run := running(t, w)
	waitFor(t, "the root was never armed", func() bool { return ps.told(root, false) == 1 })
	lw := unitFor(w, Root{LibraryPID: "L1", Path: root}).session.Load()
	ps.hold.Store(&lw.mu)
	t.Cleanup(func() {
		lw.mu.TryLock()
		lw.mu.Unlock()
	})
	arrived := filepath.Join(root, "new")
	if err := os.Mkdir(arrived, 0o755); err != nil {
		t.Fatal(err)
	}
	ps.events <- fsnotify.Event{Name: arrived, Op: fsnotify.Create}
	select {
	case <-run.done:
		if !waxerr.Is(run.err, waxerr.CodeInternal) {
			t.Fatalf("Run = %v, want CodeInternal", run.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run went on after a panic on a live worker")
	}
	answered := make(chan struct{})
	go func() { w.Degraded(); close(answered) }()
	select {
	case <-answered:
	case <-time.After(3 * time.Second):
		t.Fatal("Degraded waited on the lock the panic left held")
	}
}

// panicSource is a fake whose Add of any folder after the first takes hold, when set,
// and panics, as a fault inside a locked stretch leaves the lock held.
type panicSource struct {
	*fakeSource
	hold atomic.Pointer[sync.Mutex]
}

func (p *panicSource) Add(dir string) error {
	_ = p.fakeSource.Add(dir)
	p.mu.Lock()
	n := len(p.adds)
	p.mu.Unlock()
	if n > 1 {
		if m := p.hold.Load(); m != nil {
			m.Lock()
		}
		panic("add " + dir)
	}
	return nil
}

// TestTheLiveLayerIsFollowedOnceATick: the roots' own tick hands the live layer every
// read, which is the layer's tick, while a scheduled or full tick reads the roots before
// its rescans and hands them on only when they changed, so at equal intervals each root
// is ticked once an interval, not twice.
func TestTheLiveLayerIsFollowedOnceATick(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: "/lib"}}, Options{Live: true})
	w.setRoots([]Root{{LibraryPID: "L1", Path: "/lib"}})
	w.openSource = (&rootSources{}).open
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.live.start(ctx)
	u := w.live.newUnit(Root{LibraryPID: "L1", Path: "/lib"}, cancel)
	w.live.units[u.root] = u
	w.refreshRoots(ctx, false)
	if len(u.tick) != 0 {
		t.Fatal("an unchanged read on the scheduled tick ticked the live layer")
	}
	w.refreshRoots(ctx, true)
	if len(u.tick) != 1 {
		t.Fatal("the roots' own tick did not tick the live layer")
	}
	<-u.tick
	eng.setRoots(Root{LibraryPID: "L1", Path: "/lib"}, Root{LibraryPID: "L2", Path: "/lib2"})
	w.refreshRoots(ctx, false)
	if len(u.tick) != 1 || unitFor(w, Root{LibraryPID: "L2", Path: "/lib2"}) == nil {
		t.Fatal("a changed read on the scheduled tick was not handed to the live layer")
	}
}

// unitFor is the live unit of root, or nil.
func unitFor(w *Watcher, root Root) *liveRoot {
	w.live.mu.Lock()
	defer w.live.mu.Unlock()
	return w.live.units[root]
}

// budgetUsed is how many watches the budget has handed out.
func budgetUsed(b *watchBudget) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// TestAnEndedSessionLeavesTheCoverageMarkAlone: the worker of a session that ended, still
// draining its events after a restart, does not overwrite the coverage mark of the
// session that serves the root now.
func TestAnEndedSessionLeavesTheCoverageMarkAlone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	w := newWatcher(&mockEngine{}, nil, Options{})
	u := unitOf(w, Root{LibraryPID: "L1", Path: root})
	ended := &liveWatch{src: newFakeSource(), log: quietLog, root: root, refused: root}
	serving := &liveWatch{src: newFakeSource(), log: quietLog, root: root}
	u.session.Store(serving)
	if _, current := u.mark(ended); current || u.partial.Load() {
		t.Errorf("a session that ended marked the root (current %v, partial %v)", current, u.partial.Load())
	}
	if whole, current := u.mark(serving); !current || !whole || u.partial.Load() {
		t.Errorf("the session serving the root: current %v, whole %v, partial %v", current, whole, u.partial.Load())
	}
}
