package tests

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

const (
	firstRelease  = "c0000000-0000-4000-8000-000000000003"
	secondRelease = "d0000000-0000-4000-8000-000000000004"
	thirdRelease  = "e0000000-0000-4000-8000-000000000005"
)

// releaseServer answers a lookup of a release by its id from known, and anything else with nothing.
func releaseServer(t *testing.T, known map[string]string) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if id, ok := strings.CutPrefix(r.URL.Path, "/release/"); ok {
			if known[id] == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(known[id]))
			return
		}
		_, _ = w.Write([]byte(`{"artists":[],"release-groups":[],"releases":[]}`))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

var twoReleases = map[string]string{
	firstRelease: `{"id":"` + firstRelease + `","barcode":"077774600125","country":"GB","media":[{"format":"CD"}],
		"label-info":[{"catalog-number":"SHVL 804","label":{"name":"Harvest"}},{"catalog-number":"SMAS-11163","label":{"name":"Capitol"}}]}`,
	secondRelease: `{"id":"` + secondRelease + `","barcode":"","country":"US","media":[{"format":"CD"}],
		"label-info":[{"catalog-number":"SMAS-11163","label":{"name":"Capitol"}}]}`,
}

// openWithReleases opens a library whose enrichment asks releaseServer.
func openWithReleases(t *testing.T, ctx context.Context, db, root string, known map[string]string) *waxbin.Library {
	t.Helper()
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		Enrichment: enrichTestConfig(releaseServer(t, known)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	return lib
}

func enrichAll(t *testing.T, ctx context.Context, lib *waxbin.Library) *waxbin.EnrichResult {
	t.Helper()
	return enrichWriting(t, ctx, lib, true)
}

func enrichWriting(t *testing.T, ctx context.Context, lib *waxbin.Library, tags bool) *waxbin.EnrichResult {
	t.Helper()
	res, err := lib.Enrich(ctx, waxbin.EnrichOptions{WriteTags: tags})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result.TagsFailed+res.Result.TagsUnrepresented != 0 {
		t.Fatalf("the pass wrote %d files, failed %d and lost a value of %d", res.Result.TagsWritten, res.Result.TagsFailed, res.Result.TagsUnrepresented)
	}
	return res
}

// editionTags reads what a file says of its edition: labels, numbers, barcode, country, medium.
func editionTags(t *testing.T, ctx context.Context, path string) string {
	t.Helper()
	var out []string
	for _, key := range []string{"LABEL", "CATALOGNUMBER", "BARCODE", "RELEASECOUNTRY", "MEDIA"} {
		out = append(out, strings.Join(rawTag(t, ctx, path, key), "+"))
	}
	return strings.Join(out, "|")
}

func albumEdition(t *testing.T, ctx context.Context, lib *waxbin.Library, album model.PID) string {
	t.Helper()
	info, err := lib.EntityByPID(ctx, read.EntityAlbum, album)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join([]string{info.Label, info.CatalogNumber, info.Barcode, info.Country, info.Media}, "|")
}

// TestAReleasesFactsReachTheFilesAndComeOffThem: an album whose id a person pasted takes what its
// release says, which the tag write puts in the files, the medium aside. The id corrected with
// write-back, they come off the files again but for one a file has of its own, and what the right
// release says goes in.
func TestAReleasesFactsReachTheFilesAndComeOffThem(t *testing.T) {
	t.Parallel()
	for _, writeBack := range []bool{true, false} {
		t.Run(map[bool]string{true: "written back", false: "written back later"}[writeBack], func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, nil)
			lib := openWithReleases(t, ctx, db, root, twoReleases)
			album := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))
			set := func(id string, writeBack bool) *model.EntityEditReport {
				t.Helper()
				rep, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": id}, waxbin.EntityEditOptions{Lock: model.LockOn, Force: true, WriteBack: writeBack})
				if err != nil {
					t.Fatal(err)
				}
				return rep
			}
			set(firstRelease, true)
			if res := enrichAll(t, ctx, lib); res.Result.AlbumFactsMatched != 1 || res.Result.TagsWritten != 3 {
				t.Fatalf("the pass found %d releases and wrote %d files, want 1 and 3", res.Result.AlbumFactsMatched, res.Result.TagsWritten)
			}
			for _, p := range paths {
				if got := editionTags(t, ctx, p); got != "Harvest+Capitol|SHVL 804+SMAS-11163|077774600125|GB|" {
					t.Errorf("%s says %q", filepath.Base(p), got)
				}
			}
			const first = "Harvest; Capitol|SHVL 804; SMAS-11163|077774600125|GB|CD"
			if got := albumEdition(t, ctx, lib, album); got != first {
				t.Errorf("the album has %q, want %q", got, first)
			}
			if res := enrichAll(t, ctx, lib); res.Result.TagsWritten != 0 {
				t.Errorf("a second pass wrote %d files", res.Result.TagsWritten)
			}
			verifyClean(t, ctx, lib)

			// The last file gets a barcode of its own.
			tagFile(t, ctx, paths[2], [][]string{{"BARCODE", "036000291452"}})
			scanLib(t, ctx, lib)
			rep := set(secondRelease, writeBack)
			if want := map[bool]int{false: 3}[writeBack]; rep.ValuesOwed != want {
				t.Errorf("%d files still hold the first release's values, want %d", rep.ValuesOwed, want)
			}
			// The files of an album locked to a release they do not name have no say in it.
			want := map[bool]string{true: "||036000291452||", false: "||||"}[writeBack]
			if got := albumEdition(t, ctx, lib, album); got != want {
				t.Errorf("the album has %q, want %q, the file's own at most", got, want)
			}
			verifyClean(t, ctx, lib)
			if !writeBack {
				if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
					t.Fatal(err)
				}
				if got := albumEdition(t, ctx, lib, album); got != want {
					t.Errorf("the album has %q after a forced scan, want %q", got, want)
				}
				if rep := set(secondRelease, true); rep.ValuesOwed != 0 || rep.Written != 3 {
					t.Errorf("the edit repeated wrote %d files and left %d, want 3 and none", rep.Written, rep.ValuesOwed)
				}
			}
			for i, p := range paths {
				want := "||||"
				if i == 2 {
					want = "||036000291452||"
				}
				if got := editionTags(t, ctx, p); got != want {
					t.Errorf("%s says %q, want %q", filepath.Base(p), got, want)
				}
			}
			enrichAll(t, ctx, lib)
			for _, p := range paths[:2] {
				if got := editionTags(t, ctx, p); got != "Capitol|SMAS-11163||US|" {
					t.Errorf("%s says %q of the second release", filepath.Base(p), got)
				}
			}
			// A label given along with a third id goes in whole, in place of the one that comes off.
			if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": thirdRelease, "label": "Parlophone"},
				waxbin.EntityEditOptions{Lock: model.LockUnchanged, Force: true, WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			for _, p := range paths[:2] {
				if got := editionTags(t, ctx, p); got != "Parlophone||||" {
					t.Errorf("%s says %q, want the label it was given alone", filepath.Base(p), got)
				}
			}
			// Cleared, none of what the pass found is left anywhere.
			if rep := set("", true); rep.ValuesOwed != 0 || rep.StripsOwed != 0 {
				t.Errorf("the clear left %d files with values and %d with the id", rep.ValuesOwed, rep.StripsOwed)
			}
			for _, p := range paths[:2] {
				if got := editionTags(t, ctx, p) + strings.Join(rawTag(t, ctx, p, "MUSICBRAINZ_ALBUMID"), ""); got != "Parlophone||||" {
					t.Errorf("%s says %q after the clear", filepath.Base(p), got)
				}
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestASongTakenOffAReleaseGivesUpItsFacts: detached, or put on another album, with write-back.
func TestASongTakenOffAReleaseGivesUpItsFacts(t *testing.T) {
	t.Parallel()
	for name, off := range map[string]func(ctx context.Context, lib *waxbin.Library, song model.PID) error{
		"detached": func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			_, err := lib.Detach(ctx, song, waxbin.DetachOptions{WriteBack: true})
			return err
		},
		"put on another album": func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			return lib.EditFields(ctx, song, map[string]string{"album": "Bootleg"}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
			lib := openWithReleases(t, ctx, db, root, twoReleases)
			enrichAll(t, ctx, lib)
			song := itemPIDByTitle(t, ctx, lib, "Song 1")
			if err := off(ctx, lib, song); err != nil {
				t.Fatal(err)
			}
			item, err := lib.Get(ctx, song)
			if err != nil {
				t.Fatal(err)
			}
			if got := albumEdition(t, ctx, lib, item.AlbumPID); got != "||||" {
				t.Errorf("the album it came to has %q", got)
			}
			if got := editionTags(t, ctx, paths[0]); got != "||||" {
				t.Errorf("its file says %q", got)
			}
			if got := editionTags(t, ctx, paths[1]); got != "Harvest+Capitol|SHVL 804+SMAS-11163|077774600125|GB|" {
				t.Errorf("a song that stayed says %q", got)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
				t.Fatal(err)
			}
			if again, err := lib.Get(ctx, song); err != nil || again.AlbumPID != item.AlbumPID || albumEdition(t, ctx, lib, item.AlbumPID) != "||||" {
				t.Errorf("a forced scan moved it to %s (err %v), or gave its album %q", again.AlbumPID, err, albumEdition(t, ctx, lib, item.AlbumPID))
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestABooksWrongReleaseComesOffItsFile: the ASIN, ISBN and publisher a wrong release id brought an
// audiobook come off its file with the edit that corrects the id, and the book stays itself.
func TestABooksWrongReleaseComesOffItsFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	var paths []string
	for n := 1; n <= 2; n++ {
		path := filepath.Join(root, "The Hobbit", strconv.Itoa(n)+".m4b")
		writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Part " + strconv.Itoa(n), Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien", Album: "The Hobbit",
			Track: n, Audio: testaudio.AudioWithSeed(byte(n)), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: firstRelease}}}))
		paths = append(paths, path)
	}
	lib := openWithReleases(t, ctx, db, root, map[string]string{
		firstRelease:  `{"id":"` + firstRelease + `","asin":"B002V0QUOC","barcode":"9780261102217","label-info":[{"label":{"name":"HarperCollins"}}]}`,
		secondRelease: `{"id":"` + secondRelease + `","label-info":[{"label":{"name":"[no label]"}}]}`,
	})
	enrichAll(t, ctx, lib)
	book := itemPIDByTitle(t, ctx, lib, "The Hobbit")
	says := func(path string) string {
		t.Helper()
		fm, err := meta.NewReader().Read(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		meta.PromoteBookFields(&fm.Tags)
		return strings.Join([]string{fm.Tags.MBReleaseID, fm.Tags.ASIN, fm.Tags.ISBN, fm.Tags.Publisher}, "|")
	}
	for _, p := range paths {
		if got := says(p); got != firstRelease+"|B002V0QUOC|9780261102217|HarperCollins" {
			t.Fatalf("%s says %q", filepath.Base(p), got)
		}
	}
	if err := lib.EditFields(ctx, book, map[string]string{"mbid": secondRelease}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if got := says(p); got != secondRelease+"|||" {
			t.Errorf("%s says %q, want the id it was given alone", filepath.Base(p), got)
		}
	}
	enrichAll(t, ctx, lib)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	d, err := lib.Book(ctx, book)
	if err != nil {
		t.Fatalf("the book is gone after a forced scan: %v", err)
	}
	if d.ASIN != "" || d.ISBN != "" || d.Publisher != "" {
		t.Errorf("the book has asin %q, isbn %q and publisher %q, want none", d.ASIN, d.ISBN, d.Publisher)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM playable_item"); n != 1 {
		t.Errorf("%d items, want the one book", n)
	}
	verifyClean(t, ctx, lib)
}

