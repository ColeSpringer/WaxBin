package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// TestRenameEntityAlbumKeepsRow renames a whole album and asserts the row survived with
// its pid and everything hanging off it, which is what the implicit pre-pass could only
// manage when a caller's batch happened to cover every track.
func TestRenameEntityAlbumKeepsRow(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Album", year: 2001,
	})
	albumPID := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title='Album'"))
	albumID := int64(scalarInt(t, st, "SELECT id FROM album WHERE pid=?", string(albumPID)))
	if _, err := st.SetEntityStar(ctx, "", model.MergeAlbum, albumPID, true, nil); err != nil {
		t.Fatalf("star: %v", err)
	}
	if _, err := st.SetEntityArt(ctx, model.ArtAlbum, albumPID, model.ArtRoleFront, tinyPNG(t), "image/png",
		model.Attribution{}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("art: %v", err)
	}

	rep, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "New Title"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Errorf("outcome = %q, want renamed", rep.Outcome)
	}
	if rep.Members != 2 {
		t.Errorf("members = %d, want 2", rep.Members)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album count = %d, want 1 (renamed in place, not split)", n)
	}
	if got := scalarStr(t, st, "SELECT pid FROM album"); got != string(albumPID) {
		t.Errorf("album pid = %s, want the original %s", got, albumPID)
	}
	if got := scalarStr(t, st, "SELECT title FROM album"); got != "New Title" {
		t.Errorf("album title = %q, want the new one", got)
	}
	state, _ := st.EntityPlayState(ctx, "", model.MergeAlbum, albumPID)
	if !state.Starred {
		t.Error("star did not survive the rename")
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM art_map WHERE entity_type='album' AND entity_id=?", albumID); n == 0 {
		t.Error("art did not survive the rename")
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_id=?", albumID); n != 2 {
		t.Errorf("tracks on the album = %d, want both members", n)
	}
}

// TestRenameEntityCaseOnlyRefreshes covers the third outcome: the key does not move, so
// only the display columns do.
func TestRenameEntityCaseOnlyRefreshes(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "album",
	})
	albumPID := model.PID(scalarStr(t, st, "SELECT pid FROM album"))
	rep, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "ALBUM"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenameRefreshed {
		t.Errorf("outcome = %q, want refreshed", rep.Outcome)
	}
	if got := scalarStr(t, st, "SELECT title FROM album"); got != "ALBUM" {
		t.Errorf("title = %q, want the new casing", got)
	}
}

// TestRenameEntityOntoTakenKeyMerges pins the merge outcome and the survivor the report
// hands back, since the caller's pid does not exist afterwards.
func TestRenameEntityOntoTakenKeyMerges(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/A/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Wrong Title",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/A/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Right Title",
	})
	losePID := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title='Wrong Title'"))
	keepPID := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title='Right Title'"))

	rep, err := st.RenameEntity(ctx, model.MergeAlbum, losePID,
		map[string]string{"album": "Right Title"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenameMerged {
		t.Fatalf("outcome = %q, want merged", rep.Outcome)
	}
	if rep.MergedInto != keepPID {
		t.Errorf("merged into %s, want %s", rep.MergedInto, keepPID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE pid=?", string(losePID)); n != 0 {
		t.Error("the renamed album row is still there after a merge")
	}
}

// TestRenameEntityRefusesSilentSplits checks each refusal that replaces a split nobody
// was told about.
func TestRenameEntityRefusesSilentSplits(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Album",
	})
	albumPID := model.PID(scalarStr(t, st, "SELECT pid FROM album"))
	itemPID := model.PID(scalarStr(t, st,
		"SELECT pi.pid FROM playable_item pi JOIN track t ON t.item_id=pi.id ORDER BY pi.id LIMIT 1"))

	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "  "}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("rename to an empty name = %v, want CodeInvalid", err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"genre": "Rock"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("rename on a non-keying field = %v, want CodeInvalid", err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeReleaseGroup, albumPID,
		map[string]string{"year": "2001"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("year at the group rung = %v, want CodeInvalid", err)
	}
	// The year keys no album either, so the album rung refuses it too.
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"year": "2001"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("year at the album rung = %v, want CodeInvalid", err)
	}

	// A locked keying field on one member is a refusal, never the skip that would break
	// the coverage count and split the album.
	if err := st.EditItemFields(ctx, itemPID, map[string]string{"album": "Album"},
		model.Attribution{}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("lock a member's album: %v", err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "New"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeLocked) {
		t.Errorf("rename over a locked member = %v, want CodeLocked", err)
	}
	// force overrides it and the album still moves as one row.
	rep, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "New"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll)
	if err != nil {
		t.Fatalf("forced rename: %v", err)
	}
	if rep.Outcome != model.EntityRenamed || scalarInt(t, st, "SELECT COUNT(*) FROM album") != 1 {
		t.Errorf("forced rename outcome = %q with %d albums, want one renamed row",
			rep.Outcome, scalarInt(t, st, "SELECT COUNT(*) FROM album"))
	}
}

// TestRenameReleaseGroupRefusesMixedEditions covers the group-rung refusal: retitling a
// group retitles every member, which would flatten editions that are deliberately named
// apart into one album.
func TestRenameReleaseGroupRefusesMixedEditions(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "A", artist: "Band",
		album: "Deluxe Edition", mbReleaseGroup: "11111111-2222-3333-4444-555555555555", mbRelease: "aaaaaaaa-2222-3333-4444-555555555555",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/b/2.flac", essence: "e2", content: "c2", title: "B", artist: "Band",
		album: "Original Pressing", mbReleaseGroup: "11111111-2222-3333-4444-555555555555", mbRelease: "bbbbbbbb-2222-3333-4444-555555555555",
	})
	rgPID := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
	if _, err := st.RenameEntity(ctx, model.MergeReleaseGroup, rgPID,
		map[string]string{"album": "One Name"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeConflict) {
		t.Errorf("rename over mixed editions = %v, want CodeConflict", err)
	}
}

// TestRenameReleaseGroupMovesChain renames a group whose albums share a title and checks
// both rungs moved together, the group keeping its pid.
func TestRenameReleaseGroupMovesChain(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album2/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Album",
	})
	rgPID := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album count = %d, want 2 editions under one group", n)
	}
	rep, err := st.RenameEntity(ctx, model.MergeReleaseGroup, rgPID,
		map[string]string{"album_artist": "The Band"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Errorf("outcome = %q, want renamed", rep.Outcome)
	}
	if rep.Members != 2 {
		t.Errorf("members = %d, want 2", rep.Members)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Errorf("release_group count = %d, want 1", n)
	}
	if got := scalarStr(t, st, "SELECT pid FROM release_group"); got != string(rgPID) {
		t.Errorf("release group pid = %s, want the original %s", got, rgPID)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM album WHERE release_group_id=(SELECT id FROM release_group)"); n != 2 {
		t.Errorf("albums still under the group = %d, want 2", n)
	}
}

