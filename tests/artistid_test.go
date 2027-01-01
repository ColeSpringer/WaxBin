package tests

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// artistIDLibrary is a library whose songs credit Alpha alone, beside a guest whose id the file
// has, beside one with none, and as the album artist of somebody else's song.
type artistIDLibrary struct {
	lib   *waxbin.Library
	root  string
	db    string
	alpha model.PID
}

func newArtistIDLibrary(t *testing.T, ctx context.Context, alphaIn string) artistIDLibrary {
	t.Helper()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	with := func(ids ...string) []string {
		if alphaIn == "" && slices.Contains(ids, "") {
			return nil
		}
		return slices.DeleteFunc(append([]string{alphaIn}, ids...), func(id string) bool { return id == "" })
	}
	for i, s := range []struct {
		name    string
		artists []string
		ids     []string
		tags    [][]string
	}{
		{"alone", []string{"Alpha"}, with(), [][]string{append([]string{"MUSICBRAINZ_ALBUMARTISTID"}, with()...), {"ALBUMARTIST", "Alpha"}}},
		{"known guest", []string{"Alpha", "Beta"}, []string{alphaMBID, betaMBID}, nil},
		{"unknown guest", []string{"Alpha feat. Delta"}, nil, nil},
		{"album", []string{"Beta"}, []string{betaMBID}, [][]string{{"ALBUMARTIST", "Alpha"}, append([]string{"MUSICBRAINZ_ALBUMARTISTID"}, with()...)}},
		{"other", []string{"Beta"}, []string{betaMBID}, nil},
	} {
		writeCreditedSong(t, ctx, l.path(s.name), s.name, s.name, byte(i+1), s.artists, s.ids)
		if s.tags != nil {
			tagFile(t, ctx, l.path(s.name), s.tags)
		}
	}
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	l.alpha = artistPIDByName(t, ctx, l.db, "Alpha")
	return l
}

func (l artistIDLibrary) path(name string) string { return filepath.Join(l.root, name, "song.mp3") }

// set edits an artist's id with write-back, and returns the files it could not write it to, by
// the folder of the song, each with the reason.
func (l artistIDLibrary) set(t *testing.T, ctx context.Context, artist model.PID, id string) (*model.EntityEditReport, map[string]string) {
	t.Helper()
	rep, err := l.lib.EditEntity(ctx, model.MergeArtist, artist, map[string]string{"mbid": id}, waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true})
	failed := map[string]string{}
	if wb, ok := errors.AsType[*waxbin.WriteBackError](err); ok {
		for _, f := range wb.Failures {
			if f.Key != meta.ArtistIDTagKey {
				t.Errorf("failure %+v, want it under the ids' key", f)
			}
			failed[filepath.Base(filepath.Dir(f.Path))] = f.Reason
		}
	} else if err != nil {
		t.Fatal(err)
	}
	return rep, failed
}

// want checks the ids every song's file lists beside its artist and its album artist.
func (l artistIDLibrary) want(t *testing.T, ctx context.Context, step string, artist, album map[string][]string) {
	t.Helper()
	for _, name := range []string{"alone", "known guest", "unknown guest", "album", "other"} {
		if got := rawTag(t, ctx, l.path(name), meta.ArtistIDTagKey); !slices.Equal(got, artist[name]) {
			t.Errorf("%s: %s lists artist ids %q, want %q", step, name, got, artist[name])
		}
		if got := rawTag(t, ctx, l.path(name), meta.AlbumArtistIDTagKey); !slices.Equal(got, album[name]) {
			t.Errorf("%s: %s lists album artist ids %q, want %q", step, name, got, album[name])
		}
	}
}

// owing lists the songs whose files owe an artist's id.
func (l artistIDLibrary) owing(t *testing.T, ctx context.Context) []string {
	t.Helper()
	ds, err := l.lib.FileDiagnostics(ctx, model.DiagnosticFilter{Code: model.DiagTagWriteOwed})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range ds {
		if d.TagKey == model.OwedArtistMBID {
			out = append(out, filepath.Base(filepath.Dir(d.DisplayPath)))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// TestAnArtistsIDReachesTheirFiles: an id a person sets on an artist goes, with write-back, into
// every file that credits the artist, in the place the credit gives them and with an id for
// everybody else it names. A file with a guest nobody knows an id of takes none and says so, and
// is written once the guest has one. A library read afresh from the files has the ids.
func TestAnArtistsIDReachesTheirFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, "")
	rep, failed := l.set(t, ctx, l.alpha, gammaMBID)
	artist := map[string][]string{"alone": {gammaMBID}, "known guest": {gammaMBID, betaMBID}, "album": {betaMBID}, "other": {betaMBID}}
	album := map[string][]string{"alone": {gammaMBID}, "album": {gammaMBID}}
	l.want(t, ctx, "set", artist, album)
	if rep.Written != 3 {
		t.Errorf("files written = %d, want 3", rep.Written)
	}
	if len(failed) != 1 || !strings.Contains(failed["unknown guest"], "Delta") {
		t.Errorf("not written: %q, want the song with Delta, naming them", failed)
	}
	if got := l.owing(t, ctx); len(got) != 0 {
		t.Errorf("owing = %q, want nothing of the song with Delta, which could not take it", got)
	}
	// Set by a service, unlocked, the id reaches the files all the same.
	const zeta = "e5e5e5e5-e5e5-e5e5-e5e5-e5e5e5e5e5e5"
	for _, id := range []string{zeta, gammaMBID} {
		if rep, err := l.lib.EditEntity(ctx, model.MergeArtist, l.alpha, map[string]string{"mbid": id}, waxbin.EntityEditOptions{WriteBack: true,
			Source: model.SourceEnrichment, Provider: "musicbrainz"}); rep == nil || rep.Written != 3 {
			t.Errorf("set by a service: report %+v (err %v), want 3 files written", rep, err)
		}
	}
	l.want(t, ctx, "set by a service", artist, album)
	if rep, failed := l.set(t, ctx, l.alpha, gammaMBID); rep.Written != 0 || len(failed) != 1 {
		t.Errorf("set again: %d files written and %q failed, want none and the one", rep.Written, failed)
	}
	if rep, failed := l.set(t, ctx, artistPIDByName(t, ctx, l.db, "Delta"), deltaMBID); rep.Written != 1 || len(failed) != 0 {
		t.Errorf("the guest's: %d files written and %q failed, want the one written", rep.Written, failed)
	}
	artist["unknown guest"] = []string{gammaMBID, deltaMBID}
	l.want(t, ctx, "the guest's too", artist, album)
	if got := l.owing(t, ctx); len(got) != 0 {
		t.Errorf("owing = %q, want none", got)
	}
	db := filepath.Join(t.TempDir(), "fresh.db")
	scanLib(t, ctx, openManaged(t, ctx, db, l.root))
	want := map[string]string{"Alpha": gammaMBID, "Beta": betaMBID, "Delta": deltaMBID}
	if got := artistIDs(t, ctx, db, "Alpha", "Beta", "Delta"); !maps.Equal(got, want) {
		t.Errorf("a library read afresh has artist ids %v, want %v", got, want)
	}
}

// TestAWrongArtistIDComesOffForGood: an id taken from an artist comes off every file listing it
// for them, and a credit given back later does not bring it back. Taken back in the catalog
// alone it stays owed, and the same edit with write-back pays it.
func TestAWrongArtistIDComesOffForGood(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, later := range []bool{false, true} {
		l := newArtistIDLibrary(t, ctx, alphaMBID)
		away := itemPIDByTitle(t, ctx, l.lib, "alone")
		credit := func(name string) {
			t.Helper()
			if err := l.lib.EditFields(ctx, away, map[string]string{"artist": name, "album_artist": name}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
				t.Fatal(err)
			}
		}
		credit("Zeta")
		if later {
			rep, err := l.lib.EditEntity(ctx, model.MergeArtist, l.alpha, map[string]string{"mbid": ""}, waxbin.EntityEditOptions{Lock: model.LockUnchanged})
			if err != nil {
				t.Fatal(err)
			}
			if rep.StripsOwed != 2 || rep.Written != 0 {
				t.Errorf("in the catalog alone: %d strips owed and %d files written, want 2 and none", rep.StripsOwed, rep.Written)
			}
			if got := l.owing(t, ctx); !slices.Equal(got, []string{"album", "known guest"}) {
				t.Errorf("owing = %q, want the two that list it", got)
			}
		}
		rep, failed := l.set(t, ctx, l.alpha, "")
		if rep.StripsOwed != 0 || rep.Written != 2 || len(failed) != 0 {
			t.Errorf("cleared: %d strips owed, %d files written, %q failed; want none, 2 and none", rep.StripsOwed, rep.Written, failed)
		}
		artist, album := map[string][]string{"album": {betaMBID}, "other": {betaMBID}}, map[string][]string{}
		l.want(t, ctx, "cleared", artist, album)
		credit("Alpha")
		l.want(t, ctx, "with the song given back", artist, album)
		if err := l.lib.EditFields(ctx, itemPIDByTitle(t, ctx, l.lib, "known guest"), map[string]string{"artist": "Beta"}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		artist["known guest"] = []string{betaMBID}
		l.want(t, ctx, "with the guest alone", artist, album)
		if _, err := l.lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
			t.Fatal(err)
		}
		if got := artistIDs(t, ctx, l.db, "Alpha", "Beta"); !maps.Equal(got, map[string]string{"Beta": betaMBID}) {
			t.Errorf("artist ids after a rescan = %v, want Beta's alone", got)
		}
	}
}

// TestAnArtistsIDAndSortWriteEachFileOnce: a sort goes beside a credit of the artist alone, so to
// fewer files than an id does. Edited together, each file takes what is its own.
func TestAnArtistsIDAndSortWriteEachFileOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, "")
	rep, err := l.lib.EditEntity(ctx, model.MergeArtist, l.alpha, map[string]string{"mbid": gammaMBID, "sort": "Alpha, The"}, waxbin.EntityEditOptions{WriteBack: true})
	if wb, ok := errors.AsType[*waxbin.WriteBackError](err); !ok || len(wb.Failures) != 1 {
		t.Fatalf("err = %v, want the one song that credits Delta reported", err)
	}
	if rep.Written != 3 {
		t.Errorf("files written = %d, want 3", rep.Written)
	}
	for name, want := range map[string]string{"alone": "Alpha, The|Alpha, The", "known guest": "|", "unknown guest": "|", "album": "|Alpha, The", "other": "|"} {
		if tags := fileTags(t, ctx, l.path(name)); tags.ArtistSort+"|"+tags.AlbumArtistSort != want {
			t.Errorf("%s: ARTISTSORT and ALBUMARTISTSORT = %q and %q, want %q", name, tags.ArtistSort, tags.AlbumArtistSort, want)
		}
	}
	l.want(t, ctx, "both", map[string][]string{"alone": {gammaMBID}, "known guest": {gammaMBID, betaMBID}, "album": {betaMBID}, "other": {betaMBID}},
		map[string][]string{"alone": {gammaMBID}, "album": {gammaMBID}})
}

