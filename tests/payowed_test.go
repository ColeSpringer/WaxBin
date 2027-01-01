package tests

import (
	"context"
	"fmt"
	"image/color"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// payLine is a pay report as text, a line a file: its name, what was paid, and what was not with why.
func payLine(rep *waxbin.PayReport) string {
	var out []string
	for _, f := range rep.Files {
		line := filepath.Base(f.Path) + " paid " + fmt.Sprint(f.Paid)
		for _, u := range f.Unpaid {
			line += " left " + u.Key + " (" + u.Reason + ")"
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func payAll(t *testing.T, ctx context.Context, lib *waxbin.Library, items ...model.PID) string {
	t.Helper()
	rep, err := lib.PayOwed(ctx, items)
	if err != nil {
		t.Fatalf("pay: %v", err)
	}
	return payLine(rep)
}

// TestPayingWhatOneSongOwes: an album's release was taken back and its files are yet to give up its
// values. One song's file is paid alone, by what its own row says: a label the song was given is left, and
// so is one that stands beside the release's in another file.
func TestPayingWhatOneSongOwes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	enrichAll(t, ctx, lib)
	songs := make([]model.PID, len(paths))
	for i := range paths {
		songs[i] = itemPIDByTitle(t, ctx, lib, "Song "+strconv.Itoa(i+1))
	}
	if err := lib.EditFields(ctx, songs[1], map[string]string{"label": "Own"}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	tagFile(t, ctx, paths[2], [][]string{{"LABEL", "Own", "Harvest"}})
	scanLib(t, ctx, lib)
	setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), secondRelease, false)
	first := []string{"album.catalog_number", "album.country", "album.label", "album.mbid"}
	if got := owedOn(t, ctx, lib, songs[0]); !slices.Equal(got, first) {
		t.Fatalf("the first song owes %v, want %v", got, first)
	}
	rows, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: songs[0], Code: model.DiagTagWriteOwed})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if writes := r.TagKey == "album.mbid"; r.Writes != writes || r.Strip.Empty() == !writes {
			t.Errorf("%s: writes %v and takes off %+v, want the id written and a value taken off", r.TagKey, r.Writes, r.Strip)
		}
	}
	if got := payAll(t, ctx, lib, songs[0]); !strings.HasPrefix(got, "1.flac paid [album.catalog_number album.country album.label] left album.mbid (") {
		t.Errorf("paid alone: %s\nwant the three values taken off and the id left for the rest of the album", got)
	}
	wantTags(t, ctx, "paid alone", "||||", paths[0])
	wantTags(t, ctx, "paid alone", "Own|SHVL 804||GB|", paths[1])
	wantTags(t, ctx, "paid alone", "Own+Harvest|SHVL 804||GB|", paths[2])
	if got := payAll(t, ctx, lib, songs...); strings.Contains(got, "left") {
		t.Errorf("paid together:\n%s\nwant nothing left", got)
	}
	wantTags(t, ctx, "paid together", "||||", paths[0])
	wantTags(t, ctx, "paid together", "Own||||", paths[1])
	wantTags(t, ctx, "paid together", "Own||||", paths[2])
	for i, p := range paths {
		if got := rawTag(t, ctx, p, "MUSICBRAINZ_ALBUMID"); !slices.Equal(got, []string{secondRelease}) {
			t.Errorf("%s names the release %q, want the album's", filepath.Base(p), got)
		}
		if got := owedOn(t, ctx, lib, songs[i]); len(got) > 0 {
			t.Errorf("song %d owes %v still", i+1, got)
		}
	}
	verifyClean(t, ctx, lib)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := editionInfo(t, ctx, lib, db, "album", "album"); got.Label != "Own" || got.MBID != secondRelease {
		t.Errorf("read again the album has the label %q and the id %q", got.Label, got.MBID)
	}
}