// TestRenameArtistMovesEveryReference renames an artist that a track credits as its
// performer, another track credits as album-artist, and a book credits as author, and
// checks all three followed one row rather than forking a second artist.
func TestRenameArtistMovesEveryReference(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha", albumArt: "Alpha", album: "Album",
	})
	putBook(t, st, lib.ID, bookSpec{
		path: "/lib/Books/b.m4b", essence: "e2", content: "c2", title: "A Book", author: "Alpha",
	})
	artistPID := entityPID(t, st, "artist", "Alpha")
	artistID := int64(scalarInt(t, st, "SELECT id FROM artist WHERE pid=?", string(artistPID)))

	rep, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Errorf("outcome = %q, want renamed", rep.Outcome)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid=?", string(artistPID)); got != "Alpha Prime" {
		t.Errorf("artist name = %q, want the new one", got)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name='Alpha'"); n != 0 {
		t.Error("the old spelling forked a second artist row")
	}
	if got := scalarStr(t, st, "SELECT artist FROM track"); got != "Alpha Prime" {
		t.Errorf("track artist = %q, want the new name", got)
	}
	if got := scalarStr(t, st, "SELECT album_artist FROM track"); got != "Alpha Prime" {
		t.Errorf("track album_artist = %q, want the new name", got)
	}
	if got := scalarStr(t, st, "SELECT author FROM book"); got != "Alpha Prime" {
		t.Errorf("book author = %q, want the new name", got)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM item_contributor WHERE artist_id=?", artistID); n != 3 {
		t.Errorf("contributor rows on the renamed artist = %d, want the track's two and the book's", n)
	}
}

// TestRenameArtistKeepsJointCreditNames covers the substitution: a track credited to two
// artists keeps the other one, which is also what makes the pre-pass's fold-back guard
// meaningful.
func TestRenameArtistKeepsJointCreditNames(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Joint/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha; Beta", artists: []string{"Alpha", "Beta"}, album: "Album",
	})
	artistPID := entityPID(t, st, "artist", "Alpha")
	if _, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if got := scalarStr(t, st, "SELECT artist FROM track"); got != "Alpha Prime; Beta" {
		t.Errorf("track artist = %q, want only Alpha replaced", got)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name='Beta'"); n != 1 {
		t.Error("Beta did not survive the rename of its co-credit")
	}
}

// TestRenameArtistMovesContributorRole: a producer credit has no item field to ride, so
// it moves on the credit surface inside the rename's own transaction. Leaving it behind
// would keep the row naming the old spelling while the artist's curation moved, which is
// why this used to be a refusal.
func TestRenameArtistMovesContributorRole(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha", album: "Album",
	})
	itemPID := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item"))
	if _, _, err := st.SetItemCredits(ctx, itemPID, model.RoleProducer, []string{"Alpha"},
		model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("credit Alpha as producer: %v", err)
	}
	artistPID := entityPID(t, st, "artist", "Alpha")
	rep, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Fatalf("outcome = %s, want the row moved in place", rep.Outcome)
	}
	if rep.Credits != 1 || len(rep.CreditEdits) != 1 {
		t.Fatalf("credits = %d, edits = %+v, want the producer credit reported", rep.Credits, rep.CreditEdits)
	}
	if rep.CreditEdits[0].Role != model.RoleProducer || rep.CreditEdits[0].ItemPID != itemPID {
		t.Errorf("credit edit = %+v, want the producer role on %s", rep.CreditEdits[0], itemPID)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid='"+string(artistPID)+"'"); got != "Alpha Prime" {
		t.Errorf("artist name = %q, want the row renamed rather than ghosted", got)
	}
	// The one artist row now backs both references, so nothing is left spelling the old
	// name for a rescan to fork back.
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name='Alpha'"); n != 0 {
		t.Errorf("%d artist rows still spell the old name", n)
	}
	if n := scalarInt(t, st, `SELECT COUNT(*) FROM item_contributor ic
		JOIN artist a ON a.id = ic.artist_id
		WHERE ic.role='producer' AND a.pid='`+string(artistPID)+`'`); n != 1 {
		t.Errorf("producer rows pointing at the renamed artist = %d, want 1", n)
	}
}

// TestRenameArtistRefusesLockedCredit: the credit half checks its lock up front, with the
// field half, so a rename cannot move some of an artist's references and refuse the rest.
func TestRenameArtistRefusesLockedCredit(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha", album: "Album",
	})
	itemPID := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item"))
	if _, _, err := st.SetItemCredits(ctx, itemPID, model.RoleProducer, []string{"Alpha"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("credit Alpha as producer: %v", err)
	}
	artistPID := entityPID(t, st, "artist", "Alpha")
	_, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if !waxerr.Is(err, waxerr.CodeLocked) {
		t.Fatalf("rename over a locked producer credit = %v, want CodeLocked", err)
	}
	if !strings.Contains(err.Error(), string(itemPID)) {
		t.Errorf("refusal %q does not name the item holding the credit", err)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid='"+string(artistPID)+"'"); got != "Alpha" {
		t.Errorf("artist name = %q, want the refused rename to have written nothing", got)
	}
	// Force overrides it, the way it overrides a locked keying field.
	if _, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
		t.Fatalf("forced rename: %v", err)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid='"+string(artistPID)+"'"); got != "Alpha Prime" {
		t.Errorf("artist name after force = %q, want the rename to have landed", got)
	}
}

// TestRenameArtistMovesFieldAndCreditTogether: an artist performing on one track and
// producing another moves both references in one transaction, which is what makes the
// coverage check pass and the row rename in place rather than ghost.
func TestRenameArtistMovesFieldAndCreditTogether(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha", album: "Album",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Other/Album/01.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Gamma", album: "Other",
	})
	produced := model.PID(scalarStr(t, st, "SELECT pi.pid FROM playable_item pi JOIN track t ON t.item_id=pi.id WHERE t.artist='Gamma'"))
	if _, _, err := st.SetItemCredits(ctx, produced, model.RoleProducer, []string{"Alpha"},
		model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("credit Alpha as producer: %v", err)
	}
	artistPID := entityPID(t, st, "artist", "Alpha")
	rep, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Fatalf("outcome = %s, want the row moved in place", rep.Outcome)
	}
	if rep.Members != 1 || rep.Credits != 1 {
		t.Errorf("members = %d, credits = %d, want one of each", rep.Members, rep.Credits)
	}
	if got := scalarStr(t, st, `SELECT t.artist FROM track t
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title='One'`); got != "Alpha Prime" {
		t.Errorf("performing credit = %q", got)
	}
	// producer carries no denormalized column, so the credit row is where it shows.
	if got := scalarStr(t, st, `SELECT a.name FROM item_contributor ic
		JOIN artist a ON a.id = ic.artist_id
		JOIN playable_item pi ON pi.id = ic.item_id
		WHERE ic.role='producer' AND pi.title='Two'`); got != "Alpha Prime" {
		t.Errorf("producer credit = %q", got)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name IN ('Alpha','Alpha Prime')"); n != 1 {
		t.Errorf("artist rows spelling either name = %d, want the one renamed row", n)
	}
	assertVerifyClean(t, st)
}

// TestRenameEntityRefusesSplitAcrossFolders: an album whose songs sit in two folders is one a
// rename can move while something but its key holds the ones of the other folder. A release id
// in their files does. With nothing left to, a merge whose fold was forgotten, the rename would
// land the two apart, and is refused with nothing written.
func TestRenameEntityRefusesSplitAcrossFolders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, held := range []bool{true, false} {
		t.Run(map[bool]string{true: "held by a release id", false: "held by nothing"}[held], func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			const release = "dddddddd-1111-2222-3333-444444444444"
			song := func(folder, n, id string) model.PID {
				s := xTrack("Band", "Album", n)
				s.path, s.mbRelease = "/lib/"+folder+"/"+n+".flac", id
				return putTrack(t, st, lib.ID, s).ItemPID
			}
			pids := []model.PID{song("album", "1", "")}
			album := albumPIDByItem(t, st, pids[0])
			if held {
				if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": release},
					model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
				pids = append(pids, song("elsewhere", "2", release))
			} else {
				pids = append(pids, song("elsewhere", "2", ""))
				if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
					t.Fatal(err)
				}
				if err := st.UnfoldEntity(ctx, model.MergeAlbum, scalarStr(t, st, "SELECT key FROM entity_fold WHERE entity_type = 'album'")); err != nil {
					t.Fatal(err)
				}
			}
			_, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "New"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
			if held && err != nil || !held && !waxerr.Is(err, waxerr.CodeConflict) {
				t.Fatalf("rename across folders = %v", err)
			}
			for _, pid := range pids {
				if got := albumPIDByItem(t, st, pid); got != album {
					t.Errorf("a song sits on %s, want %s still", got, album)
				}
			}
			if got, want := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)), map[bool]string{true: "New", false: "Album"}[held]; got != want {
				t.Errorf("the album's title = %q, want %q", got, want)
			}
		})
	}
}

