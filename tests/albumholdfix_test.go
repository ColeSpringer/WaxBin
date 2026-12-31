package tests

import (
	"context"
	"fmt"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
)

// TestAnUndoAfterTheRipIsRetagged: a song was put on a rip with write-back, and the rip's own files
// are given another release by a tagger since, the song's not. Its file is owed the new ids, and
// taken off the album it keeps none of the old, which the write had lent it.
func TestAnUndoAfterTheRipIsRetagged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, again := range []bool{false, true} {
		for _, group := range []string{releaseGroupX, releaseGroupY} {
			t.Run(fmt.Sprintf("read again %v, the group kept %v", again, group == releaseGroupX), func(t *testing.T) {
				t.Parallel()
				m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
				m.putOn(t, ctx, m.album, true, nil)
				for _, p := range m.paths[:2] {
					if _, err := meta.NewWriter().Apply(ctx, p, releaseTags(releaseY, group)); err != nil {
						t.Fatal(err)
					}
				}
				scanLib(t, ctx, m.lib)
				want := "album.mbid"
				if group != releaseGroupX {
					want += " release_group.mbid"
				}
				if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != want {
					t.Errorf("the rip retagged, the song's file is owed %q, want %q", owed, want)
				}
				if again {
					m.reread(t)
				}
				m.wantAsItWas(t, ctx, "retagged", releaseY, group, true)
				m.putOn(t, ctx, "", true, nil)
				for _, when := range []string{"taken off", "read again"} {
					m.wantAsItWas(t, ctx, when, releaseY, group, false)
					if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
						t.Errorf("%s: the song's file names %q in %q, want neither", when, r, g)
					}
					if got := catalogScalar[string](t, ctx, m.db, "SELECT al.title || ' ' || COALESCE(al.mbid, '-') || ' in ' || rg.title FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(m.on(t, 2))); got != "Upload - in Upload" {
						t.Errorf("%s: the song is on %q, want Upload with no id", when, got)
					}
					m.reread(t)
				}
			})
		}
	}
}

// TestAnAlbumKeepsItsOwnSongsCover: an upload with a cover of its own is cataloged before a rip with
// another is, and put on the rip's album. The album goes on showing its own song's, and shows the
// upload's where no song of its own has one. A change of what it shows is announced.
func TestAnAlbumKeepsItsOwnSongsCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, covered := range []bool{true, false} {
		t.Run(fmt.Sprintf("its own song has one %v", covered), func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "a", artist: "Channel", album: "Upload"}, taggedSong{folder: "rip", artist: "Alfa", albumArtist: "Alfa", album: "One"})
			upload, album := m.pids[0], m.on(t, 1)
			for i, pid := range m.pids {
				if i == 0 || covered {
					if err := m.lib.SetItemArt(ctx, pid, "", bigCoverPNG(t, uint32(i+1)), waxbin.ArtEditOptions{}); err != nil {
						t.Fatal(err)
					}
				}
			}
			cover := func(typ model.ArtEntity, pid model.PID) string {
				a, err := m.lib.ResolveArt(ctx, model.EntityRef{Type: typ, PID: pid}, model.ArtRoleFront, 0)
				if err != nil {
					return ""
				}
				return a.SourceHash
			}
			want := cover(model.ArtTrack, m.pids[map[bool]int{true: 1, false: 0}[covered]])
			seq, err := m.lib.LatestChangeSeq(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.lib.EditFields(ctx, upload, nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{On: album}}); err != nil {
				t.Fatal(err)
			}
			if got := cover(model.ArtAlbum, album); got == "" || got != want {
				t.Errorf("the album shows %q with the upload on it, want %q", got, want)
			}
			if n := catalogScalar[int](t, ctx, m.db, "SELECT COUNT(*) FROM change_log WHERE seq > ? AND entity_type = 'album' AND entity_pid = ?", seq, string(album)); (n > 0) == covered {
				t.Errorf("the album is in the change log %d times, want it there only where its cover moved", n)
			}
		})
	}
}

// TestALastOwnSongLeavesTheAlbumToItsGuests: the only song of its own an album has is given another
// title. That of another album in the library it goes to alone, and the songs somebody put on the first
// stay. So it does to one no album has yet by an edit, which named that song alone. Where another
// program wrote it, the album is called that and they go along.
func TestALastOwnSongLeavesTheAlbumToItsGuests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range []string{"an edit", "another program"} {
		for _, title := range []string{"Bee", "Cee"} {
			t.Run(by+", "+title, func(t *testing.T) {
				t.Parallel()
				m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "Bee"},
					taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "Bee"}, taggedSong{folder: "yt", artist: "Beta", album: "Bonus"})
				if err := m.lib.EditFields(ctx, m.pids[3], nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{On: m.album}}); err != nil {
					t.Fatal(err)
				}
				if by == "an edit" {
					if err := m.lib.EditField(ctx, m.pids[0], "album", title, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
						t.Fatal(err)
					}
				} else {
					tagFile(t, ctx, m.paths[0], [][]string{{"ALBUM", title}})
					scanLib(t, ctx, m.lib)
				}
				want, left := "1112", "One -"
				switch {
				case title == "Cee" && by == "an edit":
					want = "1223"
				case title == "Cee":
					want, left = "1221", "Cee -"
				}
				m.twice(t, func(when string) {
					if got := m.albums(t); got != want || m.on(t, 3) != m.album || m.titleOf(t, ctx, 3) != left {
						t.Errorf("%s: the songs are on albums %s, the last on %q, want %s and %q on the one it was put on", when, got, m.titleOf(t, ctx, 3), want, left)
					}
				})
			})
		}
	}
}

