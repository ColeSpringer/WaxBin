package tests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
)

// lockID sets the id of song 0's album and locks it, with write-back or without.
func (m *identified) lockID(t *testing.T, id string, write bool) error {
	t.Helper()
	_, err := m.lib.EditEntity(context.Background(), model.MergeAlbum, m.album, map[string]string{"mbid": id},
		waxbin.EntityEditOptions{WriteBack: write, Lock: model.LockOn, Force: model.ForceAll})
	return err
}

// named lists the release each file names.
func (m *identified) named(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, path := range m.paths {
		out = append(out, strings.Join(rawTag(t, context.Background(), path, "MUSICBRAINZ_ALBUMID"), "+"))
	}
	return out
}

// TestALockedAlbumIDIsWrittenBackOverAnothers: an album's release id is set, written and locked.
// Another program writes another into its files. The songs stay on the album through a scan and a
// forced one, their files owe the id, and setting it again puts it back into them. A library that
// is read only goes on owing it.
func TestALockedAlbumIDIsWrittenBackOverAnothers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, readOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "writable", true: "read only"}[readOnly], func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One"}, taggedSong{folder: "one", artist: "Alfa", album: "One"})
			if err := m.lockID(t, releaseX, true); err != nil {
				t.Fatal(err)
			}
			for _, path := range m.paths {
				tagFile(t, ctx, path, [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupY}, {"ALBUM", "Uno"}})
			}
			scanLib(t, ctx, m.lib)
			for _, when := range []string{"scanned", "read again"} {
				if got := m.albums(t); got != "11" || m.on(t, 0) != m.album {
					t.Errorf("%s: the songs are on albums %s, want 11, the locked one", when, got)
				}
				for i, pid := range m.pids {
					if got := owedOn(t, ctx, m.lib, pid); !slices.Contains(got, model.OwedAlbumMBID) {
						t.Errorf("%s: song %d's file owes %v, want the album's id among them", when, i+1, got)
					}
				}
				m.reread(t)
			}
			if readOnly {
				libs, err := m.lib.Libraries(ctx)
				if err != nil || len(libs) != 1 {
					t.Fatalf("libraries = %d (err %v)", len(libs), err)
				}
				setReadOnly(t, ctx, m.lib, libs[0].PID, true)
			}
			err := m.lockID(t, releaseX, true)
			var unwritten *waxbin.WriteBackError
			if readOnly != errors.As(err, &unwritten) || !readOnly && err != nil {
				t.Fatalf("setting the id again: %v", err)
			}
			want, owes := []string{releaseX, releaseX}, false
			if readOnly {
				want, owes = []string{releaseY, releaseY}, true
			}
			if got := m.named(t); !slices.Equal(got, want) {
				t.Errorf("the files name %q, want %q", got, want)
			}
			m.reread(t)
			for i, pid := range m.pids {
				if got := owedOn(t, ctx, m.lib, pid); slices.Contains(got, model.OwedAlbumMBID) != owes {
					t.Errorf("song %d's file owes %v after the write", i+1, got)
				}
			}
			if got := m.albums(t); got != "11" || m.on(t, 0) != m.album {
				t.Errorf("after the write the songs are on albums %s, want 11", got)
			}
		})
	}
}

// TestAScanIgnoringLocksMovesALockedAlbum: a forced scan told to ignore locks takes the word of
// the files, whether it is the first to read what they say now or not. The album is the release they
// name, and its id stays locked.
func TestAScanIgnoringLocksMovesALockedAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, read := range []bool{false, true} {
		t.Run(fmt.Sprintf("read before %v", read), func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One"}, taggedSong{folder: "one", artist: "Alfa", album: "One"})
			if err := m.lockID(t, releaseX, true); err != nil {
				t.Fatal(err)
			}
			for _, path := range m.paths {
				tagFile(t, ctx, path, [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}})
			}
			if read {
				scanLib(t, ctx, m.lib)
			}
			if _, err := m.lib.Scan(ctx, waxbin.ScanRequest{Force: true, IgnoreLocks: true}); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"scanned", "read again"} {
				if got := m.albums(t); got != "11" || m.on(t, 0) != m.album {
					t.Errorf("%s: the songs are on albums %s, want 11, the one they were on", when, got)
				}
				if got := catalogScalar[string](t, ctx, m.db, `SELECT GROUP_CONCAT(al.mbid || ' ' || (SELECT locked FROM entity_curation WHERE entity_type = 'album' AND entity_id = al.id AND field = 'mbid')) FROM album al`); got != releaseY+" 1" {
					t.Errorf("%s: albums = %q, want the one with the files' id, locked", when, got)
				}
				m.reread(t)
			}
		})
	}
}