// TestPayingEveryKindOfRow: edits of every kind were made in the catalog alone. Paying one song writes what
// the catalog holds now, whoever locked it, and changes nothing in the catalog.
func TestPayingEveryKindOfRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, one, two := twoMemberAlbum(t, ctx, nil)
	it, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{"title": "First", "artist": "Gamma feat. Beta", "genre": "Rock; Pop", "date": "2001-02-03", "compilation": "yes",
		"explicit": "yes", "track_no": "7", "label": "Own; Other", "artist_sort": "Gamma, The", "composer": "Writer"}
	check := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	check("fields", lib.EditFields(ctx, one, fields, waxbin.EditOptions{Lock: model.LockOn}))
	_, _, err = lib.SetCredits(ctx, one, model.RoleProducer, []string{"Pat", "Sam"}, waxbin.CreditEditOptions{Lock: model.LockOn})
	check("credit", err)
	_, err = lib.SetItemTags(ctx, one, []model.TagEdit{{Key: "MOOD", Values: []string{"calm", "slow"}}}, waxbin.TagEditOptions{Lock: model.LockOn})
	check("tag", err)
	check("acquisition", lib.SetAcquisition(ctx, one, model.AcquisitionInput{SourceType: model.SourceManual, SourceURL: "https://example.com/a", SourceID: "a1"}, waxbin.AcquisitionEditOptions{}))
	check("art", lib.SetItemArt(ctx, one, model.ArtRoleFront, solidPNG(t, color.RGBA{R: 200, A: 255}), waxbin.ArtEditOptions{}))
	_, err = lib.EditEntity(ctx, model.MergeAlbum, it.AlbumPID, map[string]string{"barcode": "077774600125", "sort": "Both, The"}, waxbin.EntityEditOptions{Lock: model.LockOn})
	check("album", err)
	_, err = lib.EditEntity(ctx, model.MergeReleaseGroup, it.ReleaseGroupPID, map[string]string{"original_date": "1999-01"}, waxbin.EntityEditOptions{Lock: model.LockOn})
	check("group", err)
	_, err = lib.EditEntity(ctx, model.MergeArtist, it.AlbumArtistPID, map[string]string{"sort": "Alpha, The", "mbid": alphaMBID}, waxbin.EntityEditOptions{Lock: model.LockOn})
	check("artist", err)

	before, err := lib.Provenance(ctx, one)
	check("provenance", err)
	// The month of the original date is more than this file's older tag has room for, which is said and not
	// owed again.
	got := payAll(t, ctx, lib, one)
	if !strings.HasSuffix(got, "left release_group.original_date (this file's tags could not be written without loss)") || strings.Count(got, "left") != 1 || len(owedOn(t, ctx, lib, one)) != 0 {
		t.Errorf("paid:\n%s\nand owes %v, want nothing left but what the tag has no room for", got, owedOn(t, ctx, lib, one))
	}
	path := filepath.Join(root, "One.mp3")
	for key, want := range map[string]string{"TITLE": "First", "ARTIST": "Gamma feat. Beta", "GENRE": "Rock; Pop", "RECORDINGDATE": "2001-02-03", "COMPILATION": "1",
		"ITUNESADVISORY": "1", "TRACKNUMBER": "7", "LABEL": "Own|Other", "ARTISTSORT": "Gamma, The", "COMPOSER": "Writer", "PRODUCER": "Pat|Sam", "MOOD": "calm|slow",
		"SOURCE_URL": "https://example.com/a", "SOURCE_ID": "a1", "ACQUISITION_DATE": "", "BARCODE": "077774600125", "ALBUMSORT": "Both, The", "ORIGINALDATE": "1999",
		"ALBUMARTISTSORT": "Alpha, The", meta.AlbumArtistIDTagKey: alphaMBID} {
		if got := strings.Join(rawTag(t, ctx, path, key), "|"); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	after, err := lib.Provenance(ctx, one)
	check("provenance", err)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("provenance after paying:\n%+v\nwant it as it was:\n%+v", after, before)
	}
	if got := owedOn(t, ctx, lib, two); len(got) == 0 {
		t.Error("the other song owes nothing, want what it did")
	}
	if it, err := lib.Get(ctx, one); err != nil || it.Title != "First" || it.Label != "Own; Other" {
		t.Errorf("the song reads %+v (%v) after paying", it, err)
	}
	if got := payAll(t, ctx, lib, one); got != "" {
		t.Errorf("paid again: %s, want nothing to pay", got)
	}
	verifyClean(t, ctx, lib)
}