// TestArtistIDTagsNameTheEditThatSetsThem: the two tags of artist ids are refused as custom tags
// with the edit that does write them.
func TestArtistIDTagsNameTheEditThatSetsThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, "")
	for _, key := range []string{"MUSICBRAINZ_ARTISTID", "musicbrainz_albumartistid"} {
		_, err := l.lib.SetItemTags(ctx, itemPIDByTitle(t, ctx, l.lib, "alone"), []model.TagEdit{{Key: key, Values: []string{gammaMBID}}}, waxbin.TagEditOptions{WriteBack: true})
		if err == nil || !strings.Contains(err.Error(), "artist's MusicBrainz id") {
			t.Errorf("%s: err = %v, want it to name the artist's id", key, err)
		}
	}
}

// TestAnAuthorsIDReachesTheirBooks: a book's files name its author as their album artist, or as
// their artist where they name none. An id set on the author goes into every part, beside every
// other author's, comes off again when it is taken back, and gives the author of a library read
// afresh the same id.
func TestAnAuthorsIDReachesTheirBooks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, idKey string
		tags        [][]string
		want        []string
	}{
		{"by the album artist", meta.AlbumArtistIDTagKey, [][]string{{"ALBUMARTIST", "Alpha"}, {"ARTIST", "A Narrator"}, {"NARRATOR", "A Narrator"},
			{"MUSICBRAINZ_ARTISTID", betaMBID}}, []string{gammaMBID}},
		{"by the artist alone", meta.ArtistIDTagKey, [][]string{{"ARTIST", "Alpha"}}, []string{gammaMBID}},
		{"with another", meta.AlbumArtistIDTagKey, [][]string{{"ALBUMARTIST", "Beta & Alpha"}, {"ARTIST", "A Narrator"}, {"MUSICBRAINZ_ALBUMARTISTID", betaMBID, alphaMBID}},
			[]string{betaMBID, gammaMBID}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			var parts []string
			for i := range 2 {
				p := filepath.Join(root, "Book", "part"+string(rune('1'+i))+".mp3")
				writeCreditedSong(t, ctx, p, "Part", "Book", byte(i+1), []string{"x"}, nil)
				tagFile(t, ctx, p, append([][]string{{"GENRE", "Audiobook"}}, c.tags...))
				parts = append(parts, p)
			}
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM book"); n != 1 {
				t.Fatalf("books = %d; the test's premise is gone", n)
			}
			alpha := artistPIDByName(t, ctx, db, "Alpha")
			set := func(id string) *model.EntityEditReport {
				t.Helper()
				rep, err := lib.EditEntity(ctx, model.MergeArtist, alpha, map[string]string{"mbid": id}, waxbin.EntityEditOptions{WriteBack: true})
				if err != nil {
					t.Fatal(err)
				}
				return rep
			}
			if rep := set(gammaMBID); rep.Written != 2 {
				t.Errorf("files written = %d, want both parts", rep.Written)
			}
			for _, p := range parts {
				if got := rawTag(t, ctx, p, c.idKey); !slices.Equal(got, c.want) {
					t.Errorf("%s: %s = %q, want %q", filepath.Base(p), c.idKey, got, c.want)
				}
			}
			if got := artistIDs(t, ctx, db, "A Narrator"); len(got) != 0 {
				t.Errorf("ids = %v, want none for the narrator, whose place in a book's file is not read", got)
			}
			fresh := filepath.Join(t.TempDir(), "fresh.db")
			scanLib(t, ctx, openManaged(t, ctx, fresh, root))
			if got := artistIDs(t, ctx, fresh, "Alpha"); got["Alpha"] != gammaMBID {
				t.Errorf("a library read afresh gives the author id %q, want %s", got["Alpha"], gammaMBID)
			}
			if rep := set(""); rep.Written != 2 || rep.StripsOwed != 0 {
				t.Errorf("taken back: %d files written and %d strips owed, want both and none", rep.Written, rep.StripsOwed)
			}
			for _, p := range parts {
				if got := rawTag(t, ctx, p, c.idKey); len(got) != 0 {
					t.Errorf("%s: %s = %q after the clear, want none", filepath.Base(p), c.idKey, got)
				}
			}
		})
	}
}

// TestAnIDWaitsForTheFilesCredit: a song credited to somebody in the catalog alone names the old
// artist in its file yet. The new artist's id cannot go in beside that name and is reported, and
// goes in with the credit.
func TestAnIDWaitsForTheFilesCredit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, alphaMBID)
	item := itemPIDByTitle(t, ctx, l.lib, "other")
	if err := l.lib.EditFields(ctx, item, map[string]string{"artist": "Zeta"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
		t.Fatal(err)
	}
	rep, failed := l.set(t, ctx, artistPIDByName(t, ctx, l.db, "Zeta"), gammaMBID)
	if rep.Written != 0 || len(failed) != 1 || !strings.Contains(failed["other"], "credit") {
		t.Errorf("%d files written and %q reported, want none and the song with its credit named", rep.Written, failed)
	}
	book := newCreditedLibrary(t, ctx, "book.m4b", [][]string{{"ALBUMARTIST", "Alpha"}, {"ARTIST", "A Narrator"}})
	if err := book.lib.EditFields(ctx, book.item, map[string]string{"author": "Zeta"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
		t.Fatal(err)
	}
	_, err := book.lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, book.db, "Zeta"), map[string]string{"mbid": gammaMBID}, waxbin.EntityEditOptions{WriteBack: true})
	if wb, ok := errors.AsType[*waxbin.WriteBackError](err); !ok || len(wb.Failures) != 1 || wb.Failures[0].Key != meta.AlbumArtistIDTagKey {
		t.Errorf("a book whose author is not written: err = %v, want the one failure at its album artist", err)
	}
	if err := l.lib.EditFields(ctx, item, map[string]string{"artist": "Zeta"}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got := rawTag(t, ctx, l.path("other"), meta.ArtistIDTagKey); !slices.Equal(got, []string{gammaMBID}) {
		t.Errorf("ids with the credit written = %q, want Zeta's", got)
	}
	if got := l.owing(t, ctx); len(got) != 0 {
		t.Errorf("owing = %q, want none", got)
	}
}