// guessedAlbum is an album the edition tier picked the first of twoReleases for, by its medium and
// country, after the pass that did.
func guessedAlbum(t *testing.T, ctx context.Context) (*waxbin.Library, model.PID, []string) {
	t.Helper()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	const group = "b0000000-0000-4000-8000-000000000002"
	paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_RELEASEGROUPID", group}, {"MEDIA", "CD"}, {"RELEASECOUNTRY", "GB"}})
	mb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := `{"artists":[],"release-groups":[],"releases":[]}`
		switch {
		case r.URL.Path == "/release-group/"+group:
			body = `{"id":"` + group + `","title":"Dark Side","primary-type":"Album"}`
		case r.URL.Path == "/release" && r.URL.Query().Get("release-group") != "":
			body = `{"release-count":2,"releases":[{"id":"` + firstRelease + `","country":"GB","media":[{"format":"CD"}]},{"id":"` + secondRelease + `","country":"US","media":[{"format":"CD"}]}]}`
		case r.URL.Path == "/release/"+firstRelease:
			body = twoReleases[firstRelease]
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(mb.Close)
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		Enrichment: enrichTestConfig(mb.URL), WriteEnrichmentTags: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	album := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))
	if res := enrichAll(t, ctx, lib); res.Result.AlbumsMatched != 1 || res.Result.TagsWritten != 0 {
		t.Fatalf("the pass matched %d albums and wrote %d files, want 1 and none", res.Result.AlbumsMatched, res.Result.TagsWritten)
	}
	if got := albumEdition(t, ctx, lib, album); got != "Harvest; Capitol|SHVL 804; SMAS-11163|077774600125|GB|CD" {
		t.Errorf("the album has %q", got)
	}
	return lib, album, paths
}

