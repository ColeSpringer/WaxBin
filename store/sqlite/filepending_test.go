package sqlite_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// TestACutOffDeleteOrTakeBackIsSettledAtTheNextOpen: a process that died between changing the
// disk and writing the catalog leaves a record the next open settles by what it finds: the
// file gone from its path had left, and its item is archived as the run would have; the file
// still there had not, whatever a copy cut short left where it was going.
func TestACutOffDeleteOrTakeBackIsSettledAtTheNextOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	taken := string(model.ArchiveTakenBack)
	for _, c := range []struct {
		name         string
		kind         model.PendingKind
		reason       string
		src, dst     string // what stands at each place, "" for nothing
		finished     bool
		leavesTarget string
	}{
		{"a delete whose file went", model.PendingDelete, "permanent", "", "", true, ""},
		{"a prune whose file went", model.PendingDelete, "prune", "", "", true, ""},
		{"a delete that had not begun", model.PendingDelete, "permanent", "audio", "", false, ""},
		{"a take-back whose file went", model.PendingTakeBack, taken, "", "audio", true, "audio"},
		{"a take-back whose file its host has used up since", model.PendingTakeBack, taken, "", "", true, ""},
		{"a take-back that had not begun", model.PendingTakeBack, taken, "audio", "", false, ""},
		{"a copy cut short", model.PendingTakeBack, taken, "audio", "part", false, ""},
		{"a copy whose source had yet to go", model.PendingTakeBack, taken, "audio", "audio", false, ""},
		{"a file of the host's at the place", model.PendingTakeBack, taken, "audio", "other", false, "other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, host := t.TempDir(), t.TempDir()
			db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db"))
			st, lib := openRootedStore(t, dir, db, "owner-a")
			src, dst := filepath.Join(dir, "Album", "song.mp3"), filepath.Join(host, "song.mp3")
			write := func(path, content string) {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write(src, "audio")
			r, err := st.PutScannedTrack(ctx, input(lib.ID, src, "sha256:E", "audio", "Song"))
			if err != nil {
				t.Fatal(err)
			}
			in := model.FilePending{PID: model.NewPID(), Kind: c.kind, FilePID: r.FilePID, Reason: c.reason, JobPID: "JOB"}
			if c.kind == model.PendingTakeBack {
				in.Dst, in.DstDisplay = []byte(dst), dst
			}
			if err := st.RecordPending(ctx, in); err != nil {
				t.Fatal(err)
			}
			if c.src == "" {
				if err := os.Remove(src); err != nil {
					t.Fatal(err)
				}
			}
			if c.dst == "part" {
				write(fsx.PartOf(dst), "aud")
			} else if c.dst != "" {
				write(dst, c.dst)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			st, _ = openRootedStore(t, dir, db, "owner-b")
			it, err := st.ItemByPID(ctx, r.ItemPID)
			if err != nil {
				t.Fatal(err)
			}
			state, reason := model.StatePresent, model.ArchiveReason("")
			if c.finished {
				state, reason = model.StateArchived, model.ArchiveReason(c.reason)
			}
			if it.State != state || it.ArchiveReason != reason {
				t.Errorf("item = %s (%q), want %s (%q)", it.State, it.ArchiveReason, state, reason)
			}
			if n := pendingRows(t, db); n != 0 {
				t.Errorf("%d pending rows left, want none", n)
			}
			if _, err := os.Stat(fsx.PartOf(dst)); !os.IsNotExist(err) {
				t.Errorf("a piece of the file is left where it was going (err %v)", err)
			}
			if b, _ := os.ReadFile(dst); string(b) != c.leavesTarget {
				t.Errorf("at the destination = %q, want %q", b, c.leavesTarget)
			}
		})
	}
}

// TestACutOffDeleteLeavesAFileReadElsewhereSince: a record that waited for its root says
// nothing of the file once the audio has been read at another path.
func TestACutOffDeleteLeavesAFileReadElsewhereSince(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := planTrashFixture(t)
	if err := f.st.DropPending(ctx, f.pending.PID); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RecordPending(ctx, model.FilePending{PID: model.NewPID(), Kind: model.PendingDelete, FilePID: f.file, Reason: "permanent"}); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(f.dir, "Other", "song.mp3")
	if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.src, moved); err != nil {
		t.Fatal(err)
	}
	libs, err := f.st.Libraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.PutScannedTrack(ctx, input(libs[0].ID, moved, "sha256:E", "audio", "Song")); err != nil {
		t.Fatal(err)
	}
	st := f.reopen(t)
	if it, err := st.ItemByPID(ctx, f.item); err != nil || it.State != model.StatePresent {
		t.Errorf("item = %+v (err %v), want it present on the file it has", it, err)
	}
}

// TestADetachEndsItsPendingRow: the catalog follows and the record goes in one write, and a
// record of no kind a cataloged file has is refused.
func TestADetachEndsItsPendingRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := planTrashFixture(t)
	if _, err := f.st.DetachFile(ctx, f.file, model.ArchiveTakenBack, f.pending.PID); err != nil {
		t.Fatal(err)
	}
	if n := pendingRows(t, f.db); n != 0 {
		t.Errorf("%d pending rows after the detach, want none", n)
	}
	if err := f.st.RecordPending(ctx, model.FilePending{PID: model.NewPID(), Kind: model.PendingImport, FilePID: f.file}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("an import recorded of a cataloged file: err = %v, want CodeInvalid", err)
	}
}

