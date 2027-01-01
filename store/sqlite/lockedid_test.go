package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// lockedAlbum is a catalog of the album One by Alfa, two songs in one folder, with a MusicBrainz id
// of its own or of its release group locked. Its files are read as a scan that honours locks does.
type lockedAlbum struct {
	st    *Store
	lib   *model.Library
	specs []trackSpec
	pids  []model.PID
	files []model.PID
	album model.PID
}

const (
	lockedRelease, otherRelease = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	lockedGroup, otherGroup     = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0b"
)

func newLockedAlbum(t *testing.T, change func(s *trackSpec)) *lockedAlbum {
	t.Helper()
	m := &lockedAlbum{specs: []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}}
	m.st, m.lib = entityFixture(t)
	for i := range m.specs {
		m.specs[i].preserveLocks = true
		if change != nil {
			change(&m.specs[i])
		}
		res := putTrack(t, m.st, m.lib.ID, m.specs[i])
		m.pids, m.files = append(m.pids, res.ItemPID), append(m.files, res.FilePID)
	}
	m.album = albumPIDByItem(t, m.st, m.pids[0])
	return m
}

// lock sets the album's id, or its release group's, and locks it.
func (m *lockedAlbum) lock(t *testing.T, et model.MergeEntity, id string) {
	t.Helper()
	pid := m.album
	if et == model.MergeReleaseGroup {
		pid = model.PID(scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(m.album)))
	}
	if _, err := m.st.EditEntityFields(context.Background(), et, pid, map[string]string{"mbid": id}, userAttr, model.LockOn.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
}

// read has a scan read every file as change leaves it.
func (m *lockedAlbum) read(t *testing.T, change func(s *trackSpec)) {
	t.Helper()
	for i := range m.specs {
		change(&m.specs[i])
		m.specs[i].content += "x"
		putTrack(t, m.st, m.lib.ID, m.specs[i])
	}
}

// want checks that the songs are on the one album there is, and that each file owes owed.
func (m *lockedAlbum) want(t *testing.T, when string, owed ...string) {
	t.Helper()
	for i, pid := range m.pids {
		if got := albumPIDByItem(t, m.st, pid); got != m.album {
			t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, m.album)
		}
		got, err := owedKeysOf(context.Background(), m.st, m.files[i])
		if slices.Sort(got); err != nil || !slices.Equal(got, owed) {
			t.Errorf("%s: song %d's file owes %q (err %v), want %q", when, i+1, got, err, owed)
		}
	}
	if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("%s: albums = %d, want one", when, n)
	}
	assertVerifyClean(t, m.st)
}

// strips lists what the files' owed rows of key take off them.
func (m *lockedAlbum) strips(t *testing.T, key string) string {
	t.Helper()
	return scalarStr(t, m.st, "SELECT COALESCE(GROUP_CONCAT(strip), '') FROM (SELECT strip FROM file_diagnostic WHERE code = ? AND tag_key = ? ORDER BY file_id)",
		string(model.DiagTagWriteOwed), key)
}

// TestALockedAlbumIDHoldsItsSongs: somebody set an album's release id and locked it. Another
// program gives its files another, with another title or without, or takes out the one they have.
// The songs stay, and the files owe the album's id.
func TestALockedAlbumIDHoldsItsSongs(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name          string
		tagged, taken bool // the files brought the id, and lose it
		title, strips string
	}{
		{name: "another id", strips: "*,*"},
		{name: "another id and title", title: "Two", strips: "*,*"},
		{name: "another id for the one they brought", tagged: true, strips: "*,*"},
		{name: "the id taken out", tagged: true, taken: true, strips: ","},
		{name: "the id taken out and another title", tagged: true, taken: true, title: "Two", strips: ","},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := newLockedAlbum(t, func(s *trackSpec) {
				if c.tagged {
					s.mbRelease = lockedRelease
				}
			})
			m.lock(t, model.MergeAlbum, lockedRelease)
			m.read(t, func(s *trackSpec) { s.mbRelease = lockedRelease })
			m.want(t, "as it was")
			m.read(t, func(s *trackSpec) {
				if s.mbRelease = otherRelease; c.taken {
					s.mbRelease = ""
				}
				if c.title != "" {
					s.album = c.title
				}
			})
			for _, when := range []string{"tagged elsewhere", "read again"} {
				m.want(t, when, model.OwedAlbumMBID)
				if got := m.strips(t, model.OwedAlbumMBID); got != c.strips {
					t.Errorf("%s: the files owe the strips %q, want %q", when, got, c.strips)
				}
				if got := scalarStr(t, m.st, "SELECT mbid FROM album"); got != lockedRelease {
					t.Errorf("%s: the album has the id %q", when, got)
				}
				m.read(t, func(*trackSpec) {})
			}
			m.read(t, func(s *trackSpec) { s.mbRelease = lockedRelease })
			m.want(t, "the id back in the files")
		})
	}
}

// TestALockedEmptyAlbumIDHoldsItsSongs: somebody took an album's release id away and locked it so.
// Another program gives its files one, and its group's. The songs stay, and the files owe the strips.
func TestALockedEmptyAlbumIDHoldsItsSongs(t *testing.T) {
	t.Parallel()
	m := newLockedAlbum(t, nil)
	m.lock(t, model.MergeAlbum, lockedRelease)
	m.lock(t, model.MergeAlbum, "")
	m.read(t, func(*trackSpec) {})
	m.want(t, "as it was")
	for _, group := range []string{"", otherGroup} {
		m.read(t, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = otherRelease, group })
		owed := []string{model.OwedAlbumMBID}
		if group != "" {
			owed = append(owed, model.OwedReleaseGroupMBID)
		}
		for _, when := range []string{"tagged elsewhere", "read again"} {
			m.want(t, when, owed...)
			for _, key := range owed {
				if got := m.strips(t, key); got != "*,*" {
					t.Errorf("%s: the files owe the strips %q of %s, want each its own", when, got, key)
				}
			}
			m.read(t, func(*trackSpec) {})
		}
		m.read(t, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = "", "" })
		m.want(t, "the ids gone again")
	}
}