// TestAGuessedReleasesFactsStayOutOfTheFiles: the edition tier picks a release by its medium and
// country. The files take neither its id nor what it says until somebody confirms it.
func TestAGuessedReleasesFactsStayOutOfTheFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, album, paths := guessedAlbum(t, ctx)
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": firstRelease}, waxbin.EntityEditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if res := enrichAll(t, ctx, lib); res.Result.TagsWritten != 3 {
		t.Errorf("the pass after the edit wrote %d files, want 3", res.Result.TagsWritten)
	}
	for _, p := range paths {
		if got := rawTag(t, ctx, p, "LABEL"); !slices.Equal(got, []string{"Harvest", "Capitol"}) {
			t.Errorf("%s has the labels %q", filepath.Base(p), got)
		}
	}
	verifyClean(t, ctx, lib)
}

// Two releases that share nothing, the first of no barcode.
var twoPressings = map[string]string{
	firstRelease: `{"id":"` + firstRelease + `","barcode":"","country":"GB","media":[{"format":"CD"}],
		"label-info":[{"catalog-number":"SHVL 804","label":{"name":"Harvest"}}]}`,
	secondRelease: `{"id":"` + secondRelease + `","barcode":"077774600125","country":"US","media":[{"format":"CD"}],
		"label-info":[{"catalog-number":"SMAS-11163","label":{"name":"Capitol"}}]}`,
}

const secondHas, secondSays = "Capitol|SMAS-11163|077774600125|US|CD", "Capitol|SMAS-11163|077774600125|US|"

