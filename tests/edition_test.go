package tests

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

// editionSongs writes an album of one song in each format a write-back takes, tagged alike, and
// returns their paths.
func editionSongs(t *testing.T, ctx context.Context, root string, tags [][]string) []string {
	t.Helper()
	var paths []string
	for i, ext := range []string{".flac", ".mp3", ".m4a"} {
		path := filepath.Join(root, "Dark Side", strconv.Itoa(i+1)+ext)
		switch ext {
		case ".flac":
			writeFile(t, path, testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, time.Second)))
		case ".mp3":
			writeFile(t, path, id3v24(testaudio.DefaultAudio()))
		default:
			writeFile(t, path, testaudio.Fixture(t, "sample.m4a"))
		}
		tagFile(t, ctx, path, append([][]string{{"TITLE", "Song " + strconv.Itoa(i+1)}, {"ARTIST", "Pink Floyd"}, {"ALBUMARTIST", "Pink Floyd"},
			{"ALBUM", "Dark Side"}, {"TRACKNUMBER", strconv.Itoa(i + 1)}}, tags...))
		paths = append(paths, path)
	}
	return paths
}

// id3v24 opens an MP3 with an empty ID3v2.4 tag, whose dates hold a day where the version an
// untagged file is given holds a year.
func id3v24(audio []byte) []byte {
	return append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 0}, audio...)
}

// editionInfo reads the one album or release group of a catalog.
func editionInfo(t *testing.T, ctx context.Context, lib *waxbin.Library, db string, kind read.EntityKind, table string) *read.EntityInfo {
	t.Helper()
	info, err := lib.EntityByPID(ctx, kind, model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM "+table)))
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// TestEveryLabelOfAReleaseIsKept: a release with two labels and catalog numbers, as Picard tags
// one, shows both, and an edit writes back as many as it gives.
func TestEveryLabelOfAReleaseIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest", "Capitol"}, {"CATALOGNUMBER", "SHVL 804", "SMAS-11163"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album")
	if album.Label != "Harvest; Capitol" || album.CatalogNumber != "SHVL 804; SMAS-11163" {
		t.Fatalf("label %q, catalog number %q, want both of each", album.Label, album.CatalogNumber)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album.PID, map[string]string{"label": "Harvest;EMI", "catalog_number": "SHVL 804"},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	for _, p := range paths {
		if l, n := rawTag(t, ctx, p, "LABEL"), rawTag(t, ctx, p, "CATALOGNUMBER"); !slices.Equal(l, []string{"Harvest", "EMI"}) || !slices.Equal(n, []string{"SHVL 804"}) {
			t.Errorf("%s holds the labels %q and the numbers %q, want each value on its own", filepath.Base(p), l, n)
		}
	}
	verifyClean(t, ctx, lib)
	// Cleared without a lock, the files give theirs back until they are cleared too.
	for _, writeBack := range []bool{false, true} {
		if _, err := lib.EditEntity(ctx, model.MergeAlbum, album.PID, map[string]string{"label": ""},
			waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: writeBack}); err != nil {
			t.Fatalf("clear: %v", err)
		}
		want := map[bool]string{false: "Harvest; EMI", true: ""}[writeBack]
		if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != want {
			t.Errorf("label = %q after a clear with write-back %v, want %q", got, writeBack, want)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album"); got.Label != "" || got.CatalogNumber != "SHVL 804" {
		t.Errorf("a forced scan reads label %q and catalog number %q, want none and SHVL 804", got.Label, got.CatalogNumber)
	}
	verifyClean(t, ctx, lib)
}

// TestALabelCorrectedInAnotherProgramReachesTheAlbum: the album had one already.
func TestALabelCorrectedInAnotherProgramReachesTheAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvset"}, {"BARCODE", "077774600125"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	for i, p := range paths {
		tagFile(t, ctx, p, [][]string{{"LABEL", "Harvest"}})
		scanLib(t, ctx, lib)
		want := map[bool]string{true: "Harvest", false: "Harvset"}[i > 0]
		if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album"); got.Label != want || got.Barcode != "077774600125" {
			t.Errorf("label %q, barcode %q with %d of 3 files corrected, want %q", got.Label, got.Barcode, i+1, want)
		}
	}
	verifyClean(t, ctx, lib)
}

