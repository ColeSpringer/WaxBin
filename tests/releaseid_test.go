package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

const releaseX, releaseGroupX = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"

// identified is a catalog of one album, One by Alfa, three songs in one folder, known by a
// MusicBrainz release id that the first song's file names.
type identified struct {
	lib   *waxbin.Library
	db    string
	paths []string
	pids  []model.PID
	album model.PID
}

// identifiedBy lists how the album came by its id: its files brought it, a match was written to
// them, or the first alone brought it and was merged into the untagged rest.
var identifiedBy = []string{"tagged", "matched", "merged"}

func newIdentified(t *testing.T, ctx context.Context, by string) *identified {
	t.Helper()
	root := t.TempDir()
	m := &identified{db: filepath.Join(t.TempDir(), "catalog.db")}
	for i := range 3 {
		p := filepath.Join(root, "one", fmt.Sprintf("%d.mp3", i+1))
		writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: fmt.Sprint("Song ", i+1), Artist: "Alfa", AlbumArtist: "Alfa",
			Album: "One", Track: i + 1, Audio: testaudio.AudioWithSeed(byte(i + 1))}))
		if by == "tagged" || by == "merged" && i == 0 {
			tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupX}})
		}
		m.paths = append(m.paths, p)
	}
	m.lib = openManaged(t, ctx, m.db, root)
	scanLib(t, ctx, m.lib)
	for i := range 3 {
		m.pids = append(m.pids, itemPIDByTitle(t, ctx, m.lib, fmt.Sprint("Song ", i+1)))
	}
	m.album = m.on(t, 2)
	switch by {
	case "matched":
		if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": releaseX}, waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
			t.Fatal(err)
		}
	case "merged":
		if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if got := rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_ALBUMID"); !slices.Equal(got, []string{releaseX}) || m.on(t, 0) != m.album {
		t.Fatalf("the first song names release %q on album %s; the test's premise is gone", got, m.on(t, 0))
	}
	return m
}

// on is the album song i is on.
func (m *identified) on(t *testing.T, i int) model.PID {
	t.Helper()
	v, err := m.lib.Get(context.Background(), m.pids[i])
	if err != nil {
		t.Fatal(err)
	}
	return v.AlbumPID
}

// reread reads every file again as a forced scan does, locks honoured.
func (m *identified) reread(t *testing.T) {
	t.Helper()
	if _, err := m.lib.Scan(context.Background(), waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
		t.Fatal(err)
	}
	if rep, err := m.lib.VerifyDerived(context.Background()); err != nil || !rep.Consistent() {
		t.Errorf("verify = %+v (err %v), want consistent", rep, err)
	}
}

// TestASongGoesToTheAlbumAnEditNames: one song of an album known by its release id is given
// another album. It goes there and stays there when its file is read again, which names the
// release no more once the edit is written, and is owed that until then. Given its old title
// back it returns to the album. An edit neither written nor locked gives way to the file.
func TestASongGoesToTheAlbumAnEditNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range identifiedBy {
		for _, how := range []string{"written back", "locked", "neither"} {
			t.Run(by+", "+how, func(t *testing.T) {
				t.Parallel()
				m := newIdentified(t, ctx, by)
				opts := waxbin.EditOptions{WriteBack: how == "written back", Lock: model.LockUnchanged, Force: model.ForceAll}
				if how == "locked" {
					opts.Lock = model.LockOn
				}
				edit := func(album string) {
					t.Helper()
					if err := m.lib.EditFields(ctx, m.pids[0], map[string]string{"album": album}, opts); err != nil {
						t.Fatalf("edit to %q: %v", album, err)
					}
				}
				rest := func(when string) {
					t.Helper()
					if a, b := m.on(t, 1), m.on(t, 2); a != m.album || b != m.album {
						t.Errorf("%s: the other songs are on %s and %s, want %s", when, a, b, m.album)
					}
				}
				edit("Two")
				two := m.on(t, 0)
				if title := catalogScalar[string](t, ctx, m.db, "SELECT title FROM album WHERE pid = ?", string(two)); two == m.album || title != "Two" {
					t.Fatalf("the song is on %s, titled %q, want an album Two of its own", two, title)
				}
				rest("edited")
				owed, names := owedFields(t, ctx, m.db, m.pids[0]), rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_ALBUMID")
				if how == "written back" {
					if got := rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_RELEASEGROUPID"); owed != "" || len(names)+len(got) != 0 {
						t.Errorf("written: the file names %q and %q and is owed %q, want no ids and nothing", names, got, owed)
					}
				} else if want := map[bool]string{true: "album album.mbid", false: "album album.mbid release_group.mbid"}[by == "matched"]; owed != want {
					t.Errorf("the file is owed %q, want %q", owed, want)
				}
				m.reread(t)
				rest("read again")
				if how == "neither" {
					if got := m.on(t, 0); got != m.album {
						t.Errorf("read again, the song is on %s, want the album its file names, %s", got, m.album)
					}
					if owed := owedFields(t, ctx, m.db, m.pids[0]); owed != "" {
						t.Errorf("read again, the file is owed %q, want nothing", owed)
					}
					return
				}
				if got := m.on(t, 0); got != two {
					t.Errorf("read again, the song is on %s, want %s still", got, two)
				}
				edit("One")
				for _, when := range []string{"given its title back", "and read again"} {
					if got := m.on(t, 0); got != m.album {
						t.Errorf("%s: the song is on %s, want its old album %s", when, got, m.album)
					}
					rest(when)
					m.reread(t)
				}
				// The id a person set on the album is one its files are owed.
				if owed, want := owedFields(t, ctx, m.db, m.pids[0]), map[bool]string{true: "album.mbid"}[by == "matched" && how == "written back"]; owed != want {
					t.Errorf("the file is owed %q in the end, want %q", owed, want)
				}
			})
		}
	}
}

