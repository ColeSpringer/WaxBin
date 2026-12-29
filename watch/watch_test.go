package watch

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/testpath"
	"github.com/colespringer/waxbin/jobs"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/fsnotify/fsnotify"
)

// mockEngine records the operations the watcher drives. roots is what its Roots
// answers, which the watcher re-reads on every scheduled tick, so a test moves a root
// under a running watcher by setting it. away is what its scan of a library says of the
// root's reach, and scanned when another's whole scan of it last reached its root.
type mockEngine struct {
	mu        sync.Mutex
	rescans   []rescanCall
	triggers  [][]Trigger // each rescan's Request.Triggers
	analyzes  int
	syncs     int
	changed   bool
	rescanErr error
	roots     []Root
	rootsErr  error
	away      map[model.PID]error
	scanned   map[model.PID][2]time.Time // began, ended
	trail     *trail                     // notes each rescan, when set
	// asked, when set, is called with each rescan as it begins, off the engine's lock; an
	// error it returns is the rescan's answer. skip, when set, says which rescans a scan
	// of the host's own covers.
	asked func(Request) error
	skip  func(Request) bool
}

// trail records in order the adds of the fake sources and the rescans of the engine that
// share it, so a test can tell an arm from the rescan after it.
type trail struct {
	mu    sync.Mutex
	steps []string
}

func (tr *trail) note(step string) {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.steps = append(tr.steps, step)
}

func (tr *trail) list() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.steps)
}

type rescanCall struct {
	libPID  model.PID
	subPath string
	force   bool
	trigger Trigger
}

func (m *mockEngine) Rescan(ctx context.Context, req Request) (Outcome, error) {
	m.mu.Lock()
	asked := m.asked
	m.mu.Unlock()
	var err error
	if asked != nil {
		err = asked(req)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trail.note("rescan " + string(req.LibraryPID) + " " + req.SubPath)
	m.rescans = append(m.rescans, rescanCall{req.LibraryPID, req.SubPath, req.Force, req.Trigger})
	m.triggers = append(m.triggers, req.Triggers)
	if err != nil {
		return Outcome{}, err
	}
	if m.skip != nil && m.skip(req) {
		return Outcome{Skipped: true}, nil
	}
	return Outcome{Changed: m.changed, OutOfReach: m.away[req.LibraryPID]}, m.rescanErr
}

func (m *mockEngine) Scanned(libPID model.PID) (began, ended time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	span := m.scanned[libPID]
	return span[0], span[1]
}

// setAway has the engine's scans of lib find its root out of reach for err, or reach it
// with nil.
func (m *mockEngine) setAway(lib model.PID, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.away == nil {
		m.away = map[model.PID]error{}
	}
	m.away[lib] = err
}

// setScanned says another's whole scan of lib, which began at began, reached its root and
// ended now.
func (m *mockEngine) setScanned(lib model.PID, began time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scanned == nil {
		m.scanned = map[model.PID][2]time.Time{}
	}
	m.scanned[lib] = [2]time.Time{began, time.Now()}
}

func (m *mockEngine) Analyze(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trail.note("analyze")
	m.analyzes++
	return nil
}

func (m *mockEngine) SyncSources(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trail.note("sync")
	m.syncs++
	return nil
}

func (m *mockEngine) Roots(ctx context.Context) ([]Root, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rootsErr != nil {
		return nil, m.rootsErr
	}
	return slices.Clone(m.roots), nil
}

func (m *mockEngine) setRoots(roots ...Root) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.roots = roots
}

// newWatcher builds a watcher over an engine reporting roots, the set Run reads as it
// starts, and holds them as its set already for a test that drives it without Run.
func newWatcher(eng *mockEngine, roots []Root, opts Options) *Watcher {
	eng.setRoots(roots...)
	w := New(eng, opts, quietLog)
	w.setRoots(slices.Clone(roots))
	return w
}

// unitOf adds a live unit for root to w, outside Run, for a test to drive its serve or
// run by hand; its folder rescans arrive on w.reqs.
func unitOf(w *Watcher, root Root) *liveRoot {
	if w.live == nil {
		w.live = newLiveLayer(w)
	}
	if set := w.rootSet(); !slices.Contains(set, root) {
		w.setRoots(append(set, root))
	}
	w.live.mu.Lock()
	defer w.live.mu.Unlock()
	if w.live.ctx == nil {
		w.live.ctx = context.Background()
	}
	u := w.live.newUnit(root, func() {})
	w.live.units[root] = u
	return u
}

// armedOnce reports whether root's first arm under w has ended.
func armedOnce(w *Watcher, root Root) bool {
	u := unitFor(w, root)
	return u != nil && u.begun.Load()
}

func (m *mockEngine) rescanCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rescans)
}

// activityLog collects the heartbeats a watcher sends.
type activityLog struct {
	mu   sync.Mutex
	acts []Activity
}

func (a *activityLog) add(act Activity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acts = append(a.acts, act)
}

func (a *activityLog) list() []Activity {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.acts)
}

// runResult is a Run in progress: done closes when it returns, with err its answer.
type runResult struct {
	done chan struct{}
	err  error
}

// running starts Run; the test's end cancels it and waits for it.
func running(t *testing.T, w *Watcher) *runResult {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &runResult{done: make(chan struct{})}
	go func() { r.err = w.Run(ctx); close(r.done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after its context ended")
		}
	})
	return r
}

func (m *mockEngine) rescanList() []rescanCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.rescans)
}