// TestATracksMediumReachesItsFile: the bonus disc of a set gets its own, which a catalog built
// anew from the files has too.
func TestATracksMediumReachesItsFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"MEDIA", "CD"}, {"DISCNUMBER", "1"}})
	tagFile(t, ctx, paths[2], [][]string{{"DISCNUMBER", "2"}, {"MEDIA"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Media; got != "CD" {
		t.Fatalf("media = %q, want CD", got)
	}
	bonus := itemPIDByTitle(t, ctx, lib, "Song 3")
	if err := lib.EditFields(ctx, bonus, map[string]string{"media": "DVD"}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if got := rawTag(t, ctx, paths[2], "MEDIA"); !slices.Equal(got, []string{"DVD"}) {
		t.Errorf("the file holds the medium %q, want DVD", got)
	}
	verifyClean(t, ctx, lib)
	db2 := filepath.Join(t.TempDir(), "catalog.db")
	again := openManaged(t, ctx, db2, root)
	scanLib(t, ctx, again)
	if got := editionInfo(t, ctx, again, db2, read.EntityAlbum, "album").Media; got != "CD; DVD" {
		t.Errorf("a new catalog reads media %q, want CD; DVD", got)
	}
	items, err := again.Query(ctx, query.New(query.EntityItems).Where("media", query.OpIs, "DVD").Build(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "Song 3" || items[0].Media != "DVD" {
		t.Errorf("media is DVD finds %d items, want the bonus track", len(items))
	}
}

// TestAGroupsOriginalDateReachesItsFiles: a remaster keeps both dates, and one set by hand goes
// into every file and stays through a scan.
func TestAGroupsOriginalDateReachesItsFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"DATE", "2011-09-26"}, {"ORIGINALDATE", "1973"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	group := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group")
	album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album")
	if group.OriginalDate != "1973" || album.OriginalDate != "1973" || album.Year != 2011 {
		t.Fatalf("group %q, album %q of %d, want 1973 beside 2011", group.OriginalDate, album.OriginalDate, album.Year)
	}
	set := func(date string) {
		t.Helper()
		if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group.PID, map[string]string{"original_date": date},
			waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
			t.Fatalf("edit to %q: %v", date, err)
		}
	}
	check := func(what, date string) {
		t.Helper()
		for _, p := range paths {
			if tags := fileTags(t, ctx, p); tags.OriginalDate != date || tags.Year != 2011 {
				t.Errorf("%s: %s reads original date %q and year %d, want %q and 2011", what, filepath.Base(p), tags.OriginalDate, tags.Year, date)
			}
		}
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
			t.Fatal(err)
		}
		if got := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group").OriginalDate; got != date {
			t.Errorf("%s: the group's date = %q after a forced scan, want %q", what, got, date)
		}
		verifyClean(t, ctx, lib)
	}
	set("1973-03-01")
	check("set", "1973-03-01")
	set("")
	check("cleared", "")
}

// TestAnOriginalDateMovesTheYearItGives: for a file with no other date.
func TestAnOriginalDateMovesTheYearItGives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	editionSongs(t, ctx, root, [][]string{{"ORIGINALDATE", "1974"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	group := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group")
	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group.PID, map[string]string{"original_date": "1973-03-01"},
		waxbin.EntityEditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	years := func() []int {
		t.Helper()
		items, err := lib.Query(ctx, query.New(query.EntityItems).OrderBy("title", false).Build(), "")
		if err != nil {
			t.Fatal(err)
		}
		var out []int
		for _, it := range items {
			out = append(out, it.Year)
		}
		return append(out, editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Year)
	}
	after := years()
	verifyClean(t, ctx, lib)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if again := years(); !slices.Equal(after, []int{1973, 1973, 1973, 1973}) || !slices.Equal(again, after) {
		t.Errorf("the years = %v after the write and %v after a forced scan, want 1973 in both", after, again)
	}
}

// TestAnID3v23FileKeepsTheYearOfAnOriginalDate: that tag has room for no more, which the edit
// says, and the group keeps the date it was given.
func TestAnID3v23FileKeepsTheYearOfAnOriginalDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	path := filepath.Join(root, "a.mp3")
	writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "One", Artist: "Pink Floyd", Album: "Dark Side", Year: 2011}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	group := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group")
	_, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group.PID, map[string]string{"original_date": "1973-03-01"},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true})
	var wb *waxbin.WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 1 || wb.Failures[0].Key != "ORIGINALDATE" || !wb.Failures[0].Lost {
		t.Fatalf("edit = %v, want the date reported as stored in part", err)
	}
	for _, force := range []bool{false, true} {
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: force}); err != nil {
			t.Fatal(err)
		}
		if got := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group").OriginalDate; got != "1973-03-01" {
			t.Errorf("the group's date = %q after a scan (force %v), want the one it was given", got, force)
		}
	}
	if got := catalogScalar[string](t, ctx, db, "SELECT original_date FROM track"); got != "1973" {
		t.Errorf("the track keeps %q, want the year its file holds", got)
	}
	verifyClean(t, ctx, lib)
}

// TestADateAFileCannotHoldIsNotOwedAfterOtherWrites: the file goes on saying it lost the date
// through writes of its other tags, until it holds the date after all or is given one it has room for.
func TestADateAFileCannotHoldIsNotOwedAfterOtherWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	path := filepath.Join(root, "a.mp3")
	writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "One", Artist: "Pink Floyd", Album: "Dark Side", Year: 2011}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "One")
	date := func(value string, write bool) {
		t.Helper()
		group := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group")
		_, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group.PID, map[string]string{"original_date": value},
			waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: write})
		var wb *waxbin.WriteBackError
		if err != nil && !errors.As(err, &wb) {
			t.Fatal(err)
		}
	}
	want := func(when string, lost ...string) {
		t.Helper()
		ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteLost})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range ds {
			got = append(got, d.TagKey)
		}
		if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 || !slices.Equal(got, lost) {
			t.Errorf("%s: the file owes %v and lost %v, want nothing owed and %v lost", when, owed, got, lost)
		}
	}
	date("1973-03-01", true)
	want("the date written", "ORIGINALDATE")
	for _, e := range []map[string]string{{"title": "Uno"}, {"artist": "Pink"}, {"genre": "Rock"}} {
		if err := lib.EditFields(ctx, pid, e, waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		want(fmt.Sprint("then ", e), "ORIGINALDATE")
	}
	date("1973", true)
	want("a year written")
	date("1973-03-01", true)
	want("the date written again", "ORIGINALDATE")
	date("", false)
	want("the date taken back in the catalog")
	date("1973-03-01", true)
	want("the date written once more", "ORIGINALDATE")
	writeFile(t, path, id3v24(testaudio.DefaultAudio()))
	tagFile(t, ctx, path, [][]string{{"TITLE", "Uno"}, {"ARTIST", "Pink"}, {"ALBUM", "Dark Side"}, {"GENRE", "Rock"}, {"ORIGINALDATE", "1973-03-01"}})
	scanLib(t, ctx, lib)
	want("saved as ID3v2.4 by another program")
	verifyClean(t, ctx, lib)
}

