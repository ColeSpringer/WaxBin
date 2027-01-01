package sqlite

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// statedIDs is what the catalog records of the release ids the file at path names.
func statedIDs(t *testing.T, st *Store, path string) string {
	t.Helper()
	return scalarStr(t, st, "SELECT release_mbid || ' ' || release_group_mbid FROM file WHERE display_path = ?", path)
}

// TestAFilesReleaseIDsAreRecorded: a read of a file records the release ids its tags name, a
// read that finds others or none replaces them, and a write says what they are from then on.
func TestAFilesReleaseIDsAreRecorded(t *testing.T) {
	t.Parallel()
	const x, y, group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	st, lib := entityFixture(t)
	s := xTrack("Alfa", "One", "1")
	for i, c := range []struct{ release, group, want string }{
		{"", "", " "}, {"  " + "6FF27A5F-5C0C-4B5F-9A5E-0F8D9F3F2F01", group, x + " " + group}, {y, "", y + " "}, {"", "", " "}, {x, group, x + " " + group},
	} {
		s.mbRelease, s.mbReleaseGroup = c.release, c.group
		s.content += "b"
		file := putTrack(t, st, lib.ID, s).FilePID
		if got := statedIDs(t, st, s.path); got != c.want {
			t.Errorf("read %d: recorded %q, want %q", i+1, got, c.want)
		}
		if i == 4 {
			writeReleaseIDs(t, st, file, model.ReleaseIDs{Group: group})
			if got := statedIDs(t, st, s.path); got != " "+group {
				t.Errorf("written: recorded %q, want the group alone", got)
			}
		}
	}
}

// TestARipTrackGivenAnotherAlbumStaysOnIt: a rip's one file names a release for all its tracks.
// One given another album, locked, stays there when the sheet is read again with a change, and
// the others stay on the release.
func TestARipTrackGivenAnotherAlbumStaysOnIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	st, lib := entityFixture(t)
	read := func(title string) []model.PID {
		t.Helper()
		in := vtrackSpecInput(lib.ID, "/lib/rip/album.flac", "eR", "c"+title, 3000, [][2]int64{{0, 75}, {75, 150}, {150, 0}})
		in.PreserveLocks = true
		for i := range in.Tracks {
			in.Tracks[i].Track.MBReleaseID = x
			in.Tracks[i].Item.Title = title + in.Tracks[i].Item.Title
		}
		if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
			t.Fatal(err)
		}
		return ripTrackPIDs(t, st, "/lib/rip/album.flac")
	}
	pids := read("")
	if got := statedIDs(t, st, "/lib/rip/album.flac"); got != x+" " {
		t.Errorf("recorded %q, want the release", got)
	}
	album := albumPIDByItem(t, st, pids[0])
	if err := st.EditItemField(ctx, pids[1], "album", "Bonus", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"edited", "read again"} {
		for i, pid := range pids {
			if got := albumPIDByItem(t, st, pid); (got == album) != (i != 1) {
				t.Errorf("%s: track %d on the release's album: %v", when, i+1, got == album)
			}
		}
		read("New ")
	}
	assertVerifyClean(t, st)
}

