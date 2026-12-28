package tests

import (
	"context"
	"fmt"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// approvedSong is a library with a rip of One by Alfa whose release group is matched, and one song
// from a channel in a folder of its own, approved to an edition of it: given its names, its release
// id and, by the pass that writes into files, its group's id.
func approvedSong(t *testing.T, ctx context.Context) *identified {
	t.Helper()
	m := newSongs(t, ctx, taggedSong{folder: "rip", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: "rip", artist: "Alfa", albumArtist: "Alfa", album: "One"},
		taggedSong{folder: "yt", artist: "Alfa Official", album: "Upload"})
	m.setID(t, model.MergeReleaseGroup, m.album, releaseGroupX)
	if err := m.lib.EditFields(ctx, m.pids[2], map[string]string{"artist": "Alfa", "album_artist": "Alfa", "album": "One"},
		waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	m.setID(t, model.MergeAlbum, m.on(t, 2), releaseX)
	tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_RELEASEGROUPID", releaseGroupX}})
	scanLib(t, ctx, m.lib)
	if m.group(t, m.on(t, 2)) != m.group(t, m.album) || m.on(t, 2) == m.album {
		t.Fatal("the approved song is not on an edition of its own in the rip's group; the test's premise is gone")
	}
	return m
}

func (m *identified) star(t *testing.T, ctx context.Context, album model.PID) {
	t.Helper()
	if _, err := m.lib.SetEntityStar(ctx, "", model.MergeAlbum, album, true, nil); err != nil {
		t.Fatal(err)
	}
}

func (m *identified) wantStarred(t *testing.T, ctx context.Context, album model.PID) {
	t.Helper()
	starred, err := m.lib.StarredEntities(ctx, "", model.MergeAlbum)
	if err != nil || len(starred) != 1 || starred[0].EntityPID != album {
		t.Errorf("starred albums = %+v (err %v), want %s alone", starred, err, album)
	}
}

// giveUploadNames puts the names back that the song came with.
func (m *identified) giveUploadNames(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := m.lib.EditFields(ctx, m.pids[2], map[string]string{"artist": "Alfa Official", "album_artist": "", "album": "Upload"},
		waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
}

// wantUndone checks that the approval is gone: no id left in the song's file, the song on an album
// and in a group of its own names, now and after its file is read again, and the rip as it was.
func (m *identified) wantUndone(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, when := range []string{"undone", "read again"} {
		if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
			t.Errorf("%s: the song's file names release %q and group %q, want neither", when, r, g)
		}
		if got := owedFields(t, ctx, m.db, m.pids[2]); got != "" {
			t.Errorf("%s: the song's file is owed %q, want nothing", when, got)
		}
		v, err := m.lib.Get(ctx, m.pids[2])
		if err != nil {
			t.Fatal(err)
		}
		if v.AlbumPID == m.album || v.ReleaseGroupPID == m.group(t, m.album) {
			t.Errorf("%s: the song is on album %s in group %s, want none of the rip's", when, v.AlbumPID, v.ReleaseGroupPID)
		}
		if got := catalogScalar[string](t, ctx, m.db, "SELECT al.title || ' ' || COALESCE(al.mbid, '-') || ' in ' || rg.title || ' ' || COALESCE(rg.mbid, '-') FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(v.AlbumPID)); got != "Upload - in Upload -" {
			t.Errorf("%s: the song's album is %q, want Upload - in Upload -", when, got)
		}
		if got := catalogScalar[string](t, ctx, m.db, "SELECT COALESCE(rg.mbid, '-') || ' ' || (SELECT COUNT(*) FROM track t WHERE t.album_id = al.id) FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(m.album)); got != releaseGroupX+" 2" {
			t.Errorf("%s: the rip is %q, want its group's id and both songs", when, got)
		}
		if folds := catalogScalar[int](t, ctx, m.db, "SELECT COUNT(*) FROM entity_fold WHERE entity_type = 'album'"); folds != 0 {
			t.Errorf("%s: %d album folds are left, want none", when, folds)
		}
		m.reread(t)
	}
}

// TestAnApprovedSongIsTakenOffItsRelease: a song approved to an edition is detached and then given
// its own names back. It is its album's only song, so the album goes with it, with its star.
func TestAnApprovedSongIsTakenOffItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := approvedSong(t, ctx)
	album := m.on(t, 2)
	m.star(t, ctx, album)
	rep, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("detach of an album's only song: %v", err)
	}
	if rep.OldAlbumPID != album || rep.NewAlbumPID != album || rep.StripsOwed != 0 {
		t.Errorf("report = %+v, want album %s left and kept with nothing owed", rep, album)
	}
	if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
		t.Errorf("the detached song's file names release %q and group %q, want neither", r, g)
	}
	m.giveUploadNames(t, ctx)
	if got := m.on(t, 2); got != album {
		t.Errorf("the song is on %s, want the album it brought along, %s", got, album)
	}
	m.wantUndone(t, ctx)
	m.wantStarred(t, ctx, album)
}

