package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
)

// heldFixture scans an album of two songs, One by Alpha in /lib/one, and a song Solo by Beta in
// /lib/two, which it then puts on the album.
func heldFixture(t *testing.T) (st *Store, lib *model.Library, album int, songs []trackSpec) {
	t.Helper()
	st, lib = entityFixture(t)
	for i, s := range []trackSpec{
		{path: "/lib/one/1.flac", artist: "Alpha", albumArt: "Alpha", album: "One", year: 1975, trackNo: 1},
		{path: "/lib/one/2.flac", artist: "Alpha", albumArt: "Alpha", album: "One", year: 1975, trackNo: 2},
		{path: "/lib/two/1.flac", artist: "Beta", albumArt: "Beta", album: "Solo", year: 2011, trackNo: 1},
	} {
		s.title, s.essence, s.content, s.preserveLocks = fmt.Sprint("T", i+1), fmt.Sprint("e", i), fmt.Sprint("c", i), true
		putTrack(t, st, lib.ID, s)
		songs = append(songs, s)
	}
	album = memberAlbumID(t, st, heldPID(t, st, "T1"))
	editAlbum(t, st, "T3", model.AlbumTarget{On: model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE id = ?", album))}, nil)
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_id = ? AND album_held = 1", album); n != 1 {
		t.Fatalf("%d songs are held on the album, want one", n)
	}
	return st, lib, album, songs
}

func heldPID(t *testing.T, st *Store, title string) model.PID {
	t.Helper()
	return model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = ?", title))
}

func editAlbum(t *testing.T, st *Store, title string, album model.AlbumTarget, fields map[string]string) {
	t.Helper()
	if _, err := st.EditItemsFields(context.Background(), []model.ItemFieldEdit{{ItemPID: heldPID(t, st, title), Fields: fields, Album: album}},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll, false); err != nil {
		t.Fatalf("edit %s: %v", title, err)
	}
}

func albumLine(t *testing.T, st *Store, album int) string {
	t.Helper()
	return scalarStr(t, st, `SELECT al.title || '|' || COALESCE(al.year, '-') || '|' || replace(al.match_key, char(31), '/') || '|' || COALESCE(al.mbid, '-') || '|' || rg.title || '|' ||
		COALESCE((SELECT name FROM artist WHERE id = rg.primary_artist_id), '-') FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.id = ?`, album)
}

// TestAGuestSaysNothingOfItsAlbum: what a song held on an album states is not the album's, and not
// its consistency's either. Once the album has no other song the guest speaks for it.
func TestAGuestSaysNothingOfItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, album, songs := heldFixture(t)
	const key = "al:rg:alpha/one///lib one"
	want := "One|1975|" + key + "|-|One|Alpha"
	if got := albumLine(t, st, album); got != want {
		t.Errorf("the album is %q, want %q", got, want)
	}
	issues, err := st.InconsistentAlbums(ctx)
	if err != nil || len(issues) != 0 {
		t.Errorf("inconsistent albums = %+v (err %v), want none", issues, err)
	}
	// An album of the song's own names is no part of this one.
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/two/2.flac", title: "T4", essence: "e9", content: "c9", artist: "Beta", albumArt: "Beta", album: "Solo", trackNo: 2})
	split, err := st.SplitAlbums(ctx)
	if err != nil || len(split) != 0 {
		t.Errorf("split albums = %+v (err %v), want none", split, err)
	}
	assertVerifyClean(t, st)

	// Its own songs retagged take the album along, and the guest.
	for i := range songs[:2] {
		s := songs[i]
		s.album, s.content = "Uno", s.content+"b"
		putTrack(t, st, lib.ID, s)
	}
	if got, want := albumLine(t, st, album), "Uno|1975|al:rg:alpha/uno///lib one|-|Uno|Alpha"; got != want {
		t.Errorf("retagged, the album is %q, want %q", got, want)
	}
	if got := memberAlbumID(t, st, heldPID(t, st, "T3")); got != album {
		t.Errorf("the guest is on album %d, want %d", got, album)
	}
	assertVerifyClean(t, st)
}

