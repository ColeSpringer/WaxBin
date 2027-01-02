package waxbin

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// TestACutOffImportNamesAStagedFileByItsBytes: a download from an old share is staged under a name
// that is not UTF-8. The batch names it by the very bytes, which is how a host finds it among
// what it staged.
func TestACutOffImportNamesAStagedFileByItsBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}}
	lib, err := openSeeded(t, ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	src := filepath.Join(t.TempDir(), "Caf\xe9.mp3")
	stageBytes(t, src, testaudio.BuildMP3WithAudio("Song", "A", "R", 1, testaudio.AudioWithSeed(1)))
	res, err := lib.ImportAcquired(ctx, AcquiredFile{Path: src}, model.KindTrack, AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	runCut(t, ctx, lib, &cutImport{step: "moved", at: 1}, res.Plan)
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	if lib, err = Open(ctx, opts); err != nil { // Not seeded: the catalog is there from the first open.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	b, err := lib.ImportBatches(ctx, 0)
	if err != nil || len(b) != 1 {
		t.Fatalf("batches = %+v (err %v)", b, err)
	}
	got, err := lib.ImportBatchFiles(ctx, b[0].PID)
	if err != nil || len(got) != 1 {
		t.Fatalf("files of the batch = %+v (err %v), want the one", got, err)
	}
	if got[0].Src != src {
		t.Errorf("staged at %q, want %q", got[0].Src, src)
	}
}
