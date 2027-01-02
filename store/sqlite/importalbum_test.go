package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

const (
	operaRelease = "11111111-1111-4111-8111-111111111111"
	operaGroup   = "22222222-2222-4222-8222-222222222222"
	strayRelease = "33333333-3333-4333-8333-333333333333"
)

// opera is a song of an album kept in a folder of its own, as an earlier import left it.
func opera(n int, change func(*trackSpec)) trackSpec {
	c := string(rune('a' + n))
	s := trackSpec{path: "/lib/Queen/A Night at the Opera (1975)/" + c + ".flac", essence: "op" + c, content: "op" + c, title: c,
		artist: "Queen", albumArt: "Queen", album: "A Night at the Opera", year: 1975, trackNo: n}
	if change != nil {
		change(&s)
	}
	return s
}

// operaAsk is a download of that album, bound for the folder its own year gives.
func operaAsk(change func(*model.AlbumAsk)) model.AlbumAsk {
	a := model.AlbumAsk{Track: model.Track{Artist: "Queen", AlbumArtist: "Queen", Album: "A Night At The Opera", Year: 2011},
		Path: []byte("/lib/Queen/A Night At The Opera (2011)/11 - Bohemian Rhapsody.mp3")}
	change(&a)
	return a
}

// TestAnImportFindsTheAlbumItsScanWould: the album a file would join is found by each way a
// scan of it there would find it, and comes back as the files beside it are laid out. What is
// answered is where the scan then files the song.
func TestAnImportFindsTheAlbumItsScanWould(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	release := func(s *trackSpec) { s.mbRelease = operaRelease }
	group := func(s *trackSpec) { s.mbReleaseGroup = operaGroup }
	flagged := func(s *trackSpec) { s.albumArt, s.compilation = "", true }
	match := func(t *testing.T, st *Store, album model.PID) {
		if _, err := st.wdb().ExecContext(ctx, "UPDATE album SET mbid = ? WHERE pid = ?", operaRelease, string(album)); err != nil {
			t.Fatal(err)
		}
	}
	folder := "/lib/Queen/A Night at the Opera (1975)/z.mp3"
	for _, c := range []struct {
		name     string
		song     func(*trackSpec)
		after    func(t *testing.T, st *Store, album model.PID)
		ask      func(*model.AlbumAsk)
		found    bool
		inFolder bool
	}{
		{"by the release id it is keyed by", release, nil, func(a *model.AlbumAsk) { a.Track.MBReleaseID = operaRelease }, true, false},
		{"by a release id a match gave it", nil, match, func(a *model.AlbumAsk) { a.Track.MBReleaseID = operaRelease }, true, false},
		{"by its names in its folder", nil, nil, func(a *model.AlbumAsk) { a.Path = []byte(folder) }, true, true},
		{"by the group its file names, in its folder", group, nil, func(a *model.AlbumAsk) {
			a.Track.MBReleaseGroupID, a.Track.Album, a.Path = operaGroup, "Opera", []byte(folder)
		}, true, true},
		{"not by its names in another", nil, nil, func(*model.AlbumAsk) {}, false, false},
		{"by a release a host gave", release, nil, func(a *model.AlbumAsk) { a.Track.MBReleaseID, a.Given = operaRelease, true }, true, false},
		{"by the names beside a release nobody holds", nil, nil, func(a *model.AlbumAsk) {
			a.Track.MBReleaseID, a.Given, a.Path = strayRelease, true, []byte(folder)
		}, true, true},
		{"not by those of another release", nil, match, func(a *model.AlbumAsk) {
			a.Track.MBReleaseID, a.Given, a.Path = strayRelease, true, []byte(folder)
		}, false, false},
		{"nor of an album keyed by one", release, nil, func(a *model.AlbumAsk) {
			a.Track.MBReleaseID, a.Given, a.Path = strayRelease, true, []byte(folder)
		}, false, false},
		{"not by the names beside a release of the file's own", nil, nil, func(a *model.AlbumAsk) {
			a.Track.MBReleaseID, a.Path = strayRelease, []byte(folder)
		}, false, false},
		{"not by the names of a file beside an identified one", release, nil, func(a *model.AlbumAsk) { a.Path = []byte(folder) }, false, false},
		{"by the names a host writes beside one", release, nil, func(a *model.AlbumAsk) { a.Named, a.Path = true, []byte(folder) }, true, true},
		{"by its names in a flagged best-of's folder", flagged, nil, func(a *model.AlbumAsk) {
			a.Track.AlbumArtist, a.Track.Compilation, a.Path = "", true, []byte(folder)
		}, true, true},
		{"by its title beside a best-of it makes a compilation", flagged, nil, func(a *model.AlbumAsk) {
			a.Track.Artist, a.Track.AlbumArtist, a.Track.Compilation, a.Path = "Abba", "", true, []byte(folder)
		}, true, true},
		{"not by that alone where the file has no flag", flagged, nil, func(a *model.AlbumAsk) {
			a.Track.Artist, a.Track.AlbumArtist, a.Path = "Abba", "", []byte(folder)
		}, false, false},
		{"none for a file of no album", nil, nil, func(a *model.AlbumAsk) { a.Track.Album = "" }, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var last *model.ScanItemResult
			for n := 1; n <= 2; n++ {
				last = putTrack(t, st, lib.ID, opera(n, c.song))
			}
			album := albumPIDByItem(t, st, last.ItemPID)
			if c.after != nil {
				c.after(t, st, album)
			}
			ask := operaAsk(c.ask)
			got, err := st.AlbumsLed(ctx, []model.AlbumAsk{ask})
			if err != nil {
				t.Fatal(err)
			}
			want := model.StandingAlbum{}
			if c.found {
				want = model.StandingAlbum{PID: album, Title: "A Night at the Opera", AlbumArtist: "Queen", Year: 1975, InFolder: c.inFolder, Compilation: ask.Track.Compilation}
				if ask.Track.Artist == "Abba" {
					want.AlbumArtist = identity.VariousArtists
				}
				if !c.inFolder {
					want.Folder = filepath.Dir(folder)
				}
			}
			if !reflect.DeepEqual(got[0], want) {
				t.Fatalf("album = %+v, want %+v", got[0], want)
			}
			if ask.Given || ask.Named {
				return // the file does not say so until its host has written it
			}
			in := trackSpecInput(lib.ID, trackSpec{path: string(ask.Path), essence: "new", content: "new", title: "Bohemian Rhapsody"})
			in.Track = ask.Track
			r := putTrackInput(t, st, in)
			if landed := scalarText(t, st, "SELECT COALESCE((SELECT al.pid FROM track t JOIN album al ON al.id = t.album_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?), '')",
				string(r.ItemPID)); (model.PID(landed) == album) != c.found {
				t.Errorf("the scan files the song on %q, the lookup said %+v", landed, got[0])
			}
		})
	}
}

