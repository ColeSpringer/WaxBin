package waxbin

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
)

// crash is what a cut import panics with, standing in for the process dying there.
type crash struct{}

// cutImport is an importer's store and cataloger that die at one step of the file numbered at,
// counted from 1.
type cutImport struct {
	*sqlite.Store
	*scan.Scanner
	step   string
	at     int
	placed int
}

func (c *cutImport) dies(step string) {
	if c.step == step && c.placed == c.at {
		panic(crash{})
	}
}

func (c *cutImport) RecordImport(ctx context.Context, in model.ImportPending) error {
	c.placed++
	err := c.Store.RecordImport(ctx, in)
	c.dies("recorded")
	return err
}

func (c *cutImport) ScanFileWith(ctx context.Context, lib *model.Library, path string, opts scan.FileOptions) (*scan.Result, *model.ScanItemResult, error) {
	c.dies("moved")
	res, out, err := c.Scanner.ScanFileWith(ctx, lib, path, opts)
	c.dies("cataloged")
	return res, out, err
}

func (c *cutImport) ImportLanded(ctx context.Context, pid, file model.PID, outcome string) error {
	err := c.Store.ImportLanded(ctx, pid, file, outcome)
	c.dies("landed")
	return err
}

// TestAnImportCutOffIsFinishedAtTheNextOpen: a server that dies while an import runs, at any step
// of a file, has the import finished when it opens again. A file that had left its staging
// folder is cataloged as the import would have, under the kind it forced, with its origin, its
// book, its lyrics and the name it was staged under; one that had not is still staged, no part
// of a copy left in the library. The batch ends, counting what landed and saying what became of
// each file that did.
func TestAnImportCutOffIsFinishedAtTheNextOpen(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		step   string
		asCopy bool
		// left is what a copy across volumes had written of the second file when it died, "" for
		// nothing, "part" or "whole", and away says the staging volume is not there at the next
		// open.
		left   string
		away   bool
		landed int
	}{
		{step: "recorded", landed: 1},
		{step: "recorded", left: "part", landed: 1},
		{step: "recorded", left: "whole", landed: 1},
		{step: "recorded", asCopy: true, left: "part", landed: 1},
		{step: "recorded", asCopy: true, left: "whole", landed: 2},
		{step: "recorded", left: "part", away: true, landed: 1},
		{step: "recorded", left: "whole", away: true, landed: 2},
		{step: "recorded", asCopy: true, left: "part", away: true, landed: 1},
		{step: "moved", landed: 2},
		{step: "cataloged", landed: 2},
		{step: "cataloged", asCopy: true, landed: 2},
		{step: "landed", landed: 2},
	} {
		name := c.step + " " + c.left
		if c.asCopy {
			name += " copy"
		}
		if c.away {
			name += " away"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, staging := t.TempDir(), t.TempDir()
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
				Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			var files []AcquiredFile
			for i := 1; i <= 2; i++ {
				p := filepath.Join(staging, "disc "+string(rune('0'+i)), "upload.mp3")
				stageBytes(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Artist: "Somebody", Album: "Else", Audio: testaudio.AudioWithSeed(byte(i))}))
				stageBytes(t, filepath.Join(filepath.Dir(p), "upload.cue"), []byte("not a sheet"))
				files = append(files, AcquiredFile{Path: p, Part: i})
			}
			res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: "https://example.test/v",
				Copy: c.asCopy, Book: &AcquiredBook{Title: "Dune", Author: "Frank Herbert", Parts: 2}})
			if err != nil || res.Plan.Importable() != 2 {
				t.Fatalf("plan = %+v (err %v)", res, err)
			}
			runCut(t, ctx, lib, &cutImport{step: c.step, at: 2}, res.Plan)
			second := res.Plan.Actions[1]
			if c.left != "" {
				b, err := os.ReadFile(second.Src)
				if err != nil {
					t.Fatal(err)
				}
				if c.left == "part" {
					stageBytes(t, fsx.PartOf(second.Dst), b[:len(b)/2])
				} else {
					stageBytes(t, second.Dst, b)
				}
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if c.away {
				if err := os.Rename(staging, staging+" away"); err != nil {
					t.Fatal(err)
				}
			}

			if lib, err = openSeeded(t, ctx, opts); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			batches, err := lib.ImportBatches(ctx, 0)
			if err != nil || len(batches) != 1 || batches[0].State != model.ImportCrashed || batches[0].Imported != c.landed || batches[0].FinishedAt == 0 {
				t.Fatalf("batches = %+v (err %v), want one ended as crashed with %d landed", batches, err, c.landed)
			}
			sayFilesLanded(t, ctx, lib, batches[0].PID, res.Plan.Actions[:c.landed])
			if cut, err := lib.store.CutOffImports(ctx); err != nil || len(cut) != 0 {
				t.Errorf("still cut off: %+v (err %v)", cut, err)
			}
			if c.away {
				if err := os.Rename(staging+" away", staging); err != nil {
					t.Fatal(err)
				}
			}
			if pathOnDisk(fsx.PartOf(second.Dst)) {
				t.Error("a piece of the file is left in the library")
			}
			landed := c.landed == 2
			if pathOnDisk(second.Dst) != landed || pathOnDisk(second.Src) != (c.asCopy || !landed || c.away) {
				t.Errorf("in the library %v, staged %v; want landed %v", pathOnDisk(second.Dst), pathOnDisk(second.Src), landed)
			}
			if !landed {
				if _, err := lib.store.FileByPath(ctx, []byte(second.Dst)); err == nil {
					t.Error("the file that never landed is in the catalog")
				}
				again, err := lib.ImportAcquired(ctx, files[1], model.KindBook, AcquiredMeta{Book: &AcquiredBook{Title: "Dune", Author: "Frank Herbert", Parts: 2}})
				if err != nil || again.Plan.Importable() != 1 {
					t.Errorf("imported again = %+v (err %v), want nothing in its way", again, err)
				}
				return
			}
			f, err := lib.store.FileByPath(ctx, []byte(second.Dst))
			if err != nil {
				t.Fatal(err)
			}
			item, ref, err := lib.store.FileOwner(ctx, f.PID)
			if err != nil {
				t.Fatal(err)
			}
			v, err := lib.Get(ctx, item)
			if err != nil || v.Kind != model.KindBook || v.Title != "Dune" || ref.Position != model.PartPosition(0, 2) {
				t.Errorf("item = %+v at %d (err %v), want part 2 of the book it was assigned", v, ref.Position, err)
			}
			if a, err := lib.Acquisition(ctx, item); err != nil || a.SourceURL != "https://example.test/v" || a.SourceType != model.SourceYouTube {
				t.Errorf("origin = %+v (err %v), want the import's", a, err)
			}
			if !c.away && !pathOnDisk(second.Dst[:len(second.Dst)-len(".mp3")]+".cue") {
				t.Error("the file's sidecar did not follow it")
			}
		})
	}
}

