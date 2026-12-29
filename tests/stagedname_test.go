package tests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// checkNamed fails unless a song shows the title, disc and track given.
func checkNamed(t *testing.T, ctx context.Context, lib *waxbin.Library, when string, item model.PID, title string, disc, track int) {
	t.Helper()
	if v, err := lib.Get(ctx, item); err != nil || v.Title != title || v.DiscNo != disc || v.TrackNo != track {
		t.Errorf("%s: %q disc %d track %d (err %v), want %q disc %d track %d", when, v.Title, v.DiscNo, v.TrackNo, err, title, disc, track)
	}
}

// TestANumberTakenOffAFileLeavesTheCatalog: a disc or track number somebody clears in a tagger is
// gone from the catalog at the next scan of a managed library, and nothing asks for the file
// to be renamed after it.
func TestANumberTakenOffAFileLeavesTheCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, want := range map[string]int{"03 - Song.mp3": 3, "Song.mp3": 0} {
		root := t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		p := filepath.Join(root, "Artist", "R", name)
		s := testaudio.MP3Spec{Title: "Song", Artist: "Artist", AlbumArtist: "Artist", Album: "R", Track: 3, Disc: 1}
		writeFile(t, p, testaudio.BuildMP3FromSpec(s))
		scanLib(t, ctx, lib)
		item := itemPIDByTitle(t, ctx, lib, "Song")
		s.Track, s.Disc = 0, 0
		writeFile(t, p, testaudio.BuildMP3FromSpec(s))
		scanLib(t, ctx, lib)
		checkNamed(t, ctx, lib, name+" scanned", item, "Song", 0, want)
		rescanAll(t, ctx, lib)
		checkNamed(t, ctx, lib, name+" read again", item, "Song", 0, want)
		if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
			t.Errorf("%s: an organize would move %v", name, moves)
		}
	}
}