// TestAGuestLeadsNoClear: an album keyed on its release id gives the id up. Its key is made from one
// of its own songs, though the guest's file names the release too, states the title and came first.
func TestAGuestLeadsNoClear(t *testing.T) {
	t.Parallel()
	const release = "5a5a5a5a-5a5a-5a5a-5a5a-5a5a5a5a5a5a"
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/two/1.flac", title: "T3", essence: "e3", content: "c3", artist: "Beta", albumArt: "Beta", album: "One"})
	for i, id := range []string{release, ""} {
		putTrack(t, st, lib.ID, trackSpec{path: fmt.Sprintf("/lib/one/%d.flac", i), title: fmt.Sprint("T", i+1), essence: fmt.Sprint("e", i), content: fmt.Sprint("c", i),
			artist: "Alpha", albumArt: "Alpha", album: "One", mbRelease: id})
	}
	album := memberAlbumID(t, st, heldPID(t, st, "T1"))
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE id = ?", album))
	editAlbum(t, st, "T3", model.AlbumTarget{On: pid}, nil)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/two/1.flac", title: "T3", essence: "e3", content: "c3b", artist: "Beta", albumArt: "Beta", album: "One", mbRelease: release, preserveLocks: true})
	rep, err := st.EditEntityFields(context.Background(), model.MergeAlbum, pid, map[string]string{"mbid": ""}, model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MergedInto == "" {
		t.Fatalf("report = %+v, want the album merged into its untagged songs' own", rep)
	}
	into := scalarInt(t, st, "SELECT id FROM album WHERE pid = ?", string(rep.MergedInto))
	if got := scalarStr(t, st, "SELECT replace(match_key, char(31), '/') FROM album WHERE id = ?", into); got != "al:rg:alpha/one///lib one" {
		t.Errorf("the album is keyed %q, want by its own songs' names", got)
	}
	if got := scalarStr(t, st, "SELECT album_id || ' ' || album_held FROM track t JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title = 'T3'"); got != fmt.Sprint(into, " 1") {
		t.Errorf("the guest is on (album, held) %q, want %d and held", got, into)
	}
	assertVerifyClean(t, st)
}

// TestAGuestMovesNoKey: an album's key names its own songs' folder wherever a guest's file goes, and
// goes with the last of them though a guest's file stays there. With none of its own left, the album
// follows those held on it, so that a song put beside them finds it.
func TestAGuestMovesNoKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _, album, _ := heldFixture(t)
	move := func(title, from, to string) {
		t.Helper()
		if err := st.writeTx(ctx, func(tx *sql.Tx) error {
			var id int64
			if err := tx.QueryRowContext(ctx, "SELECT jf.file_id FROM item_file jf JOIN playable_item pi ON pi.id = jf.item_id WHERE pi.title = ?", title).Scan(&id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE file SET path = ?, display_path = ? WHERE id = ?", []byte(to), to, id); err != nil {
				return err
			}
			return albumFollowsFileTx(ctx, tx, st.log, id, []byte(from), []byte(to))
		}); err != nil {
			t.Fatal(err)
		}
	}
	key := func() string {
		t.Helper()
		return scalarStr(t, st, "SELECT replace(match_key, char(31), '/') || ' ' || (SELECT COUNT(*) FROM entity_fold) FROM album WHERE id = ?", album)
	}
	for _, m := range []struct{ title, from, to, want string }{
		{"T3", "/lib/two/1.flac", "/lib/one/3.flac", "al:rg:alpha/one///lib one 0"},
		{"T1", "/lib/one/1.flac", "/lib/new/1.flac", "al:rg:alpha/one///lib one 1"},
		{"T2", "/lib/one/2.flac", "/lib/new/2.flac", "al:rg:alpha/one///lib new 0"},
	} {
		if move(m.title, m.from, m.to); key() != m.want {
			t.Errorf("%s moved: the album's key and folds are %q, want %q", m.title, key(), m.want)
		}
	}
	for _, title := range []string{"T1", "T2"} {
		if _, err := st.wdb().ExecContext(ctx, "UPDATE playable_item SET state = 'archived', archive_reason = 'trash' WHERE title = ?", title); err != nil {
			t.Fatal(err)
		}
	}
	if move("T3", "/lib/one/3.flac", "/lib/last/3.flac"); key() != "al:rg:alpha/one///lib last 0" {
		t.Errorf("the last song moved: the album's key and folds are %q, want it to follow", key())
	}
}