// sayFilesLanded fails unless a cut-off batch says what became of each of the files that landed: where
// it was staged, where it is, its row and its item, and that the first part made the book the
// second joined.
func sayFilesLanded(t *testing.T, ctx context.Context, lib *Library, batch model.PID, landed []inbox.Action) {
	t.Helper()
	got, err := lib.ImportBatchFiles(ctx, batch)
	if err != nil || len(got) != len(landed) {
		t.Fatalf("files of the batch = %+v (err %v), want %d", got, err, len(landed))
	}
	verdicts := []scan.Verdict{scan.VerdictCreated, scan.VerdictJoined}
	for i, a := range landed {
		f, err := lib.store.FileByPath(ctx, []byte(a.Dst))
		if err != nil {
			t.Fatal(err)
		}
		item, _, err := lib.store.FileOwner(ctx, f.PID)
		if err != nil {
			t.Fatal(err)
		}
		want := inbox.FileOutcome{Path: a.Dst, Src: a.Src, FilePID: f.PID, ItemPID: item, EssenceHash: f.EssenceHash, Verdict: verdicts[i], Assigned: true}
		if !reflect.DeepEqual(got[i], want) {
			t.Errorf("file %d of the batch = %+v, want %+v", i+1, got[i], want)
		}
	}
}

// TestABatchSaysWhatItLandedWhereItsReportDidNot: a batch still running names the files it has
// cataloged so far. One that ran to its end handed its report to whoever ran it and names none,
// and a pid of no batch is refused.
func TestABatchSaysWhatItLandedWhereItsReportDidNot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, err := openSeeded(t, ctx, Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	staging := t.TempDir()
	plan := func(names ...string) *inbox.Plan {
		t.Helper()
		var files []AcquiredFile
		for _, name := range names {
			p := filepath.Join(staging, name+".mp3")
			stageBytes(t, p, testaudio.BuildMP3WithAudio("Song "+name, "A", "R", 0, testaudio.AudioWithSeed(name[0])))
			files = append(files, AcquiredFile{Path: p})
		}
		res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, AcquiredMeta{})
		if err != nil || res.Plan.Importable() != len(names) {
			t.Fatalf("plan = %+v (err %v)", res, err)
		}
		return res.Plan
	}
	done, err := lib.ApplyImport(ctx, plan("a", "b"))
	if err != nil || done.Imported != 2 {
		t.Fatalf("import = %+v (err %v)", done, err)
	}
	if got, err := lib.ImportBatchFiles(ctx, done.BatchPID); err != nil || len(got) != 0 {
		t.Errorf("files of a batch that ended = %+v (err %v), want none", got, err)
	}
	cut := plan("c", "d")
	runCut(t, ctx, lib, &cutImport{step: "moved", at: 2}, cut)
	running, err := lib.ImportBatches(ctx, 1)
	if err != nil || len(running) != 1 || running[0].State != model.ImportRunning {
		t.Fatalf("batches = %+v (err %v), want the last running", running, err)
	}
	if got, err := lib.ImportBatchFiles(ctx, running[0].PID); err != nil || len(got) != 1 || got[0].Src != cut.Actions[0].Src || got[0].Verdict != scan.VerdictCreated {
		t.Errorf("files of a batch that runs = %+v (err %v), want the one it has cataloged", got, err)
	}
	if _, err := lib.ImportBatchFiles(ctx, "01NOSUCHBATCH"); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("no such batch: err = %v, want CodeNotFound", err)
	}
}

// leftOfAnImport lists what an item holds that an import or an approval of it gave: the fields
// edited, looked up or locked, its origin and its lyrics.
func leftOfAnImport(t *testing.T, ctx context.Context, lib *Library, item model.PID) []string {
	t.Helper()
	prov, err := lib.Provenance(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range prov {
		out = append(out, p.Field)
	}
	if a, err := lib.Acquisition(ctx, item); err == nil {
		out = append(out, "from "+a.SourceURL)
	} else if !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatal(err)
	}
	if ly, err := lib.Lyrics(ctx, item); err == nil && ly.HasContent() {
		out = append(out, "lyrics")
	}
	return out
}

