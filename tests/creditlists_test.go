package tests

import (
	"context"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	waxlabel "github.com/colespringer/waxlabel"
)

// TestJoinedArtistIDsNameBothArtists: an ID3v2.3 file lists the ids of a joint credit in one
// value. Each artist takes its own, where one id beside two names said they were one artist.
func TestJoinedArtistIDsNameBothArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, joined := range []string{"/", "; "} {
		root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
		writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Alpha feat. Beta", Album: "One",
			TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Artist Id", Value: alphaMBID + joined + betaMBID}}}))
		lib := openManaged(t, ctx, db, root)
		scanLib(t, ctx, lib)
		if got := creditNames(t, ctx, lib, itemPIDByTitle(t, ctx, lib, "Song"), model.RoleArtist); !slices.Equal(got, []string{"Alpha", "Beta"}) {
			t.Errorf("joined by %q, the song credits %q, want Alpha and Beta", joined, got)
		}
		for name, want := range map[string]string{"Alpha": alphaMBID, "Beta": betaMBID} {
			if got := catalogScalar[string](t, ctx, db, "SELECT COALESCE(MAX(mbid), '') FROM artist WHERE name = ?", name); got != want {
				t.Errorf("joined by %q, %s's id = %q, want %s", joined, name, got, want)
			}
		}
	}
}

const gammaMBID = "c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"

// allTags reads every tag the file at path holds.
func allTags(t *testing.T, ctx context.Context, path string) map[string][]string {
	t.Helper()
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	out := map[string][]string{}
	for k, values := range doc.Tags().All() {
		out[string(k)] = values
	}
	return out
}

// artistIDs reads the MusicBrainz id of every artist in the catalog that has one, by name.
func artistIDs(t *testing.T, ctx context.Context, db string, names ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, n := range names {
		if id := catalogScalar[string](t, ctx, db, "SELECT COALESCE(MAX(mbid), '') FROM artist WHERE name = ?", n); id != "" {
			out[n] = id
		}
	}
	return out
}

// creditedLibrary is a library of one song with tags of its own beside a title and an album.
type creditedLibrary struct {
	lib  *waxbin.Library
	db   string
	path string
	item model.PID
}

func newCreditedLibrary(t *testing.T, ctx context.Context, name string, tags [][]string) creditedLibrary {
	t.Helper()
	root := t.TempDir()
	c := creditedLibrary{db: filepath.Join(t.TempDir(), "catalog.db"), path: filepath.Join(root, "song", name)}
	switch filepath.Ext(name) {
	case ".flac":
		writeFile(t, c.path, testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, time.Second)))
	case ".mp3":
		writeFile(t, c.path, testaudio.BuildMP3("x", "x", "x", 1))
	default:
		writeFile(t, c.path, testaudio.Fixture(t, "sample.m4a"))
	}
	tagFile(t, ctx, c.path, append([][]string{{"TITLE", "Song"}, {"ALBUM", "One"}}, tags...))
	c.lib = openManaged(t, ctx, c.db, root)
	scanLib(t, ctx, c.lib)
	c.item = model.PID(catalogScalar[string](t, ctx, c.db, "SELECT pid FROM playable_item"))
	return c
}

// edit sets fields on the song with write-back.
func (c creditedLibrary) edit(t *testing.T, ctx context.Context, fields map[string]string) {
	t.Helper()
	if err := c.lib.EditFields(ctx, c.item, fields, waxbin.EditOptions{Lock: model.LockOff, Force: model.ForceAll, WriteBack: true}); err != nil && !idsKeptOut(err) {
		t.Fatalf("edit %v: %v", fields, err)
	}
}

// want checks tags of the file, none for a key given no values.
func (c creditedLibrary) want(t *testing.T, ctx context.Context, step string, tags [][]string) {
	t.Helper()
	held := allTags(t, ctx, c.path)
	for _, kv := range tags {
		if got := held[kv[0]]; !slices.Equal(got, kv[1:]) {
			t.Errorf("%s: %s = %q, want %q", step, kv[0], got, kv[1:])
		}
	}
}