// TestALockedGroupIDKeepsItsAlbum: somebody set and locked the id of an album's release group.
// Another program gives the files a release of another group. The album takes the release and
// stays in its group, whose id the files owe, and does with the group's id alone taken out.
func TestALockedGroupIDKeepsItsAlbum(t *testing.T) {
	t.Parallel()
	m := newLockedAlbum(t, nil)
	m.lock(t, model.MergeReleaseGroup, lockedGroup)
	group := func() string {
		return scalarStr(t, m.st, "SELECT rg.pid || ' ' || rg.mbid FROM album al JOIN release_group rg ON rg.id = al.release_group_id")
	}
	was := group()
	m.read(t, func(s *trackSpec) { s.mbReleaseGroup = lockedGroup })
	for _, c := range []struct {
		name           string
		release, group string
		owed           []string
		id             string
	}{
		{"another group", "", otherGroup, []string{model.OwedReleaseGroupMBID}, ""},
		{"a release of another group", otherRelease, otherGroup, []string{model.OwedReleaseGroupMBID}, otherRelease},
		{"a release alone", otherRelease, "", []string{model.OwedReleaseGroupMBID}, otherRelease},
		{"nothing", "", "", []string{model.OwedReleaseGroupMBID}, ""},
	} {
		m.read(t, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = c.release, c.group })
		for _, when := range []string{c.name, c.name + ", read again"} {
			m.want(t, when, c.owed...)
			if got := group(); got != was {
				t.Errorf("%s: the album is in the group %s, want %s", when, got, was)
			}
			if got := scalarStr(t, m.st, "SELECT COALESCE(mbid, '') FROM album"); got != c.id {
				t.Errorf("%s: the album has the id %q, want %q", when, got, c.id)
			}
			// The set replaces the tag whole. Beside a release that is the album's nothing else goes.
			if got := m.strips(t, model.OwedReleaseGroupMBID); c.id != "" && got != "," {
				t.Errorf("%s: the files owe the strips %q as well", when, got)
			}
			m.read(t, func(*trackSpec) {})
		}
	}
}

// TestALockedAlbumIsHeldInAnyOrder: another program gives the files of a locked album another
// release, and a new file of it is in the folder with them. Whichever is read first, the new file
// is the other release's and the songs are the album's.
func TestALockedAlbumIsHeldInAnyOrder(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprint("the new file first ", first), func(t *testing.T) {
			t.Parallel()
			m := newLockedAlbum(t, nil)
			m.lock(t, model.MergeAlbum, lockedRelease)
			late := xTrack("Alfa", "One", "9")
			late.preserveLocks, late.mbRelease = true, otherRelease
			var pid model.PID
			put := func() {
				late.content += "x"
				pid = putTrack(t, m.st, m.lib.ID, late).ItemPID
			}
			for range 2 {
				if first {
					put()
				}
				m.read(t, func(s *trackSpec) { s.mbRelease = otherRelease })
				if !first {
					put()
				}
				for i, song := range m.pids {
					if got := albumPIDByItem(t, m.st, song); got != m.album {
						t.Errorf("song %d is on %s, want %s", i+1, got, m.album)
					}
				}
				if got := scalarStr(t, m.st, "SELECT match_key FROM album WHERE pid = ?", string(albumPIDByItem(t, m.st, pid))); got != "mbid:"+otherRelease {
					t.Errorf("the new file is on the album keyed %q, want the other release's", got)
				}
			}
			assertVerifyClean(t, m.st)
		})
	}
}

// TestIgnoringLocksLetsAnAlbumFollowItsFiles: a scan told to ignore locks reads the files of a
// locked album, which name another release. The album is that release's, no empty one is left, and
// the field is locked still, on a row that records no value.
func TestIgnoringLocksLetsAnAlbumFollowItsFiles(t *testing.T) {
	t.Parallel()
	for _, et := range []model.MergeEntity{model.MergeAlbum, model.MergeReleaseGroup} {
		t.Run(string(et), func(t *testing.T) {
			t.Parallel()
			m := newLockedAlbum(t, nil)
			id := lockedRelease
			if et == model.MergeReleaseGroup {
				id = lockedGroup
			}
			m.lock(t, et, id)
			m.read(t, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup, s.preserveLocks = otherRelease, otherGroup, false })
			m.want(t, "locks ignored")
			if got := scalarStr(t, m.st, "SELECT al.mbid || ' ' || rg.mbid FROM album al JOIN release_group rg ON rg.id = al.release_group_id"); got != otherRelease+" "+otherGroup {
				t.Errorf("the album and its group have the ids %q, want those the files name", got)
			}
			if got := scalarStr(t, m.st, "SELECT GROUP_CONCAT(entity_type || ' ' || source || ' ' || locked || ' ' || COALESCE(value, 'no value')) FROM entity_curation WHERE field = 'mbid'"); got != string(et)+" tag 1 no value" {
				t.Errorf("the lock is %q, want it kept without a value", got)
			}
			m.read(t, func(s *trackSpec) { s.preserveLocks = true })
			m.want(t, "read again with the lock on it")
		})
	}
}

// TestALockedAlbumHoldsARip: an album made by a cue sheet has its release id set and locked, and
// the file is given another. Its tracks stay.
func TestALockedAlbumHoldsARip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	const path = "/lib/rip/album.flac"
	put := func(content, release string) {
		t.Helper()
		in := vtrackSpecInput(lib.ID, path, "erip", content, 3000, [][2]int64{{0, 75}, {75, 0}})
		in.PreserveLocks = true
		for i := range in.Tracks {
			in.Tracks[i].Track.MBReleaseID = release
		}
		if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	put("c1", "")
	album := albumPIDByItem(t, st, ripTrackPIDs(t, st, path)[0])
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": lockedRelease}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"c2", "c3"} {
		put(content, otherRelease)
		for i, pid := range ripTrackPIDs(t, st, path) {
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Errorf("%s: track %d is on %s, want %s", content, i+1, got, album)
			}
		}
	}
	if got := scalarStr(t, st, "SELECT GROUP_CONCAT(mbid) FROM album"); got != lockedRelease {
		t.Errorf("albums have the ids %q, want the one with the locked id", got)
	}
	assertVerifyClean(t, st)
}