// TestACopyKeepsWhatItsOwnTagLost: of two copies of one MP3 the track's file holds the whole date,
// and the copy's older tag the year alone.
func TestACopyKeepsWhatItsOwnTagLost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	tags := [][]string{{"TITLE", "One"}, {"ARTIST", "Pink Floyd"}, {"ALBUM", "Dark Side"}}
	for name, data := range map[string][]byte{"a.mp3": id3v24(testaudio.DefaultAudio()), "b.mp3": testaudio.DefaultAudio()} {
		writeFile(t, filepath.Join(root, name), data)
		tagFile(t, ctx, filepath.Join(root, name), tags)
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	if role := catalogScalar[string](t, ctx, db, "SELECT jf.role FROM item_file jf JOIN file f ON f.id = jf.file_id WHERE f.display_path LIKE '%b.mp3'"); role != "alternate" {
		t.Fatalf("b.mp3 is the track's %s, want a copy", role)
	}
	group := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group")
	var wb *waxbin.WriteBackError
	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group.PID, map[string]string{"original_date": "1973-03-01"},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); !errors.As(err, &wb) {
		t.Fatalf("edit = %v, want the date reported as stored in part", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "One")
	if err := lib.EditFields(ctx, pid, map[string]string{"genre": "Rock"}, waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	// Another song of the album settles what its files owe.
	writeFile(t, filepath.Join(root, "c.mp3"), testaudio.BuildMP3WithAudio("Two", "Pink Floyd", "Dark Side", 2, testaudio.AudioWithSeed(2)))
	scanLib(t, ctx, lib)
	ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteLost})
	if err != nil || len(ds) != 1 || filepath.Base(ds[0].DisplayPath) != "b.mp3" || ds[0].TagKey != "ORIGINALDATE" {
		t.Errorf("lost = %+v (%v), want the date on the copy alone", ds, err)
	}
	if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
		t.Errorf("the files owe %v, want nothing", owed)
	}
}

// TestALostDateHidesNoOtherEdit: a title given and locked is owed once another program changes it
// in the file, whatever the file could not hold since.
func TestALostDateHidesNoOtherEdit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	path := filepath.Join(root, "a.mp3")
	writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "One", Artist: "Pink Floyd", Album: "Dark Side", Year: 2011}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "One")
	if err := lib.EditFields(ctx, pid, map[string]string{"title": "Uno"}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	group := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group")
	var wb *waxbin.WriteBackError
	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group.PID, map[string]string{"original_date": "1973-03-01"},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); !errors.As(err, &wb) {
		t.Fatalf("edit = %v, want the date reported as stored in part", err)
	}
	tagFile(t, ctx, path, [][]string{{"TITLE", "Another"}})
	scanLib(t, ctx, lib)
	if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"title"}) {
		t.Errorf("the file owes %v, want the title", got)
	}
}

// TestAClearedYearStaysClear: Mp3tag writes a release time beside the year.
func TestAClearedYearStaysClear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	editionSongs(t, ctx, root, [][]string{{"DATE", "2011"}, {"RELEASEDATE", "2011-09-26"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	for _, title := range []string{"Song 1", "Song 2", "Song 3"} {
		if err := lib.EditFields(ctx, itemPIDByTitle(t, ctx, lib, title), map[string]string{"year": ""},
			waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM track WHERE year IS NOT NULL"); n != 0 {
		t.Errorf("%d of 3 tracks have the cleared year back", n)
	}
}

// TestTheOriginalDateFieldsStandInTheYear: an item of a group with no date sorts and compares by
// its own year.
func TestTheOriginalDateFieldsStandInTheYear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	for i, s := range []struct {
		album string
		tags  [][]string
	}{
		{"Remaster", [][]string{{"DATE", "2011"}, {"ORIGINALDATE", "1973-03-01"}}},
		{"Plain", [][]string{{"DATE", "1973"}}},
		{"Late", [][]string{{"DATE", "1975"}}},
		{"Month", [][]string{{"DATE", "1980"}, {"ORIGINALDATE", "1973-02"}}},
		{"Undated", nil},
	} {
		path := filepath.Join(root, s.album, "1.mp3")
		writeFile(t, path, id3v24(testaudio.AudioWithSeed(byte(i))))
		tagFile(t, ctx, path, append([][]string{{"TITLE", s.album}, {"ARTIST", "A"}, {"ALBUM", s.album}}, s.tags...))
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	titles := func(q query.Query) []string {
		t.Helper()
		items, err := lib.Query(ctx, q, "")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, it := range items {
			out = append(out, it.Title)
		}
		return out
	}
	items := func() *query.Builder { return query.New(query.EntityItems) }
	for _, c := range []struct {
		name string
		q    query.Query
		want []string
	}{
		{"sorted", items().OrderBy("original_date", false).Build(), []string{"Undated", "Plain", "Month", "Remaster", "Late"}},
		{"a year", items().Where("original_year", query.OpIs, 1973).OrderBy("title", false).Build(), []string{"Month", "Plain", "Remaster"}},
		{"a range", items().WhereRange("original_year", query.OpInRange, 1974, 1980).Build(), []string{"Late"}},
		{"a day", items().Where("original_date", query.OpIs, "1973-03-01").Build(), []string{"Remaster"}},
		{"missing", items().WherePresence("original_year", query.OpIsMissing).Build(), []string{"Undated"}},
	} {
		if got := titles(c.q); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestAReleaseIDPutBackInTheFilesGivesThemTheirSay: another program retags two of the files of an
// album locked to its release as another one, and the person puts the id back in them. They name
// the album's release again, so what else that program wrote counts.
func TestAReleaseIDPutBackInTheFilesGivesThemTheirSay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", alphaMBID}, {"LABEL", "Harvest"}, {"DATE", "2011"}, {"ORIGINALDATE", "1973"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album")
	if err := lib.LockEntity(ctx, model.MergeAlbum, album.PID, waxbin.LockOptions{}, "mbid"); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths[1:] {
		tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", betaMBID}, {"LABEL", "Capitol"}, {"ORIGINALDATE", "2003"}})
	}
	scanLib(t, ctx, lib)
	check := func(what, label, date string) {
		t.Helper()
		if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album"); got.Label != label || got.OriginalDate != date {
			t.Errorf("%s: label %q, original date %q, want %q and %q", what, got.Label, got.OriginalDate, label, date)
		}
		verifyClean(t, ctx, lib)
	}
	check("retagged", "Harvest", "1973")
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album.PID, map[string]string{"mbid": alphaMBID},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, Force: model.ForceAll, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	check("the id put back", "Capitol", "2003")
}

// TestAFoundDateStaysBesideAWrittenOriginalDate: enrichment gives an undated song its release's
// date, and the group's original date is then written into the file, which has no other. The song's
// goes on being the release's.
func TestAFoundDateStaysBesideAWrittenOriginalDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	editionSongs(t, ctx, root, nil)
	fields := &enrich.Mock{ProviderName: "discogs", Caps: enrich.CapFields,
		EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
			if req.Type == enrich.TargetRelease {
				return &enrich.Candidate{Fields: map[string]string{"year": "2011-09-26"}}, nil
			}
			return nil, nil
		}}
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		EnrichmentProviders: []enrich.Provider{fields}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	if _, err := lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
		t.Fatal(err)
	}
	years := func(what string) {
		t.Helper()
		album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album")
		if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM track WHERE date = '2011-09-26'"); n != 3 || album.Year != 2011 {
			t.Errorf("%s: %d of 3 songs and the album at %d, want 2011-09-26 and its year", what, n, album.Year)
		}
		verifyClean(t, ctx, lib)
	}
	years("enriched")
	group := editionInfo(t, ctx, lib, db, read.EntityReleaseGroup, "release_group")
	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group.PID, map[string]string{"original_date": "1973-03-01"},
		waxbin.EntityEditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	years("the date written")
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	years("read again")
}