// TestPayingAnArtistsID: an id confirmed for a guest has the artist's owed to their shared file, and
// paying it writes both. Until then there is nothing to pay.
func TestPayingAnArtistsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, "")
	l.setHere(t, ctx, "Alpha", gammaMBID)
	song := itemPIDByTitle(t, ctx, l.lib, "unknown guest")
	if got := payAll(t, ctx, l.lib, song); got != "" {
		t.Errorf("before the guest has one: %s, want nothing to pay", got)
	}
	l.setHere(t, ctx, "Delta", deltaMBID)
	if got := payAll(t, ctx, l.lib, song); got != "song.mp3 paid [artist.mbid]" {
		t.Errorf("paid: %s, want the ids", got)
	}
	l.wantIDs(t, ctx, "paid", "unknown guest", meta.ArtistIDTagKey, gammaMBID, deltaMBID)
	l.wantIDs(t, ctx, "paid", "alone", meta.ArtistIDTagKey)
	// One taken back comes off the same way.
	l.setHere(t, ctx, "Alpha", "")
	if got := payAll(t, ctx, l.lib, song, itemPIDByTitle(t, ctx, l.lib, "known guest")); strings.Contains(got, "left") {
		t.Errorf("paid after the clear: %s, want nothing left", got)
	}
	l.wantIDs(t, ctx, "cleared", "unknown guest", meta.ArtistIDTagKey)
	verifyClean(t, ctx, l.lib)
}

// TestPayingABook: a strip of what a lookup filled and an edit of the author are owed by every part, and
// the book is the same item once its files say otherwise.
func TestPayingABook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i := range 2 {
		writeFile(t, filepath.Join(root, "Dune", strconv.Itoa(i+1)+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Part " + strconv.Itoa(i+1), Artist: "Frank Herbert",
			AlbumArtist: "Frank Herbert", Album: "Dune", Track: i + 1, Genre: "Audiobook", Audio: testaudio.AudioWithSeed(byte(i + 1))}))
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	book := itemPIDByTitle(t, ctx, lib, "Dune")
	if err := lib.EditFields(ctx, book, map[string]string{"title": "Dune Messiah", "author": "F. Herbert", "publisher": "Ace"}, waxbin.EditOptions{}); err != nil {
		t.Fatal(err)
	}
	got := payAll(t, ctx, lib, book)
	if strings.Contains(got, "left") || strings.Count(got, "paid [author publisher title]") != 2 {
		t.Errorf("paid:\n%s\nwant the three on each part", got)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if it, err := lib.Get(ctx, book); err != nil || it.Title != "Dune Messiah" || it.Artist != "F. Herbert" {
		t.Errorf("read again: %+v (%v), want the same book", it, err)
	}
	verifyClean(t, ctx, lib)
}

// TestPayingWhatCannotBeWritten: a read-only library leaves the row and says why, and an item that is not
// there refuses the call.
func TestPayingWhatCannotBeWritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "One.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "One", Artist: "Alpha", Album: "Both", Audio: testaudio.AudioWithSeed(1)}))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	setReadOnly(t, ctx, lib, libraryPIDFor(t, ctx, lib, root), true)
	one := itemPIDByTitle(t, ctx, lib, "One")
	if err := lib.EditFields(ctx, one, map[string]string{"genre": "Rock"}, waxbin.EditOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := payAll(t, ctx, lib, one); !strings.HasPrefix(got, "One.mp3 paid [] left genre (") || !strings.Contains(got, "read-only") {
		t.Errorf("paid: %s, want the row left for the read-only library", got)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"genre"}) {
		t.Errorf("owed = %v, want the genre still", got)
	}
	for _, items := range [][]model.PID{nil, {one, "01NOSUCHITEM"}} {
		if _, err := lib.PayOwed(ctx, items); !waxerr.Is(err, waxerr.CodeInvalid) && !waxerr.Is(err, waxerr.CodeNotFound) {
			t.Errorf("items %v: err = %v, want the call refused", items, err)
		}
	}
}