// TestAnImportsRecordsLastAsLongAsItsBatch: each file of a batch is recorded before it is
// placed and marked once it is cataloged, a batch still running is what a crash cut off, and
// the batch's end takes its records.
func TestAnImportsRecordsLastAsLongAsItsBatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db"))
	st, lib := openRootedStore(t, t.TempDir(), db, "owner-a")
	batch := &model.ImportBatch{Source: "/inbox", LibraryID: lib.ID, StartedAt: 7}
	other := &model.ImportBatch{Source: "/other", LibraryID: lib.ID, StartedAt: 8}
	for _, b := range []*model.ImportBatch{batch, other} {
		if err := st.CreateImportBatch(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	one := model.ImportPending{PID: model.NewPID(), BatchID: batch.ID, LibraryID: lib.ID, Src: []byte("/inbox/1.mp3"), Dst: []byte("/lib/1.mp3"),
		Essence: "sha256:E", Size: 5, Detail: `{"copy":true}`}
	two := one
	two.PID, two.Src, two.Dst = model.NewPID(), []byte("/inbox/2.mp3"), []byte("/lib/2.mp3")
	for _, p := range []model.ImportPending{one, two} {
		if err := st.RecordImport(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ImportLanded(ctx, one.PID, "", `{"verdict":"created"}`); err != nil {
		t.Fatal(err)
	}
	one.Done, one.Outcome = true, `{"verdict":"created"}`
	cut, err := st.CutOffImports(ctx)
	if err != nil || len(cut) != 2 || cut[0].Batch.PID != batch.PID || cut[1].Batch.PID != other.PID || len(cut[1].Files) != 0 {
		t.Fatalf("cut off = %+v (err %v), want both batches, the second with no file", cut, err)
	}
	if got := cut[0].Files; len(got) != 2 || !samePending(got[0], one) || !samePending(got[1], two) {
		t.Errorf("files = %+v, want %+v and %+v", got, one, two)
	}
	batch.State = model.ImportDone
	if err := st.UpdateImportBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if n := pendingRows(t, db); n != 0 {
		t.Errorf("%d records left of an ended batch, want none", n)
	}
	if cut, err := st.CutOffImports(ctx); err != nil || len(cut) != 1 || cut[0].Batch.PID != other.PID {
		t.Errorf("cut off = %+v (err %v), want the batch still running", cut, err)
	}
}

// TestACrashedBatchKeepsTheFilesItCataloged: a batch a crash cut off ends with the records of what
// it cataloged still there to be asked for, in the order they were taken up, and is read back by
// no later open. One that ended in its own run keeps none.
func TestACrashedBatchKeepsTheFilesItCataloged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, end := range []model.ImportBatchState{model.ImportCrashed, model.ImportFailed, model.ImportDone} {
		t.Run(string(end), func(t *testing.T) {
			t.Parallel()
			db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db"))
			st, lib := openRootedStore(t, t.TempDir(), db, "owner-a")
			batch := &model.ImportBatch{Source: "/inbox", LibraryID: lib.ID, StartedAt: 7}
			if err := st.CreateImportBatch(ctx, batch); err != nil {
				t.Fatal(err)
			}
			var want []model.ImportedFile
			for _, name := range []string{"2.mp3", "1.mp3", "Caf\xe9.mp3", "never.mp3"} {
				p := model.ImportPending{PID: model.NewPID(), BatchID: batch.ID, LibraryID: lib.ID, Src: []byte("/inbox/" + name), Dst: []byte("/lib/" + name),
					Essence: "sha256:" + name, Size: 5, Detail: "{}"}
				if err := st.RecordImport(ctx, p); err != nil {
					t.Fatal(err)
				}
				if name == "never.mp3" {
					continue
				}
				if err := st.ImportLanded(ctx, p.PID, "", "said of "+p.Essence); err != nil {
					t.Fatal(err)
				}
				want = append(want, model.ImportedFile{Src: p.Src, Dst: p.Dst, Essence: p.Essence, Outcome: "said of " + p.Essence})
			}
			if got, err := st.ImportedFiles(ctx, batch.PID); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("while it runs: %q (err %v), want %q", got, err, want)
			}
			batch.State = end
			if err := st.UpdateImportBatch(ctx, batch); err != nil {
				t.Fatal(err)
			}
			if end != model.ImportCrashed {
				want = nil
			}
			if got, err := st.ImportedFiles(ctx, batch.PID); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("once it has ended: %q (err %v), want %q", got, err, want)
			}
			if n := pendingRows(t, db); n != len(want) {
				t.Errorf("%d records left, want %d", n, len(want))
			}
			if cut, err := st.CutOffImports(ctx); err != nil || len(cut) != 0 {
				t.Errorf("cut off = %+v (err %v), want none", cut, err)
			}
			if _, err := st.ImportedFiles(ctx, "01NOSUCHBATCH"); !waxerr.Is(err, waxerr.CodeNotFound) {
				t.Errorf("no such batch: err = %v, want CodeNotFound", err)
			}
		})
	}
}

func samePending(a, b model.ImportPending) bool {
	return a.PID == b.PID && a.BatchID == b.BatchID && a.LibraryID == b.LibraryID && string(a.Src) == string(b.Src) &&
		string(a.Dst) == string(b.Dst) && a.Essence == b.Essence && a.Size == b.Size && a.Detail == b.Detail && a.Done == b.Done && a.Outcome == b.Outcome
}