// TestACutOffImportTakenBackLeavesNothing: an import a later open finished is taken back as any is,
// from when it took the file up. With its drive away at the first open, a scan has cataloged the
// file by then, and somebody has edited it; or the crash came after the catalog had the file and
// ahead of the import's own record of that.
func TestACutOffImportTakenBackLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"moved", "cataloged"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, staging := filepath.Join(t.TempDir(), "drive"), t.TempDir()
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			reopen := func() {
				t.Helper()
				if err := lib.Close(); err != nil {
					t.Fatal(err)
				}
				if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
			}
			src := filepath.Join(staging, "a.mp3")
			stageBytes(t, src, testaudio.BuildMP3WithAudio("Song", "Artist", "Album", 1, testaudio.AudioWithSeed(1)))
			stageBytes(t, filepath.Join(staging, "a.lrc"), []byte("[00:00.00]words"))
			res, err := lib.ImportAcquired(ctx, AcquiredFile{Path: src}, model.KindBook, AcquiredMeta{SourceURL: "https://example.test/v"})
			if err != nil {
				t.Fatal(err)
			}
			runCut(t, ctx, lib, &cutImport{step: step, at: 1}, res.Plan)
			owner := func() (item, file model.PID) {
				t.Helper()
				f, err := lib.store.FileByPath(ctx, []byte(res.Plan.Actions[0].Dst))
				if err != nil {
					t.Fatal(err)
				}
				if item, _, err = lib.store.FileOwner(ctx, f.PID); err != nil {
					t.Fatal(err)
				}
				return item, f.PID
			}
			if step == "moved" {
				if err := lib.Close(); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(root, root+" away"); err != nil {
					t.Fatal(err)
				}
				if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
				if err := os.Rename(root+" away", root); err != nil {
					t.Fatal(err)
				}
				if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
					t.Fatal(err)
				}
				item, _ := owner()
				if err := lib.EditField(ctx, item, "comment", "approved", EditOptions{Lock: model.LockOn}); err != nil {
					t.Fatal(err)
				}
			}
			reopen()
			item, file := owner()
			if left := leftOfAnImport(t, ctx, lib, item); len(left) < 2 {
				t.Fatalf("the item holds %q ahead of the take-back, want what the import gave it", left)
			}
			back, err := lib.TakeBack(ctx, []inbox.TakeBackFile{{FilePID: file, Dst: src}})
			if err != nil || back.Taken != 1 {
				t.Fatalf("taken back = %+v (err %v)", back, err)
			}
			if left := leftOfAnImport(t, ctx, lib, item); len(left) != 0 {
				t.Errorf("left on the item: %q, want nothing of the import", left)
			}
		})
	}
}

// TestACutOffImportSaysWhatItBroughtBack: the audio of a song deleted for good comes in again and
// the server dies over it, before the catalog has the file or just after. Either way the batch
// says which song the file brought back.
func TestACutOffImportSaysWhatItBroughtBack(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"moved", "cataloged", "landed"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			src := filepath.Join(t.TempDir(), "a.mp3")
			plan := func() *AcquiredResult {
				t.Helper()
				stageBytes(t, src, testaudio.BuildMP3WithAudio("Song", "A", "R", 1, testaudio.AudioWithSeed(1)))
				res, err := lib.ImportAcquired(ctx, AcquiredFile{Path: src}, model.KindTrack, AcquiredMeta{})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			first, err := lib.ApplyImport(ctx, plan().Plan)
			if err != nil || first.Imported != 1 {
				t.Fatalf("import = %+v (err %v)", first, err)
			}
			song := first.Files[0].ItemPID
			gone, err := lib.PlanDeletePIDs(ctx, []model.PID{song}, model.DeletePermanent)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lib.ApplyDelete(ctx, gone); err != nil {
				t.Fatal(err)
			}
			again := plan()
			if again.Restores != song {
				t.Fatalf("the plan restores %q, want %s", again.Restores, song)
			}
			runCut(t, ctx, lib, &cutImport{step: step, at: 1}, again.Plan)
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			b, err := lib.ImportBatches(ctx, 1)
			if err != nil || len(b) != 1 || b[0].State != model.ImportCrashed {
				t.Fatalf("batches = %+v (err %v), want the last crashed", b, err)
			}
			got, err := lib.ImportBatchFiles(ctx, b[0].PID)
			if err != nil || len(got) != 1 || got[0].ItemPID != song || got[0].Restores != song || got[0].Verdict != scan.VerdictRevived {
				t.Errorf("files of the batch = %+v (err %v), want one that brought %s back", got, err, song)
			}
		})
	}
}

// TestAFolderImportCutOffTakesItsCoverAlong: the cover of a staging folder waits for the batch's
// audio to have landed, so a crash over the last file, or once that is cataloged, still leaves it
// to be placed, and the folder to be removed.
func TestAFolderImportCutOffTakesItsCoverAlong(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"moved", "landed"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			folderCutOffAt(t, step)
		})
	}
}

