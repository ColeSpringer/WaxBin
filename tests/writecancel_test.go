package tests

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testcancel"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// A write-back is canceled by a closing host or an impatient person, and a file in it can have
// been written by then. These hold the catalog to what the disk came to hold.

// TestACancelAfterAFilesWriteKeepsItsRecord: a cancel lands as the credit of a song has gone into
// its file. The catalog has the file as written, so the next scan does not take it for another
// program's work, and the ids that went with the credit come back with it.
func TestACancelAfterAFilesWriteKeepsItsRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tags := [][]string{{"ARTIST", "Alpha feat. Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}}
	c := newCreditedLibrary(t, ctx, "song.mp3", tags)
	if err := c.lib.EditFields(testcancel.OnceWritten(t, c.path), c.item, map[string]string{"artist": "Gamma"},
		waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("the edit's one file was written: %v", err)
	}
	c.want(t, ctx, "credited", [][]string{{"ARTIST", "Gamma"}, {"MUSICBRAINZ_ARTISTID"}})
	hash, err := identity.ContentHash(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if got := catalogScalar[string](t, ctx, c.db, "SELECT content_hash FROM file"); got != hash {
		t.Errorf("the catalog's content hash = %s, want the written file's %s", got, hash)
	}
	if n := catalogScalar[int](t, ctx, c.db, "SELECT COUNT(*) FROM file_diagnostic WHERE code = 'tag_write_owed'"); n != 0 {
		t.Errorf("%d writes still owed, want none", n)
	}
	scanLib(t, ctx, c.lib)
	c.edit(t, ctx, map[string]string{"artist": "Alpha feat. Beta"})
	c.want(t, ctx, "credited back", tags)
}

// TestACanceledTitleKeepsTheBook: a cancel lands as the last part of a book has taken its new
// title. The book goes by that title from then on, so a scan that reads every part again finds
// the book it was and not a new one. One that lands at the first part cuts the edit short, and
// the edit says so.
func TestACanceledTitleKeepsTheBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	parts := make([]string, 3)
	for i := range parts {
		parts[i] = filepath.Join(root, "Book", "part"+string(rune('1'+i))+".mp3")
		writeCreditedSong(t, ctx, parts[i], "Part", "Old", byte(i+1), []string{"A Narrator"}, nil)
		tagFile(t, ctx, parts[i], [][]string{{"GENRE", "Audiobook"}, {"ALBUMARTIST", "Alpha"}})
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	book := func() model.PID {
		return model.PID(catalogScalar[string](t, ctx, db, "SELECT group_concat(pid) FROM playable_item"))
	}
	was := book()
	title := func(title, cancelAt string) error {
		return lib.EditFields(testcancel.OnceWritten(t, cancelAt), was, map[string]string{"title": title}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true})
	}
	if err := title("Newer", parts[0]); !waxerr.Is(err, waxerr.CodeCanceled) {
		t.Errorf("canceled at the first part: err = %v, want the cancel", err)
	}
	if err := title("New", parts[2]); err != nil {
		t.Fatalf("each part was written: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if now := book(); now != was {
		t.Errorf("books after the scan = %s, want %s alone", now, was)
	}
}

// TestACanceledArtistIDReportsWhatItWrote: an artist's id is going into their songs when a cancel
// lands. The edit says it was canceled and how many files it had written, and the rest owe the id.
func TestACanceledArtistIDReportsWhatItWrote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, "")
	rep, err := l.lib.EditEntity(testcancel.OnceWritten(t, l.path("alone")), model.MergeArtist, l.alpha,
		map[string]string{"mbid": gammaMBID, "sort": "Alpha, The"}, waxbin.EntityEditOptions{WriteBack: true})
	if !waxerr.Is(err, waxerr.CodeCanceled) {
		t.Errorf("err = %v, want the cancel", err)
	}
	if rep == nil || rep.Written != 1 {
		t.Errorf("report = %+v, want the one file written before the cancel counted", rep)
	}
	if got := rawTag(t, ctx, l.path("alone"), meta.ArtistIDTagKey); !slices.Equal(got, []string{gammaMBID}) {
		t.Errorf("the written file lists %q, want the id", got)
	}
	if got := l.owing(t, ctx); !slices.Equal(got, []string{"album", "known guest", "unknown guest"}) {
		t.Errorf("owing = %q, want the others", got)
	}
	if got := catalogScalar[string](t, ctx, l.db, "SELECT group_concat(artist_sort) FROM track WHERE artist_sort <> ''"); got != "Alpha, The" {
		t.Errorf("tracks spelling their artist by the sort = %q, want the one written", got)
	}
}