// TestRenamingAGuestAsksNothingOfTheAlbumsFolders: a song of another folder joined an album by
// its release id. A rename of the artist its songs feature moves no key of the album, whose
// folders are then no reason to refuse it.
func TestRenamingAGuestAsksNothingOfTheAlbumsFolders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	const release = "dddddddd-1111-2222-3333-444444444444"
	song := func(folder, n, id string) model.PID {
		s := xTrack("Guest", "One", n)
		s.path, s.albumArt, s.mbRelease = "/lib/"+folder+"/"+n+".flac", "Band", id
		return putTrack(t, st, lib.ID, s).ItemPID
	}
	pids := []model.PID{song("one", "1", ""), song("one", "2", "")}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": release},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	pids = append(pids, song("elsewhere", "3", release))
	if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Guest"), map[string]string{"name": "Visitor"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("rename the guest: %v", err)
	}
	wantOneAlbum(t, st, album, pids, 1, 1)
	assertVerifyClean(t, st)
}

// TestRenameArtistKeepsStatedCoCredits is the credit-loss regression. A file that states
// its own artist list resolves one entity per name while track.artist keeps the joined
// display, and SplitPerformerCredit does not break on a comma or an ampersand. Deriving
// the rename from that column found no name to replace, wrote it back untouched, and the
// pre-pass then renamed the artist row onto the whole credit string while the co-credit
// was dropped. The list now comes from the contributor rows instead.
func TestRenameArtistKeepsStatedCoCredits(t *testing.T) {
	t.Parallel()
	for _, display := range []string{"Alpha & Beta", "Alpha, Beta", "Alpha; Beta"} {
		t.Run(display, func(t *testing.T) {
			st, lib := entityFixture(t)
			ctx := context.Background()
			putTrack(t, st, lib.ID, trackSpec{
				path: "/lib/x/01.flac", essence: "e1", content: "c1", title: "One",
				artist: display, artists: []string{"Alpha", "Beta"}, album: "Album",
			})
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 2 {
				t.Fatalf("artist rows = %d, want the stated list to have resolved two", n)
			}
			pid := entityPID(t, st, "artist", "Alpha")
			if _, err := st.RenameEntity(ctx, model.MergeArtist, pid,
				map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatalf("RenameEntity: %v", err)
			}
			if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid=?", string(pid)); got != "Alpha Prime" {
				t.Errorf("artist name = %q, want Alpha Prime and not the whole credit string", got)
			}
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name='Beta'"); n != 1 {
				t.Error("the co-credit Beta was dropped by the rename")
			}
			if n := scalarInt(t, st,
				"SELECT COUNT(*) FROM item_contributor WHERE role='artist'"); n != 2 {
				t.Errorf("artist contributor rows = %d, want both credits kept", n)
			}
			// The names stay a list of their own, so the display keeps the marks it had.
			if got, want := scalarStr(t, st, "SELECT artist FROM track"), strings.Replace(display, "Alpha", "Alpha Prime", 1); got != want {
				t.Errorf("track artist = %q, want %q", got, want)
			}
		})
	}
}

// TestRenameEntityValidatesAttributionAndLock: the rename is a curation write like every
// other one, so it defaults an empty attribution to a user edit and refuses values the
// other surfaces refuse, rather than storing them.
func TestRenameEntityValidatesAttributionAndLock(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album",
	})
	albumPID := model.PID(scalarStr(t, st, "SELECT pid FROM album"))

	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "X"}, model.Attribution{Provider: "discogs"},
		model.LockUnchanged.By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("provider without an enrichment source = %v, want CodeInvalid", err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "X"}, model.Attribution{},
		model.LockChange("maybe").By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("unknown lock instruction = %v, want CodeInvalid", err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "X"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	// An empty attribution defaults to a user edit, as on every other curation surface.
	if got := scalarStr(t, st, `SELECT source FROM field_provenance fp
		JOIN playable_item pi ON pi.id = fp.item_id WHERE fp.field='album' LIMIT 1`); got != string(model.SourceUser) {
		t.Errorf("recorded provenance source = %q, want user", got)
	}
}

// TestRenameArtistSpansManyAlbums: an artist legitimately sits under as many release
// groups as it has albums, so the chain-rung expectation that every member lands under one
// group must not be applied here.
func TestRenameArtistSpansManyAlbums(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/First/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha", album: "First",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/Second/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Alpha", album: "Second",
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 2 {
		t.Fatalf("release groups = %d, want one per album title", n)
	}
	pid := entityPID(t, st, "artist", "Alpha")
	rep, err := st.RenameEntity(ctx, model.MergeArtist, pid,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity across two albums: %v", err)
	}
	if rep.Outcome != model.EntityRenamed || rep.Members != 2 {
		t.Errorf("report = %+v, want a two-member rename in place", rep)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid=?", string(pid)); got != "Alpha Prime" {
		t.Errorf("artist name = %q, want the new one", got)
	}
}

// TestRenameArtistRefusedWhenPrePassDeclines is the backstop for the coverage rules the
// pre-pass owns. artistRenameCoveredTx checks five reference kinds and declines silently
// on any it cannot satisfy, which used to surface as a successful "refreshed" while the
// entity sat where it was. A release group whose primary_artist_id points at the artist
// without the artist being on its tracks is one such reference, and the shape a
// credit-split transition leaves behind.
func TestRenameArtistRefusedWhenPrePassDeclines(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha", album: "Album",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Gamma/Other/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Gamma", album: "Other",
	})
	pid := entityPID(t, st, "artist", "Alpha")
	// Gamma's group now names Alpha as its primary artist, a reference no member of the
	// rename touches.
	if _, err := st.wdb().ExecContext(ctx, `UPDATE release_group
		SET primary_artist_id = (SELECT id FROM artist WHERE pid = ?)
		WHERE title = 'Other'`, string(pid)); err != nil {
		t.Fatal(err)
	}
	_, err := st.RenameEntity(ctx, model.MergeArtist, pid,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("rename with an uncovered reference = %v, want CodeConflict", err)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid=?", string(pid)); got != "Alpha" {
		t.Errorf("artist name = %q, want the refusal to have written nothing", got)
	}
}

// TestRenameArtistMovesASharedRole: two producers on one item. The credit surface's
// cardinality rule cannot say which of them a batch means, but a rename names one artist
// and one target, so it states the pair rather than leaving the rule to guess. Before
// that, this failed the coverage check and rolled back reporting an uncovered reference,
// which was not the reason.
func TestRenameArtistMovesASharedRole(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/G/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Gamma", album: "Album",
	})
	itemPID := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item"))
	if _, _, err := st.SetItemCredits(ctx, itemPID, model.RoleProducer, []string{"Alpha", "Beta"},
		model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("credit two producers: %v", err)
	}
	artistPID := entityPID(t, st, "artist", "Alpha")
	rep, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenamed || rep.Credits != 1 {
		t.Fatalf("report = %+v, want the row moved with its one credit", rep)
	}
	if len(rep.CreditEdits) != 1 || len(rep.CreditEdits[0].Names) != 2 ||
		rep.CreditEdits[0].Names[0] != "Alpha Prime" || rep.CreditEdits[0].Names[1] != "Beta" {
		t.Fatalf("credit edit = %+v, want only Alpha replaced", rep.CreditEdits)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name='Beta'"); n != 1 {
		t.Error("Beta did not survive the rename of the artist sharing its role")
	}
	assertVerifyClean(t, st)
}

