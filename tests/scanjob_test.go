package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testpath"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// scanJob reads the row a scan ran under.
func scanJob(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID) *model.Job {
	t.Helper()
	j, err := lib.Job(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// writeSong writes a track of its own audio.
func writeSong(t *testing.T, path string, seed byte) {
	t.Helper()
	title := strings.TrimSuffix(filepath.Base(path), ".mp3")
	writeFile(t, path, testaudio.BuildMP3WithAudio(title, "Band", "Record", int(seed), testaudio.AudioWithSeed(seed)))
}

// openRoots opens a library over in-place roots and returns their pids in order.
func openRoots(t *testing.T, ctx context.Context, opts waxbin.Options, roots ...string) (*waxbin.Library, []model.PID) {
	t.Helper()
	for _, r := range roots {
		opts.Roots = append(opts.Roots, config.Root{Path: r, Mode: model.ModeInPlace, Profile: "waxbin-native"})
	}
	opts.DBPath = filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	libs, err := lib.Libraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pids := make([]model.PID, len(roots))
	for i, r := range roots {
		for _, l := range libs {
			if l.DisplayRoot == r {
				pids[i] = l.PID
			}
		}
	}
	return lib, pids
}

// TestAScanJobSaysWhatItWasAsked: a scan's row holds what it was asked to walk and how, for a
// scan of every library, of one folder, and one submitted as a job, so a host reading the
// rows can tell which of them covered a folder.
func TestAScanJobSaysWhatItWasAsked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeSong(t, filepath.Join(root, "Band", "one.mp3"), 1)
	lib, pids := openRoots(t, ctx, waxbin.Options{}, root)
	for _, c := range []struct {
		name string
		req  waxbin.ScanRequest
		want string
	}{
		{"every library", waxbin.ScanRequest{}, `{}`},
		{"one folder", waxbin.ScanRequest{LibraryPID: pids[0], SubPath: "Band", Force: true},
			`{"libraryPid":"` + string(pids[0]) + `","subPath":"Band","force":true}`},
		{"every switch", waxbin.ScanRequest{LibraryPID: pids[0], ForceReconcile: true, ReResolve: true, IgnoreLocks: true, AdoptStampedPIDs: true},
			`{"libraryPid":"` + string(pids[0]) + `","adoptStampedPids":true,"forceReconcile":true,"ignoreLocks":true,"reResolve":true}`},
	} {
		res, err := lib.Scan(ctx, c.req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		started, err := lib.StartScan(ctx, c.req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		waitForJobDone(t, ctx, lib, started)
		for how, pid := range map[string]model.PID{"scan": res.JobPID, "job": started} {
			j := scanJob(t, ctx, lib, pid)
			var got waxbin.ScanParams
			if err := json.Unmarshal([]byte(j.Params), &got); err != nil || got != waxbin.ScanParams(c.req) || j.Params != c.want {
				t.Errorf("%s, %s: params %s (err %v), want %s", c.name, how, j.Params, err, c.want)
			}
		}
	}
}

// TestAnAbsoluteSubPathPicksItsLibrary: a folder named by its whole path is scanned in the
// library whose root holds it, whichever root that is, and its row names that library. One
// no root holds is refused, and so is one in the podcast library, before a job starts; a
// relative sub-path names a folder under each root, as before.
func TestAnAbsoluteSubPathPicksItsLibrary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second, podcasts := t.TempDir(), t.TempDir(), t.TempDir()
	folder := filepath.Join(second, "Band")
	writeSong(t, filepath.Join(first, "Band", "one.mp3"), 1)
	writeSong(t, filepath.Join(folder, "two.mp3"), 2)
	lib, pids := openRoots(t, ctx, waxbin.Options{Podcasts: config.PodcastConfig{Dir: podcasts}}, first, second)

	res, err := lib.Scan(ctx, waxbin.ScanRequest{SubPath: folder})
	if err != nil {
		t.Fatalf("scan of %s: %v", folder, err)
	}
	if len(res.Runs) != 1 || res.Runs[0].LibraryPID != pids[1] || res.Total.ItemsCreated != 1 {
		t.Errorf("scan = %+v, want the second library's folder alone", res)
	}
	started, err := lib.StartScan(ctx, waxbin.ScanRequest{SubPath: folder})
	if err != nil {
		t.Fatalf("job over %s: %v", folder, err)
	}
	waitForJobDone(t, ctx, lib, started)
	for how, pid := range map[string]model.PID{"scan": res.JobPID, "job": started} {
		j := scanJob(t, ctx, lib, pid)
		var got waxbin.ScanParams
		if err := json.Unmarshal([]byte(j.Params), &got); err != nil || got.LibraryPID != pids[1] || got.SubPath != folder ||
			j.TargetType != "library" || j.TargetPID != pids[1] {
			t.Errorf("%s: params %s on %s:%s (err %v), want the second library and the folder", how, j.Params, j.TargetType, j.TargetPID, err)
		}
	}

	before, err := lib.Jobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(t.TempDir(), "Band"): "outside every library root",
		filepath.Join(podcasts, "Show"):    "podcast library",
	} {
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{SubPath: path}); !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("scan of %s = %v, want it refused as %s", path, err, want)
		}
		if _, err := lib.StartScan(ctx, waxbin.ScanRequest{SubPath: path}); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("job over %s = %v, want CodeInvalid", path, err)
		}
	}
	if after, err := lib.Jobs(ctx, 10); err != nil || len(after) != len(before) {
		t.Errorf("jobs %d -> %d (err %v), want none started by a refused scan", len(before), len(after), err)
	}

	res, err = lib.Scan(ctx, waxbin.ScanRequest{SubPath: "Band"})
	if err != nil || len(res.Runs) != 2 || res.Total.AudioFiles != 2 {
		t.Errorf("scan of Band = %+v (err %v), want the folder under each root", res, err)
	}
}

