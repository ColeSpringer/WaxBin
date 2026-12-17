package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/fsnotify/fsnotify"
)

// reachLog collects the words a watcher's Reach hook hears.
type reachLog struct {
	mu    sync.Mutex
	words []Reach
}

func (l *reachLog) add(r Reach) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.words = append(l.words, r)
}

func (l *reachLog) list() []Reach {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.words)
}

// states lists whether each word said the root was in reach.
func (l *reachLog) states() []bool {
	var out []bool
	for _, r := range l.list() {
		out = append(out, r.Reachable)
	}
	return out
}

// errEmptyRoot is what a scan reports of a root standing empty where it knows files.
var errEmptyRoot = fmt.Errorf("the library root is empty where the catalog knows files: %w", fsx.ErrEmpty)

// TestTheReachHookHearsAFirstWordAndEachChange: a root's reach is told when first found
// and each time it changes: the scheduled look finds the root gone and asks nothing, and
// the retry finds it back and owes it a follow rescan.
func TestTheReachHookHearsAFirstWordAndEachChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "music")
		mkdirs(t, root)
		tl := newTimeline()
		eng := &mockEngine{asked: tl.ask}
		var words reachLog
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, Options{
			Interval: time.Minute, RootInterval: 10 * time.Second, FullRescanInterval: -1, Reach: words.add,
		})
		running(t, w)
		time.Sleep(30 * time.Second)
		if err := os.Rename(root, root+".away"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(45 * time.Second) // the scheduled look at 60s and the retry at 70s find it gone
		if err := os.Rename(root+".away", root); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second) // the retry at 80s finds it back
		if got := words.list(); len(got) != 3 || !got[0].Reachable || got[1].Reachable || !errors.Is(got[1].Err, fs.ErrNotExist) || !got[2].Reachable {
			t.Errorf("words %+v, want in reach, gone, in reach", got)
		}
		want := []timedAsk{{0, "L1", "", TriggerInitial}, {80 * time.Second, "L1", "", TriggerFollow}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want %+v", got, want)
		}
	})
}

// TestReachWordsKeepTheirOrder: the hook hears one word at a time, in the order they were
// noted, so a word noted while the hook still takes the one before waits for it.
func TestReachWordsKeepTheirOrder(t *testing.T) {
	t.Parallel()
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	var mu sync.Mutex
	var got []bool
	entered, hold := make(chan struct{}), make(chan struct{})
	w := newWatcher(&mockEngine{}, []Root{root}, Options{Reach: func(r Reach) {
		mu.Lock()
		got = append(got, r.Reachable)
		first := len(got) == 1
		mu.Unlock()
		if first {
			close(entered)
			<-hold
		}
	}})
	go w.noteReach(root, reachWord{err: fs.ErrNotExist})
	<-entered
	done := make(chan struct{})
	go func() { w.noteReach(root, reachWord{}); close(done) }()
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	early := len(got)
	mu.Unlock()
	close(hold)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if early != 1 || !slices.Equal(got, []bool{false, true}) {
		t.Errorf("the hook heard %d words before the first returned, %v in all; want one, then out of reach and back", early, got)
	}
}

// TestARootOutOfReachIsAskedNothingUntilItIsBack: with no live events and the scheduled
// rescans off, a root out of reach is asked neither its catch-up nor the full-content
// rescan, and the retry that finds it back owes it a follow rescan.
func TestARootOutOfReachIsAskedNothingUntilItIsBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "mount")
		tl := newTimeline()
		eng := &mockEngine{asked: tl.ask}
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, Options{RootInterval: 10 * time.Second, FullRescanInterval: 30 * time.Second})
		running(t, w)
		time.Sleep(45 * time.Second) // the catch-up at the start and the full rescan at 30s find it gone
		mkdirs(t, root)
		time.Sleep(10 * time.Second) // the retry at 50s finds it back
		want := []timedAsk{{50 * time.Second, "L1", "", TriggerFollow}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want %+v", got, want)
		}
	})
}

