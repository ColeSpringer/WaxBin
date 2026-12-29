package tests

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/watch"
	"github.com/colespringer/waxbin/waxerr"
)

// watchWait bounds one wait on a running watch. A CI disk can stall for many seconds, so it
// is long, but it stays under 30s, the default for SyncInterval and for how often a watch
// reads its roots, or a test of a shorter one would pass with that one ignored.
const watchWait = 20 * time.Second

// startWait bounds the wait for the catch-up of a watch with no Interval. A stall that times
// out its first root check puts the catch-up off for 30s, so this is longer.
const startWait = time.Minute

// testWatch is a watch a test runs over a library, and what it told its hooks.
type testWatch struct {
	ended  chan struct{} // closed once Watch returned err
	err    error
	judged bool // the test has dealt with err itself

	mu       sync.Mutex
	acts     []waxbin.WatchActivity
	words    []waxbin.WatchReach
	caughtUp bool // a rescan ended with the root in reach, and no word came since
}

// startWatch runs a watch over lib, recording what it says, and stops it as the test ends,
// before an earlier cleanup closes lib. It has to end canceled then.
func startWatch(t *testing.T, lib *waxbin.Library, opts waxbin.WatchOptions) *testWatch {
	t.Helper()
	w := &testWatch{ended: make(chan struct{})}
	opts.OnActivity = func(a waxbin.WatchActivity) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.acts = append(w.acts, a)
		w.caughtUp = len(w.words) > 0 && w.words[len(w.words)-1].Reachable
	}
	opts.OnReach = func(r waxbin.WatchReach) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.words = append(w.words, r)
		w.caughtUp = false
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(w.ended)
		w.err = lib.Watch(ctx, opts)
	}()
	t.Cleanup(func() {
		cancel()
		<-w.ended
		if !w.judged && !waxerr.Is(w.err, waxerr.CodeCanceled) {
			t.Errorf("watch exit = %v, want CodeCanceled", w.err)
		}
	})
	return w
}

// waitFor polls until cond holds, for as long as within, and fails at once if the watch ends.
func (w *testWatch) waitFor(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(within)
	for !cond() {
		select {
		case <-w.ended:
			w.judged = true
			t.Fatalf("the watch ended before %s: %v", what, w.err)
		case <-deadline:
			w.mu.Lock()
			defer w.mu.Unlock()
			t.Fatalf("still waiting after %v until %s; the watch reported activity %+v and reach %+v", within, what, w.acts, w.words)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// lastWord is the latest word OnReach heard, zero for none yet.
func (w *testWatch) lastWord() waxbin.WatchReach {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.words) == 0 {
		return waxbin.WatchReach{}
	}
	return w.words[len(w.words)-1]
}

// TestWatchRefusesReadOnly confirms watch is refused on a read-only library.
func TestWatchRefusesReadOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	// Create the catalog first so a read-only open succeeds.
	openManaged(t, ctx, db, root).Close()

	ro, err := waxbin.Open(ctx, waxbin.Options{
		DBPath: db, ReadOnly: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged}},
	})
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer ro.Close()

	if err := ro.Watch(ctx, waxbin.WatchOptions{Interval: time.Second}); !waxerr.Is(err, waxerr.CodeUnsupported) {
		t.Fatalf("watch read-only: want CodeUnsupported, got %v", err)
	}
}

// TestFsMutateSharedLease confirms scan and organize run under one shared lease
// scope, so at most one filesystem mutator runs at a time (the coordination the
// watcher relies on).
func TestFsMutateSharedLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openManaged(t, ctx, db, root)

	writeFile(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3("A", "Artist", "Album", 1))
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatalf("plan organize: %v", err)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatalf("apply organize: %v", err)
	}

	jobs, err := lib.Jobs(ctx, 50)
	if err != nil {
		t.Fatalf("jobs: %v", err)
	}
	var scanScope, orgScope string
	for _, j := range jobs {
		switch j.Kind {
		case "scan":
			scanScope = j.Scope
		case "organize":
			orgScope = j.Scope
		}
	}
	if scanScope == "" || orgScope == "" {
		t.Fatalf("missing jobs: scan=%q organize=%q", scanScope, orgScope)
	}
	if scanScope != orgScope {
		t.Errorf("scan scope %q != organize scope %q; a shared fs-mutate lease is required", scanScope, orgScope)
	}
}

