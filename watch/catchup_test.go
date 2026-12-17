package watch

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// quiet is a watcher's options with the scheduled rescans and root reads an hour away, so
// what a test sees comes from the catch-up and the live events alone.
func quiet(live bool, acts *activityLog) Options {
	o := Options{Interval: time.Hour, RootInterval: time.Hour, FullRescanInterval: -1, Live: live, WriteSettle: 10 * time.Millisecond}
	if acts != nil {
		o.Notify = acts.add
	}
	return o
}

// settled waits until the engine has rescanned n times, then a little more, so a rescan
// owed twice would show, and until every goroutine waits. It runs in a synctest bubble,
// whose clock stands while the watcher works, so a slow or starved CPU cannot outrun it.
func settled(t *testing.T, eng *mockEngine, n int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("never %d rescans", n), func() bool { return eng.rescanCount() >= n })
	time.Sleep(50 * time.Millisecond)
	synctest.Wait()
}

// TestCatchUpWithoutLiveIsAtOnce: with no live events each root's catch-up rescan runs as
// the watcher starts, once each.
func TestCatchUpWithoutLiveIsAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		eng := &mockEngine{}
		var acts activityLog
		w := newWatcher(eng, []Root{{LibraryPID: "A", Path: "/a"}, {LibraryPID: "B", Path: "/b"}}, quiet(false, &acts))
		running(t, w)
		settled(t, eng, 2)
		if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "A"}, {libPID: "B"}}) {
			t.Errorf("rescans %+v, want each root once", got)
		}
		if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "initial"}, {Trigger: "initial"}}) {
			t.Errorf("heartbeats %+v, want two initial", got)
		}
	})
}

// TestCatchUpWaitsForTheArm: with live events a root's catch-up rescan waits for its
// arm, the order with no gap in which a change goes unseen, and comes once.
func TestCatchUpWaitsForTheArm(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		album := filepath.Join(root, "Album")
		mkdirs(t, album)
		tr := &trail{}
		hs := &heldSource{fakeSource: newFakeSource(), dir: root, holding: make(chan struct{}), let: make(chan struct{})}
		hs.trail = tr
		eng := &mockEngine{trail: tr}
		var acts activityLog
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, quiet(true, &acts))
		w.openSource = func(sourceConfig) (source, error) { return hs, nil }
		running(t, w)
		<-hs.holding
		time.Sleep(50 * time.Millisecond)
		if n := eng.rescanCount(); n != 0 {
			t.Fatalf("rescanned %d times before the root's arm ended", n)
		}
		close(hs.let)
		settled(t, eng, 1)
		if got, want := tr.list(), []string{"add " + root, "add " + album, "rescan L1 "}; !slices.Equal(got, want) {
			t.Errorf("trail %q, want the arm then one rescan %q", got, want)
		}
		if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "initial"}}) {
			t.Errorf("heartbeats %+v, want one initial", got)
		}
	})
}

// catchUpOnce runs a live watcher over root, its source opened by open, and checks the
// root is rescanned whole once, for initial, after whatever its arm added.
func catchUpOnce(t *testing.T, root string, max int, open func(tr *trail) func(sourceConfig) (source, error)) []string {
	t.Helper()
	tr := &trail{}
	eng := &mockEngine{trail: tr}
	var acts activityLog
	opts := quiet(true, &acts)
	opts.MaxWatchDirs = max
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, opts)
	w.openSource = open(tr)
	w.liveRetry = []time.Duration{time.Hour}
	running(t, w)
	settled(t, eng, 1)
	steps := tr.list()
	if got := slices.DeleteFunc(slices.Clone(steps), func(s string) bool { return s[:4] == "add " }); !slices.Equal(got, []string{"rescan L1 "}) {
		t.Errorf("rescans %q, want the root once", got)
	}
	if steps[len(steps)-1] != "rescan L1 " {
		t.Errorf("trail %q, want the rescan after the arm", steps)
	}
	if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "initial"}}) {
		t.Errorf("heartbeats %+v, want one initial", got)
	}
	return steps
}

// fakeOpen opens src for every root, noting its adds on the trail.
func fakeOpen(src *fakeSource) func(tr *trail) func(sourceConfig) (source, error) {
	return func(tr *trail) func(sourceConfig) (source, error) {
		src.trail = tr
		return func(sourceConfig) (source, error) { return src, nil }
	}
}

// TestCatchUpAfterAnArmThatHitTheCap: an arm that stopped at the watch cap has ended all
// the same, and the root is caught up once, after it.
func TestCatchUpAfterAnArmThatHitTheCap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		mkdirs(t, filepath.Join(root, "a"), filepath.Join(root, "b"))
		catchUpOnce(t, root, 1, fakeOpen(newFakeSource()))
	})
}