// TestAnAlbumFormSavedFollowsALaterRetag: a host saves the whole form of an album to change its
// sort, writing back. Everything else on it goes on being the files'.
func TestAnAlbumFormSavedFollowsALaterRetag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvset"}, {"CATALOGNUMBER", "SHVL 804", "11163"}, {"MEDIA", "CD"}, {"RELEASECOUNTRY", "GB"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album")
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album.PID, map[string]string{"sort": "Dark Side, The", "label": album.Label,
		"catalog_number": album.CatalogNumber, "media": album.Media, "country": album.Country, "barcode": album.Barcode},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		tagFile(t, ctx, p, [][]string{{"LABEL", "Harvest"}, {"CATALOGNUMBER", "SHVL 804"}, {"MEDIA", "SACD"}, {"RELEASECOUNTRY", "US"}, {"BARCODE", "077774600125"}})
	}
	scanLib(t, ctx, lib)
	got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album")
	if got.Label != "Harvest" || got.CatalogNumber != "SHVL 804" || got.Media != "SACD" || got.Country != "US" || got.Barcode != "077774600125" || got.SortKey == album.SortKey {
		t.Errorf("the album reads %q, %q, %q, %q, %q, sorted %q, want what the files say now under the sort it was given",
			got.Label, got.CatalogNumber, got.Media, got.Country, got.Barcode, got.SortKey)
	}
	verifyClean(t, ctx, lib)
}

// songLabels lists what the files at paths state under LABEL.
func songLabels(t *testing.T, ctx context.Context, paths []string) []string {
	t.Helper()
	var out []string
	for _, p := range paths {
		out = append(out, strings.Join(rawTag(t, ctx, p, "LABEL"), "; "))
	}
	return out
}

// TestASongsOwnLabelReachesItsFileAlone: two singles of two labels in one folder, one put right by
// hand. Neither the other single nor an edit of the album's label touches what the song says.
func TestASongsOwnLabelReachesItsFileAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest"}, {"CATALOGNUMBER", "SHVL 804"}, {"BARCODE", "077774600125"}, {"RELEASECOUNTRY", "GB"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID
	var songs []model.PID
	for i := range paths {
		songs = append(songs, itemPIDByTitle(t, ctx, lib, "Song "+strconv.Itoa(i+1)))
	}
	own := map[string]string{"label": "Capitol; EMI", "catalog_number": "SMAS-11163", "barcode": "0094638241621", "country": "us"}
	if err := lib.EditFields(ctx, songs[1], own, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if got := rawTag(t, ctx, paths[1], "LABEL"); !slices.Equal(got, []string{"Capitol", "EMI"}) {
		t.Errorf("the song's file holds the labels %q, want one value each", got)
	}
	check := func(when, others string) {
		t.Helper()
		for i, p := range paths {
			want := []string{others, "SHVL 804", "077774600125", "GB"}
			if i == 1 {
				want = []string{"Capitol; EMI", "SMAS-11163", "0094638241621", "US"}
			}
			var tags []string
			for _, key := range []string{"LABEL", "CATALOGNUMBER", "BARCODE", "RELEASECOUNTRY"} {
				tags = append(tags, strings.Join(rawTag(t, ctx, p, key), "; "))
			}
			it, err := lib.Get(ctx, songs[i])
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(tags, want) {
				t.Errorf("%s: %s states %q, want %q", when, filepath.Base(p), tags, want)
			}
			if got := []string{it.Label, it.CatalogNumber, it.Barcode, it.Country}; !slices.Equal(got, want) {
				t.Errorf("%s: song %d reads %q, want %q", when, i+1, got, want)
			}
			if owed := owedOn(t, ctx, lib, songs[i]); len(owed) > 0 {
				t.Errorf("%s: song %d owes %v, want nothing", when, i+1, owed)
			}
		}
		verifyClean(t, ctx, lib)
	}
	check("after the song's edit", "Harvest")
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	check("after a forced scan", "Harvest")
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": "Parlophone"}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatalf("album edit: %v", err)
	}
	check("after the album's edit", "Parlophone")
	// Given the album's value, the song goes with the album again.
	if err := lib.EditFields(ctx, songs[1], map[string]string{"label": "Parlophone"}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": "Apple"}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got := songLabels(t, ctx, paths); !slices.Equal(got, []string{"Apple", "Apple", "Apple"}) {
		t.Errorf("the files state the labels %q, want the album's in each", got)
	}
	verifyClean(t, ctx, lib)
}

