package watch

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/colespringer/waxbin/jobs"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/fsnotify/fsnotify"
)

// timedAsk is one rescan the engine was asked, at the time it began from the test's start.
type timedAsk struct {
	at      time.Duration
	lib     model.PID
	sub     string
	trigger Trigger
}

// timeline notes the rescans an engine is asked, with when each began; in a synctest
// bubble the times are exact.
type timeline struct {
	mu    sync.Mutex
	start time.Time
	asks  []timedAsk
}

func newTimeline() *timeline { return &timeline{start: time.Now()} }

func (tl *timeline) note(req Request) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	tl.asks = append(tl.asks, timedAsk{time.Since(tl.start), req.LibraryPID, req.SubPath, req.Trigger})
}

// ask notes req and lets it run, as a mockEngine's asked hook.
func (tl *timeline) ask(req Request) error {
	tl.note(req)
	return nil
}

func (tl *timeline) list() []timedAsk {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return slices.Clone(tl.asks)
}

var errBusy = waxerr.New(waxerr.CodeConflict, "test", "busy").WithReason(jobs.ReasonLeaseHeld)

// TestAScheduledRescanIsDueAnIntervalAfterTheLastScan: a root's scheduled rescan comes an
// Interval after its last whole scan ended, so a catch-up that ran longer than the
// interval is not followed by another rescan at once, as a fixed tick had it.
func TestAScheduledRescanIsDueAnIntervalAfterTheLastScan(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tl := newTimeline()
		eng := &mockEngine{asked: func(req Request) error {
			tl.note(req)
			if req.Trigger == TriggerInitial {
				time.Sleep(90 * time.Second)
			}
			return nil
		}}
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{Interval: time.Minute, RootInterval: time.Hour, FullRescanInterval: -1})
		running(t, w)
		time.Sleep(4 * time.Minute)
		want := []timedAsk{{0, "L1", "", TriggerInitial}, {150 * time.Second, "L1", "", TriggerScheduled}, {210 * time.Second, "L1", "", TriggerScheduled}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want %+v", got, want)
		}
	})
}

// TestAnotherScanPushesTheScheduledRescan: a whole scan another ran, the host's own
// (Engine.Scanned), counts as the root's last scan, so the scheduled rescan comes an
// Interval after it rather than doubling it.
func TestAnotherScanPushesTheScheduledRescan(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tl := newTimeline()
		eng := &mockEngine{asked: tl.ask}
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{Interval: time.Minute, RootInterval: time.Hour, FullRescanInterval: -1})
		running(t, w)
		time.Sleep(30 * time.Second)
		eng.setScanned("L1", time.Now())
		time.Sleep(90 * time.Second)
		want := []timedAsk{{0, "L1", "", TriggerInitial}, {90 * time.Second, "L1", "", TriggerScheduled}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want the scheduled rescan a minute after the host's scan at 30s: %+v", got, want)
		}
	})
}

// TestABusyScheduledRescanWaitsForTheHostsScan: a scheduled rescan another mutator's lease
// turned away is looked at again a RootInterval later, and when that mutator was the
// host's own scan of the root, it is not run again behind it.
func TestABusyScheduledRescanWaitsForTheHostsScan(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tl := newTimeline()
		turned := false
		eng := &mockEngine{asked: func(req Request) error {
			tl.note(req)
			if req.Trigger == TriggerScheduled && !turned {
				turned = true
				return errBusy
			}
			return nil
		}}
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{Interval: time.Minute, RootInterval: 10 * time.Second, FullRescanInterval: -1})
		running(t, w)
		time.Sleep(65 * time.Second)
		eng.setScanned("L1", time.Now()) // the host's scan that held the lease ended
		time.Sleep(65 * time.Second)
		want := []timedAsk{{0, "L1", "", TriggerInitial}, {60 * time.Second, "L1", "", TriggerScheduled}, {125 * time.Second, "L1", "", TriggerScheduled}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want %+v", got, want)
		}
	})
}