// folderCutOffAt has an import of a staging folder holding one song and a cover die at step, and
// checks what the next open makes of it.
func folderCutOffAt(t *testing.T, step string) {
	t.Helper()
	ctx := context.Background()
	root, staging := t.TempDir(), t.TempDir()
	opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Inbox: []string{staging},
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
	lib, err := openSeeded(t, ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	folder := filepath.Join(staging, "Upload")
	stageBytes(t, filepath.Join(folder, "03 One & Only.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Artist: "A", Album: "R", Audio: testaudio.AudioWithSeed(1)}))
	stageBytes(t, filepath.Join(folder, "cover.jpg"), []byte("jpeg"))
	plan, err := lib.PlanImport(ctx, ImportRequest{Source: staging})
	if err != nil {
		t.Fatal(err)
	}
	runCut(t, ctx, lib, &cutImport{step: step, at: 1}, plan)
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	if lib, err = openSeeded(t, ctx, opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	if !pathOnDisk(filepath.Join(root, "A", "R", "cover.jpg")) || pathOnDisk(folder) || !pathOnDisk(staging) {
		t.Errorf("cover placed %v, staging folder left %v, inbox kept %v", pathOnDisk(filepath.Join(root, "A", "R", "cover.jpg")), pathOnDisk(folder), pathOnDisk(staging))
	}
	f, err := lib.store.FileByPath(ctx, []byte(plan.Actions[0].Dst))
	if err != nil {
		t.Fatal(err)
	}
	item, _, err := lib.store.FileOwner(ctx, f.PID)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := lib.Get(ctx, item); err != nil || v.Title != "One & Only" || v.TrackNo != 3 {
		t.Errorf("item = %+v (err %v), want the names it was staged under", v, err)
	}
}

// TestAnImportFinishedLateFindsItsFilesWhereTheyAre: a folder's import dies over its second song, and
// the drive is away at the next open. Once it is back a scan takes that song in, and both are
// moved by an organize, or deleted through the catalog or by hand, before a later open finishes the
// batch. The folder's cover goes where the songs are, and stays staged with no song to hold it. The
// song the crash caught has its origin by then, and is among the files the batch names, one that
// brought a song back included. An import that copies leaves every file staged, which says nothing
// of whether it landed.
func TestAnImportFinishedLateFindsItsFilesWhereTheyAre(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		since  string
		asCopy bool
		// back says the library had the second song before, and has lost its file.
		back bool
	}{{since: "organized"}, {since: "organized", asCopy: true}, {since: "organized", back: true}, {since: "deleted"}, {since: "deleted", asCopy: true}, {since: "removed by hand"}} {
		since := c.since
		t.Run(since+map[bool]string{true: " copies"}[c.asCopy]+map[bool]string{true: " back"}[c.back], func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, staging := filepath.Join(t.TempDir(), "drive"), t.TempDir()
			// A root with nothing in it reads as a drive that is not there.
			stageBytes(t, filepath.Join(root, "B", "other.mp3"), testaudio.BuildMP3WithAudio("Other", "B", "Q", 1, testaudio.AudioWithSeed(9)))
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Inbox: []string{staging},
				Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			reopen := func() {
				t.Helper()
				if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
			}
			folder := filepath.Join(staging, "Upload")
			song := func(i int) []byte {
				return testaudio.BuildMP3WithAudio("Song "+string(rune('0'+i)), "A", "R", i, testaudio.AudioWithSeed(byte(i)))
			}
			for i := 1; i <= 2; i++ {
				stageBytes(t, filepath.Join(folder, string(rune('0'+i))+".mp3"), song(i))
			}
			var had model.PID
			if c.back {
				old := filepath.Join(root, "Old", "2.mp3")
				stageBytes(t, old, song(2))
				if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
					t.Fatal(err)
				}
				f, err := lib.store.FileByPath(ctx, []byte(old))
				if err != nil {
					t.Fatal(err)
				}
				if had, _, err = lib.store.FileOwner(ctx, f.PID); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(filepath.Dir(old)); err != nil {
					t.Fatal(err)
				}
				if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
					t.Fatal(err)
				}
			}
			cover := filepath.Join(folder, "cover.jpg")
			stageBytes(t, cover, []byte("jpeg"))
			plan, err := lib.PlanImport(ctx, ImportRequest{Source: staging, Copy: c.asCopy})
			if err != nil || plan.Importable() != 2 {
				t.Fatalf("plan = %+v (err %v)", plan, err)
			}
			for i := range plan.Actions {
				plan.Actions[i].Acquisition = &model.AcquisitionInput{SourceType: model.SourceYouTube, SourceURL: "https://example.test/v"}
			}
			runCut(t, ctx, lib, &cutImport{step: "moved", at: 2}, plan)
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(root, root+" away"); err != nil {
				t.Fatal(err)
			}
			reopen()
			if err := os.Rename(root+" away", root); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			var songs, files []model.PID
			for _, a := range plan.Actions {
				f, err := lib.store.FileByPath(ctx, []byte(a.Dst))
				if err != nil {
					t.Fatal(err)
				}
				song, _, err := lib.store.FileOwner(ctx, f.PID)
				if err != nil {
					t.Fatal(err)
				}
				songs, files = append(songs, song), append(files, f.PID)
			}
			switch since {
			case "organized":
				for _, song := range songs {
					if err := lib.EditField(ctx, song, "album", "Right Name", EditOptions{WriteBack: true}); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := lib.Organize(ctx, query.New(query.EntityItems).Build(), OrganizeOptions{}); err != nil {
					t.Fatal(err)
				}
			case "removed by hand":
				if err := os.RemoveAll(filepath.Dir(plan.Actions[0].Dst)); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				gone, err := lib.PlanDeletePIDs(ctx, songs, model.DeletePermanent)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := lib.ApplyDelete(ctx, gone); err != nil {
					t.Fatal(err)
				}
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			reopen()
			if pathOnDisk(filepath.Dir(plan.Actions[0].Dst)) {
				t.Errorf("the folder the songs have left is back: %s", filepath.Dir(plan.Actions[0].Dst))
			}
			batches, err := lib.ImportBatches(ctx, 0)
			if err != nil || len(batches) != 1 || batches[0].State != model.ImportCrashed || batches[0].Errored != 0 {
				t.Fatalf("batches = %+v (err %v), want one ended as crashed", batches, err)
			}
			got, err := lib.ImportBatchFiles(ctx, batches[0].PID)
			if err != nil {
				t.Fatal(err)
			}
			if since != "organized" {
				if !pathOnDisk(cover) {
					t.Error("the cover left its staging folder with no song to go to")
				}
				if batches[0].Imported != 1 || len(got) != 1 || got[0].Src != plan.Actions[0].Src {
					t.Errorf("batch = %+v with files %+v, want the song the catalog had before the crash alone", batches[0], got)
				}
				return
			}
			if beside := filepath.Join(root, "A", "Right Name", "cover.jpg"); !pathOnDisk(beside) || pathOnDisk(folder) != c.asCopy {
				t.Errorf("cover beside the songs %v, staging folder left %v; want it with them and the folder gone unless it was copied", pathOnDisk(beside), pathOnDisk(folder))
			}
			if batches[0].Imported != 2 || len(got) != 2 {
				t.Fatalf("batch = %+v with files %+v, want both songs", batches[0], got)
			}
			verdicts := []scan.Verdict{scan.VerdictCreated, scan.VerdictCreated}
			if c.back {
				verdicts[1] = scan.VerdictRevived
			}
			if got[0].Restores != "" || got[1].Restores != had {
				t.Errorf("songs brought back: %q and %q, want none and %q", got[0].Restores, got[1].Restores, had)
			}
			for i, f := range got {
				if f.Src != plan.Actions[i].Src || f.Path != plan.Actions[i].Dst || f.ItemPID != songs[i] || f.FilePID != files[i] || f.Verdict != verdicts[i] {
					t.Errorf("file %d = %+v, want %s of song %s, %s", i+1, f, files[i], songs[i], verdicts[i])
				}
				if a, err := lib.Acquisition(ctx, songs[i]); err != nil || a.SourceURL != "https://example.test/v" {
					t.Errorf("song %d: origin = %+v (err %v), want the import's", i+1, a, err)
				}
			}
		})
	}
}

// TestACopyCutOffSaysItIsOne: the second copy of a song, imported on purpose, is in the catalog when the
// server dies and the import has no word of it yet. The batch says it joined the song as a copy.
func TestACopyCutOffSaysItIsOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}}
	lib, err := openSeeded(t, ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	staging := t.TempDir()
	plan := func(name, album string) *inbox.Plan {
		t.Helper()
		src := filepath.Join(staging, name)
		stageBytes(t, src, testaudio.BuildMP3WithAudio("Song", "A", album, 0, testaudio.AudioWithSeed(1)))
		res, err := lib.ImportAcquired(ctx, AcquiredFile{Path: src}, model.KindTrack, AcquiredMeta{DupPolicy: model.DupAllow})
		if err != nil {
			t.Fatal(err)
		}
		return res.Plan
	}
	first, err := lib.ApplyImport(ctx, plan("a.mp3", "R"))
	if err != nil || first.Imported != 1 {
		t.Fatalf("import = %+v (err %v)", first, err)
	}
	runCut(t, ctx, lib, &cutImport{step: "cataloged", at: 1}, plan("b.mp3", "Another Album"))
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	b, err := lib.ImportBatches(ctx, 1)
	if err != nil || len(b) != 1 || b[0].State != model.ImportCrashed {
		t.Fatalf("batches = %+v (err %v), want the last crashed", b, err)
	}
	if got, err := lib.ImportBatchFiles(ctx, b[0].PID); err != nil || len(got) != 1 || got[0].Verdict != scan.VerdictCopy || !got[0].AttachedAsCopy || got[0].ItemPID != first.Files[0].ItemPID {
		t.Errorf("files of the batch = %+v (err %v), want a copy of item %s", got, err, first.Files[0].ItemPID)
	}
}

