package tests

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// TestRenameArtistWritesEachCreditInItsOwnWords: an artist rename with write-back changes
// the artist's name in each file and nothing beside it: the "feat." stays, a joint credit
// stated in two values stays two values beside both their ids, and the album artist
// follows. A scan filing the files again finds the same artists on the same album.
func TestRenameArtistWritesEachCreditInItsOwnWords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	guest, joint := filepath.Join(root, "guest.mp3"), filepath.Join(root, "joint.mp3")
	writeCreditedSong(t, ctx, guest, "Guest", "One", 1, []string{"Alpha feat. Beta"}, nil)
	writeCreditedSong(t, ctx, joint, "Joint", "One", 2, []string{"Alpha", "Beta"}, []string{alphaMBID, betaMBID})
	for _, p := range []string{guest, joint} {
		if _, err := meta.NewWriter().Apply(ctx, p, []meta.TagEdit{{Key: "ALBUMARTIST", Values: []string{"Alpha"}}}); err != nil {
			t.Fatal(err)
		}
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	alpha, beta := artistPIDByName(t, ctx, db, "Alpha"), artistPIDByName(t, ctx, db, "Beta")
	album := albumPIDByTitle(t, ctx, db, "One")
	if _, err := lib.RenameEntity(ctx, model.MergeArtist, alpha, map[string]string{"name": "Gamma"},
		waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if got := fileTags(t, ctx, guest); !slices.Equal(got.Artists, []string{"Gamma feat. Beta"}) || got.AlbumArtist != "Gamma" {
		t.Errorf("the guest track's file credits %q by %q, want Gamma feat. Beta by Gamma", got.Artists, got.AlbumArtist)
	}
	if got := fileTags(t, ctx, joint); !slices.Equal(got.Artists, []string{"Gamma", "Beta"}) || !slices.Equal(got.MBArtistIDs, []string{alphaMBID, betaMBID}) {
		t.Errorf("the joint track's file credits %q with ids %q, want Gamma and Beta with both ids", got.Artists, got.MBArtistIDs)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM artist"); n != 2 ||
		artistPIDByName(t, ctx, db, "Gamma") != alpha || artistPIDByName(t, ctx, db, "Beta") != beta {
		t.Errorf("artists after the rescan = %d, want the renamed one and Beta", n)
	}
	for title, want := range map[string]string{"Guest": "Gamma feat. Beta", "Joint": "Gamma, Beta"} {
		v, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, title))
		if err != nil {
			t.Fatal(err)
		}
		if v.Artist != want || v.AlbumPID != album {
			t.Errorf("%s reads %q on album %s, want %q on %s", title, v.Artist, v.AlbumPID, want, album)
		}
	}
}

// TestARenameRepeatedWithWriteBackPaysWhatItOwed: a rename made in the catalog alone owes
// each file its credit. The same rename again changes nothing in the catalog and, with
// write-back, puts each file its own credit and leaves nothing owed.
func TestARenameRepeatedWithWriteBackPaysWhatItOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	guest, joint := filepath.Join(root, "guest.mp3"), filepath.Join(root, "joint.mp3")
	writeCreditedSong(t, ctx, guest, "Guest", "One", 1, []string{"Alpha feat. Beta"}, nil)
	writeCreditedSong(t, ctx, joint, "Joint", "Two", 2, []string{"Alpha", "Beta"}, nil)
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	alpha := artistPIDByName(t, ctx, db, "Alpha")
	pids := []model.PID{itemPIDByTitle(t, ctx, lib, "Guest"), itemPIDByTitle(t, ctx, lib, "Joint")}
	if _, _, err := lib.SetCredits(ctx, pids[0], model.RoleProducer, []string{"Alpha", "Delta"},
		waxbin.CreditEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	name := map[string]string{"name": "Gamma"}
	if _, err := lib.RenameEntity(ctx, model.MergeArtist, alpha, name, waxbin.RenameOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("catalog-only rename: %v", err)
	}
	for i, want := range [][]string{{"artist", "credit.producer"}, {"artist"}} {
		if got := owedOn(t, ctx, lib, pids[i]); !slices.Equal(got, want) {
			t.Fatalf("owed after the catalog-only rename = %v, want %v", got, want)
		}
	}
	seq, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := lib.RenameEntity(ctx, model.MergeArtist, alpha, name, waxbin.RenameOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("the rename again with write-back: %v", err)
	}
	if rep.Outcome != model.EntityRenameRefreshed || rep.Members != 2 || rep.Credits != 1 {
		t.Errorf("report = %+v, want refreshed over both members and the credit", rep)
	}
	if got := fileTags(t, ctx, guest).Artists; !slices.Equal(got, []string{"Gamma feat. Beta"}) {
		t.Errorf("the guest track's file credits %q", got)
	}
	if got := fileTags(t, ctx, joint).Artists; !slices.Equal(got, []string{"Gamma", "Beta"}) {
		t.Errorf("the joint track's file credits %q", got)
	}
	for _, pid := range pids {
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Errorf("owed after the write-back = %v, want none", got)
		}
	}
	changes, err := lib.Changes(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		if c.EntityType == "item" || c.EntityType == "artist" {
			t.Errorf("change row %+v, want none for a rename that changed nothing", c)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, IgnoreLocks: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := creditNames(t, ctx, lib, pids[0], model.RoleProducer); !slices.Equal(got, []string{"Gamma", "Delta"}) {
		t.Errorf("producers after the rescan = %q, want the file's Gamma and Delta", got)
	}
}

// TestARenamePastADeletedTrackReachesEveryFile: a deleted track is renamed with the rest of
// its artist and its album and has no file to write, so a write-back that reached the files
// there are says so.
func TestARenamePastADeletedTrackReachesEveryFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	kept, gone := filepath.Join(root, "kept.mp3"), filepath.Join(root, "gone.mp3")
	writeCreditedSong(t, ctx, kept, "Kept", "One", 1, []string{"Alpha"}, nil)
	writeCreditedSong(t, ctx, gone, "Gone", "One", 2, []string{"Alpha"}, nil)
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	deleted := itemPIDByTitle(t, ctx, lib, "Gone")
	plan, err := lib.PlanDeletePIDs(ctx, []model.PID{deleted}, model.DeleteTrash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyDelete(ctx, plan); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := lib.RenameEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "Alpha"), map[string]string{"name": "Gamma"},
		waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Errorf("artist rename: %v", err)
	}
	if _, err := lib.RenameEntity(ctx, model.MergeAlbum, albumPIDByTitle(t, ctx, db, "One"), map[string]string{"album": "Uno"},
		waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Errorf("album rename: %v", err)
	}
	if got := fileTags(t, ctx, kept); got.Artist != "Gamma" || got.Album != "Uno" {
		t.Errorf("the file reads %q on %q, want Gamma on Uno", got.Artist, got.Album)
	}
	if v, err := lib.Get(ctx, deleted); err != nil || v.Artist != "Gamma" || v.Album != "Uno" {
		t.Errorf("the deleted track reads %+v (err %v), want it renamed with the rest", v, err)
	}
}