// TestASongNamedBackIsTakenOffItsGroup: the album's id is cleared and the song's names are given
// back before the detach. The group's id in its file has held it in the group until then.
func TestASongNamedBackIsTakenOffItsGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := approvedSong(t, ctx)
	m.setID(t, model.MergeAlbum, m.on(t, 2), "")
	m.giveUploadNames(t, ctx)
	if _, g := fileIDs(t, m.paths[2]); g != releaseGroupX {
		t.Fatalf("the file names group %q before the detach; the test's premise is gone", g)
	}
	if _, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{WriteBack: true}); err != nil {
		t.Fatalf("detach of a song its file's group id holds: %v", err)
	}
	m.wantUndone(t, ctx)
}

// TestACatalogOnlyUndoIsPaidLater: the same undo with no file written. The strips are owed, the song
// leaves the group all the same once it has its names back, and a detach with write-back pays.
func TestACatalogOnlyUndoIsPaidLater(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := approvedSong(t, ctx)
	rep, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.StripsOwed != 1 {
		t.Errorf("strips owed = %d, want the one file's", rep.StripsOwed)
	}
	// Its names have it in the rip's group still, whose id its file is only yet to give up.
	if _, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{}); waxerr.ReasonOf(err) != model.ReasonDetachStripOwed {
		t.Errorf("detach at once again = %v, want %s", err, model.ReasonDetachStripOwed)
	}
	if err := m.lib.EditFields(ctx, m.pids[2], map[string]string{"artist": "Alfa Official", "album_artist": "", "album": "Upload"},
		waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	if m.group(t, m.on(t, 2)) == m.group(t, m.album) {
		t.Error("the song is still in the rip's group, by an id its file is to give up")
	}
	if _, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{}); waxerr.ReasonOf(err) != model.ReasonDetachStripOwed {
		t.Errorf("detach again without a write = %v, want %s", err, model.ReasonDetachStripOwed)
	}
	again, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{WriteBack: true})
	if err != nil || again.OldAlbumPID != "" || again.StripsOwed != 0 {
		t.Errorf("detach again = %+v (err %v), want the strips paid and no album left", again, err)
	}
	m.giveUploadNames(t, ctx)
	m.wantUndone(t, ctx)
}

// TestADetachOffAGroupAlone: songs tagged with a release group and no release are detached one by
// one. Each goes where its names say, the last with the album, and the group's id comes off its file.
func TestADetachOffAGroupAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("another album in the group %v", shared), func(t *testing.T) {
			t.Parallel()
			song := taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", group: releaseGroupX}
			songs := []taggedSong{song, song}
			if shared {
				songs = append(songs, taggedSong{folder: "two", artist: "Alfa", albumArtist: "Alfa", album: "One (Deluxe)", release: releaseY, group: releaseGroupX})
			}
			m := newSongs(t, ctx, songs...)
			group := m.group(t, m.album)
			for i := range 2 {
				rep, err := m.lib.Detach(ctx, m.pids[i], waxbin.DetachOptions{WriteBack: true})
				if err != nil {
					t.Fatalf("detach song %d: %v", i+1, err)
				}
				// The last to leave a group with nothing else in it takes that along, without its id.
				if id := catalogScalar[string](t, ctx, m.db, "SELECT COALESCE(mbid, '-') FROM release_group WHERE pid = ?", string(rep.NewReleaseGroupPID)); id != "-" || rep.StripsOwed != 0 ||
					rep.NewReleaseGroupPID == group && (shared || i == 0) {
					t.Errorf("song %d: report = %+v into a group with id %q, want it off group %s with nothing owed", i+1, rep, id, group)
				}
				if _, g := fileIDs(t, m.paths[i]); g != "" {
					t.Errorf("song %d's file names group %q, want none", i+1, g)
				}
			}
			for _, when := range []string{"detached", "read again"} {
				if a, b := m.on(t, 0), m.on(t, 1); a != b {
					t.Errorf("%s: the songs are on %s and %s, want one album of their names", when, a, b)
				}
				if shared {
					if g := m.group(t, m.on(t, 2)); g != group || g == m.group(t, m.on(t, 0)) {
						t.Errorf("%s: the deluxe edition is in group %s, want %s to itself", when, g, group)
					}
					if _, g := fileIDs(t, m.paths[2]); g != releaseGroupX {
						t.Errorf("%s: the deluxe edition's file names group %q, want its own still", when, g)
					}
				}
				m.reread(t)
			}
		})
	}
}