// TestAnIdleScanRecordsWhatItCouldNotReach: a scan that changed nothing records a result only
// when it met something its row's params would otherwise claim it covered: a root out of
// reach, files it did not find and held or left with their book, a file or folder it could
// not read, or a sub-path that is gone or behind a link. A row with none covered it all.
func TestAnIdleScanRecordsWhatItCouldNotReach(t *testing.T) {
	t.Parallel()
	unreadable := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
		if f, err := os.Open(path); err == nil {
			f.Close()
			t.Skip("this user can read anything (root, or Windows)")
		}
	}
	remove := func(t *testing.T, paths ...string) {
		t.Helper()
		for _, p := range paths {
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name string
		do   func(t *testing.T, root string) // after a first scan of a.mp3, b.mp3, c.mp3 and Side/d.mp3
		sub  string
		says func(scan.Result) bool // nil when the scan is to record nothing
		book bool                   // the first scan finds Book/01.m4b to Book/03.m4b too
	}{
		{"nothing met", func(*testing.T, string) {}, "", nil, true},
		{"nothing met in a folder", func(*testing.T, string) {}, "Side", nil, false},
		{"a book lost a part", func(t *testing.T, root string) { remove(t, filepath.Join(root, "Book", "03.m4b")) }, "",
			func(r scan.Result) bool { return r.PartsGone == 1 && r.MissingHeld == 0 && r.Missing == 0 }, true},
		{"a book's folder alone, short of a part", func(t *testing.T, root string) { remove(t, filepath.Join(root, "Book", "03.m4b")) }, "Book",
			func(r scan.Result) bool { return r.PartsGone == 1 }, true},
		{"the root stands empty", func(t *testing.T, root string) {
			remove(t, filepath.Join(root, "a.mp3"), filepath.Join(root, "b.mp3"), filepath.Join(root, "c.mp3"), filepath.Join(root, "Side"))
		}, "", func(r scan.Result) bool {
			return r.RootUnreachable && r.RootReason == model.RootEmpty && r.MissingHeld == 4
		}, false},
		{"most files are gone", func(t *testing.T, root string) {
			remove(t, filepath.Join(root, "a.mp3"), filepath.Join(root, "b.mp3"), filepath.Join(root, "c.mp3"))
		}, "", func(r scan.Result) bool { return r.MissingHeld == 3 && !r.RootUnreachable }, false},
		{"a file cannot be read", func(t *testing.T, root string) {
			// A new file, since a cataloged one of the same size and time is not opened.
			writeSong(t, filepath.Join(root, "new.mp3"), 9)
			unreadable(t, filepath.Join(root, "new.mp3"))
		}, "", func(r scan.Result) bool { return r.Errored == 1 && r.WalkErrors == 0 }, false},
		{"a folder cannot be read", func(t *testing.T, root string) { unreadable(t, filepath.Join(root, "Side")) }, "",
			func(r scan.Result) bool { return r.WalkErrors == 1 && r.Errored == 0 }, false},
		{"the sub-path was never there", func(*testing.T, string) {}, "Typo",
			func(r scan.Result) bool { return r.SubPathGone }, false},
		{"the sub-path is behind a link", func(t *testing.T, root string) {
			away := t.TempDir()
			writeSong(t, filepath.Join(away, "e.mp3"), 5)
			testpath.Symlink(t, away, filepath.Join(root, "Linked"))
		}, "Linked", func(r scan.Result) bool { return r.SubPathLinked }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root := t.TempDir()
			for i, name := range []string{"a", "b", "c", filepath.Join("Side", "d")} {
				writeSong(t, filepath.Join(root, name+".mp3"), byte(i+1))
			}
			for n := 1; c.book && n <= 3; n++ {
				librivoxPart(t, filepath.Join(root, "Book", fmt.Sprintf("%02d.m4b", n)), n)
			}
			lib, pids := openRoots(t, ctx, waxbin.Options{}, root)
			scanLib(t, ctx, lib)
			c.do(t, root)
			req := waxbin.ScanRequest{LibraryPID: pids[0], SubPath: c.sub}
			if _, err := lib.Scan(ctx, req); err != nil {
				t.Fatal(err)
			}
			// The scan after says it again, since what it met is still so.
			res, err := lib.Scan(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if res.Total.Changed() {
				t.Fatalf("scan = %+v, want nothing changed", res.Total)
			}
			j := scanJob(t, ctx, lib, res.JobPID)
			if j.State != model.JobDone {
				t.Fatalf("job = %s %q, want it done", j.State, j.Error)
			}
			if c.says == nil {
				if j.Result != "" {
					t.Errorf("result = %s, want none", j.Result)
				}
				return
			}
			if j.Result == "" {
				t.Fatal("the row has no result, which reads as a scan that covered everything")
			}
			if got := scanJobResult(t, ctx, lib, res.JobPID); !c.says(got) {
				t.Errorf("result = %s, want it to say what the scan met", j.Result)
			}
		})
	}
}