// TestAnAssignedPartsIDsAreNotTheBooksAuthors: a host files a download as a book by its own
// author, and the file's tags credit whoever uploaded it. The id listed for the uploader goes to
// nobody of the book.
func TestAnAssignedPartsIDsAreNotTheBooksAuthors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, staging, db := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Media: model.MediaAudiobook, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	src := filepath.Join(staging, "download.mp3")
	writeCreditedSong(t, ctx, src, "Upload", "Upload", 30, []string{"Someone"}, nil)
	tagFile(t, ctx, src, [][]string{{"ALBUMARTIST", "Someone"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src, Part: 1}, model.KindBook,
		waxbin.AcquiredMeta{Book: &waxbin.AcquiredBook{Title: "Tome", Author: "Author", Parts: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("import = %+v (err %v), want the one file", rep, err)
	}
	book := bookNamed(t, lib, "Tome")
	if !slices.Equal(book.Authors, []string{"Author"}) {
		t.Fatalf("authors = %q; the test's premise is gone", book.Authors)
	}
	if got := artistIDs(t, ctx, db, "Author"); len(got) != 0 {
		t.Errorf("ids = %v, want none from the uploader's", got)
	}
}

// TestAnArtistsIDReachesEveryFileOfASong: a song with a second copy owes the artist's id on both
// files. The copy pays its own once another program tags it, and the write-back finishes the
// rest. A rip's one file, which its tracks share, is refused once and not for each of them.
func TestAnArtistsIDReachesEveryFileOfASong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	song, copied := filepath.Join(root, "a", "song.mp3"), filepath.Join(root, "b", "copy.mp3")
	for _, p := range []string{song, copied} {
		writeCreditedSong(t, ctx, p, "Song", "One", 1, []string{"Alpha"}, nil)
	}
	rip := filepath.Join(root, "rip", "rip.wav")
	writeFile(t, rip, testaudio.EncodeWAV16(8000, make([]float32, 8000*9)))
	writeFile(t, filepath.Join(root, "rip", "rip.cue"), []byte("PERFORMER \"Alpha\"\nTITLE \"Rip\"\nFILE \"rip.wav\" WAVE\n"+
		"  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:03:00\n  TRACK 03 AUDIO\n    TITLE \"Three\"\n    INDEX 01 00:06:00\n"))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM item_contributor WHERE role = 'artist'"); n != 4 {
		t.Fatalf("songs crediting Alpha = %d, want the one with a copy and the rip's three", n)
	}
	alpha := artistPIDByName(t, ctx, db, "Alpha")
	edit := func(writeBack bool) (*model.EntityEditReport, error) {
		return lib.EditEntity(ctx, model.MergeArtist, alpha, map[string]string{"mbid": gammaMBID}, waxbin.EntityEditOptions{WriteBack: writeBack})
	}
	if _, err := edit(false); err != nil {
		t.Fatal(err)
	}
	item := itemPIDByTitle(t, ctx, lib, "Song")
	owing := func() int {
		return catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM file_diagnostic WHERE tag_key = 'artist.mbid'")
	}
	if n := owing(); n != 2 {
		t.Errorf("files owing the id = %d, want the song's two", n)
	}
	files, err := lib.ItemFiles(ctx, item)
	if err != nil || len(files) != 2 {
		t.Fatalf("files of the song = %+v (err %v), want 2", files, err)
	}
	tagFile(t, ctx, files[1].DisplayPath, [][]string{{"MUSICBRAINZ_ARTISTID", gammaMBID}})
	scanLib(t, ctx, lib)
	if n := owing(); n != 1 {
		t.Errorf("with the copy tagged elsewhere, files owing the id = %d, want the first alone", n)
	}
	rep, err := edit(true)
	wb, ok := errors.AsType[*waxbin.WriteBackError](err)
	if !ok || len(wb.Failures) != 1 || wb.Failures[0].Path != rip {
		t.Errorf("err = %v, want the rip's file refused, once", err)
	}
	if rep.Written != 1 || owing() != 0 {
		t.Errorf("%d files written and %d still owing, want the one and none", rep.Written, owing())
	}
	for _, p := range []string{song, copied} {
		if got := rawTag(t, ctx, p, meta.ArtistIDTagKey); !slices.Equal(got, []string{gammaMBID}) {
			t.Errorf("%s lists %q, want the id", filepath.Base(p), got)
		}
	}
}

// TestAWrongIDComesOffAJointCredit: a tagger names both artists of "Alpha & Beta" beside their
// ids, where the catalog holds the credit for one artist. An id changed for Alpha is changed
// there too, and one taken back comes off, so that crediting either of them later brings back
// Beta's alone. Taken back in the catalog first, the same edit with write-back still finds it.
func TestAWrongIDComesOffAJointCredit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		to    string
		later bool
		want  []string // the ids left beside the joint credit
	}{
		{"changed", gammaMBID, false, []string{gammaMBID, betaMBID}},
		{"taken back", "", false, nil},
		{"taken back in the catalog first", "", true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			joint := filepath.Join(root, "joint", "song.mp3")
			writeCreditedSong(t, ctx, joint, "Joint", "Joint", 1, []string{"Alpha & Beta"}, []string{alphaMBID, betaMBID})
			writeCreditedSong(t, ctx, filepath.Join(root, "alone", "song.mp3"), "Alone", "Alone", 2, []string{"Alpha"}, []string{alphaMBID})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			alpha := artistPIDByName(t, ctx, db, "Alpha")
			for _, writeBack := range []bool{false, true} {
				if !writeBack && !c.later {
					continue
				}
				rep, err := lib.EditEntity(ctx, model.MergeArtist, alpha, map[string]string{"mbid": c.to}, waxbin.EntityEditOptions{WriteBack: writeBack})
				if err != nil {
					t.Fatal(err)
				}
				if want := map[bool]int{false: 0, true: 2}[writeBack]; rep.Written != want || c.to == "" && rep.StripsOwed != 2-want {
					t.Errorf("write-back %v: %d files written and %d strips owed, want %d and %d", writeBack, rep.Written, rep.StripsOwed, want, 2-want)
				}
			}
			if got := rawTag(t, ctx, joint, meta.ArtistIDTagKey); !slices.Equal(got, c.want) {
				t.Errorf("ids beside the joint credit = %q, want %q", got, c.want)
			}
			item := itemPIDByTitle(t, ctx, lib, "Joint")
			for _, who := range []string{"Alpha", "Beta"} {
				if err := lib.EditFields(ctx, item, map[string]string{"artist": who}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
					t.Fatal(err)
				}
				var want []string
				if who == "Beta" {
					want = []string{betaMBID}
				} else if c.to != "" {
					want = []string{c.to}
				}
				if got := rawTag(t, ctx, joint, meta.ArtistIDTagKey); !slices.Equal(got, want) {
					t.Errorf("ids beside %s alone = %q, want %q", who, got, want)
				}
			}
			if got := artistIDs(t, ctx, db, "Alpha"); got["Alpha"] != c.to {
				t.Errorf("Alpha's id = %q, want %q", got["Alpha"], c.to)
			}
		})
	}
}

// TestAClearedIDIsNotReadBackByItsOwnWrite: two artists hold one id, and a song credits them
// both. The id taken from one stays beside the other in the file, and is not given back.
func TestAClearedIDIsNotReadBackByItsOwnWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	writeCreditedSong(t, ctx, filepath.Join(root, "song.mp3"), "Song", "One", 1, []string{"X", "The X"}, []string{alphaMBID, alphaMBID})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	if _, err := lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "X"), map[string]string{"mbid": ""}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got, want := artistIDs(t, ctx, db, "X", "The X"), map[string]string{"The X": alphaMBID}; !maps.Equal(got, want) {
		t.Errorf("artist ids = %v, want %v", got, want)
	}
}

// jointLibrary is a library of a song by "Alpha & Beta", whose file names both of them and lists
// an id for each, and a song by each alone.
func jointLibrary(t *testing.T, ctx context.Context) artistIDLibrary {
	t.Helper()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	writeCreditedSong(t, ctx, l.path("joint"), "Joint", "Joint", 1, []string{"Alpha & Beta"}, []string{alphaMBID, betaMBID})
	tagFile(t, ctx, l.path("joint"), [][]string{{"ARTISTS", "Alpha", "Beta"}})
	writeCreditedSong(t, ctx, l.path("alpha"), "Alpha", "Alpha", 2, []string{"Alpha"}, []string{alphaMBID})
	writeCreditedSong(t, ctx, l.path("beta"), "Beta", "Beta", 3, []string{"Beta"}, []string{betaMBID})
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	l.alpha = artistPIDByName(t, ctx, l.db, "Alpha")
	return l
}

// setHere edits an artist's id in the catalog alone.
func (l artistIDLibrary) setHere(t *testing.T, ctx context.Context, artist, id string) {
	t.Helper()
	if _, err := l.lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, l.db, artist), map[string]string{"mbid": id},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
}