// TestASongStaysOnItsReleaseThroughOtherEdits: another artist or album artist on one song of an
// album known by its release id is no other album, and the ids stay in its file.
func TestASongStaysOnItsReleaseThroughOtherEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range identifiedBy {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			m := newIdentified(t, ctx, by)
			for _, edits := range []map[string]string{{"artist": "Beta"}, {"album_artist": "Beta"}, {"album": "One", "genre": "Rock"}} {
				if err := m.lib.EditFields(ctx, m.pids[0], edits, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
					t.Fatalf("edit %v: %v", edits, err)
				}
				for _, when := range []string{"edited", "read again"} {
					if got := m.on(t, 0); got != m.album {
						t.Errorf("%v, %s: the song is on %s, want %s", edits, when, got, m.album)
					}
					m.reread(t)
				}
			}
			if got := rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_ALBUMID"); !slices.Equal(got, []string{releaseX}) {
				t.Errorf("the file names release %q, want %s still", got, releaseX)
			}
		})
	}
}

// TestAnAlbumKnownByItsReleaseRetitledSongBySong: every song of it is given the new title, at
// once or one after another. It ends as one album under that title with its star, and only a
// song that left it on the way there gave up its ids.
func TestAnAlbumKnownByItsReleaseRetitledSongBySong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range identifiedBy {
		for _, atOnce := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, at once %v", by, atOnce), func(t *testing.T) {
				t.Parallel()
				m := newIdentified(t, ctx, by)
				if _, err := m.lib.SetEntityStar(ctx, "", model.MergeAlbum, m.album, true, nil); err != nil {
					t.Fatal(err)
				}
				edits, opts := map[string]string{"album": "Uno"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}
				if atOnce {
					if _, err := m.lib.EditManyFields(ctx, m.pids, edits, opts); err != nil {
						t.Fatal(err)
					}
				}
				for _, pid := range m.pids {
					if err := m.lib.EditFields(ctx, pid, edits, opts); err != nil {
						t.Fatal(err)
					}
				}
				for _, when := range []string{"retitled", "read again"} {
					a, b, c := m.on(t, 0), m.on(t, 1), m.on(t, 2)
					if a != b || b != c {
						t.Errorf("%s: the songs are on %s, %s and %s, want one album", when, a, b, c)
					}
					if atOnce && a != m.album {
						t.Errorf("%s: the album is %s, want %s still", when, a, m.album)
					}
					if stars, err := m.lib.StarredEntities(ctx, "", model.MergeAlbum); err != nil || len(stars) != 1 || stars[0].EntityPID != a {
						t.Errorf("%s: starred = %+v (err %v), want %s", when, stars, err, a)
					}
					m.reread(t)
				}
				if got := rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_ALBUMID"); (len(got) == 1) != atOnce {
					t.Errorf("the first song names release %q", got)
				}
			})
		}
	}
}

// TestASongGivenAnIdentifiedAlbumsTitleJoinsIt: an untagged song is given the title of an album
// known by its release id. Beside its songs and by its artist it joins the album, as it would one
// known by its names, and stays when it is read again. By another artist or in another folder it
// is on an album of its own.
func TestASongGivenAnIdentifiedAlbumsTitleJoinsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, folder, artist string
		joins                bool
	}{{"beside it", "one", "Alfa", true}, {"by another artist", "one", "Beta", false}, {"in another folder", "else", "Alfa", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := newIdentified(t, ctx, "tagged")
			stray := filepath.Join(filepath.Dir(filepath.Dir(m.paths[0])), c.folder, "4.mp3")
			writeFile(t, stray, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 4", Artist: c.artist, AlbumArtist: c.artist, Album: "Onee",
				Track: 4, Audio: testaudio.AudioWithSeed(4)}))
			scanLib(t, ctx, m.lib)
			m.pids = append(m.pids, itemPIDByTitle(t, ctx, m.lib, "Song 4"))
			if m.on(t, 3) == m.album {
				t.Fatal("the stray is on the album already; the test's premise is gone")
			}
			if err := m.lib.EditFields(ctx, m.pids[3], map[string]string{"album": "One"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"edited", "read again"} {
				if got := m.on(t, 3); (got == m.album) != c.joins {
					t.Errorf("%s: the stray is on the album: %v, want %v", when, got == m.album, c.joins)
				}
				m.reread(t)
			}
		})
	}
}