// TestALockedAlbumTakesItsSongBackFromTheTrash: a song of an album is in the trash while the
// album's id is set and locked. It comes back naming the release it had, and is the album's.
func TestALockedAlbumTakesItsSongBackFromTheTrash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One", release: releaseY}, taggedSong{folder: "one", artist: "Alfa", album: "One", release: releaseY})
	trashOne(t, ctx, m.lib, m.pids[1], model.DeleteTrash)
	if err := m.lockID(t, releaseX, true); err != nil {
		t.Fatal(err)
	}
	gone, err := m.lib.Trash(ctx, false, 0)
	if err != nil || len(gone) != 1 {
		t.Fatalf("trash = %d (err %v), want the one song", len(gone), err)
	}
	if err := m.lib.RestoreTrash(ctx, gone[0].PID); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"restored", "read again"} {
		if got := m.albums(t); got != "11" || m.on(t, 0) != m.album {
			t.Errorf("%s: the songs are on albums %s, want 11, the locked one", when, got)
		}
		if got := owedOn(t, ctx, m.lib, m.pids[1]); !slices.Contains(got, model.OwedAlbumMBID) {
			t.Errorf("%s: the song's file owes %v, want the album's id", when, got)
		}
		m.reread(t)
	}
}

// TestACopyOnALockedAlbumStaysACopy: a song of a locked album has a copy in another folder, which
// another program gives another release. The copy is the song's still, and the song the album's.
func TestACopyOnALockedAlbumStaysACopy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One"}, taggedSong{folder: "one", artist: "Alfa", album: "One"})
	if err := m.lockID(t, releaseX, true); err != nil {
		t.Fatal(err)
	}
	audio, err := os.ReadFile(m.paths[0])
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(filepath.Dir(m.paths[0])), "phone", "1.mp3")
	writeFile(t, other, audio)
	scanLib(t, ctx, m.lib)
	tagFile(t, ctx, other, [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}, {"ALBUM", "Phone"}})
	scanLib(t, ctx, m.lib)
	for _, when := range []string{"scanned", "read again"} {
		if got := m.albums(t); got != "11" || m.on(t, 0) != m.album {
			t.Errorf("%s: the songs are on albums %s, want 11, the locked one", when, got)
		}
		if n := catalogScalar[int](t, ctx, m.db, "SELECT COUNT(*) FROM playable_item"); n != 2 {
			t.Errorf("%s: items = %d, want the copy to be no song of its own", when, n)
		}
		m.reread(t)
	}
}

// TestADetachOffALockedAlbumLeavesTheFilesRelease: another program gave a song of a locked album the
// release it is really of. It stays, as the lock has it, until it is detached. It is then on the
// album its file names, and the write-back takes none of that off the file.
func TestADetachOffALockedAlbumLeavesTheFilesRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, id := range []string{releaseX, ""} {
		for _, write := range []bool{true, false} {
			t.Run(fmt.Sprintf("locked to %q, written %v", id, write), func(t *testing.T) {
				t.Parallel()
				m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One"}, taggedSong{folder: "one", artist: "Alfa", album: "One"})
				for _, v := range []string{releaseX, id} {
					if err := m.lockID(t, v, true); err != nil {
						t.Fatal(err)
					}
				}
				tagFile(t, ctx, m.paths[1], [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupY}, {"ALBUM", "Other"}})
				scanLib(t, ctx, m.lib)
				if got := m.on(t, 1); got != m.album {
					t.Fatalf("the song is on %s, want %s, which is locked; the test's premise is gone", got, m.album)
				}
				if _, err := m.lib.Detach(ctx, m.pids[1], waxbin.DetachOptions{WriteBack: write}); err != nil {
					t.Fatal(err)
				}
				if a, b := rawTag(t, ctx, m.paths[1], "MUSICBRAINZ_ALBUMID"), rawTag(t, ctx, m.paths[1], "MUSICBRAINZ_RELEASEGROUPID"); !slices.Equal(a, []string{releaseY}) || !slices.Equal(b, []string{releaseGroupY}) {
					t.Errorf("the file names %q of %q, want what it was given", a, b)
				}
				was := m.on(t, 1)
				for _, when := range []string{"detached", "read again"} {
					if got := m.on(t, 1); got == m.album || got != was || m.on(t, 0) != m.album {
						t.Errorf("%s: the songs are on albums %s", when, m.albums(t))
					}
					if got := catalogScalar[string](t, ctx, m.db, "SELECT match_key FROM album WHERE pid = ?", string(m.on(t, 1))); got != "mbid:"+releaseY {
						t.Errorf("%s: the song's album is keyed %q, want the release its file names", when, got)
					}
					if got := owedOn(t, ctx, m.lib, m.pids[1]); len(got) != 0 {
						t.Errorf("%s: the song's file owes %v, want nothing", when, got)
					}
					m.reread(t)
				}
			})
		}
	}
}

