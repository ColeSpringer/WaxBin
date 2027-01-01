package tests

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// rawTag reads the values the file at path holds under a tag key.
func rawTag(t *testing.T, ctx context.Context, path, key string) []string {
	t.Helper()
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	values, _ := doc.Get(tag.Key(key))
	return values
}

// tagFile gives the file at path the given tags, a key and its values each.
func tagFile(t *testing.T, ctx context.Context, path string, tags [][]string) {
	t.Helper()
	edits := make([]meta.TagEdit, len(tags))
	for i, kv := range tags {
		edits[i] = meta.TagEdit{Key: kv[0], Values: kv[1:]}
	}
	if _, err := meta.NewWriter().Apply(ctx, path, edits); err != nil {
		t.Fatalf("tag %s: %v", path, err)
	}
}

// shownFields reads the fields an edit form fills from the one item of a catalog, as text,
// leaving out the empty ones.
func shownFields(t *testing.T, ctx context.Context, db, table string, fields ...string) map[string]string {
	t.Helper()
	out := map[string]string{"title": catalogScalar[string](t, ctx, db, "SELECT title FROM playable_item")}
	for _, f := range fields {
		col := f
		if f == "series" {
			col = "(SELECT name FROM series WHERE id = series_id)"
		}
		if v := catalogScalar[string](t, ctx, db, "SELECT COALESCE(CAST("+col+" AS TEXT), '') FROM "+table); v != "" && v != "0" {
			out[f] = v
		}
	}
	return out
}

// TestAFormSavedAsItStandsLeavesTheFile: a form sends every field back as the catalog shows
// it, with write-back. The file's tags say more than the catalog shows, as a tagger leaves
// them: a full date, genres, composers, comments and album artists in a value each, a padded
// track number, a tempo with a fraction, an audiobook's "(Unabridged)", a second label and
// catalog number, the year of an original date beside the date. None of that was touched, so the
// file is not either.
func TestAFormSavedAsItStandsLeavesTheFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tone := testaudio.ReferenceSignal(44100, time.Second)
	track := [][]string{{"TITLE", "Come Together"}, {"ARTIST", "Alpha", "Beta"}, {"ALBUM", "Abbey Road"}, {"ALBUMARTIST", "Alpha", "Beta"},
		{"COMPOSER", "John Lennon", "Paul McCartney"}, {"GENRE", "Rock", "Pop"}, {"DATE", "1969-09-26"}, {"COMMENT", "first", "second"},
		{"BPM", "82.5"}, {"ISRC", "GBAYE0601690"}, {"TRACKNUMBER", "01"}, {"TRACKTOTAL", "17"}, {"DISCNUMBER", "1"}, {"DISCTOTAL", "2"},
		{"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}, {"LABEL", "Apple", "Parlophone"}, {"CATALOGNUMBER", "PCS 7088", "SO-383"},
		{"MEDIA", "CD"}, {"ORIGINALDATE", "1969", "1969-09-26"}}
	book := [][]string{{"TITLE", "Good Omens"}, {"ALBUM", "Good Omens (Unabridged)"}, {"ALBUMARTIST", "Neil Gaiman & Terry Pratchett"},
		{"ARTIST", "Neil Gaiman & Terry Pratchett"}, {"NARRATOR", "Michael Sheen & David Tennant"}, {"COMPOSER", "Michael Sheen & David Tennant"},
		{"GENRE", "Audiobook", "Fantasy"}, {"DATE", "1990-05-01"}, {"GROUPING", "Good Omens, Book 1"}, {"LABEL", "Gollancz"}, {"DESCRIPTION", "The end is nigh."}}
	for _, c := range []struct {
		name string
		data func(t *testing.T) []byte
		tags [][]string
	}{
		{"song.mp3", func(*testing.T) []byte { return testaudio.BuildMP3("x", "x", "x", 1) }, track},
		{"song.flac", func(t *testing.T) []byte { return testaudio.EncodeAs(t, "flac", "", 44100, tone) }, track},
		{"song.m4a", func(t *testing.T) []byte { return testaudio.Fixture(t, "sample.m4a") }, track},
		{"book.m4b", func(t *testing.T) []byte { return testaudio.Fixture(t, "sample.m4a") }, book},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db, src := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, c.name)
			writeFile(t, src, c.data(t))
			tagFile(t, ctx, src, c.tags)
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			fields := []string{"artist", "album_artist", "album", "composer", "comment", "genre", "year", "track_no", "track_total", "disc_no", "disc_total", "bpm", "isrc", "media"}
			table := "track"
			if strings.HasPrefix(c.name, "book") {
				fields, table = []string{"author", "narrator", "series", "genre", "year", "publisher", "description"}, "book"
			}
			shown := shownFields(t, ctx, db, table, fields...)
			if len(shown) != len(fields)+1 {
				t.Fatalf("the catalog shows %v; the test's premise is gone", shown)
			}
			before, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			tags := fileTags(t, ctx, src)
			pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
			if err := lib.EditFields(ctx, pid, shown, waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
				t.Fatalf("edit: %v", err)
			}
			if table == "track" {
				// The forms of the album and its release group.
				for et, edits := range map[model.MergeEntity]map[string]string{
					model.MergeAlbum:        {"label": "Apple; Parlophone", "catalog_number": "PCS 7088; SO-383", "media": "CD"},
					model.MergeReleaseGroup: {"original_date": "1969-09-26"},
				} {
					for f, v := range edits {
						// An MP3 keeps one original date, the first, as the writer puts it there.
						if f == "original_date" && c.name == "song.mp3" {
							v = "1969"
							edits[f] = v
						}
						if got := catalogScalar[string](t, ctx, db, "SELECT "+f+" FROM "+string(et)); got != v {
							t.Fatalf("the %s's %s = %q, want %q; the test's premise is gone", et, f, got, v)
						}
					}
					pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM "+string(et)))
					if _, err := lib.EditEntity(ctx, et, pid, edits, waxbin.EntityEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
						t.Fatalf("%s edit: %v", et, err)
					}
				}
			}
			after, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("the file was rewritten; its tags read\n%+v\nand did read\n%+v", fileTags(t, ctx, src), tags)
			}
		})
	}
}