// TestWatchScheduledCatalogsAndReconciles runs a real watcher on a short interval:
// a dropped file is cataloged within an interval and a deleted one is reconciled to
// missing, then Ctrl-C (context cancel) exits with CodeCanceled.
func TestWatchScheduledCatalogsAndReconciles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openManaged(t, ctx, db, root)

	// Seed one file so the library is non-empty (the survival gate needs a floor).
	writeFile(t, filepath.Join(root, "seed.mp3"), testaudio.BuildMP3WithAudio("Seed", "Artist", "Album", 1, testaudio.AudioWithSeed(9)))

	w := startWatch(t, lib, waxbin.WatchOptions{Interval: 80 * time.Millisecond, FullRescanInterval: -1})

	// Drop a new file; the scheduled rescan should catalog it.
	writeFile(t, filepath.Join(root, "drop.mp3"), testaudio.BuildMP3WithAudio("Dropped", "Artist", "Album", 2, testaudio.AudioWithSeed(2)))
	w.waitFor(t, watchWait, "Dropped was cataloged", func() bool { return itemCount(t, lib, "Dropped") == 1 })

	// Delete it; the next rescan should reconcile it to missing (seed keeps the floor).
	if err := os.Remove(filepath.Join(root, "drop.mp3")); err != nil {
		t.Fatal(err)
	}
	w.waitFor(t, watchWait, "Dropped was marked missing", func() bool { return itemState(t, lib, "Dropped") == model.StateMissing })
}

// TestWatchFollowsAddRoot: a root registered while the watcher runs is followed on its
// next scheduled tick, so its files are cataloged without a restart.
func TestWatchFollowsAddRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootA, rootB := t.TempDir(), t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openManaged(t, ctx, db, rootA)

	writeFile(t, filepath.Join(rootA, "seed.mp3"), testaudio.BuildMP3WithAudio("Seed", "Artist", "Album", 1, testaudio.AudioWithSeed(9)))
	writeFile(t, filepath.Join(rootB, "later.mp3"), testaudio.BuildMP3WithAudio("Later", "Artist", "Album", 2, testaudio.AudioWithSeed(3)))

	w := startWatch(t, lib, waxbin.WatchOptions{Interval: 80 * time.Millisecond, FullRescanInterval: -1})

	w.waitFor(t, watchWait, "Seed was cataloged", func() bool { return itemCount(t, lib, "Seed") == 1 })
	if _, err := lib.AddRoot(ctx, config.Root{Path: rootB, Mode: model.ModeManaged, Profile: "waxbin-native"}); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}
	w.waitFor(t, watchWait, "Later was cataloged", func() bool { return itemCount(t, lib, "Later") == 1 })
}

// TestWatchWithNoLibraryIdlesAndFollowsAddRoot: a watch over every library starts with
// none registered and waits, so a host can build its watcher at boot, and a root added
// later is followed and cataloged without a restart.
func TestWatchWithNoLibraryIdlesAndFollowsAddRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db")})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	writeFile(t, filepath.Join(root, "later.mp3"), testaudio.BuildMP3WithAudio("Later", "Artist", "Album", 1, testaudio.AudioWithSeed(5)))

	w := startWatch(t, lib, waxbin.WatchOptions{Interval: 40 * time.Millisecond, FullRescanInterval: -1})
	select {
	case <-w.ended:
		w.judged = true
		t.Fatalf("watch with no library returned %v, want it waiting", w.err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := lib.AddRoot(ctx, config.Root{Path: root, Mode: model.ModeInPlace}); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}
	w.waitFor(t, watchWait, "Later was cataloged", func() bool { return itemCount(t, lib, "Later") == 1 })
}

// TestWatchOfAnUnknownLibrarySaysSo: a mistyped library pid is refused up front as no
// such library, not taken for one removed while the watch ran.
func TestWatchOfAnUnknownLibrarySaysSo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	err := lib.Watch(ctx, waxbin.WatchOptions{LibraryPID: "nope", Interval: time.Hour})
	if !waxerr.Is(err, waxerr.CodeNotFound) || !strings.Contains(err.Error(), "no such library: nope") {
		t.Fatalf("watch of an unknown pid = %v, want CodeNotFound naming it", err)
	}
}