// TestPayingLeavesACopyItsOwnTags: a second copy of a song turned up after an edit, with tags of its own.
// It owes nothing of the edit, so paying the song writes the first file alone.
func TestPayingLeavesACopyItsOwnTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	writeCreditedSong(t, ctx, l.path("first"), "Song", "One", 1, []string{"Alpha"}, nil)
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	song := itemPIDByTitle(t, ctx, l.lib, "Song")
	if err := l.lib.EditFields(ctx, song, map[string]string{"genre": "Pop"}, waxbin.EditOptions{}); err != nil {
		t.Fatal(err)
	}
	writeCreditedSong(t, ctx, l.path("second"), "Song", "One", 1, []string{"Alpha"}, nil)
	tagFile(t, ctx, l.path("second"), [][]string{{"GENRE", "Jazz"}})
	scanLib(t, ctx, l.lib)
	if role := catalogScalar[string](t, ctx, l.db, "SELECT jf.role FROM item_file jf JOIN file f ON f.id = jf.file_id WHERE f.display_path LIKE '%second%'"); role != "alternate" {
		t.Fatalf("the second file is the song's %s, want a copy", role)
	}
	if got := payAll(t, ctx, l.lib, song); got != "song.mp3 paid [genre]" {
		t.Errorf("paid: %s, want the one file", got)
	}
	for name, want := range map[string]string{"first": "Pop", "second": "Jazz"} {
		if got := rawTag(t, ctx, l.path(name), "GENRE"); !slices.Equal(got, []string{want}) {
			t.Errorf("the %s file's genre = %q, want %s", name, got, want)
		}
	}
	verifyClean(t, ctx, l.lib)
}

// TestPayingANameAndItsSort: a song's new names and the sorts given to them are owed together. A name
// clears the spelling of the one it replaced, which must not take the new one's along.
func TestPayingANameAndItsSort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root := sortSongs(t, ctx, map[string][][]string{"Song": {{"ARTIST", "Old"}, {"ARTISTSORT", "Old, The"}, {"ALBUMSORT", "Hits, The"}}})
	song := itemPIDByTitle(t, ctx, lib, "Song")
	if err := lib.EditFields(ctx, song, map[string]string{"artist": "Gamma", "album": "Best"}, waxbin.EditOptions{}); err != nil {
		t.Fatal(err)
	}
	it, err := lib.Get(ctx, song)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeArtist, it.ArtistPID, map[string]string{"sort": "Gamma, The"}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, it.AlbumPID, map[string]string{"sort": "Best, The"}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := payAll(t, ctx, lib, song); got != "Song.mp3 paid [album album.sort artist artist.sort]" {
		t.Errorf("paid: %s, want both names and both sorts", got)
	}
	tags := fileTags(t, ctx, filepath.Join(root, "Song.mp3"))
	if got := []string{tags.Artist, tags.ArtistSort, tags.Album, tags.AlbumSort}; !slices.Equal(got, []string{"Gamma", "Gamma, The", "Best", "Best, The"}) {
		t.Errorf("the file says %q", got)
	}
	verifyClean(t, ctx, lib)
}

// TestPayingANameSaysWhatCameOffBesideIt: a guest with no confirmed id was credited in the catalog alone.
// Paying the name takes the list of ids off the file, and the report says for whose sake.
func TestPayingANameSaysWhatCameOffBesideIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newArtistIDLibrary(t, ctx, alphaMBID)
	song := itemPIDByTitle(t, ctx, l.lib, "alone")
	if err := l.lib.EditFields(ctx, song, map[string]string{"artist": "Alpha feat. Beta"}, waxbin.EditOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := payAll(t, ctx, l.lib, song); !strings.HasPrefix(got, "song.mp3 paid [artist] left "+meta.ArtistIDTagKey+" (") || !strings.Contains(got, "nobody has confirmed the one found for Beta") {
		t.Errorf("paid: %s, want the name paid and Beta named for the ids", got)
	}
	l.wantIDs(t, ctx, "paid", "alone", meta.ArtistIDTagKey)
}

// TestPayingAnApprovalBringsItsIDs: an approval could not be written, or was made in the catalog alone.
// Paid later, each file takes the ids it was approved with.
func TestPayingAnApprovalBringsItsIDs(t *testing.T) {
	t.Parallel()
	for _, readOnly := range []bool{true, false} {
		t.Run("read-only "+strconv.FormatBool(readOnly), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			l := newArtistIDLibrary(t, ctx, alphaMBID)
			song := itemPIDByTitle(t, ctx, l.lib, "alone")
			lib := libraryPIDFor(t, ctx, l.lib, l.root)
			if readOnly {
				setReadOnly(t, ctx, l.lib, lib, true)
			}
			err := l.lib.EditFields(ctx, song, map[string]string{"artist": "Gamma feat. Delta"},
				waxbin.EditOptions{WriteBack: readOnly, ArtistIDs: map[string]string{"Gamma": gammaMBID, "Delta": deltaMBID}})
			if (err != nil) != readOnly {
				t.Fatalf("approve: %v", err)
			}
			if readOnly {
				setReadOnly(t, ctx, l.lib, lib, false)
			}
			if got := payAll(t, ctx, l.lib, song); got != "song.mp3 paid [artist]" {
				t.Errorf("paid: %s, want the name", got)
			}
			l.wantIDs(t, ctx, "paid", "alone", meta.ArtistIDTagKey, gammaMBID, deltaMBID)
			l.wantIDs(t, ctx, "paid", "alone", meta.AlbumArtistIDTagKey, alphaMBID)
			if n := catalogScalar[int](t, ctx, l.db, "SELECT COUNT(*) FROM file_credit_taken WHERE names LIKE '%Gamma%' OR names LIKE '%Delta%'"); n != 0 {
				t.Errorf("%d approvals are remembered once the file lists the ids, want none", n)
			}
			if got := l.owing(t, ctx); len(got) != 0 {
				t.Errorf("%q owe an id, want none", got)
			}
			verifyClean(t, ctx, l.lib)
		})
	}
}

