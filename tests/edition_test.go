package tests

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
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