func itemCount(t *testing.T, lib *waxbin.Library, title string) int {
	t.Helper()
	items, err := lib.Query(context.Background(), query.New(query.EntityItems).Where("title", query.OpIs, title).Build(), "")
	if err != nil {
		t.Fatalf("query %q: %v", title, err)
	}
	return len(items)
}

func itemState(t *testing.T, lib *waxbin.Library, title string) model.ItemState {
	t.Helper()
	items, err := lib.Query(context.Background(), query.New(query.EntityItems).Where("title", query.OpIs, title).Build(), "")
	if err != nil || len(items) == 0 {
		return ""
	}
	return items[0].State
}

// TestSidecarEditReportsChanged is the watch-mode regression guard for every route a
// .lrc change can take. No pre-existing test referenced SidecarsUpdated, so nothing
// else catches this.
//
// The failure it guards is silent: a .lrc edit changes no audio bytes, so
// ContentChanged is false and ItemCreated is false. Without ScanItemResult
// .SidecarsChanged feeding the full path's counter switch, every counter stays zero,
// the scan reports changed=false, and watch mode's downstream schedulers (analyze,
// enrich, source sync) simply stop firing on sidecar edits, with no error anywhere.
func TestSidecarEditReportsChanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openManaged(t, ctx, db, root)

	audio := filepath.Join(root, "a.mp3")
	if err := os.WriteFile(audio, testaudio.BuildMP3("A", "Band", "One", 1), 0o644); err != nil {
		t.Fatal(err)
	}
	lrc := filepath.Join(root, "a.lrc")
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("initial scan: %v", err)
	}

	writeLRC := func(body string) {
		t.Helper()
		if err := os.WriteFile(lrc, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Each destructive case starts from a known-good, already-ingested .lrc, so the
	// step under test is the only thing the catalog has left to change. (Chaining two
	// destructive steps would make the second a real no-op, since the lyrics would
	// already be gone, leaving the assertion vacuous.)
	restoreGood := func() {
		t.Helper()
		writeLRC("[00:00.00]hi\n[00:01.00]there\n")
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatal(err)
		}
	}

	// Each step edits only the .lrc; the audio bytes never change.
	steps := []struct {
		name  string
		setup func()
		mut   func()
	}{
		{"added", nil, func() { writeLRC("[00:00.00]hi\n[00:01.00]there\n") }},
		{"edited", nil, func() { writeLRC("[00:00.00]hi\n[00:02.50]changed\n[00:04.00]more\n") }},
		// The two holes that already existed before the .lrc routing change: both
		// already reached the full path and already reported changed=false.
		{"edited to nothing usable", restoreGood, func() { writeLRC("just plain text, no timestamps\n") }},
		{"vanished", restoreGood, func() {
			if err := os.Remove(lrc); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			if s.setup != nil {
				s.setup()
			}
			s.mut()
			res, err := lib.Scan(ctx, waxbin.ScanRequest{})
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			tot := res.Total
			if tot.SidecarsUpdated != 1 {
				t.Errorf("SidecarsUpdated = %d, want 1", tot.SidecarsUpdated)
			}
			if tot.ItemsUpdated != 0 || tot.ItemsCreated != 0 {
				t.Errorf("ItemsUpdated=%d ItemsCreated=%d, want 0/0: the audio bytes did not change",
					tot.ItemsUpdated, tot.ItemsCreated)
			}
			// Exactly the expression watch mode's Rescan uses to decide whether to run
			// the downstream schedulers.
			changed := tot.ItemsCreated > 0 || tot.ItemsUpdated > 0 || tot.Relinked > 0 ||
				tot.Missing > 0 || tot.SidecarsUpdated > 0
			if !changed {
				t.Error("scan reports changed=false for a sidecar edit; watch mode's downstream schedulers would be silently skipped")
			}
		})
	}
}

// lockedLog is a log sink the watcher and the scans it runs can write while a test reads it.
type lockedLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLog) count(s string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), s)
}