// TestAFormOfZerosLeavesTheFile: a form shows the numbers a song has none of as 0, as it does a hidden
// track's, whose file says 0. Saved as it stands it writes no 0 in and takes none out. A number the file
// does say is cleared by one.
func TestAFormOfZerosLeavesTheFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	zeros := map[string]string{"track_no": "0", "track_total": "0", "disc_no": "0", "disc_total": "0", "bpm": "0", "year": "0"}
	for _, name := range []string{"song.flac", "v24.mp3", "v23.mp3", "song.m4a"} {
		for _, numbers := range [][][]string{{{"COMMENT", "no numbers"}}, {{"TRACKNUMBER", "0"}},
			{{"TRACKNUMBER", "3"}, {"TRACKTOTAL", "9"}, {"DISCNUMBER", "1"}, {"DISCTOTAL", "2"}, {"BPM", "120"}, {"DATE", "2019"}}} {
			lib, path, pid := datedItem(t, ctx, name)
			tagFile(t, ctx, path, append([][]string{{"TRACKNUMBER"}, {"TRACKTOTAL"}}, numbers...)) // the fixtures have some
			scanLib(t, ctx, lib)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := lib.EditFields(ctx, pid, zeros, writeBack); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(numbers) == 1 && !bytes.Equal(before, after) {
				t.Errorf("%s with %v: a form of zeros left %+v", name, numbers, fileTags(t, ctx, path))
			}
			for _, kv := range numbers {
				if got := rawTag(t, ctx, path, kv[0]); len(numbers) > 1 && len(got) != 0 {
					t.Errorf("%s: %s reads %q once cleared by a 0", name, kv[0], got)
				}
			}
			if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
				t.Errorf("%s with %v: the file owes %v", name, numbers, owed)
			}
		}
	}
}