// TestAnEditOfAGuestLeavesItsAlbumAlone: a song held on an album is given other names. An album of
// which it is the only one left is not renamed after it, one whose own songs are all given another
// title by an edit is left to it, and a renamed album keeps it.
func TestAnEditOfAGuestLeavesItsAlbumAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _, album, _ := heldFixture(t)
	was := albumLine(t, st, album)
	editAlbum(t, st, "T3", model.AlbumTarget{}, map[string]string{"artist": "Gamma", "album_artist": "Gamma"})
	if got := albumLine(t, st, album); got != was || memberAlbumID(t, st, heldPID(t, st, "T3")) != album {
		t.Errorf("a guest given another artist: the album is %q, want %q with the guest still on it", got, was)
	}
	if _, err := st.EditManyFields(ctx, []model.PID{heldPID(t, st, "T1"), heldPID(t, st, "T2")}, map[string]string{"album": "Uno"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll, false); err != nil {
		t.Fatal(err)
	}
	// With no song of its own left it has the year and the artist the guest states.
	if got := albumLine(t, st, album); got != "One|2011|al:rg:alpha/one///lib one|-|One|Gamma" || memberAlbumID(t, st, heldPID(t, st, "T3")) != album {
		t.Errorf("its own songs retitled: the album is %q, want One with the guest still on it", got)
	}
	uno := memberAlbumID(t, st, heldPID(t, st, "T1"))
	if got := albumLine(t, st, uno); got != "Uno|1975|al:rg:alpha/uno///lib one|-|Uno|Alpha" || memberAlbumID(t, st, heldPID(t, st, "T2")) != uno {
		t.Errorf("its own songs retitled: they are on %q, want both on Uno", got)
	}
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE id = ?", album))
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, pid, map[string]string{"album": "Eins"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	if got := albumLine(t, st, album); got != "Eins|2011|al:rg:gamma/eins///lib two|-|Eins|Gamma" || memberAlbumID(t, st, heldPID(t, st, "T3")) != album {
		t.Errorf("renamed: the album is %q, want Eins with the guest still on it", got)
	}
	assertVerifyClean(t, st)
}

// TestAGuestNeedsNoFold: songs merged into an album are held there by a fold. Put on it by its pid
// the one needs that no more, and the fold goes with the last song that did.
func TestAGuestNeedsNoFold(t *testing.T) {
	t.Parallel()
	st, _, album, _ := heldFixture(t)
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE id = ?", album))
	// A fold nobody asked for, as an edit of a song leaves one.
	if _, err := st.wdb().ExecContext(context.Background(), "INSERT INTO entity_fold(entity_type, key, entity_pid, created_at, name, named) VALUES ('album', 'al:rg:beta'||char(31)||'solo'||char(31)||char(31)||char(31)||'lib two', ?, 1, 'Solo', 1)", string(pid)); err != nil {
		t.Fatal(err)
	}
	editAlbum(t, st, "T3", model.AlbumTarget{On: pid}, nil)
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_fold"); n != 0 {
		t.Errorf("%d folds are left, want none", n)
	}
	editAlbum(t, st, "T3", model.AlbumTarget{Off: true}, nil)
	if got := scalarStr(t, st, "SELECT title FROM album WHERE id = ?", memberAlbumID(t, st, heldPID(t, st, "T3"))); got != "Solo" {
		t.Errorf("taken off, the song is on %q, want Solo", got)
	}
	assertVerifyClean(t, st)
}

// TestAGuestIsNotAskedAbout: the enrichment pass looks a release group up by what its albums' own
// songs state and sound like, though somebody put a song there that the catalog had before them, and a
// search names the album by them.
func TestAGuestIsNotAskedAbout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/a/1.flac", title: "T3", essence: "e3", content: "c3", artist: "Beta", albumArt: "Beta", album: "Upload", durationMS: 9000})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/one/1.flac", title: "T1", essence: "e1", content: "c1", artist: "Queen", album: "Greatest Hits", compilation: true, durationMS: 7000})
	album := memberAlbumID(t, st, heldPID(t, st, "T1"))
	editAlbum(t, st, "T3", model.AlbumTarget{On: model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE id = ?", album))}, nil)
	group := int64(scalarInt(t, st, "SELECT release_group_id FROM album WHERE id = ?", album))
	got, err := st.ReleaseGroupsNeedingEnrichment(ctx, model.EnrichQueueOptions{}, 0, 10, true, []int64{group})
	if err != nil || len(got) != 1 {
		t.Fatalf("groups = %+v (err %v), want one", got, err)
	}
	if got[0].ArtistName != "Queen" || got[0].FilePath != "/lib/one/1.flac" {
		t.Errorf("the group is asked for by %q and the sound of %s, want Queen and its own song", got[0].ArtistName, got[0].FilePath)
	}
	// A compilation naming no album artist is filed under Various Artists, whoever the guest names.
	if hits := search(t, st, "greatest hits", read.SearchOptions{}).Albums; len(hits) != 1 || hits[0].Subtitle != "Various Artists" {
		t.Errorf("a search finds the albums %+v, want the one by Various Artists", hits)
	}
}
