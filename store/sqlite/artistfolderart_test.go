package sqlite_test

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
)

// folderPicture gives an artist's role the picture data holds from a file of the artist's
// folder, reporting whether it changed.
func folderPicture(t *testing.T, st *sqlite.Store, lib, artist int64, role model.ArtRole, rel, data string) bool {
	t.Helper()
	changed, err := st.SetArtistFolderArt(context.Background(), model.ArtistFolderArtInput{ArtistID: artist, Role: role,
		File:  model.ArtistFolderFile{LibraryID: lib, RelPath: rel, Size: int64(len(data)), MTimeNS: 1},
		Image: &model.ArtImage{Data: []byte(data), Format: "png", Attribution: model.Attribution{Source: model.SourceSidecar}}})
	if err != nil {
		t.Fatalf("SetArtistFolderArt: %v", err)
	}
	return changed
}

// artistSlot reads one role of an artist as a scan does.
func artistSlot(t *testing.T, st *sqlite.Store, artist int64, role model.ArtRole) model.ArtistArtSlot {
	t.Helper()
	slots, err := st.ArtistArtSlots(context.Background(), []int64{artist})
	if err != nil {
		t.Fatalf("ArtistArtSlots: %v", err)
	}
	return slots[artist][role]
}

// TestAFolderPictureLeavesAChosenOne: a role a person locked or filled between the scan's
// look and its write keeps what it holds, on the way in and on the way out.
func TestAFolderPictureLeavesAChosenOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	for _, n := range []string{"Locked", "Chosen", "LockedLater", "ChosenLater"} {
		auxRGTrack(t, st, lib.ID, n, n+" Album", "")
	}
	id := func(name string) int64 {
		return int64(scalarQueryInt(t, db, "SELECT id FROM artist WHERE name=?", name))
	}
	pid := func(name string) model.PID {
		return model.PID(scalarQueryStr(t, db, "SELECT pid FROM artist WHERE name=?", name))
	}
	source := func(name string) string {
		return scalarQueryStr(t, db, "SELECT COALESCE((SELECT source FROM art_map WHERE entity_type='artist' AND entity_id=? AND role='front'), '')", id(name))
	}
	lock := func(name string) {
		t.Helper()
		if _, err := st.SetArtLock(ctx, model.ArtArtist, pid(name), model.ArtRoleFront, true, model.Attribution{}); err != nil {
			t.Fatal(err)
		}
	}
	lock("Locked")
	setArtistArt(t, st, pid("Chosen"), model.ArtRoleFront, "mine")
	for _, name := range []string{"Locked", "Chosen"} {
		if slot := artistSlot(t, st, id(name), model.ArtRoleFront); slot.Open || slot.From != nil {
			t.Errorf("%s's front reads as %+v, want it closed", name, slot)
		}
		if folderPicture(t, st, lib.ID, id(name), model.ArtRoleFront, name+"/folder.jpg", "folder") {
			t.Errorf("a folder's picture replaced what %s held", name)
		}
	}
	if source("Locked") != "" || source("Chosen") != "user" {
		t.Errorf("fronts come from %q and %q, want none and the user", source("Locked"), source("Chosen"))
	}

	for _, name := range []string{"LockedLater", "ChosenLater"} {
		if !folderPicture(t, st, lib.ID, id(name), model.ArtRoleFront, name+"/folder.jpg", "folder") {
			t.Fatalf("%s took no picture", name)
		}
		want := model.ArtistFolderFile{LibraryID: lib.ID, RelPath: name + "/folder.jpg", Size: 6, MTimeNS: 1}
		if slot := artistSlot(t, st, id(name), model.ArtRoleFront); !slot.Open || slot.From == nil || *slot.From != want {
			t.Errorf("%s's front reads as %+v, want it open and from %+v", name, slot, want)
		}
	}
	lock("LockedLater")
	setArtistArt(t, st, pid("ChosenLater"), model.ArtRoleFront, "mine")
	for name, want := range map[string]string{"LockedLater": "sidecar", "ChosenLater": "user"} {
		if cleared, err := st.ClearArtistFolderArt(ctx, id(name), model.ArtRoleFront); err != nil || cleared || source(name) != want {
			t.Errorf("clearing %s's = %t (err %v) and leaves a front from %q, want it left from %q", name, cleared, err, source(name), want)
		}
	}
	if _, err := st.SetArtistFolderArt(ctx, model.ArtistFolderArtInput{ArtistID: id("Locked"), Role: model.ArtRoleBack,
		Image: &model.ArtImage{Data: []byte("x"), Attribution: model.Attribution{Source: model.SourceSidecar}}}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a back cover from an artist's folder = %v, want CodeInvalid", err)
	}
}

