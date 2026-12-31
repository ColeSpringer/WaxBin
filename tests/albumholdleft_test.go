package tests

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// soloAndUpload is a library with One by Alfa, one song of a release its file names or, matched, was
// given, Two by Beta, and a third song uploaded under names of its own. All lie in folders of their own.
func soloAndUpload(t *testing.T, ctx context.Context, matched bool) *identified {
	t.Helper()
	one := taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", release: releaseX}
	if matched {
		one.release = ""
	}
	m := newSongs(t, ctx, one, taggedSong{folder: "two", artist: "Beta", albumArtist: "Beta", album: "Two"}, taggedSong{folder: "yt", artist: "Channel", album: "Upload"})
	if matched {
		m.setID(t, model.MergeAlbum, m.album, releaseX)
	}
	return m
}

// TestADetachedOnlySongLeavesItsGuests: an album's only song of its own is taken off its release while
// another song has been put on the album. It goes to an album of its names, and the one put there
// keeps the release, with its star.
func TestADetachedOnlySongLeavesItsGuests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, matched := range []bool{false, true} {
		for _, lent := range []bool{false, true} {
			for _, how := range []string{"detached", "taken off"} {
				t.Run(fmt.Sprintf("matched %v, id lent %v, %s", matched, lent, how), func(t *testing.T) {
					t.Parallel()
					m := soloAndUpload(t, ctx, matched)
					m.star(t, ctx, m.album)
					m.putOn(t, ctx, m.album, lent, nil)
					owedBefore := owedFields(t, ctx, m.db, m.pids[2])
					if how == "detached" {
						rep, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{WriteBack: true})
						if err != nil {
							t.Fatal(err)
						}
						if rep.StripsOwed != 0 || rep.OldAlbumPID != m.album || rep.NewAlbumPID == m.album {
							t.Errorf("report = %+v, want the album left and no strip owed", rep)
						}
					} else if err := m.lib.EditFields(ctx, m.pids[0], nil, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{Off: true}}); err != nil {
						t.Fatal(err)
					}
					m.twice(t, func(when string) {
						if m.on(t, 0) == m.album || m.on(t, 2) != m.album {
							t.Errorf("%s: the songs are on albums %s, want the one put there alone on the release", when, m.albums(t))
						}
						if left, own := m.titleOf(t, ctx, 2), m.titleOf(t, ctx, 0); left != "One "+releaseX || own != "One -" {
							t.Errorf("%s: the album is %q and the first song's own %q, want One on its release and One with no id", when, left, own)
						}
						m.wantStarred(t, ctx, m.album)
						for i, want := range map[int]string{0: "", 2: map[bool]string{true: releaseX, false: ""}[lent]} {
							if r, _ := fileIDs(t, m.paths[i]); r != want {
								t.Errorf("%s: song %d's file names %q, want %q", when, i+1, r, want)
							}
						}
						if owed := owedFields(t, ctx, m.db, m.pids[0]); owed != "" {
							t.Errorf("%s: the first song's file is owed %q, want nothing", when, owed)
						}
						if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != owedBefore {
							t.Errorf("%s: the file of the song put there is owed %q, want %q as before", when, owed, owedBefore)
						}
					})
				})
			}
		}
	}
}

// TestAnUnfoldAfterTheArtistIsRenamed: the merged album's artist is given another name, in the catalog
// or by another program, before the merge is undone. The song put on that album goes back with its own,
// and with those that kept the name where only one of them was given another.
func TestAnUnfoldAfterTheArtistIsRenamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for how, want := range map[string]string{"renamed": "1211", "retagged": "1211", "one retagged": "1233"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			one := taggedSong{folder: "m", artist: "Alfa", albumArtist: "Alfa", album: "One"}
			m := newSongs(t, ctx, one, taggedSong{folder: "n", artist: "Beta", albumArtist: "Beta", album: "Two"}, taggedSong{folder: "yt", artist: "Channel", album: "Upload"}, one)
			m.putOn(t, ctx, m.album, false, nil)
			if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.on(t, 1), m.album); err != nil {
				t.Fatal(err)
			}
			if how == "renamed" {
				v, err := m.lib.Get(ctx, m.pids[0])
				if err != nil {
					t.Fatal(err)
				}
				if _, err := m.lib.RenameEntity(ctx, model.MergeArtist, v.ArtistPID, map[string]string{"name": "Alfred"}, waxbin.RenameOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, i := range map[string][]int{"retagged": {0, 3}, "one retagged": {0}}[how] {
					tagFile(t, ctx, m.paths[i], [][]string{{"ARTIST", "Alfred"}, {"ALBUMARTIST", "Alfred"}})
				}
				scanLib(t, ctx, m.lib)
			}
			if got := m.albums(t); got != "1111" {
				t.Fatalf("%s, the songs are on albums %s, want one", how, got)
			}
			page, err := m.lib.EntityFolds(ctx, model.MergeAlbum, "", 10)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, f := range page.Folds {
				keys = append(keys, f.Key)
			}
			if _, err := m.lib.Unfold(ctx, model.MergeAlbum, keys, waxbin.UnfoldOptions{ReResolve: true}); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"unfolded", "read again"} {
				if got := m.albums(t); got != want {
					t.Errorf("%s: the songs are on albums %s, want %s", when, got, want)
				}
				m.reread(t)
			}
		})
	}
}