// TestRenameArtistRefusesAKeylessName: a name of dashes alone passes the empty check and
// then has no key. The artist stage skips such a target
// while the applies still run, and resolveArtist drops every name it cannot key, so the
// credits would be deleted and not rebuilt with the rename reporting success. An artist
// held by credits alone has no member for the member-key check to catch this on.
func TestRenameArtistRefusesAKeylessName(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/G/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Gamma", album: "Album",
	})
	itemPID := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item"))
	if _, _, err := st.SetItemCredits(ctx, itemPID, model.RoleProducer, []string{"Alpha"},
		model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("credit: %v", err)
	}
	artistPID := entityPID(t, st, "artist", "Alpha")
	_, err := st.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "---"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("rename to a keyless name = %v, want CodeInvalid", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM item_contributor"); n != 2 {
		t.Errorf("contributor rows = %d, want both kept: the refusal must write nothing", n)
	}
}

// rgPIDOf and albumPIDOf read the heuristic release group an artist and a title key, and
// the album of it whose members sit in folder.
func rgPIDOf(t *testing.T, st *Store, artist, title string) model.PID {
	t.Helper()
	return entityPIDByCol(t, st, "release_group", "match_key",
		identity.ReleaseGroupKey("", identity.MatchKey(artist), title))
}

func albumPIDOf(t *testing.T, st *Store, artist, title, folder string) model.PID {
	t.Helper()
	return entityPIDByCol(t, st, "album", "match_key",
		identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey(artist), title), 0, folder))
}

// assertMerges compares a report's merges with want, in any order.
func assertMerges(t *testing.T, got, want []model.EntityMerge) {
	t.Helper()
	flat := func(ms []model.EntityMerge) []string {
		out := make([]string, 0, len(ms))
		for _, m := range ms {
			out = append(out, string(m.EntityType)+" "+string(m.Loser)+" into "+string(m.Survivor))
		}
		slices.Sort(out)
		return out
	}
	if g, w := flat(got), flat(want); !slices.Equal(g, w) {
		t.Errorf("merges = %v, want %v", g, w)
	}
}

// assertMergeRows checks that the entity deletes the feed holds after seq are exactly the
// merges in want, each naming the row it went into.
func assertMergeRows(t *testing.T, st *Store, seq int64, want []model.EntityMerge) {
	t.Helper()
	changes, err := st.ChangesSince(context.Background(), seq)
	if err != nil {
		t.Fatalf("ChangesSince: %v", err)
	}
	var got []model.EntityMerge
	for _, c := range changes {
		if c.Op == model.OpDelete && model.MergeEntity(c.EntityType).Valid() {
			got = append(got, model.EntityMerge{
				EntityType: model.MergeEntity(c.EntityType), Loser: c.EntityPID, Survivor: c.MergedInto,
			})
		}
	}
	assertMerges(t, got, want)
}

// TestRenameArtistReportsTheReleasesItMerged: an artist merging into another takes along
// its release groups whose titles the survivor already has, and an album whose edition
// shares a folder with the survivor's. The report names each with the entity it went
// into, and so does each delete in the change feed.
func TestRenameArtistReportsTheReleasesItMerged(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for i, s := range []struct{ path, artist, album string }{
		{"/lib/Shared/Same/01.flac", "Alpha", "Same"},
		{"/lib/Shared/Same/02.flac", "Beta", "Same"},
		{"/lib/Alpha/Other/03.flac", "Alpha", "Other"},
		{"/lib/Beta/Other/04.flac", "Beta", "Other"},
	} {
		n := strconv.Itoa(i)
		putTrack(t, st, lib.ID, trackSpec{path: s.path, essence: "e" + n, content: "c" + n, title: "T" + n,
			artist: s.artist, album: s.album})
	}
	alpha, beta := entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Beta")
	want := []model.EntityMerge{
		{EntityType: model.MergeArtist, Loser: alpha, Survivor: beta},
		{EntityType: model.MergeReleaseGroup, Loser: rgPIDOf(t, st, "Alpha", "Same"), Survivor: rgPIDOf(t, st, "Beta", "Same")},
		{EntityType: model.MergeReleaseGroup, Loser: rgPIDOf(t, st, "Alpha", "Other"), Survivor: rgPIDOf(t, st, "Beta", "Other")},
		{EntityType: model.MergeAlbum, Loser: albumPIDOf(t, st, "Alpha", "Same", "/lib/Shared/Same"),
			Survivor: albumPIDOf(t, st, "Beta", "Same", "/lib/Shared/Same")},
	}
	moved := albumPIDOf(t, st, "Alpha", "Other", "/lib/Alpha/Other")
	seq0 := latestSeq(t, st)

	rep, err := st.RenameEntity(ctx, model.MergeArtist, alpha, map[string]string{"name": "Beta"},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenameMerged || rep.MergedInto != beta {
		t.Fatalf("outcome = %q into %q, want merged into %s", rep.Outcome, rep.MergedInto, beta)
	}
	assertMerges(t, rep.Merges, want)
	// Its group merged away, but the album itself sits in a folder of its own and stands.
	if !slices.Equal(rep.MovedAlbums, []model.PID{moved}) {
		t.Errorf("moved albums = %v, want %s alone", rep.MovedAlbums, moved)
	}
	assertMergeRows(t, st, seq0, want)
	assertVerifyClean(t, st)
}

// TestRenameReleaseGroupReportsTheAlbumItMerged: a group renamed onto a key another group
// holds merges into it, and its album merges into the incumbent's where the two editions
// sit in one folder.
func TestRenameReleaseGroupReportsTheAlbumItMerged(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Shared/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", albumArt: "Band", album: "Album"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Shared/Album/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "The Band", albumArt: "The Band", album: "Album"})
	loser, survivor := rgPIDOf(t, st, "Band", "Album"), rgPIDOf(t, st, "The Band", "Album")
	want := []model.EntityMerge{
		{EntityType: model.MergeReleaseGroup, Loser: loser, Survivor: survivor},
		{EntityType: model.MergeAlbum, Loser: albumPIDOf(t, st, "Band", "Album", "/lib/Shared/Album"),
			Survivor: albumPIDOf(t, st, "The Band", "Album", "/lib/Shared/Album")},
	}

	rep, err := st.RenameEntity(ctx, model.MergeReleaseGroup, loser, map[string]string{"album_artist": "The Band"},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenameMerged || rep.MergedInto != survivor {
		t.Fatalf("outcome = %q into %q, want merged into %s", rep.Outcome, rep.MergedInto, survivor)
	}
	assertMerges(t, rep.Merges, want)
	if len(rep.MovedAlbums) != 0 {
		t.Errorf("moved albums = %v, want none: the album merged away", rep.MovedAlbums)
	}
	assertVerifyClean(t, st)
}

// TestRenameAlbumReportsTheGroupItMerged: an album renamed to a title its artist already
// has a group for takes its own group into that one, while the album, in a folder of its
// own, keeps its row and comes out under the incumbent's group.
func TestRenameAlbumReportsTheGroupItMerged(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Wrong/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Wrong"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Right/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Right"})
	album := albumPIDOf(t, st, "Band", "Wrong", "/lib/Band/Wrong")
	want := []model.EntityMerge{
		{EntityType: model.MergeReleaseGroup, Loser: rgPIDOf(t, st, "Band", "Wrong"), Survivor: rgPIDOf(t, st, "Band", "Right")},
	}

	rep, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Right"},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity: %v", err)
	}
	if rep.Outcome != model.EntityRenamed || rep.MergedInto != "" {
		t.Fatalf("outcome = %q into %q, want renamed in place", rep.Outcome, rep.MergedInto)
	}
	assertMerges(t, rep.Merges, want)
	if !slices.Equal(rep.MovedAlbums, []model.PID{album}) {
		t.Errorf("moved albums = %v, want %s", rep.MovedAlbums, album)
	}
	assertVerifyClean(t, st)
}

