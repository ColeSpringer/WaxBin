package sqlite

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// TestARemovedLibrarysAudioKnowsItsItem: removing a library leaves each audio the item it
// backed, which a file of that audio read again under the root added back stands behind, its
// kind lock included, until the file is cataloged and the row goes.
func TestARemovedLibrarysAudioKnowsItsItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := entityFixture(t)
	lib, file := diskLibrary(t, st)
	in := encodedPart(lib.ID, file("Dune/01.mp3", "1"), "rf-1", "mp3", 1, 1000)
	in.LockKind, in.KindForced = true, true
	res, err := st.PutScannedBook(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RemoveLibrary(ctx, lib.PID, nil); err != nil {
		t.Fatal(err)
	}
	back, err := st.EnsureLibrary(ctx, &model.Library{Root: lib.Root, DisplayRoot: lib.DisplayRoot, Mode: lib.Mode})
	if err != nil {
		t.Fatal(err)
	}
	standing, err := st.FileStanding(ctx, back.ID, in.File.Path, "rf-1", "")
	if err != nil || standing == nil || standing.ItemPID != res.ItemPID || standing.Kind != model.KindBook || !standing.KindLocked {
		t.Fatalf("standing = %+v (err %v), want the locked book %s", standing, err, res.ItemPID)
	}
	in.LibraryID = back.ID
	if _, err := st.PutScannedBook(ctx, in); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := st.rdb().QueryRowContext(ctx, "SELECT COUNT(*) FROM removed_file").Scan(&left); err != nil || left != 0 {
		t.Errorf("rows left = %d (err %v), want none once the audio is cataloged again", left, err)
	}
}