// TestAnAlbumWithNoSongAnswersItsPIDAlone: with every song of an album deleted, what its row says is
// what the last to leave left it, so a file that would join it is told which album it is and nothing
// of how it is filed, whichever way leads there. One whose songs are missing from disk leads as
// before: they are its songs still, and may come back.
func TestAnAlbumWithNoSongAnswersItsPIDAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	release := func(s *trackSpec) { s.mbRelease = operaRelease }
	folder := []byte("/lib/Queen/A Night at the Opera (1975)/z.mp3")
	for _, c := range []struct {
		name     string
		song     func(*trackSpec)
		ask      func(a *model.AlbumAsk, album model.PID)
		inFolder bool
	}{
		{"by its release id", release, func(a *model.AlbumAsk, _ model.PID) { a.Track.MBReleaseID = operaRelease }, false},
		{"by a release a host gave", release, func(a *model.AlbumAsk, _ model.PID) { a.Track.MBReleaseID, a.Given = operaRelease, true }, false},
		{"by the pid its host gave it", release, func(a *model.AlbumAsk, album model.PID) { a.PID = album }, false},
		{"by its names in its folder", nil, func(a *model.AlbumAsk, _ model.PID) { a.Path = folder }, true},
		{"by the group its file names, in its folder", func(s *trackSpec) { s.mbReleaseGroup = operaGroup }, func(a *model.AlbumAsk, _ model.PID) {
			a.Track.MBReleaseGroupID, a.Track.Album, a.Path = operaGroup, "Opera", folder
		}, true},
	} {
		for _, gone := range []string{"deleted", "missing"} {
			t.Run(c.name+" "+gone, func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				var files []model.PID
				var album model.PID
				for n := 1; n <= 2; n++ {
					r := putTrack(t, st, lib.ID, opera(n, c.song))
					files, album = append(files, r.FilePID), albumPIDByItem(t, st, r.ItemPID)
				}
				want := model.StandingAlbum{PID: album, Empty: true}
				if gone == "missing" {
					if res, err := st.MarkFilesMissing(ctx, files); err != nil || res.Marked != 2 {
						t.Fatalf("marked = %+v (err %v), want both songs missing", res, err)
					}
					want = model.StandingAlbum{PID: album, Title: "A Night at the Opera", AlbumArtist: "Queen", Year: 1975, InFolder: c.inFolder}
				} else {
					for _, f := range files {
						trashFile(t, st, f)
					}
				}
				got, err := st.AlbumsLed(ctx, []model.AlbumAsk{operaAsk(func(a *model.AlbumAsk) { c.ask(a, album) })})
				if err != nil || !reflect.DeepEqual(got, []model.StandingAlbum{want}) {
					t.Errorf("album = %+v (err %v), want %+v", got, err, want)
				}
			})
		}
	}
}

