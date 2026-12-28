package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
)

// TestADetachedSinglesGroupGoesAlong: the only song of the only album of a release group is detached.
// The group has nothing else in it, so it goes with the album, with its star, and gives its id up. A
// group of the song's names that is there already takes the star.
func TestADetachedSinglesGroupGoesAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, taken := range []bool{false, true} {
		t.Run(fmt.Sprintf("a group of its names there %v", taken), func(t *testing.T) {
			t.Parallel()
			songs := []taggedSong{{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", release: releaseX, group: releaseGroupX}}
			if taken {
				songs = append(songs, taggedSong{folder: "two", artist: "Alfa", albumArtist: "Alfa", album: "One"})
			}
			m := newSongs(t, ctx, songs...)
			group := m.group(t, m.album)
			if _, err := m.lib.SetEntityStar(ctx, "", model.MergeReleaseGroup, group, true, nil); err != nil {
				t.Fatal(err)
			}
			rep, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{WriteBack: true})
			if err != nil {
				t.Fatal(err)
			}
			want := group
			if taken {
				want = m.group(t, m.on(t, 1))
			}
			for _, when := range []string{"detached", "read again"} {
				if got := m.group(t, m.on(t, 0)); got != want || rep.NewReleaseGroupPID != want {
					t.Errorf("%s: the song's group is %s, reported as %s, want %s", when, got, rep.NewReleaseGroupPID, want)
				}
				if starred, err := m.lib.StarredEntities(ctx, "", model.MergeReleaseGroup); err != nil || len(starred) != 1 || starred[0].EntityPID != want {
					t.Errorf("%s: starred groups = %+v (err %v), want %s alone", when, starred, err, want)
				}
				if got := catalogScalar[string](t, ctx, m.db, "SELECT title || ' ' || COALESCE(mbid, '-') FROM release_group WHERE pid = ?", string(want)); got != "One -" {
					t.Errorf("%s: the group is %q, want One with no id", when, got)
				}
				m.reread(t)
			}
		})
	}
}

// TestAnUnfoldedMergeTakesItsHeldSongAlong: an album with a song somebody put on it is merged into
// another by mistake, and the merge is undone. The song goes back with the album's own.
func TestAnUnfoldedMergeTakesItsHeldSongAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, release := range []string{"", releaseX} {
		for _, first := range []bool{false, true} {
			t.Run(fmt.Sprintf("known by its release %v, the song read first %v", release != "", first), func(t *testing.T) {
				t.Parallel()
				// The album kept has an id of its own, or it would take the other's.
				held, other := map[bool]string{true: "a", false: "z"}[first], ""
				if release != "" {
					other = releaseY
				}
				m := newSongs(t, ctx, taggedSong{folder: "m", artist: "Alfa", albumArtist: "Alfa", album: "One", release: release},
					taggedSong{folder: "n", artist: "Beta", albumArtist: "Beta", album: "Two", release: other}, taggedSong{folder: held, artist: "Channel", album: "Upload"})
				m.putOn(t, ctx, m.album, false, nil)
				rep, err := m.lib.Merge(ctx, model.MergeAlbum, m.on(t, 1), m.album)
				if err != nil {
					t.Fatal(err)
				}
				if got := m.albums(t); got != "111" {
					t.Fatalf("merged, the songs are on albums %s, want one", got)
				}
				if _, err := m.lib.Unfold(ctx, model.MergeAlbum, rep.Folds, waxbin.UnfoldOptions{ReResolve: true}); err != nil {
					t.Fatal(err)
				}
				for _, when := range []string{"unfolded", "read again"} {
					if got := m.albums(t); got != "121" {
						t.Errorf("%s: the songs are on albums %s, want the first and the one put with it apart from the second", when, got)
					}
					m.reread(t)
				}
				m.putOn(t, ctx, "", false, nil)
				if got := m.albums(t); got != "123" {
					t.Errorf("taken off, the songs are on albums %s, want each on its own", got)
				}
			})
		}
	}
}

