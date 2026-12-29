package waxbin

import (
	"context"
	"os"
	"path/filepath"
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

func (c *cutImport) ImportLanded(ctx context.Context, pid model.PID) error {
	err := c.Store.ImportLanded(ctx, pid)
	c.dies("landed")
	return err
}

// TestAnImportCutOffIsFinishedAtTheNextOpen: a server that dies while an import runs, at any step
// of a file, has the import finished when it opens again. A file that had left its staging
// folder is cataloged as the import would have, under the kind it forced, with its origin, its
// book, its lyrics and the name it was staged under; one that had not is still staged, no part
// of a copy left in the library. The batch ends, counting what landed.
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
			if err != nil || len(batches) != 1 || batches[0].State != model.ImportFailed || batches[0].Imported != c.landed || batches[0].FinishedAt == 0 {
				t.Errorf("batches = %+v (err %v), want one ended as failed with %d landed", batches, err, c.landed)
			}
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

// TestAFolderImportCutOffTakesItsCoverAlong: the cover of a staging folder waits for the batch's
// audio to have landed, so a crash after the last file still leaves it to be placed, and
// the folder to be removed.
func TestAFolderImportCutOffTakesItsCoverAlong(t *testing.T) {
	t.Parallel()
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
	runCut(t, ctx, lib, &cutImport{step: "moved", at: 1}, plan)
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
	for i, want := range []model.ImportBatchState{model.ImportRunning, model.ImportFailed} {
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
	if s := state(); s != model.ImportFailed {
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
	}{
		{"made a book", model.KindTrack, AcquiredMeta{SourceURL: "https://example.test/v"}, func(t *testing.T, lib *Library, item, _ model.PID) {
			if _, err := lib.SetItemKind(ctx, []model.PID{item}, model.KindBook, KindOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "book Album"},
		{"made a track", model.KindBook, assign, func(t *testing.T, lib *Library, item, _ model.PID) {
			if _, err := lib.SetItemKind(ctx, []model.PID{item}, model.KindTrack, KindOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "track Song"},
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
		}, "book Emma"},
		{"untouched", model.KindBook, assign, nil, "book Dune"},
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
			if b, err := lib.ImportBatches(ctx, 0); err != nil || b[0].State != model.ImportFailed || b[0].Imported != 1 {
				t.Errorf("batch = %+v (err %v), want it ended with the file counted", b[0], err)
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