// TestALiveRootOutOfReachIsAskedNothingUntilItIsBack: with live events, a root out of
// reach is asked neither its catch-up nor a folder's rescan, and is caught up for follow
// after the tick that finds it back arms it.
func TestALiveRootOutOfReachIsAskedNothingUntilItIsBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := Root{LibraryPID: "L1", Path: filepath.Join(t.TempDir(), "mount")}
		tr := &trail{}
		src := newFakeSource()
		src.trail = tr
		eng := &mockEngine{trail: tr}
		var words reachLog
		opts := quiet(true, nil)
		opts.Interval, opts.Reach = 0, words.add
		w := newWatcher(eng, []Root{root}, opts)
		w.openSource = func(sourceConfig) (source, error) { return src, nil }
		running(t, w)
		settled(t, eng, 0)
		w.reqs <- rescanReq{root: root, subPath: filepath.Join(root.Path, "Album")}
		settled(t, eng, 0)
		mkdirs(t, root.Path)
		w.Refresh()
		settled(t, eng, 1)
		if got, want := tr.list(), []string{"add " + root.Path, "rescan L1 "}; !slices.Equal(got, want) {
			t.Errorf("trail %q, want the arm, then the root caught up", got)
		}
		if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1", trigger: TriggerFollow}}) {
			t.Errorf("rescans %+v, want one follow", got)
		}
		if got := words.states(); !slices.Equal(got, []bool{false, true}) {
			t.Errorf("words %v, want out of reach, then back", got)
		}
	})
}

// TestAnArmedRootThatStopsAnsweringIsToldWithinATick: a root whose stat stops answering
// keeps its watch, as a network mount's inotify watch does, and the next tick tells the
// hook all the same; a folder's rescan is turned away meanwhile, and the root is caught up
// once it answers again.
func TestAnArmedRootThatStopsAnsweringIsToldWithinATick(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := Root{LibraryPID: "L1", Path: t.TempDir()}
		var down atomic.Bool
		eng := &mockEngine{}
		var words reachLog
		opts := quiet(true, nil)
		opts.Reach = words.add
		w := newWatcher(eng, []Root{root}, opts)
		src := newFakeSource()
		w.openSource = func(sourceConfig) (source, error) { return src, nil }
		w.rootCheck = fsx.RootChecker{Stat: func(path string) error {
			if down.Load() {
				return errors.New("the server does not answer")
			}
			return fsx.RootUnreachable(path)
		}}
		running(t, w)
		settled(t, eng, 1)
		down.Store(true)
		w.Refresh()
		settled(t, eng, 1)
		if got := words.states(); !slices.Equal(got, []bool{true, false}) {
			t.Fatalf("words %v after a tick of a root that stopped answering, want in reach, then out", got)
		}
		w.reqs <- rescanReq{root: root, subPath: filepath.Join(root.Path, "Album")}
		settled(t, eng, 1)
		down.Store(false)
		w.Refresh()
		settled(t, eng, 2)
		if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1", trigger: TriggerInitial}, {libPID: "L1", trigger: TriggerFollow}}) {
			t.Errorf("rescans %+v, want the catch-up and a follow once it answered, and no folder's", got)
		}
		if n := src.told(root.Path, false); n != 1 {
			t.Errorf("the root was armed %d times, want its watch kept", n)
		}
	})
}

// TestAnEmptyMountPointStaysOutOfReach: a root a scan found standing empty passes a stat on
// every tick, as a mount point without its drive does, and stays out of reach without
// another word until its folder holds something, when it is caught up.
func TestAnEmptyMountPointStaysOutOfReach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w, eng, words, root := emptyRig(t)
		writeFile(t, filepath.Join(root.Path, "song.mp3"))
		eng.setAway("L1", nil)
		w.Refresh()
		settled(t, eng, 2)
		if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1", trigger: TriggerInitial}, {libPID: "L1", trigger: TriggerFollow}}) {
			t.Errorf("rescans %+v, want the catch-up, then a follow once the folder held something", got)
		}
		if got := words.states(); !slices.Equal(got, []bool{true, false, true}) {
			t.Errorf("words %v, want in reach, out, back", got)
		}
	})
}

// TestAWholeScanThatReachedAnEmptyRootLiftsItsHold: a library emptied on purpose, which a
// host's forced scan reconciled, stands in reach again though its folder holds nothing,
// and is not scanned again at once, that scan having answered what it missed.
func TestAWholeScanThatReachedAnEmptyRootLiftsItsHold(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w, eng, words, _ := emptyRig(t)
		time.Sleep(time.Second)
		eng.setAway("L1", nil)
		eng.setScanned("L1", time.Now())
		w.Refresh()
		settled(t, eng, 1)
		if got := words.states(); !slices.Equal(got, []bool{true, false, true}) {
			t.Errorf("words %v, want in reach, out, back", got)
		}
		if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1", trigger: TriggerInitial}}) {
			t.Errorf("rescans %+v, want the catch-up alone", got)
		}
	})
}