// TestAFileThatNeverLandedIsNotTakenForItsTwin: a second copy of a song is imported on purpose, and the
// server dies before it has moved. At the next open it is still staged, or its host has thrown it
// out, or the drive it is staged on is away. However that is, the song's other file, one the
// library had before or the one the import took first, is not the second's: the batch does not
// name it, and it is given nothing of the second's.
func TestAFileThatNeverLandedIsNotTakenForItsTwin(t *testing.T) {
	t.Parallel()
	for _, twin := range []string{"in the library before", "of the same import"} {
		for _, now := range []string{"still staged", "thrown out", "its drive away"} {
			t.Run(twin+", "+now, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				root, staging := t.TempDir(), filepath.Join(t.TempDir(), "stick")
				opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
				song := func(path, album string) AcquiredFile {
					stageBytes(t, path, testaudio.BuildMP3WithAudio("Song", "A", album, 0, testaudio.AudioWithSeed(1)))
					return AcquiredFile{Path: path}
				}
				files := []AcquiredFile{song(filepath.Join(staging, "second.mp3"), "Another Album")}
				if twin == "of the same import" {
					files = append([]AcquiredFile{song(filepath.Join(staging, "first.mp3"), "R")}, files...)
				} else {
					song(filepath.Join(root, "A", "R", "Song.mp3"), "R")
				}
				lib, err := openSeeded(t, ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
				if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
					t.Fatal(err)
				}
				res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, AcquiredMeta{DupPolicy: model.DupAllow, SourceURL: "https://example.test/v"})
				if err != nil || res.Plan.Importable() != len(files) {
					t.Fatalf("plan = %+v (err %v)", res, err)
				}
				runCut(t, ctx, lib, &cutImport{step: "recorded", at: len(files)}, res.Plan)
				if err := lib.Close(); err != nil {
					t.Fatal(err)
				}
				switch now {
				case "thrown out":
					err = os.Remove(files[len(files)-1].Path)
				case "its drive away":
					err = os.Rename(staging, staging+" away")
				}
				if err != nil {
					t.Fatal(err)
				}
				if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
				b, err := lib.ImportBatches(ctx, 0)
				if err != nil || len(b) != 1 || b[0].State != model.ImportCrashed || b[0].Imported != len(files)-1 {
					t.Fatalf("batches = %+v (err %v), want one crashed with %d in", b, err, len(files)-1)
				}
				got, err := lib.ImportBatchFiles(ctx, b[0].PID)
				if err != nil || len(got) != len(files)-1 || len(got) == 1 && got[0].Src != files[0].Path {
					t.Errorf("files of the batch = %+v (err %v), want none but the first's", got, err)
				}
				if twin == "in the library before" {
					items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
					if err != nil || len(items) != 1 {
						t.Fatalf("items = %v (err %v)", items, err)
					}
					if a, err := lib.Acquisition(ctx, items[0].PID); !waxerr.Is(err, waxerr.CodeNotFound) {
						t.Errorf("the library's own song has origin %+v (err %v), want none", a, err)
					}
				}
			})
		}
	}
}