// leaveMemberless deletes an item the way a fold does, leaving its album with no tracks,
// the shape a split the re-key reconciliation cannot carry leaves until the orphan sweep.
func leaveMemberless(t *testing.T, st *Store, title string) {
	t.Helper()
	ctx := context.Background()
	err := st.writeTx(ctx, func(tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM playable_item WHERE title = ?", title).Scan(&id); err != nil {
			return err
		}
		aff := newAffectedRollups()
		if err := aff.collect(ctx, tx, id); err != nil {
			return err
		}
		var batch entryHolders
		if _, err := deleteItemCascade(ctx, tx, id, &batch); err != nil {
			return err
		}
		if err := batch.settleTx(ctx, tx); err != nil {
			return err
		}
		return maintainRollupsTx(ctx, tx, aff, nowNS())
	})
	if err != nil {
		t.Fatalf("delete %q: %v", title, err)
	}
}

// TestRenameReleaseGroupPastAMemberlessAlbum: an album left with no tracks has nothing to
// carry the rename, so it does not hold the group back. The group moves in place, and the
// memberless album stays under it for the orphan sweep.
func TestRenameReleaseGroupPastAMemberlessAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Album 2/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Album"})
	group := rgPIDOf(t, st, "Band", "Album")
	empty := albumPIDOf(t, st, "Band", "Album", "/lib/Band/Album 2")
	leaveMemberless(t, st, "Two")

	rep, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "Renamed"},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity past a memberless album: %v", err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Errorf("outcome = %q, want renamed in place", rep.Outcome)
	}
	if got := rgPIDOf(t, st, "Band", "Renamed"); got != group {
		t.Errorf("renamed group pid = %s, want the original %s", got, group)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE pid = ? AND release_group_id = (SELECT id FROM release_group WHERE pid = ?)",
		string(empty), string(group)); n != 1 {
		t.Errorf("the memberless album is gone or moved, want it left under the group")
	}
	assertVerifyClean(t, st)
}

// TestRenameArtistPastAMemberlessGroup: a release group whose albums hold no tracks has no
// anchor left to move, so it does not hold back a rename of the artist it points at.
func TestRenameArtistPastAMemberlessGroup(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Other/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Other"})
	artist := entityPID(t, st, "artist", "Band")
	leaveMemberless(t, st, "Two")

	rep, err := st.RenameEntity(ctx, model.MergeArtist, artist, map[string]string{"name": "The Band"},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("RenameEntity past a memberless group: %v", err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Errorf("outcome = %q, want renamed in place", rep.Outcome)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid = ?", string(artist)); got != "The Band" {
		t.Errorf("artist name = %q, want the new one", got)
	}
	assertVerifyClean(t, st)
}

// TestRenameReleaseGroupPastAMemberlessEdition: an edition titled apart from the rest has
// its own title to keep, which refuses a group rename, unless it holds no tracks: then the
// rename retitles nothing of it.
func TestRenameReleaseGroupPastAMemberlessEdition(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const rgMBID = "abababab-abab-abab-abab-abababababab"
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", mbReleaseGroup: rgMBID})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One Deluxe/01.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One (Deluxe Edition)", mbReleaseGroup: rgMBID})
	group := entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	leaveMemberless(t, st, "T2")

	if _, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "One Remastered"},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("RenameEntity past a memberless edition: %v", err)
	}
	if got := scalarStr(t, st, "SELECT title FROM release_group WHERE pid = ?", string(group)); got != "One Remastered" {
		t.Errorf("group title = %q, want the new one", got)
	}
	assertVerifyClean(t, st)
}