// TestARightReleaseReplacesAWrongOnesTags: an id corrected in the catalog alone. Whether the next
// pass writes tags or not, and once the edit is made again with write-back, the album has what the
// right release says, and so in the end have the files.
func TestARightReleaseReplacesAWrongOnesTags(t *testing.T) {
	t.Parallel()
	for _, writes := range []bool{true, false} {
		t.Run(map[bool]string{true: "the pass writes tags", false: "the pass writes none"}[writes], func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, nil)
			lib := openWithReleases(t, ctx, db, root, twoPressings)
			album := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))
			set := func(id string, writeBack bool) {
				t.Helper()
				if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": id}, waxbin.EntityEditOptions{Lock: model.LockOn, Force: true, WriteBack: writeBack}); err != nil {
					t.Fatal(err)
				}
			}
			check := func(when, says string) {
				t.Helper()
				if got := albumEdition(t, ctx, lib, album); got != secondHas {
					t.Errorf("%s: the album has %q, want %q", when, got, secondHas)
				}
				for _, p := range paths {
					if got := editionTags(t, ctx, p); says != "" && got != says {
						t.Errorf("%s: %s says %q, want %q", when, filepath.Base(p), got, says)
					}
				}
				verifyClean(t, ctx, lib)
			}
			set(firstRelease, true)
			enrichWriting(t, ctx, lib, true)
			set(secondRelease, false)
			for range 2 {
				enrichWriting(t, ctx, lib, writes)
				check("after a pass", map[bool]string{true: secondSays}[writes])
			}
			set(secondRelease, true)
			check("after the edit with write-back", "")
			enrichWriting(t, ctx, lib, true)
			check("after another pass", secondSays)
			if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM file_diagnostic WHERE code = 'tag_write_owed'"); n != 0 {
				t.Errorf("%d values are owed still", n)
			}
			if res := enrichWriting(t, ctx, lib, true); res.Result.TagsWritten != 0 {
				t.Errorf("one more pass wrote %d files", res.Result.TagsWritten)
			}
		})
	}
}

// TestAMergedReleasesFilesTakeTheOthersTags: two copies of an album the pass took for two releases
// are one, and nobody has a write-back to ask for.
func TestAMergedReleasesFilesTakeTheOthersTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	var paths []string
	for i, id := range []string{firstRelease, firstRelease, secondRelease, secondRelease} {
		path := filepath.Join(root, id, strconv.Itoa(i)+".mp3")
		writeFile(t, path, id3v24(testaudio.AudioWithSeed(byte(i+1))))
		tagFile(t, ctx, path, [][]string{{"TITLE", "Song " + strconv.Itoa(i)}, {"ARTIST", "Pink Floyd"}, {"ALBUMARTIST", "Pink Floyd"}, {"ALBUM", "Dark Side"}, {"MUSICBRAINZ_ALBUMID", id}})
		paths = append(paths, path)
	}
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	enrichWriting(t, ctx, lib, true)
	of := func(id string) model.PID {
		return model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album WHERE mbid = ?", id))
	}
	to := of(secondRelease)
	if _, err := lib.Merge(ctx, model.MergeAlbum, to, of(firstRelease)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		enrichWriting(t, ctx, lib, true)
		if got := albumEdition(t, ctx, lib, to); got != secondHas {
			t.Errorf("the album has %q, want %q", got, secondHas)
		}
	}
	for _, p := range paths {
		if got := editionTags(t, ctx, p); got != secondSays {
			t.Errorf("%s says %q, want %q", p, got, secondSays)
		}
	}
	verifyClean(t, ctx, lib)
}

// TestARetaggedFileSaysWhatItSays: Picard writes a release's whole set over the one the pass wrote,
// and two pressings share a label and a country. What it wrote is the file's own.
func TestARetaggedFileSaysWhatItSays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	enrichWriting(t, ctx, lib, true)
	album := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))
	for _, p := range paths {
		tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", secondRelease}, {"LABEL", "Harvest"}, {"CATALOGNUMBER", "SHVL 804-2"}, {"BARCODE", "077774600125"}, {"RELEASECOUNTRY", "GB"}, {"MEDIA", "CD"}})
	}
	scanLib(t, ctx, lib)
	const has = "Harvest|SHVL 804-2|077774600125|GB|CD"
	if got := albumEdition(t, ctx, lib, album); got != has {
		t.Errorf("the album has %q, want what Picard wrote, %q", got, has)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": secondRelease, "sort": "Dark Side, The"}, waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if got := editionTags(t, ctx, p); got != has {
			t.Errorf("%s says %q after the form was saved, want %q", filepath.Base(p), got, has)
		}
	}
	verifyClean(t, ctx, lib)
}

// overlapping are two releases with a barcode and a country in common.
var overlapping = map[string]string{
	firstRelease: `{"id":"` + firstRelease + `","barcode":"077774600125","country":"GB","media":[{"format":"CD"}],
		"label-info":[{"catalog-number":"SHVL 804","label":{"name":"Harvest"}}]}`,
	secondRelease: `{"id":"` + secondRelease + `","barcode":"077774600125","country":"GB","media":[{"format":"CD"}],
		"label-info":[{"catalog-number":"SMAS-11163","label":{"name":"Capitol"}}]}`,
}