// emptyRig runs a live watcher over an empty root whose catch-up scan finds it standing
// empty, and checks that ticks with the folder still empty say nothing more.
func emptyRig(t *testing.T) (*Watcher, *mockEngine, *reachLog, Root) {
	t.Helper()
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	eng := &mockEngine{}
	eng.setAway("L1", errEmptyRoot)
	words := &reachLog{}
	opts := quiet(true, nil)
	opts.Reach = words.add
	w := newWatcher(eng, []Root{root}, opts)
	w.openSource = func(sourceConfig) (source, error) { return newFakeSource(), nil }
	running(t, w)
	settled(t, eng, 1)
	for range 3 {
		w.Refresh()
		settled(t, eng, 1)
	}
	if got := words.list(); len(got) != 2 || !got[0].Reachable || got[1].Reachable || !errors.Is(got[1].Err, fsx.ErrEmpty) {
		t.Fatalf("words %+v after ticks over an empty root, want in reach, then empty once", got)
	}
	return w, eng, words, root
}

// TestACheckBegunBeforeAScansWordSaysNothingOverIt: a stat that began before a scan found
// the root standing empty, and passed, says nothing over the scan's word.
func TestACheckBegunBeforeAScansWordSaysNothingOverIt(t *testing.T) {
	t.Parallel()
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	statting, let := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w := newWatcher(&mockEngine{}, []Root{root}, Options{})
	w.rootCheck = fsx.RootChecker{Timeout: time.Hour, Stat: func(string) error {
		once.Do(func() { close(statting) })
		<-let
		return nil
	}}
	done := make(chan error)
	go func() {
		_, err := w.look(context.Background(), root)
		done <- err
	}()
	<-statting
	w.noteReach(root, reachWord{err: errEmptyRoot, scan: true, at: time.Now()})
	close(let)
	if err := <-done; err != nil {
		t.Fatalf("the check = %v, want it to pass", err)
	}
	if w.inReach(root) {
		t.Error("a stat begun before the scan's word put the root back in reach")
	}
}

// TestARootMovedAwaySchedulesNothingAboveIt: the root's own rename or attribute change
// rescans no folder, where it scheduled the root's parent, which lies outside the library
// and which the scan refuses; the tick finds where the root went.
func TestARootMovedAwaySchedulesNothingAboveIt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	deb := newDebouncer(time.Hour, func(string) {})
	defer deb.stop()
	for _, op := range []fsnotify.Op{fsnotify.Rename, fsnotify.Chmod} {
		src := newFakeSource()
		lw := &liveWatch{root: root, src: src, log: quietLog}
		lw.armRoot(context.Background())
		lw.handle(deb, fsnotify.Event{Name: root, Op: op})
		lw.spill(deb, fsnotify.Event{Name: root, Op: op})
		if dirs := pending(deb); len(dirs) != 0 {
			t.Errorf("%v of the root scheduled rescans of %v, want none", op, dirs)
		}
	}
}

// TestAScheduledLookThatFindsARootBackAsksForFollow: the scheduled look that finds a root
// back, with an ask turned away while it was not, asks its catch-up for follow, as the
// retry does, whichever of the two comes first.
func TestAScheduledLookThatFindsARootBackAsksForFollow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "music")
		mkdirs(t, root)
		tl := newTimeline()
		eng := &mockEngine{asked: tl.ask}
		var acts activityLog
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, Options{
			Interval: 10 * time.Second, RootInterval: time.Hour, FullRescanInterval: -1, Notify: acts.add,
		})
		running(t, w)
		time.Sleep(5 * time.Second)
		if err := os.Rename(root, root+".away"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second) // the scheduled look at 10s finds it gone
		if err := os.Rename(root+".away", root); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second) // the one at 20s finds it back
		want := []timedAsk{{0, "L1", "", TriggerInitial}, {20 * time.Second, "L1", "", TriggerFollow}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want %+v", got, want)
		}
		if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: TriggerInitial}, {Trigger: TriggerFollow}}) {
			t.Errorf("heartbeats %+v, want initial, then follow", got)
		}
	})
}