// taken counts what the catalog remembers of the file's credits.
func (c creditedLibrary) taken(t *testing.T, ctx context.Context) int {
	t.Helper()
	return catalogScalar[int](t, ctx, c.db, "SELECT COUNT(*) FROM file_credit_taken")
}

// TestARevertedCreditBringsItsListsBack: a review credits a download to somebody else, with
// write-back, and is taken back later. The ids and the lists of names in the file went with the
// people they were of, and every tag is as it was once those are credited again. The artist the
// edit renamed gave its id up, and has it back.
func TestARevertedCreditBringsItsListsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, artist string
		tags         [][]string
		credited     map[string]string // the artists that have an id, before and after
	}{
		{"a guest", "Alpha feat. Beta", [][]string{{"ARTIST", "Alpha feat. Beta"}, {"ARTISTS", "Alpha", "Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID},
			{"ALBUMARTIST", "Alpha"}, {"ALBUMARTISTS", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}},
			map[string]string{"Alpha": alphaMBID, "Beta": betaMBID}},
		{"two artists the catalog takes for one", "Alpha & Beta", [][]string{{"ARTIST", "Alpha & Beta"}, {"ARTISTS", "Alpha", "Beta"},
			{"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}, {"ALBUMARTIST", "Alpha & Beta"}, {"ALBUMARTISTS", "Alpha", "Beta"},
			{"MUSICBRAINZ_ALBUMARTISTID", alphaMBID, betaMBID}}, map[string]string{}},
		{"a singer who wrote and produced it", "Alpha", [][]string{{"ARTIST", "Alpha"}, {"ARTISTS", "Alpha"}, {"MUSICBRAINZ_ARTISTID", alphaMBID},
			{"ALBUMARTIST", "Alpha"}, {"ALBUMARTISTS", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}, {"LYRICIST", "Alpha"}, {"PRODUCER", "Alpha", "Beta"}},
			map[string]string{"Alpha": alphaMBID}},
	} {
		for _, file := range []string{"song.mp3", "song.flac", "song.m4a"} {
			t.Run(c.name+"/"+file, func(t *testing.T) {
				t.Parallel()
				l := newCreditedLibrary(t, ctx, file, c.tags)
				v, err := l.lib.Get(ctx, l.item)
				if err != nil {
					t.Fatal(err)
				}
				before := allTags(t, ctx, l.path)
				if got := artistIDs(t, ctx, l.db, "Alpha", "Beta", "Alpha & Beta"); !maps.Equal(got, c.credited) {
					t.Fatalf("artist ids as scanned = %v, want %v", got, c.credited)
				}
				l.edit(t, ctx, map[string]string{"artist": "Gamma", "album_artist": "Gamma"})
				l.want(t, ctx, "credited to another", [][]string{{"ARTIST", "Gamma"}, {"ARTISTS", "Gamma"}, {"MUSICBRAINZ_ARTISTID"},
					{"ALBUMARTIST", "Gamma"}, {"ALBUMARTISTS", "Gamma"}, {"MUSICBRAINZ_ALBUMARTISTID"}})
				for _, key := range []string{"ARTISTS", "ALBUMARTISTS"} {
					if got := itemTagValues(t, ctx, l.lib, l.item, key); !slices.Equal(got, []string{"Gamma"}) {
						t.Errorf("the catalog's %s = %q, want the file's Gamma", key, got)
					}
				}
				if got := artistIDs(t, ctx, l.db, "Gamma"); len(got) != 0 {
					t.Errorf("ids on the new artist = %v, want none", got)
				}
				l.edit(t, ctx, map[string]string{"artist": v.Artist, "album_artist": v.AlbumArtist})
				if after := allTags(t, ctx, l.path); !reflect.DeepEqual(after, before) {
					t.Errorf("tags after the revert = %q, want %q", after, before)
				}
				if got := artistIDs(t, ctx, l.db, "Alpha", "Beta", "Alpha & Beta"); !maps.Equal(got, c.credited) {
					t.Errorf("artist ids after the revert = %v, want %v", got, c.credited)
				}
				if n := l.taken(t, ctx); n != 0 {
					t.Errorf("still remembered after the revert: %d credits", n)
				}
				if _, err := l.lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
					t.Fatal(err)
				}
				if got := artistIDs(t, ctx, l.db, "Alpha", "Beta", "Alpha & Beta"); !maps.Equal(got, c.credited) {
					t.Errorf("artist ids after a rescan = %v, want %v", got, c.credited)
				}
			})
		}
	}
}