// TestRenameArtistPastAnAlbumItDoesNotKey: an album merged from two folders keys each
// member by its own folder, which refuses a rename that would re-key them apart. An artist
// credited on all its tracks under another album artist keys none of them, so renaming that
// artist leaves the album be.
func TestRenameArtistPastAnAlbumItDoesNotKey(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	var pids []model.PID
	for _, n := range []string{"1", "2"} {
		pids = append(pids, putTrack(t, st, lib.ID, trackSpec{path: "/lib/Score Vol " + n + "/" + n + ".flac", essence: "e" + n, content: "c" + n,
			title: "T" + n, artist: "H. Zimmer", albumArt: "Original Soundtrack", album: "Score"}).ItemPID)
	}
	one, two := model.PID(scalarStr(t, st, "SELECT pid FROM album ORDER BY id LIMIT 1")), model.PID(scalarStr(t, st, "SELECT pid FROM album ORDER BY id DESC LIMIT 1"))
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, one, two); err != nil {
		t.Fatalf("merge the folders: %v", err)
	}
	artist := entityPID(t, st, "artist", "H. Zimmer")
	rep, err := st.RenameEntity(ctx, model.MergeArtist, artist, map[string]string{"name": "Hans Zimmer"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if rep.Outcome != model.EntityRenamed || scalarStr(t, st, "SELECT name FROM artist WHERE pid = ?", string(artist)) != "Hans Zimmer" {
		t.Errorf("report = %+v, want the artist renamed", rep)
	}
	for _, pid := range pids {
		if got := scalarStr(t, st, `SELECT al.pid FROM track t JOIN album al ON al.id = t.album_id
			JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(pid)); got != string(one) {
			t.Errorf("album = %s, want the merged %s", got, one)
		}
	}
	assertVerifyClean(t, st)
}

// trackCredit reads a track's artist and album artist texts.
func trackCredit(t *testing.T, st *Store, pid model.PID) (artist, albumArtist string) {
	t.Helper()
	if err := st.rdb().QueryRowContext(context.Background(), `SELECT t.artist, t.album_artist FROM track t
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(pid)).Scan(&artist, &albumArtist); err != nil {
		t.Fatalf("read the credit: %v", err)
	}
	return artist, albumArtist
}

// TestRenameArtistReplacesTheNameWhereItStands: a rename puts the new name where the old one
// stands in each credit and leaves the rest of the text as written, a name beside it, the
// marks between them and a repeat included.
func TestRenameArtistReplacesTheNameWhereItStands(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		artist, albumArtist string
		artists             []string
		want, wantAlbum     string
	}{
		{"Alpha feat. Beta", "Alpha", nil, "Gamma feat. Beta", "Gamma"},
		{"Beta FT Alpha", "Beta", nil, "Beta FT Gamma", "Beta"},
		{"alpha ; Beta / ALPHA", "", nil, "Gamma ; Beta / Gamma", ""},
		{"Alpha", "Alpha; Beta", nil, "Gamma", "Gamma; Beta"},
		{"Alpha with Beta", "", []string{"Alpha", "Beta"}, "Gamma with Beta", ""},
		{"Alpha, The Alphas", "", []string{"Alpha", "The Alphas"}, "Gamma, The Alphas", ""},
		// The display names nobody by a name of their own, so it becomes the names joined.
		{"Two Friends", "", []string{"Beta", "Alpha"}, "Beta, Gamma", ""},
	} {
		t.Run(c.artist, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			ctx := context.Background()
			pid := putTrack(t, st, lib.ID, trackSpec{path: "/lib/One/1.flac", essence: "e1", content: "c1", title: "T",
				artist: c.artist, artists: c.artists, albumArt: c.albumArtist, album: "One"}).ItemPID
			alpha, before := entityPIDByCol(t, st, "artist", "match_key", "alpha"), creditedArtists(t, st, pid)
			rep, err := st.RenameEntity(ctx, model.MergeArtist, alpha, map[string]string{"name": " Gamma "}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			if err != nil {
				t.Fatalf("rename: %v", err)
			}
			if rep.Outcome != model.EntityRenamed || scalarStr(t, st, "SELECT name FROM artist WHERE pid = ?", string(alpha)) != "Gamma" {
				t.Errorf("report = %+v, want the artist renamed in place", rep)
			}
			if artist, album := trackCredit(t, st, pid); artist != c.want || album != c.wantAlbum {
				t.Errorf("credits = %q and %q, want %q and %q", artist, album, c.want, c.wantAlbum)
			}
			for i, n := range before {
				if n == "Alpha" || n == "alpha" {
					before[i] = "Gamma"
				}
			}
			if got := creditedArtists(t, st, pid); !slices.Equal(got, before) {
				t.Errorf("credited artists = %q, want %q", got, before)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestRenameToTheNameHeldWritesNoRow: an artist renamed to the name it has leaves the
// credits that read it alone: no provenance, no lock, no change row. The report still names
// every member with the value its file should hold, for a write-back to put there.
func TestRenameToTheNameHeldWritesNoRow(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	pid := putTrack(t, st, lib.ID, trackSpec{path: "/lib/One/1.flac", essence: "e1", content: "c1", title: "T",
		artist: "Alpha feat. Beta", albumArt: "Alpha", album: "One"}).ItemPID
	if _, _, err := st.SetItemCredits(ctx, pid, model.RoleProducer, []string{"Alpha", "Beta"}, userAttr, model.LockOff.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	rows, seq0 := countRows(t, st, "field_provenance"), latestSeq(t, st)
	rep, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Alpha"), map[string]string{"name": "Alpha"},
		userAttr, model.LockOn.By(nil), model.ForceNone)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Outcome != model.EntityRenameRefreshed || rep.Members != 1 || rep.Credits != 1 {
		t.Errorf("report = %+v, want refreshed over its one member and one credit", rep)
	}
	if len(rep.MemberEdits) != 1 || rep.MemberEdits[0].Fields["artist"] != "Alpha feat. Beta" || rep.MemberEdits[0].Fields["album_artist"] != "Alpha" {
		t.Errorf("member edits = %+v, want the values the track holds", rep.MemberEdits)
	}
	if len(rep.CreditEdits) != 1 || !slices.Equal(rep.CreditEdits[0].Names, []string{"Alpha", "Beta"}) {
		t.Errorf("credit edits = %+v, want the producers the track holds", rep.CreditEdits)
	}
	if n := countRows(t, st, "field_provenance"); n != rows {
		t.Errorf("provenance rows = %d, want the %d there were", n, rows)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM field_provenance WHERE locked = 1"); n != 0 {
		t.Errorf("locked rows = %d, want none taken by a rename that changed nothing", n)
	}
	if seq := latestSeq(t, st); seq != seq0 {
		t.Errorf("change rows appended = %d, want none", seq-seq0)
	}
}

// TestRenameTheSurvivorOfAMerge: after two spellings are merged the survivor renames whole,
// its credits found by the artist they name rather than by how they spell it, the album
// artist among them. Renamed to the name it has, it respells only the credits still reading
// the merged-away name; renamed to that name, it leaves those as they are, locked or not.
func TestRenameTheSurvivorOfAMerge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		to        string
		outcome   model.EntityRenameOutcome
		theX, x   string // what the credits spelled each way read afterwards
		unwritten bool   // the credits spelled The X keep their lock and take no row
	}{
		{"Omega", model.EntityRenamed, "Omega", "Omega", false},
		{"X", model.EntityRenameRefreshed, "X", "X", false},
		{"The X", model.EntityRenamed, "The X", "The X", true},
	} {
		t.Run(c.to, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			put := func(artist, album, n string) model.PID {
				spec := xTrack(artist, album, n)
				spec.albumArt = artist
				return putTrack(t, st, lib.ID, spec).ItemPID
			}
			old, own := []model.PID{put("The X", "One", "1"), put("The X", "One", "2")}, put("X", "Two", "1")
			x := entityPID(t, st, "artist", "X")
			if _, err := st.MergeEntity(ctx, model.MergeArtist, x, entityPID(t, st, "artist", "The X")); err != nil {
				t.Fatal(err)
			}
			album, other := albumPIDByItem(t, st, old[0]), albumPIDByItem(t, st, own)
			if err := st.LockFields(ctx, old[1], model.Attribution{}, "artist"); err != nil {
				t.Fatal(err)
			}
			seq0 := latestSeq(t, st)
			rep, err := st.RenameEntity(ctx, model.MergeArtist, x, map[string]string{"name": c.to}, userAttr, model.LockUnchanged.By(nil), model.ForceOf(!c.unwritten))
			if err != nil {
				t.Fatalf("rename: %v", err)
			}
			if rep.Outcome != c.outcome || rep.Members != 3 {
				t.Errorf("report = %+v, want %s over 3 members", rep, c.outcome)
			}
			if n := countRows(t, st, "artist"); n != 1 || scalarStr(t, st, "SELECT name FROM artist WHERE pid = ?", string(x)) != c.to {
				t.Errorf("artists = %d, want X alone, named %s", n, c.to)
			}
			for _, pid := range old {
				if artist, albumArtist := trackCredit(t, st, pid); artist != c.theX || albumArtist != c.theX {
					t.Errorf("credits = %q and %q, want %q", artist, albumArtist, c.theX)
				}
				if got := albumPIDByItem(t, st, pid); got != album {
					t.Errorf("album = %s, want %s kept", got, album)
				}
				if n := changeCountFor(t, st, seq0, "item", string(pid), model.OpUpdate); (n == 0) != c.unwritten {
					t.Errorf("item change rows = %d, want none only where its credits read the name already (%v)", n, c.unwritten)
				}
			}
			if artist, albumArtist := trackCredit(t, st, own); artist != c.x || albumArtist != c.x {
				t.Errorf("the survivor's own credits = %q and %q, want %q", artist, albumArtist, c.x)
			}
			if got := albumPIDByItem(t, st, own); got != other {
				t.Errorf("the survivor's own album = %s, want %s kept", got, other)
			}
			wantSearchInStep(t, st)
			assertVerifyClean(t, st)
		})
	}
}

// TestRenameArtistLeavesACoCreditedArtistsName: renaming one artist of a joint credit says
// nothing about the other, whose merged-away spelling in the text must not become its name.
func TestRenameArtistLeavesACoCreditedArtistsName(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, xTrack("The Beta feat. Alpha", "One", "1"))
	putTrack(t, st, lib.ID, xTrack("Beta", "Gone", "1"))
	beta := entityPID(t, st, "artist", "Beta")
	if _, err := st.MergeEntity(ctx, model.MergeArtist, beta, entityPID(t, st, "artist", "The Beta")); err != nil {
		t.Fatal(err)
	}
	leaveMemberless(t, st, "Gone1")
	if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Alpha"), map[string]string{"name": "Gamma"},
		userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid = ?", string(beta)); got != "Beta" {
		t.Errorf("the co-credited artist is now %q, want Beta", got)
	}
	if got := scalarStr(t, st, "SELECT artist FROM track"); got != "The Beta feat. Gamma" {
		t.Errorf("track artist = %q, want the other name as its file spells it", got)
	}
	assertVerifyClean(t, st)
}

// TestRenameArtistKeepsAnAlbumWithAStatedListWhole: an album naming no album artist holds a
// track crediting Alpha and one stating Alpha and Beta one by one, both filed under Alpha.
// The rename re-keys them together, so the album is not split or refused.
func TestRenameArtistKeepsAnAlbumWithAStatedListWhole(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	joint := xTrack("Alpha, Beta", "One", "2")
	joint.artists = []string{"Alpha", "Beta"}
	pids := []model.PID{putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1")).ItemPID, putTrack(t, st, lib.ID, joint).ItemPID}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Alpha"), map[string]string{"name": "Gamma"},
		userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("rename: %v", err)
	}
	wantOneAlbum(t, st, album, pids, 1, 1)
	if got := creditedArtists(t, st, pids[1]); !slices.Equal(got, []string{"Gamma", "Beta"}) {
		t.Errorf("credited artists = %q, want Gamma and Beta", got)
	}
}

