package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// ripAndUpload is a library with One by Alfa, two songs of 1975 in a folder of their own, and a
// third song that lies in another, uploaded by a channel under names of its own in 2011. The rip's
// files name the release and the group given.
func ripAndUpload(t *testing.T, ctx context.Context, release, group string) *identified {
	t.Helper()
	root := t.TempDir()
	m := &identified{db: filepath.Join(t.TempDir(), "catalog.db")}
	for i, s := range []testaudio.MP3Spec{
		{Artist: "Alfa", AlbumArtist: "Alfa", Album: "One", Year: 1975, Track: 1},
		{Artist: "Alfa", AlbumArtist: "Alfa", Album: "One", Year: 1975, Track: 2},
		{Artist: "Alfa Official", Album: "Upload", Year: 2011, Track: 1},
	} {
		s.Title, s.Audio = fmt.Sprint("Song ", i+1), testaudio.AudioWithSeed(byte(i+1))
		p := filepath.Join(root, map[bool]string{true: "yt", false: "rip"}[i == 2], fmt.Sprintf("%d.mp3", i+1))
		writeFile(t, p, testaudio.BuildMP3FromSpec(s))
		if i < 2 {
			tagFile(t, ctx, p, [][]string{{"LABEL", "EMI"}})
			if release+group != "" {
				if _, err := meta.NewWriter().Apply(ctx, p, releaseTags(release, group)); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			tagFile(t, ctx, p, [][]string{{"LABEL", "Uploads Inc"}, {"DISCTOTAL", "3"}})
		}
		m.paths = append(m.paths, p)
	}
	m.lib = openManaged(t, ctx, m.db, root)
	scanLib(t, ctx, m.lib)
	for i := range 3 {
		m.pids = append(m.pids, itemPIDByTitle(t, ctx, m.lib, fmt.Sprint("Song ", i+1)))
	}
	m.album = m.on(t, 0)
	return m
}

// path is where song i is now.
func (m *identified) path(t *testing.T, i int) string {
	t.Helper()
	files, err := m.lib.ItemFiles(context.Background(), m.pids[i])
	if err != nil || len(files) != 1 {
		t.Fatalf("files of song %d = %v (err %v), want one", i+1, files, err)
	}
	return string(files[0].Path)
}

// putOn files the upload on the album with the given fields, or takes it off with no album.
func (m *identified) putOn(t *testing.T, ctx context.Context, album model.PID, writeBack bool, fields map[string]string) {
	t.Helper()
	target := model.AlbumTarget{On: album, Off: album == ""}
	if err := m.lib.EditFields(ctx, m.pids[2], fields, waxbin.EditOptions{WriteBack: writeBack, Lock: model.LockUnchanged, Album: target}); err != nil {
		t.Fatalf("edit onto album %q: %v", album, err)
	}
}

// wantAsItWas checks that the rip's album is what its own two songs make it, and that the third is
// on it or not.
func (m *identified) wantAsItWas(t *testing.T, ctx context.Context, when string, release, group string, holds bool) {
	t.Helper()
	or := func(id string) string {
		if id == "" {
			return "-"
		}
		return id
	}
	want := fmt.Sprintf("One 1975 EMI %s | One %s by Alfa", or(release), or(group))
	if got := catalogScalar[string](t, ctx, m.db, `SELECT al.title || ' ' || COALESCE(al.year, '-') || ' ' || COALESCE(al.label, '-') || ' ' || COALESCE(al.mbid, '-') || ' | ' || rg.title || ' ' || COALESCE(rg.mbid, '-') || ' by ' || a.name
		FROM album al JOIN release_group rg ON rg.id = al.release_group_id JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(m.album)); got != want {
		t.Errorf("%s: the album is %q, want %q", when, got, want)
	}
	if on := m.on(t, 2) == m.album; on != holds {
		t.Errorf("%s: the upload is on the album %v, want %v", when, on, holds)
	}
	if m.on(t, 0) != m.album || m.on(t, 1) != m.album {
		t.Errorf("%s: the album's own songs are on albums %s, want theirs", when, m.albums(t))
	}
	if n := catalogScalar[int](t, ctx, m.db, "SELECT COUNT(*) FROM entity_fold WHERE entity_type = 'album'"); n != 0 {
		t.Errorf("%s: %d album folds, want none", when, n)
	}
	if rep, err := m.lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
		t.Errorf("%s: verify = %+v (err %v), want consistent", when, rep, err)
	}
}

// ownIDs are the ids the rip's files name, how the album comes to be known.
var ownIDs = map[string][2]string{"names no id": {}, "names its release": {releaseX, releaseGroupX}, "names its group": {"", releaseGroupX}}

// TestASongPutOnAnAlbumStaysThere: a song in a folder of its own is put on an album the library has,
// by the album's pid, with or without the album's names, or with those of another edition. It stays
// there whatever is done to its file,
// the album is what it was, and its file names what the album's own files do.
func TestASongPutOnAnAlbumStaysThere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for by, ids := range ownIDs {
		for given, fields := range map[string]map[string]string{
			"no names":              nil,
			"the album's names":     {"artist": "Alfa", "album_artist": "Alfa", "album": "One", "track_no": "3"},
			"another edition's too": {"artist": "Alfa", "album_artist": "Alfa", "album": "One (Remaster)"},
		} {
			t.Run("the album "+by+", given "+given, func(t *testing.T) {
				t.Parallel()
				m := ripAndUpload(t, ctx, ids[0], ids[1])
				release, group := ids[0], ids[1]
				check := func(when string) {
					t.Helper()
					m.wantAsItWas(t, ctx, when, release, group, true)
					if r, g := fileIDs(t, m.path(t, 2)); r != release || g != group {
						t.Errorf("%s: the upload's file names %q in %q, want %q in %q", when, r, g, release, group)
					}
					if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "" {
						t.Errorf("%s: the upload's file is owed %q, want nothing", when, owed)
					}
				}
				m.putOn(t, ctx, m.album, true, fields)
				check("put on")
				m.reread(t)
				check("read again")
				if _, err := m.lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true, IgnoreLocks: true}); err != nil {
					t.Fatal(err)
				}
				check("read again without locks")
				tagFile(t, ctx, m.path(t, 2), [][]string{{"COMMENT", "changed elsewhere"}})
				scanLib(t, ctx, m.lib)
				check("changed by another program")
				dir := filepath.Dir(m.path(t, 2))
				if err := os.Rename(dir, dir+" by hand"); err != nil {
					t.Fatal(err)
				}
				scanLib(t, ctx, m.lib)
				check("moved by hand")
				trashOne(t, ctx, m.lib, m.pids[2], model.DeleteTrash)
				gone, err := m.lib.Trash(ctx, false, 0)
				if err != nil || len(gone) != 1 {
					t.Fatalf("trash = %v (err %v), want the one file", gone, err)
				}
				if err := m.lib.RestoreTrash(ctx, gone[0].PID); err != nil {
					t.Fatal(err)
				}
				check("back from the trash")
				if err := m.lib.EditField(ctx, m.pids[2], "artist", "Alfa & Beta", waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
					t.Fatal(err)
				}
				check("given another artist")
				plan, err := m.lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if rep, err := m.lib.ApplyOrganize(ctx, plan); err != nil || rep.Errored > 0 {
					t.Fatalf("organize = %+v (err %v)", rep, err)
				}
				check("organized")
				m.reread(t)
				check("read again where it went")
			})
		}
	}
}

// TestASongTakenOffAnAlbumIsFiledByItsNames: naming no album undoes that, by the names the song has
// or ones given with it, and where the album's folder is its own as well. The ids come off its file.
func TestASongTakenOffAnAlbumIsFiledByItsNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	named := map[string]string{"artist": "Alfa", "album_artist": "Alfa", "album": "One"}
	for by, ids := range ownIDs {
		for _, c := range []struct {
			name      string
			put, take map[string]string
			writeBack bool
			title     string
		}{
			{"with names of its own", nil, nil, true, "Upload"},
			{"with the album's names", named, nil, true, "One"},
			{"with its names given back", named, map[string]string{"artist": "Alfa Official", "album_artist": "", "album": "Upload"}, true, "Upload"},
			{"with no file written", nil, nil, false, "Upload"},
			{"with the album's names and no file written", named, nil, false, "One"},
		} {
			t.Run("the album "+by+", "+c.name, func(t *testing.T) {
				t.Parallel()
				m := ripAndUpload(t, ctx, ids[0], ids[1])
				m.putOn(t, ctx, m.album, c.writeBack, c.put)
				m.putOn(t, ctx, "", c.writeBack, c.take)
				m.wantAsItWas(t, ctx, "taken off", ids[0], ids[1], false)
				if got := catalogScalar[string](t, ctx, m.db, "SELECT title || ' ' || COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.on(t, 2))); got != c.title+" -" {
					t.Errorf("the song is on %q, want %s with no id", got, c.title)
				}
				if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
					t.Errorf("the file names %q in %q, want neither", r, g)
				}
				if owed := owedOn(t, ctx, m.lib, m.pids[2]); c.writeBack && len(owed) > 0 || len(owesAny(t, ctx, m.lib, m.pids[2], model.OwedAlbumMBID, model.OwedReleaseGroupMBID)) > 0 {
					t.Errorf("the file is owed %q, want nothing of the ids", owed)
				}
				m.reread(t)
				m.wantAsItWas(t, ctx, "read again", ids[0], ids[1], false)
			})
		}
	}
}

// TestASongPutOnAnAlbumOwesItsIDs: with no file written the ids are owed, and the same edit with
// write-back pays them.
func TestASongPutOnAnAlbumOwesItsIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
	m.putOn(t, ctx, m.album, false, nil)
	if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "album.mbid release_group.mbid" {
		t.Errorf("the file is owed %q, want both ids", owed)
	}
	m.reread(t)
	if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "album.mbid release_group.mbid" {
		t.Errorf("read again the file is owed %q, want both ids still", owed)
	}
	m.putOn(t, ctx, m.album, true, nil)
	if r, g := fileIDs(t, m.paths[2]); r != releaseX || g != releaseGroupX {
		t.Errorf("the file names %q in %q, want the album's ids", r, g)
	}
	if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "" {
		t.Errorf("written, the file is owed %q, want nothing", owed)
	}
}

// TestAGuessedReleaseStaysOutOfASongPutThere: an id the album holds that none of its own files names
// is no word for the song's.
func TestAGuessedReleaseStaysOutOfASongPutThere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, "", "")
	if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": releaseX},
		waxbin.EntityEditOptions{Lock: model.LockUnchanged, Source: model.SourceEnrichment, Provider: model.EnrichProviderMBEdition}); err != nil {
		t.Fatal(err)
	}
	m.putOn(t, ctx, m.album, true, nil)
	if r, _ := fileIDs(t, m.paths[2]); r != "" {
		t.Errorf("the file names release %q, want none", r)
	}
	if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "" {
		t.Errorf("the file is owed %q, want nothing", owed)
	}
}

// TestAReleaseOfItsOwnGivesWay: a download tagged with the release of its single is put on the album.
// With write-back the album's ids replace those. With none it goes back to the single when taken off.
func TestAReleaseOfItsOwnGivesWay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, write := range []bool{true, false} {
		t.Run(fmt.Sprintf("written %v", write), func(t *testing.T) {
			t.Parallel()
			m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
			tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}, {"MUSICBRAINZ_RELEASEGROUPID", releaseGroupY}})
			scanLib(t, ctx, m.lib)
			m.putOn(t, ctx, m.album, write, nil)
			m.reread(t)
			m.wantAsItWas(t, ctx, "put on and read again", releaseX, releaseGroupX, true)
			want := map[bool]string{true: releaseX, false: releaseY}[write]
			if r, _ := fileIDs(t, m.paths[2]); r != want {
				t.Errorf("the file names %q, want %q", r, want)
			}
			trashOne(t, ctx, m.lib, m.pids[2], model.DeleteTrash)
			gone, err := m.lib.Trash(ctx, false, 0)
			if err != nil || len(gone) != 1 {
				t.Fatalf("trash = %v (err %v), want the one file", gone, err)
			}
			if err := m.lib.RestoreTrash(ctx, gone[0].PID); err != nil {
				t.Fatal(err)
			}
			m.wantAsItWas(t, ctx, "back from the trash", releaseX, releaseGroupX, true)
			m.putOn(t, ctx, "", write, nil)
			want = map[bool]string{true: "Upload - ", false: "Upload " + releaseY + " " + releaseY}[write]
			for _, when := range []string{"taken off", "read again"} {
				m.wantAsItWas(t, ctx, when, releaseX, releaseGroupX, false)
				if r, _ := fileIDs(t, m.paths[2]); catalogScalar[string](t, ctx, m.db, "SELECT title || ' ' || COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.on(t, 2)))+" "+r != want {
					t.Errorf("%s: the song is on %q with %q in its file, want %q", when, m.on(t, 2), r, want)
				}
				m.reread(t)
			}
			if owed := owesAny(t, ctx, m.lib, m.pids[2], model.OwedAlbumMBID, model.OwedReleaseGroupMBID); len(owed) > 0 {
				t.Errorf("the file is owed %q, want no strip", owed)
			}
		})
	}
}

// TestWhatTakesASongOffTheAlbumItIsHeldOn: another album title does, and another program that writes
// another release into the file. The album's title and any other field do not.
func TestWhatTakesASongOffTheAlbumItIsHeldOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		do    func(t *testing.T, m *identified)
		holds bool
	}{
		{"its album title again", func(t *testing.T, m *identified) { m.edit(t, "album", "Upload") }, true},
		{"the album's title", func(t *testing.T, m *identified) { m.edit(t, "album", "One") }, true},
		{"a third title", func(t *testing.T, m *identified) { m.edit(t, "album", "Bootlegs") }, false},
		{"another release", func(t *testing.T, m *identified) {
			tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}})
			scanLib(t, ctx, m.lib)
		}, false},
		{"the ids gone", func(t *testing.T, m *identified) {
			tagFile(t, ctx, m.paths[2], [][]string{{"MUSICBRAINZ_ALBUMID"}, {"MUSICBRAINZ_RELEASEGROUPID"}})
			scanLib(t, ctx, m.lib)
		}, true},
		{"its album title retagged", func(t *testing.T, m *identified) {
			tagFile(t, ctx, m.paths[2], [][]string{{"ALBUM", "Bootlegs"}})
			scanLib(t, ctx, m.lib)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
			m.putOn(t, ctx, m.album, true, nil)
			c.do(t, m)
			for _, when := range []string{"done", "read again"} {
				m.wantAsItWas(t, ctx, when, releaseX, releaseGroupX, c.holds)
				m.reread(t)
			}
		})
	}
}

func (m *identified) edit(t *testing.T, field, value string) {
	t.Helper()
	if err := m.lib.EditField(context.Background(), m.pids[2], field, value, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}); err != nil {
		t.Fatal(err)
	}
}

// TestASongIsPutOnNoAlbumOfAnotherLibrary: that, an item that is no track, an album there is not and
// a target that says both are refused, and the fields beside them are not written.
func TestASongIsPutOnNoAlbumOfAnotherLibrary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	here, there := t.TempDir(), t.TempDir()
	song := func(root, title, album string) {
		writeFile(t, filepath.Join(root, album, title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: title, Artist: "Alfa", AlbumArtist: "Alfa", Album: album,
			Track: 1, Audio: testaudio.AudioWithSeed(byte(len(title)))}))
	}
	song(here, "Near", "Upload")
	song(there, "Further", "One")
	writeFile(t, filepath.Join(here, "book.m4b"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Book", Artist: "Author", Audio: testaudio.AudioWithSeed(9)}))
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{
		{Path: here, Mode: model.ModeManaged, Profile: "waxbin-native"}, {Path: there, Mode: model.ModeManaged, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	scanLib(t, ctx, lib)
	near, further, book := itemPIDByTitle(t, ctx, lib, "Near"), itemPIDByTitle(t, ctx, lib, "Further"), itemPIDByTitle(t, ctx, lib, "Book")
	v, err := lib.Get(ctx, further)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		item   model.PID
		target model.AlbumTarget
		code   waxerr.Code
		reason waxerr.Reason
	}{
		{"another library's", near, model.AlbumTarget{On: v.AlbumPID}, waxerr.CodeInvalid, model.ReasonAlbumOtherLibrary},
		{"for a book", book, model.AlbumTarget{On: v.AlbumPID}, waxerr.CodeInvalid, ""},
		{"none for a book", book, model.AlbumTarget{Off: true}, waxerr.CodeInvalid, ""},
		{"unknown", near, model.AlbumTarget{On: "01MAZ9TJHF994HFGQFW8HD1A14"}, waxerr.CodeNotFound, ""},
		{"on and off", further, model.AlbumTarget{On: v.AlbumPID, Off: true}, waxerr.CodeInvalid, ""},
	} {
		err := lib.EditFields(ctx, c.item, map[string]string{"genre": "Rock"}, waxbin.EditOptions{Album: c.target})
		if !waxerr.Is(err, c.code) || waxerr.ReasonOf(err) != c.reason {
			t.Errorf("an album %s = %v (%s %q), want %s %q", c.name, err, waxerr.CodeOf(err), waxerr.ReasonOf(err), c.code, c.reason)
		}
		if got, err := lib.Get(ctx, c.item); err != nil || got.Genre != "" {
			t.Errorf("an album %s: the genre is %q (err %v), want it unwritten", c.name, got.Genre, err)
		}
	}
}

// TestABatchPutsItsSongsOnAlbums: one batch files each of its songs where its entry says, and one
// edit of several puts them all on one album. A song of an album the batch retitles that goes
// elsewhere holds nothing back.
func TestABatchPutsItsSongsOnAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	up := taggedSong{folder: "yt", artist: "Channel", albumArtist: "Channel", album: "Upload"}
	m := newSongs(t, ctx, taggedSong{folder: "rip", artist: "Alfa", albumArtist: "Alfa", album: "One", release: releaseX}, up, up, up)
	uploads := m.on(t, 1)
	opts := waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged}
	res, err := m.lib.EditItemsFields(ctx, []model.ItemFieldEdit{
		{ItemPID: m.pids[1], Album: model.AlbumTarget{On: m.album}},
		{ItemPID: m.pids[2], Fields: map[string]string{"album": "Kept"}},
		{ItemPID: m.pids[3], Fields: map[string]string{"album": "Kept"}},
	}, opts)
	if err != nil || len(res.Edited) != 3 || len(res.WriteBackErrors) > 0 {
		t.Fatalf("batch = %+v (err %v), want three edited", res, err)
	}
	if m.on(t, 1) != m.album || m.on(t, 2) != uploads || m.on(t, 3) != uploads {
		t.Errorf("the songs are on albums %s, want the first upload on the rip and the rest on theirs, retitled", m.albums(t))
	}
	if r, _ := fileIDs(t, m.paths[1]); r != releaseX {
		t.Errorf("the first upload's file names %q, want the rip's release", r)
	}
	opts.Album = model.AlbumTarget{On: m.album}
	if res, err = m.lib.EditManyFields(ctx, []model.PID{m.pids[2], m.pids[3], m.pids[2]}, nil, opts); err != nil || len(res.Edited) != 2 {
		t.Fatalf("edit of several = %+v (err %v), want two edited", res, err)
	}
	m.reread(t)
	if got := m.albums(t); got != "1111" {
		t.Errorf("the songs are on albums %s, want all on the rip", got)
	}
}

// TestASongPutOnTheAlbumItIsOnStaysItsOwn: a song that its own names or ids have on the album is put
// there. It is no guest for that: the album goes on taking its title and year from it.
func TestASongPutOnTheAlbumItIsOnStaysItsOwn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", release: releaseX},
		taggedSong{folder: "two", artist: "Beta", album: "Bonus", release: releaseX})
	title := catalogScalar[string](t, ctx, m.db, "SELECT title FROM album WHERE pid = ?", string(m.album))
	first := map[string]int{"One": 0, "Bonus": 1}[title]
	for _, fields := range []map[string]string{nil, {"track_no": "7"}} {
		if err := m.lib.EditFields(ctx, m.pids[first], fields, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{On: m.album}}); err != nil {
			t.Fatal(err)
		}
		if n := catalogScalar[int](t, ctx, m.db, "SELECT COUNT(*) FROM track WHERE album_held = 1"); n != 0 {
			t.Errorf("put on with %v, %d songs are held, want none", fields, n)
		}
	}
	m.reread(t)
	if got := catalogScalar[string](t, ctx, m.db, "SELECT title FROM album WHERE pid = ?", string(m.album)); got != title {
		t.Errorf("the album is called %q, want %q still", got, title)
	}
	// Given names that lead elsewhere in the same edit, it is held.
	if err := m.lib.EditFields(ctx, m.pids[1-first], map[string]string{"album": "Other"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{On: m.album}}); err != nil {
		t.Fatal(err)
	}
	if got := m.albums(t); got != "11" {
		t.Errorf("the songs are on albums %s, want one", got)
	}
}

// TestAnAlbumLeavesNoSongPutOnItBehind: another program gives an album's own song another release.
// The album goes there with it, and so does the song somebody put on it, whether that has names of
// its own or the album's.
func TestAnAlbumLeavesNoSongPutOnItBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for release, fields := range map[string]map[string]string{releaseX: nil, "": {"artist": "Alfa", "album_artist": "Alfa", "album": "One"}} {
		t.Run(fmt.Sprintf("tagged before %v, its names given %v", release != "", fields != nil), func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "one", artist: "Alfa", albumArtist: "Alfa", album: "One", release: release}, taggedSong{folder: "one", artist: "Beta", album: "Bonus"})
			if err := m.lib.EditFields(ctx, m.pids[1], fields, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged, Album: model.AlbumTarget{On: m.album}}); err != nil {
				t.Fatal(err)
			}
			tagFile(t, ctx, m.paths[0], [][]string{{"MUSICBRAINZ_ALBUMID", releaseY}})
			scanLib(t, ctx, m.lib)
			for _, when := range []string{"retagged", "read again"} {
				if got := m.albums(t); got != "11" || m.on(t, 0) != m.album {
					t.Errorf("%s: the songs are on albums %s, want both on the one they were", when, got)
				}
				if got := catalogScalar[string](t, ctx, m.db, "SELECT mbid FROM album WHERE pid = ?", string(m.album)); got != releaseY {
					t.Errorf("%s: the album has id %q, want the one its song names", when, got)
				}
				m.reread(t)
			}
		})
	}
}

// TestARetitledReleaseGoesByEverySong: every own song of an album known by its release is given another
// title. Where the edit names the song somebody put on it as well, the album is called that then, on its
// release still. Where it does not, they leave the album to that song.
func TestARetitledReleaseGoesByEverySong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, whole := range []bool{true, false} {
		t.Run(fmt.Sprintf("the song put there named %v", whole), func(t *testing.T) {
			t.Parallel()
			m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
			m.putOn(t, ctx, m.album, true, nil)
			named, on, first, last := m.pids, "111", "Uno "+releaseX, "Uno "+releaseX
			if !whole {
				named, on, first, last = m.pids[:2], "112", "Uno -", "One "+releaseX
			}
			res, err := m.lib.EditManyFields(ctx, named, map[string]string{"album": "Uno"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockUnchanged})
			if err != nil || len(res.WriteBackErrors) > 0 {
				t.Fatalf("batch = %+v (err %v)", res, err)
			}
			m.twice(t, func(when string) {
				if got := m.albums(t); got != on || m.on(t, 2) != m.album {
					t.Errorf("%s: the songs are on albums %s, want %s with the last on the one it was put on", when, got, on)
				}
				if a, b := m.titleOf(t, ctx, 0), m.titleOf(t, ctx, 2); a != first || b != last {
					t.Errorf("%s: the first song is on %q and the last on %q, want %q and %q", when, a, b, first, last)
				}
			})
		})
	}
}

// TestASongHeldAloneRenamesNothing: the album's own songs are in the trash. Neither a read of the song
// put there nor another title for it is one for the album, which takes its songs back as it was.
func TestASongHeldAloneRenamesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, releaseX, releaseGroupX)
	m.putOn(t, ctx, m.album, true, nil)
	for _, pid := range m.pids[:2] {
		trashOne(t, ctx, m.lib, pid, model.DeleteTrash)
	}
	title := func(when string) {
		t.Helper()
		if got := catalogScalar[string](t, ctx, m.db, "SELECT title FROM album WHERE pid = ?", string(m.album)); got != "One" {
			t.Errorf("%s: the album is called %q, want One", when, got)
		}
	}
	m.reread(t)
	title("read again")
	if m.on(t, 2) != m.album {
		t.Error("read again the song is off the album")
	}
	m.edit(t, "album", "Bootlegs")
	title("the song retitled")
	if m.on(t, 2) == m.album {
		t.Error("retitled the song is on the album still")
	}
	gone, err := m.lib.Trash(ctx, false, 0)
	if err != nil || len(gone) != 2 {
		t.Fatalf("trash = %v (err %v), want two files", gone, err)
	}
	for _, e := range gone {
		if err := m.lib.RestoreTrash(ctx, e.PID); err != nil {
			t.Fatal(err)
		}
	}
	m.wantAsItWas(t, ctx, "restored", releaseX, releaseGroupX, false)
}

// TestAMatchedGroupsIDComesOffASongLetGo: the group is one of names, holding its id by a match, and
// the song has those names. Taken off the album it is in the group still, and its file names no id.
func TestAMatchedGroupsIDComesOffASongLetGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripAndUpload(t, ctx, "", "")
	m.setID(t, model.MergeAlbum, m.album, releaseX)
	m.setID(t, model.MergeReleaseGroup, m.album, releaseGroupX)
	m.putOn(t, ctx, m.album, true, map[string]string{"artist": "Alfa", "album_artist": "Alfa", "album": "One"})
	if r, g := fileIDs(t, m.paths[2]); r != releaseX || g != releaseGroupX {
		t.Fatalf("put on, the file names %q in %q, want the album's ids", r, g)
	}
	m.putOn(t, ctx, "", true, nil)
	if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
		t.Errorf("taken off, the file names %q in %q, want neither", r, g)
	}
	m.reread(t)
	m.wantAsItWas(t, ctx, "read again", releaseX, releaseGroupX, false)
}

// TestATaggedAlbumStaysTheOneSongsWerePutOn: another program tags an album with its release, the
// songs somebody put on it with the rest. Those are read first and leave for the release alone. The
// album is still the one it was, since they came from it.
func TestATaggedAlbumStaysTheOneSongsWerePutOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "a", artist: "Beta", album: "Bonus"}, taggedSong{folder: "b", artist: "Gamma", album: "Other"},
		taggedSong{folder: "z", artist: "Alfa", albumArtist: "Alfa", album: "One"})
	album := m.on(t, 2)
	for _, i := range []int{0, 1} {
		if err := m.lib.EditFields(ctx, m.pids[i], nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{On: album}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range m.paths {
		tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}})
	}
	scanLib(t, ctx, m.lib)
	if got := m.albums(t); got != "111" || m.on(t, 0) != album {
		t.Errorf("the songs are on albums %s, the first on %s, want all on %s", got, m.on(t, 0), album)
	}
	m.reread(t)
}

// TestADetachLetsAHeldSongGo: a detach takes a song off the album it was put on, whether or not the
// album has an id.
func TestADetachLetsAHeldSongGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for by, ids := range ownIDs {
		t.Run("the album "+by, func(t *testing.T) {
			t.Parallel()
			m := ripAndUpload(t, ctx, ids[0], ids[1])
			m.putOn(t, ctx, m.album, true, nil)
			rep, err := m.lib.Detach(ctx, m.pids[2], waxbin.DetachOptions{WriteBack: true})
			if err != nil {
				t.Fatal(err)
			}
			if rep.OldAlbumPID != m.album || rep.NewAlbumPID != m.on(t, 2) || rep.StripsOwed != 0 {
				t.Errorf("report = %+v, want it off %s onto %s with nothing owed", rep, m.album, m.on(t, 2))
			}
			m.reread(t)
			m.wantAsItWas(t, ctx, "detached and read again", ids[0], ids[1], false)
			if r, g := fileIDs(t, m.paths[2]); r != "" || g != "" {
				t.Errorf("the file names %q in %q, want neither", r, g)
			}
		})
	}
}

// TestATrackOfACueRipIsPutOnAnAlbum: the rip's file is every track's, so it takes no id and owes
// none. The track stays on the album when the sheet is read again.
func TestATrackOfACueRipIsPutOnAnAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeCueRip(t, filepath.Join(root, "rip"), 7, "First", "Second")
	p := filepath.Join(root, "one", "1.mp3")
	writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Own", Artist: "Alfa", AlbumArtist: "Alfa", Album: "One", Track: 1, Audio: testaudio.AudioWithSeed(3)}))
	tagFile(t, ctx, p, [][]string{{"MUSICBRAINZ_ALBUMID", releaseX}})
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	on := func(title string) model.PID {
		t.Helper()
		v, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, title))
		if err != nil {
			t.Fatal(err)
		}
		return v.AlbumPID
	}
	album, disc, second := on("Own"), on("First"), itemPIDByTitle(t, ctx, lib, "Second")
	if err := lib.EditFields(ctx, second, nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{On: album}}); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"put on", "read again"} {
		if on("Second") != album || on("First") != disc {
			t.Errorf("%s: the second track is on %s and the first on %s, want %s and %s", when, on("Second"), on("First"), album, disc)
		}
		if owed := owedOn(t, ctx, lib, second); len(owed) > 0 {
			t.Errorf("%s: the rip's file is owed %q, want nothing", when, owed)
		}
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := lib.EditFields(ctx, second, nil, waxbin.EditOptions{Lock: model.LockUnchanged, Album: model.AlbumTarget{Off: true}}); err != nil {
		t.Fatal(err)
	}
	if on("Second") != disc {
		t.Errorf("taken off, the second track is on %s, want its disc %s", on("Second"), disc)
	}
}