// TestIntervalZeroAsksNothingScheduled: with the scheduled rescans off the watcher still
// catches each root up, follows a root that joins, rescans a folder its events name, and
// syncs sources at the start and every SyncInterval.
func TestIntervalZeroAsksNothingScheduled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, second := t.TempDir(), t.TempDir()
		srcs := &rootSources{}
		eng := &mockEngine{}
		w := newWatcher(eng, []Root{{LibraryPID: "A", Path: first}}, Options{
			Live: true, RootInterval: time.Hour, FullRescanInterval: -1, WriteSettle: 10 * time.Millisecond,
			SyncSources: true, SyncInterval: time.Minute,
		})
		w.openSource = srcs.open
		running(t, w)
		settled(t, eng, 1)
		eng.setRoots(Root{LibraryPID: "A", Path: first}, Root{LibraryPID: "B", Path: second})
		w.Refresh()
		settled(t, eng, 2)
		srcs.fakeOf(first).events <- fsnotify.Event{Name: filepath.Join(first, "new.mp3"), Op: fsnotify.Create}
		settled(t, eng, 3)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		want := []rescanCall{{libPID: "A", trigger: TriggerInitial}, {libPID: "B", trigger: TriggerFollow}, {libPID: "A", subPath: first, trigger: TriggerLive}}
		if got := eng.rescanList(); !slices.Equal(got, want) {
			t.Errorf("rescans %+v, want %+v and nothing scheduled", got, want)
		}
		eng.mu.Lock()
		syncs := eng.syncs
		eng.mu.Unlock()
		if syncs < 5 {
			t.Errorf("synced %d times in five minutes, want the start's and one a minute", syncs)
		}
	})
}

// TestEachAskCarriesItsTrigger: the engine hears what each rescan is for: the start's
// catch-up, a scheduled rescan, the full-content one, and a root that joined.
func TestEachAskCarriesItsTrigger(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		eng := &mockEngine{}
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{Interval: time.Minute, FullRescanInterval: 90 * time.Second})
		running(t, w)
		time.Sleep(100 * time.Second)
		eng.setRoots(append(w.rootSet(), Root{LibraryPID: "L2", Path: t.TempDir()})...)
		w.Refresh()
		time.Sleep(10 * time.Second)
		want := []rescanCall{{libPID: "L1", trigger: TriggerInitial}, {libPID: "L1", trigger: TriggerScheduled},
			{libPID: "L1", force: true, trigger: TriggerFull}, {libPID: "L2", trigger: TriggerFollow}}
		if got := eng.rescanList(); !slices.Equal(got, want) {
			t.Errorf("rescans %+v, want %+v", got, want)
		}
	})
}

// TestABusyCatchUpIsAskedAgain: a catch-up another mutator's lease turned away stays owed
// and is asked again a RootInterval later, where it used to wait for a scheduled tick a
// host can now turn off.
func TestABusyCatchUpIsAskedAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tl := newTimeline()
		turned := false
		eng := &mockEngine{asked: func(req Request) error {
			tl.note(req)
			if !turned {
				turned = true
				return errBusy
			}
			return nil
		}}
		var acts activityLog
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: t.TempDir()}}, Options{RootInterval: 10 * time.Second, FullRescanInterval: -1, Notify: acts.add})
		running(t, w)
		time.Sleep(15 * time.Second)
		want := []timedAsk{{0, "L1", "", TriggerInitial}, {10 * time.Second, "L1", "", TriggerInitial}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want %+v", got, want)
		}
		if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: TriggerInitial}}) {
			t.Errorf("heartbeats %+v, want one initial, for the ask that ran", got)
		}
	})
}

// TestABusyFolderRescanIsAskedAgain: a folder rescan another mutator's lease turned away is
// kept, once however often it comes, and asked again a RootInterval later.
func TestABusyFolderRescanIsAskedAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := Root{LibraryPID: "L1", Path: t.TempDir()}
		album := filepath.Join(root.Path, "Album")
		tl := newTimeline()
		var busy atomic.Bool
		busy.Store(true)
		eng := &mockEngine{asked: func(req Request) error {
			tl.note(req)
			if req.SubPath != "" && busy.Load() {
				return errBusy
			}
			return nil
		}}
		w := newWatcher(eng, []Root{root}, Options{RootInterval: 10 * time.Second, FullRescanInterval: -1})
		running(t, w)
		time.Sleep(time.Second)
		w.reqs <- rescanReq{root: root, subPath: album}
		w.reqs <- rescanReq{root: root, subPath: album}
		time.Sleep(time.Second)
		busy.Store(false)
		time.Sleep(10 * time.Second)
		want := []timedAsk{{0, "L1", "", TriggerInitial}, {time.Second, "L1", album, TriggerLive}, {time.Second, "L1", album, TriggerLive},
			{11 * time.Second, "L1", album, TriggerLive}}
		if got := tl.list(); !slices.Equal(got, want) {
			t.Errorf("asks %+v, want %+v", got, want)
		}
	})
}