// TestACreditKeepsTheIDsOfWhoStays walks one song through edits of its artist. Each step has
// the ids and the names one by one the file is left with.
func TestACreditKeepsTheIDsOfWhoStays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newCreditedLibrary(t, ctx, "song.mp3", [][]string{{"ARTIST", "Alpha feat. Beta"}, {"ARTISTS", "Alpha", "Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}})
	for _, s := range []struct {
		artist     string
		names, ids []string
	}{
		{"Alpha", []string{"Alpha"}, []string{alphaMBID}},
		{"Beta feat. Alpha", []string{"Beta", "Alpha"}, []string{betaMBID, alphaMBID}},
		{"Alpha feat. Delta", []string{"Alpha", "Delta"}, nil},
		{"Beta", []string{"Beta"}, []string{betaMBID}},
		{"ALPHA vs. Beta", []string{"ALPHA", "Beta"}, []string{alphaMBID, betaMBID}},
	} {
		l.edit(t, ctx, map[string]string{"artist": s.artist})
		l.want(t, ctx, s.artist, [][]string{append([]string{"ARTISTS"}, s.names...), append([]string{"MUSICBRAINZ_ARTISTID"}, s.ids...)})
	}
}

// TestAnotherProgramsRetagIsTheFilesOwnWord: once another program rewrote a file, what WaxBin
// had taken off it is forgotten, so crediting the old artist again brings no id back.
func TestAnotherProgramsRetagIsTheFilesOwnWord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newCreditedLibrary(t, ctx, "song.mp3", [][]string{{"ARTIST", "Alpha"}, {"MUSICBRAINZ_ARTISTID", alphaMBID}})
	l.edit(t, ctx, map[string]string{"artist": "Gamma"})
	if n := l.taken(t, ctx); n != 1 {
		t.Fatalf("remembered %d credits, want the one", n)
	}
	tagFile(t, ctx, l.path, [][]string{{"COMMENT", "retagged elsewhere"}})
	scanLib(t, ctx, l.lib)
	l.edit(t, ctx, map[string]string{"artist": "Alpha"})
	l.want(t, ctx, "after the retag", [][]string{{"ARTIST", "Alpha"}, {"MUSICBRAINZ_ARTISTID"}})
}

// TestACatalogOnlyCreditLeavesTheFilesWord: a recredit made in the catalog alone and paid later
// takes the ids off then, and one taken back before it was paid leaves the file as it was and
// gives the artist the id the file has had all along.
func TestACatalogOnlyCreditLeavesTheFilesWord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, back := range []bool{false, true} {
		l := newCreditedLibrary(t, ctx, "song.mp3", [][]string{{"ARTIST", "Alpha"}, {"ARTISTS", "Alpha"}, {"MUSICBRAINZ_ARTISTID", alphaMBID}})
		if err := l.lib.EditFields(ctx, l.item, map[string]string{"artist": "Gamma"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
			t.Fatal(err)
		}
		if got := artistIDs(t, ctx, l.db, "Alpha", "Gamma"); len(got) != 0 {
			t.Fatalf("ids after the edit = %v; the test's premise is gone", got)
		}
		before := allTags(t, ctx, l.path)
		if back {
			l.edit(t, ctx, map[string]string{"artist": "Alpha"})
			if after := allTags(t, ctx, l.path); !reflect.DeepEqual(after, before) {
				t.Errorf("taken back, the file's tags = %q, want %q", after, before)
			}
			if got := artistIDs(t, ctx, l.db, "Alpha"); got["Alpha"] != alphaMBID {
				t.Errorf("taken back, Alpha's id = %q, want the file's", got["Alpha"])
			}
			continue
		}
		l.edit(t, ctx, map[string]string{"artist": "Gamma"})
		l.want(t, ctx, "paid later", [][]string{{"ARTIST", "Gamma"}, {"ARTISTS", "Gamma"}, {"MUSICBRAINZ_ARTISTID"}})
	}
}

// TestAnIDAPersonGaveGoesWithItsArtist: a song credited to an artist whose id a person set takes
// that id, over the one the file had for the name, and none for an artist held without one.
func TestAnIDAPersonGaveGoesWithItsArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, id string
		want     []string
	}{{"set", gammaMBID, []string{gammaMBID}}, {"held empty", "", nil}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			src := filepath.Join(root, "song.mp3")
			writeCreditedSong(t, ctx, src, "Song", "One", 1, []string{"Alpha", "Beta"}, []string{alphaMBID, betaMBID})
			writeCreditedSong(t, ctx, filepath.Join(root, "other.mp3"), "Other", "Two", 2, []string{"Alpha"}, nil)
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			if _, err := lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, db, "Alpha"), map[string]string{"mbid": c.id},
				waxbin.EntityEditOptions{Lock: model.LockOn}); err != nil {
				t.Fatal(err)
			}
			if err := lib.EditFields(ctx, itemPIDByTitle(t, ctx, lib, "Song"), map[string]string{"artist": "Alpha"},
				waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			if got := rawTag(t, ctx, src, meta.ArtistIDTagKey); !slices.Equal(got, c.want) {
				t.Errorf("ids = %q, want %q", got, c.want)
			}
		})
	}
}