// TestACreditSavedAsItStandsLeavesTheFile: a credit editor sends every role back as the
// catalog lists it, with write-back. The catalog goes on showing the people as the file puts
// them ("feat."), once a merge has given one of them another name too, so the file goes on
// saying it.
func TestACreditSavedAsItStandsLeavesTheFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tone := testaudio.ReferenceSignal(44100, time.Second)
	song := [][]string{{"TITLE", "Song"}, {"ALBUM", "One"}, {"ARTIST", "Alpha feat. Beta"}, {"ALBUMARTIST", "Alpha; Beta"}, {"COMPOSER", "Alpha & Beta"},
		{"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID, betaMBID}}
	book := [][]string{{"TITLE", "Good Omens"}, {"ALBUM", "Good Omens"}, {"ALBUMARTIST", "Alpha & Beta"}, {"NARRATOR", "Alpha & Beta"}, {"COMPOSER", "Alpha & Beta"}}
	// The mark a composer credit set by name is shown with, in one text.
	semicolon := slices.Clone(song)
	semicolon[4] = []string{"COMPOSER", "Alpha; Beta"}
	songRoles := []model.ContributorRole{model.RoleArtist, model.RoleAlbumArtist, model.RoleComposer}
	for _, c := range []struct {
		name  string
		data  func(t *testing.T) []byte
		tags  [][]string
		roles []model.ContributorRole
	}{
		{"song.mp3", func(*testing.T) []byte { return testaudio.BuildMP3("x", "x", "x", 1) }, song, songRoles},
		{"song.flac", func(t *testing.T) []byte { return testaudio.EncodeAs(t, "flac", "", 44100, tone) }, semicolon, songRoles},
		{"song.m4a", func(t *testing.T) []byte { return testaudio.Fixture(t, "sample.m4a") }, song, songRoles},
		{"book.m4b", func(t *testing.T) []byte { return testaudio.Fixture(t, "sample.m4a") }, book, []model.ContributorRole{model.RoleAuthor, model.RoleNarrator}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db, src := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, "in", c.name)
			writeFile(t, src, c.data(t))
			tagFile(t, ctx, src, c.tags)
			writeCreditedSong(t, ctx, filepath.Join(root, "other.mp3"), "Other", "Two", 2, []string{"The Alpha"}, nil)
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			before, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			tags := fileTags(t, ctx, src)
			pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item WHERE title <> 'Other'"))
			for _, names := range [][]string{{"Alpha", "Beta"}, {"The Alpha", "Beta"}} {
				if names[0] != "Alpha" {
					if _, err := lib.Merge(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "The Alpha"), artistPIDByName(t, ctx, db, "Alpha")); err != nil {
						t.Fatalf("merge: %v", err)
					}
				}
				for _, role := range c.roles {
					if got := creditNames(t, ctx, lib, pid, role); !slices.Equal(got, names) && (role != model.RoleComposer || got != nil) {
						t.Fatalf("the catalog credits %s to %q; the test's premise is gone", role, got)
					}
					if _, _, err := lib.SetCredits(ctx, pid, role, names, waxbin.CreditEditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
						t.Fatalf("credit %s: %v", role, err)
					}
				}
				after, err := os.ReadFile(src)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Errorf("saved as %q, the file was rewritten; its tags read\n%+v\nand did read\n%+v", names, fileTags(t, ctx, src), tags)
				}
			}
		})
	}
}