// TestALockedGroupIsNotWrittenIntoAnotherAlbum: a song of an album whose release group is locked and
// the songs of another album are given one release by another program. Writing the group's id again
// reaches the files of its own album alone.
func TestALockedGroupIsNotWrittenIntoAnotherAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const locked = "7aa27a5f-5c0c-4b5f-9a5e-0f8d9f3f2e01"
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One"}, taggedSong{folder: "one", artist: "Alfa", album: "One"},
		taggedSong{folder: "two", artist: "Beta", album: "Two"}, taggedSong{folder: "two", artist: "Beta", album: "Two"})
	group := m.group(t, m.album)
	set := func() {
		t.Helper()
		if _, err := m.lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": locked},
			waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn, Force: model.ForceAll}); err != nil {
			t.Fatal(err)
		}
	}
	set()
	for _, path := range m.paths[1:] {
		tagFile(t, ctx, path, [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupY}, {"ALBUM", "Two"}, {"ARTIST", "Beta"}, {"ALBUMARTIST", "Beta"}})
	}
	scanLib(t, ctx, m.lib)
	set()
	for i, want := range []string{locked, releaseGroupY, releaseGroupY, releaseGroupY} {
		if got := rawTag(t, ctx, m.paths[i], "MUSICBRAINZ_RELEASEGROUPID"); !slices.Equal(got, []string{want}) {
			t.Errorf("song %d's file names the group %q, want %s", i+1, got, want)
		}
	}
	m.reread(t)
	if got := m.albums(t); got != "1222" {
		t.Errorf("the songs are on albums %s, want 1222", got)
	}
}

// TestADetachPaysAClearReadAgain: an album's release id was cleared, which locks it so, and its files
// name it still. However often they are read, the id is one the catalog gave up: a detach with
// write-back takes it off a song's file and leaves the song where it is.
func TestADetachPaysAClearReadAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One", release: releaseX}, taggedSong{folder: "one", artist: "Alfa", album: "One", release: releaseX})
	if err := m.lockID(t, "", false); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		m.reread(t)
	}
	if _, err := m.lib.Detach(ctx, m.pids[1], waxbin.DetachOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got := m.named(t); !slices.Equal(got, []string{releaseX, ""}) {
		t.Errorf("the files name %q, want the detached one's to name none", got)
	}
	m.reread(t)
	if got := m.albums(t); got != "11" || m.on(t, 0) != m.album {
		t.Errorf("the songs are on albums %s, want 11", got)
	}
}

// TestASongWhoseTitleIsLockedGoesWithItsRelease: the album title of one song is set right in the
// catalog alone, which locks it, and its file has it wrong still. Another program then gives the
// files of the album their release id and leaves the titles. The songs are the one album of that
// release, whichever is read first, and no file owes the id's strip.
func TestASongWhoseTitleIsLockedGoesWithItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, wrong := range []int{0, 1} {
		t.Run(fmt.Sprint("song ", wrong+1), func(t *testing.T) {
			t.Parallel()
			songs := []taggedSong{{folder: "one", artist: "Alfa", album: "One"}, {folder: "one", artist: "Alfa", album: "One"}}
			songs[wrong].album = "Oen"
			m := newSongs(t, ctx, songs...)
			if err := m.lib.EditFields(ctx, m.pids[wrong], map[string]string{"album": "One"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
				t.Fatal(err)
			}
			album := m.on(t, 1-wrong)
			for _, path := range m.paths {
				tagFile(t, ctx, path, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupX}})
			}
			scanLib(t, ctx, m.lib)
			for _, when := range []string{"scanned", "read again"} {
				if a, b := m.on(t, 0), m.on(t, 1); a != album || b != album {
					t.Errorf("%s: the songs are on %s and %s, want %s", when, a, b, album)
				}
				if got := catalogScalar[string](t, ctx, m.db, "SELECT COALESCE(mbid, '') FROM album WHERE pid = ?", string(album)); got != releaseX {
					t.Errorf("%s: the album has the id %q, want %s", when, got, releaseX)
				}
				if got := owedOn(t, ctx, m.lib, m.pids[wrong]); !slices.Equal(got, []string{"album"}) {
					t.Errorf("%s: the song's file owes %v, want its title alone", when, got)
				}
				m.reread(t)
			}
		})
	}
}