// TestAnEditLeavesALockedAlbumOnItsRelease: another program wrote another release id into the files
// of an album whose own is locked, and they have not been written since. An edit of the artist, of
// every song or of one, leaves the songs on the album, and one that gives a song another title
// takes it off.
func TestAnEditLeavesALockedAlbumOnItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, id := range []string{lockedRelease, ""} {
		for _, all := range []bool{true, false} {
			t.Run(fmt.Sprintf("id %q, every song %v", id, all), func(t *testing.T) {
				t.Parallel()
				m := newLockedAlbum(t, nil)
				m.lock(t, model.MergeAlbum, lockedRelease)
				m.lock(t, model.MergeAlbum, id)
				m.read(t, func(s *trackSpec) { s.mbRelease = otherRelease })
				songs := m.pids
				if !all {
					songs = m.pids[:1]
				}
				if _, err := m.st.EditManyFields(ctx, songs, map[string]string{"artist": "Alpha"}, userAttr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
				// An album locked as none is its names', and one song of another artist is not its.
				for i, pid := range m.pids {
					if got := albumPIDByItem(t, m.st, pid); got != m.album && (id != "" || all) {
						t.Errorf("the artist edited: song %d is on %s, want %s", i+1, got, m.album)
					}
				}
				if err := m.st.EditItemFields(ctx, m.pids[0], map[string]string{"album": "Two"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
				if got := albumPIDByItem(t, m.st, m.pids[0]); got == m.album {
					t.Errorf("a song given another title is on the locked album still")
				}
			})
		}
	}
}

// TestAnAlbumLockedAsNoReleaseKeepsSongsItsGroupHolds: an album is keyed on its release group, which
// its files name, and its release id was taken away and locked so. Another program gives a file a
// release and that one's group. The song stays, and does when its artist is edited before the file
// is written.
func TestAnAlbumLockedAsNoReleaseKeepsSongsItsGroupHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newLockedAlbum(t, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = lockedRelease, lockedGroup })
	m.lock(t, model.MergeAlbum, "")
	m.read(t, func(s *trackSpec) { s.mbRelease = "" })
	m.want(t, "the release taken away")
	m.read(t, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = otherRelease, otherGroup })
	for _, when := range []string{"tagged elsewhere", "read again"} {
		m.want(t, when, model.OwedAlbumMBID, model.OwedReleaseGroupMBID)
		m.read(t, func(*trackSpec) {})
	}
	if _, err := m.st.EditManyFields(ctx, m.pids, map[string]string{"artist": "Alpha"}, userAttr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	for i, pid := range m.pids {
		if got := albumPIDByItem(t, m.st, pid); got != m.album {
			t.Errorf("the artist edited: song %d is on %s, want %s", i+1, got, m.album)
		}
	}
	late := xTrack("Gamma", "One", "9")
	late.mbReleaseGroup = otherGroup
	if got := albumPIDByItem(t, m.st, putTrack(t, m.st, m.lib.ID, late).ItemPID); got == m.album {
		t.Error("a file of the other release's group joined the album")
	}
}

// TestALockedEmptyAlbumKeepsASongGivenAnothersTitle: another program gives a song of an album that is
// locked as no release a release and the title of the album beside it. The song stays.
func TestALockedEmptyAlbumKeepsASongGivenAnothersTitle(t *testing.T) {
	t.Parallel()
	m := newLockedAlbum(t, nil)
	beside := xTrack("Alfa", "Two", "8")
	beside.path = "/lib/One/8.flac"
	putTrack(t, m.st, m.lib.ID, beside)
	m.lock(t, model.MergeAlbum, lockedRelease)
	m.lock(t, model.MergeAlbum, "")
	for range 2 {
		m.specs[0].mbRelease, m.specs[0].album, m.specs[0].content = otherRelease, "Two", m.specs[0].content+"x"
		putTrack(t, m.st, m.lib.ID, m.specs[0])
		if got := albumPIDByItem(t, m.st, m.pids[0]); got != m.album {
			t.Errorf("the song is on %s, want %s", got, m.album)
		}
	}
	assertVerifyClean(t, m.st)
}

// TestALockedGroupDoesNotTakeASongFromItsAlbum: a release group whose id is locked has two albums in
// one folder, whose files name no group. Each song stays on its own, and one given a third title is
// not the other's.
func TestALockedGroupDoesNotTakeASongFromItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newLockedAlbum(t, nil)
	beside := xTrack("Alfa", "Two", "8")
	beside.path, beside.preserveLocks = "/lib/One/8.flac", true
	pid := putTrack(t, m.st, m.lib.ID, beside).ItemPID
	two := albumPIDByItem(t, m.st, pid)
	groupOf := func(album model.PID) model.PID {
		return model.PID(scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
	}
	if _, err := m.st.MergeEntity(ctx, model.MergeReleaseGroup, groupOf(m.album), groupOf(two)); err != nil {
		t.Fatal(err)
	}
	m.lock(t, model.MergeReleaseGroup, lockedGroup)
	for range 2 {
		beside.content += "x"
		putTrack(t, m.st, m.lib.ID, beside)
		m.read(t, func(*trackSpec) {})
		if got := albumPIDByItem(t, m.st, pid); got != two {
			t.Errorf("the second album's song is on %s, want %s", got, two)
		}
		for i, song := range m.pids {
			if got := albumPIDByItem(t, m.st, song); got != m.album {
				t.Errorf("song %d is on %s, want %s", i+1, got, m.album)
			}
		}
	}
	beside.album, beside.content = "Three", beside.content+"x"
	putTrack(t, m.st, m.lib.ID, beside)
	if got := albumPIDByItem(t, m.st, pid); got == m.album {
		t.Error("the second album's song, retitled, is on the first")
	}
	assertVerifyClean(t, m.st)
}