const uploadRecording = "11111111-2222-4333-8444-555555555555"

// anotherCopy puts a file of the third song in the library, tagged with the release Y: the same audio
// or another encoding of its recording.
func (m *identified) anotherCopy(t *testing.T, ctx context.Context, sameAudio bool) string {
	t.Helper()
	p := filepath.Join(filepath.Dir(filepath.Dir(m.paths[0])), "new", "3.mp3")
	seed := byte(99)
	if sameAudio {
		seed = 3
	}
	writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 3", Artist: "Channel", Album: "Upload", Track: 3, Audio: testaudio.AudioWithSeed(seed)}))
	tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}, {"MUSICBRAINZ_ALBUMID", releaseY}})
	scanLib(t, ctx, m.lib)
	if got := itemPIDByTitle(t, ctx, m.lib, "Song 3"); got != m.pids[2] {
		t.Fatalf("the copy is item %s, want it to back %s; the test's premise is gone", got, m.pids[2])
	}
	return p
}

// wantOnItsRelease checks that the third song is on an album of its own by the release Y, which the
// file at path names and owes nothing of.
func (m *identified) wantOnItsRelease(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	for _, when := range []string{"cataloged", "read again"} {
		if got := catalogScalar[string](t, ctx, m.db, "SELECT COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.on(t, 2))); m.on(t, 2) == m.album || got != releaseY {
			t.Errorf("%s: the songs are on albums %s, the third's of release %s, want it on its own of %s", when, m.albums(t), got, releaseY)
		}
		if r, _ := fileIDs(t, path); r != releaseY {
			t.Errorf("%s: the file names %q, want %s still", when, r, releaseY)
		}
		if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "" {
			t.Errorf("%s: the file is owed %q, want nothing", when, owed)
		}
		m.reread(t)
	}
}

// TestAnotherFileOfASongPutOnAnAlbum: a song put on an album is deleted, and another copy of it comes
// in that names a release of its own. That is where the song goes, taken off the album meanwhile or not.
func TestAnotherFileOfASongPutOnAnAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, off := range []bool{false, true} {
		for _, sameAudio := range []bool{false, true} {
			t.Run(fmt.Sprintf("taken off first %v, the same audio %v", off, sameAudio), func(t *testing.T) {
				t.Parallel()
				m := soloAndUpload(t, ctx, false)
				tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_TRACKID", uploadRecording}})
				scanLib(t, ctx, m.lib)
				m.putOn(t, ctx, m.album, true, nil)
				trashOne(t, ctx, m.lib, m.pids[2], model.DeleteTrash)
				if off {
					m.putOn(t, ctx, "", false, nil)
				}
				m.wantOnItsRelease(t, ctx, m.anotherCopy(t, ctx, sameAudio))
			})
		}
	}
}

// TestASongOfAReleasePutOnAnAlbumInTheTrash: a song whose file names a release is put on another
// album while the file is in the trash. Restored it stays there, and taken off it goes back to its
// release, whose id the file keeps.
func TestASongOfAReleasePutOnAnAlbumInTheTrash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := soloAndUpload(t, ctx, false)
	tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}})
	scanLib(t, ctx, m.lib)
	trashOne(t, ctx, m.lib, m.pids[2], model.DeleteTrash)
	m.putOn(t, ctx, m.album, false, nil)
	gone, err := m.lib.Trash(ctx, false, 0)
	if err != nil || len(gone) != 1 {
		t.Fatalf("trash = %v (err %v), want the one file", gone, err)
	}
	if err := m.lib.RestoreTrash(ctx, gone[0].PID); err != nil {
		t.Fatal(err)
	}
	if m.on(t, 2) != m.album {
		t.Errorf("restored, the songs are on albums %s, want the third with the first", m.albums(t))
	}
	m.putOn(t, ctx, "", true, nil)
	m.wantOnItsRelease(t, ctx, m.paths[2])
}