// TestNoReachWordAfterRunReturns: a word a live unit notes as the watch stops, its look
// done just before the end, reaches no hook once Run has returned, since a host may let go
// of what the hook writes to then.
func TestNoReachWordAfterRunReturns(t *testing.T) {
	t.Parallel()
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	var words reachLog
	w := newWatcher(&mockEngine{}, []Root{root}, Options{Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Reach: words.add})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- w.Run(ctx) }()
	waitFor(t, "the root's first word never came", func() bool { return len(words.list()) == 1 })
	cancel()
	<-done
	w.reachMu.Lock()
	gen := w.reach[root].gen // a look that began after the last scan's word
	w.reachMu.Unlock()
	w.noteReach(root, reachWord{err: fs.ErrNotExist, gen: gen})
	if got := words.list(); len(got) != 1 {
		t.Errorf("words %+v, want none after Run returned", got)
	}
}

// TestABusyAskOfARootBackKeepsItsCatchUp: a full or scheduled rescan whose look finds a
// root back, after an ask was turned away while it was not, keeps the root's follow for
// the retry when a busy lease turns it away too, where the catch-up waited for the next
// full cycle.
func TestABusyAskOfARootBackKeepsItsCatchUp(t *testing.T) {
	t.Parallel()
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	turned := false
	eng := &mockEngine{asked: func(Request) error {
		if !turned {
			turned = true
			return errBusy
		}
		return nil
	}}
	w := newWatcher(eng, []Root{root}, Options{FullRescanInterval: -1})
	w.noteReach(root, reachWord{err: fs.ErrNotExist}) // the root went away
	w.refuse(root)                                    // and an ask was turned away
	ctx := context.Background()
	w.rescanFull(ctx)
	w.retry(ctx)
	for !w.rescanOwed(ctx) {
	}
	want := []rescanCall{{libPID: "L1", force: true, trigger: TriggerFollow}, {libPID: "L1", trigger: TriggerFollow}}
	if got := eng.rescanList(); !slices.Equal(got, want) {
		t.Errorf("rescans %+v, want the busy follow, then the follow again", got)
	}
}

// TestAHostsScanOfARootBackAnswersWhatItMissed: a root back from an outage that a whole
// scan of the host's own reached since it went away is not caught up again behind it.
func TestAHostsScanOfARootBackAnswersWhatItMissed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "music")
		mkdirs(t, root)
		tl := newTimeline()
		eng := &mockEngine{asked: tl.ask}
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, Options{
			Interval: time.Minute, RootInterval: 10 * time.Second, FullRescanInterval: -1,
		})
		running(t, w)
		time.Sleep(30 * time.Second)
		if err := os.Rename(root, root+".away"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(35 * time.Second) // the scheduled look at 60s finds it gone
		if err := os.Rename(root+".away", root); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		eng.setScanned("L1", time.Now()) // the host scanned it once it was back
		time.Sleep(20 * time.Second)     // the retries at 70s and 80s find it back
		if got, want := tl.list(), []timedAsk{{0, "L1", "", TriggerInitial}}; !slices.Equal(got, want) {
			t.Errorf("asks %+v, want the catch-up at the start alone", got)
		}
	})
}

// TestARootOutOfReachIsWarnedOfOnce: a root a scan found out of reach was warned of by
// the scan, so the watcher says it at info; one its own check found gone it warns of.
func TestARootOutOfReachIsWarnedOfOnce(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	scanned, checked := Root{LibraryPID: "L1", Path: t.TempDir()}, Root{LibraryPID: "L2", Path: t.TempDir()}
	w := newWatcher(&mockEngine{}, []Root{scanned, checked}, Options{})
	w.log = slog.New(slog.NewTextHandler(&logs, nil))
	w.noteReach(scanned, reachWord{err: errEmptyRoot, scan: true, at: time.Now()})
	w.noteReach(checked, reachWord{err: fs.ErrNotExist})
	if logs.count("level=INFO msg=\"watch: library root is not reachable") != 1 || logs.count("level=WARN msg=\"watch: library root is not reachable") != 1 {
		t.Errorf("want the scan's word at info and the check's at warn:\n%s", logs.buf.String())
	}
}

// TestARetryDoesNotWaitOnAHungRoot: the retry looks at roots out of reach off the main
// loop, so one whose server stops answering does not hold up every other root's rescans
// for the length of its check each root interval.
func TestARetryDoesNotWaitOnAHungRoot(t *testing.T) {
	t.Parallel()
	root := Root{LibraryPID: "L1", Path: t.TempDir()}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	w := newWatcher(&mockEngine{}, []Root{root}, Options{})
	w.noteReach(root, reachWord{err: fs.ErrNotExist})
	w.rootCheck = fsx.RootChecker{Timeout: time.Hour, Stat: func(string) error { <-release; return nil }}
	done := make(chan struct{})
	go func() { w.retry(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the retry waited on a root whose check does not answer")
	}
}