// triggerLists is what each rescan was asked for, in the order they came.
func (m *mockEngine) triggerLists() [][]Trigger {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.triggers)
}

// TestWatcherIdlesWithNoRoots: a watcher over an engine with no roots yet runs and waits,
// rescanning nothing, and catches up a root that appears once it reads the roots again.
func TestWatcherIdlesWithNoRoots(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{}
	var acts activityLog
	w := newWatcher(eng, nil, Options{Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Notify: acts.add})
	run := running(t, w)
	time.Sleep(50 * time.Millisecond)
	select {
	case <-run.done:
		t.Fatalf("Run with no roots returned %v, want it waiting", run.err)
	default:
	}
	if n := eng.rescanCount(); n != 0 {
		t.Fatalf("rescanned %d times with no roots", n)
	}
	eng.setRoots(Root{LibraryPID: "L1", Path: t.TempDir()})
	w.Refresh()
	waitFor(t, "the root that appeared was never caught up", func() bool { return eng.rescanCount() == 1 })
	waitFor(t, "no heartbeat for the root that appeared", func() bool { return len(acts.list()) == 1 })
	if got := acts.list(); got[0].Trigger != "follow" {
		t.Errorf("heartbeats %+v, want one follow", got)
	}
}

// TestWatcherReturnsAFailedFirstRootsRead: the roots read as Run starts is its first
// work, and a failure there is Run's answer, with nothing to watch yet.
func TestWatcherReturnsAFailedFirstRootsRead(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{rootsErr: waxerr.New(waxerr.CodeIO, "test", "unreadable")}
	w := New(eng, Options{}, quietLog)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Run(ctx); !waxerr.Is(err, waxerr.CodeIO) {
		t.Fatalf("Run = %v, want the roots read's CodeIO", err)
	}
	if n := eng.rescanCount(); n != 0 {
		t.Errorf("rescanned %d times after the roots could not be read", n)
	}
}

// TestWatcherFollowsARootWithinTheRootInterval: the roots are read on a cadence of their
// own, so a root registered while the scheduled rescans are an hour away is caught up
// within the root interval, once, and nothing else is rescanned.
func TestWatcherFollowsARootWithinTheRootInterval(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{}
	var acts activityLog
	lib, lib2 := t.TempDir(), t.TempDir()
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: lib}}, Options{
		Interval: time.Hour, RootInterval: 20 * time.Millisecond, FullRescanInterval: -1, Notify: acts.add,
	})
	running(t, w)
	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() == 1 })
	eng.setRoots(Root{LibraryPID: "L1", Path: lib}, Root{LibraryPID: "L2", Path: lib2})
	waitFor(t, "the new root was never caught up", func() bool { return eng.rescanCount() == 2 })
	time.Sleep(100 * time.Millisecond) // several root intervals
	want := []rescanCall{{libPID: "L1", trigger: TriggerInitial}, {libPID: "L2", trigger: TriggerFollow}}
	if got := eng.rescanList(); !slices.Equal(got, want) {
		t.Fatalf("rescans %+v, want %+v", got, want)
	}
	if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "initial"}, {Trigger: "follow"}}) {
		t.Errorf("heartbeats %+v, want initial then follow", got)
	}
}

// TestRefreshFollowsARootAtOnce: with both cadences an hour away, Refresh has the roots
// read now, so a root registered since is caught up. Asks before Run, and many in a row,
// cost nothing more.
func TestRefreshFollowsARootAtOnce(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{}
	lib, lib2 := t.TempDir(), t.TempDir()
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: lib}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1,
	})
	for range 5 {
		w.Refresh()
	}
	running(t, w)
	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() == 1 })
	eng.setRoots(Root{LibraryPID: "L1", Path: lib}, Root{LibraryPID: "L2", Path: lib2})
	for range 100 {
		w.Refresh()
	}
	waitFor(t, "the root registered before Refresh was never caught up", func() bool { return eng.rescanCount() == 2 })
	time.Sleep(50 * time.Millisecond)
	if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1", trigger: TriggerInitial}, {libPID: "L2", trigger: TriggerFollow}}) {
		t.Errorf("rescans %+v, want each root once", got)
	}
}

// TestALiveRescanSyncsNoSources: a folder's live rescan runs the analyze pass for what it
// changed and leaves source sync to the scheduled cycles, where it used to poll every
// feed and plan every inbox for each settled folder.
func TestALiveRescanSyncsNoSources(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{changed: true}
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	w := newWatcher(eng, []Root{root}, Options{Analyze: true, SyncSources: true})
	w.rescanOne(context.Background(), rescanReq{root: root, subPath: filepath.Join(root.Path, "a")})
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.analyzes != 1 || eng.syncs != 0 {
		t.Errorf("a live rescan ran %d analyze and %d source syncs, want 1 and 0", eng.analyzes, eng.syncs)
	}
}