// TestAFolderPictureTakesOverAFetchedOne: the picture enrichment fetched gives way, and when
// the folder holds the very same one only where it comes from changes, silently.
func TestAFolderPictureTakesOverAFetchedOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, id, pid, count, str := artistArtFixture(t, "Same", "Other")
	lib := int64(count("SELECT id FROM library"))
	fetch := func(name string) {
		t.Helper()
		if err := st.ApplyArtistArtBackfill(ctx, model.ArtistArtBackfill{ArtistID: id(name), PID: pid(name), Front: model.ArtHalf{Asked: true},
			Art: &model.ArtImage{Data: []byte("fetched"), Format: "png", Attribution: model.Attribution{Source: model.SourceEnrichment, Provider: "p"}}}); err != nil {
			t.Fatal(err)
		}
	}
	fetch("Same")
	fetch("Other")
	since := count("SELECT MAX(seq) FROM change_log")
	if folderPicture(t, st, lib, id("Same"), model.ArtRoleFront, "Same/folder.jpg", "fetched") {
		t.Error("the same picture reads as a change")
	}
	if n := count("SELECT COUNT(*) FROM change_log WHERE seq > ?", since); n != 0 {
		t.Errorf("the same picture logged %d changes, want none", n)
	}
	if !folderPicture(t, st, lib, id("Other"), model.ArtRoleFront, "Other/folder.jpg", "folder") {
		t.Error("another picture reads as no change")
	}
	for _, name := range []string{"Same", "Other"} {
		if got := str("SELECT source || '/' || provider FROM art_map WHERE entity_type='artist' AND entity_id=? AND role='front'", id(name)); got != "sidecar/" {
			t.Errorf("%s's front comes from %q, want the folder", name, got)
		}
		if artistSlot(t, st, id(name), model.ArtRoleFront).From == nil {
			t.Errorf("%s's front names no file", name)
		}
	}
	if cleared, err := st.ClearArtistFolderArt(ctx, id("Other"), model.ArtRoleFront); err != nil || !cleared {
		t.Fatalf("clear = %t (err %v)", cleared, err)
	}
	if cleared, err := st.ClearArtistFolderArt(ctx, id("Other"), model.ArtRoleFront); err != nil || cleared {
		t.Errorf("a second clear = %t (err %v), want nothing to do", cleared, err)
	}
	// Once a person cleared the folder's picture and another was fetched, that one stands.
	if _, err := st.SetEntityArt(ctx, model.ArtArtist, pid("Same"), model.ArtRoleFront, nil, "", model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	fetch("Same")
	if slot := artistSlot(t, st, id("Same"), model.ArtRoleFront); !slot.Open || slot.From != nil {
		t.Errorf("a front fetched since reads as %+v, want it open and from no file", slot)
	}
	if cleared, err := st.ClearArtistFolderArt(ctx, id("Same"), model.ArtRoleFront); err != nil || cleared ||
		count("SELECT COUNT(*) FROM art_map WHERE entity_type='artist' AND entity_id=? AND source='enrichment'", id("Same")) != 1 {
		t.Errorf("clearing a front fetched since = %t (err %v), want it left", cleared, err)
	}
}

// TestAMergeCarriesTheFolderPicturesFile: a merge moves the file a picture came from with the
// picture, past a file whose picture the survivor gave up.
func TestAMergeCarriesTheFolderPicturesFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, id, pid, count, _ := artistArtFixture(t, "Kept", "Gone")
	lib := int64(count("SELECT id FROM library"))
	folderPicture(t, st, lib, id("Kept"), model.ArtRoleFront, "Kept/folder.jpg", "kept")
	folderPicture(t, st, lib, id("Kept"), model.ArtRoleBackground, "Kept/fanart.jpg", "kept wide")
	folderPicture(t, st, lib, id("Gone"), model.ArtRoleFront, "Gone/folder.jpg", "gone")
	folderPicture(t, st, lib, id("Gone"), model.ArtRoleBackground, "Gone/fanart.jpg", "gone wide")
	if _, err := st.SetEntityArt(ctx, model.ArtArtist, pid("Kept"), model.ArtRoleFront, nil, "", model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	kept := id("Kept")
	if _, err := st.MergeEntity(ctx, model.MergeArtist, pid("Kept"), pid("Gone")); err != nil {
		t.Fatal(err)
	}
	for role, want := range map[model.ArtRole]string{model.ArtRoleFront: "Gone/folder.jpg", model.ArtRoleBackground: "Kept/fanart.jpg"} {
		if slot := artistSlot(t, st, kept, role); slot.From == nil || slot.From.RelPath != want {
			t.Errorf("the survivor's %s comes from %+v, want %s", role, slot.From, want)
		}
	}
	if n := count("SELECT COUNT(*) FROM artist_folder_art"); n != 2 {
		t.Errorf("%d files are kept for one artist, want 2", n)
	}
}