// TestTwoCorrectedIDsGoInTogether: both ids beside "Alpha & Beta" are wrong, and are corrected
// one after the other. Whichever edit writes the file, it takes both, since the file tells the
// two apart where the catalog credits one artist. With no id left for one of them the other's
// cannot go in, and the edit says so.
func TestTwoCorrectedIDsGoInTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const deltaMBID = "d4d4d4d4-d4d4-d4d4-d4d4-d4d4d4d4d4d4"
	for _, c := range []struct {
		name, beta string
		alphaToo   bool // both corrected in the catalog first, and Alpha's written by the same edit later
		want       []string
	}{
		{"the second written", deltaMBID, false, []string{gammaMBID, deltaMBID}},
		{"both written later", deltaMBID, true, []string{gammaMBID, deltaMBID}},
		{"one left with none", "", false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l := jointLibrary(t, ctx)
			l.setHere(t, ctx, "Beta", c.beta)
			if c.alphaToo {
				l.setHere(t, ctx, "Alpha", gammaMBID)
			}
			_, failed := l.set(t, ctx, l.alpha, gammaMBID)
			if got := rawTag(t, ctx, l.path("joint"), meta.ArtistIDTagKey); !slices.Equal(got, c.want) {
				t.Errorf("ids beside the joint credit = %q, want %q", got, c.want)
			}
			if c.want == nil {
				if len(failed) != 1 || !strings.Contains(failed["joint"], "none is known for Beta") {
					t.Errorf("failures = %q, want the joint song's for want of Beta's", failed)
				}
			} else if len(failed) != 0 {
				t.Errorf("failures = %q, want none", failed)
			}
			if got := rawTag(t, ctx, l.path("joint"), "ARTISTS"); !slices.Equal(got, []string{"Alpha", "Beta"}) {
				t.Errorf("ARTISTS = %q, want both names", got)
			}
			if got := l.owing(t, ctx); slices.Contains(got, "joint") {
				t.Errorf("owing %q, want nothing of the joint song", got)
			}
		})
	}
}

// TestAnIDForAJointArtist: a person gives the artist "Alpha & Beta" one id, as MusicBrainz gives
// a duo. It takes the place of the two the file lists, with the one name it is for unless the
// catalog holds that list as a tag of its own.
func TestAnIDForAJointArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, held := range []bool{false, true} {
		l := jointLibrary(t, ctx)
		each := []string{"Alpha & Beta"}
		if held {
			each = []string{"Alpha", "Beta"}
			if err := l.lib.Lock(ctx, itemPIDByTitle(t, ctx, l.lib, "Joint"), waxbin.LockOptions{}, "tag.ARTISTS"); err != nil {
				t.Fatal(err)
			}
		}
		rep, failed := l.set(t, ctx, artistPIDByName(t, ctx, l.db, "Alpha & Beta"), gammaMBID)
		if rep.Written != 1 || len(failed) != 0 || len(l.owing(t, ctx)) != 0 {
			t.Errorf("held %v: %d files written, failures %q, owing %q; want the one and nothing left", held, rep.Written, failed, l.owing(t, ctx))
		}
		if ids, got := rawTag(t, ctx, l.path("joint"), meta.ArtistIDTagKey), rawTag(t, ctx, l.path("joint"), "ARTISTS"); !slices.Equal(ids, []string{gammaMBID}) || !slices.Equal(got, each) {
			t.Errorf("held %v: ids %q beside ARTISTS %q, want the duo's one beside %q", held, ids, got, each)
		}
	}
}

// TestAnotherArtistsMissingIDIsNotReported: Beta has an id by hand that a file could not take for
// want of its guest's. An edit of the album artist's id writes that one and says nothing of
// Beta's, which the file cannot take still and does not owe.
func TestAnotherArtistsMissingIDIsNotReported(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	writeCreditedSong(t, ctx, l.path("song"), "Song", "One", 1, []string{"Beta feat. Delta"}, nil)
	tagFile(t, ctx, l.path("song"), [][]string{{"ALBUMARTIST", "Alpha"}})
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	l.setHere(t, ctx, "Beta", betaMBID)
	rep, failed := l.set(t, ctx, artistPIDByName(t, ctx, l.db, "Alpha"), alphaMBID)
	if rep.Written != 1 || len(failed) != 0 || len(l.owing(t, ctx)) != 0 {
		t.Errorf("%d files written, failures %q, owing %q; want the song written and nothing else", rep.Written, failed, l.owing(t, ctx))
	}
}

// TestAnIDGivenMeanwhileGoesInWithTheCredit: "Alpha & Beta" is credited to somebody else and back,
// and Alpha was given another id in between. The credit takes that one along with Beta's old
// one, whether an edit writes it or an organize.
func TestAnIDGivenMeanwhileGoesInWithTheCredit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range []string{"an edit", "an organize"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			writeCreditedSong(t, ctx, filepath.Join(root, "song.mp3"), "Song", "One", 1, []string{"Alpha"}, []string{alphaMBID})
			tagFile(t, ctx, filepath.Join(root, "song.mp3"), [][]string{{"ALBUMARTIST", "Alpha & Beta"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID, betaMBID}})
			lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Profiles: []config.ProfileDef{{Name: "mine", Music: "{albumartist}/{title}.{ext}", TagWrite: true}},
				Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "mine"}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			scanLib(t, ctx, lib)
			item := itemPIDByTitle(t, ctx, lib, "Song")
			for _, to := range []string{"Gamma", "Alpha & Beta"} {
				if err := lib.EditFields(ctx, item, map[string]string{"album_artist": to}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: by == "an edit"}); err != nil {
					t.Fatal(err)
				}
				if by == "an organize" {
					plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
					if err != nil {
						t.Fatal(err)
					}
					if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != 1 {
						t.Fatalf("organize = %+v (err %v), want the song moved", rep, err)
					}
				}
				if to == "Gamma" {
					artistIDLibrary{lib: lib, root: root, db: db}.setHere(t, ctx, "Alpha", gammaMBID)
				}
			}
			path := catalogScalar[string](t, ctx, db, "SELECT display_path FROM file")
			if got := rawTag(t, ctx, path, meta.AlbumArtistIDTagKey); !slices.Equal(got, []string{gammaMBID, betaMBID}) {
				t.Errorf("ids beside the album artist = %q, want Alpha's new one and Beta's", got)
			}
		})
	}
}

// TestAClearedIDStaysAwayThroughOtherEdits: a wrong id is cleared in the catalog alone and is
// still in the file. A form that sends the artist back unchanged beside a new title, and an
// organize that writes the album artist beside a new number, write the file and leave the artist
// without the id, with the file still owing its strip. The clear made again with write-back takes it off.
func TestAClearedIDStaysAwayThroughOtherEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range []string{"a form save", "an organize"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			writeCreditedSong(t, ctx, filepath.Join(root, "song.mp3"), "Song", "One", 1, []string{"Alpha"}, []string{alphaMBID})
			tagFile(t, ctx, filepath.Join(root, "song.mp3"), [][]string{{"ALBUMARTIST", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})
			lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Profiles: []config.ProfileDef{{Name: "mine", Music: "{albumartist}/{title}.{ext}", TagWrite: true}},
				Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "mine"}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			scanLib(t, ctx, lib)
			l := artistIDLibrary{lib: lib, root: root, db: db}
			l.setHere(t, ctx, "Alpha", "")
			item := itemPIDByTitle(t, ctx, lib, "Song")
			if by == "a form save" {
				if err := lib.EditFields(ctx, item, map[string]string{"title": "New", "artist": "Alpha", "album_artist": "Alpha"},
					waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := lib.EditFields(ctx, item, map[string]string{"track_no": "7"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
					t.Fatal(err)
				}
				plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != 1 {
					t.Fatalf("organize = %+v (err %v), want the song moved", rep, err)
				}
			}
			if got := artistIDs(t, ctx, db, "Alpha"); len(got) != 0 {
				t.Errorf("Alpha's id = %v, want the clear to stand", got)
			}
			if got := l.owing(t, ctx); len(got) != 1 {
				t.Errorf("files owing the strip = %q, want the one still listing it", got)
			}
			rep, err := lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "Alpha"), map[string]string{"mbid": ""},
				waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true})
			if err != nil || rep.Written != 1 || rep.StripsOwed != 0 {
				t.Errorf("the clear with write-back = %+v (err %v), want the file written and nothing owed", rep, err)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
				t.Fatal(err)
			}
			if got := artistIDs(t, ctx, db, "Alpha"); len(got) != 0 {
				t.Errorf("Alpha's id after a rescan = %v, want none", got)
			}
		})
	}
}