// TestAnUnlockedEditGoesBackToTheName: with the lock off, a title and numbers edited in the catalog
// alone go back to what the file says at the next read, for a file with no tags to its name, and
// for an imported one to the name it was delivered under.
func TestAnUnlockedEditGoesBackToTheName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	writeFile(t, filepath.Join(root, "Artist", "R", "03 - Song.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Artist: "Artist", Album: "R"}))
	scanLib(t, ctx, lib)
	f := stageSpec(t, "CD2/07 Delivered.mp3", testaudio.MP3Spec{Artist: "Someone", Audio: testaudio.AudioWithSeed(1)})
	f.Place = &waxbin.AcquiredPlace{Title: "Placed", TrackNo: 3, DiscNo: 1, Album: "Record"}
	_, out := importOne(t, ctx, lib, f)
	for _, c := range []struct {
		item        model.PID
		title       string
		disc, track int
	}{{itemPIDByTitle(t, ctx, lib, "Song"), "Song", 0, 3}, {out.ItemPID, "Delivered", 2, 7}} {
		if err := lib.EditFields(ctx, c.item, map[string]string{"title": "Wrong", "track_no": "9", "disc_no": "4"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
			t.Fatal(err)
		}
		rescanAll(t, ctx, lib)
		checkNamed(t, ctx, lib, "locked", c.item, "Wrong", 4, 9)
		if err := lib.Unlock(ctx, c.item, "title", "track_no", "disc_no"); err != nil {
			t.Fatal(err)
		}
		rescanAll(t, ctx, lib)
		checkNamed(t, ctx, lib, "unlocked", c.item, c.title, c.disc, c.track)
	}
}

// TestAValueOwedToAFileOutlastsItsRead: values a provider gave a file that lacks them are owed to
// it until something writes them there, and reading the file again is no write.
func TestAValueOwedToAFileOutlastsItsRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	writeFile(t, filepath.Join(root, "Artist", "R", "Video.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Artist: "Artist", Album: "R"}))
	scanLib(t, ctx, lib)
	item := itemPIDByTitle(t, ctx, lib, "Video")
	if err := lib.EditFields(ctx, item, map[string]string{"title": "Right", "track_no": "9", "disc_no": "2"},
		waxbin.EditOptions{Lock: model.LockOn, Source: model.SourceEnrichment, Provider: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := lib.Unlock(ctx, item, "title", "track_no", "disc_no"); err != nil {
		t.Fatal(err)
	}
	owed := owedOn(t, ctx, lib, item)
	if !slices.Contains(owed, "track_no") {
		t.Fatalf("owed = %v, want what was edited", owed)
	}
	rescanAll(t, ctx, lib)
	checkNamed(t, ctx, lib, "read again", item, "Right", 2, 9)
	if now := owedOn(t, ctx, lib, item); !slices.Equal(now, owed) {
		t.Errorf("owed = %v after the read, want %v still", now, owed)
	}
}

// TestADeliveredNameOutlastsTheTrash: an imported file goes on reading as it was delivered through
// an organize, the trash and back, and the removal of its library and return of it.
func TestADeliveredNameOutlastsTheTrash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	f := stageSpec(t, "07 Delivered.mp3", testaudio.MP3Spec{Artist: "Someone", Album: "Mine"})
	f.Place = &waxbin.AcquiredPlace{Title: "Placed", TrackNo: 3, Album: "Record"}
	_, out := importOne(t, ctx, lib, f)
	if err := lib.EditField(ctx, out.ItemPID, "title", "Edited", waxbin.EditOptions{Lock: model.LockOff}); err != nil {
		t.Fatal(err)
	}
	if moves := organizeMoves(t, ctx, lib); len(moves) != 1 {
		t.Fatalf("an organize would move %v, want the song under its edited title", moves)
	}
	applyOrganize(t, ctx, lib)
	rescanAll(t, ctx, lib)
	checkNamed(t, ctx, lib, "organized", out.ItemPID, "Delivered", 0, 7)
	trashOne(t, ctx, lib, out.ItemPID, model.DeleteTrash)
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %v (err %v)", entries, err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
	checkNamed(t, ctx, lib, "restored", out.ItemPID, "Delivered", 0, 7)
	if _, err := lib.RemoveRoot(ctx, libraryPIDFor(t, ctx, lib, root), waxbin.RemoveRootOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.AddRoot(ctx, config.Root{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}); err != nil {
		t.Fatal(err)
	}
	scanLib(t, ctx, lib)
	checkNamed(t, ctx, lib, "added back", out.ItemPID, "Delivered", 0, 7)
}

func applyOrganize(t *testing.T, ctx context.Context, lib *waxbin.Library) {
	t.Helper()
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Errored != 0 {
		t.Fatalf("organize = %+v (err %v)", rep, err)
	}
}

// TestAFolderRenamedKeepsTheDeliveredName: the name of an imported file is still the one the import
// gave it when somebody renames or moves its folder.
func TestAFolderRenamedKeepsTheDeliveredName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	f := stageSpec(t, "07 Delivered.mp3", testaudio.MP3Spec{Artist: "Someone"})
	f.Place = &waxbin.AcquiredPlace{Title: "Placed", TrackNo: 3, Album: "Record"}
	_, out := importOne(t, ctx, lib, f)
	if err := os.Rename(filepath.Dir(out.Path), filepath.Join(root, "Someone", "Renamed")); err != nil {
		t.Fatal(err)
	}
	scanLib(t, ctx, lib)
	checkNamed(t, ctx, lib, "scanned", out.ItemPID, "Delivered", 0, 7)
	rescanAll(t, ctx, lib)
	checkNamed(t, ctx, lib, "read again", out.ItemPID, "Delivered", 0, 7)
}

// TestAnotherRecordingAtAnImportsNameIsReadByIt: somebody who saves another recording over an imported
// file gave it that name, so the one the first was delivered under is none of its.
func TestAnotherRecordingAtAnImportsNameIsReadByIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	f := stageSpec(t, "07 Delivered.mp3", testaudio.MP3Spec{Artist: "Someone", Audio: testaudio.AudioWithSeed(1)})
	f.Place = &waxbin.AcquiredPlace{Title: "Placed", TrackNo: 3, Album: "Record"}
	_, out := importOne(t, ctx, lib, f)
	writeFile(t, out.Path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Artist: "Someone", Audio: testaudio.AudioWithSeed(2)}))
	scanLib(t, ctx, lib)
	item := itemPIDByTitle(t, ctx, lib, "Placed")
	checkNamed(t, ctx, lib, "replaced", item, "Placed", 0, 3)
}