// TestASongOrganizedAwayReturnsToItsRelease: a song given another album is organized into that
// album's folder, and then given its old title back. The release its file still names takes it
// back, wherever it is.
func TestASongOrganizedAwayReturnsToItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newIdentified(t, ctx, "tagged")
	locked := waxbin.EditOptions{Lock: model.LockOn, Force: model.ForceAll}
	if err := m.lib.EditField(ctx, m.pids[0], "album", "Two", locked); err != nil {
		t.Fatal(err)
	}
	plan, err := m.lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := m.lib.ApplyOrganize(ctx, plan); err != nil || rep.Errored > 0 {
		t.Fatalf("organize: %+v, %v", rep, err)
	}
	if m.on(t, 0) == m.album {
		t.Fatal("the song is on the album still; the test's premise is gone")
	}
	if err := m.lib.EditField(ctx, m.pids[0], "album", "One", locked); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"given its title back", "read again"} {
		if got := m.on(t, 0); got != m.album {
			t.Errorf("%s: the song is on %s, want %s", when, got, m.album)
		}
		m.reread(t)
	}
}

// TestARetitledReleaseKeepsItsSongs: an album known by its release is renamed, locked and not
// written, or written. Its files, which name the release, are on it when they are read again,
// and so is an untagged song added beside them under the new title where names can find it.
func TestARetitledReleaseKeepsItsSongs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range identifiedBy {
		for _, written := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, written %v", by, written), func(t *testing.T) {
				t.Parallel()
				m := newIdentified(t, ctx, by)
				opts := waxbin.RenameOptions{WriteBack: written, Lock: model.LockOn}
				if _, err := m.lib.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, opts); err != nil {
					t.Fatal(err)
				}
				m.reread(t)
				for i := range m.pids {
					if got := m.on(t, i); got != m.album {
						t.Errorf("song %d is on %s, want %s", i+1, got, m.album)
					}
				}
				if got := rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_ALBUMID"); !slices.Equal(got, []string{releaseX}) {
					t.Errorf("the first song names release %q, want its own still", got)
				}
				if by == "tagged" {
					return
				}
				beside := filepath.Join(filepath.Dir(m.paths[0]), "4.mp3")
				writeFile(t, beside, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 4", Artist: "Alfa", AlbumArtist: "Alfa", Album: "Uno",
					Track: 4, Audio: testaudio.AudioWithSeed(4)}))
				scanLib(t, ctx, m.lib)
				m.pids = append(m.pids, itemPIDByTitle(t, ctx, m.lib, "Song 4"))
				if got := m.on(t, 3); got != m.album {
					t.Errorf("a song added beside them is on %s, want %s", got, m.album)
				}
			})
		}
	}
}

// TestOneSongsAlbumArtistIsNotTheAlbums: the artist of an album known by its release is the one
// most of its songs name, whichever was edited or read last.
func TestOneSongsAlbumArtistIsNotTheAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newIdentified(t, ctx, "tagged")
	by := func(when, want string) {
		t.Helper()
		if got := catalogScalar[string](t, ctx, m.db, `SELECT a.name FROM album al JOIN release_group rg ON rg.id = al.release_group_id
			JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(m.album)); got != want {
			t.Errorf("%s: the album is by %s, want %s", when, got, want)
		}
	}
	for i, want := range []string{"Alfa", "Beta", "Beta"} {
		if err := m.lib.EditFields(ctx, m.pids[i], map[string]string{"album_artist": "Beta"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
			t.Fatal(err)
		}
		by(fmt.Sprint(i+1, " of 3 edited"), want)
		tagFile(t, ctx, m.paths[2-i], [][]string{{"COMMENT", fmt.Sprint("read again ", i)}})
		scanLib(t, ctx, m.lib)
		by(fmt.Sprint(i+1, " of 3 edited, another read again"), want)
		m.reread(t)
		by(fmt.Sprint(i+1, " of 3 edited, all read again"), want)
	}
}

// TestAnAlbumLosesTheArtistNoSongOfItNames: the song an album had its artist from is given
// another album. The album is by the artist its other songs name from then on.
func TestAnAlbumLosesTheArtistNoSongOfItNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newIdentified(t, ctx, "tagged")
	for i, who := range []string{"Beta", "Gamma"} {
		tagFile(t, ctx, m.paths[i+1], [][]string{{"ALBUMARTIST", who}})
	}
	m.reread(t)
	if err := m.lib.EditFields(ctx, m.pids[0], map[string]string{"album": "Two"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"edited", "read again"} {
		if got := catalogScalar[string](t, ctx, m.db, `SELECT a.name FROM album al JOIN release_group rg ON rg.id = al.release_group_id
			JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(m.album)); got != "Beta" {
			t.Errorf("%s: the album is by %s, want Beta", when, got)
		}
		m.reread(t)
	}
}

// TestASongGivenAnotherAlbumInTheTrashStaysOnIt: a song of an album known by its release is given
// another album while its file is in the trash. Restored, it is on that album, its file owed the
// title and the ids' strip, and the write of both leaves it there.
func TestASongGivenAnotherAlbumInTheTrashStaysOnIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range identifiedBy {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			m := newIdentified(t, ctx, by)
			trashOne(t, ctx, m.lib, m.pids[0], model.DeleteTrash)
			edits := map[string]string{"album": "Two"}
			if err := m.lib.EditFields(ctx, m.pids[0], edits, waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			entries, err := m.lib.Trash(ctx, false, 0)
			if err != nil || len(entries) != 1 {
				t.Fatalf("trash = %d entries (err %v), want one", len(entries), err)
			}
			if err := m.lib.RestoreTrash(ctx, entries[0].PID); err != nil {
				t.Fatal(err)
			}
			two := m.on(t, 0)
			if title := catalogScalar[string](t, ctx, m.db, "SELECT title FROM album WHERE pid = ?", string(two)); two == m.album || title != "Two" {
				t.Fatalf("restored: the song is on %q", title)
			}
			if owed := owedFields(t, ctx, m.db, m.pids[0]); owed != map[bool]string{true: "album album.mbid", false: "album album.mbid release_group.mbid"}[by == "matched"] {
				t.Errorf("restored: the file is owed %q", owed)
			}
			if err := m.lib.EditFields(ctx, m.pids[0], edits, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			if got := rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_ALBUMID"); len(got) != 0 {
				t.Errorf("written: the file names release %q still", got)
			}
			m.reread(t)
			if got := m.on(t, 0); got != two {
				t.Errorf("read again: the song is on %s, want %s", got, two)
			}
		})
	}
}