// TestASongPutOnOneAlbumThenAnotherOwesNothingOfTheFirst: its file owes what it would have, had it
// been put on the second at once.
func TestASongPutOnOneAlbumThenAnotherOwesNothingOfTheFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, second := range []string{"no id", "a guessed one", "one its file names"} {
		t.Run("the second has "+second, func(t *testing.T) {
			t.Parallel()
			var owed []string
			for _, first := range []bool{false, true} {
				m := soloAndUpload(t, ctx, false)
				two := m.on(t, 1)
				switch second {
				case "one its file names":
					m.setID(t, model.MergeAlbum, two, releaseY)
				case "a guessed one":
					if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, two, map[string]string{"mbid": releaseY},
						waxbin.EntityEditOptions{Lock: model.LockUnchanged, Source: model.SourceEnrichment, Provider: model.EnrichProviderMBEdition}); err != nil {
						t.Fatal(err)
					}
				}
				if first {
					m.putOn(t, ctx, m.album, false, nil)
				}
				m.putOn(t, ctx, two, false, nil)
				owed = append(owed, owedFields(t, ctx, m.db, m.pids[2]))
			}
			if owed[0] != owed[1] {
				t.Errorf("the file is owed %q, want %q as if put there at once", owed[1], owed[0])
			}
		})
	}
}

// TestARenamedAlbumLeavesAGuestItsNames: an album is given another title. A song put there under names
// of its own keeps them, in the catalog and its file, and goes by them again once it is off. One put
// there under the album's names takes the new title with it.
func TestARenamedAlbumLeavesAGuestItsNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, et := range []model.MergeEntity{model.MergeAlbum, model.MergeReleaseGroup} {
		for _, own := range []bool{true, false} {
			t.Run(fmt.Sprintf("the %s, names of its own %v", et, own), func(t *testing.T) {
				t.Parallel()
				m := ripAndUpload(t, ctx, "", "")
				fields, want, artist := map[string]string(nil), "Upload", ""
				if !own {
					fields, want, artist = map[string]string{"album": "One", "album_artist": "Alfa"}, "Uno", "Alfred"
				}
				m.putOn(t, ctx, m.album, true, fields)
				pid := m.album
				if et == model.MergeReleaseGroup {
					pid = m.group(t, m.album)
				}
				if _, err := m.lib.RenameEntity(ctx, et, pid, map[string]string{"album": "Uno", "album_artist": "Alfred"}, waxbin.RenameOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
					t.Fatal(err)
				}
				for _, when := range []string{"renamed", "read again"} {
					if got := m.albums(t); got != "111" || m.on(t, 0) != m.album {
						t.Errorf("%s: the songs are on albums %s, want the one renamed", when, got)
					}
					v, err := m.lib.Get(ctx, m.pids[2])
					if err != nil {
						t.Fatal(err)
					}
					if tag := rawTag(t, ctx, m.paths[2], "ALBUM"); v.Album != want || v.AlbumArtist != artist || fmt.Sprint(tag) != "["+want+"]" {
						t.Errorf("%s: the song says %q by %q and its file %q, want %q by %q", when, v.Album, v.AlbumArtist, tag, want, artist)
					}
					m.reread(t)
				}
			})
		}
	}
}

// TestReleaseStripsOwed names the songs taken off an album whose files name its release still, which
// the next read of them goes by.
func TestReleaseStripsOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := soloAndUpload(t, ctx, false)
	m.putOn(t, ctx, m.album, true, nil)
	owing := func(want ...model.PID) {
		t.Helper()
		if got, err := m.lib.ReleaseStripsOwed(ctx, m.pids); err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("owing = %v (err %v), want %v", got, err, want)
		}
	}
	owing()
	m.putOn(t, ctx, "", false, nil)
	owing(m.pids[2])
	m.putOn(t, ctx, "", true, nil)
	owing()
	m.reread(t)
	if got := m.albums(t); got != "123" {
		t.Errorf("paid and read again, the songs are on albums %s, want each on its own", got)
	}
}