// TestRenameOntoACoCreditNamesThemOnce: an artist renamed to somebody credited beside them is
// one credit from then on, standing where the first of the two did, under the name given.
func TestRenameOntoACoCreditNamesThemOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, to := range []string{"Diddy", "P. Diddy"} {
		t.Run(to, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			first, last := xTrack("Puff Daddy, Diddy", "One", "1"), xTrack("Diddy, Guest, Puff Daddy", "Two", "1")
			first.artists, last.artists = []string{"Puff Daddy", "Diddy"}, []string{"Diddy", "Guest", "Puff Daddy"}
			pids := []model.PID{putTrack(t, st, lib.ID, first).ItemPID, putTrack(t, st, lib.ID, last).ItemPID}
			putTrack(t, st, lib.ID, xTrack("P. Diddy", "Three", "1"))
			diddy := entityPID(t, st, "artist", "Diddy")
			if _, err := st.MergeEntity(ctx, model.MergeArtist, diddy, entityPID(t, st, "artist", "P. Diddy")); err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.SetItemCredits(ctx, pids[0], model.RoleProducer, []string{"Diddy", "Puff Daddy"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
				t.Fatal(err)
			}
			if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Puff Daddy"), map[string]string{"name": to}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			for i, want := range []string{to, to + ", Guest"} {
				if got, _ := trackCredit(t, st, pids[i]); got != want {
					t.Errorf("track %d reads %q, want %q", i+1, got, want)
				}
			}
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM item_contributor WHERE role = 'producer'"); n != 1 {
				t.Errorf("producers = %d, want the one", n)
			}
			wantSearchInStep(t, st)
			assertVerifyClean(t, st)
		})
	}
}

// TestRenameArtistRefusesANameThatIsSeveral: a credit spelled "Gamma feat. Delta" names two
// artists, so no one artist can be called that. The refusal says so and writes nothing.
func TestRenameArtistRefusesANameThatIsSeveral(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	for _, name := range []string{"Gamma feat. Delta", "Gamma; Delta", "Gamma / Delta"} {
		_, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Alpha"), map[string]string{"name": name},
			userAttr, model.LockUnchanged.By(nil), model.ForceNone)
		if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), `"Gamma", "Delta"`) {
			t.Errorf("rename to %q = %v, want CodeInvalid naming the two artists", name, err)
		}
	}
	if got := scalarStr(t, st, "SELECT artist FROM track"); got != "Alpha" {
		t.Errorf("track artist = %q after the refusals, want Alpha", got)
	}
}

// TestRenameAnAuthorRefusesANameThatIsSeveral: a book's author and narrator are read back
// split on "&", as a music credit is not. An artist a book credits cannot take a name with
// one in it, whatever is forced, and an artist only music credits can.
func TestRenameAnAuthorRefusesANameThatIsSeveral(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	book := putBook(t, st, lib.ID, bookSpec{path: "/lib/b/1.m4b", essence: "be1", content: "bc1", title: "Relic",
		author: "Preston and Child", narrators: []string{"Cast and Crew"}}).ItemPID
	song := putTrack(t, st, lib.ID, xTrack("Hall and Oates", "One", "1")).ItemPID
	if _, _, err := st.SetItemCredits(ctx, song, model.RoleProducer, []string{"Hall and Oates"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for from, to := range map[string]string{"Preston and Child": "Preston & Child", "Cast and Crew": "Cast & Crew"} {
		_, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", from), map[string]string{"name": to}, userAttr, model.LockUnchanged.By(nil), model.ForceAll)
		one, two, _ := strings.Cut(to, " & ")
		if !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), strconv.Quote(one)+", "+strconv.Quote(two)) {
			t.Errorf("rename to %q = %v, want CodeInvalid naming the two people", to, err)
		}
	}
	if now, err := st.LatestChangeSeq(ctx); err != nil || now != seq {
		t.Errorf("change seq = %d (err %v) after the refusals, want %d", now, err, seq)
	}
	if got := bookColumn(t, st, book, "author"); got != "Preston and Child" {
		t.Errorf("book author = %q after the refusal", got)
	}
	if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Hall and Oates"), map[string]string{"name": "Hall & Oates"},
		userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Errorf("rename of an artist only music credits: %v", err)
	}
}