// TestManyBusyFolderRescansAskTheRootWhole: past 128 folder rescans of one root kept for
// the retry, the root is asked whole once instead.
func TestManyBusyFolderRescansAskTheRootWhole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := Root{LibraryPID: "L1", Path: t.TempDir()}
		var busy atomic.Bool
		busy.Store(true)
		eng := &mockEngine{asked: func(req Request) error {
			if req.SubPath != "" && busy.Load() {
				return errBusy
			}
			return nil
		}}
		w := newWatcher(eng, []Root{root}, Options{RootInterval: 10 * time.Second, FullRescanInterval: -1})
		running(t, w)
		time.Sleep(time.Second)
		for i := range maxKeptDirs + 1 {
			w.reqs <- rescanReq{root: root, subPath: filepath.Join(root.Path, fmt.Sprintf("Album %03d", i))}
		}
		time.Sleep(time.Second)
		busy.Store(false)
		before := eng.rescanCount()
		time.Sleep(10 * time.Second)
		if got := eng.rescanList()[before:]; !slices.Equal(got, []rescanCall{{libPID: "L1", trigger: TriggerLive}}) {
			t.Errorf("rescans after the retry %+v, want the root whole once, for live", got)
		}
	})
}

// TestTheStartSyncIsNotHeldByARootOutOfReach: a root out of reach as the watcher starts
// leaves the start's catch-up, so source sync runs once the others are caught up rather
// than waiting for its own tick.
func TestTheStartSyncIsNotHeldByARootOutOfReach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tr := &trail{}
		eng := &mockEngine{trail: tr}
		opts := quiet(false, nil)
		opts.SyncSources = true
		w := newWatcher(eng, []Root{{LibraryPID: "H", Path: t.TempDir()}, {LibraryPID: "G", Path: filepath.Join(t.TempDir(), "mount")}}, opts)
		running(t, w)
		settled(t, eng, 1)
		if got := tr.list(); !slices.Equal(got, []string{"rescan H ", "sync"}) {
			t.Errorf("trail %q, want the reachable root's catch-up, then the sync", got)
		}
	})
}

// TestAWholeAskCarriesWhatTheRootWasOwed: a scheduled or full rescan that answers what a
// root was owed, or kept after a busy lease, asks for that when it is the stronger, so a
// root the retry found back is still caught up for follow when the due timer wins the
// race to it.
func TestAWholeAskCarriesWhatTheRootWasOwed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		pass func(*Watcher, context.Context)
		owe  func(*Watcher, Root)
		want rescanCall
	}{
		{"scheduled, owed follow", (*Watcher).rescanDue, func(w *Watcher, r Root) { w.owe(r, TriggerFollow) }, rescanCall{libPID: "L1", trigger: TriggerFollow}},
		{"scheduled, kept initial", (*Watcher).rescanDue, func(w *Watcher, r Root) { w.keep(r, TriggerInitial) }, rescanCall{libPID: "L1", trigger: TriggerInitial}},
		{"full, owed follow", (*Watcher).rescanFull, func(w *Watcher, r Root) { w.owe(r, TriggerFollow) }, rescanCall{libPID: "L1", force: true, trigger: TriggerFollow}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := Root{LibraryPID: "L1", Path: t.TempDir()}
			eng := &mockEngine{}
			var acts activityLog
			w := newWatcher(eng, []Root{root}, Options{Interval: time.Minute, Notify: acts.add})
			w.sched[root] = &rootSched{last: time.Now().Add(-time.Hour)}
			tc.owe(w, root)
			tc.pass(w, context.Background())
			if got := eng.rescanList(); !slices.Equal(got, []rescanCall{tc.want}) {
				t.Errorf("rescans %+v, want %+v", got, tc.want)
			}
			if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: tc.want.trigger}}) {
				t.Errorf("heartbeats %+v, want one for %s", got, tc.want.trigger)
			}
		})
	}
}
