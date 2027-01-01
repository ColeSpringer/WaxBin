package scan

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
)

// artistCalls counts what the pass over artists' pictures asks of the catalog.
type artistCalls struct {
	model.Catalog
	owners, writes int
}

func (c *artistCalls) ArtistFolderOwner(ctx context.Context, lib int64, root, folder string) (*model.ArtistFolder, error) {
	c.owners++
	return c.Catalog.ArtistFolderOwner(ctx, lib, root, folder)
}

func (c *artistCalls) SetArtistFolderArt(ctx context.Context, in model.ArtistFolderArtInput) (bool, error) {
	c.writes++
	return c.Catalog.SetArtistFolderArt(ctx, in)
}

func (c *artistCalls) ClearArtistFolderArt(ctx context.Context, id int64, role model.ArtRole) (bool, error) {
	c.writes++
	return c.Catalog.ClearArtistFolderArt(ctx, id, role)
}

// artistTree is a library on disk and its catalog. A picture is told by its width, which
// each test picks.
type artistTree struct {
	st    *sqlite.Store
	lib   *model.Library
	sc    *Scanner
	calls *artistCalls
	root  string
	seed  byte
	refs  map[string]model.EntityRef // the artists found so far, whom the listing drops with their last song
}

func newArtistTree(t *testing.T) *artistTree {
	t.Helper()
	st, lib, sc, _, root := fastPathFixture(t)
	a := &artistTree{st: st, lib: lib, calls: &artistCalls{Catalog: st}, root: root, refs: map[string]model.EntityRef{}}
	a.sc = New(a.calls, sc.reader, sc.log)
	return a
}