// TestAnAlbumLabelledSongBySongStaysOne: every song is given one label in the item editor, locked as
// the command line does or not, where the album had its files' or one an edit gave it, held there or not.
// An edit of the album's label then reaches every file.
func TestAnAlbumLabelledSongBySongStaysOne(t *testing.T) {
	t.Parallel()
	for i := range 12 {
		lock := []model.LockChange{model.LockOn, model.LockUnchanged}[i%2]
		writeBack, album := i/2%2 == 0, []string{"its files'", "given", "held"}[i/4]
		{
			t.Run(fmt.Sprintf("%s label, %s songs, written %v", album, lock, writeBack), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
				paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest"}})
				lib := openManaged(t, ctx, db, root)
				scanLib(t, ctx, lib)
				if album != "its files'" {
					if _, err := lib.EditEntity(ctx, model.MergeAlbum, editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID, map[string]string{"label": "EMI"},
						waxbin.EntityEditOptions{WriteBack: writeBack, Lock: map[string]model.LockChange{"held": model.LockOn}[album]}); err != nil {
						t.Fatal(err)
					}
				}
				for i := range paths {
					if err := lib.EditFields(ctx, itemPIDByTitle(t, ctx, lib, "Song "+strconv.Itoa(i+1)), map[string]string{"label": "Capitol"},
						waxbin.EditOptions{Lock: lock, WriteBack: writeBack}); err != nil {
						t.Fatal(err)
					}
				}
				says := map[bool]string{true: "EMI", false: "Capitol"}[album == "held"]
				if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != says {
					t.Errorf("the album's label = %q, want %s", got, says)
				}
				verifyClean(t, ctx, lib)
				// A write of another value does not bring back what the files say of this one.
				if _, err := lib.EditEntity(ctx, model.MergeAlbum, editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID,
					map[string]string{"catalog_number": "ST 1"}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
					t.Fatal(err)
				}
				if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != says {
					t.Errorf("the album's label = %q after a catalog number, want %s", got, says)
				}
				for _, label := range []string{"Parlophone", ""} {
					if _, err := lib.EditEntity(ctx, model.MergeAlbum, editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID,
						map[string]string{"label": label}, waxbin.EntityEditOptions{WriteBack: true, Force: model.ForceAll}); err != nil {
						t.Fatal(err)
					}
					if got := songLabels(t, ctx, paths); !slices.Equal(got, []string{label, label, label}) {
						t.Errorf("the files state the labels %q, want %q in each", got, label)
					}
					if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != label {
						t.Errorf("the album's label = %q, want %q", got, label)
					}
					for i := range paths {
						if owed := owedOn(t, ctx, lib, itemPIDByTitle(t, ctx, lib, "Song "+strconv.Itoa(i+1))); len(owed) > 0 {
							t.Errorf("song %d owes %v, want nothing", i+1, owed)
						}
					}
				}
				verifyClean(t, ctx, lib)
			})
		}
	}
}