// releaseOf is the key of the album item is on and the id of the release group that is in.
func (m *lockedAlbum) releaseOf(t *testing.T, item model.PID) string {
	t.Helper()
	return scalarStr(t, m.st, `SELECT al.match_key || ' in ' || COALESCE(rg.mbid, '') FROM track t JOIN playable_item pi ON pi.id = t.item_id
		JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id WHERE pi.pid = ?`, string(item))
}

// TestASongGoneToAnotherReleaseIsNoneOfTheLockedGroups: a song filed on the wrong album, whose release
// group is locked, is given its right release by another program. The album of that release is of
// the group its files name, whether one of its other files is read before the song or after, and
// owes nothing.
func TestASongGoneToAnotherReleaseIsNoneOfTheLockedGroups(t *testing.T) {
	t.Parallel()
	for _, id := range []string{lockedGroup, ""} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("group %q, the other file first %v", id, first), func(t *testing.T) {
				t.Parallel()
				m := newLockedAlbum(t, nil)
				m.lock(t, model.MergeReleaseGroup, lockedGroup)
				m.lock(t, model.MergeReleaseGroup, id)
				other := xTrack("Zed", "Other", "7")
				other.preserveLocks, other.mbRelease, other.mbReleaseGroup = true, otherRelease, otherGroup
				if first {
					putTrack(t, m.st, m.lib.ID, other)
				}
				s := &m.specs[1]
				s.artist, s.album, s.mbRelease, s.mbReleaseGroup, s.content = "Zed", "Other", otherRelease, otherGroup, "new"
				putTrack(t, m.st, m.lib.ID, *s)
				if !first {
					putTrack(t, m.st, m.lib.ID, other)
				}
				if got := m.releaseOf(t, m.pids[1]); got != "mbid:"+otherRelease+" in "+otherGroup {
					t.Errorf("the song is on %q, want the release in the group its file names", got)
				}
				if got, err := owedKeysOf(context.Background(), m.st, m.files[1]); err != nil || len(got) != 0 {
					t.Errorf("the song's file owes %v (err %v), want nothing", got, err)
				}
				if got := albumPIDByItem(t, m.st, m.pids[0]); got != m.album {
					t.Errorf("the album's other song is on %s, want %s", got, m.album)
				}
				assertVerifyClean(t, m.st)
			})
		}
	}
}

// TestASongMovedOffALockedGroupGoesByItsTags: a song of an album whose release group is locked is
// given the names of another album and moved into its folder, with no ids. It is that album's, whether
// the catalog has it already or not, and though the two have one title.
func TestASongMovedOffALockedGroupGoesByItsTags(t *testing.T) {
	t.Parallel()
	for _, group := range []string{"", otherGroup} {
		for _, title := range []string{"Other", "One"} {
			for _, known := range []bool{true, false} {
				t.Run(fmt.Sprintf("naming the group %q, titled %s, known %v", group, title, known), func(t *testing.T) {
					t.Parallel()
					m := newLockedAlbum(t, nil)
					m.lock(t, model.MergeReleaseGroup, lockedGroup)
					other := xTrack("Zed", title, "7")
					other.preserveLocks, other.mbReleaseGroup, other.path = true, group, "/lib/Zed/7.flac"
					put := func() model.PID { return putTrack(t, m.st, m.lib.ID, other).ItemPID }
					if known {
						put()
					}
					s := &m.specs[1]
					s.artist, s.albumArt, s.album, s.content, s.path, s.mbReleaseGroup = "Zed", "Zed", title, "new", "/lib/Zed/8.flac", group
					putTrack(t, m.st, m.lib.ID, *s)
					want := albumPIDByItem(t, m.st, put())
					if want == m.album {
						t.Fatalf("the other album's song is on the locked group's")
					}
					if got := albumPIDByItem(t, m.st, m.pids[1]); got != want {
						t.Errorf("the song is on %s, want %s", got, want)
					}
					if got, err := owedKeysOf(context.Background(), m.st, m.files[1]); err != nil || len(got) != 0 {
						t.Errorf("the song's file owes %v (err %v), want nothing", got, err)
					}
					if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM album"); n != 2 {
						t.Errorf("albums = %d, want the two", n)
					}
					assertVerifyClean(t, m.st)
				})
			}
		}
	}
}

// TestALockedAlbumTakesNoValuesOfAnotherRelease: another program writes another release into the files
// of a locked album, its barcode and label too. They are not the album's.
func TestALockedAlbumTakesNoValuesOfAnotherRelease(t *testing.T) {
	t.Parallel()
	m := newLockedAlbum(t, nil)
	m.lock(t, model.MergeAlbum, lockedRelease)
	m.read(t, func(s *trackSpec) { s.mbRelease, s.barcode, s.label = otherRelease, "4006381333931", "Other" })
	if got := scalarStr(t, m.st, "SELECT COALESCE(barcode, '') || COALESCE(label, '') FROM album"); got != "" {
		t.Errorf("the album took %q from files of another release", got)
	}
	m.read(t, func(s *trackSpec) { s.mbRelease, s.barcode, s.label = lockedRelease, "5099749534728", "Label" })
	if got := scalarStr(t, m.st, "SELECT COALESCE(barcode, '') || ' ' || COALESCE(label, '') FROM album"); got != "5099749534728 Label" {
		t.Errorf("the album has %q, want what a file of its own states", got)
	}
}