// TestSongsOfABatchLeaveTheirReleaseTogether: some songs of an album known by its release are
// given another album at once. They are one album there, their files name no release, and the
// song left behind keeps its ids and its album.
func TestSongsOfABatchLeaveTheirReleaseTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range identifiedBy {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			m := newIdentified(t, ctx, by)
			if _, err := m.lib.EditManyFields(ctx, m.pids[:2], map[string]string{"album": "Two"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"edited", "read again"} {
				if a, b, c := m.on(t, 0), m.on(t, 1), m.on(t, 2); a != b || a == m.album || c != m.album {
					t.Errorf("%s: the songs are on %s, %s and %s, want the first two together off %s", when, a, b, c, m.album)
				}
				m.reread(t)
			}
			for i, want := range []int{0, 0, map[string]int{"tagged": 1, "matched": 1}[by]} {
				if got := rawTag(t, ctx, m.paths[i], "MUSICBRAINZ_ALBUMID"); len(got) != want {
					t.Errorf("song %d names release %q", i+1, got)
				}
			}
		})
	}
}

// TestEveryCopyOfASongLeavesItsRelease: a song held as a FLAC and an MP3, both naming the
// release, is given another album. Both files take the title and give up the ids.
func TestEveryCopyOfASongLeavesItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	samples := testaudio.RichSignal(22050, 2, testaudio.MusicalPartials, 53)
	var paths []string
	for _, ext := range []string{"mp3", "flac"} {
		if err := os.MkdirAll(filepath.Join(root, ext), 0o755); err != nil {
			t.Fatal(err)
		}
		p := stageRecording(t, filepath.Join(root, ext), ext, samples, "4e2b1b2a-0000-4000-8000-0000000000d3")
		tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupX}})
		paths = append(paths, p)
	}
	other := filepath.Join(root, "flac", "other.mp3")
	writeFile(t, other, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Other", Artist: "Band", Album: "Record", Track: 2, Audio: testaudio.AudioWithSeed(9)}))
	tagFile(t, ctx, other, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupX}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	if err := lib.EditField(ctx, pid, "album", "Two", waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if title, id := rawTag(t, ctx, p, "ALBUM"), rawTag(t, ctx, p, "MUSICBRAINZ_ALBUMID"); !slices.Equal(title, []string{"Two"}) || len(id) != 0 {
			t.Errorf("%s says album %q, release %q, want Two and none", filepath.Base(p), title, id)
		}
	}
	if got := rawTag(t, ctx, other, "MUSICBRAINZ_ALBUMID"); !slices.Equal(got, []string{releaseX}) {
		t.Errorf("the other song names release %q, want its own still", got)
	}
}

// TestADetachedSongStaysOffItsRelease: a song detached from its release, whose file names it
// still, has another artist given to it. That is no word on its album, and it stays detached.
func TestADetachedSongStaysOffItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newIdentified(t, ctx, "tagged")
	if _, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	off := m.on(t, 0)
	if off == m.album {
		t.Fatal("the detach left the song on the album; the test's premise is gone")
	}
	if err := m.lib.EditField(ctx, m.pids[0], "artist", "Beta", waxbin.EditOptions{Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
	if got := m.on(t, 0); got != off {
		t.Errorf("the song is on %s, want the album the detach gave it, %s", got, off)
	}
	if owed := owedFields(t, ctx, m.db, m.pids[0]); owed != "album.mbid artist release_group.mbid" {
		t.Errorf("the file is owed %q, want the ids' strip still", owed)
	}
}

// taggedSong is a file to put in a library: its folder and what its tags say, the ids of a
// MusicBrainz release and release group among them where it names any.
type taggedSong struct{ folder, artist, albumArtist, album, release, group string }

// newSongs is a catalog of songs, numbered in their titles from 1.
func newSongs(t *testing.T, ctx context.Context, songs ...taggedSong) *identified {
	t.Helper()
	root := t.TempDir()
	m := &identified{db: filepath.Join(t.TempDir(), "catalog.db")}
	for i, s := range songs {
		p := filepath.Join(root, s.folder, fmt.Sprintf("%d.mp3", i+1))
		writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: fmt.Sprint("Song ", i+1), Artist: s.artist, AlbumArtist: s.albumArtist,
			Album: s.album, Track: i + 1, Audio: testaudio.AudioWithSeed(byte(i + 1))}))
		for key, id := range map[string]string{"MUSICBRAINZ_ALBUMID": s.release, "MUSICBRAINZ_RELEASEGROUPID": s.group} {
			if id != "" {
				tagFile(t, ctx, p, [][]string{{key, id}})
			}
		}
		m.paths = append(m.paths, p)
	}
	m.lib = openManaged(t, ctx, m.db, root)
	scanLib(t, ctx, m.lib)
	for i := range songs {
		m.pids = append(m.pids, itemPIDByTitle(t, ctx, m.lib, fmt.Sprint("Song ", i+1)))
	}
	m.album = m.on(t, 0)
	return m
}