// TestAFileALaterImportBroughtInIsNotAnEarlierOnes: an import dies with its download still staged, and
// the library's drive is away at the next open. Once it is back the download is approved again, as it
// was or to another album, or as a copy that leaves it staged, and that import ends. The open that
// then finishes the first has nothing of its own to finish: the file, its origin and the time it
// came in with are the second's. A copy somebody puts in the library by hand, the download staged
// still, is nobody's.
func TestAFileALaterImportBroughtInIsNotAnEarlierOnes(t *testing.T) {
	t.Parallel()
	for _, again := range []string{"as before", "to another album", "as a copy", "by hand"} {
		t.Run(again, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root := filepath.Join(t.TempDir(), "drive")
			stageBytes(t, filepath.Join(root, "B", "other.mp3"), testaudio.BuildMP3WithAudio("Other", "B", "Q", 1, testaudio.AudioWithSeed(9)))
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			reopen := func() {
				t.Helper()
				if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
			}
			src := filepath.Join(t.TempDir(), "v.mp3")
			stageBytes(t, src, testaudio.BuildMP3WithAudio("Video", "A Channel", "", 0, testaudio.AudioWithSeed(1)))
			approve := func(album, url string, asCopy bool) *inbox.Plan {
				t.Helper()
				f := AcquiredFile{Path: src, Place: &AcquiredPlace{Artists: []string{"A"}, Album: album, Title: "Song"}}
				res, err := lib.ImportAcquired(ctx, f, model.KindTrack, AcquiredMeta{SourceURL: url, Copy: asCopy})
				if err != nil || res.Plan.Importable() != 1 {
					t.Fatalf("plan = %+v (err %v)", res, err)
				}
				return res.Plan
			}
			runCut(t, ctx, lib, &cutImport{step: "recorded", at: 1}, approve("R", "https://example.test/first", false))
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(root, root+" away"); err != nil {
				t.Fatal(err)
			}
			reopen()
			if err := os.Rename(root+" away", root); err != nil {
				t.Fatal(err)
			}
			second := &inbox.Report{Files: []inbox.FileOutcome{{Path: filepath.Join(root, "By Hand", "v.mp3")}}}
			if again == "by hand" {
				b, err := os.ReadFile(src)
				if err != nil {
					t.Fatal(err)
				}
				stageBytes(t, second.Files[0].Path, b)
				if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
					t.Fatal(err)
				}
			} else if second, err = lib.ApplyImport(ctx, approve(map[bool]string{true: "Right", false: "R"}[again == "to another album"], "https://example.test/second", again == "as a copy")); err != nil || second.Imported != 1 {
				t.Fatalf("import = %+v (err %v)", second, err)
			}
			f := second.Files[0]
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			reopen()
			if !pathOnDisk(f.Path) {
				t.Fatalf("%s is gone from the library", f.Path)
			}
			batches, err := lib.ImportBatches(ctx, 0)
			if err != nil || len(batches) == 0 {
				t.Fatalf("batches = %+v (err %v)", batches, err)
			}
			first := batches[len(batches)-1]
			if first.State != model.ImportCrashed || first.Imported != 0 {
				t.Errorf("first batch = %+v, want it crashed with nothing in", first)
			}
			if got, err := lib.ImportBatchFiles(ctx, first.PID); err != nil || len(got) != 0 {
				t.Errorf("files of the first = %+v (err %v), want none", got, err)
			}
			if again == "by hand" {
				row, err := lib.store.FileByPath(ctx, []byte(f.Path))
				if err != nil {
					t.Fatal(err)
				}
				song, _, err := lib.store.FileOwner(ctx, row.PID)
				if err != nil {
					t.Fatal(err)
				}
				if a, err := lib.Acquisition(ctx, song); !waxerr.Is(err, waxerr.CodeNotFound) || !pathOnDisk(src) {
					t.Errorf("origin = %+v (err %v), still staged %v; want no origin, and the download staged", a, err, pathOnDisk(src))
				}
				return
			}
			if a, err := lib.Acquisition(ctx, f.ItemPID); err != nil || a.SourceURL != "https://example.test/second" {
				t.Errorf("origin = %+v (err %v), want the second import's", a, err)
			}
			raw, err := sql.Open("sqlite", "file:"+opts.DBPath+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			var came, began int64
			if err := raw.QueryRowContext(ctx, "SELECT imported_at, (SELECT started_at FROM import_batch WHERE pid = ?) FROM file WHERE pid = ?",
				string(second.BatchPID), string(f.FilePID)).Scan(&came, &began); err != nil || came != began {
				t.Errorf("the file came in at %d (err %v), want the start of the second import, %d", came, err, began)
			}
		})
	}
}