// TestTheListOfNamesFollowsARespelling: an edit that respells an artist, and a rename of the
// artist, change the names a file lists one by one and leave the ids. A file with no such list
// is given none, and one the catalog holds locked stays.
func TestTheListOfNamesFollowsARespelling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tags := func(each bool) [][]string {
		out := [][]string{{"ARTIST", "Beyonce feat. Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}, {"ALBUMARTIST", "Beyonce"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}}
		if each {
			out = append(out, []string{"ARTISTS", "Beyonce", "Beta"}, []string{"ALBUMARTISTS", "Beyonce"})
		}
		return out
	}
	rename := func(t *testing.T, l creditedLibrary, to string) {
		if _, err := l.lib.RenameEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, l.db, "Beyonce"), map[string]string{"name": to}, waxbin.RenameOptions{WriteBack: true}); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(t *testing.T, l creditedLibrary, to string) {
		l.edit(t, ctx, map[string]string{"artist": to + " feat. Beta", "album_artist": to})
	}
	for _, c := range []struct {
		name, to     string
		each, locked bool
		change       func(t *testing.T, l creditedLibrary, to string)
	}{
		{"an edit", "Beyonc\u00e9", true, false, edit},
		{"a rename", "Queen B", true, false, rename},
		{"a file without the list", "Queen B", false, false, rename},
		{"a list held in the catalog", "Queen B", true, true, rename},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l := newCreditedLibrary(t, ctx, "song.flac", tags(c.each))
			if c.locked {
				for _, f := range []string{"tag.ARTISTS", "tag.ALBUMARTISTS"} {
					if err := l.lib.Lock(ctx, l.item, waxbin.LockOptions{}, f); err != nil {
						t.Fatal(err)
					}
				}
			}
			c.change(t, l, c.to)
			each, albumEach := []string{"ARTISTS", c.to, "Beta"}, []string{"ALBUMARTISTS", c.to}
			if c.locked {
				each, albumEach = []string{"ARTISTS", "Beyonce", "Beta"}, []string{"ALBUMARTISTS", "Beyonce"}
			}
			if !c.each {
				each, albumEach = each[:1], albumEach[:1]
			}
			l.want(t, ctx, c.name, [][]string{{"ARTIST", c.to + " feat. Beta"}, {"ALBUMARTIST", c.to}, each, albumEach,
				{"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})
		})
	}
}

// TestAnAlbumsNewArtistAndTheOldID: an album given another album artist renames the one it had
// where nothing else is theirs, and the file's id is still the artist's. One with songs besides
// stays who they are, and their id does not go to the new artist.
func TestAnAlbumsNewArtistAndTheOldID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		songs int
		want  []string
	}{{"of this album alone", 1, []string{alphaMBID}}, {"of another album too", 2, nil}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			path := func(i int) string { return filepath.Join(root, "album"+string(rune('0'+i)), "song.mp3") }
			for i := range c.songs {
				n := string(rune('0' + i))
				writeCreditedSong(t, ctx, path(i), "Song"+n, "Album"+n, byte(i+1), []string{"Guest"}, nil)
				tagFile(t, ctx, path(i), [][]string{{"ALBUMARTIST", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})
			}
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			if _, err := lib.RenameEntity(ctx, model.MergeAlbum, albumPIDByTitle(t, ctx, db, "Album0"), map[string]string{"album_artist": "Gamma"},
				waxbin.RenameOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			if got := rawTag(t, ctx, path(0), "ALBUMARTIST"); !slices.Equal(got, []string{"Gamma"}) {
				t.Errorf("ALBUMARTIST = %q, want Gamma", got)
			}
			if got := rawTag(t, ctx, path(0), meta.AlbumArtistIDTagKey); !slices.Equal(got, c.want) {
				t.Errorf("album artist ids = %q beside Gamma, want %q", got, c.want)
			}
		})
	}
}