// TestCatchUpOfARootOutOfReach: a root not there when armed is caught up once, which the
// scan reads as a root out of reach.
func TestCatchUpOfARootOutOfReach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		if steps := catchUpOnce(t, filepath.Join(t.TempDir(), "mount"), 0, fakeOpen(newFakeSource())); len(steps) != 1 {
			t.Errorf("trail %q, want no add for a root out of reach", steps)
		}
	})
}

// TestCatchUpWhenNoSourceOpens: a root no source serves, its open refused for want of
// descriptors, is caught up once at once.
func TestCatchUpWhenNoSourceOpens(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catchUpOnce(t, t.TempDir(), 0, func(*trail) func(sourceConfig) (source, error) {
			return func(sourceConfig) (source, error) { return nil, syscall.EMFILE }
		})
	})
}

// TestCatchUpAfterASessionThatEndedMidArm: a session that ran out of descriptors partway
// through its arm has ended its arm, and the root is caught up once, after it.
func TestCatchUpAfterASessionThatEndedMidArm(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root, _ := spentTree(t)
		src := &spentSource{fakeSource: newFakeSource(), failFrom: 2, err: syscall.EMFILE}
		steps := catchUpOnce(t, root, 0, func(tr *trail) func(sourceConfig) (source, error) {
			src.trail = tr
			return func(sourceConfig) (source, error) { return src, nil }
		})
		if !src.closed() || len(steps) != 3 {
			t.Errorf("closed %v, trail %q; want the session ended after two adds", src.closed(), steps)
		}
	})
}

// TestARootBackFromAnOutageIsCaughtUpForFollow: a root out of reach as the watcher starts
// is caught up then, and again once a tick finds it back and arms it, for follow, which
// tells the engine the root came back.
func TestARootBackFromAnOutageIsCaughtUpForFollow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "mount")
		tr := &trail{}
		src := newFakeSource()
		src.trail = tr
		eng := &mockEngine{trail: tr}
		var acts activityLog
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, quiet(true, &acts))
		w.openSource = func(sourceConfig) (source, error) { return src, nil }
		running(t, w)
		settled(t, eng, 1)
		mkdirs(t, root)
		w.Refresh()
		settled(t, eng, 2)
		if got, want := tr.list(), []string{"rescan L1 ", "add " + root, "rescan L1 "}; !slices.Equal(got, want) {
			t.Errorf("trail %q, want %q", got, want)
		}
		if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "initial"}, {Trigger: "follow"}}) {
			t.Errorf("heartbeats %+v, want initial then follow", got)
		}
	})
}

// TestAFolderArmedAgainIsRescanned: a folder whose watch the source let go is armed again
// on the tick and rescanned, as a folder that arrived is, since what changed in it while
// it was unwatched raised no event.
func TestAFolderArmedAgainIsRescanned(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		vault := filepath.Join(root, "Vault")
		mkdirs(t, vault)
		src := newFakeSource()
		eng := &mockEngine{}
		var acts activityLog
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, quiet(true, &acts))
		w.openSource = func(sourceConfig) (source, error) { return src, nil }
		running(t, w)
		settled(t, eng, 1)
		src.lose(vault)
		w.Refresh()
		settled(t, eng, 2)
		if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1"}, {libPID: "L1", subPath: vault}}) {
			t.Errorf("rescans %+v, want the catch-up, then the folder armed again", got)
		}
		if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "initial"}, {Trigger: "live"}}) {
			t.Errorf("heartbeats %+v, want initial then live", got)
		}
	})
}

// TestManyFoldersArmedAgainRescanTheRoot: past 64 folders armed again on one tick, the
// root is rescanned once in place of each folder.
func TestManyFoldersArmedAgainRescanTheRoot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		var lost []string
		for i := range 65 {
			lost = append(lost, filepath.Join(root, fmt.Sprintf("Album %02d", i)))
		}
		mkdirs(t, lost...)
		src := newFakeSource()
		eng := &mockEngine{}
		var acts activityLog
		w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: root}}, quiet(true, &acts))
		w.openSource = func(sourceConfig) (source, error) { return src, nil }
		running(t, w)
		settled(t, eng, 1)
		src.lose(lost...)
		w.Refresh()
		settled(t, eng, 2)
		if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1"}, {libPID: "L1"}}) {
			t.Errorf("rescans %+v, want the root again in place of 65 folders", got)
		}
		if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "initial"}, {Trigger: "live"}}) {
			t.Errorf("heartbeats %+v, want initial then live", got)
		}
	})
}