// TestGenresAFileKeepsApartStayApart: an edit adding a genre or a composer to a file that
// states each in a value of its own adds a value, and one to a file stating them in one text
// goes in as that text. One taking genres away takes them off either.
func TestGenresAFileKeepsApartStayApart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name                string
		genres, composers   []string
		wantGenre, wantComp []string
	}{
		{"apart", []string{"Rock", "Pop"}, []string{"Lennon", "McCartney"}, []string{"Rock", "Pop", "Jazz"}, []string{"Lennon", "McCartney", "Martin"}},
		{"in one text", []string{"Rock; Pop"}, []string{"Lennon; McCartney"}, []string{"Rock; Pop; Jazz"}, []string{"Lennon; McCartney; Martin"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db, src := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, "song.mp3")
			writeFile(t, src, testaudio.BuildMP3("Song", "Alpha", "One", 1))
			tagFile(t, ctx, src, [][]string{append([]string{"GENRE"}, c.genres...), append([]string{"COMPOSER"}, c.composers...)})
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			shown := shownFields(t, ctx, db, "track", "genre", "composer")
			if shown["genre"] != "Rock; Pop" || shown["composer"] != "Lennon; McCartney" {
				t.Fatalf("the catalog shows %v, want both genres and both composers", shown)
			}
			pid := itemPIDByTitle(t, ctx, lib, "Song")
			if err := lib.EditFields(ctx, pid, map[string]string{"genre": shown["genre"] + "; Jazz", "composer": shown["composer"] + "; Martin"},
				waxbin.EditOptions{WriteBack: true}); err != nil {
				t.Fatalf("edit: %v", err)
			}
			for key, want := range map[string][]string{"GENRE": c.wantGenre, "COMPOSER": c.wantComp} {
				if got := rawTag(t, ctx, src, key); !slices.Equal(got, want) {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			if err := lib.EditFields(ctx, pid, map[string]string{"genre": "Rock"}, waxbin.EditOptions{WriteBack: true, Force: model.ForceAll}); err != nil {
				t.Fatalf("edit: %v", err)
			}
			if got := rawTag(t, ctx, src, "GENRE"); !slices.Equal(got, []string{"Rock"}) {
				t.Errorf("GENRE = %q once the others are taken off, want Rock alone", got)
			}
		})
	}
}

// TestARetitledBookStaysUnabridged: an audiobook's file says "(Unabridged)" after its title,
// which the catalog shows as the edition. A new title written to the file leaves that where
// it was, so a rescan finds the same book in the same edition.
func TestARetitledBookStaysUnabridged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db, src := filepath.Join(t.TempDir(), "catalog.db"), filepath.Join(root, "book.m4b")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Dune", Album: "Dune (Unabridged)", Artist: "Frank Herbert", AlbumArtist: "Frank Herbert"}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM playable_item"))
	for _, c := range [][2]string{{"Dune [Abridged]", "Dune [Abridged]"}, {"Dune (Unabridged)", "Dune (Unabridged)"}, {"Dune: Book One", "Dune: Book One (Unabridged)"}} {
		if err := lib.EditFields(ctx, pid, map[string]string{"title": c[0]}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
			t.Fatalf("edit: %v", err)
		}
		if got := fileTags(t, ctx, src).Album; got != c[1] {
			t.Errorf("ALBUM = %q after the title %q, want %q", got, c[0], c[1])
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil || v.Title != "Dune: Book One" || v.Edition != "Unabridged" {
		t.Errorf("the book after a rescan = %+v (err %v), want Dune: Book One, Unabridged", v, err)
	}
}

// TestAnArtistNamedLikeTwoReachesTheFile: "Tyler, The Creator" stated as two artists is one in
// the catalog once a person says so, though both read the same there. The write makes the
// file's two values one, and a rescan credits the one artist.
func TestAnArtistNamedLikeTwoReachesTheFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "song.mp3")
	writeCreditedSong(t, ctx, src, "Song", "One", 1, []string{"Tyler", "The Creator"}, nil)
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid, want := itemPIDByTitle(t, ctx, lib, "Song"), []string{"Tyler, The Creator"}
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleArtist, want, waxbin.CreditEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if got := fileTags(t, ctx, src).Artists; !slices.Equal(got, want) {
		t.Errorf("file credits %q, want %q", got, want)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleArtist); !slices.Equal(got, want) {
		t.Errorf("credited artists after the rescan = %q, want %q", got, want)
	}
}

// TestComposersSetByNameSurviveARescan: composers set name by name are written a value each,
// and a scan reading the file again finds them all.
func TestComposersSetByNameSurviveARescan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Song", "Alpha", "One", 1))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid, want := itemPIDByTitle(t, ctx, lib, "Song"), []string{"Lennon", "McCartney"}
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleComposer, want, waxbin.CreditEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if got := rawTag(t, ctx, src, "COMPOSER"); !slices.Equal(got, want) {
		t.Errorf("COMPOSER = %q, want a value for each of %q", got, want)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := creditNames(t, ctx, lib, pid, model.RoleComposer); !slices.Equal(got, want) {
		t.Errorf("composers after the rescan = %q, want %q", got, want)
	}
}
