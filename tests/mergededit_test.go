package tests

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// TestEditsAfterAnArtistMergeKeepTheAlbum: an album whose files name no album artist is
// renamed in the catalog and its artist, The X, merged into X. Sending the tracks' artist
// afterwards, as they stand or under the survivor's name, one track at a time or together,
// leaves every track on the album it was on, with the pid a host holds. So does renaming the
// album again first, and so does a scan filing the written files again.
func TestEditsAfterAnArtistMergeKeepTheAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, sent     string
		batch, retitle bool
	}{
		{"the old name, one at a time", "The X", false, false},
		{"the old name, together", "The X", true, false},
		{"the survivor's name, one at a time", "X", false, false},
		{"the survivor's name, together", "X", true, false},
		{"the survivor's name after another rename", "X", false, true},
		{"the old name after another rename", "The X", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			titles := []string{"One", "Two", "Three"}
			for i, title := range titles {
				writeFile(t, filepath.Join(root, "album", title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
					Title: title, Artist: "The X", Album: "Old Title", Track: i + 1, Audio: testaudio.AudioWithSeed(byte(i + 1))}))
			}
			writeFile(t, filepath.Join(root, "other", "Else.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
				Title: "Else", Artist: "X", Album: "Else", Audio: testaudio.AudioWithSeed(9)}))
			db := filepath.Join(t.TempDir(), "catalog.db")
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			var pids []model.PID
			for _, title := range titles {
				pids = append(pids, itemPIDByTitle(t, ctx, lib, title))
			}
			start, err := lib.Get(ctx, pids[0])
			if err != nil {
				t.Fatal(err)
			}
			x := artistPIDByName(t, ctx, db, "X")
			rename := func(to string) {
				t.Helper()
				if _, err := lib.RenameEntity(ctx, model.MergeAlbum, start.AlbumPID, map[string]string{"album": to},
					waxbin.RenameOptions{Lock: model.LockOn, Force: model.ForceAll}); err != nil {
					t.Fatalf("rename the album: %v", err)
				}
			}
			check := func(step string) {
				t.Helper()
				for i, pid := range pids {
					v, err := lib.Get(ctx, pid)
					if err != nil {
						t.Fatal(err)
					}
					if v.AlbumPID != start.AlbumPID || v.ReleaseGroupPID != start.ReleaseGroupPID || v.ArtistPID != x {
						t.Errorf("%s: %s sits on album %s in group %s by %s, want %s, %s and %s", step, titles[i],
							v.AlbumPID, v.ReleaseGroupPID, v.ArtistPID, start.AlbumPID, start.ReleaseGroupPID, x)
					}
				}
				if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 2 {
					t.Errorf("%s: albums = %d, want 2", step, n)
				}
			}
			rename("New Title")
			if _, err := lib.Merge(ctx, model.MergeArtist, x, artistPIDByName(t, ctx, db, "The X")); err != nil {
				t.Fatalf("merge: %v", err)
			}
			check("after the merge")
			if c.retitle {
				rename("Newer Title")
				check("after the second rename")
			}
			opts := waxbin.EditOptions{Lock: model.LockOn, Force: model.ForceAll, WriteBack: true}
			if c.batch {
				res, err := lib.EditManyFields(ctx, pids, map[string]string{"artist": c.sent}, opts)
				if err != nil || len(res.WriteBackErrors) != 0 {
					t.Fatalf("edit: %+v (err %v)", res, err)
				}
				check("after the edit")
			} else {
				for i, pid := range pids {
					if err := lib.EditFields(ctx, pid, map[string]string{"artist": c.sent}, opts); err != nil {
						t.Fatalf("edit: %v", err)
					}
					check("after the edit of " + titles[i])
				}
			}
			for _, title := range titles {
				if got := fileTags(t, ctx, filepath.Join(root, "album", title+".mp3")).Artist; got != c.sent {
					t.Errorf("ARTIST in %s = %q, want %q", title, got, c.sent)
				}
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
				t.Fatalf("rescan: %v", err)
			}
			check("after a rescan")
		})
	}
}