// TestTheStartSyncsSourcesOnce: sources are synced once the roots' catch-up rescans are
// done, not after each root's.
func TestTheStartSyncsSourcesOnce(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}, {LibraryPID: "L2", Path: t.TempDir()}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, SyncSources: true,
	})
	running(t, w)
	syncs := func() int {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.syncs
	}
	waitFor(t, "the start never synced sources", func() bool { return eng.rescanCount() == 2 && syncs() == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := syncs(); n != 1 {
		t.Errorf("synced %d times, want once", n)
	}
}

// TestAPanicInADebouncerCallbackEndsRun: a panic on a timer's goroutine, which no host's
// recover can reach, ends Run with CodeInternal and its stack in the log, where it took
// the process down.
func TestAPanicInADebouncerCallbackEndsRun(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1,
	})
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	run := running(t, w)
	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() == 1 })
	deb := newDebouncer(time.Millisecond, func(string) { panic("boom") })
	deb.guard = w.guard
	defer deb.stop()
	deb.schedule("/lib/a")
	select {
	case <-run.done:
		if !waxerr.Is(run.err, waxerr.CodeInternal) {
			t.Fatalf("Run = %v, want CodeInternal", run.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run went on after a panic in one of its goroutines")
	}
	if logs.count("boom") == 0 || logs.count("goroutine") == 0 {
		t.Errorf("the panic was not logged with its stack:\n%s", logs.buf.String())
	}
}

func TestWatcherScheduledRescan(t *testing.T) {
	eng := &mockEngine{changed: true}
	roots := []Root{{LibraryPID: "L1", Path: t.TempDir()}}
	var acts []Activity
	var mu sync.Mutex
	w := newWatcher(eng, roots, Options{
		Interval:           40 * time.Millisecond,
		FullRescanInterval: -1, // disable the full ticker for this test
		Analyze:            true,
		Notify: func(a Activity) {
			mu.Lock()
			acts = append(acts, a)
			mu.Unlock()
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// Initial rescan + at least one scheduled tick.
	deadline := time.After(2 * time.Second)
	for eng.rescanCount() < 2 {
		select {
		case <-deadline:
			t.Fatalf("scheduled rescan did not fire; rescans=%d", eng.rescanCount())
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !waxerr.Is(err, waxerr.CodeCanceled) {
		t.Fatalf("Run returned %v, want CodeCanceled", err)
	}

	// The first rescan was the initial catch-up; every rescan targeted the root.
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.rescans[0].libPID != "L1" || eng.rescans[0].subPath != "" {
		t.Errorf("initial rescan = %+v, want whole-library L1", eng.rescans[0])
	}
	if eng.analyzes == 0 {
		t.Error("analyze never ran despite changed rescans")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(acts) == 0 || acts[0].Trigger != "initial" {
		t.Errorf("first activity = %+v, want initial", acts)
	}
}

// TestWatcherFullRescan confirms the long-cadence ticker forces a rescan.
func TestWatcherFullRescan(t *testing.T) {
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{
		Interval:           time.Hour, // keep the fast ticker out of the way
		FullRescanInterval: 40 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	deadline := time.After(2 * time.Second)
	forced := func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, r := range eng.rescans {
			if r.force {
				return true
			}
		}
		return false
	}
	for !forced() {
		select {
		case <-deadline:
			t.Fatal("full-content (force) rescan never fired")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

// TestRescanSkipsOnConflict verifies a busy rescan, one whose lease another mutator
// holds, is swallowed as busy so the watcher keeps running.
func TestRescanSkipsOnConflict(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{rescanErr: waxerr.New(waxerr.CodeConflict, "test", "busy").WithReason(jobs.ReasonLeaseHeld)}
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	w := newWatcher(eng, []Root{root}, Options{Interval: time.Hour, FullRescanInterval: -1})
	if out, a := w.ask(context.Background(), root, Request{LibraryPID: "L1"}); a != askBusy || out.Changed {
		t.Fatalf("conflict rescan = (%+v, %v), want busy", out, a)
	}
}

// TestRescanReportsAnotherConflict: a conflict that is not a held lease is a fault the
// next tick will meet again, so it is reported rather than skipped as busy.
func TestRescanReportsAnotherConflict(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	eng := &mockEngine{rescanErr: waxerr.New(waxerr.CodeConflict, "test", "the podcast dir is a music root")}
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	w := newWatcher(eng, []Root{root}, Options{Interval: time.Hour, FullRescanInterval: -1})
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	if _, a := w.ask(context.Background(), root, Request{LibraryPID: "L1"}); a != askCut || logs.count("the podcast dir is a music root") != 1 {
		t.Fatalf("conflict rescan = %v, logged:\n%s\nwant the conflict reported, not taken as busy", a, logs.buf.String())
	}
}

// TestDebouncerCoalesces runs on synctest's clock, which keeps each 5ms gap inside the
// settle window however long a loaded runner stalls the goroutine.
func TestDebouncerCoalesces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		got := map[string]int{}
		d := newDebouncer(30*time.Millisecond, func(dir string) {
			mu.Lock()
			got[dir]++
			mu.Unlock()
		})
		defer d.stop()

		// Five rapid schedules of the same dir collapse to one call.
		for range 5 {
			d.schedule("/a")
			time.Sleep(5 * time.Millisecond)
		}
		d.schedule("/b")
		time.Sleep(120 * time.Millisecond)

		mu.Lock()
		defer mu.Unlock()
		if got["/a"] != 1 {
			t.Errorf("dir /a fired %d times, want 1 (coalesced)", got["/a"])
		}
		if got["/b"] != 1 {
			t.Errorf("dir /b fired %d times, want 1", got["/b"])
		}
	})
}

// TestWatcherLive exercises the real fsnotify path: a file created in a watched
// directory triggers a directory-scoped rescan. It degrades gracefully: if watches
// cannot be armed (ENOSPC, unsupported fs) the watcher reports degraded and we skip.
func TestWatcherLive(t *testing.T) {
	t.Run("a folder", func(t *testing.T) {
		dir := t.TempDir()
		liveRescans(t, dir, dir)
	})
	t.Run("a link to a folder", func(t *testing.T) {
		dir := t.TempDir()
		real, link := filepath.Join(dir, "real"), filepath.Join(dir, "lib")
		if err := os.Mkdir(real, 0o755); err != nil {
			t.Fatal(err)
		}
		testpath.Symlink(t, real, link)
		liveRescans(t, link, real)
	})
}

// liveRescans runs a live watch over root and checks that a file written into target,
// the folder root names, schedules a rescan of root itself.
func liveRescans(t *testing.T, root, target string) {
	t.Helper()
	eng := &mockEngine{changed: true}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, Options{
		Interval:           time.Hour, // keep the scheduled ticker out of the way
		FullRescanInterval: -1,
		Live:               true,
		WriteSettle:        30 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the root's first arm never ended", func() bool { return armedOnce(w, Root{LibraryPID: "L1", Path: root}) })
	if w.Degraded() {
		t.Skip("filesystem watches unavailable in this environment")
	}

	if err := os.WriteFile(filepath.Join(target, "new.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	liveRescan := func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, r := range eng.rescans {
			if r.subPath == root { // a directory-scoped (live) rescan
				return true
			}
		}
		return false
	}
	for !liveRescan() {
		select {
		case <-deadline:
			t.Fatal("live filesystem event did not trigger a directory rescan")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// TestLiveWatchAddTreeCap verifies the watch-count cap stops arming watches once the
// configured maximum is reached and reports exhaustion, so the caller degrades rather
// than silently over-consuming inotify watches.
func TestLiveWatchAddTreeCap(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b", "c", "d"} { // root + 4 = 5 watchable dirs
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lw := &liveWatch{src: testSource(t), log: quietLog, share: (&watchBudget{max: 3}).share()}
	added, _, exhausted := lw.addTree(root, true)
	if !exhausted {
		t.Fatal("expected exhausted=true when the directory count exceeds the cap")
	}
	if added == 0 {
		t.Skip("environment cannot arm any fsnotify watches")
	}
	if added != 3 || lw.total() != 3 {
		t.Errorf("added=%d total=%d, want exactly 3 (capped)", added, lw.total())
	}
}

// TestLiveWatchAddTreeUnbounded confirms max=0 arms every directory (no artificial cap).
func TestLiveWatchAddTreeUnbounded(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lw := &liveWatch{src: testSource(t), log: quietLog}
	added, _, exhausted := lw.addTree(root, true)
	if added == 0 {
		t.Skip("environment cannot arm any fsnotify watches")
	}
	if exhausted {
		t.Error("unbounded addTree should not report exhausted on a tiny tree")
	}
	if added != 3 { // root + a + b
		t.Errorf("added=%d, want 3 (root + 2 subdirs)", added)
	}
}

// TestWithDefaultsLeavesTheRescansOff: a zero Interval or FullRescanInterval turns that
// rescan off, so `--interval 0` and `--full-interval 0` mean what they say, while the
// root reads and source sync keep a cadence of their own.
func TestWithDefaultsLeavesTheRescansOff(t *testing.T) {
	t.Parallel()
	o := Options{}
	o.withDefaults()
	if o.Interval != 0 || o.FullRescanInterval != 0 {
		t.Errorf("Interval %v, FullRescanInterval %v; want both left off", o.Interval, o.FullRescanInterval)
	}
	if o.RootInterval != 30*time.Second || o.SyncInterval != 30*time.Second || o.WriteSettle != 2*time.Second {
		t.Errorf("RootInterval %v, SyncInterval %v, WriteSettle %v; want 30s, 30s and 2s", o.RootInterval, o.SyncInterval, o.WriteSettle)
	}
	o = Options{Interval: 10 * time.Second, FullRescanInterval: time.Hour}
	o.withDefaults()
	if o.Interval != 10*time.Second || o.FullRescanInterval != time.Hour || o.RootInterval != 10*time.Second || o.SyncInterval != 10*time.Second {
		t.Errorf("from a 10s interval: %+v; want the cadences given and the root reads and sync at 10s", o)
	}
	o = Options{Interval: time.Hour}
	o.withDefaults()
	if o.RootInterval != 30*time.Second || o.SyncInterval != time.Hour {
		t.Errorf("from an hour's interval: RootInterval %v, SyncInterval %v; want 30s and an hour", o.RootInterval, o.SyncInterval)
	}
}

// waitFor polls until cond holds, failing with why rather than sleeping a fixed length,
// which the coarse Windows clock makes unreliable. The wait is long for a stalled CI disk, and
// under the 30s RootInterval and SyncInterval default to.
func waitFor(t *testing.T, why string, cond func() bool) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatal(why)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestWatcherFollowsARootAddedLater: a root registered while the watcher runs is picked
// up on the next scheduled tick, and that tick's rescan is its catch-up.
func TestWatcherFollowsARootAddedLater(t *testing.T) {
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{
		Interval: 30 * time.Millisecond, FullRescanInterval: -1,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() > 0 })
	eng.setRoots(append(w.rootSet(), Root{LibraryPID: "L2", Path: t.TempDir()})...)

	waitFor(t, "the new root was never rescanned", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, r := range eng.rescans {
			if r.libPID == "L2" && r.subPath == "" {
				return true
			}
		}
		return false
	})
}

// TestWatcherFollowsARelocatedRoot: a root moved under the running watcher is armed at
// its new path, and its old path's source is closed.
func TestWatcherFollowsARelocatedRoot(t *testing.T) {
	t.Parallel()
	old, moved := t.TempDir(), t.TempDir()
	srcs := &rootSources{}
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: old}}, Options{
		Interval: time.Hour, RootInterval: 20 * time.Millisecond, FullRescanInterval: -1, Live: true,
	})
	w.openSource = srcs.open
	running(t, w)
	waitFor(t, "the root was never armed", func() bool {
		f := srcs.fakeOf(old)
		return f != nil && f.told(old, false) == 1
	})
	eng.setRoots(Root{LibraryPID: "L1", Path: moved})
	waitFor(t, "the relocated root was never armed", func() bool {
		f := srcs.fakeOf(moved)
		return f != nil && f.told(moved, false) == 1
	})
	waitFor(t, "the old path's source was never closed", srcs.fakeOf(old).closed)
}

// TestWatcherKeepsRootsWhenTheEngineFails: a read failure is not evidence that a library
// lost its roots, so the current set stands and the rescans keep coming.
func TestWatcherKeepsRootsWhenTheEngineFails(t *testing.T) {
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{
		Interval: 30 * time.Millisecond, FullRescanInterval: -1,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() > 0 })
	eng.mu.Lock()
	eng.rootsErr = waxerr.New(waxerr.CodeIO, "test", "unreadable")
	eng.mu.Unlock()
	waitFor(t, "the rescans stopped after a roots read failure", func() bool { return eng.rescanCount() >= 3 })
	eng.mu.Lock()
	defer eng.mu.Unlock()
	for _, r := range eng.rescans {
		if r.libPID != "L1" {
			t.Fatalf("rescanned %q, want only the root the watcher started with", r.libPID)
		}
	}
}

// TestLiveWatchArmsARootAddedLater: the live layer arms a new root's tree too, so a file
// dropped into it is picked up between ticks rather than at the next one.
func TestLiveWatchArmsARootAddedLater(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	eng := &mockEngine{changed: true}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: first}}, Options{
		Interval: 60 * time.Millisecond, FullRescanInterval: -1,
		Live: true, WriteSettle: 30 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the first root's arm never ended", func() bool { return armedOnce(w, Root{LibraryPID: "L1", Path: first}) })
	if w.Degraded() {
		t.Skip("filesystem watches unavailable in this environment")
	}

	eng.setRoots(Root{LibraryPID: "L1", Path: first}, Root{LibraryPID: "L2", Path: second})
	waitFor(t, "the new root was never armed", func() bool { return armedOnce(w, Root{LibraryPID: "L2", Path: second}) })

	if err := os.WriteFile(filepath.Join(second, "new.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a file dropped into the new root triggered no live rescan", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, r := range eng.rescans {
			if r.libPID == "L2" && r.subPath == second {
				return true
			}
		}
		return false
	})
}

// TestLiveWatchForgetsARemovedFolder: a watched folder that is removed, as a prune
// removes one, gives its place under the cap back, and the watched folders below it
// theirs (a Recycle Bin delete takes a folder whole and reports the folder alone), so
// the watcher can still arm the folders that arrive later.
func TestLiveWatchForgetsARemovedFolder(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "a")
	if err := os.MkdirAll(filepath.Join(gone, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	lw := armedTree(t, root, 3)
	deb := newDebouncer(time.Hour, func(string) {})
	defer deb.stop()

	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	lw.handle(deb, fsnotify.Event{Name: gone, Op: fsnotify.Remove})
	if lw.total() != 1 {
		t.Fatalf("total after a removal = %d, want 1", lw.total())
	}
	armArrivals(t, lw, root, "d", "e")
}

// TestLiveWatchForgetsAFolderMovedAway: a watched folder moved away gives back its own
// place under the cap and those of the watched folders below it. On Windows the move
// itself is the test: one watch per root leaves no handle below the folder to refuse it.
func TestLiveWatchForgetsAFolderMovedAway(t *testing.T) {
	root := t.TempDir()
	moved := filepath.Join(root, "b")
	if err := os.MkdirAll(filepath.Join(moved, "c", "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	lw := armedTree(t, root, 4)
	deb := newDebouncer(time.Hour, func(string) {})
	defer deb.stop()

	if err := os.Rename(moved, filepath.Join(t.TempDir(), "b")); err != nil {
		t.Fatal(err)
	}
	lw.handle(deb, fsnotify.Event{Name: moved, Op: fsnotify.Rename})
	if lw.total() != 1 {
		t.Fatalf("total after a subtree moved away = %d, want 1", lw.total())
	}
	armArrivals(t, lw, root, "e", "f", "g")
}

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// testSource opens the platform's event source, skipping where it cannot, and closes
// it with the test.
func testSource(t *testing.T) source {
	t.Helper()
	src, err := newSource(sourceConfig{})
	if err != nil {
		t.Skipf("filesystem events unavailable: %v", err)
	}
	t.Cleanup(func() { src.Close() })
	return src
}

// armedTree arms root and every folder below it under a cap the tree fills exactly,
// skipping where the environment cannot arm that many.
func armedTree(t *testing.T, root string, limit int) *liveWatch {
	t.Helper()
	lw := &liveWatch{src: testSource(t), log: quietLog, share: (&watchBudget{max: limit}).share()}
	if added, _, _ := lw.addTree(root, true); added != limit {
		t.Skipf("armed %d of %d watches", added, limit)
	}
	return lw
}

// armArrivals makes each named folder under root and arms it, failing when one finds the
// cap full.
func armArrivals(t *testing.T, lw *liveWatch, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, _, exhausted := lw.addTree(filepath.Join(root, name), false); exhausted {
			t.Fatalf("arming %s hit the cap with %d armed", name, lw.total())
		}
	}
}

// TestLiveWatchRescansARemovedFolderItself: a watched folder's removal schedules a
// rescan of that folder, which a scan reads as gone and reconciles, not of the folder
// above it, which for a first-level folder is the whole library.
func TestLiveWatchRescansARemovedFolderItself(t *testing.T) {
	root := t.TempDir()
	artist := filepath.Join(root, "Artist")
	if err := os.Mkdir(artist, 0o755); err != nil {
		t.Fatal(err)
	}
	lw := armedTree(t, root, 2)
	deb := newDebouncer(time.Hour, func(string) {})
	defer deb.stop()
	if err := os.Remove(artist); err != nil {
		t.Fatal(err)
	}
	lw.handle(deb, fsnotify.Event{Name: artist, Op: fsnotify.Remove})
	if dirs := pending(deb); !slices.Equal(dirs, []string{artist}) {
		t.Fatalf("rescans scheduled for %v, want the removed folder alone", dirs)
	}
}

// TestLiveWatchIgnoresAWriteOnAFolder: Windows reports a write on a folder whose
// entries changed, beside the entry's own event. It schedules nothing, where the folder
// above would be the whole library for a first-level folder; a write on a file still
// rescans the file's folder.
func TestLiveWatchIgnoresAWriteOnAFolder(t *testing.T) {
	root := t.TempDir()
	artist := filepath.Join(root, "Artist")
	if err := os.Mkdir(artist, 0o755); err != nil {
		t.Fatal(err)
	}
	lw := armedTree(t, root, 2)
	deb := newDebouncer(time.Hour, func(string) {})
	defer deb.stop()
	lw.handle(deb, fsnotify.Event{Name: artist, Op: fsnotify.Write})
	if dirs := pending(deb); len(dirs) != 0 {
		t.Fatalf("a write on a folder scheduled %v, want nothing", dirs)
	}
	lw.handle(deb, fsnotify.Event{Name: filepath.Join(artist, "x.mp3"), Op: fsnotify.Write})
	if dirs := pending(deb); !slices.Equal(dirs, []string{artist}) {
		t.Fatalf("a write on a file scheduled %v, want its folder", dirs)
	}
}

// pending lists the folders a debouncer holds a rescan for.
func pending(deb *debouncer) []string {
	deb.mu.Lock()
	defer deb.mu.Unlock()
	return slices.Sorted(maps.Keys(deb.timers))
}

// fakeSource is a source a test feeds by hand; it records the folders it is told about.
type fakeSource struct {
	events chan fsnotify.Event
	errs   chan error
	once   sync.Once
	mu     sync.Mutex
	adds   []string
	drops  []string
	lost   map[string]bool // watches let go without a word, until added again
	trail  *trail          // notes each add, when set
}

func newFakeSource() *fakeSource {
	return &fakeSource{events: make(chan fsnotify.Event), errs: make(chan error), lost: map[string]bool{}}
}

func (f *fakeSource) Add(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trail.note("add " + dir)
	f.adds = append(f.adds, dir)
	delete(f.lost, dir)
	return nil
}

func (f *fakeSource) Dropped(dirs []string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, d := range dirs {
		if f.lost[d] {
			out = append(out, d)
		}
	}
	return out
}

// lose lets the watches on dirs go without a word, as inotify does when the filesystem
// under them is unmounted.
func (f *fakeSource) lose(dirs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range dirs {
		f.lost[d] = true
	}
}

func (f *fakeSource) Remove(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drops = append(f.drops, dir)
	return nil
}

func (f *fakeSource) Events() <-chan fsnotify.Event { return f.events }
func (f *fakeSource) Errors() <-chan error          { return f.errs }
func (f *fakeSource) Close() error {
	f.once.Do(func() { close(f.events); close(f.errs) })
	return nil
}

// closed reports whether the source was closed, which the live layer does as it ends.
func (f *fakeSource) closed() bool {
	select {
	case _, ok := <-f.errs:
		return !ok
	default:
		return false
	}
}

// told counts how often dir was added, or with dropped how often it was removed.
func (f *fakeSource) told(dir string, dropped bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.adds
	if dropped {
		list = f.drops
	}
	n := 0
	for _, d := range list {
		if d == dir {
			n++
		}
	}
	return n
}

// TestServeLiveDropsTrashEvents: a change inside the library trash schedules nothing,
// since a rescan starting there would re-catalog what it holds, and a change beside it
// rescans its folder.
func TestServeLiveDropsTrashEvents(t *testing.T) {
	root := t.TempDir()
	w := newWatcher(&mockEngine{}, nil, Options{WriteSettle: 10 * time.Millisecond})
	u := unitOf(w, Root{LibraryPID: "L1", Path: root})
	src := newFakeSource()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.serve(ctx, src, ""); close(done) }()
	defer func() { cancel(); <-done }()

	src.events <- fsnotify.Event{Name: filepath.Join(root, model.TrashDirName, "x", "a.mp3"), Op: fsnotify.Create}
	src.events <- fsnotify.Event{Name: filepath.Join(root, "Artist", "a.mp3"), Op: fsnotify.Create}
	select {
	case r := <-w.reqs:
		if r.root.LibraryPID != "L1" || r.subPath != filepath.Join(root, "Artist") {
			t.Fatalf("first rescan = %+v, want the folder beside the trash", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no rescan for a change beside the trash")
	}
	// The trash change was scheduled first if it was scheduled at all, so by now its
	// rescan would be here or arrive shortly.
	select {
	case r := <-w.reqs:
		t.Fatalf("a change inside the trash scheduled %+v", r)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestServeLiveRearmsARootOfferedAgain: a root whose watch went with its folder is
// armed again on the next tick, and one still armed is left alone.
func TestServeLiveRearmsARootOfferedAgain(t *testing.T) {
	root := t.TempDir()
	w := newWatcher(&mockEngine{}, nil, Options{})
	u := unitOf(w, Root{LibraryPID: "L1", Path: root})
	src := newFakeSource()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.serve(ctx, src, ""); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the root was never armed", func() bool { return src.told(root, false) == 1 })

	u.nudge()
	waitFor(t, "the tick was never taken", func() bool { return len(u.tick) == 0 })
	src.events <- fsnotify.Event{Name: root, Op: fsnotify.Rename}
	waitFor(t, "the renamed root was never forgotten", func() bool { return src.told(root, true) == 1 })
	if n := src.told(root, false); n != 1 {
		t.Fatalf("the root was armed %d times while it held, want once", n)
	}
	u.nudge()
	waitFor(t, "the root was not armed again", func() bool { return src.told(root, false) == 2 })
}

// TestALiveRootThatLeftTheSetIsLetGo: a root the engine no longer names, a removed or
// relocated library, has its source closed, which lets every watch below it go, while a
// root still named keeps its own.
func TestALiveRootThatLeftTheSetIsLetGo(t *testing.T) {
	t.Parallel()
	stay, leave := t.TempDir(), t.TempDir()
	mkdirs(t, filepath.Join(leave, "Artist"))
	srcs := &rootSources{}
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "A", Path: stay}, {LibraryPID: "B", Path: leave}}, Options{
		Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Live: true,
	})
	w.openSource = srcs.open
	running(t, w)
	waitFor(t, "the roots were never armed", func() bool {
		a, b := srcs.fakeOf(stay), srcs.fakeOf(leave)
		return a != nil && b != nil && a.told(stay, false) == 1 && b.told(filepath.Join(leave, "Artist"), false) == 1
	})
	eng.setRoots(Root{LibraryPID: "A", Path: stay})
	w.Refresh()
	waitFor(t, "the root that left kept its source", srcs.fakeOf(leave).closed)
	if f := srcs.fakeOf(stay); f.closed() || f.told(stay, false) != 1 {
		t.Fatalf("the root that stayed was closed %v and armed %d times, want open and armed once", f.closed(), f.told(stay, false))
	}
}

// lockedBuffer is a log sink the watcher's goroutines can write while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) count(s string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), s)
}

// TestWatcherStopsWhenItsLibraryIsGone: a watcher scoped to a library that has been
// removed stops on the tick that finds it gone, saying so once, rather than warning on
// every tick that it cannot rescan it.
func TestWatcherStopsWhenItsLibraryIsGone(t *testing.T) {
	eng := &mockEngine{}
	var logs lockedBuffer
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{Interval: 20 * time.Millisecond, FullRescanInterval: -1})
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	done := make(chan error, 1)
	go func() { done <- w.Run(context.Background()) }()
	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() > 0 })

	eng.mu.Lock()
	eng.rootsErr = waxerr.New(waxerr.CodeNotFound, "test", "the watched library was removed")
	eng.mu.Unlock()
	select {
	case err := <-done:
		if !waxerr.Is(err, waxerr.CodeNotFound) {
			t.Fatalf("Run = %v, want CodeNotFound", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the watcher kept running after its library was removed")
	}
	if n := logs.count("watched library is gone"); n != 1 {
		t.Errorf("logged the stop %d times, want once:\n%s", n, logs.buf.String())
	}
}

// TestWatcherIdlesWithNoRootsLeft: an engine reporting no roots, as after the last
// library is removed, leaves the watcher with nothing to rescan rather than rescanning
// the roots it had, and a root registered later is followed.
func TestWatcherIdlesWithNoRootsLeft(t *testing.T) {
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{
		Interval: 20 * time.Millisecond, FullRescanInterval: -1,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() > 0 })

	eng.setRoots()
	waitFor(t, "the empty set was never taken", func() bool { return len(w.rootSet()) == 0 })
	quiet := eng.rescanCount()
	time.Sleep(100 * time.Millisecond)
	if n := eng.rescanCount(); n > quiet+1 {
		t.Fatalf("rescanned %d times with no roots left, want none past the tick that emptied the set", n-quiet)
	}

	eng.setRoots(Root{LibraryPID: "L2", Path: t.TempDir()})
	waitFor(t, "the root added later was never rescanned", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return slices.ContainsFunc(eng.rescans, func(r rescanCall) bool { return r.libPID == "L2" })
	})
}

// TestServeLiveSaysARootIsNotReachable: a root that is not there is reported once as not
// reachable, not as a failed watch with a watch-limit hint, and the live layer keeps
// serving, so the root is armed when a tick finds it back.
func TestServeLiveSaysARootIsNotReachable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mount")
	var logs lockedBuffer
	w := newWatcher(&mockEngine{}, nil, Options{})
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	u := unitOf(w, Root{LibraryPID: "L1", Path: root})
	src := newFakeSource()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.serve(ctx, src, ""); close(done) }()
	defer func() { cancel(); <-done }()
	tick := func() {
		u.nudge()
		waitFor(t, "the live layer stopped serving", func() bool { return len(u.tick) == 0 })
	}

	waitFor(t, "the absent root was never reported", func() bool { return logs.count("library root is not reachable") == 1 })
	tick()
	tick()
	if n := logs.count("library root is not reachable"); n != 1 {
		t.Errorf("reported the absent root %d times, want once until it is back", n)
	}
	if logs.count("max_user_watches") != 0 || logs.count("no filesystem watches could be armed") != 0 {
		t.Errorf("an absent root was logged as a failed watch:\n%s", logs.buf.String())
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	tick()
	waitFor(t, "the root was never armed once back", func() bool { return src.told(root, false) == 1 })
}

// TestWatcherStopsItsLiveLayerWithIt: a live watcher that stops because its library is
// gone takes its live layer down too, releasing every watch it held, though the caller's
// context is still live.
func TestWatcherStopsItsLiveLayerWithIt(t *testing.T) {
	eng := &mockEngine{}
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{Interval: 20 * time.Millisecond, FullRescanInterval: -1, Live: true})
	src := newFakeSource()
	w.openSource = func(sourceConfig) (source, error) { return src, nil }
	done := make(chan error, 1)
	go func() { done <- w.Run(context.Background()) }()
	waitFor(t, "the initial rescan never ran", func() bool { return eng.rescanCount() > 0 })

	eng.mu.Lock()
	eng.rootsErr = waxerr.New(waxerr.CodeNotFound, "test", "the watched library was removed")
	eng.mu.Unlock()
	select {
	case err := <-done:
		if !waxerr.Is(err, waxerr.CodeNotFound) {
			t.Fatalf("Run = %v, want CodeNotFound", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the watcher kept running after its library was removed")
	}
	waitFor(t, "the live layer outlived the watcher", src.closed)
}

// TestServeLiveSaysWhyARootIsOutOfReach: a root that is a file rather than a folder is
// reported with that reason, not with an empty error.
func TestServeLiveSaysWhyARootIsOutOfReach(t *testing.T) {
	root := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(root, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var logs lockedBuffer
	w := newWatcher(&mockEngine{}, nil, Options{})
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	u := unitOf(w, Root{LibraryPID: "L1", Path: root})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.serve(ctx, newFakeSource(), ""); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the root was never reported", func() bool { return logs.count("library root is not reachable") == 1 })
	if logs.count("not a directory") != 1 || logs.count("err=<nil>") != 0 {
		t.Errorf("the report does not say why:\n%s", logs.buf.String())
	}
}

// waitingSource is a source whose Remove waits until let is closed, as one that has to
// hear back from its own reader can.
type waitingSource struct {
	*fakeSource
	let      chan struct{}
	removing chan string
}

func (w *waitingSource) Remove(dir string) error {
	w.removing <- dir
	<-w.let
	return w.fakeSource.Remove(dir)
}

// TestLiveWatchUnwatchesOffItsLock: a watch is taken off the source after the folder
// set's lock is let go, so the read loop, which needs that lock, is never held up behind
// a source waiting on something the read loop itself has to do.
func TestLiveWatchUnwatchesOffItsLock(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "below"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := &waitingSource{fakeSource: newFakeSource(), let: make(chan struct{}), removing: make(chan string, 8)}
	defer close(src.let)
	lw := &liveWatch{root: root, src: src, log: quietLog}
	lw.armRoot(context.Background())
	go lw.forget(root)
	<-src.removing
	done := make(chan struct{})
	go func() { lw.watched(root); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the folder set's lock was held while the source removed a watch")
	}
}

// TestAStoppedWatchSaysNothingOfItsRoots: a root check cut off because the watch is
// stopping is no verdict on the root, so shutting down while roots are armed neither says
// a root is out of reach nor marks the live layer degraded.
func TestAStoppedWatchSaysNothingOfItsRoots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	check := fsx.RootChecker{Stat: func(string) error { <-held; return nil }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	lw := &liveWatch{root: root, src: newFakeSource(), log: quietLog, check: check}
	if n, ex := lw.armRoot(ctx); n != 0 || ex || lw.outOfReach() {
		t.Errorf("arm under a stopped watch = %d, %v, out of reach %v; want nothing armed and no verdict", n, ex, lw.outOfReach())
	}

	var logs lockedBuffer
	w := newWatcher(&mockEngine{}, nil, Options{})
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	w.rootCheck = check
	unitOf(w, Root{LibraryPID: "L1", Path: root}).serve(ctx, newFakeSource(), "")
	if logs.count("not reachable") != 0 || logs.count("could be armed") != 0 || w.Degraded() {
		t.Errorf("a stopped watch spoke of its roots (degraded %v):\n%s", w.Degraded(), logs.buf.String())
	}
}

// TestARescanThatStoppedEarlyStillRunsAnalyze: a rescan that changed the catalog and then
// stopped, canceled on request or failed, still has the analyze pass run for its changes.
func TestARescanThatStoppedEarlyStillRunsAnalyze(t *testing.T) {
	for _, stop := range []error{
		waxerr.New(waxerr.CodeCanceled, "jobs.Run", "canceled on request").WithReason(jobs.ReasonCancelRequested),
		waxerr.New(waxerr.CodeIO, "scan.Scan", "disk gone"),
	} {
		eng := &mockEngine{changed: true, rescanErr: stop}
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{Interval: time.Hour, FullRescanInterval: -1, Analyze: true})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx) }()
		deadline := time.After(5 * time.Second)
		for {
			eng.mu.Lock()
			n := eng.analyzes
			eng.mu.Unlock()
			if n > 0 {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("no analyze after a rescan that changed the catalog and ended with %v", stop)
			case <-time.After(5 * time.Millisecond):
			}
		}
		cancel()
		<-done
	}
}