// TestAWholeUploadPutOnItsOwnAlbum: every song of an upload is given corrected names and the pid of
// the album the upload made. The album is called what they say, and they are its own songs still.
func TestAWholeUploadPutOnItsOwnAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, taken := range []bool{false, true} {
		t.Run(fmt.Sprintf("another album of those names %v", taken), func(t *testing.T) {
			t.Parallel()
			up := taggedSong{folder: "up", artist: "Alfa Official", album: "One [HQ]"}
			songs := []taggedSong{up, up}
			if taken {
				songs = append(songs, taggedSong{folder: "up", artist: "Alfa", albumArtist: "Alfa", album: "One"})
			}
			m := newSongs(t, ctx, songs...)
			names := map[string]string{"artist": "Alfa", "album_artist": "Alfa", "album": "One"}
			res, err := m.lib.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: m.pids[0], Fields: names}, {ItemPID: m.pids[1], Fields: names}},
				waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{On: m.album}})
			if err != nil || len(res.WriteBackErrors) > 0 {
				t.Fatalf("batch = %+v (err %v)", res, err)
			}
			title, held, albums := "One", 0, "11"
			if taken {
				// The names are the other album's in that folder, so this one keeps its own, and them by
				// the pid.
				title, held, albums = "One [HQ]", 2, "112"
			}
			for _, when := range []string{"put on", "read again"} {
				if got := m.albums(t); got != albums || m.on(t, 0) != m.album {
					t.Errorf("%s: the songs are on albums %s, want %s", when, got, albums)
				}
				if got := catalogScalar[string](t, ctx, m.db, "SELECT al.title || ' ' || (SELECT COUNT(*) FROM track WHERE album_held = 1) FROM album al WHERE al.pid = ?", string(m.album)); got != fmt.Sprint(title, " ", held) {
					t.Errorf("%s: the album and how many songs are held are %q, want %s and %d", when, got, title, held)
				}
				m.reread(t)
			}
		})
	}
}

// TestAPutLendsNoIDTheAlbumGaveUp: the album was given another release in the catalog alone, and its
// files name the old one. That is what a song put there takes, to stay with them, and it goes on
// owing the new one as they do.
func TestAPutLendsNoIDTheAlbumGaveUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
	if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": releaseY}, waxbin.EntityEditOptions{Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	m.putOn(t, ctx, m.album, true, nil)
	for i := range m.pids {
		if owed := owedFields(t, ctx, m.db, m.pids[i]); owed != "album.mbid" {
			t.Errorf("song %d's file is owed %q, want the album's new id", i+1, owed)
		}
	}
	m.setID(t, model.MergeAlbum, m.album, releaseY)
	for i, p := range m.paths {
		if r, _ := fileIDs(t, p); r != releaseY || owedFields(t, ctx, m.db, m.pids[i]) != "" {
			t.Errorf("song %d's file names %q and is owed %q, want the new id and nothing", i+1, r, owedFields(t, ctx, m.db, m.pids[i]))
		}
	}
}

// TestAPutLendsNoMergedSongsRelease: the album was matched to a release that its files do not name yet,
// and songs of another release were merged into it. Theirs is not the album's to lend.
func TestAPutLendsNoMergedSongsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One"},
		taggedSong{folder: "two", artist: "Alfa", albumArtist: "Alfa", album: "One (Japan)", release: releaseY}, taggedSong{folder: "yt", artist: "Beta", album: "Bonus"})
	if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": releaseX}, waxbin.EntityEditOptions{Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 1)); err != nil {
		t.Fatal(err)
	}
	m.putOn(t, ctx, m.album, true, nil)
	if r, _ := fileIDs(t, m.paths[2]); r != "" {
		t.Errorf("the song's file names %q, want no release while the album's own is in no file", r)
	}
	if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "album.mbid" {
		t.Errorf("the song's file is owed %q, want the album's id, as its own song's is", owed)
	}
}

// TestAHeldSongRetaggedOnALockedAlbum: the album's id is locked, which keeps its songs there whatever
// another program writes in their files, one put there too. Taken off, that goes to the release its
// file has come to name, and the file keeps its ids.
func TestAHeldSongRetaggedOnALockedAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
	if err := m.lib.LockEntity(ctx, model.MergeAlbum, m.album, waxbin.LockOptions{}, "mbid"); err != nil {
		t.Fatal(err)
	}
	m.putOn(t, ctx, m.album, true, nil)
	if _, err := meta.NewWriter().Apply(ctx, m.paths[2], releaseTags(releaseY, releaseGroupY)); err != nil {
		t.Fatal(err)
	}
	scanLib(t, ctx, m.lib)
	m.wantAsItWas(t, ctx, "the song retagged", releaseX, releaseGroupX, true)
	m.putOn(t, ctx, "", true, nil)
	for _, when := range []string{"taken off", "read again"} {
		m.wantAsItWas(t, ctx, when, releaseX, releaseGroupX, false)
		if r, g := fileIDs(t, m.paths[2]); r != releaseY || g != releaseGroupY {
			t.Errorf("%s: the song's file names %q in %q, want what the other program wrote", when, r, g)
		}
		if got := catalogScalar[string](t, ctx, m.db, "SELECT COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.on(t, 2))); got != releaseY {
			t.Errorf("%s: the song's album has id %q, want its file's", when, got)
		}
		m.reread(t)
	}
}