// TestAJointCreditToldApartKeepsBothIDs: "Alpha & Beta" is one artist to the catalog until a
// person credits the two. The file listed both ids, and both artists have theirs.
func TestAJointCreditToldApartKeepsBothIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newCreditedLibrary(t, ctx, "song.mp3", [][]string{{"ARTIST", "Alpha & Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}})
	if _, _, err := l.lib.SetCredits(ctx, l.item, model.RoleArtist, []string{"Alpha", "Beta"}, waxbin.CreditEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	l.want(t, ctx, "told apart", [][]string{{"ARTIST", "Alpha", "Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}})
	if got, want := artistIDs(t, ctx, l.db, "Alpha", "Beta"), map[string]string{"Alpha": alphaMBID, "Beta": betaMBID}; !maps.Equal(got, want) {
		t.Errorf("artist ids = %v, want %v", got, want)
	}
}

// TestAListOfNamesComesBackThroughTwoEdits: a file with no ids names both people of "Gamma and
// Delta" one by one. Credited to three people and then to one, and to the first two again, it
// still tells the two apart.
func TestAListOfNamesComesBackThroughTwoEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCreditedLibrary(t, ctx, "song.flac", [][]string{{"ARTIST", "Gamma and Delta"}, {"ARTISTS", "Gamma", "Delta"}})
	if _, _, err := c.lib.SetCredits(ctx, c.item, model.RoleArtist, []string{"Alpha", "Gamma", "Delta"}, waxbin.CreditEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	c.want(t, ctx, "to three", [][]string{{"ARTISTS", "Alpha", "Gamma", "Delta"}})
	c.edit(t, ctx, map[string]string{"artist": "X"})
	c.want(t, ctx, "to one", [][]string{{"ARTISTS", "X"}})
	c.edit(t, ctx, map[string]string{"artist": "Gamma and Delta"})
	c.want(t, ctx, "back", [][]string{{"ARTISTS", "Gamma", "Delta"}})
}

// TestARenamedGuestLeavesTheOthersToldApart: a Picard file names all three of "Alpha & Beta feat.
// Gamma" one by one beside their ids. The guest renamed, and then a slip in the joint name put
// right, the list still has a name for each id.
func TestARenamedGuestLeavesTheOthersToldApart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ids := []string{"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID, gammaMBID}
	c := newCreditedLibrary(t, ctx, "song.flac", [][]string{{"ARTIST", "Alpha & Betta feat. Gamma"}, {"ARTISTS", "Alpha", "Betta", "Gamma"}, ids})
	for _, r := range []struct {
		from, to string
		artist   string
		each     []string
	}{
		{"Gamma", "Delta", "Alpha & Betta feat. Delta", []string{"Alpha", "Betta", "Delta"}},
		{"Alpha & Betta", "Alpha & Beta", "Alpha & Beta feat. Delta", []string{"Alpha", "Beta", "Delta"}},
	} {
		if _, err := c.lib.RenameEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, c.db, r.from), map[string]string{"name": r.to},
			waxbin.RenameOptions{WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		c.want(t, ctx, r.from+" renamed "+r.to, [][]string{{"ARTIST", r.artist}, append([]string{"ARTISTS"}, r.each...), ids})
	}
}

// TestAnIDOutlivesTheNameItMovedTo: a song keeps its id through a rename of its artist, and
// through a credit to the other of two artists with one id. Credited to the first name again, by
// an edit of the song, it has the id beside that one.
func TestAnIDOutlivesTheNameItMovedTo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := []string{"MUSICBRAINZ_ARTISTID", alphaMBID}
	for _, renamed := range []bool{true, false} {
		c := newCreditedLibrary(t, ctx, "song.flac", [][]string{{"ARTIST", "Alpha"}, id, {"ALBUMARTIST", "The Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})
		if renamed {
			if _, err := c.lib.RenameEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, c.db, "Alpha"), map[string]string{"name": "Zeta"},
				waxbin.RenameOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
		} else {
			c.edit(t, ctx, map[string]string{"artist": "The Alpha"})
		}
		c.want(t, ctx, "moved", [][]string{id})
		c.edit(t, ctx, map[string]string{"artist": "Alpha"})
		c.want(t, ctx, "credited to Alpha again", [][]string{{"ARTIST", "Alpha"}, id})
		if got := artistIDs(t, ctx, c.db, "Alpha")["Alpha"]; got != alphaMBID {
			t.Errorf("renamed %v: Alpha's id = %q, want it back", renamed, got)
		}
	}
}

// TestANameInBothCreditsIsOneArtist: a file names Alpha in both credits. An album artist corrected
// from Various Artists takes the id the artist has, and an artist renamed by mistake and put right
// by an edit of the song has it again in both.
func TestANameInBothCreditsIsOneArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	various := newCreditedLibrary(t, ctx, "song.flac", [][]string{{"ARTIST", "Alpha"}, {"MUSICBRAINZ_ARTISTID", alphaMBID}, {"ALBUMARTIST", "Various Artists"}})
	various.edit(t, ctx, map[string]string{"album_artist": "Alpha"})
	various.want(t, ctx, "the album artist corrected", [][]string{{"ALBUMARTIST", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})

	// The artist's own id was taken off by then, and the album artist takes it all the same.
	gone := newCreditedLibrary(t, ctx, "song.flac", [][]string{{"ARTIST", "Alpha"}, {"MUSICBRAINZ_ARTISTID", alphaMBID}, {"ALBUMARTIST", "Various Artists"}})
	gone.edit(t, ctx, map[string]string{"artist": "Gamma"})
	gone.edit(t, ctx, map[string]string{"album_artist": "Alpha"})
	gone.want(t, ctx, "the album artist corrected after the artist", [][]string{{"MUSICBRAINZ_ARTISTID"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})

	tags := [][]string{{"ARTIST", "Alpha feat. Beta"}, {"ARTISTS", "Alpha", "Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID},
		{"ALBUMARTIST", "Alpha"}, {"ALBUMARTISTS", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}}
	renamed := newCreditedLibrary(t, ctx, "song.flac", tags)
	if _, err := renamed.lib.RenameEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, renamed.db, "Alpha"), map[string]string{"name": "Zeta"},
		waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	renamed.want(t, ctx, "renamed", [][]string{{"ARTISTS", "Zeta", "Beta"}, tags[2], {"ALBUMARTIST", "Zeta"}, tags[5]})
	renamed.edit(t, ctx, map[string]string{"artist": "Alpha feat. Beta", "album_artist": "Alpha"})
	renamed.want(t, ctx, "put right", tags)
}

// TestAGuestsIDOutlastsTwoCredits: Alpha's wrong id is taken off "Alpha feat. Beta", which takes
// Beta's along since a list is whole or nothing. Credited to somebody else and then to Beta
// alone, the song has Beta's id again.
func TestAGuestsIDOutlastsTwoCredits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCreditedLibrary(t, ctx, "song.flac", [][]string{{"ARTIST", "Alpha feat. Beta"}, {"ARTISTS", "Alpha", "Beta"}, {"MUSICBRAINZ_ARTISTID", alphaMBID, betaMBID}})
	if _, err := c.lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, c.db, "Alpha"), map[string]string{"mbid": ""}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	c.want(t, ctx, "Alpha's id taken back", [][]string{{"MUSICBRAINZ_ARTISTID"}})
	c.edit(t, ctx, map[string]string{"artist": "Zeta"})
	c.edit(t, ctx, map[string]string{"artist": "Beta"})
	c.want(t, ctx, "credited to Beta", [][]string{{"ARTISTS", "Beta"}, {"MUSICBRAINZ_ARTISTID", betaMBID}})
}

// TestABooksAuthorComesBackFromItsArtist: a book's file with no album artist states its author, and
// the id, in the artist. Another author goes into an album artist of the file's own, and the first
// one credited again has the id there and in the catalog.
func TestABooksAuthorComesBackFromItsArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCreditedLibrary(t, ctx, "book.m4b", [][]string{{"ARTIST", "Alpha"}, {"MUSICBRAINZ_ARTISTID", alphaMBID}})
	c.edit(t, ctx, map[string]string{"author": "Gamma"})
	c.want(t, ctx, "another author", [][]string{{"ALBUMARTIST", "Gamma"}, {"MUSICBRAINZ_ALBUMARTISTID"}})
	c.edit(t, ctx, map[string]string{"author": "Alpha"})
	c.want(t, ctx, "back", [][]string{{"ALBUMARTIST", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}, {"MUSICBRAINZ_ARTISTID", alphaMBID}})
	if got := artistIDs(t, ctx, c.db, "Alpha"); got["Alpha"] != alphaMBID {
		t.Errorf("the author's id = %q, want it back", got["Alpha"])
	}
}

// TestABooksAuthorTakesItsListsAlong: an audiobook tagged with its author's id and ALBUMARTISTS
// is given another author, and later its own again.
func TestABooksAuthorTakesItsListsAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newCreditedLibrary(t, ctx, "book.m4b", [][]string{{"ALBUMARTIST", "Alpha & Beta"}, {"ALBUMARTISTS", "Alpha", "Beta"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID, betaMBID}})
	before := allTags(t, ctx, l.path)
	l.edit(t, ctx, map[string]string{"author": "Gamma"})
	l.want(t, ctx, "another author", [][]string{{"ALBUMARTIST", "Gamma"}, {"ALBUMARTISTS", "Gamma"}, {"MUSICBRAINZ_ALBUMARTISTID"}})
	l.edit(t, ctx, map[string]string{"author": "Alpha & Beta"})
	if after := allTags(t, ctx, l.path); !reflect.DeepEqual(after, before) {
		t.Errorf("tags after the revert = %q, want %q", after, before)
	}
	if got, want := artistIDs(t, ctx, l.db, "Alpha", "Beta"), map[string]string{"Alpha": alphaMBID, "Beta": betaMBID}; !maps.Equal(got, want) {
		t.Errorf("the authors' ids after the revert = %v, want %v", got, want)
	}
}

// TestOrganizePutsAnAlbumArtistsListsBack: organize writes the album artist the catalog holds,
// catalog-only edits included. The lists beside it go with a recredit and come back with a
// revert, as they do for an edit with write-back.
func TestOrganizePutsAnAlbumArtistsListsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeCreditedSong(t, ctx, src, "Song", "One", 1, []string{"Guest"}, nil)
	tagFile(t, ctx, src, [][]string{{"ALBUMARTIST", "Alpha"}, {"ALBUMARTISTS", "Alpha"}, {"MUSICBRAINZ_ALBUMARTISTID", alphaMBID}})
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Profiles: []config.ProfileDef{{Name: "mine", Music: "{albumartist}/{title}.{ext}", TagWrite: true}},
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "mine"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	item := itemPIDByTitle(t, ctx, lib, "Song")
	for _, s := range []struct {
		artist string
		ids    []string
	}{{"Gamma", nil}, {"Alpha", []string{alphaMBID}}} {
		if err := lib.EditFields(ctx, item, map[string]string{"album_artist": s.artist}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
			t.Fatal(err)
		}
		plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != 1 {
			t.Fatalf("organize = %+v (err %v), want the song moved", rep, err)
		}
		dst := filepath.Join(root, s.artist, "Song.mp3")
		if got := rawTag(t, ctx, dst, meta.AlbumArtistIDTagKey); !slices.Equal(got, s.ids) {
			t.Errorf("album artist %s: ids = %q, want %q", s.artist, got, s.ids)
		}
		if got := rawTag(t, ctx, dst, "ALBUMARTISTS"); !slices.Equal(got, []string{s.artist}) {
			t.Errorf("album artist %s: ALBUMARTISTS = %q", s.artist, got)
		}
	}
	if got := artistIDs(t, ctx, db, "Alpha"); got["Alpha"] != alphaMBID {
		t.Errorf("Alpha's id = %q after the revert, want it back", got["Alpha"])
	}
	// An id taken off the artist goes in beside the same name as the album artist.
	taken := []string{"MUSICBRAINZ_ARTISTID", betaMBID}
	tagFile(t, ctx, filepath.Join(root, "Alpha", "Song.mp3"), [][]string{{"ARTIST", "Beta"}, taken})
	scanLib(t, ctx, lib)
	if err := lib.EditFields(ctx, item, map[string]string{"artist": "Guest"}, waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, item, map[string]string{"album_artist": "Beta"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
		t.Fatal(err)
	}
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if got := rawTag(t, ctx, filepath.Join(root, "Beta", "Song.mp3"), meta.AlbumArtistIDTagKey); !slices.Equal(got, taken[1:]) {
		t.Errorf("album artist Beta: ids = %q, want the one taken off the artist", got)
	}
	// The list stays where the catalog holds it as a tag of its own.
	if err := lib.Lock(ctx, item, waxbin.LockOptions{}, "tag.ALBUMARTISTS"); err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, item, map[string]string{"album_artist": "Delta"}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
		t.Fatal(err)
	}
	if plan, err = lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if got := rawTag(t, ctx, filepath.Join(root, "Delta", "Song.mp3"), "ALBUMARTISTS"); !slices.Equal(got, []string{"Beta"}) {
		t.Errorf("held ALBUMARTISTS = %q, want it left alone", got)
	}
}