// TestARootOwedTwiceIsRescannedOnce: a root owed again before its rescan ran is rescanned
// once, with one heartbeat for the stronger reason.
func TestARootOwedTwiceIsRescannedOnce(t *testing.T) {
	t.Parallel()
	eng := &mockEngine{}
	var acts activityLog
	w := newWatcher(eng, []Root{{LibraryPID: "L1", Path: "/lib"}}, quiet(false, &acts))
	w.setRoots([]Root{{LibraryPID: "L1", Path: "/lib"}})
	root := Root{LibraryPID: "L1", Path: "/lib"}
	w.owe(root, triggerLive)
	w.owe(root, triggerFollow)
	w.owe(root, triggerLive)
	if !w.rescanOwed(context.Background()) {
		t.Error("a root was still owed after its rescan")
	}
	if got := eng.rescanList(); !slices.Equal(got, []rescanCall{{libPID: "L1"}}) {
		t.Errorf("rescans %+v, want one", got)
	}
	if got := acts.list(); !slices.Equal(got, []Activity{{Trigger: "follow"}}) {
		t.Errorf("heartbeats %+v, want one follow", got)
	}
}

// TestTheStartSyncsSourcesAfterEveryRootsCatchUp: the sync at the start waits for every
// root's catch-up, so a large root still arming is not held up behind the feed downloads
// a small root's quick catch-up would otherwise set off.
func TestTheStartSyncsSourcesAfterEveryRootsCatchUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		small, large := t.TempDir(), t.TempDir()
		hs := &heldSource{fakeSource: newFakeSource(), dir: large, holding: make(chan struct{}), let: make(chan struct{})}
		var letOnce sync.Once
		let := func() { letOnce.Do(func() { close(hs.let) }) }
		t.Cleanup(let)
		srcs := &rootSources{make: func(root string) source {
			if root == large {
				return hs
			}
			return newFakeSource()
		}}
		tr := &trail{}
		eng := &mockEngine{trail: tr}
		opts := quiet(true, nil)
		opts.SyncSources = true
		w := newWatcher(eng, []Root{{LibraryPID: "S", Path: small}, {LibraryPID: "B", Path: large}}, opts)
		w.openSource = srcs.open
		running(t, w)
		<-hs.holding
		settled(t, eng, 1)
		if got := tr.list(); !slices.Equal(got, []string{"rescan S "}) {
			t.Fatalf("trail %q while the large root arms, want the small root's catch-up alone", got)
		}
		let()
		settled(t, eng, 2)
		waitFor(t, "the start never synced sources", func() bool { return slices.Contains(tr.list(), "sync") })
		if got := tr.list(); !slices.Equal(got, []string{"rescan S ", "rescan B ", "sync"}) {
			t.Errorf("trail %q, want both catch-ups, then one sync", got)
		}
	})
}

// TestTheCatchUpAnalyzesOnceForRootsCaughtUpTogether: roots caught up together are
// measured in one analyze pass after their rescans, where one pass after each kept a
// second library's changes waiting behind the first's analyze.
func TestTheCatchUpAnalyzesOnceForRootsCaughtUpTogether(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tr := &trail{}
		eng := &mockEngine{changed: true, trail: tr}
		opts := quiet(false, nil)
		opts.Analyze = true
		w := newWatcher(eng, []Root{{LibraryPID: "A", Path: "/a"}, {LibraryPID: "B", Path: "/b"}}, opts)
		running(t, w)
		settled(t, eng, 2)
		waitFor(t, "the catch-up never analyzed", func() bool { return slices.Contains(tr.list(), "analyze") })
		time.Sleep(50 * time.Millisecond)
		if got := tr.list(); !slices.Equal(got, []string{"rescan A ", "rescan B ", "analyze"}) {
			t.Errorf("trail %q, want both rescans, then one analyze", got)
		}
	})
}

// TestAStartWithNoRootsSyncsSourcesAtOnce: with no root to catch up, the start's sync runs
// at once rather than waiting for the first scheduled tick.
func TestAStartWithNoRootsSyncsSourcesAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		eng := &mockEngine{}
		opts := quiet(false, nil)
		opts.SyncSources = true
		w := newWatcher(eng, nil, opts)
		running(t, w)
		waitFor(t, "a start with no roots never synced sources", func() bool {
			eng.mu.Lock()
			defer eng.mu.Unlock()
			return eng.syncs == 1
		})
	})
}