// TestAnAuthorsIDInOneCreditIsEnough: a book's file names its author as the album artist and
// again beside the narrator as the artist, whose list cannot take an id for want of the
// narrator's. The author's is in the file all the same, so nothing is reported, the first time
// or the next.
func TestAnAuthorsIDInOneCreditIsEnough(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "Book", "book.mp3")
	writeCreditedSong(t, ctx, src, "Book", "Book", 1, []string{"Alpha", "A Reader"}, nil)
	tagFile(t, ctx, src, [][]string{{"GENRE", "Audiobook"}, {"ALBUMARTIST", "Alpha"}, {"NARRATOR", "A Reader"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	l := artistIDLibrary{lib: lib, root: root, db: db}
	for i, written := range []int{1, 0} {
		rep, failed := l.set(t, ctx, artistPIDByName(t, ctx, db, "Alpha"), gammaMBID)
		if rep.Written != written || len(failed) != 0 {
			t.Errorf("edit %d: %d files written and failures %q, want %d and none", i+1, rep.Written, failed, written)
		}
	}
	if got := rawTag(t, ctx, src, meta.AlbumArtistIDTagKey); !slices.Equal(got, []string{gammaMBID}) {
		t.Errorf("album artist ids = %q, want the author's", got)
	}
}

// TestAWrongCreditsIDLeavesWithIt: a song is credited to somebody it is not by, who is given an id,
// and then to its own artist again. The file has the artist's own id back and none of the other's,
// and so has the catalog, with the files written along the way or not at all.
func TestAWrongCreditsIDLeavesWithIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, own := range []string{alphaMBID, ""} {
		for _, writeBack := range []bool{true, false} {
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			src := filepath.Join(root, "song.mp3")
			ids := slices.DeleteFunc([]string{own}, func(id string) bool { return id == "" })
			writeCreditedSong(t, ctx, src, "Song", "One", 1, []string{"Alpha"}, ids)
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			song := itemPIDByTitle(t, ctx, lib, "Song")
			for _, name := range []string{"Gamma", "Alpha"} {
				if err := lib.EditFields(ctx, song, map[string]string{"artist": name}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: writeBack}); err != nil {
					t.Fatal(err)
				}
				if name == "Gamma" {
					if _, err := lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "Gamma"), map[string]string{"mbid": gammaMBID},
						waxbin.EntityEditOptions{WriteBack: writeBack}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := artistIDs(t, ctx, db, "Alpha")["Alpha"]; got != own {
				t.Errorf("own id %q, written %v: Alpha's id = %q", own, writeBack, got)
			}
			if got := rawTag(t, ctx, src, meta.ArtistIDTagKey); !slices.Equal(got, ids) {
				t.Errorf("own id %q, written %v: the file lists %q", own, writeBack, got)
			}
			l := artistIDLibrary{lib: lib, root: root, db: db}
			if got := l.owing(t, ctx); len(got) != 0 {
				t.Errorf("own id %q, written %v: owing %q, want nothing", own, writeBack, got)
			}
		}
	}
}

// TestAFileThatComesToNameAnArtistOwesTheirID: an id a person set is owed by every file naming
// the artist without it, one that comes to name them later included: a new album's, another copy
// of a song they have, a song an edit credits to them. The same edit made again with write-back
// finds each, and one with a guest nobody knows an id of owes it once the guest has one. An id the files
// brought themselves is owed by none.
func TestAFileThatComesToNameAnArtistOwesTheirID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, "")
	l.set(t, ctx, l.alpha, gammaMBID)
	owing := func(step string, want ...string) {
		t.Helper()
		if got := l.owing(t, ctx); !slices.Equal(got, want) {
			t.Errorf("%s: owing = %q, want %q", step, got, want)
		}
	}
	owing("set")
	credit := func(song, artist string, writeBack bool) {
		t.Helper()
		if err := l.lib.EditFields(ctx, itemPIDByTitle(t, ctx, l.lib, song), map[string]string{"artist": artist}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: writeBack}); err != nil && !idsKeptOut(err) {
			t.Fatal(err)
		}
	}

	writeCreditedSong(t, ctx, l.path("copy"), "alone", "alone", 1, []string{"Alpha"}, nil)
	writeCreditedSong(t, ctx, l.path("new"), "new", "new", 9, []string{"Alpha"}, nil)
	writeCreditedSong(t, ctx, l.path("beta's new"), "beta's new", "beta's new", 10, []string{"Beta"}, nil)
	scanLib(t, ctx, l.lib)
	owing("scanned", "copy", "new")

	credit("other", "Alpha feat. Delta", true)
	owing("credited beside a guest", "copy", "new")
	credit("beta's new", "Alpha", false)
	owing("credited in the catalog", "beta's new", "copy", "new")
	credit("beta's new", "Beta", false)
	owing("credited back", "copy", "new")

	rep, failed := l.set(t, ctx, l.alpha, gammaMBID)
	if rep.Written != 2 || len(failed) != 2 || failed["other"] == "" || failed["unknown guest"] == "" {
		t.Errorf("set again: %d files written and %q failed, want the copy and the new song written", rep.Written, failed)
	}
	owing("set again")
	l.setHere(t, ctx, "Delta", deltaMBID)
	owing("the guest's in the catalog", "other", "unknown guest")
	if rep, failed := l.set(t, ctx, artistPIDByName(t, ctx, l.db, "Delta"), deltaMBID); rep.Written != 2 || len(failed) != 0 {
		t.Errorf("the guest's: %d files written and %q failed, want both", rep.Written, failed)
	}
	owing("the guest's too")
}

// TestAnIDConfirmedByHandIsOwed: a person gives an artist the id the catalog has already, which
// one of their files brought. It is theirs from then on, and the files without it owe it.
func TestAnIDConfirmedByHandIsOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	writeCreditedSong(t, ctx, l.path("tagged"), "tagged", "tagged", 1, []string{"Alpha"}, []string{alphaMBID})
	writeCreditedSong(t, ctx, l.path("bare"), "bare", "bare", 2, []string{"Alpha"}, nil)
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	if got := l.owing(t, ctx); len(got) != 0 {
		t.Errorf("owing before = %q, want none", got)
	}
	l.setHere(t, ctx, "Alpha", alphaMBID)
	if got := l.owing(t, ctx); !slices.Equal(got, []string{"bare"}) {
		t.Errorf("owing = %q, want the one without the id", got)
	}
}

// TestABooksPartsOweTheIDOfItsAuthor: an author's id set in the catalog is owed by every part of
// their book. A book credited to somebody else owes it no longer, and does again once it is
// credited back, whether the author field, the author credit or another program's tag says so.
func TestABooksPartsOweTheIDOfItsAuthor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range []string{"the field", "the credit", "a retag"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
			writeCreditedSong(t, ctx, l.path("song"), "Song", "One", 9, []string{"Alpha"}, nil)
			for i, name := range []string{"part 1", "part 2", "part 3"} {
				writeCreditedSong(t, ctx, l.path(filepath.Join("Book", name)), "Part", "Book", byte(i+1), []string{"A Narrator"}, nil)
				tagFile(t, ctx, l.path(filepath.Join("Book", name)), [][]string{{"GENRE", "Audiobook"}, {"ALBUMARTIST", "Alpha"}})
			}
			l.lib = openManaged(t, ctx, l.db, l.root)
			scanLib(t, ctx, l.lib)
			if n := catalogScalar[int](t, ctx, l.db, "SELECT COUNT(*) FROM item_file WHERE item_id = (SELECT item_id FROM book)"); n != 3 {
				t.Fatalf("parts = %d; the test's premise is gone", n)
			}
			book := model.PID(catalogScalar[string](t, ctx, l.db, "SELECT pid FROM playable_item WHERE kind = 'book'"))
			l.setHere(t, ctx, "Alpha", gammaMBID)
			all := []string{"part 1", "part 2", "part 3", "song"}
			if got := l.owing(t, ctx); !slices.Equal(got, all) {
				t.Errorf("owing = %q, want each part and the song", got)
			}
			for _, step := range []struct {
				author string
				want   []string
			}{{"Zeta", []string{"song"}}, {"Alpha", all}} {
				author, want := step.author, step.want
				var err error
				switch by {
				case "the field":
					err = l.lib.EditFields(ctx, book, map[string]string{"author": author}, waxbin.EditOptions{Lock: model.LockOff})
				case "the credit":
					_, _, err = l.lib.SetCredits(ctx, book, model.RoleAuthor, []string{author}, waxbin.CreditEditOptions{Lock: model.LockOff})
				default:
					for _, part := range all[:3] {
						tagFile(t, ctx, l.path(filepath.Join("Book", part)), [][]string{{"ALBUMARTIST", author}})
					}
					scanLib(t, ctx, l.lib)
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := l.owing(t, ctx); !slices.Equal(got, want) {
					t.Errorf("by %s: owing = %q, want %q", author, got, want)
				}
			}
		})
	}
}