const secondOverlap = "Capitol|SMAS-11163|077774600125|GB|"

// setAlbumID edits an album's release id, locked.
func setAlbumID(t *testing.T, ctx context.Context, lib *waxbin.Library, album model.PID, id string, writeBack bool) *model.EntityEditReport {
	t.Helper()
	rep, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": id}, waxbin.EntityEditOptions{Lock: model.LockOn, Force: true, WriteBack: writeBack})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func onlyAlbum(t *testing.T, ctx context.Context, db string) model.PID {
	t.Helper()
	return model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))
}

func wantTags(t *testing.T, ctx context.Context, when, want string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if got := editionTags(t, ctx, p); got != want {
			t.Errorf("%s: %s says %q, want %q", when, filepath.Base(p), got, want)
		}
	}
}

// TestARetagAfterAClearIsTheFilesOwn: an id cleared or corrected in the catalog alone leaves its values
// owed off the files. Picard then writes another release over them, with two of the values in common.
func TestARetagAfterAClearIsTheFilesOwn(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]string{"cleared": "", "corrected": secondRelease} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
			lib := openWithReleases(t, ctx, db, root, overlapping)
			enrichAll(t, ctx, lib)
			if _, err := lib.EditEntity(ctx, model.MergeAlbum, onlyAlbum(t, ctx, db), map[string]string{"mbid": id}, waxbin.EntityEditOptions{Lock: model.LockOff}); err != nil {
				t.Fatal(err)
			}
			for _, p := range paths {
				tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", secondRelease}, {"LABEL", "Capitol"}, {"CATALOGNUMBER", "SMAS-11163"}, {"BARCODE", "077774600125"}, {"RELEASECOUNTRY", "GB"}})
			}
			scanLib(t, ctx, lib)
			album := model.PID(catalogScalar[string](t, ctx, db, "SELECT DISTINCT al.pid FROM album al JOIN track t ON t.album_id = al.id"))
			if got := albumEdition(t, ctx, lib, album); got != secondOverlap {
				t.Errorf("the album has %q, want %q", got, secondOverlap)
			}
			setAlbumID(t, ctx, lib, album, secondRelease, true)
			wantTags(t, ctx, "after an edit with write-back", secondOverlap, paths...)
			verifyClean(t, ctx, lib)
		})
	}
}

// TestACopyKeepsItsOwnTags: a FLAC without a label has an MP3 beside it that has one of its own.
func TestACopyKeepsItsOwnTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	const recording = "f0000000-0000-4000-8000-0000000000aa"
	flac, mp3 := filepath.Join(root, "Dark Side", "1.flac"), filepath.Join(root, "Dark Side", "1.mp3")
	writeFile(t, flac, testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, time.Second)))
	writeFile(t, mp3, id3v24(testaudio.DefaultAudio()))
	same := [][]string{{"TITLE", "Song"}, {"ARTIST", "Pink Floyd"}, {"ALBUMARTIST", "Pink Floyd"}, {"ALBUM", "Dark Side"}, {"MUSICBRAINZ_TRACKID", recording}, {"MUSICBRAINZ_ALBUMID", firstRelease}}
	tagFile(t, ctx, flac, same)
	tagFile(t, ctx, mp3, append(same, []string{"LABEL", "Own"}, []string{"BARCODE", "036000291452"}, []string{"RELEASECOUNTRY", "GB"}))
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM item_file WHERE role = 'alternate'"); n != 1 {
		t.Fatalf("%d copies, want the one", n)
	}
	enrichAll(t, ctx, lib)
	wantTags(t, ctx, "after the pass", "Harvest|SHVL 804||GB|", flac)
	wantTags(t, ctx, "after the pass", "Own|SHVL 804|036000291452|GB|", mp3)
	if res := enrichAll(t, ctx, lib); res.Result.TagsWritten != 0 {
		t.Errorf("a second pass wrote %d files", res.Result.TagsWritten)
	}
	setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), secondRelease, true)
	wantTags(t, ctx, "after another id", "||||", flac)
	wantTags(t, ctx, "after another id", "Own||036000291452|GB|", mp3)
	if rep := setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), thirdRelease, false); rep.ValuesOwed != 0 {
		t.Errorf("%d files owe a value once each gave its up", rep.ValuesOwed)
	}
	verifyClean(t, ctx, lib)
}

// TestATagTakenOffLeavesTheRestThePasses: a person takes a written label off in Mp3tag. The rest of
// what the pass wrote still goes with the id, whether a pass has run since or not.
func TestATagTakenOffLeavesTheRestThePasses(t *testing.T) {
	t.Parallel()
	for _, edit := range [][]string{{"LABEL"}, {"LABEL", "Harvest Records"}} {
		t.Run(strings.Join(edit, "="), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
			lib := openWithReleases(t, ctx, db, root, overlapping)
			enrichAll(t, ctx, lib)
			for _, p := range paths {
				tagFile(t, ctx, p, [][]string{edit})
			}
			scanLib(t, ctx, lib)
			setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), secondRelease, true)
			wantTags(t, ctx, "after another id", strings.Join(edit[1:], "")+"||||", paths...)
			verifyClean(t, ctx, lib)
		})
	}
}