// setID gives an album, or its release group, a MusicBrainz id and writes it to the files, as a
// match does, or clears it with "".
func (m *identified) setID(t *testing.T, et model.MergeEntity, album model.PID, id string) {
	t.Helper()
	pid := album
	if et == model.MergeReleaseGroup {
		pid = m.group(t, album)
	}
	if _, err := m.lib.EditEntity(context.Background(), et, pid, map[string]string{"mbid": id}, waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatalf("%s id %q: %v", et, id, err)
	}
}

// group is the release group of an album.
func (m *identified) group(t *testing.T, album model.PID) model.PID {
	t.Helper()
	return model.PID(catalogScalar[string](t, context.Background(), m.db, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
}

// albums numbers the albums the songs are on in the order they come, "112" for a third song on
// one of its own.
func (m *identified) albums(t *testing.T) string {
	t.Helper()
	out, seen := "", map[model.PID]int{}
	for i := range m.pids {
		album := m.on(t, i)
		if seen[album] == 0 {
			seen[album] = len(seen) + 1
		}
		out += fmt.Sprint(seen[album])
	}
	return out
}

const releaseY, releaseGroupY = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0b"

// TestMergedReleasesStayMerged: two albums, each tagged with a release or matched to it, are
// merged. The songs of both name their own and stay on the one album, whose ids no third album
// may take while a file names them. They stay through another match and its correction too.
func TestMergedReleasesStayMerged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tagged := range []bool{false, true} {
		t.Run(fmt.Sprintf("tagged %v", tagged), func(t *testing.T) {
			t.Parallel()
			songs := []taggedSong{{folder: "one", artist: "Alfa", album: "One"}, {folder: "bonus", artist: "Alfa", album: "One Bonus"}, {folder: "two", artist: "Beta", album: "Two"}}
			if tagged {
				songs[0].release, songs[0].group = releaseX, releaseGroupX
				songs[1].release, songs[1].group = releaseY, releaseGroupY
			}
			m := newSongs(t, ctx, songs...)
			other, third := m.on(t, 1), m.on(t, 2)
			for i, album := range []model.PID{m.album, other} {
				if !tagged {
					m.setID(t, model.MergeReleaseGroup, album, []string{releaseGroupX, releaseGroupY}[i])
					m.setID(t, model.MergeAlbum, album, []string{releaseX, releaseY}[i])
				}
			}
			if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, other); err != nil {
				t.Fatal(err)
			}
			together := func(when string) {
				t.Helper()
				for _, again := range []string{"", ", read again"} {
					if got := m.albums(t); got != "112" || m.on(t, 1) != m.album || m.on(t, 2) != third {
						t.Errorf("%s%s: the songs are on albums %s, want 112", when, again, got)
					}
					m.reread(t)
				}
			}
			together("merged")
			_, err := m.lib.EditEntity(ctx, model.MergeAlbum, third, map[string]string{"mbid": releaseY}, waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockUnchanged})
			if !waxerr.Is(err, waxerr.CodeConflict) {
				t.Errorf("giving a third album the merged one's id: %v, want a conflict", err)
			}
			m.setID(t, model.MergeAlbum, m.album, "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03")
			together("matched as one")
			m.setID(t, model.MergeAlbum, third, releaseY)
			together("the merged one's id given to a third album")
			m.setID(t, model.MergeAlbum, m.album, "")
			together("cleared")
		})
	}
}

// TestAMergedAlbumTaggedElsewhereHasItsRelease: another program gives every file of an album one
// release id. The folder of the songs merged into the album is the first a scan reads. The album
// is the one it was, and it has the id, so a match does not look for it by its names.
func TestAMergedAlbumTaggedElsewhereHasItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One"}, taggedSong{folder: "one", artist: "Alfa", album: "One"},
		taggedSong{folder: "bonus", artist: "Alfa", album: "One Bonus"})
	if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 2)); err != nil {
		t.Fatal(err)
	}
	for _, path := range m.paths {
		tagFile(t, ctx, path, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupX}})
	}
	scanLib(t, ctx, m.lib)
	for _, when := range []string{"scanned", "read again"} {
		if got := m.albums(t); got != "111" || m.on(t, 0) != m.album {
			t.Errorf("%s: the songs are on albums %s, want 111, the one they were on", when, got)
		}
		if got := catalogScalar[string](t, ctx, m.db, "SELECT match_key || ' ' || COALESCE(mbid, '') || ' ' || title FROM album"); got != "mbid:"+releaseX+" "+releaseX+" One" {
			t.Errorf("%s: the album is %q, want One known by its release", when, got)
		}
		m.reread(t)
	}
}