// TestAClearedAuthorsIDIsCountedOnEveryPart: the id of a book's author is wrong and stands in the
// file of every part, or of the later ones alone. Cleared in the catalog, the edit says how many
// files still have it, and the clear made again with write-back takes it off them.
func TestAClearedAuthorsIDIsCountedOnEveryPart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, from := range []int{1, 2} {
		l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
		for i := 1; i <= 3; i++ {
			p := l.path(filepath.Join("Book", "part "+string(rune('0'+i))))
			writeCreditedSong(t, ctx, p, "Part", "Book", byte(i), []string{"A Narrator"}, nil)
			tags := [][]string{{"GENRE", "Audiobook"}, {"ALBUMARTIST", "Alpha"}}
			if i >= from {
				tags = append(tags, []string{"MUSICBRAINZ_ALBUMARTISTID", alphaMBID})
			}
			tagFile(t, ctx, p, tags)
		}
		l.lib = openManaged(t, ctx, l.db, l.root)
		scanLib(t, ctx, l.lib)
		alpha := artistPIDByName(t, ctx, l.db, "Alpha")
		if from > 1 {
			l.setHere(t, ctx, "Alpha", alphaMBID) // the part the book is read from has none
		}
		listing := 4 - from
		rep, err := l.lib.EditEntity(ctx, model.MergeArtist, alpha, map[string]string{"mbid": ""}, waxbin.EntityEditOptions{Lock: model.LockUnchanged})
		if err != nil || rep.StripsOwed != listing {
			t.Errorf("from part %d, in the catalog: %d strips owed (err %v), want %d", from, rep.StripsOwed, err, listing)
		}
		if rep, failed := l.set(t, ctx, alpha, ""); rep.StripsOwed != 0 || rep.Written != listing || len(failed) != 0 {
			t.Errorf("from part %d, written: %d strips owed, %d files written, %q failed; want none, %d and none", from, rep.StripsOwed, rep.Written, failed, listing)
		}
	}
}

// TestACopyOwesAnIDByItsOwnTags: a second copy of a song has tags of its own. An artist's id goes
// into one naming the artist in either credit, and is no concern of one that names nobody or
// somebody else once a scan or a write has read it. One naming a guest no id is known of cannot
// take it, and says so until it could.
func TestACopyOwesAnIDByItsOwnTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	copies := []struct {
		name string
		tags [][]string
		ids  []string // what the copy comes to list beside its artist
	}{
		{"names nobody", [][]string{{"ARTIST"}}, nil},
		{"names another", [][]string{{"ARTIST", "Somebody"}}, nil},
		{"names them as the artist alone", [][]string{{"ARTIST", "Alpha"}}, []string{gammaMBID}},
		{"names a guest too", [][]string{{"ARTIST", "Alpha feat. Delta"}}, nil},
		{"has it already", [][]string{{"ARTIST", "Alpha"}, {"MUSICBRAINZ_ARTISTID", gammaMBID}}, []string{gammaMBID}},
	}
	for _, scannedFirst := range []bool{true, false} {
		l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
		writeCreditedSong(t, ctx, l.path("song"), "Song", "One", 1, []string{"Alpha"}, nil)
		tagFile(t, ctx, l.path("song"), [][]string{{"ALBUMARTIST", "Alpha"}})
		l.lib = openManaged(t, ctx, l.db, l.root)
		scanLib(t, ctx, l.lib)
		addCopies := func() {
			for _, c := range copies {
				writeCreditedSong(t, ctx, l.path(c.name), "Song", "One", 1, []string{"x"}, nil)
				tagFile(t, ctx, l.path(c.name), c.tags)
			}
			scanLib(t, ctx, l.lib)
		}
		if scannedFirst {
			addCopies()
		}
		l.setHere(t, ctx, "Alpha", gammaMBID)
		want := []string{"names a guest too", "names another", "names nobody", "names them as the artist alone", "song"}
		if !scannedFirst {
			addCopies()
			want = []string{"names them as the artist alone", "song"}
		}
		if got := l.owing(t, ctx); !slices.Equal(got, want) {
			t.Errorf("scanned first %v: owing = %q, want %q", scannedFirst, got, want)
		}
		if n := catalogScalar[int](t, ctx, l.db, "SELECT COUNT(*) FROM item_file WHERE role = 'alternate'"); n != len(copies) {
			t.Fatalf("copies = %d, want %d; the test's premise is gone", n, len(copies))
		}
		rep, failed := l.set(t, ctx, artistPIDByName(t, ctx, l.db, "Alpha"), gammaMBID)
		if rep.Written != 2 || len(failed) != 1 || !strings.Contains(failed["names a guest too"], "none is known for Delta") {
			t.Errorf("scanned first %v: %d files written and %q failed, want the song and the copy that names them, and the guest's", scannedFirst, rep.Written, failed)
		}
		for _, c := range copies {
			if got := rawTag(t, ctx, l.path(c.name), meta.ArtistIDTagKey); !slices.Equal(got, c.ids) {
				t.Errorf("scanned first %v: the copy that %s lists %q, want %q", scannedFirst, c.name, got, c.ids)
			}
		}
		refused := func(step string) {
			t.Helper()
			ds, err := l.lib.FileDiagnostics(ctx, model.DiagnosticFilter{Code: model.DiagTagWriteUnsynced})
			if err != nil {
				t.Fatal(err)
			}
			if got := l.owing(t, ctx); len(got) != 0 || len(ds) != 1 || filepath.Dir(ds[0].DisplayPath) != filepath.Dir(l.path("names a guest too")) {
				t.Errorf("scanned first %v, %s: owing = %q and refused %+v, want the one with a guest refused and nothing owed", scannedFirst, step, got, ds)
			}
		}
		refused("written")
		// Neither another credit of the song nor a scan of every file asks the others for it again.
		if err := l.lib.EditFields(ctx, itemPIDByTitle(t, ctx, l.lib, "Song"), map[string]string{"album_artist": "Zeta"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
			t.Fatal(err)
		}
		refused("after an edit")
		if _, err := l.lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
			t.Fatal(err)
		}
		refused("after a scan")
	}
}

// TestAMergedArtistsFilesOweTheIDThatStays: two artists are merged, and a person gave the one that
// goes an id. It stays over none and over one from the files, and the songs of both owe it. Where
// a person gave the other one too, that stays, and the songs whose files lack it owe that.
func TestAMergedArtistsFilesOweTheIDThatStays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		ids  []string // of the artist that stays, as its one file lists them
		hand bool     // and a person set it
		want []string
	}{
		{"the other's", []string{alphaMBID}, true, []string{"alfa"}},
		{"the one given", nil, false, []string{"alfa", "alpha"}},
		{"the one given over the files'", []string{alphaMBID}, false, []string{"alfa", "alpha"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
			writeCreditedSong(t, ctx, l.path("alpha"), "Alpha", "Alpha", 1, []string{"Alpha"}, c.ids)
			writeCreditedSong(t, ctx, l.path("alfa"), "Alfa", "Alfa", 2, []string{"Alfa"}, nil)
			l.lib = openManaged(t, ctx, l.db, l.root)
			scanLib(t, ctx, l.lib)
			l.setHere(t, ctx, "Alfa", gammaMBID)
			if c.hand {
				l.setHere(t, ctx, "Alpha", alphaMBID)
			}
			if got := l.owing(t, ctx); !slices.Equal(got, []string{"alfa"}) {
				t.Fatalf("owing before the merge = %q, want the one song", got)
			}
			if _, err := l.lib.Merge(ctx, model.MergeArtist, artistPIDByName(t, ctx, l.db, "Alpha"), artistPIDByName(t, ctx, l.db, "Alfa")); err != nil {
				t.Fatal(err)
			}
			if got := l.owing(t, ctx); !slices.Equal(got, c.want) {
				t.Errorf("owing = %q, want %q", got, c.want)
			}
		})
	}
}

// TestAClearedIDTakesTheOthersAlongAndBack: a file lists an id for everybody it credits or for
// nobody, so clearing one artist's takes the guest's out of the file with it. The guest's is back
// once the artist has another, though the catalog was never told it by hand.
func TestAClearedIDTakesTheOthersAlongAndBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, alphaMBID)
	for _, step := range []struct {
		id   string
		want []string
	}{{"", nil}, {gammaMBID, []string{gammaMBID, betaMBID}}} {
		if _, failed := l.set(t, ctx, l.alpha, step.id); failed["known guest"] != "" {
			t.Errorf("Alpha's id %q: %q, want the song with Beta written", step.id, failed["known guest"])
		}
		if got := rawTag(t, ctx, l.path("known guest"), meta.ArtistIDTagKey); !slices.Equal(got, step.want) {
			t.Errorf("Alpha's id %q: the song with Beta lists %q, want %q", step.id, got, step.want)
		}
	}
}