// TestASongThatJoinsAnAlbumTakesItsValues: its file was settled by a later pass than the one that
// found the album's values.
func TestASongThatJoinsAnAlbumTakesItsValues(t *testing.T) {
	t.Parallel()
	for name, joins := range map[string]func(ctx context.Context, lib *waxbin.Library, song, from, to model.PID) error{
		"merged": func(ctx context.Context, lib *waxbin.Library, _, from, to model.PID) error {
			_, err := lib.Merge(ctx, model.MergeAlbum, to, from)
			return err
		},
		"edited": func(ctx context.Context, lib *waxbin.Library, song, _, _ model.PID) error {
			return lib.EditFields(ctx, song, map[string]string{"album": "First"}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			put := func(n int, album, id string) string {
				path := filepath.Join(root, "Dark Side", strconv.Itoa(n)+".mp3")
				writeFile(t, path, id3v24(testaudio.AudioWithSeed(byte(n))))
				tagFile(t, ctx, path, [][]string{{"TITLE", "Song " + strconv.Itoa(n)}, {"ARTIST", "Pink Floyd"}, {"ALBUMARTIST", "Pink Floyd"}, {"ALBUM", album}, {"MUSICBRAINZ_ALBUMID", id}})
				return path
			}
			first := put(1, "First", firstRelease)
			lib := openWithReleases(t, ctx, db, root, twoPressings)
			enrichAll(t, ctx, lib)
			later := put(2, "Second", secondRelease)
			put(3, "Second", secondRelease)
			scanLib(t, ctx, lib)
			enrichAll(t, ctx, lib)
			wantTags(t, ctx, "before", secondSays, later)
			of := func(id string) model.PID {
				return model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album WHERE mbid = ?", id))
			}
			if err := joins(ctx, lib, itemPIDByTitle(t, ctx, lib, "Song 2"), of(secondRelease), of(firstRelease)); err != nil {
				t.Fatal(err)
			}
			enrichAll(t, ctx, lib)
			// The first release has no barcode, and nothing but an edit of the id takes the other's off.
			want := "Harvest|SHVL 804|077774600125|GB|"
			if name == "edited" {
				want = "Harvest|SHVL 804||GB|"
			}
			wantTags(t, ctx, "after a pass", want, later)
			wantTags(t, ctx, "after a pass", "Harvest|SHVL 804||GB|", first)
			if got := albumEdition(t, ctx, lib, of(firstRelease)); got != "Harvest|SHVL 804||GB|CD" {
				t.Errorf("the album has %q", got)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestARestoredSongSaysNothingOfAWrongRelease: it was in the trash while the id was corrected.
func TestARestoredSongSaysNothingOfAWrongRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, nil)
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	album := onlyAlbum(t, ctx, db)
	setAlbumID(t, ctx, lib, album, firstRelease, false)
	enrichAll(t, ctx, lib)
	song := itemPIDByTitle(t, ctx, lib, "Song 1")
	plan, err := lib.PlanDeletePIDs(ctx, []model.PID{song}, model.DeleteTrash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyDelete(ctx, plan); err != nil {
		t.Fatal(err)
	}
	setAlbumID(t, ctx, lib, album, secondRelease, true)
	entries, err := lib.RestorableTrash(ctx, []model.PID{song})
	if err != nil || len(entries[song]) != 1 {
		t.Fatalf("the trash has %v (err %v)", entries, err)
	}
	if err := lib.RestoreTrash(ctx, entries[song][0].PID); err != nil {
		t.Fatal(err)
	}
	if got := albumEdition(t, ctx, lib, album); got != "||||" {
		t.Errorf("the album has %q once the song is back, want nothing of the first release", got)
	}
	enrichAll(t, ctx, lib)
	if got := albumEdition(t, ctx, lib, album); got != secondHas {
		t.Errorf("the album has %q after a pass, want %q", got, secondHas)
	}
	wantTags(t, ctx, "after a pass", secondSays, paths...)
	verifyClean(t, ctx, lib)
}

// TestAHostsLabelReachesFilesThatStateAnother: a host credits the label a person picked to the
// service it came from, and the pass writes it as it does the ones it finds.
func TestAHostsLabelReachesFilesThatStateAnother(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"LABEL", "Harvset"}})
	lib := openWithReleases(t, ctx, db, root, nil)
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, onlyAlbum(t, ctx, db), map[string]string{"label": "Harvest"},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, Source: model.SourceEnrichment, Provider: "discogs"}); err != nil {
		t.Fatal(err)
	}
	enrichAll(t, ctx, lib)
	wantTags(t, ctx, "after a pass", "Harvest||||", paths...)
}