// TestAnOnlySongJoinsItsTwin: an album's only song is detached where its names already make an album
// in its folder. The two are one then, with the star of the one that went.
func TestAnOnlySongJoinsItsTwin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	song := taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One"}
	tagged := song
	tagged.release, tagged.group = releaseX, releaseGroupX
	m := newSongs(t, ctx, song, tagged)
	album := m.on(t, 1)
	if album == m.album {
		t.Fatal("the tagged song is on its sibling's album; the test's premise is gone")
	}
	m.star(t, ctx, album)
	rep, err := m.lib.Detach(ctx, m.pids[1], waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OldAlbumPID != album || rep.NewAlbumPID != m.album {
		t.Errorf("report = %+v, want from %s onto %s", rep, album, m.album)
	}
	m.wantStarred(t, ctx, m.album)
	m.reread(t)
	if got := m.albums(t); got != "11" {
		t.Errorf("read again the songs are on albums %s, want one", got)
	}
}

// TestADetachSaysWhatHoldsTheSong: a song its own names keep on an album whose group's id its file
// names is refused, and so is one a merge brought in, each in words that are true of it.
func TestADetachSaysWhatHoldsTheSong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	song := taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One"}
	m := newSongs(t, ctx, song, song, taggedSong{folder: "two", artist: "Beta", albumArtist: "Beta", album: "Bonus"})
	m.setID(t, model.MergeReleaseGroup, m.album, releaseGroupX)
	_, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{})
	if waxerr.ReasonOf(err) != model.ReasonDetachOwnTags {
		t.Errorf("detach of a song its names keep = %v, want %s", err, model.ReasonDetachOwnTags)
	}
	if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 2)); err != nil {
		t.Fatal(err)
	}
	m.setID(t, model.MergeAlbum, m.album, releaseX)
	if _, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{}); waxerr.ReasonOf(err) != model.ReasonDetachFolded {
		t.Errorf("detach of a merged song = %v, want %s", err, model.ReasonDetachFolded)
	}
}

// TestADetachBesideTrashedSongs: every other song of an approved album is in the trash. The one left
// is all there is of the album, which gives its id up with it.
func TestADetachBesideTrashedSongs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	song := taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One"}
	m := newSongs(t, ctx, song, song)
	m.setID(t, model.MergeAlbum, m.album, releaseX)
	if _, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{WriteBack: true}); waxerr.ReasonOf(err) != model.ReasonDetachOwnTags {
		t.Fatalf("detach beside another song = %v, want %s", err, model.ReasonDetachOwnTags)
	}
	trashOne(t, ctx, m.lib, m.pids[1], model.DeleteTrash)
	rep, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.NewAlbumPID != m.album || rep.StripsOwed != 0 {
		t.Errorf("report = %+v, want album %s kept with nothing owed", rep, m.album)
	}
	if got := catalogScalar[string](t, ctx, m.db, "SELECT COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.album)); got != "-" {
		t.Errorf("the album has id %q, want none", got)
	}
	if r, _ := fileIDs(t, m.paths[0]); r != "" {
		t.Errorf("the file names %q, want none", r)
	}
	m.reread(t)
}