// TestACanceledClearSaysWhatIsLeft: an id is being taken off an artist's files, or off the two
// files of a song detached from its album, when a cancel lands. The report counts the files that
// still have it.
func TestACanceledClearSaysWhatIsLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, alphaMBID)
	rep, err := l.lib.EditEntity(testcancel.OnceWritten(t, l.path("alone")), model.MergeArtist, l.alpha, map[string]string{"mbid": ""}, waxbin.EntityEditOptions{WriteBack: true})
	if !waxerr.Is(err, waxerr.CodeCanceled) || rep == nil || rep.Written != 2 || rep.StripsOwed != 1 {
		t.Errorf("the artist's: report %+v (err %v), want the cancel, two files written and the third left", rep, err)
	}

	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	files := []string{filepath.Join(root, "a", "song.mp3"), filepath.Join(root, "b", "copy.mp3"), filepath.Join(root, "a", "other.mp3")}
	for i, title := range []string{"Song", "Song", "Other"} {
		writeCreditedSong(t, ctx, files[i], title, "One", byte(i/2+1), []string{"Alpha"}, nil)
		tagFile(t, ctx, files[i], [][]string{{"MUSICBRAINZ_ALBUMID", alphaMBID}})
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	det, err := lib.Detach(testcancel.OnceWritten(t, files[0]), itemPIDByTitle(t, ctx, lib, "Song"), waxbin.DetachOptions{WriteBack: true})
	if !waxerr.Is(err, waxerr.CodeCanceled) || det == nil || det.StripsOwed != 1 {
		t.Errorf("the detached song's: report %+v (err %v), want the cancel and the copy left", det, err)
	}
}

// TestACanceledAlbumSortReportsWhatItWrote: an album's sort is going into its songs when a cancel
// lands. The song written spells the album that way, and the report counts it.
func TestACanceledAlbumSortReportsWhatItWrote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i, name := range []string{"a", "b", "c"} {
		writeCreditedSong(t, ctx, filepath.Join(root, name+".mp3"), name, "The One", byte(i+1), []string{"Alpha"}, nil)
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	album := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))
	rep, err := lib.EditEntity(testcancel.OnceWritten(t, filepath.Join(root, "a.mp3")), model.MergeAlbum, album, map[string]string{"sort": "One, The"}, waxbin.EntityEditOptions{WriteBack: true})
	if !waxerr.Is(err, waxerr.CodeCanceled) || rep == nil || rep.Written != 1 {
		t.Errorf("report = %+v (err %v), want the cancel and the one file written", rep, err)
	}
	if got := catalogScalar[string](t, ctx, db, "SELECT COALESCE(group_concat(pi.title), '') FROM track t JOIN playable_item pi ON pi.id = t.item_id WHERE t.album_sort = 'One, The'"); got != "a" {
		t.Errorf("songs spelling their album by the sort = %q, want the one written", got)
	}
}

// TestACanceledBatchSaysSo: three songs are given one genre with write-back, and a cancel lands as
// the first has taken it. The batch says it was canceled, not that two songs could not be written.
func TestACanceledBatchSaysSo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i, name := range []string{"a", "b", "c"} {
		writeCreditedSong(t, ctx, filepath.Join(root, name+".mp3"), name, "One", byte(i+1), []string{"Alpha"}, nil)
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	var items []model.PID
	for _, name := range []string{"a", "b", "c"} {
		items = append(items, itemPIDByTitle(t, ctx, lib, name))
	}
	res, err := lib.EditManyFields(testcancel.OnceWritten(t, filepath.Join(root, "a.mp3")), items, map[string]string{"genre": "Jazz"},
		waxbin.EditOptions{Lock: model.LockOff, WriteBack: true})
	if !waxerr.Is(err, waxerr.CodeCanceled) {
		t.Errorf("err = %v, want the cancel", err)
	}
	if res == nil || len(res.Edited) != 3 || len(res.WriteBackErrors) != 0 {
		t.Errorf("result = %+v, want the three edited and no song at fault", res)
	}
}