// TestACopyOwesTheAlbumsLabelPastAForm: another program has put the album's new label in a song's file,
// and the song's form is saved as it stands. Its copy has the old one still and goes on owing it.
func TestACopyOwesTheAlbumsLabelPastAForm(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	for _, name := range []string{"first", "second"} {
		writeCreditedSong(t, ctx, l.path(name), "Song", "One", 1, []string{"Alpha"}, nil)
		tagFile(t, ctx, l.path(name), [][]string{{"LABEL", "Harvest"}})
	}
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	song := itemPIDByTitle(t, ctx, l.lib, "Song")
	if _, err := l.lib.EditEntity(ctx, model.MergeAlbum, onlyAlbum(t, ctx, l.db), map[string]string{"label": "EMI"}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatal(err)
	}
	tagFile(t, ctx, l.path("first"), [][]string{{"LABEL", "EMI"}})
	scanLib(t, ctx, l.lib)
	if err := l.lib.EditFields(ctx, song, map[string]string{"label": "EMI", "genre": "Rock"}, waxbin.EditOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := payAll(t, ctx, l.lib, song); !strings.Contains(got, "paid [album.label genre]") {
		t.Errorf("paid: %s, want the album's label in the copy", got)
	}
	for _, name := range []string{"first", "second"} {
		if got := rawTag(t, ctx, l.path(name), "LABEL"); !slices.Equal(got, []string{"EMI"}) {
			t.Errorf("the %s file's label = %q, want EMI", name, got)
		}
	}
}

// TestPayingABooksCopyKeepsTheBook: another program has given a book's file the new title already. Its copy,
// whose own tags name another author, owes the title still. Paying that leaves the book the one its first
// file is read as.
func TestPayingABooksCopyKeepsTheBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for _, dir := range []string{"a", "b"} {
		writeFile(t, filepath.Join(root, dir, "1.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Dune", Artist: "Frank Herbert", AlbumArtist: "Frank Herbert", Album: "Dune",
			Genre: "Audiobook", Audio: testaudio.AudioWithSeed(1)}))
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	if role := catalogScalar[string](t, ctx, db, "SELECT jf.role FROM item_file jf JOIN file f ON f.id = jf.file_id WHERE f.display_path = ?", filepath.Join(root, "b", "1.mp3")); role != "alternate" {
		t.Fatalf("the second file is the book's %s, want a copy", role)
	}
	book := itemPIDByTitle(t, ctx, lib, "Dune")
	if err := lib.EditFields(ctx, book, map[string]string{"title": "Dune Messiah"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	tagFile(t, ctx, filepath.Join(root, "a", "1.mp3"), [][]string{{"ALBUM", "Dune Messiah"}})
	tagFile(t, ctx, filepath.Join(root, "b", "1.mp3"), [][]string{{"ALBUMARTIST", "Somebody Else"}})
	scanLib(t, ctx, lib)
	key := func() string { return catalogScalar[string](t, ctx, db, "SELECT identity_key FROM playable_item") }
	was := key()
	rep, err := lib.PayOwed(ctx, []model.PID{book})
	if err != nil || len(rep.Files) != 1 || filepath.Base(filepath.Dir(rep.Files[0].Path)) != "b" || !slices.Equal(rep.Files[0].Paid, []string{"title"}) {
		t.Fatalf("paid %+v (%v), want the copy's title alone", rep, err)
	}
	if got := key(); got != was {
		t.Errorf("the book's key = %q once its copy was paid, want %q", got, was)
	}
}