// TestASongSpeaksForItselfUntilItsFileIsRetagged: a label of its own, none included, is left alone by
// an edit of the album's and comes from the file again once another program writes one.
func TestASongSpeaksForItselfUntilItsFileIsRetagged(t *testing.T) {
	t.Parallel()
	for _, own := range []string{"Capitol", ""} {
		t.Run("label "+strconv.Quote(own), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest"}})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID
			song := itemPIDByTitle(t, ctx, lib, "Song 2")
			edit := func(label string) {
				t.Helper()
				if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": label}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
					t.Fatal(err)
				}
			}
			// Edited in the catalog alone, the song's label outlasts a write of another value.
			if err := lib.EditFields(ctx, song, map[string]string{"label": own}, waxbin.EditOptions{}); err != nil {
				t.Fatal(err)
			}
			edit("Parlophone")
			if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"catalog_number": "SHVL 804"}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			if it, err := lib.Get(ctx, song); err != nil || it.Label != own {
				t.Errorf("the song's label = %q (%v) after the album's edits, want %q", it.Label, err, own)
			}
			if got := owedOn(t, ctx, lib, song); !slices.Equal(got, []string{"label"}) {
				t.Errorf("the song's file owes %v, want its own label", got)
			}
			if err := lib.EditFields(ctx, song, map[string]string{"label": own}, waxbin.EditOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			if got := songLabels(t, ctx, paths); !slices.Equal(got, []string{"Parlophone", own, "Parlophone"}) {
				t.Errorf("the files state the labels %q, want the song's own in its file", got)
			}
			tagFile(t, ctx, paths[1], [][]string{{"LABEL", "Parlophone"}})
			scanLib(t, ctx, lib)
			edit("Apple")
			if got := songLabels(t, ctx, paths); !slices.Equal(got, []string{"Apple", "Apple", "Apple"}) {
				t.Errorf("the files state the labels %q after the retag, want the album's in each", got)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestAPassLeavesASongsOwnLabelAlone: the pass finds a label for the album and writes it in the files. A
// song given another, or none, or held to the one it has keeps that, through another pass and another
// release of the album's.
func TestAPassLeavesASongsOwnLabelAlone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		label     string
		lock      model.LockChange
		writeBack bool
	}{
		"another": {"Capitol", model.LockUnchanged, true}, "none": {"", model.LockUnchanged, true}, "the same, held": {"Harvest", model.LockOn, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
			lib := openWithReleases(t, ctx, db, root, twoPressings)
			enrichAll(t, ctx, lib)
			wantTags(t, ctx, "after the pass", "Harvest|SHVL 804||GB|", paths...)
			song := itemPIDByTitle(t, ctx, lib, "Song 2")
			if err := lib.EditFields(ctx, song, map[string]string{"label": c.label}, waxbin.EditOptions{WriteBack: c.writeBack, Lock: c.lock}); err != nil {
				t.Fatal(err)
			}
			if res := enrichAll(t, ctx, lib); res.Result.TagsWritten != 0 {
				t.Errorf("the pass after the edit wrote %d files, want none", res.Result.TagsWritten)
			}
			wantTags(t, ctx, "after the song's edit", c.label+"|SHVL 804||GB|", paths[1])
			setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), secondRelease, true)
			wantTags(t, ctx, "after another id", c.label+"||||", paths[1])
			wantTags(t, ctx, "after another id", "||||", paths[0], paths[2])
			if owed := owedOn(t, ctx, lib, song); len(owed) > 0 {
				t.Errorf("the song's file owes %v, want nothing", owed)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestASongsLabelPaysWhatItsFileWasToGiveUp: the album's release was taken back and its label is still
// in the files. A label of the song's own, or one its album is given that the song says already, takes
// its place.
func TestASongsLabelPaysWhatItsFileWasToGiveUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	enrichAll(t, ctx, lib)
	setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), secondRelease, false)
	own, said := itemPIDByTitle(t, ctx, lib, "Song 2"), itemPIDByTitle(t, ctx, lib, "Song 3")
	for song, writeBack := range map[model.PID]bool{own: true, said: false} {
		if err := lib.EditFields(ctx, song, map[string]string{"label": map[bool]string{true: "Capitol", false: "EMI"}[writeBack]}, waxbin.EditOptions{WriteBack: writeBack}); err != nil {
			t.Fatal(err)
		}
	}
	if owed := owedOn(t, ctx, lib, own); slices.Contains(owed, "album.label") {
		t.Errorf("the song's file owes %v, want no label of the album's", owed)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, onlyAlbum(t, ctx, db), map[string]string{"label": "EMI"}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got := songLabels(t, ctx, paths); !slices.Equal(got, []string{"EMI", "Capitol", "EMI"}) {
		t.Errorf("the files state the labels %q", got)
	}
	if owed := owedOn(t, ctx, lib, said); slices.Contains(owed, "label") || slices.Contains(owed, "album.label") {
		t.Errorf("the song that said the album's label owes %v, want neither label", owed)
	}
	verifyClean(t, ctx, lib)
}

// songForm is a track's edition as a host's song editor shows it, to be sent back whole.
func songForm(t *testing.T, ctx context.Context, lib *waxbin.Library, song model.PID, changed ...string) map[string]string {
	t.Helper()
	it, err := lib.Get(ctx, song)
	if err != nil {
		t.Fatal(err)
	}
	form := map[string]string{"label": it.Label, "catalog_number": it.CatalogNumber, "barcode": it.Barcode, "country": it.Country, "genre": it.Genre, "isrc": it.ISRC}
	for i := 0; i < len(changed); i += 2 {
		form[changed[i]] = changed[i+1]
	}
	return form
}

// TestASongsFormSaysNothingOfWhatItLeaves: a host sends every field of a song's form back with one
// changed. What came back as it was is no word of the song's own: a label an edit gave the album stays and is
// owed still, and what a pass wrote by a wrong release goes with it.
func TestASongsFormSaysNothingOfWhatItLeaves(t *testing.T) {
	t.Parallel()
	for _, writeBack := range []bool{false, true} {
		t.Run("over an album's label, written "+strconv.FormatBool(writeBack), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest"}})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID
			if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": "EMI"}, waxbin.EntityEditOptions{}); err != nil {
				t.Fatal(err)
			}
			for i := range paths {
				song := itemPIDByTitle(t, ctx, lib, "Song "+strconv.Itoa(i+1))
				if err := lib.EditFields(ctx, song, songForm(t, ctx, lib, song, "genre", "Rock"), waxbin.EditOptions{WriteBack: writeBack}); err != nil {
					t.Fatal(err)
				}
				if got := owesAny(t, ctx, lib, song, "label", "album.label"); !slices.Equal(got, []string{"album.label"}) {
					t.Errorf("song %d owes %v, want the album's label", i+1, got)
				}
			}
			if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != "EMI" {
				t.Errorf("the album's label = %q, want the one it was given", got)
			}
			verifyClean(t, ctx, lib)
		})
	}
	t.Run("over a wrong release's", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
		paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
		lib := openWithReleases(t, ctx, db, root, twoPressings)
		enrichAll(t, ctx, lib)
		song := itemPIDByTitle(t, ctx, lib, "Song 2")
		if err := lib.EditFields(ctx, song, songForm(t, ctx, lib, song, "genre", "Rock"), waxbin.EditOptions{WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), secondRelease, true)
		wantTags(t, ctx, "after another id", "||||", paths...)
		if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != "" {
			t.Errorf("the album's label = %q, want the wrong release's gone", got)
		}
		verifyClean(t, ctx, lib)
	})
}

