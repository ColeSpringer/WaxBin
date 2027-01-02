package waxbin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// TestATakeBackCutOffBetweenPartsGoesOn: a server dies over the first part of a book being taken
// back, once the file has left and ahead of the catalog's word on it, or just after that. The
// second part is the book's primary then, still to be read as that. Its file is as it was imported,
// so the take-back asked for again takes it, and the book forgets what its first part's import
// brought.
func TestATakeBackCutOffBetweenPartsGoesOn(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"moved", "detached"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}}
			lib, err := openSeeded(t, ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			staging := t.TempDir()
			var files []AcquiredFile
			for i := 1; i <= 2; i++ {
				p := filepath.Join(staging, string(rune('0'+i))+".mp3")
				stageBytes(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Chapter", Audio: testaudio.AudioWithSeed(byte(i))}))
				files = append(files, AcquiredFile{Path: p, Part: i})
			}
			res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, AcquiredMeta{SourceURL: "https://example.test/v", Book: &AcquiredBook{Title: "Dune", Author: "Frank Herbert", Parts: 2}})
			if err != nil {
				t.Fatal(err)
			}
			rep, err := lib.ApplyImport(ctx, res.Plan)
			if err != nil || rep.Imported != 2 {
				t.Fatalf("import = %+v (err %v)", rep, err)
			}
			first, second := rep.Files[0], rep.Files[1]
			pending := model.FilePending{PID: model.NewPID(), Kind: model.PendingTakeBack, FilePID: first.FilePID, Reason: string(model.ArchiveTakenBack), Dst: []byte(first.Src), DstDisplay: first.Src}
			if err := lib.store.RecordPending(ctx, pending); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(first.Path, first.Src); err != nil {
				t.Fatal(err)
			}
			if step == "detached" {
				if d, err := lib.store.DetachFile(ctx, first.FilePID, model.ArchiveTakenBack, pending.PID); err != nil || len(d.Promoted) != 1 || d.Promoted[0].FilePID != second.FilePID {
					t.Fatalf("detach = %+v (err %v), want the second part promoted", d, err)
				}
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			if parts, err := lib.ItemFiles(ctx, second.ItemPID); err != nil || len(parts) != 1 || parts[0].FilePID != second.FilePID {
				t.Fatalf("parts = %+v (err %v), want the second alone", parts, err)
			}
			back, err := lib.TakeBack(ctx, []inbox.TakeBackFile{{FilePID: second.FilePID, Dst: second.Src, Essence: second.EssenceHash}})
			if err != nil || back.Taken != 1 || !back.Files[0].Archived {
				t.Fatalf("taken back = %+v (err %v), want the second part gone too", back.Files, err)
			}
			if left := leftOfAnImport(t, ctx, lib, second.ItemPID); len(left) != 0 {
				t.Errorf("left on the book: %q, want nothing of the import", left)
			}
		})
	}
}