// TestAFormWithTheGuessedIDConfirmsNothing: a host sends the whole album form back for a new sort.
func TestAFormWithTheGuessedIDConfirmsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, album, paths := guessedAlbum(t, ctx)
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": firstRelease, "sort": "Dark Side, The"},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	enrichAll(t, ctx, lib)
	for _, p := range paths {
		if got := editionTags(t, ctx, p) + strings.Join(rawTag(t, ctx, p, "MUSICBRAINZ_ALBUMID"), ""); got != "|||GB|CD" {
			t.Errorf("%s says %q, want nothing of the guess", filepath.Base(p), got)
		}
		if got := rawTag(t, ctx, p, "ALBUMSORT"); !slices.Equal(got, []string{"Dark Side, The"}) {
			t.Errorf("%s has the sort %q", filepath.Base(p), got)
		}
	}
	// Sent back alone, it is a word on the id.
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": firstRelease}, waxbin.EntityEditOptions{Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	if res := enrichAll(t, ctx, lib); res.Result.TagsWritten != 3 {
		t.Errorf("the pass wrote %d files once the id was confirmed, want 3", res.Result.TagsWritten)
	}
}

// bookParts writes a two-part audiobook tagged with the first release.
func bookParts(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	for n := 1; n <= 2; n++ {
		path := filepath.Join(root, "The Hobbit", "CD"+strconv.Itoa(n), "1.m4b")
		writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Part " + strconv.Itoa(n), Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien", Album: "The Hobbit",
			Track: 1, Disc: n, Audio: testaudio.AudioWithSeed(byte(n)), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: firstRelease}}}))
		paths = append(paths, path)
	}
	return paths
}

// heldOpen makes a file take no write, as one a player has open does, until the func it returns runs.
func heldOpen(t *testing.T, path string) (release func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		h, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return func() { _ = h.Close() }
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Chmod(dir, 0o755) }
}

var twoBooks = map[string]string{
	firstRelease:  `{"id":"` + firstRelease + `","asin":"B002V0QUOC","barcode":"9780261102217","label-info":[{"label":{"name":"HarperCollins"}}]}`,
	secondRelease: `{"id":"` + secondRelease + `","asin":"B0099RHRQQ","label-info":[{"label":{"name":"Recorded Books"}}]}`,
}

func bookTags(t *testing.T, ctx context.Context, path string) string {
	t.Helper()
	fm, err := meta.NewReader().Read(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	meta.PromoteBookFields(&fm.Tags)
	return strings.Join([]string{fm.Tags.ASIN, fm.Tags.ISBN, fm.Tags.Publisher}, "|")
}

// TestABookFormWithAnotherIDGivesUpTheOldValues: a host sends the book's form back whole with the
// right release id in it.
func TestABookFormWithAnotherIDGivesUpTheOldValues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := bookParts(t, root)
	lib := openWithReleases(t, ctx, db, root, twoBooks)
	enrichAll(t, ctx, lib)
	book := itemPIDByTitle(t, ctx, lib, "The Hobbit")
	if err := lib.EditFields(ctx, book, map[string]string{"mbid": secondRelease, "asin": "B002V0QUOC", "isbn": "9780261102217", "publisher": "HarperCollins", "narrator": "Rob Inglis"},
		waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if got := bookTags(t, ctx, p); got != "||" {
			t.Errorf("%s says %q after the form was saved", filepath.Base(p), got)
		}
	}
	enrichAll(t, ctx, lib)
	if d, err := lib.Book(ctx, book); err != nil || d.ASIN != "B0099RHRQQ" || d.ISBN != "" || d.Publisher != "Recorded Books" || !slices.Equal(d.Narrators, []string{"Rob Inglis"}) {
		t.Errorf("the book is %+v (err %v), want the second release's", d, err)
	}
	verifyClean(t, ctx, lib)
}