// TestRenameAnAuthorOfACoWrittenBook: a book's author moves on the credit surface, so the
// other author stays one of its own and the display still names both.
func TestRenameAnAuthorOfACoWrittenBook(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	pid := putBook(t, st, lib.ID, bookSpec{path: "/lib/b/1.m4b", essence: "be1", content: "bc1", title: "Good Omens",
		author: "N. Gaiman; Terry Pratchett"}).ItemPID
	author := entityPID(t, st, "artist", "N. Gaiman")
	rep, err := st.RenameEntity(ctx, model.MergeArtist, author, map[string]string{"name": "Neil Gaiman"}, userAttr, model.LockOn.By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if rep.Outcome != model.EntityRenamed || rep.Members != 0 || rep.Credits != 1 ||
		!slices.Equal(rep.CreditEdits[0].Names, []string{"Neil Gaiman", "Terry Pratchett"}) || rep.CreditEdits[0].Role != model.RoleAuthor {
		t.Errorf("report = %+v, want the author credit renamed", rep)
	}
	if got := bookColumn(t, st, pid, "author"); got != "Neil Gaiman, Terry Pratchett" {
		t.Errorf("book author = %q", got)
	}
	if got := bookCreditNames(t, st, pid); got != "Neil Gaiman|Terry Pratchett" {
		t.Errorf("author credits = %q, want both", got)
	}
	if got := scalarStr(t, st, "SELECT a.pid FROM book b JOIN artist a ON a.id = b.author_id"); got != string(author) {
		t.Errorf("the book's author = %s, want the renamed %s", got, author)
	}
	if provenanceLocked(t, st, pid, model.CreditField(model.RoleAuthor)) != 1 {
		t.Error("the locking rename left the author credit unlocked")
	}
	assertVerifyClean(t, st)
}

// TestRenameToAMergedNameReindexesTheCreditsItLeaves: the survivor of a merge takes the name
// the merge retired. A track reading that name already is not written to, and its search row
// still stops naming the artist by the old one.
func TestRenameToAMergedNameReindexesTheCreditsItLeaves(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, xTrack("Shawn Carter", "One", "1"))
	putTrack(t, st, lib.ID, xTrack("Jay-Z", "Two", "1"))
	jay := entityPID(t, st, "artist", "Jay-Z")
	if _, err := st.MergeEntity(ctx, model.MergeArtist, jay, entityPID(t, st, "artist", "Shawn Carter")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeArtist, jay, map[string]string{"name": "Shawn Carter"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	wantSearchInStep(t, st)
}

// TestRenameRespellsTheCreditsAMergeLeft: a merge leaves the composer and author displays
// spelled as they were. Renaming the survivor to the name it has respells those, and
// renaming it to the name they read leaves them, their rows and their locks alone.
func TestRenameRespellsTheCreditsAMergeLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, to := range []string{"X", "The X"} {
		t.Run(to, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			track := putTrack(t, st, lib.ID, xTrack("Band", "One", "1")).ItemPID
			book := putBook(t, st, lib.ID, bookSpec{path: "/lib/b/1.m4b", essence: "be1", content: "bc1", title: "Book", author: "The X"}).ItemPID
			putTrack(t, st, lib.ID, xTrack("X", "Two", "1"))
			if _, _, err := st.SetItemCredits(ctx, track, model.RoleComposer, []string{"The X", "Zed"}, userAttr, model.LockOff.By(nil), model.ForceNone, false); err != nil {
				t.Fatal(err)
			}
			x := entityPID(t, st, "artist", "X")
			if _, err := st.MergeEntity(ctx, model.MergeArtist, x, entityPID(t, st, "artist", "The X")); err != nil {
				t.Fatal(err)
			}
			rep, err := st.RenameEntity(ctx, model.MergeArtist, x, map[string]string{"name": to}, userAttr, model.LockOn.By(nil), model.ForceNone)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Credits != 2 {
				t.Errorf("credits = %d, want the composer and the author", rep.Credits)
			}
			if got := scalarStr(t, st, "SELECT composer FROM track WHERE composer <> ''"); got != to+"; Zed" {
				t.Errorf("composer = %q, want %q", got, to+"; Zed")
			}
			if got := bookColumn(t, st, book, "author"); got != to {
				t.Errorf("author = %q, want %q", got, to)
			}
			wantLock := map[string]int{"X": 1, "The X": 0}[to]
			if got := provenanceLocked(t, st, track, model.CreditField(model.RoleComposer)); got != wantLock {
				t.Errorf("composer credit lock = %d, want %d", got, wantLock)
			}
			wantSearchInStep(t, st)
			assertVerifyClean(t, st)
		})
	}
}

// TestRenameABandWhoseNameReadsAsTwo: a file's one id says "AC / DC" is one artist, in both
// its credits, though the text splits in two. Renaming the band replaces the whole name.
func TestRenameABandWhoseNameReadsAsTwo(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	ids := []string{"67676767-6767-6767-6767-676767676767"}
	spec := xTrack("AC / DC", "Back in Black", "1")
	spec.albumArt, spec.mbArtists, spec.mbAlbumArtists = "AC / DC", ids, ids
	pid := putTrack(t, st, lib.ID, spec).ItemPID
	band := entityPID(t, st, "artist", "AC / DC")
	if _, err := st.RenameEntity(ctx, model.MergeArtist, band, map[string]string{"name": "AC/DC"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if artist, albumArtist := trackCredit(t, st, pid); artist != "AC/DC" || albumArtist != "AC/DC" {
		t.Errorf("credits = %q and %q, want AC/DC in both", artist, albumArtist)
	}
	if n := countRows(t, st, "artist"); n != 1 || entityPID(t, st, "artist", "AC/DC") != band {
		t.Errorf("artists = %d, want the band alone", n)
	}
	assertVerifyClean(t, st)
}

// TestANameItsTracksReadAlreadyReachesTheEntity: an album, its group and an artist show the
// spelling of the first track scanned, which a fix of that one track leaves behind. Sending
// every track the spelling they now read, or renaming the entity to it, shows it.
func TestANameItsTracksReadAlreadyReachesTheEntity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rename := func(et model.MergeEntity, field, to string) func(*Store, []model.PID) error {
		table := map[model.MergeEntity]string{model.MergeAlbum: "album", model.MergeReleaseGroup: "release_group", model.MergeArtist: "artist"}[et]
		return func(st *Store, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, et, model.PID(scalarStr(t, st, "SELECT pid FROM "+table)), map[string]string{field: to}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}
	}
	send := func(field, to string) func(*Store, []model.PID) error {
		return func(st *Store, pids []model.PID) error {
			_, err := st.EditManyFields(ctx, pids, map[string]string{field: to}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}
	}
	for _, c := range []struct {
		name   string
		send   func(*Store, []model.PID) error
		titled bool
	}{
		{"an album rename", rename(model.MergeAlbum, "album", "Abbey Road"), true},
		{"a group rename", rename(model.MergeReleaseGroup, "album", "Abbey Road"), true},
		{"the tracks' album sent again", send("album", "Abbey Road"), true},
		{"an artist rename", rename(model.MergeArtist, "name", "The Beatles"), false},
		{"the tracks' artist sent again", send("artist", "The Beatles"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			first, second := xTrack("the beatles", "Abbey road", "1"), xTrack("The Beatles", "Abbey Road", "2")
			second.path = "/lib/Abbey road/2.flac"
			pids := []model.PID{putTrack(t, st, lib.ID, first).ItemPID, putTrack(t, st, lib.ID, second).ItemPID}
			if err := st.EditItemFields(ctx, pids[0], map[string]string{"artist": "The Beatles", "album": "Abbey Road"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if err := c.send(st, pids); err != nil {
				t.Fatal(err)
			}
			want := []string{"Abbey road", "Abbey road", "The Beatles"}
			if c.titled {
				want = []string{"Abbey Road", "Abbey Road", "the beatles"}
			}
			got := []string{scalarStr(t, st, "SELECT title FROM album"), scalarStr(t, st, "SELECT title FROM release_group"), scalarStr(t, st, "SELECT name FROM artist")}
			if !slices.Equal(got, want) {
				t.Errorf("album, group and artist read %q, want %q", got, want)
			}
			wantSearchInStep(t, st)
			assertVerifyClean(t, st)
		})
	}
}

// TestAMergedAlbumKeepsItsTitleThroughAFormSave: the tracks left on a merged album all read
// the title the merge retired. Sending it back as it stands renames nothing, and asking for
// it on the album does.
func TestAMergedAlbumKeepsItsTitleThroughAFormSave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	own := putTrack(t, st, lib.ID, xTrack("Band", "One", "1"))
	var pids []model.PID
	for _, n := range []string{"1", "2"} {
		pids = append(pids, putTrack(t, st, lib.ID, xTrack("Band", "One Deluxe", n)).ItemPID)
	}
	one, deluxe := albumPIDByItem(t, st, own.ItemPID), albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, one, deluxe); err != nil {
		t.Fatal(err)
	}
	leaveMemberless(t, st, "One1")
	title := func() string { return scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(one)) }
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "One Deluxe", "artist": "Band"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if got := title(); got != "One" {
		t.Errorf("the album reads %q after its tracks were saved as they stood, want One", got)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, one, map[string]string{"album": "One Deluxe"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := title(); got != "One Deluxe" {
		t.Errorf("the album reads %q after a rename to the title its tracks read, want One Deluxe", got)
	}
	for i, pid := range pids {
		if got := albumPIDByItem(t, st, pid); got != one {
			t.Errorf("track %d sits on album %s, want %s", i+1, got, one)
		}
	}
	assertVerifyClean(t, st)
}