// TestClearingAReleaseKeepsItsAlbum: only a release id holds an album's songs together, which
// sit in two folders or are by several artists. The id was wrong and is cleared, and written.
// The album stays whole, then and through another match and the next correction.
func TestClearingAReleaseKeepsItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, songs := range map[string][]taggedSong{
		"two folders":     {{folder: "one a", artist: "Alfa", album: "One", release: releaseX, group: releaseGroupX}, {folder: "one b", artist: "Alfa", album: "One", release: releaseX, group: releaseGroupX}},
		"several artists": {{folder: "one", artist: "Alfa", album: "One", release: releaseX}, {folder: "one", artist: "Beta", album: "One", release: releaseX}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, songs...)
			for _, step := range []struct {
				what string
				et   model.MergeEntity
				id   string
			}{
				{"as they came", "", ""},
				{"cleared", model.MergeAlbum, ""},
				{"its group cleared", model.MergeReleaseGroup, ""},
				{"matched to another", model.MergeAlbum, releaseY},
				{"cleared again", model.MergeAlbum, ""},
			} {
				if step.et != "" {
					m.setID(t, step.et, m.album, step.id)
				}
				for _, again := range []string{"", ", read again"} {
					if a, b := m.on(t, 0), m.on(t, 1); a != m.album || b != m.album {
						t.Fatalf("%s%s: the songs are on %s and %s, want %s", step.what, again, a, b, m.album)
					}
					m.reread(t)
				}
			}
		})
	}
}

// TestClearingAReleaseSendsAStrangerHome: a song of another album was tagged with a release's id
// by mistake, which put it on that album. With the id cleared and written it goes to the album
// its own tags name, whether that is there or not.
func TestClearingAReleaseSendsAStrangerHome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	one, two, home := taggedSong{folder: "one", artist: "Alfa", album: "One", release: releaseX}, taggedSong{folder: "two", artist: "Beta", album: "Two", release: releaseX}, taggedSong{folder: "two", artist: "Beta", album: "Two"}
	for _, c := range []struct {
		songs        []taggedSong
		before, want string
	}{{[]taggedSong{one, two, home}, "112", "122"}, {[]taggedSong{one, two}, "11", "12"}} {
		t.Run(c.before, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, c.songs...)
			if got := m.albums(t); got != c.before {
				t.Fatalf("the songs are on albums %s, want %s; the test's premise is gone", got, c.before)
			}
			m.setID(t, model.MergeAlbum, m.album, "")
			for _, when := range []string{"cleared", "read again"} {
				if got := m.albums(t); got != c.want {
					t.Errorf("%s: the songs are on albums %s, want %s", when, got, c.want)
				}
				m.reread(t)
			}
		})
	}
}

// TestAnEditLeavesAnAlbumInItsReleaseGroup: an album is there in two copies, whose files name
// the release group a match gave them and no release. An edit of one copy, or of one song,
// leaves the song on its album and the album in the group, as the next read has them. A song
// given another title goes to an album of it, and its file names the group no more.
func TestAnEditLeavesAnAlbumInItsReleaseGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	write := waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}
	for name, edit := range map[string]func(m *identified) error{
		"a song's album artist": func(m *identified) error {
			return m.lib.EditField(ctx, m.pids[0], "album_artist", "Alfa & Beta", write)
		},
		"a song's artist": func(m *identified) error { return m.lib.EditField(ctx, m.pids[0], "artist", "Beta", write) },
		"a copy's album artist": func(m *identified) error {
			_, err := m.lib.EditManyFields(ctx, m.pids[:2], map[string]string{"album_artist": "Alfa & Beta"}, write)
			return err
		},
		"a copy's title": func(m *identified) error {
			_, err := m.lib.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, waxbin.RenameOptions{WriteBack: true, Lock: model.LockUnchanged})
			return err
		},
		"a song's title": func(m *identified) error { return m.lib.EditField(ctx, m.pids[0], "album", "Two", write) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			flac, mp3 := taggedSong{folder: "flac", artist: "Alfa", album: "One"}, taggedSong{folder: "mp3", artist: "Alfa", album: "One"}
			m := newSongs(t, ctx, flac, flac, mp3)
			m.setID(t, model.MergeReleaseGroup, m.album, releaseGroupX)
			group := m.group(t, m.album)
			if m.group(t, m.on(t, 2)) != group {
				t.Fatal("the copies are of two groups; the test's premise is gone")
			}
			if err := edit(m); err != nil {
				t.Fatal(err)
			}
			want := "112"
			if name == "a song's title" {
				want = "123"
				if got := rawTag(t, ctx, m.paths[0], "MUSICBRAINZ_RELEASEGROUPID"); len(got) != 0 {
					t.Errorf("the song's file names group %q, want none", got)
				}
			}
			for _, when := range []string{"edited", "read again"} {
				if got := m.albums(t); got != want || m.on(t, 1) != m.album {
					t.Errorf("%s: the songs are on albums %s, want %s", when, got, want)
				}
				if a, b := m.group(t, m.on(t, 1)), m.group(t, m.on(t, 2)); a != group || b != group {
					t.Errorf("%s: the copies are in groups %s and %s, want %s", when, a, b, group)
				}
				m.reread(t)
			}
		})
	}
}