// TestABookStaysOneWithAPartThatCouldNotBeWritten: one part is held open while the id is corrected,
// so it keeps the old ASIN, which keys it apart from the rest.
func TestABookStaysOneWithAPartThatCouldNotBeWritten(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		refuses   int // the part that takes no write, -1 for an edit that asks for none
		writeBack bool
	}{"the first part": {0, true}, "the second part": {1, true}, "no write-back": {-1, false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := bookParts(t, root)
			lib := openWithReleases(t, ctx, db, root, twoBooks)
			enrichAll(t, ctx, lib)
			book := itemPIDByTitle(t, ctx, lib, "The Hobbit")
			release := func() {}
			if c.refuses >= 0 {
				release = heldOpen(t, paths[c.refuses])
			}
			err := lib.EditFields(ctx, book, map[string]string{"mbid": secondRelease}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: c.writeBack})
			release()
			if _, partial := errors.AsType[*waxbin.WriteBackError](err); c.refuses >= 0 && !partial || c.refuses < 0 && err != nil {
				t.Fatalf("edit: %v", err)
			}
			for range 2 {
				if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
					t.Fatal(err)
				}
				if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM book"); n != 1 {
					t.Fatalf("%d books after a forced scan, want the one", n)
				}
			}
			d, err := lib.Book(ctx, book)
			if err != nil || d.ASIN != "" || d.Publisher != "" {
				t.Errorf("the book is %+v (err %v), want nothing of the first release", d, err)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestARestoredPartStaysInItsBook: it was in the trash while the book's release id was corrected, and
// names the old ASIN, which keys it apart from the rest.
func TestARestoredPartStaysInItsBook(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ parts, part int }{"the first": {2, 0}, "the second": {2, 1}, "the whole book": {1, 0}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, part := context.Background(), c.part
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			paths := bookParts(t, root)
			for _, p := range paths[c.parts:] {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			}
			paths = paths[:c.parts]
			lib := openWithReleases(t, ctx, db, root, twoBooks)
			enrichAll(t, ctx, lib)
			book := itemPIDByTitle(t, ctx, lib, "The Hobbit")
			file := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM file WHERE display_path = ?", paths[part]))
			plan, err := lib.PlanDeleteFiles(ctx, []model.PID{file}, model.DeleteTrash)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lib.ApplyDelete(ctx, plan); err != nil {
				t.Fatal(err)
			}
			if err := lib.EditFields(ctx, book, map[string]string{"mbid": secondRelease}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: c.parts > 1}); err != nil {
				t.Fatal(err)
			}
			entries, err := lib.RestorableTrash(ctx, []model.PID{book})
			if err != nil || len(entries[book]) != 1 {
				t.Fatalf("the trash has %v (err %v)", entries, err)
			}
			if err := lib.RestoreTrash(ctx, entries[book][0].PID); err != nil {
				t.Fatal(err)
			}
			for _, step := range []string{"restored", "scanned again"} {
				if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM book"); n != 1 {
					t.Fatalf("%s: %d books, want the one", step, n)
				}
				if d, err := lib.Book(ctx, book); err != nil || d.ASIN != "" || d.Publisher != "" {
					t.Errorf("%s: the book is %+v (err %v), want nothing of the first release", step, d, err)
				}
				if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
					t.Fatal(err)
				}
			}
			enrichAll(t, ctx, lib)
			for _, p := range paths {
				if got := bookTags(t, ctx, p); !strings.HasPrefix(got, "B0099RHRQQ|") || !strings.HasSuffix(got, "|Recorded Books") {
					t.Errorf("%s says %q after a pass, want the second release's", filepath.Base(filepath.Dir(p)), got)
				}
			}
			if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM book"); n != 1 {
				t.Errorf("%d books after a pass", n)
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestADetachTakesTheValuesOff: a song put on another album in the catalog alone holds what the pass
// wrote in it, and no id that a detach would be about.
func TestADetachTakesTheValuesOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, nil)
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	setAlbumID(t, ctx, lib, onlyAlbum(t, ctx, db), firstRelease, false)
	enrichAll(t, ctx, lib)
	song := itemPIDByTitle(t, ctx, lib, "Song 1")
	if err := lib.EditFields(ctx, song, map[string]string{"album": "Bootleg"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Detach(ctx, song, waxbin.DetachOptions{}); waxerr.ReasonOf(err) != model.ReasonDetachNoID {
		t.Errorf("a detach without write-back: %v, want it refused for having no id", err)
	}
	wantTags(t, ctx, "before the detach", "Harvest|SHVL 804||GB|", paths[0])
	if rep, err := lib.Detach(ctx, song, waxbin.DetachOptions{WriteBack: true}); err != nil || rep.OldAlbumPID != "" || rep.ValuesOwed != 0 {
		t.Errorf("a detach with write-back: %+v, %v", rep, err)
	}
	wantTags(t, ctx, "after the detach", "||||", paths[0])
	verifyClean(t, ctx, lib)
}

// TestAnAlbumFormWithAnotherIDGivesUpTheOldValues: a host sends the album's form back whole with the
// right release id in it.
func TestAnAlbumFormWithAnotherIDGivesUpTheOldValues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	enrichAll(t, ctx, lib)
	album := onlyAlbum(t, ctx, db)
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": secondRelease, "label": "Harvest", "catalog_number": "SHVL 804", "country": "GB", "sort": "Moon"},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got := albumEdition(t, ctx, lib, album); got != "||||" {
		t.Errorf("the album has %q once the form was saved", got)
	}
	wantTags(t, ctx, "after the form was saved", "||||", paths...)
	enrichAll(t, ctx, lib)
	wantTags(t, ctx, "after a pass", secondSays, paths...)
	verifyClean(t, ctx, lib)
}

// TestAValueFoundAgainIsWrittenAgain: a person's label went over the pass's in the files, and is taken
// back there.
func TestAValueFoundAgainIsWrittenAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	paths := editionSongs(t, ctx, root, [][]string{{"MUSICBRAINZ_ALBUMID", firstRelease}})
	lib := openWithReleases(t, ctx, db, root, twoPressings)
	enrichAll(t, ctx, lib)
	for _, label := range []string{"Mine", ""} {
		if _, err := lib.EditEntity(ctx, model.MergeAlbum, onlyAlbum(t, ctx, db), map[string]string{"label": label}, waxbin.EntityEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		wantTags(t, ctx, "after an edit", label+"|SHVL 804||GB|", paths...)
	}
	enrichAll(t, ctx, lib)
	wantTags(t, ctx, "after a pass", "Harvest|SHVL 804||GB|", paths...)
}
