package tests

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
)

// TestAMergedSongOwesTheAlbumsIDs: a download is merged with an album a tagger identified. Whichever
// of the two is kept, the files that name no release owe the ids that the tagged ones name, without
// which a catalog built from the files anew would part them again. The download put on the album with
// write-back pays them.
func TestAMergedSongOwesTheAlbumsIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, keep := range []string{"the album", "the download"} {
		t.Run(keep+" kept", func(t *testing.T) {
			t.Parallel()
			tagged := taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", release: releaseX, group: releaseGroupX}
			m := newSongs(t, ctx, tagged, tagged, taggedSong{folder: "dl", artist: "Alfa", album: "One (Bonus)"})
			survivor, loser, ids, group := m.album, m.on(t, 2), "album.mbid release_group.mbid", releaseGroupX
			if keep == "the download" {
				// Its release group is another than the one the tagged files name.
				survivor, loser, ids, group = loser, survivor, "album.mbid", ""
			}
			if _, err := m.lib.Merge(ctx, model.MergeAlbum, survivor, loser); err != nil {
				t.Fatal(err)
			}
			if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != ids {
				t.Errorf("the download's file is owed %q, want %q", owed, ids)
			}
			for _, i := range []int{0, 1} {
				if owed := owedFields(t, ctx, m.db, m.pids[i]); owed != "" {
					t.Errorf("song %d's file is owed %q, want nothing", i+1, owed)
				}
			}
			m.reread(t)
			if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != ids {
				t.Errorf("read again the download's file is owed %q, want %q still", owed, ids)
			}
			if err := m.lib.EditFields(ctx, m.pids[2], nil, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{On: survivor}}); err != nil {
				t.Fatal(err)
			}
			if r, g := fileIDs(t, m.paths[2]); r != releaseX || g != group {
				t.Errorf("the download's file names %q in %q, want %q in %q", r, g, releaseX, group)
			}
			if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "" {
				t.Errorf("written, the download's file is owed %q, want nothing", owed)
			}
			// A catalog built from the files alone has the one album.
			anew := openManaged(t, ctx, t.TempDir()+"/anew.db", m.root(t))
			scanLib(t, ctx, anew)
			albums := map[model.PID]bool{}
			for _, title := range []string{"Song 1", "Song 2", "Song 3"} {
				v, err := anew.Get(ctx, itemPIDByTitle(t, ctx, anew, title))
				if err != nil {
					t.Fatal(err)
				}
				albums[v.AlbumPID] = true
			}
			if len(albums) != 1 {
				t.Errorf("built anew the songs are on %d albums, want one", len(albums))
			}
		})
	}
}

// root is the library's.
func (m *identified) root(t *testing.T) string {
	t.Helper()
	libs, err := m.lib.Libraries(context.Background())
	if err != nil || len(libs) != 1 {
		t.Fatalf("libraries = %v (err %v), want one", libs, err)
	}
	return string(libs[0].Root)
}

// TestTwoMergedReleasesKeepTheirIDs: both sides of a merge name a release, and neither owes the
// other's. A write-back of the kept one's values leaves the second's ids in its file.
func TestTwoMergedReleasesKeepTheirIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", release: releaseX, group: releaseGroupX},
		taggedSong{folder: "two", artist: "Alfa", albumArtist: "Alfa", album: "One (Japan)", release: releaseY, group: releaseGroupX})
	if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 1)); err != nil {
		t.Fatal(err)
	}
	for i := range m.pids {
		if owed := owedFields(t, ctx, m.db, m.pids[i]); owed != "" {
			t.Errorf("song %d's file is owed %q, want nothing", i+1, owed)
		}
	}
	if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, map[string]string{"label": "EMI"}, waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	if r, g := fileIDs(t, m.paths[1]); r != releaseY || g != releaseGroupX {
		t.Errorf("the second release's file names %q in %q, want its own", r, g)
	}
}