// beside is a second library in the same catalog.
func (a *artistTree) beside(t *testing.T) *artistTree {
	t.Helper()
	root := t.TempDir()
	lib, err := a.st.EnsureLibrary(context.Background(), &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeInPlace, Profile: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	return &artistTree{st: a.st, lib: lib, sc: a.sc, calls: a.calls, root: root, seed: 100, refs: a.refs}
}

func (a *artistTree) path(rel string) string { return filepath.Join(a.root, filepath.FromSlash(rel)) }

// song writes a track at rel by an album artist, its album named for its folder.
func (a *artistTree) song(t *testing.T, rel, albumArtist string) {
	t.Helper()
	a.tagged(t, rel, testaudio.MP3Spec{Artist: albumArtist, AlbumArtist: albumArtist})
}

func (a *artistTree) tagged(t *testing.T, rel string, spec testaudio.MP3Spec) {
	t.Helper()
	a.seed++
	path := a.path(rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	spec.Title, spec.Album = fmt.Sprintf("Song %d", a.seed), filepath.Base(filepath.Dir(path))
	spec.Audio = testaudio.AudioWithSeed(a.seed)
	writeMP3Raw(t, path, testaudio.BuildMP3FromSpec(spec))
}

// picture writes a picture of the given width at rel.
func (a *artistTree) picture(t *testing.T, rel string, width int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(a.path(rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	writeJPEG(t, a.path(rel), width, width)
}

func (a *artistTree) remove(t *testing.T, rel string) {
	t.Helper()
	if err := os.Remove(a.path(rel)); err != nil {
		t.Fatal(err)
	}
}

// scan scans the library, or a folder of it, asserting how many artist pictures it moved,
// and that it wrote to the catalog for those alone.
func (a *artistTree) scan(t *testing.T, sub string, moved int) {
	t.Helper()
	a.calls.writes = 0
	res, err := a.sc.Scan(context.Background(), Request{Library: a.lib, SubPath: filepath.FromSlash(sub)}, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.ArtistArt != moved {
		t.Fatalf("the scan moved %d artist pictures, want %d", res.ArtistArt, moved)
	}
	if a.calls.writes != moved {
		t.Fatalf("the scan wrote %d artist pictures to move %d", a.calls.writes, moved)
	}
}

func (a *artistTree) artist(t *testing.T, name string) model.EntityRef {
	t.Helper()
	page, err := a.st.EntityPage(context.Background(), "artist", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range page.Entities {
		a.refs[e.Name] = model.EntityRef{Type: model.ArtArtist, PID: e.PID}
	}
	if ref, ok := a.refs[name]; ok {
		return ref
	}
	t.Fatalf("no artist %q", name)
	return model.EntityRef{}
}

// pictures reads an artist's pictures, the width in each role.
func (a *artistTree) pictures(t *testing.T, name string) map[model.ArtRole]int {
	t.Helper()
	roles, err := a.st.ArtRoles(context.Background(), a.artist(t, name))
	if err != nil {
		t.Fatal(err)
	}
	out := map[model.ArtRole]int{}
	for _, r := range roles {
		if r.SourceHash != "" {
			out[r.Role] = r.Width
		}
	}
	return out
}

const front, background = model.ArtRoleFront, model.ArtRoleBackground

// want asserts an artist's pictures, by width.
func (a *artistTree) want(t *testing.T, name string, want map[model.ArtRole]int) {
	t.Helper()
	if got := a.pictures(t, name); !maps.Equal(got, want) {
		t.Errorf("%s's pictures = %v, want %v", name, got, want)
	}
}

// TestWhosePictureAFolderHolds: which artist, if any, takes the pictures of a folder.
func TestWhosePictureAFolderHolds(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		songs    map[string]string // path to album artist
		pictures map[string]int
		want     map[string]map[model.ArtRole]int
	}{
		{"an artist's folder above the albums",
			map[string]string{"Queen/Jazz/1.mp3": "Queen", "Queen/The Game/1.mp3": "Queen", "Muse/Absolution/1.mp3": "Muse"},
			map[string]int{"Queen/folder.jpg": 20, "Queen/fanart.jpg": 30, "Queen/Jazz/folder.jpg": 40},
			map[string]map[model.ArtRole]int{"Queen": {front: 20, background: 30}, "Muse": {}}},
		{"names in any case, the artist's own first",
			map[string]string{"Queen/Jazz/1.mp3": "Queen"},
			map[string]int{"Queen/Folder.JPG": 20, "Queen/ARTIST.png": 21, "Queen/Backdrop.jpeg": 30, "Queen/fanart.webp.jpg": 32, "Queen/FanArt.png": 31},
			map[string]map[model.ArtRole]int{"Queen": {front: 21, background: 31}}},
		{"an album folder straight under the root",
			map[string]string{"Queen - Jazz/1.mp3": "Queen"},
			map[string]int{"Queen - Jazz/folder.jpg": 20, "Queen - Jazz/fanart.jpg": 30},
			map[string]map[model.ArtRole]int{"Queen": {}}},
		{"an album in disc folders",
			map[string]string{"Queen/Live/CD1/1.mp3": "Queen", "Queen/Live/CD2/1.mp3": "Queen"},
			map[string]int{"Queen/folder.jpg": 20, "Queen/Live/folder.jpg": 40, "Queen/Live/fanart.jpg": 41},
			map[string]map[model.ArtRole]int{"Queen": {front: 20}}},
		{"loose songs beside a picture named for the artist",
			map[string]string{"Queen/1.mp3": "Queen", "Queen/Jazz/1.mp3": "Queen"},
			map[string]int{"Queen/artist.jpg": 20, "Queen/folder.jpg": 21, "Queen/fanart.jpg": 30},
			map[string]map[model.ArtRole]int{"Queen": {front: 20}}},
		{"loose songs beside a folder picture",
			map[string]string{"Queen/1.mp3": "Queen", "Queen/Jazz/1.mp3": "Queen"},
			map[string]int{"Queen/folder.jpg": 21},
			map[string]map[model.ArtRole]int{"Queen": {}}},
		{"a collaboration in the folder of one of them",
			map[string]string{"Jay-Z/The Blueprint/1.mp3": "Jay-Z", "Jay-Z/Collision Course/1.mp3": "Linkin Park"},
			map[string]int{"Jay-Z/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"Jay-Z": {front: 20}, "Linkin Park": {}}},
		{"a joint credit in the folder of one of them",
			map[string]string{"Alicia Keys/Duets/1.mp3": "Jay-Z feat. Alicia Keys"},
			map[string]int{"Alicia Keys/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"Alicia Keys": {front: 20}, "Jay-Z": {}}},
		{"a joint credit in a folder named for both",
			map[string]string{"Jay-Z with Alicia/Duets/1.mp3": "Jay-Z feat. Alicia Keys"},
			map[string]int{"Jay-Z with Alicia/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"Alicia Keys": {}, "Jay-Z": {}}},
		{"a folder spelled another way than its one artist",
			map[string]string{"Beatles, The/Help/1.mp3": "The Beatles"},
			map[string]int{"Beatles, The/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"The Beatles": {front: 20}}},
		{"two artists in a folder named for neither",
			map[string]string{"Rock/Queen/Jazz/1.mp3": "Queen", "Rock/Muse/Absolution/1.mp3": "Muse"},
			map[string]int{"Rock/folder.jpg": 20, "Rock/artist.jpg": 21},
			map[string]map[model.ArtRole]int{"Queen": {}, "Muse": {}}},
		{"the library's root",
			map[string]string{"Queen/Jazz/1.mp3": "Queen"},
			map[string]int{"folder.jpg": 20, "artist.jpg": 21, "fanart.jpg": 30},
			map[string]map[model.ArtRole]int{"Queen": {}}},
		{"a box set inside the artist's folder",
			map[string]string{"Queen/The Box/Disc One - Queen/1.mp3": "Queen", "Queen/The Box/Disc Two - Queen II/1.mp3": "Queen", "Queen/Jazz/1.mp3": "Queen"},
			map[string]int{"Queen/The Box/folder.jpg": 40, "Queen/The Box/fanart.jpg": 41},
			map[string]map[model.ArtRole]int{"Queen": {}}},
		{"a box set named as the artist is",
			map[string]string{"Metallica/Metallica/Disc One - Live/1.mp3": "Metallica", "Metallica/Metallica/Disc Two - Demos/1.mp3": "Metallica"},
			map[string]int{"Metallica/Metallica/folder.jpg": 40},
			map[string]map[model.ArtRole]int{"Metallica": {}}},
		{"a picture named for the artist in a box set",
			map[string]string{"Queen/The Box/Disc One - Queen/1.mp3": "Queen"},
			map[string]int{"Queen/The Box/folder.jpg": 40, "Queen/The Box/artist.jpg": 20},
			map[string]map[model.ArtRole]int{"Queen": {front: 20}}},
		{"a member's folder inside the band's",
			map[string]string{"Queen/Jazz/1.mp3": "Queen", "Queen/Brian May/Back to the Light/1.mp3": "Brian May"},
			map[string]int{"Queen/folder.jpg": 20, "Queen/Brian May/folder.jpg": 21},
			map[string]map[model.ArtRole]int{"Queen": {front: 20}, "Brian May": {front: 21}}},
		{"an artist's folder under a letter of its own",
			map[string]string{"B/Beatles, The/Help/1.mp3": "The Beatles"},
			map[string]int{"B/Beatles, The/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"The Beatles": {front: 20}}},
		{"the upper of two folders",
			map[string]string{"Queen/Albums/Jazz/1.mp3": "Queen"},
			map[string]int{"Queen/folder.jpg": 20, "Queen/Albums/artist.jpg": 21},
			map[string]map[model.ArtRole]int{"Queen": {front: 20}}},
		{"a genre's folder above the one artist in it",
			map[string]string{"Rock/Queen/Jazz/1.mp3": "Queen"},
			map[string]int{"Rock/folder.jpg": 50, "Rock/fanart.jpg": 51, "Rock/Queen/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"Queen": {front: 20}}},
		{"a composer's folder with one performer",
			map[string]string{"Bach/Goldberg Variations/1.mp3": "Glenn Gould"},
			map[string]int{"Bach/folder.jpg": 50},
			map[string]map[model.ArtRole]int{"Glenn Gould": {}}},
		{"a letter that is a word of the artist's name",
			map[string]string{"T/Green Onions/1.mp3": "Booker T"},
			map[string]int{"T/folder.jpg": 50},
			map[string]map[model.ArtRole]int{"Booker T": {}}},
		{"a set straight under the root, its discs in folders of their own",
			map[string]string{"Queen - Live/Digital Media 01/1.mp3": "Queen", "Queen - Live/Digital Media 02/1.mp3": "Queen"},
			map[string]int{"Queen - Live/folder.jpg": 40},
			map[string]map[model.ArtRole]int{"Queen": {}}},
		{"a collaboration in a folder with the article last",
			map[string]string{"Beatles, The/Help/1.mp3": "The Beatles", "Beatles, The/In the Beginning/1.mp3": "Tony Sheridan",
				"Beatles, The/Hamburg/1.mp3": "Tony Sheridan feat. The Beatles"},
			map[string]int{"Beatles, The/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"The Beatles": {front: 20}, "Tony Sheridan": {}}},
		{"only a joint credit in a folder with the article last",
			map[string]string{"Beatles, The/Hamburg/1.mp3": "Tony Sheridan feat. The Beatles"},
			map[string]int{"Beatles, The/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"The Beatles": {front: 20}, "Tony Sheridan": {}}},
		{"a folder two artists' names both say",
			map[string]string{"Smiths, The [UK]/Meat/1.mp3": "The Smiths", "Smiths, The [UK]/Other/1.mp3": "Smiths"},
			map[string]int{"Smiths, The [UK]/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"The Smiths": {}, "Smiths": {}}},
		{"a folder with the last name first",
			map[string]string{"Bowie, David/Low/1.mp3": "David Bowie"},
			map[string]int{"Bowie, David/folder.jpg": 20},
			map[string]map[model.ArtRole]int{"David Bowie": {front: 20}}},
		{"a folder that says more in brackets",
			map[string]string{"Queen (UK)/Jazz/1.mp3": "Queen", "Simon and Garfunkel [1964-1970]/Bookends/1.mp3": "Simon & Garfunkel"},
			map[string]int{"Queen (UK)/folder.jpg": 20, "Simon and Garfunkel [1964-1970]/folder.jpg": 21},
			map[string]map[model.ArtRole]int{"Queen": {front: 20}, "Simon & Garfunkel": {front: 21}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			a := newArtistTree(t)
			for rel, by := range c.songs {
				a.song(t, rel, by)
			}
			moved := 0
			for rel, w := range c.pictures {
				a.picture(t, rel, w)
			}
			for _, roles := range c.want {
				moved += len(roles)
			}
			a.scan(t, "", moved)
			for name, want := range c.want {
				a.want(t, name, want)
			}
			a.scan(t, "", 0)
			for name, want := range c.want {
				a.want(t, name, want)
			}
		})
	}
}

// TestAFolderNamedByAnAlias: a folder named as MusicBrainz also knows the artist is the
// artist's.
func TestAFolderNamedByAnAlias(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newArtistTree(t)
	a.song(t, "Tokyo Jihen/Kyoiku/1.mp3", "\u6771\u4eac\u4e8b\u5909")
	a.picture(t, "Tokyo Jihen/folder.jpg", 20)
	a.scan(t, "", 0)
	due, err := a.st.ArtistsNeedingArtBackfill(ctx, model.EnrichQueueOptions{}, 0, 10, model.ArtSlots{Front: true}, nil)
	if err != nil || len(due) != 1 {
		t.Fatalf("queue = %+v (err %v), want the one artist", due, err)
	}
	if err := a.st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{ArtistID: due[0].ID, PID: due[0].PID, Matched: true,
		Aliases: []string{"Tokyo Jihen"}}); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 1)
}

// TestSongsWithNoAlbumArtist: a folder of songs that name no album artist goes by their own
// artist, when that is one.
func TestSongsWithNoAlbumArtist(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.tagged(t, "Britpop/Pulp/1.mp3", testaudio.MP3Spec{Artist: "Pulp"})
	a.tagged(t, "Britpop/Blur/1.mp3", testaudio.MP3Spec{Artist: "Blur"})
	a.tagged(t, "Suede/Tape/1.mp3", testaudio.MP3Spec{Artist: "Suede"})
	a.tagged(t, "Unknown/Tape/1.mp3", testaudio.MP3Spec{})
	for _, dir := range []string{"Britpop", "Suede", "Unknown"} {
		a.picture(t, dir+"/folder.jpg", 20)
	}
	a.scan(t, "", 1)
	a.want(t, "Suede", map[model.ArtRole]int{front: 20})
	a.want(t, "Pulp", map[model.ArtRole]int{})
	a.want(t, "Blur", map[model.ArtRole]int{})
}

// TestAnAuthorsFolderIsNoArtists: a folder with an audiobook under it gives nobody a
// picture.
func TestAnAuthorsFolderIsNoArtists(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.song(t, "Stephen Fry/Songs/1.mp3", "Stephen Fry")
	book := a.path("Stephen Fry/Mythos/1.mp3")
	if err := os.MkdirAll(filepath.Dir(book), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMP3Raw(t, book, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "One", Artist: "Stephen Fry", AlbumArtist: "Stephen Fry",
		Album: "Mythos", Genre: "Audiobook", Audio: testaudio.AudioWithSeed(200)}))
	a.picture(t, "Stephen Fry/folder.jpg", 20)
	a.scan(t, "", 0)
	a.want(t, "Stephen Fry", map[model.ArtRole]int{})
}

// TestAnArtistsPictureFollowsItsFile: a changed picture is read, one that is not is left
// alone, and one that is gone is taken back, the providers then being asked again.
func TestAnArtistsPictureFollowsItsFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newArtistTree(t)
	a.song(t, "Queen/Jazz/1.mp3", "Queen")
	a.scan(t, "", 0)
	queued := func() int {
		t.Helper()
		due, err := a.st.ArtistsNeedingArtBackfill(ctx, model.EnrichQueueOptions{}, 0, 10, model.ArtSlots{Front: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range due {
			if err := a.st.ApplyArtistArtBackfill(ctx, model.ArtistArtBackfill{ArtistID: d.ID, PID: d.PID, Front: model.ArtHalf{Asked: true}}); err != nil {
				t.Fatal(err)
			}
		}
		return len(due)
	}
	if n := queued(); n != 1 {
		t.Fatalf("%d artists are asked about before any picture, want Queen", n)
	}
	a.picture(t, "Queen/folder.jpg", 20)
	a.scan(t, "", 1)
	since, err := a.st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Other bytes under the size and time it had are what a scan takes for no change.
	path := a.path("Queen/folder.jpg")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, info.Size()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	if changes, err := a.st.ChangesSince(ctx, since); err != nil || len(changes) != 0 {
		t.Errorf("a scan that found nothing new logged %+v (err %v)", changes, err)
	}

	// Caught mid-copy, a changed file is no picture yet, and the old one stands.
	if err := os.WriteFile(path, []byte("\xff\xd8\xff"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	a.picture(t, "Queen/folder.jpg", 25)
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 25})

	queen := a.artist(t, "Queen")
	if n := queued(); n != 0 {
		t.Errorf("%d artists are asked about while the folder has their picture, want none", n)
	}
	a.remove(t, "Queen/folder.jpg")
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{})
	if n := queued(); n != 1 {
		t.Errorf("%d artists are asked about once the picture is gone, want Queen", n)
	}
	changes, err := a.st.ChangesSince(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	named := 0
	for _, c := range changes {
		if c.EntityType == "artist" && c.EntityPID == queen.PID {
			named++
		}
	}
	if named != 2 {
		t.Errorf("the change feed names the artist %d times for a picture changed and one gone, want 2 (%+v)", named, changes)
	}
}

// TestAPictureComesFromTheUpperFolder: an artist's picture stays with the folder that gave
// it, a folder beside it changing nothing, until a folder above it has one.
func TestAPictureComesFromTheUpperFolder(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.song(t, "MP3/Queen/Jazz/1.mp3", "Queen")
	a.song(t, "FLAC/Queen/The Game/1.mp3", "Queen")
	a.picture(t, "MP3/Queen/Jazz/artist.jpg", 20)
	a.scan(t, "", 1)
	a.picture(t, "FLAC/Queen/folder.jpg", 21)
	a.scan(t, "", 0)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	a.picture(t, "MP3/Queen/folder.jpg", 22)
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 22})
	a.remove(t, "MP3/Queen/folder.jpg")
	a.remove(t, "MP3/Queen/Jazz/artist.jpg")
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 21})
	// A better name in the folder that gave it is that folder's picture.
	a.picture(t, "FLAC/Queen/artist.jpg", 23)
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 23})
	// While it is written over, the other name does not stand in for it.
	if err := os.WriteFile(a.path("FLAC/Queen/artist.jpg"), []byte("\xff\xd8\xff"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0)
	a.want(t, "Queen", map[model.ArtRole]int{front: 23})
}

// TestALiveScanLooksInTheArtistsOtherFolders: a scan of the folder a picture went from takes
// the one another folder of the artist's has, though it walked past none.
func TestALiveScanLooksInTheArtistsOtherFolders(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.song(t, "FLAC/Queen/Jazz/1.mp3", "Queen")
	a.song(t, "MP3/Queen/The Game/1.mp3", "Queen")
	a.song(t, "MP3/Muse/Absolution/1.mp3", "Muse")
	a.picture(t, "FLAC/Queen/folder.jpg", 20)
	a.picture(t, "FLAC/Queen/fanart.jpg", 30)
	a.picture(t, "MP3/Queen/folder.jpg", 21)
	a.picture(t, "MP3/Queen/The Game/folder.jpg", 40)
	a.scan(t, "", 2)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20, background: 30})
	a.remove(t, "FLAC/Queen/folder.jpg")
	a.remove(t, "FLAC/Queen/fanart.jpg")
	a.scan(t, "FLAC/Queen", 2)
	a.want(t, "Queen", map[model.ArtRole]int{front: 21})
}

// TestAnArtistMovedToAnotherLibraryTakesItsPicture: once an artist's music is in another
// library, a picture beside it there replaces the one from the folder it left, whether that
// folder went along or stands empty, and whichever library is scanned first.
func TestAnArtistMovedToAnotherLibraryTakesItsPicture(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		whole bool // the folder moved with the picture in it
	}{{"the whole folder", true}, {"the albums alone", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			a := newArtistTree(t)
			b := a.beside(t)
			a.song(t, "Queen/Jazz/1.mp3", "Queen")
			a.song(t, "Muse/Absolution/1.mp3", "Muse")
			a.picture(t, "Queen/folder.jpg", 20)
			a.scan(t, "", 1)
			from, to := "Queen/Jazz", "Queen/Jazz"
			if c.whole {
				from, to = "Queen", "Queen"
			} else if err := os.Mkdir(b.path("Queen"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(a.path(from), b.path(to)); err != nil {
				t.Fatal(err)
			}
			a.scan(t, "", 0)
			a.want(t, "Queen", map[model.ArtRole]int{front: 20})
			b.picture(t, "Queen/folder.jpg", 33)
			b.scan(t, "", 1)
			a.scan(t, "", 0)
			b.scan(t, "", 0)
			a.want(t, "Queen", map[model.ArtRole]int{front: 33})
		})
	}
}

// TestAFolderThatChangesHandsTakesItsPicture: once the catalog has the folder's songs as
// another artist's, the first gives the picture up, and the other takes it when the folder's
// name says that one too.
func TestAFolderThatChangesHandsTakesItsPicture(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.song(t, "Prince/1999/1.mp3", "Prince")
	a.song(t, "Other/Early/1.mp3", "Prince")
	a.picture(t, "Prince/folder.jpg", 20)
	a.scan(t, "", 1)
	a.song(t, "Prince/1999/1.mp3", "The Artist")
	a.scan(t, "", 1)
	a.want(t, "Prince", map[model.ArtRole]int{})
	a.want(t, "The Artist", map[model.ArtRole]int{})
	a.song(t, "Prince/1999/1.mp3", "The Prince")
	a.scan(t, "", 1)
	a.want(t, "Prince", map[model.ArtRole]int{})
	a.want(t, "The Prince", map[model.ArtRole]int{front: 20})
	// Another artist's album in there leaves it the one its name says.
	a.song(t, "Prince/Batman/1.mp3", "Danny Elfman")
	a.scan(t, "Prince/Batman", 0)
	a.want(t, "The Prince", map[model.ArtRole]int{front: 20})
	// With none of that artist's songs left there it is nobody's, until they are back.
	a.song(t, "Prince/1999/1.mp3", "Sheila E.")
	a.scan(t, "Prince/1999", 1)
	a.want(t, "The Prince", map[model.ArtRole]int{})
	a.song(t, "Prince/1999/1.mp3", "The Prince")
	a.scan(t, "", 1)
	a.want(t, "The Prince", map[model.ArtRole]int{front: 20})
	// Songs laid straight in the folder make its picture an album's.
	a.song(t, "Prince/2.mp3", "The Prince")
	a.scan(t, "", 1)
	a.want(t, "The Prince", map[model.ArtRole]int{})
}

// TestAScanOfScansReadsNoAlbumCover: a scan of a folder inside an album looks at the folders
// above it without taking the album's own picture for the artist's.
func TestAScanOfScansReadsNoAlbumCover(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.song(t, "Queen/Jazz/1.mp3", "Queen")
	a.song(t, "Queen/Live/CD1/1.mp3", "Queen")
	a.picture(t, "Queen/Jazz/folder.jpg", 40)
	a.picture(t, "Queen/Jazz/Scans/back.jpg", 41)
	a.picture(t, "Queen/Live/folder.jpg", 42)
	a.picture(t, "Queen/Live/Scans/back.jpg", 43)
	a.scan(t, "", 0)
	a.scan(t, "Queen/Jazz/Scans", 0)
	a.scan(t, "Queen/Live/Scans", 0)
	a.want(t, "Queen", map[model.ArtRole]int{})
}

// TestAlbumCoversAreNotAskedAbout: a library whose only folder pictures are its albums' asks
// the catalog about no folder.
func TestAlbumCoversAreNotAskedAbout(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	for _, album := range []string{"Queen/Jazz", "Queen/The Game", "Muse/Absolution/CD1"} {
		a.song(t, album+"/1.mp3", filepath.Dir(album))
		a.picture(t, strings.TrimSuffix(album, "/CD1")+"/folder.jpg", 40)
	}
	a.scan(t, "", 0)
	if a.calls.owners != 0 {
		t.Errorf("the scan asked about %d folders, want none", a.calls.owners)
	}
}

// credit edits every track of an album folder to another artist and album artist, in the
// catalog alone.
func (a *artistTree) credit(t *testing.T, folder, to string) {
	t.Helper()
	st, err := a.st.FolderStanding(context.Background(), a.lib.ID, a.root, a.path(folder))
	if err != nil || len(st) == 0 {
		t.Fatalf("no songs in %s (err %v)", folder, err)
	}
	for _, f := range st {
		if err := a.st.EditItemFields(context.Background(), f.ItemPID, map[string]string{"artist": to, "album_artist": to},
			model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceAll); err != nil {
			t.Fatalf("credit %s to %s: %v", folder, to, err)
		}
	}
}

// TestSongsCreditedToAnotherLeaveThePictureBehind: an artist whose songs are all credited to
// somebody else, one the catalog has or a new name, takes no picture along: the folder is
// not that artist's. One left without a song, since somebody else has the name, gives it up with the
// next scan. Credited back, the next scan takes it again.
func TestSongsCreditedToAnotherLeaveThePictureBehind(t *testing.T) {
	t.Parallel()
	for to, left := range map[string]int{"Queen": 2, "Morris Day": 0} {
		t.Run(to, func(t *testing.T) {
			t.Parallel()
			a := newArtistTree(t)
			a.song(t, "Prince/1999/1.mp3", "Prince")
			a.song(t, "Queen/Jazz/1.mp3", "Queen")
			a.picture(t, "Prince/folder.jpg", 20)
			a.picture(t, "Prince/fanart.jpg", 30)
			a.scan(t, "", 2)
			a.credit(t, "Prince/1999", to)
			a.want(t, to, map[model.ArtRole]int{})
			a.scan(t, "", left)
			a.want(t, to, map[model.ArtRole]int{})
			a.credit(t, "Prince/1999", "Prince")
			a.scan(t, "", 2)
			a.want(t, "Prince", map[model.ArtRole]int{front: 20, background: 30})
		})
	}
}

// TestANameCarriedFromAnotherArtistNamesNoFolder: a spelling an artist only keeps from who
// its row was before its songs were credited to somebody else does not make a folder theirs.
func TestANameCarriedFromAnotherArtistNamesNoFolder(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.song(t, "Prince/1999/1.mp3", "Prince")
	a.picture(t, "Prince/folder.jpg", 20)
	a.scan(t, "", 1)
	if _, err := a.st.RenameEntity(context.Background(), model.MergeArtist, a.artist(t, "Prince").PID, map[string]string{"name": "The Artist"},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0)
	a.want(t, "The Artist", map[model.ArtRole]int{front: 20})
	a.credit(t, "Prince/1999", "Morris Day")
	a.scan(t, "", 0)
	a.want(t, "Morris Day", map[model.ArtRole]int{})
}

// TestARemovedLibraryTakesItsPictures: an artist with music in another library gives up the
// picture of the folder in the one removed, and is asked about again.
func TestARemovedLibraryTakesItsPictures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newArtistTree(t)
	b := a.beside(t)
	a.song(t, "Queen/Jazz/1.mp3", "Queen")
	b.song(t, "Queen/The Game/1.mp3", "Queen")
	a.picture(t, "Queen/folder.jpg", 20)
	a.picture(t, "Queen/fanart.jpg", 30)
	a.scan(t, "", 2)
	b.scan(t, "", 0)
	if _, err := a.st.SetArtLock(ctx, model.ArtArtist, a.artist(t, "Queen").PID, background, true, model.Attribution{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.st.RemoveLibrary(ctx, a.lib.PID, nil); err != nil {
		t.Fatal(err)
	}
	a.want(t, "Queen", map[model.ArtRole]int{background: 30})
	due, err := a.st.ArtistsNeedingArtBackfill(ctx, model.EnrichQueueOptions{}, 0, 10, model.ArtSlots{Front: true}, nil)
	if err != nil || len(due) != 1 {
		t.Errorf("queue = %+v (err %v), want Queen", due, err)
	}
}

// TestAScanThatDoubtsTheDiskTakesNoPictureAway: with too few of the known files to be
// believed, as a pool with a drive out leaves it, a picture that is not there is kept as the
// songs are, and not given up for another, while one that is there is taken, new or changed.
func TestAScanThatDoubtsTheDiskTakesNoPictureAway(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	for _, name := range []string{"Queen", "Muse", "Pulp"} {
		for i := range 3 {
			a.song(t, fmt.Sprintf("%s/Album %d/1.mp3", name, i), name)
		}
	}
	a.picture(t, "Queen/folder.jpg", 20)
	a.picture(t, "Muse/artist.jpg", 21)
	a.picture(t, "Muse/folder.jpg", 22)
	a.picture(t, "Pulp/fanart.jpg", 30)
	a.scan(t, "", 3)
	for _, name := range []string{"Queen", "Muse"} {
		for i := range 3 {
			a.remove(t, fmt.Sprintf("%s/Album %d/1.mp3", name, i))
		}
	}
	a.remove(t, "Queen/folder.jpg")
	a.remove(t, "Muse/artist.jpg")
	a.picture(t, "Pulp/folder.jpg", 23)
	a.picture(t, "Pulp/fanart.jpg", 31)
	a.scan(t, "", 2)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	a.want(t, "Muse", map[model.ArtRole]int{front: 21})
	a.want(t, "Pulp", map[model.ArtRole]int{front: 23, background: 31})
}

// TestTwoLibrariesDoNotTakeTurns: an artist with a picture in the folders of two libraries
// keeps the first one's, whichever is scanned.
func TestTwoLibrariesDoNotTakeTurns(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	b := a.beside(t)
	for i, l := range []*artistTree{a, b} {
		l.song(t, "Queen/Jazz/1.mp3", "Queen")
		l.picture(t, "Queen/folder.jpg", 20+i)
	}
	a.scan(t, "", 1)
	b.scan(t, "", 0)
	a.scan(t, "", 0)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	a.remove(t, "Queen/folder.jpg")
	a.scan(t, "", 1)
	b.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 21})
}

// TestAPictureAPersonChoseStands: a locked role, and one holding a person's own picture with
// no lock, keep what they hold; a cleared one with no lock takes the folder's again.
func TestAPictureAPersonChoseStands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	set := func(t *testing.T, a *artistTree, name string, role model.ArtRole, width int, lock bool) {
		t.Helper()
		var raw []byte
		if width > 0 {
			f := filepath.Join(t.TempDir(), "mine.jpg")
			writeJPEG(t, f, width, width)
			raw, _ = os.ReadFile(f)
		}
		if _, err := a.st.SetEntityArt(ctx, model.ArtArtist, a.artist(t, name).PID, role, raw, "", model.Attribution{Source: model.SourceUser},
			model.LockOf(lock).By(nil), model.ForceAll); err != nil {
			t.Fatalf("set %s's %s: %v", name, role, err)
		}
	}
	a := newArtistTree(t)
	for _, name := range []string{"Locked", "Unlocked", "Emptied", "Cleared"} {
		a.song(t, name+"/Album/1.mp3", name)
	}
	a.scan(t, "", 0)
	set(t, a, "Locked", front, 50, true)
	set(t, a, "Unlocked", front, 51, false)
	set(t, a, "Emptied", background, 0, true)
	for _, name := range []string{"Locked", "Unlocked", "Emptied", "Cleared"} {
		a.picture(t, name+"/folder.jpg", 20)
		a.picture(t, name+"/fanart.jpg", 30)
	}
	// A whole-artwork lock holds every role; a role's own holds that one.
	a.scan(t, "", 4)
	a.want(t, "Locked", map[model.ArtRole]int{front: 50})
	a.want(t, "Unlocked", map[model.ArtRole]int{front: 51, background: 30})
	a.want(t, "Emptied", map[model.ArtRole]int{front: 20})
	a.want(t, "Cleared", map[model.ArtRole]int{front: 20, background: 30})
	set(t, a, "Cleared", front, 0, false)
	a.scan(t, "", 1)
	a.want(t, "Cleared", map[model.ArtRole]int{front: 20, background: 30})

	// A lock on the folder's own picture keeps it when the file goes, until it is lifted.
	if _, err := a.st.SetArtLock(ctx, model.ArtArtist, a.artist(t, "Cleared").PID, front, true, model.Attribution{}); err != nil {
		t.Fatal(err)
	}
	a.remove(t, "Cleared/folder.jpg")
	a.scan(t, "", 0)
	a.want(t, "Cleared", map[model.ArtRole]int{front: 20, background: 30})
	if _, err := a.st.SetArtLock(ctx, model.ArtArtist, a.artist(t, "Cleared").PID, front, false, model.Attribution{}); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 1)
	a.want(t, "Cleared", map[model.ArtRole]int{background: 30})
}

// TestAFetchedPictureGivesWayToTheFolders: what enrichment filled is replaced by a picture
// in the artist's folder.
func TestAFetchedPictureGivesWayToTheFolders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newArtistTree(t)
	a.song(t, "Queen/Jazz/1.mp3", "Queen")
	a.scan(t, "", 0)
	due, err := a.st.ArtistsNeedingArtBackfill(ctx, model.EnrichQueueOptions{}, 0, 10, model.ArtSlots{Front: true}, nil)
	if err != nil || len(due) != 1 {
		t.Fatalf("queue = %+v (err %v), want Queen", due, err)
	}
	f := filepath.Join(t.TempDir(), "fetched.jpg")
	writeJPEG(t, f, 60, 60)
	raw, _ := os.ReadFile(f)
	if err := a.st.ApplyArtistArtBackfill(ctx, model.ArtistArtBackfill{ArtistID: due[0].ID, PID: due[0].PID, Front: model.ArtHalf{Asked: true},
		Art: &model.ArtImage{Data: raw, Attribution: model.Attribution{Source: model.SourceEnrichment, Provider: "p"}}}); err != nil {
		t.Fatal(err)
	}
	a.want(t, "Queen", map[model.ArtRole]int{front: 60})
	a.picture(t, "Queen/folder.jpg", 20)
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	roles, err := a.st.ArtRoles(ctx, a.artist(t, "Queen"))
	if err != nil || roles[0].Source != model.SourceSidecar || roles[0].Provider != "" {
		t.Errorf("the front is said to come from %+v (err %v), want the file beside the music", roles[0].Attribution, err)
	}
}

// TestAFolderScanFindsTheArtistsFolderAboveIt: scanning one album's folder, as a watch does,
// reads the pictures of the folders above it, and a scan of the artist's folder alone
// notices one that went.
func TestAFolderScanFindsTheArtistsFolderAboveIt(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.picture(t, "Music/Queen/folder.jpg", 20) // written ahead of the first album, as Lidarr does
	a.picture(t, "Music/Muse/folder.jpg", 21)
	a.song(t, "Music/Queen/Jazz/1.mp3", "Queen")
	a.song(t, "Music/Muse/Absolution/1.mp3", "Muse")
	a.scan(t, "Music/Queen/Jazz", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	a.scan(t, "", 1)
	a.want(t, "Muse", map[model.ArtRole]int{front: 21})
	a.remove(t, "Music/Queen/folder.jpg")
	a.remove(t, "Music/Muse/folder.jpg")
	a.scan(t, "Music/Queen", 1)
	a.want(t, "Queen", map[model.ArtRole]int{})
	a.want(t, "Muse", map[model.ArtRole]int{front: 21})
}

// TestAnImportFindsTheArtistsFolder: files cataloged one by one, as an import does, find the
// pictures of the folders above them once they are settled.
func TestAnImportFindsTheArtistsFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newArtistTree(t)
	a.picture(t, "Queen/folder.jpg", 20)
	a.song(t, "Queen/Jazz/1.mp3", "Queen")
	path := a.path("Queen/Jazz/1.mp3")
	if _, _, err := a.sc.ScanFileWith(ctx, a.lib, path, FileOptions{}); err != nil {
		t.Fatal(err)
	}
	a.want(t, "Queen", map[model.ArtRole]int{})
	for _, moved := range []int{1, 0} {
		if n := a.sc.SettleArtistArt(ctx, a.lib, []string{path}); n != moved {
			t.Fatalf("settling moved %d pictures, want %d", n, moved)
		}
		a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	}
}

// TestAnUnreachablePictureIsKept: nothing is taken back while the root is out of reach, a
// folder will not list, or a folder went with everything in it.
func TestAnUnreachablePictureIsKept(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	for _, name := range []string{"Queen", "Muse", "Prince"} {
		a.song(t, name+"/Album/1.mp3", name)
	}
	a.picture(t, "Queen/folder.jpg", 20)
	a.scan(t, "", 1)
	keep := map[model.ArtRole]int{front: 20}

	away := a.root + "-away"
	if err := os.Rename(a.root, away); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0)
	a.want(t, "Queen", keep)
	if err := os.Mkdir(a.root, 0o755); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0) // a mount point with no drive on it
	a.want(t, "Queen", keep)
	if err := os.Remove(a.root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(away, a.root); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(a.path("Queen"), away); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0)
	a.want(t, "Queen", keep)
	// The folder is back under another name: its picture is the artist's from there.
	if err := os.Rename(away, a.path("Queen (UK)")); err != nil {
		t.Fatal(err)
	}
	a.picture(t, "Queen (UK)/folder.jpg", 26)
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 26})
}

// TestAnArtistKeepsThePictureOfAnEmptiedFolder: albums moved out of the folder, as an
// organize to another layout does, take nothing from the artist while the picture stays.
func TestAnArtistKeepsThePictureOfAnEmptiedFolder(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	a.song(t, "Queen/Jazz/1.mp3", "Queen")
	a.picture(t, "Queen/folder.jpg", 20)
	a.scan(t, "", 1)
	if err := os.Rename(a.path("Queen/Jazz"), a.path("Queen - Jazz")); err != nil {
		t.Fatal(err)
	}
	a.scan(t, "", 0)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
}

// TestAMergedArtistsFolderIsTheSurvivors: a folder named for a spelling merged away is the
// survivor's, whose own picture stands where it had one.
func TestAMergedArtistsFolderIsTheSurvivors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newArtistTree(t)
	a.song(t, "The Smiths/Meat/1.mp3", "The Smiths")
	a.song(t, "Smiths/Louder/1.mp3", "Smiths")
	a.song(t, "Smiths/Guest/1.mp3", "Somebody Else")
	a.picture(t, "Smiths/folder.jpg", 20)
	a.picture(t, "Smiths/fanart.jpg", 30)
	a.picture(t, "The Smiths/folder.jpg", 21)
	a.scan(t, "", 3)
	if _, err := a.st.MergeEntity(ctx, model.MergeArtist, a.artist(t, "The Smiths").PID, a.artist(t, "Smiths").PID); err != nil {
		t.Fatal(err)
	}
	a.want(t, "The Smiths", map[model.ArtRole]int{front: 21, background: 30})
	a.remove(t, "Smiths/fanart.jpg")
	a.scan(t, "", 1)
	a.want(t, "The Smiths", map[model.ArtRole]int{front: 21})
	a.remove(t, "The Smiths/folder.jpg")
	a.scan(t, "", 1)
	a.want(t, "The Smiths", map[model.ArtRole]int{front: 20})
}

// TestTheCoverCacheKeepsOneFoldersPicture: a walk of many albums holds the covers of the
// folder it is in, not of every folder it was in.
func TestTheCoverCacheKeepsOneFoldersPicture(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	a := &artistTree{root: root}
	cache := artCacheAt(root)
	for i := range 6 {
		album := fmt.Sprintf("Artist/Album %d", i)
		a.picture(t, album+"/cover.jpg", 10+i)
		for _, disc := range []string{"CD1", "CD2"} {
			for range 2 {
				img, _ := resolveCover(a.path(album+"/"+disc+"/1.mp3"), nil, cache)
				if img == nil || img.Width != 10+i {
					t.Fatalf("%s %s: cover = %v, want width %d", album, disc, img, 10+i)
				}
				if _, ok := cache.dirs[a.path(album+"/"+disc)]; !ok {
					t.Fatalf("%s %s: the disc folder is listed again for each of its songs", album, disc)
				}
			}
		}
		held := 0
		for _, e := range cache.dirs {
			if e.img != nil {
				held++
			}
		}
		if held != 1 || len(cache.dirs) > 3 {
			t.Fatalf("after %s the cache holds %d pictures over %d folders, want the album's alone", album, held, len(cache.dirs))
		}
	}
}

// TestAPictureTooLargeToReadIsSaidSo: a cover file past the read limit is left unread with a
// warning naming it, and another in the folder is taken.
func TestAPictureTooLargeToReadIsSaidSo(t *testing.T) {
	t.Parallel()
	a := newArtistTree(t)
	log := &strings.Builder{}
	a.sc = New(a.calls, a.sc.reader, slog.New(slog.NewTextHandler(log, nil)))
	a.song(t, "Queen/Jazz/1.mp3", "Queen")
	for _, rel := range []string{"Queen/Jazz/cover.jpg", "Queen/artist.jpg"} {
		f, err := os.Create(a.path(rel))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(maxPictureBytes + 1); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	a.picture(t, "Queen/Jazz/folder.jpg", 40)
	a.picture(t, "Queen/folder.jpg", 20)
	a.scan(t, "", 1)
	a.want(t, "Queen", map[model.ArtRole]int{front: 20})
	for _, rel := range []string{"Queen/Jazz/cover.jpg", "Queen/artist.jpg"} {
		if !strings.Contains(log.String(), a.path(rel)) {
			t.Errorf("no warning names %s:\n%s", rel, log)
		}
	}
	if got := strings.Count(log.String(), "level=WARN"); got != 2 {
		t.Errorf("%d warnings, want one a file:\n%s", got, log)
	}
}