// TestASongTakenOffInTheTrashStaysOff: an approval is undone while the song's file is in the trash,
// which cannot be written. Restored, the song stays off the release its file names still, and the file
// is owed the strip.
func TestASongTakenOffInTheTrashStaysOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for by, ids := range ownIDs {
		for _, how := range []string{"let go", "detached"} {
			t.Run("the album "+by+", "+how, func(t *testing.T) {
				t.Parallel()
				m := ripAndUpload(t, ctx, ids[0], ids[1])
				m.putOn(t, ctx, m.album, true, nil)
				trashOne(t, ctx, m.lib, m.pids[2], model.DeleteTrash)
				var err error
				if how == "let go" {
					err = m.lib.EditFields(ctx, m.pids[2], nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{Off: true}})
				} else {
					_, err = m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{})
				}
				if err != nil {
					t.Fatal(err)
				}
				gone, err := m.lib.Trash(ctx, false, 0)
				if err != nil || len(gone) != 1 {
					t.Fatalf("trash = %v (err %v), want the one file", gone, err)
				}
				if err := m.lib.RestoreTrash(ctx, gone[0].PID); err != nil {
					t.Fatal(err)
				}
				m.wantAsItWas(t, ctx, "restored", ids[0], ids[1], false)
				if got := len(owesAny(t, ctx, m.lib, m.pids[2], model.OwedAlbumMBID, model.OwedReleaseGroupMBID)) > 0; got != (ids[1] != "") {
					t.Errorf("restored, the file owes a strip %v, want it to where it names an id", got)
				}
				m.putOn(t, ctx, "", true, nil)
				if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
					t.Errorf("written, the file names %q in %q, want neither", r, g)
				}
				m.reread(t)
				m.wantAsItWas(t, ctx, "read again", ids[0], ids[1], false)
			})
		}
	}
}

// TestAnAlbumTaggedOntoAnotherWithItsHeldSong: another program gives an album's own song and the one
// put there the release of a third album. Whichever is read last, the album goes there with them, and
// its star.
func TestAnAlbumTaggedOntoAnotherWithItsHeldSong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, folder := range []string{"a", "z"} {
		t.Run("the song put there in folder "+folder, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "m", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: folder, artist: "Beta", album: "Bonus"},
				taggedSong{folder: "n", artist: "Gamma", albumArtist: "Gamma", album: "Three", release: releaseX})
			m.star(t, ctx, m.album)
			m.putSongOn(t, ctx, 1, m.album)
			for _, p := range m.paths[:2] {
				tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}})
			}
			scanLib(t, ctx, m.lib)
			for _, when := range []string{"tagged", "read again"} {
				if got := m.albums(t); got != "111" {
					t.Errorf("%s: the songs are on albums %s, want one", when, got)
				}
				m.wantStarred(t, ctx, m.on(t, 0))
				m.reread(t)
			}
		})
	}
}

func (m *identified) putSongOn(t *testing.T, ctx context.Context, song int, album model.PID) {
	t.Helper()
	if err := m.lib.EditFields(ctx, m.pids[song], nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{On: album}}); err != nil {
		t.Fatal(err)
	}
}

// TestAnUnfoldAfterTheFolderMoved: the merged album's folder is renamed by hand before the merge is
// undone. The song put on that album goes back with its own all the same.
func TestAnUnfoldAfterTheFolderMoved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "m", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: "n", artist: "Beta", albumArtist: "Beta", album: "Two"},
		taggedSong{folder: "yt", artist: "Channel", album: "Upload"})
	m.putOn(t, ctx, m.album, false, nil)
	if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.on(t, 1), m.album); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(m.paths[0])
	if err := os.Rename(dir, dir+" moved"); err != nil {
		t.Fatal(err)
	}
	scanLib(t, ctx, m.lib)
	page, err := m.lib.EntityFolds(ctx, model.MergeAlbum, "", 10)
	if err != nil || len(page.Folds) != 1 {
		t.Fatalf("folds = %+v (err %v), want the merge's one", page.Folds, err)
	}
	if _, err := m.lib.Unfold(ctx, model.MergeAlbum, []string{page.Folds[0].Key}, waxbin.UnfoldOptions{ReResolve: true}); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"unfolded", "read again"} {
		if got := m.albums(t); got != "121" {
			t.Errorf("%s: the songs are on albums %s, want the first and the one put with it apart from the second", when, got)
		}
		m.reread(t)
	}
}