// TestACutOffImportWaitsForItsRoot: with the library's drive away nothing is known of a file cut
// off there, so the batch waits for an open that finds it.
func TestACutOffImportWaitsForItsRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, staging := filepath.Join(t.TempDir(), "drive"), t.TempDir()
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
	lib, err := openSeeded(t, ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	src := filepath.Join(staging, "a.mp3")
	stageBytes(t, src, testaudio.BuildMP3WithAudio("Song", "A", "R", 1, testaudio.AudioWithSeed(1)))
	res, err := lib.ImportAcquired(ctx, AcquiredFile{Path: src}, model.KindTrack, AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	runCut(t, ctx, lib, &cutImport{step: "moved", at: 1}, res.Plan)
	away := root + " away"
	for i, want := range []model.ImportBatchState{model.ImportRunning, model.ImportCrashed} {
		if err := lib.Close(); err != nil {
			t.Fatal(err)
		}
		from, to := root, away
		if i == 1 {
			from, to = away, root
		}
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		// Not seeded: the catalog is there from the first open.
		if lib, err = Open(ctx, opts); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lib.Close() })
		if b, err := lib.ImportBatches(ctx, 0); err != nil || len(b) != 1 || b[0].State != want {
			t.Errorf("batches = %+v (err %v), want one %s", b, err, want)
		}
	}
	if _, err := lib.store.FileByPath(ctx, []byte(res.Plan.Actions[0].Dst)); err != nil {
		t.Errorf("the file is not cataloged once its drive is back: %v", err)
	}
}

// runCut runs a plan through an importer that dies where c says.
func runCut(t *testing.T, ctx context.Context, lib *Library, c *cutImport, plan *inbox.Plan) {
	t.Helper()
	c.Store, c.Scanner = lib.store, lib.scanner
	defer func() {
		if _, ok := recover().(crash); !ok {
			t.Fatal("the import ran through")
		}
	}()
	_, err := inbox.New(c, meta.NewReader(), c, nil).Execute(ctx, plan)
	t.Fatalf("the import ended: %v", err)
}

func stageBytes(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func pathOnDisk(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// TestRecoveryWaitsForAnEmptyMountPoint: a library whose drive is late to mount is an empty folder,
// and says nothing of a file that was on its way out of it or into it when the server died. Its
// item, its record and its origin wait for the drive.
func TestRecoveryWaitsForAnEmptyMountPoint(t *testing.T) {
	t.Parallel()
	for _, kind := range []model.PendingKind{model.PendingTakeBack, model.PendingDelete, model.PendingTrash, model.PendingImport} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, staging := filepath.Join(t.TempDir(), "drive"), t.TempDir()
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			var item model.PID
			if kind == model.PendingImport {
				src := filepath.Join(staging, "a.mp3")
				stageBytes(t, src, testaudio.BuildMP3WithAudio("Song", "A", "R", 1, testaudio.AudioWithSeed(1)))
				res, err := lib.ImportAcquired(ctx, AcquiredFile{Path: src}, model.KindTrack, AcquiredMeta{SourceURL: "https://example.test/v"})
				if err != nil {
					t.Fatal(err)
				}
				runCut(t, ctx, lib, &cutImport{step: "moved", at: 1}, res.Plan)
			} else {
				p := filepath.Join(root, "A", "song.mp3")
				stageBytes(t, p, testaudio.BuildMP3WithAudio("Song", "A", "R", 1, testaudio.AudioWithSeed(1)))
				if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
					t.Fatal(err)
				}
				f, err := lib.store.FileByPath(ctx, []byte(p))
				if err != nil {
					t.Fatal(err)
				}
				if item, _, err = lib.store.FileOwner(ctx, f.PID); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(staging, "back.mp3")
				if kind == model.PendingTrash {
					dst = filepath.Join(root, model.TrashDirName, "01E", "song.mp3")
				}
				if err := lib.store.RecordPending(ctx, model.FilePending{PID: model.NewPID(), Kind: kind, FilePID: f.PID, Reason: string(model.ArchivePermanent), Dst: []byte(dst), DstDisplay: dst}); err != nil {
					t.Fatal(err)
				}
			}
			reopen := func() {
				t.Helper()
				// Not seeded: the catalog is there from the first open.
				if lib, err = Open(ctx, opts); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			away := root + " away"
			if err := os.Rename(root, away); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			reopen()
			if item != "" {
				if v, err := lib.Get(ctx, item); err != nil || v.State != model.StatePresent {
					t.Errorf("with the drive away the item is %s (err %v), want it as it was", v.State, err)
				}
			} else if b, err := lib.ImportBatches(ctx, 0); err != nil || b[0].State != model.ImportRunning {
				t.Errorf("with the drive away the batch is %s (err %v), want it waiting", b[0].State, err)
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(away, root); err != nil {
				t.Fatal(err)
			}
			reopen()
			if item != "" {
				if v, err := lib.Get(ctx, item); err != nil || v.State != model.StatePresent {
					t.Errorf("with the drive back the item is %s (err %v), want it present: its file never went", v.State, err)
				}
				return
			}
			items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
			if err != nil || len(items) != 1 {
				t.Fatalf("items = %v (err %v), want the import finished", items, err)
			}
			if a, err := lib.Acquisition(ctx, items[0].PID); err != nil || a.SourceURL != "https://example.test/v" {
				t.Errorf("origin = %+v (err %v), want the import's", a, err)
			}
		})
	}
}