// removeRootPast removes a library, retrying while the watcher's own rescan holds the
// filesystem lease.
func removeRootPast(t *testing.T, lib *waxbin.Library, pid model.PID, force bool) {
	t.Helper()
	deadline := time.Now().Add(watchWait)
	for {
		_, err := lib.RemoveRoot(context.Background(), pid, waxbin.RemoveRootOptions{Force: force})
		if err == nil {
			return
		}
		if !waxerr.Is(err, waxerr.CodeConflict) || time.Now().After(deadline) {
			t.Fatalf("remove root: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWatchOfARemovedLibraryStops: a watch scoped to one library stops once that library
// is removed, saying so once, where it used to warn on every tick that it could not
// rescan it.
func TestWatchOfARemovedLibraryStops(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootA, rootB := t.TempDir(), t.TempDir()
	var logs lockedLog
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots:  []config.Root{{Path: rootA, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	writeFile(t, filepath.Join(rootB, "b.mp3"), testaudio.BuildMP3WithAudio("In B", "Artist", "Album", 1, testaudio.AudioWithSeed(7)))
	b, err := lib.AddRoot(ctx, config.Root{Path: rootB, Mode: model.ModeInPlace})
	if err != nil {
		t.Fatalf("add root: %v", err)
	}

	w := startWatch(t, lib, waxbin.WatchOptions{LibraryPID: b.PID, Interval: 40 * time.Millisecond, FullRescanInterval: -1})
	w.waitFor(t, watchWait, "In B was cataloged", func() bool { return itemCount(t, lib, "In B") == 1 })
	removeRootPast(t, lib, b.PID, false)
	select {
	case <-w.ended:
		w.judged = true
		if !waxerr.Is(w.err, waxerr.CodeNotFound) {
			t.Fatalf("watch exit = %v, want CodeNotFound", w.err)
		}
	case <-time.After(watchWait):
		t.Fatal("the watch kept running after its library was removed")
	}
	if n := logs.count("watched library is gone"); n != 1 {
		t.Errorf("logged the stop %d times, want once", n)
	}
}

// TestWatchIdlesWhenItsLastRootIsRemoved: a watch over every library whose last one is
// removed stops rescanning it, where it used to keep the stale set and warn each tick,
// and follows a root registered after.
func TestWatchIdlesWhenItsLastRootIsRemoved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootA, rootB := t.TempDir(), t.TempDir()
	var logs lockedLog
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots:  []config.Root{{Path: rootA, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	writeFile(t, filepath.Join(rootA, "a.mp3"), testaudio.BuildMP3WithAudio("In A", "Artist", "Album", 1, testaudio.AudioWithSeed(8)))
	writeFile(t, filepath.Join(rootB, "b.mp3"), testaudio.BuildMP3WithAudio("In B", "Artist", "Album", 2, testaudio.AudioWithSeed(9)))

	w := startWatch(t, lib, waxbin.WatchOptions{Interval: 40 * time.Millisecond, FullRescanInterval: -1})
	w.waitFor(t, watchWait, "In A was cataloged", func() bool { return itemCount(t, lib, "In A") == 1 })
	libs, err := lib.Libraries(ctx)
	if err != nil || len(libs) != 1 {
		t.Fatalf("libraries = %+v (err %v)", libs, err)
	}
	removeRootPast(t, lib, libs[0].PID, true)
	time.Sleep(300 * time.Millisecond)
	if n := logs.count("rescan error") + logs.count("roots unreadable"); n > 1 {
		t.Errorf("the watch warned %d times after its last root went, want it quiet", n)
	}
	if _, err := lib.AddRoot(ctx, config.Root{Path: rootB, Mode: model.ModeInPlace}); err != nil {
		t.Fatalf("add root: %v", err)
	}
	w.waitFor(t, watchWait, "In B was cataloged", func() bool { return itemCount(t, lib, "In B") == 1 })
}

// TestScannedStampsAWholeScanThatReachedTheRoot: Library.Scanned says when a library's
// last whole scan that reached its root began and ended; a scan of a folder in it, and a
// scan that found the root gone, leave it as it was.
func TestScannedStampsAWholeScanThatReachedTheRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "music")
	album := filepath.Join(root, "Album")
	writeFile(t, filepath.Join(album, "a.mp3"), testaudio.BuildMP3("A", "Artist", "Album", 1))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	libs, err := lib.Libraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid := model.UserLibraries(libs)[0].PID
	if began, ended := lib.Scanned(pid); !began.IsZero() || !ended.IsZero() {
		t.Fatalf("Scanned before any scan = %v to %v, want zero", began, ended)
	}
	before := time.Now()
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	began, ended := lib.Scanned(pid)
	if began.Before(before) || ended.Before(began) || ended.After(time.Now()) {
		t.Fatalf("Scanned after a whole scan = %v to %v, want it within the call that began at %v", began, ended, before)
	}
	asItWas := func(when string) {
		t.Helper()
		if b, e := lib.Scanned(pid); !b.Equal(began) || !e.Equal(ended) {
			t.Errorf("Scanned after %s = %v to %v, want %v to %v as it was", when, b, e, began, ended)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{LibraryPID: pid, SubPath: album}); err != nil {
		t.Fatalf("scan of the album: %v", err)
	}
	asItWas("a folder's scan")
	if err := os.Rename(root, root+".away"); err != nil {
		t.Fatal(err)
	}
	if res, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil || !res.Total.RootUnreachable {
		t.Fatalf("scan with the root away = %+v (err %v), want it out of reach", res, err)
	}
	asItWas("a scan that found the root gone")
}

// renameSoon renames from to to, trying again for a while: a scan the watch runs can hold
// a file under it open, which Windows refuses a rename for.
func renameSoon(t *testing.T, from, to string) {
	t.Helper()
	deadline := time.Now().Add(watchWait)
	for {
		err := os.Rename(from, to)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestWatchTellsTheReachOfARootMovedAwayAndBack: OnReach hears a watched root go out of
// reach when its folder is moved away and come back when it is put back, and a file that
// arrived meanwhile is cataloged once it is back.
func TestWatchTellsTheReachOfARootMovedAwayAndBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "music")
	writeFile(t, filepath.Join(root, "seed.mp3"), testaudio.BuildMP3WithAudio("Seed", "Artist", "Album", 1, testaudio.AudioWithSeed(9)))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	w := startWatch(t, lib, waxbin.WatchOptions{Interval: 200 * time.Millisecond, FullRescanInterval: -1})
	w.waitFor(t, watchWait, "the root was in reach", func() bool { return w.lastWord().Reachable })
	away := root + ".away"
	renameSoon(t, root, away)
	var gone waxbin.WatchReach
	w.waitFor(t, watchWait, "the root was gone", func() bool {
		gone = w.lastWord()
		return errors.Is(gone.Err, fs.ErrNotExist)
	})
	if gone.Root != root || gone.LibraryPID == "" || gone.Reachable {
		t.Errorf("the word for the root moved away = %+v, want it named and out of reach", gone)
	}
	writeFile(t, filepath.Join(away, "later.mp3"), testaudio.BuildMP3WithAudio("Later", "Artist", "Album", 2, testaudio.AudioWithSeed(3)))
	renameSoon(t, away, root)
	w.waitFor(t, watchWait, "the root was back", func() bool { return w.lastWord().Reachable })
	w.waitFor(t, watchWait, "Later was cataloged", func() bool { return itemCount(t, lib, "Later") == 1 })
}

// watchReach runs a watch over lib that asks for nothing once its catch-up is done, and
// waits for that, so what its OnReach hears after comes from the scans a test runs. The words
// up to then are dropped, since a slow root check adds to them.
func watchReach(t *testing.T, lib *waxbin.Library) *testWatch {
	t.Helper()
	w := startWatch(t, lib, waxbin.WatchOptions{FullRescanInterval: -1})
	w.waitFor(t, startWait, "the watch caught its root up", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.caughtUp {
			w.words = nil
		}
		return w.caughtUp
	})
	return w
}

// heard checks the words since the catch-up that name root by their reasons: "" for a root in
// reach. A word for another root is passed over, since the watch reads its roots again in time.
func (w *testWatch) heard(t *testing.T, when, root string, want ...model.RootReason) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	var got []model.RootReason
	for _, r := range w.words {
		if r.Root != root {
			continue
		}
		got = append(got, r.Reason)
		if r.Reachable != (r.Reason == "") || r.LibraryPID == "" {
			t.Errorf("%s: word %+v, want its library named, and a reason with a root out of reach alone", when, r)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: OnReach heard %q of %s, want %q", when, got, root, want)
	}
}

// TestAScanBesideAWatchReachesOnReach: a scan a host runs while a watch runs tells the
// watch what it found of the root, so OnReach hears of a drive unplugged from its mount
// point, whose empty folder passes a stat, as that scan ends, and hears it is back as the
// next one does, with no look of the watch's own in between.
func TestAScanBesideAWatchReachesOnReach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	song, data := filepath.Join(root, "seed.mp3"), testaudio.BuildMP3WithAudio("Seed", "Artist", "Album", 1, testaudio.AudioWithSeed(9))
	writeFile(t, song, data)
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	watched := watchReach(t, lib)
	if err := os.Remove(song); err != nil {
		t.Fatal(err)
	}
	if res, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil || res.Total.RootReason != model.RootEmpty {
		t.Fatalf("scan of the emptied root = %+v (err %v), want it out of reach as empty", res, err)
	}
	watched.heard(t, "after a scan found the root empty", root, model.RootEmpty)
	writeFile(t, song, data)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan of the root back: %v", err)
	}
	watched.heard(t, "after a scan found it back", root, model.RootEmpty, "")
}

// TestAScanAfterARelocateSaysNothingOfTheOldRoot: a drive back at another mount point is
// relocated and scanned while a watch runs. Until the watch reads its roots again it holds
// the old folder, which that scan did not read, so OnReach does not hear it is back.
func TestAScanAfterARelocateSaysNothingOfTheOldRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	old, now := filepath.Join(base, "old"), filepath.Join(base, "new")
	writeFile(t, filepath.Join(old, "seed.mp3"), testaudio.BuildMP3WithAudio("Seed", "Artist", "Album", 1, testaudio.AudioWithSeed(9)))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), old)
	watched := watchReach(t, lib)
	renameSoon(t, old, now)
	res, err := lib.Scan(ctx, waxbin.ScanRequest{})
	if err != nil || res.Total.RootReason != model.RootGone {
		t.Fatalf("scan of the root moved away = %+v (err %v), want it gone", res, err)
	}
	watched.heard(t, "after a scan found the old root gone", old, model.RootGone)
	if err := lib.RelocateRoot(ctx, res.Total.LibraryPID, now); err != nil {
		t.Fatalf("relocate: %v", err)
	}
	if res, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil || res.Total.RootUnreachable {
		t.Fatalf("scan of the relocated root = %+v (err %v), want it in reach", res, err)
	}
	watched.heard(t, "after a scan of the new root", old, model.RootGone)
}