// TestSwappedReleasesAreSetRight: two albums were tagged with each other's release. One is
// cleared, the other given its own id, and then the first its own, each written to the files.
// Every song is on the album it was on all along, read again or not.
func TestSwappedReleasesAreSetRight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One", release: releaseY}, taggedSong{folder: "two", artist: "Beta", album: "Two", release: releaseX})
	other := m.on(t, 1)
	m.setID(t, model.MergeAlbum, m.album, "")
	m.setID(t, model.MergeAlbum, other, releaseY)
	m.setID(t, model.MergeAlbum, m.album, releaseX)
	for _, when := range []string{"set right", "read again"} {
		if a, b := m.on(t, 0), m.on(t, 1); a != m.album || b != other {
			t.Errorf("%s: the songs are on %s and %s, want %s and %s", when, a, b, m.album, other)
		}
		m.reread(t)
	}
}

// TestAMergedAlbumsGroupIsMatched: two albums whose files name a release group and no release
// are merged, and the album's group is matched to another, which is written to all of them.
// The songs stay together, whether the merged one has the album's title or its own.
func TestAMergedAlbumsGroupIsMatched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, title := range []string{"One", "One Bonus"} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One", group: releaseGroupX}, taggedSong{folder: "bonus", artist: "Beta", album: title, group: releaseGroupY})
			if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 1)); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c", ""} {
				m.setID(t, model.MergeReleaseGroup, m.album, id)
				for _, when := range []string{"written", "read again"} {
					if a, b := m.on(t, 0), m.on(t, 1); a != m.album || b != m.album {
						t.Fatalf("group %q %s: the songs are on %s and %s, want %s", id, when, a, b, m.album)
					}
					m.reread(t)
				}
			}
		})
	}
}

// TestAnAlbumTakesTheTitleOfItsFiles: the songs of an album are given another title by another
// program, or the same one spelled better, and scanned. The album keeps its title while a song
// has it and takes the new one with the last, and its release group does the same, whatever
// MusicBrainz ids the files name. It is the album it was, and one of the old title that turns
// up later is another.
func TestAnAlbumTakesTheTitleOfItsFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for ids, tagged := range map[string]taggedSong{"no ids": {}, "a release": {release: releaseX}, "a group": {group: releaseGroupX}, "both": {release: releaseX, group: releaseGroupX}, "matched": {}} {
		for _, title := range []string{"Two", "ONE!"} {
			t.Run(ids+", "+title, func(t *testing.T) {
				t.Parallel()
				one := taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", release: tagged.release, group: tagged.group}
				m := newSongs(t, ctx, one, one)
				if ids == "matched" {
					m.setID(t, model.MergeAlbum, m.album, releaseX)
				}
				titles := func(when, album, group string) {
					t.Helper()
					got := catalogScalar[string](t, ctx, m.db, `SELECT COALESCE((SELECT GROUP_CONCAT(title, '+') FROM album al WHERE EXISTS(SELECT 1 FROM track WHERE album_id = al.id)), '')
						|| ' in ' || (SELECT GROUP_CONCAT(title, '+') FROM release_group)`)
					if want := album + " in " + group; got != want {
						t.Errorf("%s: the albums and groups are %q, want %q", when, got, want)
					}
				}
				for i, p := range m.paths {
					tagFile(t, ctx, p, [][]string{{"ALBUM", title}})
					scanLib(t, ctx, m.lib)
					if i == 0 && (ids != "no ids" || title != "Two") {
						titles("one song retitled", "One", "One")
					}
				}
				titles("every song retitled", title, title)
				if a, b := m.on(t, 0), m.on(t, 1); a != m.album || b != m.album {
					t.Errorf("the songs are on %s and %s, want %s", a, b, m.album)
				}
				m.reread(t)
				titles("read again", title, title)
				if title != "Two" {
					return
				}
				p := filepath.Join(filepath.Dir(filepath.Dir(m.paths[0])), "other", "3.mp3")
				writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 3", Artist: "Alfa", AlbumArtist: "Alfa", Album: "One", Track: 1, Audio: testaudio.AudioWithSeed(3)}))
				scanLib(t, ctx, m.lib)
				titles("an album of the old title added", "Two+One", "Two+One")
			})
		}
	}
}

// TestAReleaseGroupsOldIDIsGivenToAnother: an album of two folders came with the id of a
// release group that is another album's. Its group is matched to its own, and the other's to
// that one, each written to the files. Both albums keep their songs and their groups, whichever
// file is read again.
func TestAReleaseGroupsOldIDIsGivenToAnother(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	one := taggedSong{folder: "one", artist: "Alfa", album: "One", group: releaseGroupX}
	more := one
	more.folder = "one more"
	m := newSongs(t, ctx, one, more, taggedSong{folder: "two", artist: "Beta", album: "Two"})
	if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 1)); err != nil {
		t.Fatal(err)
	}
	other := m.on(t, 2)
	groups := []model.PID{m.group(t, m.album), m.group(t, other)}
	m.setID(t, model.MergeReleaseGroup, m.album, releaseGroupY)
	m.setID(t, model.MergeReleaseGroup, other, releaseGroupX)
	for i := range m.paths {
		if a, b, c := m.on(t, 0), m.on(t, 1), m.on(t, 2); a != m.album || b != m.album || c != other {
			t.Fatalf("%d read again: the songs are on %s, %s and %s, want %s twice and %s", i, a, b, c, m.album, other)
		}
		if a, b := m.group(t, m.album), m.group(t, other); a != groups[0] || b != groups[1] {
			t.Fatalf("%d read again: the albums are in groups %s and %s, want %s and %s", i, a, b, groups[0], groups[1])
		}
		tagFile(t, ctx, m.paths[len(m.paths)-1-i], [][]string{{"COMMENT", "read again"}})
		scanLib(t, ctx, m.lib)
	}
	m.reread(t)
	if got := m.albums(t); got != "112" {
		t.Errorf("all read again: the songs are on albums %s, want 112", got)
	}
}