// TestALiveImportIsNoCrashsLeftover: a reopen that failed part way finishes its steps later, when an
// import may be running. The import holds the file lease, so its batch and the piece it is
// copying are left alone, and one whose importer is gone ends.
func TestALiveImportIsNoCrashsLeftover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, err := openSeeded(t, ctx, Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	batch := &model.ImportBatch{Source: "/queue", StartedAt: 1}
	if err := lib.store.CreateImportBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	state := func() model.ImportBatchState {
		b, err := lib.ImportBatches(ctx, 0)
		if err != nil || len(b) != 1 {
			t.Fatalf("batches = %+v (err %v)", b, err)
		}
		return b[0].State
	}
	if err := lib.jobs.RunLeased(ctx, fsMutateScope, func(ctx context.Context) error {
		lib.completeCutOffWork(ctx)
		if s := state(); s != model.ImportRunning {
			t.Errorf("the batch of a running import is %s", s)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lib.completeCutOffWork(ctx)
	if s := state(); s != model.ImportCrashed {
		t.Errorf("the batch of an import that is gone is %s, want it ended", s)
	}
}

// TestAnImportFinishedLateKeepsWhatWasDoneSince: with its drive away at the first open, a batch is
// finished at a later one. A scan has read the file by then: what somebody has made of it since
// stands, and what nobody touched is still the import's to say.
func TestAnImportFinishedLateKeepsWhatWasDoneSince(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	assign := AcquiredMeta{SourceURL: "https://example.test/v", Book: &AcquiredBook{Title: "Dune", Author: "Frank Herbert", Parts: 2}}
	for _, c := range []struct {
		name  string
		kind  model.Kind
		meta  AcquiredMeta
		since func(t *testing.T, lib *Library, item, file model.PID)
		want  string // kind and title at the end
		// assigned says the batch's own place for the file is the one it has at the end.
		assigned bool
	}{
		{"made a book", model.KindTrack, AcquiredMeta{SourceURL: "https://example.test/v"}, func(t *testing.T, lib *Library, item, _ model.PID) {
			if _, err := lib.SetItemKind(ctx, []model.PID{item}, model.KindBook, KindOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "book Album", false},
		{"made a track", model.KindBook, assign, func(t *testing.T, lib *Library, item, _ model.PID) {
			if _, err := lib.SetItemKind(ctx, []model.PID{item}, model.KindTrack, KindOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "track Song", false},
		{"put in another book", model.KindBook, assign, func(t *testing.T, lib *Library, item, file model.PID) {
			if _, err := lib.SetItemKind(ctx, []model.PID{item}, model.KindBook, KindOptions{}); err != nil {
				t.Fatal(err)
			}
			book, err := lib.Query(ctx, query.New(query.EntityItems).Where("title", query.OpIs, "Emma").Build(), "")
			if err != nil || len(book) != 1 {
				t.Fatalf("books = %v (err %v)", book, err)
			}
			if _, err := lib.AssignBookParts(ctx, []BookPartChange{{FilePID: file, BookPID: book[0].PID, Part: 2}}); err != nil {
				t.Fatal(err)
			}
		}, "book Emma", false},
		{"untouched", model.KindBook, assign, nil, "book Dune", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, staging := filepath.Join(t.TempDir(), "drive"), t.TempDir()
			emma := filepath.Join(root, "Emma", "1.mp3")
			stageBytes(t, emma, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "One", Artist: "Jane Austen", Album: "Emma", Track: 1,
				TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}}, Audio: testaudio.AudioWithSeed(9)}))
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			reopen := func() {
				t.Helper()
				if err := lib.Close(); err != nil {
					t.Fatal(err)
				}
				// Not seeded: the catalog is there from the first open.
				if lib, err = Open(ctx, opts); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
			}
			if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(staging, "a.mp3")
			stageBytes(t, src, testaudio.BuildMP3WithAudio("Song", "Artist", "Album", 1, testaudio.AudioWithSeed(1)))
			f := AcquiredFile{Path: src}
			if c.kind == model.KindBook {
				f.Part = 1
			}
			res, err := lib.ImportAcquired(ctx, f, c.kind, c.meta)
			if err != nil {
				t.Fatal(err)
			}
			runCut(t, ctx, lib, &cutImport{step: "moved", at: 1}, res.Plan)
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(root, root+" away"); err != nil {
				t.Fatal(err)
			}
			if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
				t.Fatal(err)
			}
			if err := os.Rename(root+" away", root); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			dst := []byte(res.Plan.Actions[0].Dst)
			owner := func() (item, file model.PID) {
				t.Helper()
				row, err := lib.store.FileByPath(ctx, dst)
				if err != nil {
					t.Fatal(err)
				}
				if item, _, err = lib.store.FileOwner(ctx, row.PID); err != nil {
					t.Fatal(err)
				}
				return item, row.PID
			}
			if c.since != nil {
				item, file := owner()
				c.since(t, lib, item, file)
			}
			reopen()
			item, _ := owner()
			v, err := lib.Get(ctx, item)
			if err != nil || string(v.Kind)+" "+v.Title != c.want {
				t.Errorf("item = %s %s (err %v), want %s", v.Kind, v.Title, err, c.want)
			}
			if b, err := lib.ImportBatches(ctx, 0); err != nil || b[0].State != model.ImportCrashed || b[0].Imported != 1 {
				t.Errorf("batch = %+v (err %v), want it ended with the file counted", b[0], err)
			} else if got, err := lib.ImportBatchFiles(ctx, b[0].PID); err != nil || len(got) != 1 || got[0].ItemPID != item || got[0].Src != src || got[0].Assigned != c.assigned {
				t.Errorf("files of the batch = %+v (err %v), want the one on %s, assigned %v", got, err, item, c.assigned)
			}
			if c.name == "put in another book" {
				return // the book has an origin of its own
			}
			if a, err := lib.Acquisition(ctx, item); err != nil || a.SourceURL != "https://example.test/v" {
				t.Errorf("origin = %+v (err %v), want the import's", a, err)
			}
		})
	}
}