// TestWatchWithTheIntervalOffKeepsSyncing: with the scheduled rescans off a watch still
// catches its root up, and source sync keeps its own cadence, so a file dropped into the
// inbox is imported within a sync interval.
func TestWatchWithTheIntervalOffKeepsSyncing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, inbox := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "seed.mp3"), testaudio.BuildMP3WithAudio("Seed", "Artist", "Album", 1, testaudio.AudioWithSeed(9)))
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}, Inbox: []string{inbox}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	drop := func(title string, track int) {
		writeFile(t, filepath.Join(inbox, title+".mp3"), testaudio.BuildMP3WithAudio(title, "Artist", "Album", track, testaudio.AudioWithSeed(byte(2+track))))
	}
	// A watch syncs once as it starts, whatever the interval, so the file that shows the
	// interval is one dropped after that sync took the first.
	drop("First", 2)
	w := startWatch(t, lib, waxbin.WatchOptions{FullRescanInterval: -1, SyncSources: true, SyncInterval: 50 * time.Millisecond})
	w.waitFor(t, startWait, "Seed and First were cataloged", func() bool {
		return itemCount(t, lib, "Seed") == 1 && itemCount(t, lib, "First") == 1
	})
	drop("Second", 3)
	w.waitFor(t, watchWait, "Second was cataloged", func() bool { return itemCount(t, lib, "Second") == 1 })
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.acts) == 0 || slices.ContainsFunc(w.acts, func(a waxbin.WatchActivity) bool {
		return a.Trigger == watch.TriggerScheduled || a.Trigger == watch.TriggerFull
	}) {
		t.Errorf("activity %+v, want the catch-up and no scheduled rescan", w.acts)
	}
}
