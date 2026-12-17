package watch

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxbin/waxerr"
	"github.com/fsnotify/fsnotify"
)

// askLog is an Options.Ignore that ignores the paths ending in one of names and records
// every path it is asked about.
type askLog struct {
	mu    sync.Mutex
	asked []string
	names []string
}

func (a *askLog) ignore(path string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, path)
	return slices.Contains(a.names, filepath.Base(path))
}

func (a *askLog) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

// TestIgnoredEventsScheduleNothing: an event at or below a folder the host ignores, or
// below the litter a system leaves (Synology's @eaDir, netatalk's .AppleDouble) or its
// recycle bin, or for such a file (a resource fork, Finder's view file), schedules
// nothing, so a host's own probe file, a NAS indexer or a deletion into the bin does not
// rescan the library; an event beside them does.
func TestIgnoredEventsScheduleNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	asks := &askLog{names: []string{".host-probe", "Incoming"}}
	w := newWatcher(&mockEngine{}, nil, Options{WriteSettle: 10 * time.Millisecond, Ignore: asks.ignore})
	u := unitOf(w, Root{LibraryPID: "L1", Path: root})
	src := newFakeSource()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.serve(ctx, src, ""); close(done) }()
	defer func() { cancel(); <-done }()

	for _, p := range []string{
		filepath.Join(root, ".host-probe"),
		filepath.Join(root, "Incoming", "Album", "01.flac"),
		filepath.Join(root, "Album", "@eaDir", "01.flac", "SYNOINDEX_MEDIA_INFO"),
		filepath.Join(root, "Album", "._01.flac"),
		filepath.Join(root, "Album", ".AppleDouble", "01.flac"),
		filepath.Join(root, "Album", ".DS_Store"),
		filepath.Join(root, "$RECYCLE.BIN", "S-1-5-21-1004", "$RA1B2C3.flac"),
		filepath.Join(root, "Album", "01.flac"),
	} {
		src.events <- fsnotify.Event{Name: p, Op: fsnotify.Create}
	}
	select {
	case r := <-w.reqs:
		if r.subPath != filepath.Join(root, "Album") {
			t.Fatalf("first rescan %+v, want the album beside what is ignored", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no rescan for the change beside what is ignored")
	}
	select {
	case r := <-w.reqs:
		t.Fatalf("an ignored change scheduled %+v", r)
	case <-time.After(200 * time.Millisecond):
	}
	if slices.Contains(asks.list(), root) {
		t.Error("the root itself was asked whether it is ignored")
	}
}

// TestAnIgnoredFolderIsNotArmed: a folder the host ignores, or one a system leaves or
// keeps, takes no watch, nor does anything below it, where @eaDir took one in every album
// folder and a bin one in each folder it holds.
func TestAnIgnoredFolderIsNotArmed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	album := filepath.Join(root, "Album")
	mkdirs(t, filepath.Join(album, "@eaDir", "01.flac"), filepath.Join(album, ".AppleDouble"), filepath.Join(root, "Incoming", "New"),
		filepath.Join(root, "$RECYCLE.BIN", "S-1-5-21-1004"), filepath.Join(root, "#recycle", "Album"))
	asks := &askLog{names: []string{"Incoming"}}
	src := newFakeSource()
	lw := &liveWatch{src: src, log: quietLog, root: root, ignore: asks.ignore}
	lw.armRoot(context.Background())
	if got := slices.Sorted(slices.Values(src.adds)); !slices.Equal(got, []string{root, album}) {
		t.Errorf("armed %q, want the root and the album alone", got)
	}
	if slices.Contains(asks.list(), root) {
		t.Error("the root itself was asked whether it is ignored")
	}
}

// TestFolderSourceSaysNothingOfAnIgnoredEntry: the folder source lists a folder for what
// changed in it, so a file or folder it is told to pass over arriving changes nothing it
// reports, where a Finder view file landing in a root read as the root written.
func TestFolderSourceSaysNothingOfAnIgnoredEntry(t *testing.T) {
	t.Parallel()
	r, root := newFolderRigIgnoring(t, hostIgnores), t.TempDir()
	r.add(root)
	writeFile(t, filepath.Join(root, ".DS_Store"))
	writeFile(t, filepath.Join(root, "._01.flac"))
	writeFile(t, filepath.Join(root, ".host-probe"))
	mkdirs(t, filepath.Join(root, "@eaDir"), filepath.Join(root, ".host-cache"))
	wantEvents(t, r.settle(r.note(root, noteWritten)))
	writeFile(t, filepath.Join(root, "01.flac"))
	wantEvents(t, r.settle(r.note(root, noteWritten)), event(root, fsnotify.Write))
}

// hostIgnores is a host's Options.Ignore that names its own files.
func hostIgnores(path string) bool { return strings.HasPrefix(filepath.Base(path), ".host-") }

// TestFolderLookPassesOverIgnoredEntries: a folder whose only change is an ignored file
// looks the same, so it settles rather than waits on a Finder view file being written.
func TestFolderLookPassesOverIgnoredEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "01.flac"))
	before := folderLook(dir, hostIgnores)
	writeFile(t, filepath.Join(dir, ".DS_Store"))
	writeFile(t, filepath.Join(dir, ".host-probe"))
	if folderLook(dir, hostIgnores) != before {
		t.Error("an ignored file changed the folder's look")
	}
}

// TestAPanickingIgnoreEndsRun: Options.Ignore is the host's code run on the watcher's
// goroutines, so a panic in it ends Run with CodeInternal rather than the process.
func TestAPanickingIgnoreEndsRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := newFakeSource()
	opts := quiet(true, nil)
	opts.Ignore = func(path string) bool {
		if filepath.Base(path) == "boom" {
			panic("ignore " + path)
		}
		return false
	}
	w := newWatcher(&mockEngine{}, []Root{{LibraryPID: "L1", Path: root}}, opts)
	w.openSource = func(sourceConfig) (source, error) { return src, nil }
	run := running(t, w)
	waitFor(t, "the root was never armed", func() bool { return src.told(root, false) == 1 })
	src.events <- fsnotify.Event{Name: filepath.Join(root, "boom"), Op: fsnotify.Create}
	select {
	case <-run.done:
		if !waxerr.Is(run.err, waxerr.CodeInternal) {
			t.Fatalf("Run = %v, want CodeInternal", run.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run went on after the host's Ignore panicked")
	}
}