// TestAnImportIsToldHowAnAlbumIsFiled: an album whose songs state no album artist is filed under
// the first artist they credit, and a flagged compilation says so, under the name the
// catalog keeps for each.
func TestAnImportIsToldHowAnAlbumIsFiled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		song func(n int, s *trackSpec)
		want model.StandingAlbum
	}{
		{"none stated", func(n int, s *trackSpec) {
			s.albumArt, s.artist = "", []string{"", "Queen", "Queen feat. David Bowie"}[n]
		},
			model.StandingAlbum{AlbumArtist: "Queen", Year: 1975}},
		{"another spelling", func(n int, s *trackSpec) { s.artist, s.albumArt = "Queen", "QUEEN" }, model.StandingAlbum{AlbumArtist: "Queen", Year: 1975}},
		{"flagged", func(n int, s *trackSpec) {
			s.artist, s.albumArt, s.compilation, s.year = []string{"", "Queen", "Abba"}[n], "", true, 0
		}, model.StandingAlbum{AlbumArtist: identity.VariousArtists, Compilation: true}},
		{"a flagged best-of", func(n int, s *trackSpec) { s.albumArt, s.compilation, s.year = "", true, 0 }, model.StandingAlbum{AlbumArtist: "Queen", Compilation: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var album model.PID
			for n := 1; n <= 2; n++ {
				album = albumPIDByItem(t, st, putTrack(t, st, lib.ID, opera(n, func(s *trackSpec) { c.song(n, s) })).ItemPID)
			}
			c.want.PID, c.want.Title = album, "A Night at the Opera"
			got, err := st.AlbumsLed(ctx, []model.AlbumAsk{{PID: album}, {PID: "01UNKNOWN"}})
			if err != nil || !reflect.DeepEqual(got, []model.StandingAlbum{c.want, {}}) {
				t.Errorf("album = %+v (err %v), want %+v and none for an unknown pid", got, err, c.want)
			}
		})
	}
}

// TestAnAlbumOfAnotherLibraryTakesNoImport: an album given by its pid has to have a song in the
// library the import goes to, or none anywhere.
func TestAnAlbumOfAnotherLibraryTakesNoImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	r := putTrack(t, st, lib.ID, opera(1, nil))
	album := albumPIDByItem(t, st, r.ItemPID)
	if err := st.CheckAlbumLibrary(ctx, album, lib.ID); err != nil {
		t.Errorf("its own library: %v", err)
	}
	if err := st.CheckAlbumLibrary(ctx, album, lib.ID+1); !waxerr.Is(err, waxerr.CodeInvalid) || waxerr.ReasonOf(err) != model.ReasonAlbumOtherLibrary {
		t.Errorf("another library: %v, want it refused as one", err)
	}
	if err := st.CheckAlbumLibrary(ctx, "01UNKNOWN", lib.ID); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("an unknown album: %v, want CodeNotFound", err)
	}
	trashFile(t, st, r.FilePID)
	if err := st.CheckAlbumLibrary(ctx, album, lib.ID+1); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("another library with its songs in the trash: %v, want it refused", err)
	}
}