// TestAFormSentBackOverWhatAFileStates: a file tagged from Discogs states a country and a barcode that are
// none by the rules an edit goes by. Sent back as they stand, by the song's form or the album's, they
// refuse nothing and stay in the files. Another such value is refused as before.
func TestAFormSentBackOverWhatAFileStates(t *testing.T) {
	t.Parallel()
	for _, country := range []string{"Europe", "UK"} {
		t.Run(country, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"RELEASECOUNTRY", country}, {"BARCODE", "none"}, {"ISRC", "unknown"}})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			song := itemPIDByTitle(t, ctx, lib, "Song 2")
			if err := lib.EditFields(ctx, song, songForm(t, ctx, lib, song, "genre", "Rock"), waxbin.EditOptions{WriteBack: true}); err != nil {
				t.Fatalf("the song's form: %v", err)
			}
			if got := rawTag(t, ctx, paths[1], "RELEASECOUNTRY"); !slices.Equal(got, []string{country}) {
				t.Errorf("the song's file states the country %q once its form was saved, want it as it was", got)
			}
			album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album")
			if _, err := lib.EditEntity(ctx, model.MergeAlbum, album.PID, map[string]string{"country": album.Country, "barcode": album.Barcode, "label": "EMI"},
				waxbin.EntityEditOptions{WriteBack: true}); err != nil {
				t.Fatalf("the album's form: %v", err)
			}
			for _, p := range paths {
				if c, b, i := rawTag(t, ctx, p, "RELEASECOUNTRY"), rawTag(t, ctx, p, "BARCODE"), rawTag(t, ctx, p, "ISRC"); !slices.Equal(c, []string{country}) ||
					!slices.Equal(b, []string{"none"}) || !slices.Equal(i, []string{"unknown"}) {
					t.Errorf("%s states the country %q, the barcode %q and the ISRC %q, want them as they were", filepath.Base(p), c, b, i)
				}
			}
			if got := owedOn(t, ctx, lib, song); len(got) != 0 {
				t.Errorf("the song owes %v, want nothing", got)
			}
			if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album"); got.Country != country || got.Barcode != "none" {
				t.Errorf("the album has the country %q and the barcode %q, want its files'", got.Country, got.Barcode)
			}
			for _, bad := range []map[string]string{{"country": "Atlantis"}, {"barcode": "12"}, {"isrc": "x"}} {
				if err := lib.EditFields(ctx, song, bad, waxbin.EditOptions{}); !waxerr.Is(err, waxerr.CodeInvalid) {
					t.Errorf("%v: err = %v, want it refused", bad, err)
				}
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestALockOnASongsLabelKeepsIt: a person locks the label a song has, by the lock alone or an edit, once
// its file owes the album's or is to give the value up. Paying what the file owes leaves it there.
func TestALockOnASongsLabelKeepsIt(t *testing.T) {
	t.Parallel()
	lockIt := map[string]func(ctx context.Context, lib *waxbin.Library, song model.PID) error{
		"locked": func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			return lib.Lock(ctx, song, waxbin.LockOptions{}, "label")
		},
		"edited": func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			return lib.EditFields(ctx, song, map[string]string{"label": "Harvest"}, waxbin.EditOptions{Lock: model.LockOn})
		},
	}
	for how, lock := range lockIt {
		for _, owes := range []string{"the album's", "a strip"} {
			t.Run(how+" owing "+owes, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
				paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
				lib := openWithReleases(t, ctx, db, root, twoPressings)
				enrichAll(t, ctx, lib)
				album := onlyAlbum(t, ctx, db)
				if owes == "a strip" {
					setAlbumID(t, ctx, lib, album, secondRelease, false)
				} else if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": "EMI"}, waxbin.EntityEditOptions{}); err != nil {
					t.Fatal(err)
				}
				song := itemPIDByTitle(t, ctx, lib, "Song 2")
				if err := lock(ctx, lib, song); err != nil {
					t.Fatal(err)
				}
				if got := owesAny(t, ctx, lib, song, "album.label", "label"); len(got) != 0 {
					t.Errorf("the song owes %v, want nothing of a label", got)
				}
				payAll(t, ctx, lib, song)
				if got := rawTag(t, ctx, paths[1], "LABEL"); !slices.Equal(got, []string{"Harvest"}) {
					t.Errorf("the file states the label %q once paid, want the one held", got)
				}
				verifyClean(t, ctx, lib)
				if owes == "a strip" {
					return
				}
				// Let go, the song goes with its album again.
				if err := lib.Unlock(ctx, song, "label"); err != nil {
					t.Fatal(err)
				}
				if got := owesAny(t, ctx, lib, song, "album.label", "label"); !slices.Equal(got, []string{"album.label"}) {
					t.Errorf("the song unlocked owes %v, want the album's label", got)
				}
			})
		}
	}
}