// TestALockedIDIsOwedWhoeverSetIt: an album's id was matched and locked, or came from its files under
// a lock a scan was told to ignore. Files another program gives another id owe the album's.
func TestALockedIDIsOwedWhoeverSetIt(t *testing.T) {
	t.Parallel()
	const third = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"
	for _, how := range []string{"matched", "from its files"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			m := newLockedAlbum(t, nil)
			id := lockedRelease
			if how == "matched" {
				if _, err := m.st.EditEntityFields(context.Background(), model.MergeAlbum, m.album, map[string]string{"mbid": id},
					model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockOn.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
			} else {
				m.lock(t, model.MergeAlbum, id)
				id = otherRelease
				m.read(t, func(s *trackSpec) { s.mbRelease, s.preserveLocks = id, false })
			}
			m.read(t, func(s *trackSpec) { s.mbRelease, s.preserveLocks = third, true })
			m.want(t, "tagged elsewhere", model.OwedAlbumMBID)
			if got := scalarStr(t, m.st, "SELECT GROUP_CONCAT(detail, ' | ') FROM file_diagnostic WHERE tag_key = ?", model.OwedAlbumMBID); got == "" {
				t.Error("the owed rows say nothing")
			}
			m.read(t, func(s *trackSpec) { s.mbRelease = "" })
			m.want(t, "the id taken out", model.OwedAlbumMBID)
			m.read(t, func(s *trackSpec) { s.mbRelease = id })
			m.want(t, "the id back in the files")
		})
	}
}

// TestARetitledAlbumStaysInItsLockedGroup: the files of an album name its release and no group. The
// id of its group, which has another album, is set and locked, and another program gives the files
// another title. The album is called that and stays in the group.
func TestARetitledAlbumStaysInItsLockedGroup(t *testing.T) {
	t.Parallel()
	m := newLockedAlbum(t, func(s *trackSpec) { s.mbRelease = otherRelease })
	beside := xTrack("Alfa", "One", "8")
	beside.path = "/lib/One again/8.flac"
	putTrack(t, m.st, m.lib.ID, beside)
	m.lock(t, model.MergeReleaseGroup, lockedGroup)
	m.read(t, func(s *trackSpec) { s.album = "Two" })
	for i, pid := range m.pids {
		if got := m.releaseOf(t, pid); got != "mbid:"+otherRelease+" in "+lockedGroup {
			t.Errorf("song %d is on %q, want its release in the locked group", i+1, got)
		}
	}
	if got := scalarStr(t, m.st, "SELECT title FROM album WHERE pid = ?", string(m.album)); got != "Two" {
		t.Errorf("the album is called %q, want Two", got)
	}
	assertVerifyClean(t, m.st)
}

// TestAnAlbumLockedAsNoReleaseFollowsItsFolder: another program gives one file of an album that is
// locked as no release a release, and the folder is renamed by hand. The album follows it whole,
// whichever file is read first there.
func TestAnAlbumLockedAsNoReleaseFollowsItsFolder(t *testing.T) {
	t.Parallel()
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			m := newLockedAlbum(t, nil)
			m.lock(t, model.MergeAlbum, lockedRelease)
			m.lock(t, model.MergeAlbum, "")
			m.specs[0].mbRelease, m.specs[0].artist, m.specs[0].content = otherRelease, "Guest", m.specs[0].content+"x"
			putTrack(t, m.st, m.lib.ID, m.specs[0])
			for _, i := range order {
				m.specs[i].path = "/lib/One renamed/" + m.specs[i].title + ".flac"
				putTrack(t, m.st, m.lib.ID, m.specs[i])
			}
			wantOneAlbum(t, m.st, m.album, m.pids, 1, 1)
			m.read(t, func(*trackSpec) {})
			wantOneAlbum(t, m.st, m.album, m.pids, 1, 1)
		})
	}
}

// TestAnAlbumInALockedGroupFollowsItsFolder: the id of an album's release group is set and locked, and
// its files name another group, or one does, from before or since. The folder is renamed by hand.
// The album goes along whole and stays in the group.
func TestAnAlbumInALockedGroupFollowsItsFolder(t *testing.T) {
	t.Parallel()
	for _, naming := range []string{"all before", "all since", "one since"} {
		for _, order := range [][]int{{0, 1}, {1, 0}} {
			t.Run(fmt.Sprintf("%s, %v", naming, order), func(t *testing.T) {
				t.Parallel()
				var ids func(*trackSpec)
				if naming == "all before" {
					ids = func(s *trackSpec) { s.mbReleaseGroup = otherGroup }
				}
				m := newLockedAlbum(t, ids)
				m.lock(t, model.MergeReleaseGroup, lockedGroup)
				for i := range m.specs {
					if naming == "all since" || naming == "one since" && i == 0 {
						m.specs[i].mbReleaseGroup, m.specs[i].content = otherGroup, m.specs[i].content+"x"
						putTrack(t, m.st, m.lib.ID, m.specs[i])
					}
				}
				for _, i := range order {
					m.specs[i].path = "/lib/One renamed/" + m.specs[i].title + ".flac"
					putTrack(t, m.st, m.lib.ID, m.specs[i])
				}
				for range 2 {
					wantOneAlbum(t, m.st, m.album, m.pids, 1, 1)
					if got := scalarStr(t, m.st, "SELECT mbid FROM release_group"); got != lockedGroup {
						t.Errorf("the group has the id %q", got)
					}
					m.read(t, func(*trackSpec) {})
				}
			})
		}
	}
}

// TestASongLockedToAnotherTitleStaysOffTheRelease: two songs are given an album of their own in the
// catalog alone, which locks it, and their files are given a release. One of them gets its file's
// title back and goes to the release. The other stays on the album it was given.
func TestASongLockedToAnotherTitleStaysOffTheRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newLockedAlbum(t, nil)
	edit := func(i int, album string, lock model.LockChange) {
		t.Helper()
		if err := m.st.EditItemFields(ctx, m.pids[i], map[string]string{"album": album}, userAttr, lock.By(nil), model.ForceAll); err != nil {
			t.Fatal(err)
		}
	}
	edit(0, "Two", model.LockOn)
	edit(1, "Two", model.LockOn)
	two := albumPIDByItem(t, m.st, m.pids[0])
	m.read(t, func(s *trackSpec) { s.mbRelease = otherRelease })
	edit(1, "Two", model.LockOff)
	for range 2 {
		m.read(t, func(*trackSpec) {})
		if got := albumPIDByItem(t, m.st, m.pids[0]); got != two {
			t.Errorf("the song locked to Two is on %s, want %s", got, two)
		}
		if got := scalarStr(t, m.st, "SELECT title FROM album WHERE match_key = ?", "mbid:"+otherRelease); got != "One" {
			t.Errorf("the release's album is called %q, want One", got)
		}
	}
	assertVerifyClean(t, m.st)
}