// TestARetitledMatchAnswersToItsTitle: a match gave an album its release id, and its songs are
// then given another title by another program. A song with no id added beside them joins it
// under that title and not under the old one, unless an album of the title is there already.
func TestARetitledMatchAnswersToItsTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, taken := range []bool{false, true} {
		t.Run(fmt.Sprintf("taken %v", taken), func(t *testing.T) {
			t.Parallel()
			one := taggedSong{folder: "one", artist: "Alfa", album: "One"}
			songs := []taggedSong{one, one}
			if taken {
				songs = append(songs, taggedSong{folder: "one", artist: "Alfa", album: "Two"})
			}
			m := newSongs(t, ctx, songs...)
			m.setID(t, model.MergeAlbum, m.album, releaseX)
			for _, p := range m.paths[:2] {
				tagFile(t, ctx, p, [][]string{{"ALBUM", "Two"}})
			}
			scanLib(t, ctx, m.lib)
			for i, title := range []string{"Two", "One"} {
				name := "Later " + title
				writeFile(t, filepath.Join(filepath.Dir(m.paths[0]), name+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: name, Artist: "Alfa", Album: title, Track: 8 + i, Audio: testaudio.AudioWithSeed(byte(8 + i))}))
				scanLib(t, ctx, m.lib)
				v, err := m.lib.Get(ctx, itemPIDByTitle(t, ctx, m.lib, name))
				if err != nil {
					t.Fatal(err)
				}
				if joins := title == "Two" && !taken; (v.AlbumPID == m.album) != joins {
					t.Errorf("a song of the title %q is on the album: %v, want %v", title, v.AlbumPID == m.album, joins)
				}
				if taken && title == "Two" && v.AlbumPID != m.on(t, 2) {
					t.Errorf("a song of the title %q is on %s, want the album that has it, %s", title, v.AlbumPID, m.on(t, 2))
				}
			}
			m.reread(t)
		})
	}
}

// TestACopyRetitledStaysInItsReleaseGroup: an album is there in two copies, whose files name
// the release group a match gave them. One copy is given another title by another program. It
// takes that, and both stay in the group, which keeps the title the other copy has.
func TestACopyRetitledStaysInItsReleaseGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "flac", artist: "Alfa", album: "One"}, taggedSong{folder: "mp3", artist: "Alfa", album: "One"})
	m.setID(t, model.MergeReleaseGroup, m.album, releaseGroupX)
	m.setID(t, model.MergeAlbum, m.album, releaseX)
	group := m.group(t, m.album)
	tagFile(t, ctx, m.paths[0], [][]string{{"ALBUM", "Uno"}})
	scanLib(t, ctx, m.lib)
	for _, when := range []string{"retitled", "read again"} {
		if a, b := m.group(t, m.album), m.group(t, m.on(t, 1)); m.on(t, 0) != m.album || a != group || b != group {
			t.Errorf("%s: the copies are in groups %s and %s, want %s", when, a, b, group)
		}
		if got := catalogScalar[string](t, ctx, m.db, "SELECT (SELECT GROUP_CONCAT(title, '+') FROM (SELECT title FROM album ORDER BY title)) || ' in ' || (SELECT GROUP_CONCAT(title, '+') FROM release_group)"); got != "One+Uno in One" {
			t.Errorf("%s: the albums and groups are %q, want One+Uno in One", when, got)
		}
		m.reread(t)
	}
}

// TestADetachedMergedSongStaysOff: an album is merged into another by the release, or the release
// group, that its files name, and one of its songs is detached. That id is what leads the song back,
// so the write-back takes it off the file, and without one it is owed. The song stays where it went.
func TestADetachedMergedSongStaysOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, names := range []string{"release", "group"} {
		for _, write := range []bool{true, false} {
			t.Run(fmt.Sprintf("naming its %s, written %v", names, write), func(t *testing.T) {
				t.Parallel()
				bonus := taggedSong{folder: "two", artist: "Beta", album: "Bonus"}
				key := model.OwedAlbumMBID
				if names == "release" {
					bonus.release = releaseY
				} else {
					bonus.group, key = releaseY, model.OwedReleaseGroupMBID
				}
				m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", album: "One", release: releaseX}, bonus, bonus)
				if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 1)); err != nil {
					t.Fatal(err)
				}
				if _, err := m.lib.Detach(ctx, m.pids[1], waxbin.DetachOptions{WriteBack: write}); err != nil {
					t.Fatal(err)
				}
				if got := owedOn(t, ctx, m.lib, m.pids[1]); slices.Contains(got, key) == write {
					t.Errorf("the song's file owes %v, want its strip owed %v", got, !write)
				}
				for _, when := range []string{"detached", "read again"} {
					if m.on(t, 1) == m.album || m.on(t, 2) != m.album {
						t.Errorf("%s: the songs are on albums %s, want the second alone off the first's", when, m.albums(t))
					}
					if !write {
						break // it is back with the next read of its file, as the detach says
					}
					m.reread(t)
				}
			})
		}
	}
}