// idsKeptOut reports an edit that was written but for a list of artist ids, which somebody new to the
// credit has none for.
func idsKeptOut(err error) bool {
	wb, ok := errors.AsType[*waxbin.WriteBackError](err)
	return ok && !slices.ContainsFunc(wb.Failures, func(f waxbin.WriteBackFailure) bool { return f.Code != model.ReasonArtistIDUnknown })
}

// wantIDs compares what a song's file lists beside its artist, or its album artist, with want.
func (l artistIDLibrary) wantIDs(t *testing.T, ctx context.Context, step, song, key string, want ...string) {
	t.Helper()
	if got := rawTag(t, ctx, l.path(song), key); !slices.Equal(got, want) {
		t.Errorf("%s: %s lists %q under %s, want %q", step, song, got, key, want)
	}
}

const deltaMBID = "d4d4d4d4-d4d4-d4d4-d4d4-d4d4d4d4d4d4"

// TestAnApprovalBringsItsIDs: songs approved to other names with the ids they were matched to, in one
// edit. Each file takes the whole list beside its credit, nobody else's file is written or owes anything,
// and the edit made the other way round leaves everything as it was.
func TestAnApprovalBringsItsIDs(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, to string
		ids      map[string]string
		album    string // the album artist given too
	}{
		{"to an artist that stands", "Beta", map[string]string{"Beta": betaMBID}, ""},
		{"to a new name", "Gamma", map[string]string{"gamma": gammaMBID}, "Gamma"},
		{"to a new name with a guest", "Gamma feat. Delta", map[string]string{"Gamma": gammaMBID, "Delta": deltaMBID}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
			songs := []string{"wrong 1", "wrong 2"}
			for i, song := range songs {
				writeCreditedSong(t, ctx, l.path(song), song, song, byte(i+1), []string{"Alfa"}, []string{alphaMBID})
				tagFile(t, ctx, l.path(song), [][]string{{"ALBUMARTIST", "Alfa"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})
			}
			for i := range 20 {
				name := "other " + strconv.Itoa(i)
				writeCreditedSong(t, ctx, l.path(name), name, name, byte(i+10), []string{[]string{"Beta", "Delta"}[i%2]}, nil)
			}
			l.lib = openManaged(t, ctx, l.db, l.root)
			scanLib(t, ctx, l.lib)
			others := func() string {
				return catalogScalar[string](t, ctx, l.db, "SELECT group_concat(content_hash) FROM (SELECT content_hash FROM file WHERE display_path LIKE '%other %' ORDER BY display_path)")
			}
			was := others()
			approve := func(artist, albumArtist string, ids map[string]string) {
				t.Helper()
				var edits []model.ItemFieldEdit
				for _, song := range songs {
					fields := map[string]string{"artist": artist}
					if albumArtist != "" {
						fields["album_artist"] = albumArtist
					}
					edits = append(edits, model.ItemFieldEdit{ItemPID: itemPIDByTitle(t, ctx, l.lib, song), Fields: fields, ArtistIDs: ids})
				}
				res, err := l.lib.EditItemsFields(ctx, edits, waxbin.EditOptions{WriteBack: true})
				if err != nil || len(res.WriteBackErrors) > 0 {
					t.Fatalf("approve: %+v (err %v)", res, err)
				}
				if got := l.owing(t, ctx); len(got) > 0 || others() != was {
					t.Errorf("%q owe an id and the other files changed: %v; want neither", got, others() != was)
				}
			}
			approve(c.to, c.album, c.ids)
			var want []string
			for _, name := range strings.Split(c.to, " feat. ") {
				want = append(want, map[string]string{"Beta": betaMBID, "Gamma": gammaMBID, "Delta": deltaMBID}[name])
			}
			for _, song := range songs {
				l.wantIDs(t, ctx, "approved", song, meta.ArtistIDTagKey, want...)
				if c.album != "" {
					l.wantIDs(t, ctx, "approved", song, meta.AlbumArtistIDTagKey, want...)
				} else {
					l.wantIDs(t, ctx, "approved", song, meta.AlbumArtistIDTagKey, alphaMBID)
				}
			}
			for name, id := range c.ids {
				if got := artistIDs(t, ctx, l.db, strings.ToUpper(name[:1])+name[1:]); len(got) != 1 || !slices.Contains(slices.Collect(maps.Values(got)), id) {
					t.Errorf("%s has the id %v in the catalog, want %s", name, got, id)
				}
			}
			verifyClean(t, ctx, l.lib)
			approve("Alfa", map[bool]string{true: "Alfa"}[c.album != ""], nil)
			for _, song := range songs {
				l.wantIDs(t, ctx, "undone", song, meta.ArtistIDTagKey, alphaMBID)
				l.wantIDs(t, ctx, "undone", song, meta.AlbumArtistIDTagKey, alphaMBID)
			}
			if got := artistIDs(t, ctx, l.db, "Alfa"); got["Alfa"] != alphaMBID {
				t.Errorf("Alfa has the id %q after the undo, want %s", got["Alfa"], alphaMBID)
			}
			verifyClean(t, ctx, l.lib)
		})
	}
}

// TestAnEditGivesIDsToWhomItCredits: an entry can carry ids alone, to the catalog or the files, and a name
// it does not credit or an id that is none refuses the whole batch. An id a person gave or locked stands.
func TestAnEditGivesIDsToWhomItCredits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, "")
	alone := itemPIDByTitle(t, ctx, l.lib, "alone")
	for _, bad := range []map[string]string{{"Nobody": gammaMBID}, {"Alpha": "x"}, {"Alpha": ""}} {
		if err := l.lib.EditFields(ctx, alone, map[string]string{"genre": "Rock"}, waxbin.EditOptions{ArtistIDs: bad}); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("ids %v: err = %v, want it refused", bad, err)
		}
	}
	if it, err := l.lib.Get(ctx, alone); err != nil || it.Genre != "" {
		t.Errorf("genre = %q (%v) after the refusals, want none", it.Genre, err)
	}
	// Delta has none, and Alpha the one another of their files states, which stays.
	if err := l.lib.EditFields(ctx, itemPIDByTitle(t, ctx, l.lib, "unknown guest"), nil, waxbin.EditOptions{ArtistIDs: map[string]string{"Alpha": gammaMBID, "Delta": deltaMBID}}); err != nil {
		t.Fatal(err)
	}
	l.wantIDs(t, ctx, "in the catalog alone", "unknown guest", meta.ArtistIDTagKey)
	if got := artistIDs(t, ctx, l.db, "Alpha", "Delta"); got["Alpha"] != alphaMBID || got["Delta"] != deltaMBID || len(l.owing(t, ctx)) != 0 {
		t.Errorf("ids in the catalog %v and %q owe one, want Alpha's own, Delta's new one and none", got, l.owing(t, ctx))
	}
	if err := l.lib.EditFields(ctx, alone, nil, waxbin.EditOptions{WriteBack: true, ArtistIDs: map[string]string{"Alpha": gammaMBID}}); err != nil {
		t.Fatal(err)
	}
	l.wantIDs(t, ctx, "with a write-back", "alone", meta.ArtistIDTagKey, gammaMBID)
	l.wantIDs(t, ctx, "with a write-back", "alone", meta.AlbumArtistIDTagKey, gammaMBID)
	l.wantIDs(t, ctx, "with a write-back", "album", meta.AlbumArtistIDTagKey)

	l.setHere(t, ctx, "Alpha", alphaMBID)
	if err := l.lib.EditFields(ctx, alone, nil, waxbin.EditOptions{WriteBack: true, ArtistIDs: map[string]string{"Alpha": gammaMBID}}); err != nil {
		t.Fatal(err)
	}
	l.wantIDs(t, ctx, "over a person's", "alone", meta.ArtistIDTagKey, alphaMBID)
	if got := artistIDs(t, ctx, l.db, "Alpha"); got["Alpha"] != alphaMBID {
		t.Errorf("Alpha has the id %q, want the person's", got["Alpha"])
	}
	verifyClean(t, ctx, l.lib)
}