// TestAnAlbumLockedAsNoneKeepsItsSongsFromAMergedRelease: an album locked as no release had a song
// merged into it whose file names one. Another program gives the album's own songs that release.
// They stay.
func TestAnAlbumLockedAsNoneKeepsItsSongsFromAMergedRelease(t *testing.T) {
	t.Parallel()
	m := newLockedAlbum(t, nil)
	bonus := xTrack("Beta", "Bonus", "3")
	bonus.mbRelease, bonus.preserveLocks = otherRelease, true
	merged := putTrack(t, m.st, m.lib.ID, bonus).ItemPID
	m.lock(t, model.MergeAlbum, lockedRelease)
	if _, err := m.st.MergeEntity(context.Background(), model.MergeAlbum, m.album, albumPIDByItem(t, m.st, merged)); err != nil {
		t.Fatal(err)
	}
	m.lock(t, model.MergeAlbum, "")
	for range 2 {
		m.read(t, func(s *trackSpec) { s.mbRelease = otherRelease })
		bonus.content += "x"
		putTrack(t, m.st, m.lib.ID, bonus)
		wantOneAlbum(t, m.st, m.album, append(slices.Clone(m.pids), merged), 1, 2) // the merged song's group stays, empty
		if got := scalarStr(t, m.st, "SELECT COALESCE(mbid, '') FROM album"); got != "" {
			t.Errorf("the album has the id %q, want none as it is locked", got)
		}
	}
}

// TestASongMovedFromALockedGroupIntoAnotherFolder: two folders hold an album each of one artist and
// title, and the release group of the first is locked. A song of it is moved to the second by hand,
// with its tags as they were. It is on the album there, in whichever group that is.
func TestASongMovedFromALockedGroupIntoAnotherFolder(t *testing.T) {
	t.Parallel()
	for _, group := range []string{"", otherGroup} {
		t.Run("naming the group "+group, func(t *testing.T) {
			t.Parallel()
			m := newLockedAlbum(t, nil)
			m.lock(t, model.MergeReleaseGroup, lockedGroup)
			m.read(t, func(s *trackSpec) { s.mbReleaseGroup = group })
			other := m.specs[0]
			other.path, other.essence, other.content, other.title = "/lib/Two/7.flac", "e7", "c7", "Song 7"
			want := albumPIDByItem(t, m.st, putTrack(t, m.st, m.lib.ID, other).ItemPID)
			if want == m.album {
				t.Fatal("the two folders hold one album")
			}
			m.specs[1].path = "/lib/Two/8.flac"
			for range 2 {
				putTrack(t, m.st, m.lib.ID, m.specs[1])
				if got := albumPIDByItem(t, m.st, m.pids[1]); got != want {
					t.Errorf("the song is on %s, want %s", got, want)
				}
				if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM album"); n != 2 {
					t.Errorf("albums = %d, want the two", n)
				}
				m.specs[1].content += "x"
			}
			assertVerifyClean(t, m.st)
		})
	}
}

// TestAnUnfoldTakesSongsOffALockedAlbum: an album is merged by mistake into one whose id is locked.
// Once the fold is forgotten nothing but the lock would hold its songs there, and they go back,
// whether their files name a release or none. The locked album's own stay, retitled or not.
func TestAnUnfoldTakesSongsOffALockedAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, locked := range []string{lockedRelease, ""} {
		for _, release := range []string{"", otherRelease} {
			t.Run(fmt.Sprintf("locked to %q, naming %q", locked, release), func(t *testing.T) {
				t.Parallel()
				m := newLockedAlbum(t, nil)
				m.lock(t, model.MergeAlbum, lockedRelease)
				if locked == "" {
					m.lock(t, model.MergeAlbum, "")
				}
				m.specs[1].album, m.specs[1].mbRelease, m.specs[1].content = "One (Deluxe)", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f07", "retitled"
				putTrack(t, m.st, m.lib.ID, m.specs[1])
				two := xTrack("Beta", "Two", "3")
				two.preserveLocks, two.mbRelease = true, release
				pid := putTrack(t, m.st, m.lib.ID, two).ItemPID
				rep, err := m.st.MergeEntity(ctx, model.MergeAlbum, m.album, albumPIDByItem(t, m.st, pid))
				if err != nil {
					t.Fatal(err)
				}
				two.content += "a"
				putTrack(t, m.st, m.lib.ID, two)
				if got := albumPIDByItem(t, m.st, pid); got != m.album {
					t.Fatalf("the merged song is on %s, want %s", got, m.album)
				}
				if err := m.st.UnfoldEntity(ctx, model.MergeAlbum, rep.Folds...); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					two.content += "b"
					putTrack(t, m.st, m.lib.ID, two)
					m.read(t, func(*trackSpec) {})
					if got := albumPIDByItem(t, m.st, pid); got == m.album {
						t.Error("the merged song is on the locked album still")
					}
					if got, err := owedKeysOf(ctx, m.st, model.PID(scalarStr(t, m.st, "SELECT pid FROM file WHERE display_path = ?", two.path))); err != nil || len(got) != 0 {
						t.Errorf("the merged song's file owes %v (err %v), want nothing", got, err)
					}
					for i, own := range m.pids {
						if got := albumPIDByItem(t, m.st, own); got != m.album {
							t.Errorf("song %d of the locked album is on %s, want %s", i+1, got, m.album)
						}
					}
				}
				assertVerifyClean(t, m.st)
			})
		}
	}
}