// TestAGuestsLockedLabelStaysThroughAnAlbumEdit: a song of another title was put on the album, and its
// label is locked at what the album says. An edit of the album's does not go into its file, nor let go of it.
func TestAGuestsLockedLabelStaysThroughAnAlbumEdit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Reprise"}})
	tagFile(t, ctx, paths[2], [][]string{{"ALBUM", "Another"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	own, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "Song 1"))
	if err != nil {
		t.Fatal(err)
	}
	guest := itemPIDByTitle(t, ctx, lib, "Song 3")
	if err := lib.EditFields(ctx, guest, nil, waxbin.EditOptions{Album: model.AlbumTarget{On: own.AlbumPID}}); err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, guest, map[string]string{"label": "Reprise"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, own.AlbumPID, map[string]string{"label": "Warner"}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got := songLabels(t, ctx, paths); !slices.Equal(got, []string{"Warner", "Warner", "Reprise"}) {
		t.Errorf("the files state the labels %q, want the guest's left", got)
	}
	rows, err := lib.Provenance(ctx, guest)
	if err != nil || !slices.ContainsFunc(rows, func(r model.FieldProvenance) bool { return r.Field == "label" && r.Locked }) {
		t.Errorf("the guest's rows = %+v (%v), want its label locked still", rows, err)
	}
	verifyClean(t, ctx, lib)
}

// TestLocksOnEverySongLeaveTheAlbumItsLabel: an album was given a label in the catalog, and then every song's
// own is locked, by the lock alone or a form sent back with one. Nobody gave the songs a label, so the album
// keeps the one it was given.
func TestLocksOnEverySongLeaveTheAlbumItsLabel(t *testing.T) {
	t.Parallel()
	for name, lock := range map[string]func(context.Context, *testing.T, *waxbin.Library, model.PID) error{
		"the lock": func(ctx context.Context, _ *testing.T, lib *waxbin.Library, song model.PID) error {
			return lib.Lock(ctx, song, waxbin.LockOptions{}, "label")
		},
		"a form": func(ctx context.Context, t *testing.T, lib *waxbin.Library, song model.PID) error {
			return lib.EditFields(ctx, song, songForm(t, ctx, lib, song, "genre", "Rock"), waxbin.EditOptions{Lock: model.LockOn})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest"}})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID
			if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": "EMI"}, waxbin.EntityEditOptions{Lock: model.LockOff}); err != nil {
				t.Fatal(err)
			}
			for i := range paths {
				song := itemPIDByTitle(t, ctx, lib, "Song "+strconv.Itoa(i+1))
				if err := lock(ctx, t, lib, song); err != nil {
					t.Fatal(err)
				}
				if it, err := lib.Get(ctx, song); err != nil || it.Label != "Harvest" {
					t.Errorf("song %d has the label %q (%v), want the one held", i+1, it.Label, err)
				}
				rows, err := lib.Provenance(ctx, song)
				if err != nil || !slices.ContainsFunc(rows, func(r model.FieldProvenance) bool {
					return r.Field == "label" && r.Locked && r.LockSource == model.SourceUser
				}) {
					t.Errorf("song %d has the rows %+v (%v), want its label locked", i+1, rows, err)
				}
			}
			if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != "EMI" {
				t.Errorf("the album's label = %q, want the one it was given", got)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestAClearedAlbumLabelLeavesTheSongsLocks: an album's label is let go of in the catalog and falls back to
// what its files say. A song locked at that stays locked. With a write-back the label comes out of the
// files, that song's too.
func TestAClearedAlbumLabelLeavesTheSongsLocks(t *testing.T) {
	t.Parallel()
	for _, writeBack := range []bool{false, true} {
		t.Run("written "+strconv.FormatBool(writeBack), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest"}})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID
			edit := func(label string, lock model.LockChange, writeBack bool) {
				t.Helper()
				if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": label}, waxbin.EntityEditOptions{Lock: lock, Force: model.ForceAll, WriteBack: writeBack}); err != nil {
					t.Fatal(err)
				}
			}
			edit("Harvest", model.LockOn, false)
			song := itemPIDByTitle(t, ctx, lib, "Song 1")
			if err := lib.Lock(ctx, song, waxbin.LockOptions{}, "label"); err != nil {
				t.Fatal(err)
			}
			edit("", model.LockOff, writeBack)
			want := map[bool]string{false: "Harvest"}[writeBack]
			if got := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").Label; got != want {
				t.Errorf("the album's label = %q, want %q", got, want)
			}
			if got := songLabels(t, ctx, paths); !slices.Equal(got, []string{want, want, want}) {
				t.Errorf("the files state the labels %q, want %q in each", got, want)
			}
			rows, err := lib.Provenance(ctx, song)
			if locked := slices.ContainsFunc(rows, func(r model.FieldProvenance) bool { return r.Field == "label" && r.Locked }); err != nil || locked == writeBack {
				t.Errorf("the song's rows = %+v (%v), want its label locked %v", rows, err, !writeBack)
			}
			if got := owedOn(t, ctx, lib, song); len(got) != 0 {
				t.Errorf("the song owes %v, want nothing", got)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestASongTakenAlongToWhatTheFilesSayOwesIt: an album and one of its songs are labelled alike in the catalog,
// the song's locked, and then the album is given the label its files have all along. The song goes along, and
// its file, which the catalog had otherwise, is asked for that label until it is known to have it.
func TestASongTakenAlongToWhatTheFilesSayOwesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvest"}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	album := editionInfo(t, ctx, lib, db, read.EntityAlbum, "album").PID
	give := func(label string) {
		t.Helper()
		if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"label": label}, waxbin.EntityEditOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	give("EMI")
	song := itemPIDByTitle(t, ctx, lib, "Song 1")
	if err := lib.EditFields(ctx, song, map[string]string{"label": "EMI"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	give("Harvest")
	if got := owedOn(t, ctx, lib, song); !slices.Equal(got, []string{"album.label"}) {
		t.Errorf("the song owes %v, want the album's label", got)
	}
	payAll(t, ctx, lib, song)
	it, err := lib.Get(ctx, song)
	if got := songLabels(t, ctx, paths); err != nil || it.Label != "Harvest" || !slices.Equal(got, []string{"Harvest", "Harvest", "Harvest"}) {
		t.Errorf("the song has the label %q (%v) and the files %q, want Harvest in all", it.Label, err, got)
	}
	if got := owedOn(t, ctx, lib, song); len(got) != 0 {
		t.Errorf("the song owes %v once paid, want nothing", got)
	}
	verifyClean(t, ctx, lib)
}

// TestAMalformedValueIsNamed: an edit with several things wrong says the same one each time, and the one
// that is wrong.
func TestAMalformedValueIsNamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, one, _ := twoMemberAlbum(t, ctx, nil)
	it, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, one, map[string]string{"year": "2019", "date": "March 2019"}, waxbin.EditOptions{}); err == nil || !strings.Contains(err.Error(), "invalid date value: March 2019") {
		t.Errorf("a date that is none beside a year: %v, want the date named", err)
	}
	for range 20 {
		if _, err := lib.EditEntity(ctx, model.MergeAlbum, it.AlbumPID, map[string]string{"barcode": "x", "country": "Europe"}, waxbin.EntityEditOptions{}); err == nil || !strings.Contains(err.Error(), "barcode") {
			t.Fatalf("two malformed values: %v, want the barcode named each time", err)
		}
	}
}