// TestAGuestsFoundIDWaitsForAWord: a guest's id was found by a lookup. A file that credits the guest beside
// an artist given one says that nobody confirmed it and owes nothing it could not take. The refusal outlasts
// another tag's write. It goes once the id is confirmed, and the file owes the artist's then.
func TestAGuestsFoundIDWaitsForAWord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"locked", "allowed for one edit"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			l := newArtistIDLibrary(t, ctx, "")
			delta := artistPIDByName(t, ctx, l.db, "Delta")
			if rep, err := l.lib.ApplyArtistID(ctx, delta, deltaMBID); err != nil || !rep.Landed {
				t.Fatalf("give: %+v (err %v)", rep, err)
			}
			refusals := func() []string {
				t.Helper()
				ds, err := l.lib.FileDiagnostics(ctx, model.DiagnosticFilter{Code: model.DiagTagWriteUnsynced})
				if err != nil {
					t.Fatal(err)
				}
				var out []string
				for _, d := range ds {
					out = append(out, filepath.Base(filepath.Dir(d.DisplayPath))+" "+d.TagKey)
				}
				return out
			}
			_, err := l.lib.EditEntity(ctx, model.MergeArtist, l.alpha, map[string]string{"mbid": gammaMBID}, waxbin.EntityEditOptions{WriteBack: true})
			wb, ok := errors.AsType[*waxbin.WriteBackError](err)
			if !ok || len(wb.Failures) != 1 || wb.Failures[0].Code != model.ReasonArtistIDUnconfirmed || !strings.Contains(wb.Failures[0].Reason, "nobody has confirmed the one found for Delta") {
				t.Fatalf("err = %v, want the song with Delta reported as unconfirmed", err)
			}
			kept := []string{"unknown guest " + meta.ArtistIDTagKey}
			if got := refusals(); !slices.Equal(got, kept) || len(l.owing(t, ctx)) != 0 {
				t.Errorf("refused %q and owing %q, want the one song refused and owing nothing", got, l.owing(t, ctx))
			}
			if err := l.lib.EditFields(ctx, itemPIDByTitle(t, ctx, l.lib, "unknown guest"), map[string]string{"genre": "Rock"}, waxbin.EditOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			if got := refusals(); !slices.Equal(got, kept) {
				t.Errorf("refused %q after another tag's write, want it said still", got)
			}
			again := waxbin.EntityEditOptions{WriteBack: true}
			if how == "locked" {
				if err := l.lib.LockEntity(ctx, model.MergeArtist, delta, waxbin.LockOptions{}, "mbid"); err != nil {
					t.Fatal(err)
				}
				if got := refusals(); len(got) != 0 || !slices.Equal(l.owing(t, ctx), []string{"unknown guest"}) {
					t.Errorf("refused %q and owing %q once the id is confirmed, want the song owing it", got, l.owing(t, ctx))
				}
			} else {
				again.FoundIDs = true
			}
			if _, err := l.lib.EditEntity(ctx, model.MergeArtist, l.alpha, map[string]string{"mbid": gammaMBID}, again); err != nil {
				t.Fatal(err)
			}
			l.wantIDs(t, ctx, how, "unknown guest", meta.ArtistIDTagKey, gammaMBID, deltaMBID)
			if got := refusals(); len(got) != 0 || len(l.owing(t, ctx)) != 0 {
				t.Errorf("refused %q and owing %q in the end, want none", got, l.owing(t, ctx))
			}
			verifyClean(t, ctx, l.lib)
		})
	}
}

// TestANewGuestTakesTheIDsOutLoud: a file lists its artist's id, and an edit credits a guest with none
// beside them. The list comes off, and the edit says for whose sake.
func TestANewGuestTakesTheIDsOutLoud(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, alphaMBID)
	err := l.lib.EditFields(ctx, itemPIDByTitle(t, ctx, l.lib, "alone"), map[string]string{"artist": "Alpha feat. Delta"}, waxbin.EditOptions{WriteBack: true})
	wb, ok := errors.AsType[*waxbin.WriteBackError](err)
	if !ok || len(wb.Failures) != 1 || wb.Failures[0].Key != meta.ArtistIDTagKey || wb.Failures[0].Code != model.ReasonArtistIDUnknown || !strings.Contains(wb.Failures[0].Reason, "Delta") {
		t.Errorf("err = %v, want Delta named as having no id", err)
	}
	l.wantIDs(t, ctx, "with a guest", "alone", meta.ArtistIDTagKey)
	l.wantIDs(t, ctx, "with a guest", "alone", meta.AlbumArtistIDTagKey, alphaMBID)
	if err := l.lib.EditFields(ctx, itemPIDByTitle(t, ctx, l.lib, "alone"), map[string]string{"artist": "Zeta"}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Errorf("crediting somebody else altogether: %v, want nothing to report", err)
	}
}

// TestARefusedCreditLeavesTheOtherOwing: a guest nobody knows an id of comes into the artist credit, which
// keeps the artist's id out of that list. The album artist's has room for it still, so the file goes on owing
// it, a copy's too, and a payment puts it there and says what it could not.
func TestARefusedCreditLeavesTheOtherOwing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	for _, name := range []string{"first", "second"} {
		writeCreditedSong(t, ctx, l.path(name), "Song", "One", 1, []string{"Alpha feat. Delta"}, nil)
		tagFile(t, ctx, l.path(name), [][]string{{"ALBUMARTIST", "Alpha"}})
	}
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	l.setHere(t, ctx, "Alpha", gammaMBID)
	both := []string{"first", "second"}
	if got := l.owing(t, ctx); !slices.Equal(got, both) {
		t.Fatalf("owing = %q, want both files for the album artist", got)
	}
	song := itemPIDByTitle(t, ctx, l.lib, "Song")
	if err := l.lib.EditFields(ctx, song, map[string]string{"artist": "Alpha feat. Echo"}, waxbin.EditOptions{WriteBack: true}); !idsKeptOut(err) {
		t.Fatalf("err = %v, want Echo named for the artist's list", err)
	}
	if got := l.owing(t, ctx); !slices.Equal(got, both) {
		t.Errorf("owing = %q after the edit, want both files still", got)
	}
	rep, err := l.lib.PayOwed(ctx, []model.PID{song})
	if err != nil || len(rep.Files) != 2 {
		t.Fatalf("pay: %+v (%v)", rep, err)
	}
	for _, f := range rep.Files {
		if !slices.Equal(f.Paid, []string{model.OwedArtistMBID}) || len(f.Unpaid) != 1 || f.Unpaid[0].Key != meta.ArtistIDTagKey || f.Unpaid[0].Code != model.ReasonArtistIDUnknown {
			t.Errorf("%s: %+v, want the id paid and the artist's list named as refused", f.Path, f)
		}
	}
	for _, name := range both {
		l.wantIDs(t, ctx, "paid", name, meta.AlbumArtistIDTagKey, gammaMBID)
		l.wantIDs(t, ctx, "paid", name, meta.ArtistIDTagKey)
	}
	if got := l.owing(t, ctx); len(got) != 0 {
		t.Errorf("owing = %q once paid, want none", got)
	}
	verifyClean(t, ctx, l.lib)
}

// TestABatchSaysWhoseIDStayed: an edit gives ids to artists who have one by their files, by a person's edit
// or under a lock. Each keeps theirs, and the result says so once an artist. What a person settled is not
// kept for the files against them either.
func TestABatchSaysWhoseIDStayed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	seed := byte(0)
	for _, name := range []string{"Alpha", "Beta", "Gamma", "Delta"} {
		var ids []string
		if name == "Alpha" {
			ids = []string{alphaMBID}
		}
		for _, n := range []string{" 1", " 2"} {
			seed++
			writeCreditedSong(t, ctx, l.path(name+n), name+n, name, seed, []string{name}, ids)
		}
	}
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	l.setHere(t, ctx, "Beta", betaMBID)
	if err := l.lib.LockEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, l.db, "Gamma"), waxbin.LockOptions{}, "mbid"); err != nil {
		t.Fatal(err)
	}
	const other = "e5e5e5e5-e5e5-e5e5-e5e5-e5e5e5e5e5e5"
	var edits []model.ItemFieldEdit
	for _, name := range []string{"Alpha", "Beta", "Gamma", "Delta"} {
		for _, n := range []string{" 1", " 2"} {
			edits = append(edits, model.ItemFieldEdit{ItemPID: itemPIDByTitle(t, ctx, l.lib, name+n), ArtistIDs: map[string]string{name: other}})
		}
	}
	res, err := l.lib.EditItemsFields(ctx, edits, waxbin.EditOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []model.KeptArtistID{
		{Name: "Alpha", ArtistPID: artistPIDByName(t, ctx, l.db, "Alpha"), Given: other, MBID: alphaMBID, Kept: model.ArtistIDInFiles},
		{Name: "Beta", ArtistPID: artistPIDByName(t, ctx, l.db, "Beta"), Given: other, MBID: betaMBID, Kept: model.ArtistIDEdited},
		{Name: "Gamma", ArtistPID: artistPIDByName(t, ctx, l.db, "Gamma"), Given: other, Kept: model.ArtistIDLocked},
	}
	if !slices.Equal(res.KeptIDs, want) {
		t.Errorf("kept:\n%+v\nwant\n%+v", res.KeptIDs, want)
	}
	if got := catalogScalar[string](t, ctx, l.db, "SELECT COALESCE(group_concat(DISTINCT names), '') FROM file_credit_taken"); strings.Contains(got, "Beta") || strings.Contains(got, "Gamma") {
		t.Errorf("ids are kept for the files of %s, want none for an artist whose own a person settled", got)
	}
}