// TestRenameTheSurvivorOfAMergeWritesItsAlbumArtists: two spellings of an artist, each the
// album artist of its own files, are merged and the survivor renamed with write-back. Every
// file takes the new name in both credits, and a rescan leaves the one artist and both albums.
func TestRenameTheSurvivorOfAMergeWritesItsAlbumArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	paths := map[string]string{}
	for i, artist := range []string{"The X", "X"} {
		p := filepath.Join(root, artist, "song.mp3")
		writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: artist + " song", Artist: artist, AlbumArtist: artist,
			Album: artist + " album", Audio: testaudio.AudioWithSeed(byte(i + 1))}))
		paths[artist] = p
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	x := artistPIDByName(t, ctx, db, "X")
	albums := []model.PID{albumPIDByTitle(t, ctx, db, "The X album"), albumPIDByTitle(t, ctx, db, "X album")}
	if _, err := lib.Merge(ctx, model.MergeArtist, x, artistPIDByName(t, ctx, db, "The X")); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if _, err := lib.RenameEntity(ctx, model.MergeArtist, x, map[string]string{"name": "Omega"}, waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	for artist, p := range paths {
		if got := fileTags(t, ctx, p); got.Artist != "Omega" || got.AlbumArtist != "Omega" {
			t.Errorf("%s's file credits %q by %q, want Omega in both", artist, got.Artist, got.AlbumArtist)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM artist"); n != 1 || artistPIDByName(t, ctx, db, "Omega") != x {
		t.Errorf("artists after the rescan = %d, want Omega alone under the survivor's pid", n)
	}
	if got := []model.PID{albumPIDByTitle(t, ctx, db, "The X album"), albumPIDByTitle(t, ctx, db, "X album")}; !slices.Equal(got, albums) {
		t.Errorf("albums after the rescan = %v, want %v", got, albums)
	}
}

// TestRenameAnAuthorWritesTheAuthorsApart: one author of a co-written book is renamed with
// write-back. The file goes on naming two people, so a rescan of it credits both and the
// book keeps its pid.
func TestRenameAnAuthorWritesTheAuthorsApart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "omens.m4b")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Good Omens", Artist: "N. Gaiman; Terry Pratchett",
		AlbumArtist: "N. Gaiman; Terry Pratchett", Album: "Good Omens"}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	books := func() []*model.ItemView {
		t.Helper()
		items, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	pid, author := books()[0].PID, artistPIDByName(t, ctx, db, "N. Gaiman")
	if _, err := lib.RenameEntity(ctx, model.MergeArtist, author, map[string]string{"name": "Neil Gaiman"},
		waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if got := fileTags(t, ctx, src).AlbumArtist; got != "Neil Gaiman; Terry Pratchett" {
		t.Errorf("ALBUMARTIST = %q, want the two apart", got)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := books(); len(got) != 1 || got[0].PID != pid {
		t.Errorf("books after the rescan = %d, want the one with its pid", len(got))
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleAuthor); !slices.Equal(got, []string{"Neil Gaiman", "Terry Pratchett"}) {
		t.Errorf("authors after the rescan = %q, want the two", got)
	}
	if got := artistPIDByName(t, ctx, db, "Neil Gaiman"); got != author {
		t.Errorf("the renamed author = %s, want %s kept", got, author)
	}
}