// TestAnAlbumLockedAsNoneTakesNoID: an album is locked as no release, or its release group as none.
// An album with an id comes to it, by a merge or by its files given the locked one's names in its
// folder. It has no id still, its lock is as it was, and its own files owe nothing.
func TestAnAlbumLockedAsNoneTakesNoID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, et := range []model.MergeEntity{model.MergeAlbum, model.MergeReleaseGroup} {
		for _, how := range []string{"merged", "retagged"} {
			t.Run(string(et)+", "+how, func(t *testing.T) {
				t.Parallel()
				m := newLockedAlbum(t, nil)
				m.lock(t, et, lockedRelease)
				m.lock(t, et, "")
				other := xTrack("Zed", "Other", "7")
				other.preserveLocks, other.mbRelease, other.mbReleaseGroup = true, otherRelease, otherGroup
				pid := putTrack(t, m.st, m.lib.ID, other).ItemPID
				from := albumPIDByItem(t, m.st, pid)
				if how == "merged" {
					of := func(album model.PID) model.PID {
						if et == model.MergeAlbum {
							return album
						}
						return model.PID(scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
					}
					if _, err := m.st.MergeEntity(ctx, et, of(m.album), of(from)); err != nil {
						t.Fatal(err)
					}
				} else {
					for et, id := range map[model.MergeEntity]string{model.MergeAlbum: otherRelease, model.MergeReleaseGroup: otherGroup} {
						pid := from
						if et == model.MergeReleaseGroup {
							pid = model.PID(scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(from)))
						}
						if _, err := m.st.EditEntityFields(ctx, et, pid, map[string]string{"mbid": id}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
							t.Fatal(err)
						}
					}
					other.artist, other.album, other.path, other.mbRelease, other.mbReleaseGroup = "Alfa", "One", "/lib/One/7.flac", "", ""
					other.content += "a"
					putTrack(t, m.st, m.lib.ID, other)
				}
				for _, when := range []string{how, "read again"} {
					if got := scalarStr(t, m.st, `SELECT COALESCE(e.mbid, '') || ' ' || c.source || ' ' || c.locked || ' ' || COALESCE(c.value, 'NULL')
						FROM `+string(et)+` e JOIN entity_curation c ON c.entity_type = ? AND c.entity_id = e.id AND c.field = 'mbid' WHERE c.locked = 1`, string(et)); got != " user 1 " {
						t.Errorf("%s: the id, and its lock, are %q, want none, locked by the user", when, got)
					}
					for i, file := range m.files {
						if got, err := owedKeysOf(ctx, m.st, file); err != nil || slices.Contains(got, string(et)+".mbid") {
							t.Errorf("%s: file %d owes %v (err %v), want no id of the locked one", when, i+1, got, err)
						}
					}
					m.read(t, func(*trackSpec) {})
				}
				assertVerifyClean(t, m.st)
			})
		}
	}
}

// TestADetachRefusedOnALockedAlbumSaysWhatTakesItOff: an album found by the names of its songs holds
// a locked id, and one of them is detached. Neither another album title in its file nor another
// folder takes the song off, so the refusal names the edit that does.
func TestADetachRefusedOnALockedAlbumSaysWhatTakesItOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, locked := range []bool{true, false} {
		t.Run(fmt.Sprintf("locked %v", locked), func(t *testing.T) {
			t.Parallel()
			m := newLockedAlbum(t, nil)
			if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": lockedRelease}, userAttr, model.LockOf(locked).By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
			_, err := m.st.DetachItemFromMBIDAlbum(ctx, m.pids[1], false)
			if waxerr.ReasonOf(err) != model.ReasonDetachOwnTags || strings.Contains(err.Error(), "edit the item's album") != locked || strings.Contains(err.Error(), "retag its file") == locked {
				t.Fatalf("the detach = %v", err)
			}
			if locked {
				if err := m.st.EditItemFields(ctx, m.pids[1], map[string]string{"album": "Two"}, userAttr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
					t.Fatal(err)
				}
			} else {
				m.specs[1].album, m.specs[1].content = "Two", "retagged"
				putTrack(t, m.st, m.lib.ID, m.specs[1])
			}
			if got := albumPIDByItem(t, m.st, m.pids[1]); got == m.album {
				t.Error("the song is on the album still")
			}
		})
	}
}

// TestAnUnfoldLeavesASongAnotherFoldHolds: a song merged into a locked album is held there by its
// names and by the release its file names. Forgetting the one leaves it, and the other takes it off.
func TestAnUnfoldLeavesASongAnotherFoldHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newLockedAlbum(t, nil)
	m.lock(t, model.MergeAlbum, lockedRelease)
	two := xTrack("Beta", "Two", "3")
	two.preserveLocks = true
	pid := putTrack(t, m.st, m.lib.ID, two).ItemPID
	from := albumPIDByItem(t, m.st, pid)
	if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, from, map[string]string{"mbid": otherRelease}, model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	two.mbRelease, two.content = otherRelease, "matched"
	putTrack(t, m.st, m.lib.ID, two)
	rep, err := m.st.MergeEntity(ctx, model.MergeAlbum, m.album, from)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Folds) != 2 {
		t.Fatalf("the merge folded %q, want the names and the release", rep.Folds)
	}
	for i, key := range rep.Folds {
		if err := m.st.UnfoldEntity(ctx, model.MergeAlbum, key); err != nil {
			t.Fatal(err)
		}
		if got := albumPIDByItem(t, m.st, pid); (got == m.album) != (i == 0) {
			t.Errorf("with %q forgotten the song is on %s; the locked album is %s", rep.Folds[:i+1], got, m.album)
		}
	}
	assertVerifyClean(t, m.st)
}