// TestAnIDInCapitalsNamesItsGroup: an album is there in two copies, whose files name the
// release group a match gave them, in capitals as some taggers write ids. One copy is retitled
// on disk, and stays in the group its files name.
func TestAnIDInCapitalsNamesItsGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	specs[1].path = "/lib/mp3/2.flac"
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	group := func(i int) string {
		return scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(albumPIDByItem(t, st, pids[i])))
	}
	was := group(0)
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, model.PID(was), map[string]string{"mbid": id},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for _, album := range []string{"One", "Uno"} {
		for i := range specs {
			if i == 0 {
				specs[i].album = album
			}
			specs[i].mbReleaseGroup, specs[i].content = strings.ToUpper(id), specs[i].content+"b"
			putTrack(t, st, lib.ID, specs[i])
		}
		if a, b := group(0), group(1); a != was || b != was {
			t.Errorf("one copy titled %s, they are in groups %s and %s, want %s", album, a, b, was)
		}
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumIsItselfUnderAnyRelease: another program gives the files of an album a release id,
// takes it from them or gives them another, with its group's or without, and may retitle or
// move them as it does. The album is the one it was, and so is its release group: each keeps
// its pid and its star, and holds the id its files name now.
func TestAnAlbumIsItselfUnderAnyRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y, g, h = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0b"
	type ids struct{ release, group string }
	for _, c := range []struct {
		name     string
		from, to ids
	}{
		{"given a release", ids{}, ids{x, ""}},
		{"given a release and its group", ids{}, ids{x, g}},
		{"its release taken", ids{x, ""}, ids{}},
		{"its release and its group taken", ids{x, g}, ids{}},
		{"given another release", ids{x, ""}, ids{y, ""}},
		{"given another release of its group", ids{x, g}, ids{y, g}},
		{"given a release of another group", ids{x, g}, ids{y, h}},
	} {
		for _, also := range []string{"", "retitled", "moved"} {
			t.Run(strings.TrimSpace(c.name+" "+also), func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One", "3")}
				var pids []model.PID
				for i := range specs {
					specs[i].mbRelease, specs[i].mbReleaseGroup = c.from.release, c.from.group
					pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
				}
				album := albumPIDByItem(t, st, pids[0])
				group := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
				for et, pid := range map[model.MergeEntity]model.PID{model.MergeAlbum: album, model.MergeReleaseGroup: group} {
					if _, err := st.SetEntityStar(ctx, "", et, pid, true, nil); err != nil {
						t.Fatal(err)
					}
				}
				for i := range specs {
					s := &specs[i]
					s.mbRelease, s.mbReleaseGroup, s.content = c.to.release, c.to.group, s.content+"x"
					switch also {
					case "retitled":
						s.album = "One (Deluxe)"
					case "moved":
						s.path = "/lib/Alfa - One/" + strconv.Itoa(i) + ".flac"
					}
					putTrack(t, st, lib.ID, *s)
				}
				beside := specs[0]
				beside.path, beside.essence, beside.content = beside.path+".new.flac", "enew", "cnew"
				pids = append(pids, putTrack(t, st, lib.ID, beside).ItemPID)
				for i, pid := range pids {
					if got := albumPIDByItem(t, st, pid); got != album {
						t.Errorf("song %d is on %s, want %s", i+1, got, album)
					}
				}
				if got := scalarStr(t, st, "SELECT GROUP_CONCAT(pid || ' ' || COALESCE(mbid, ''), ' | ') FROM album"); got != string(album)+" "+c.to.release {
					t.Errorf("albums = %q, want the one, of release %q", got, c.to.release)
				}
				if got := scalarStr(t, st, "SELECT GROUP_CONCAT(pid || ' ' || COALESCE(mbid, ''), ' | ') FROM release_group"); got != string(group)+" "+c.to.group {
					t.Errorf("release groups = %q, want the one, of id %q", got, c.to.group)
				}
				if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_play_state"); n != 2 {
					t.Errorf("%d stars, want the album's and the group's", n)
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// TestAMatchedAlbumIsItselfUnderAnyRelease: an album that a match gave its release id, which
// its files then took. Another program takes the id out of them, and the match stands. It
// gives them another, and the album is of that one.
func TestAMatchedAlbumIsItselfUnderAnyRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	for _, to := range []string{"", y} {
		t.Run("to "+to, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
			var pids []model.PID
			for i := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": x},
				model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{x, to} {
				for i := range specs {
					specs[i].mbRelease, specs[i].content = id, specs[i].content+"x"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			want := to
			if to == "" {
				want = x
			}
			if got := scalarStr(t, st, "SELECT GROUP_CONCAT(pid || ' ' || COALESCE(mbid, ''), ' | ') FROM album"); got != string(album)+" "+want {
				t.Errorf("albums = %q, want the one, of release %q", got, want)
			}
			for i, pid := range pids {
				if got := albumPIDByItem(t, st, pid); got != album {
					t.Errorf("song %d is on %s, want %s", i+1, got, album)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestTheRestOfAnAlbumIsGivenItsRelease: half the files of an album name its release and the
// rest do not, so they are two albums. The rest are then given the id, or the tagged half has
// it taken. They are one album, and what hung on the half that is gone hangs on it.
func TestTheRestOfAnAlbumIsGivenItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	for _, c := range []struct {
		name    string
		starred int // the song whose album is starred
		to      string
	}{
		{"the rest given it", 0, x}, {"the rest given it, their album starred", 2, x},
		{"the half has it taken", 2, ""}, {"the half has it taken, its album starred", 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One", "3"), xTrack("Alfa", "One", "4")}
			var pids []model.PID
			for i := range specs {
				if i < 2 {
					specs[i].mbRelease = x
				}
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			}
			if a, b := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[2]); a == b {
				t.Fatalf("the halves are one album %s to begin with", a)
			}
			starred := albumPIDByItem(t, st, pids[c.starred])
			if _, err := st.SetEntityStar(ctx, "", model.MergeAlbum, starred, true, nil); err != nil {
				t.Fatal(err)
			}
			for i := range specs {
				if specs[i].mbRelease != c.to {
					specs[i].mbRelease, specs[i].content = c.to, specs[i].content+"x"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			wantOneAlbum(t, st, starred, pids, 1, 1)
			if got := scalarStr(t, st, "SELECT COALESCE(mbid, '') FROM album"); got != c.to {
				t.Errorf("the album is of release %q, want %q", got, c.to)
			}
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_play_state"); n != 1 {
				t.Errorf("%d stars, want the one", n)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAnAlbumIsCalledWhatItsSongsLeftOnItState: a release holds songs of two titles, and the
// last one stating the title the album has is taken to another album, by an edit or by a tag
// written elsewhere. The album is called what the songs left on it state, as the next read of
// one of them would call it.
func TestAnAlbumIsCalledWhatItsSongsLeftOnItState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	for _, how := range []string{"edited", "retagged"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "Two", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One", "3")}
			var pids []model.PID
			for i := range specs {
				specs[i].mbRelease = x
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[1])
			if got := scalarStr(t, st, "SELECT title FROM album"); got != "Two" || albumPIDByItem(t, st, pids[0]) != album {
				t.Fatalf("the release is %q, want the one album called Two", got)
			}
			if how == "edited" {
				if err := st.EditItemFields(ctx, pids[0], map[string]string{"album": "Three"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
			} else {
				specs[0].mbRelease, specs[0].content = y, specs[0].content+"x"
				putTrack(t, st, lib.ID, specs[0])
			}
			for _, when := range []string{"as it left it", "read again"} {
				if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "One" {
					t.Errorf("%s: the album is called %q, want One", when, got)
				}
				specs[1].content += "x"
				putTrack(t, st, lib.ID, specs[1])
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAClearedAlbumGoesUnderTheGroupItsKeyNames: a release holds songs of two titles, and its
// group was made by the names of one while the album is called by the other. Its release id is
// cleared and taken out of the files. The album takes the key its title's songs make and goes
// under the group that names, so that moving its folder by hand afterwards changes nothing.
func TestAClearedAlbumGoesUnderTheGroupItsKeyNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "Hits", "1"), xTrack("Beta", "One", "2"), xTrack("Beta", "One", "3")}
	var pids []model.PID
	for _, id := range []string{x, y} {
		for i := range specs {
			specs[i].mbRelease, specs[i].content = id, specs[i].content+"x"
			if id == x {
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			} else {
				putTrack(t, st, lib.ID, specs[i])
			}
		}
	}
	album := albumPIDByItem(t, st, pids[1])
	if got := scalarStr(t, st, "SELECT al.title || ' in ' || rg.title FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)); got != "One in Hits" {
		t.Fatalf("the release is %q, want One in Hits", got)
	}
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for i := range specs {
		writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[i].path)), model.ReleaseIDs{})
		specs[i].mbRelease = ""
	}
	group := func() string {
		return scalarStr(t, st, "SELECT rg.pid || ' ' || rg.title FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(albumPIDByItem(t, st, pids[1])))
	}
	was := group()
	if !strings.HasSuffix(was, " One") {
		t.Errorf("cleared, the album is in the group %q, want one called One", was)
	}
	for i := 1; i < 3; i++ {
		specs[i].path, specs[i].content = "/lib/One moved/"+strconv.Itoa(i)+".flac", specs[i].content+"x"
		putTrack(t, st, lib.ID, specs[i])
	}
	if got := group(); got != was || albumPIDByItem(t, st, pids[1]) != album || albumPIDByItem(t, st, pids[2]) != album {
		t.Errorf("moved, the album is %s in the group %q, want %s in %q", albumPIDByItem(t, st, pids[1]), got, album, was)
	}
	assertVerifyClean(t, st)
}

// TestAGroupKeyedByItsNamesKeepsItsArtist: a release holds one song of one album artist and
// two of another, and its group is the one the first song's names made. The group is that
// artist's, as its key says, however many songs name the other, and stays so when the folder
// is renamed by hand.
func TestAGroupKeyedByItsNamesKeepsItsArtist(t *testing.T) {
	t.Parallel()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "Two", "1"), xTrack("Beta", "Two", "2"), xTrack("Beta", "Two", "3")}
	artist := func() string {
		return scalarStr(t, st, "SELECT GROUP_CONCAT(a.name || ' ' || rg.match_key, ' | ') FROM release_group rg JOIN artist a ON a.id = rg.primary_artist_id")
	}
	for i := range specs {
		specs[i].mbRelease, specs[i].albumArt, specs[i].path = x, specs[i].artist, "/lib/in/"+strconv.Itoa(i)+".flac"
		putTrack(t, st, lib.ID, specs[i])
	}
	want := "Alfa rg:alfa\x1ftwo"
	if got := artist(); got != want {
		t.Errorf("the group is %q, want %q", got, want)
	}
	for i := range specs {
		specs[i].path = "/lib/moved/" + strconv.Itoa(i) + ".flac"
		putTrack(t, st, lib.ID, specs[i])
	}
	if got := artist(); got != want {
		t.Errorf("moved, the group is %q, want %q", got, want)
	}
	assertVerifyClean(t, st)
}