// TestALockedAlbumsSongsAreFoundByTheirNamesStill: a song was merged into an album locked as no
// release, and another program gives its file a release and another title. The file owes the strip
// of the one. Reading it again leaves the fold of the other, and once the album is unlocked and the
// release gone from the file the song is found by that.
func TestALockedAlbumsSongsAreFoundByTheirNamesStill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newLockedAlbum(t, nil)
	bonus := xTrack("Beta", "Bonus", "3")
	bonus.preserveLocks = true
	pid := putTrack(t, m.st, m.lib.ID, bonus).ItemPID
	if _, err := m.st.MergeEntity(ctx, model.MergeAlbum, m.album, albumPIDByItem(t, m.st, pid)); err != nil {
		t.Fatal(err)
	}
	m.lock(t, model.MergeAlbum, lockedRelease)
	m.lock(t, model.MergeAlbum, "")
	read := func(release, title string) {
		t.Helper()
		bonus.mbRelease, bonus.album, bonus.content = release, title, bonus.content+"a"
		putTrack(t, m.st, m.lib.ID, bonus)
	}
	folds := func() string {
		return scalarStr(t, m.st, "SELECT COALESCE(GROUP_CONCAT(key), '') FROM (SELECT key FROM entity_fold WHERE entity_type = 'album' ORDER BY key)")
	}
	read(otherRelease, "Bonus Tracks")
	was := folds()
	read(otherRelease, "Bonus Tracks")
	if got := folds(); got != was {
		t.Errorf("the album's folds are %q, want %q", got, was)
	}
	if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": ""}, userAttr, model.LockOff.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	read("", "Bonus Tracks")
	wantOneAlbum(t, m.st, m.album, append(slices.Clone(m.pids), pid), 1, 2)
	assertVerifyClean(t, m.st)
}

// TestAClearedLockedGroupKeepsItsSongs: a compilation with no album artist is one album by the group
// its files name, whose id is locked. Another program takes the ids off the files, and the lock holds
// the songs. The id is then cleared. The songs are found by their names from then on, in one folder
// or one for each artist. One of another album title in their folder, which the id alone had there,
// goes by its tags.
func TestAClearedLockedGroupKeepsItsSongs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, spread := range []bool{false, true} {
		t.Run(fmt.Sprintf("a folder each %v", spread), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var specs []trackSpec
			var pids []model.PID
			for i, artist := range []string{"Alfa", "Beta", "Gamma"} {
				s := xTrack(artist, "Hits", fmt.Sprint(i+1))
				s.path, s.mbReleaseGroup, s.preserveLocks = "/lib/Hits/"+s.title+".flac", lockedGroup, true
				specs, pids = append(specs, s), append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			if spread {
				for i, artist := range []string{"Alfa", "Beta", "Gamma"} {
					to := "/lib/" + artist + "/Hits/" + specs[i].title + ".flac"
					organizeMove(t, st, specs[i].path, to)
					specs[i].path = to
				}
			}
			stray := xTrack("Delta", "Hits", "9")
			stray.path, stray.mbReleaseGroup, stray.preserveLocks = "/lib/Hits/stray.flac", lockedGroup, true
			var strays []model.PID
			if !spread {
				strays = append(strays, putTrack(t, st, lib.ID, stray).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			group := model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
			edit := func(id string) {
				t.Helper()
				if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": id}, userAttr, model.LockOn.By(nil), model.ForceAll); err != nil {
					t.Fatal(err)
				}
			}
			read := func() {
				t.Helper()
				for i := range specs {
					specs[i].mbReleaseGroup, specs[i].content = "", specs[i].content+"a"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			edit(lockedGroup)
			read()
			stray.album, stray.mbReleaseGroup = "Other", ""
			for range strays {
				stray.content += "a"
				putTrack(t, st, lib.ID, stray)
			}
			wantOneAlbum(t, st, album, append(slices.Clone(pids), strays...), 1, 1)
			edit("")
			if got := scalarStr(t, st, "SELECT COALESCE(GROUP_CONCAT(key), '') FROM entity_fold WHERE entity_type = 'album' AND key LIKE '%mbid:%'"); got != "" {
				t.Errorf("the album answers to %q still, keys made of the id it gave up", got)
			}
			for range 2 {
				read()
				for _, pid := range strays {
					stray.content += "a"
					putTrack(t, st, lib.ID, stray)
					if got := albumPIDByItem(t, st, pid); got == album {
						t.Error("the song of another title is on the album still")
					}
				}
				wantOneAlbum(t, st, album, pids, 1+len(strays), 1+len(strays))
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAnOrganizedSongOfALockedGroupKeepsItsFold: the files of an album named its release group, whose
// id was corrected and locked, and name none since another program took the ids off. One is organized
// into another folder, where the album answers for it by a fold of the group. The other file is given
// the locked id. The fold stays: it stands for what the lock has the first file read as.
func TestAnOrganizedSongOfALockedGroupKeepsItsFold(t *testing.T) {
	t.Parallel()
	m := newLockedAlbum(t, func(s *trackSpec) { s.mbReleaseGroup = otherGroup })
	m.lock(t, model.MergeReleaseGroup, lockedGroup)
	m.read(t, func(s *trackSpec) { s.mbReleaseGroup = "" })
	organizeMove(t, m.st, m.specs[1].path, "/lib/Elsewhere/One/2.flac")
	m.specs[1].path = "/lib/Elsewhere/One/2.flac"
	folds := func() string {
		return scalarStr(t, m.st, "SELECT COALESCE(GROUP_CONCAT(key, ' ; '), '') FROM (SELECT key FROM entity_fold WHERE entity_type = 'album' ORDER BY key)")
	}
	was := folds()
	if !strings.Contains(was, "elsewhere") {
		t.Fatalf("the album's folds are %q, want one of the folder the song went to", was)
	}
	m.specs[0].mbReleaseGroup, m.specs[0].content = lockedGroup, "written"
	putTrack(t, m.st, m.lib.ID, m.specs[0])
	for range 2 {
		if got := folds(); got != was {
			t.Errorf("the album's folds are %q, want %q", got, was)
		}
		for i, pid := range m.pids {
			if got := albumPIDByItem(t, m.st, pid); got != m.album {
				t.Errorf("song %d is on %s, want %s", i+1, got, m.album)
			}
		}
		m.specs[1].content += "a"
		putTrack(t, m.st, m.lib.ID, m.specs[1])
	}
	assertVerifyClean(t, m.st)
}
