package sqlite

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// mergedAlbum is a catalog whose album One, two songs by Alfa in one folder, has One Bonus, a
// song in another, merged into it.
type mergedAlbum struct {
	st    *Store
	lib   *model.Library
	specs []trackSpec
	pids  []model.PID
	album model.PID
}

// releaseIDs says what names a MusicBrainz release in a merged album: nothing, the album alone,
// as a match leaves it, the files of its own songs, the file merged into it, or both under ids
// of their own. Two that were matched once they were read have those in their files too. In the
// last three a file names a release group and no release: the one merged into it, beside its
// own that name nothing or a release, or all of them.
var releaseIDs = []string{"no ids", "an id on the album", "ids in its files", "an id in the bonus", "ids in all", "both matched",
	"a group in the bonus", "ids in its files, a group in the bonus", "groups in all"}

func newMergedAlbum(t *testing.T, ids string, place func(s *trackSpec)) *mergedAlbum {
	t.Helper()
	ctx := context.Background()
	const own, bonus = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	match := model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}
	m := &mergedAlbum{}
	m.st, m.lib = entityFixture(t)
	m.specs = []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One Bonus", "3")}
	if strings.HasPrefix(ids, "ids in") {
		m.specs[0].mbRelease, m.specs[1].mbRelease = own, own
	}
	if ids == "an id in the bonus" || ids == "ids in all" {
		m.specs[2].mbRelease = bonus
	}
	if ids == "groups in all" {
		m.specs[0].mbReleaseGroup, m.specs[1].mbReleaseGroup = own, own
	}
	if strings.HasSuffix(ids, "a group in the bonus") || ids == "groups in all" {
		m.specs[2].mbReleaseGroup = bonus
	}
	for i := range m.specs {
		place(&m.specs[i])
		m.pids = append(m.pids, putTrack(t, m.st, m.lib.ID, m.specs[i]).ItemPID)
	}
	if ids == "both matched" {
		for i, id := range []string{own, own, bonus} {
			if i != 1 {
				if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, albumPIDByItem(t, m.st, m.pids[i]), map[string]string{"mbid": id}, match, model.LockUnchanged, false); err != nil {
					t.Fatal(err)
				}
			}
			m.specs[i].mbRelease = id
			m.specs[i].content += "a"
			putTrack(t, m.st, m.lib.ID, m.specs[i])
		}
	}
	m.album = albumPIDByItem(t, m.st, m.pids[0])
	if _, err := m.st.MergeEntity(ctx, model.MergeAlbum, m.album, albumPIDByItem(t, m.st, m.pids[2])); err != nil {
		t.Fatal(err)
	}
	if ids == "an id on the album" {
		if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": own}, match, model.LockUnchanged, false); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// trash puts the file of song i in the trash.
func (m *mergedAlbum) trash(t *testing.T, i int) {
	t.Helper()
	trashFile(t, m.st, model.PID(scalarStr(t, m.st, "SELECT pid FROM file WHERE display_path = ?", m.specs[i].path)))
}

// want checks that the three songs are on the album, once as they stand, once each is read
// again as retagged leaves its tags, and that a song added beside each joins them.
func (m *mergedAlbum) want(t *testing.T, step string, retagged func(s *trackSpec)) {
	t.Helper()
	on := func(when string) {
		t.Helper()
		for i, pid := range m.pids {
			if got := albumPIDByItem(t, m.st, pid); got != m.album {
				t.Errorf("%s, %s: song %d is on %s, want %s", step, when, i+1, got, m.album)
			}
		}
	}
	on("as it left them")
	for i := range m.specs {
		s := &m.specs[i]
		retagged(s)
		s.content += "b"
		putTrack(t, m.st, m.lib.ID, *s)
	}
	on("read again")
	for _, i := range []int{0, 2} {
		beside := m.specs[i]
		beside.path, beside.essence, beside.content = beside.path+".new.flac", beside.essence+"new", beside.content+"new"
		if got := albumPIDByItem(t, m.st, putTrack(t, m.st, m.lib.ID, beside).ItemPID); got != m.album {
			t.Errorf("%s: a song added beside song %d is on %s, want %s", step, i+1, got, m.album)
		}
	}
	if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("%s: albums = %d, want one", step, n)
	}
	wantSearchInStep(t, m.st)
	assertVerifyClean(t, m.st)
}

// TestAMergedAlbumFollowsARename: an album another was merged into is one album under any new
// name of its artist or its own, whether an edit of all its songs gives it or a rename does,
// and its group goes along.
func TestAMergedAlbumFollowsARename(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	artist := func(s *trackSpec) { s.artist = "Alpha" }
	title := func(s *trackSpec) { s.album = "Uno" }
	for _, c := range []struct {
		name     string
		do       func(m *mergedAlbum) error
		retagged func(s *trackSpec)
	}{
		{"the artist edited on every song", func(m *mergedAlbum) error {
			_, err := m.st.EditManyFields(ctx, m.pids, map[string]string{"artist": "Alpha"}, userAttr, model.LockUnchanged, false, false)
			return err
		}, artist},
		{"the artist renamed", func(m *mergedAlbum) error {
			_, err := m.st.RenameEntity(ctx, model.MergeArtist, entityPID(t, m.st, "artist", "Alfa"), map[string]string{"name": "Alpha"}, userAttr, model.LockUnchanged, false)
			return err
		}, artist},
		{"the artist renamed and locked", func(m *mergedAlbum) error {
			_, err := m.st.RenameEntity(ctx, model.MergeArtist, entityPID(t, m.st, "artist", "Alfa"), map[string]string{"name": "Alpha"}, userAttr, model.LockOn, false)
			return err
		}, artist},
		{"the title edited on every song", func(m *mergedAlbum) error {
			_, err := m.st.EditManyFields(ctx, m.pids, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false, false)
			return err
		}, title},
		{"the album renamed", func(m *mergedAlbum) error {
			_, err := m.st.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false)
			return err
		}, title},
		{"the group renamed", func(m *mergedAlbum) error {
			group := scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(m.album))
			_, err := m.st.RenameEntity(ctx, model.MergeReleaseGroup, model.PID(group), map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false)
			return err
		}, title},
	} {
		for i, ids := range releaseIDs {
			if i > 0 && c.name != "the album renamed" && (c.name != "the artist renamed" || ids != "ids in its files") {
				continue // the ids make no other difference between the ways to rename
			}
			t.Run(c.name+", "+ids, func(t *testing.T) {
				t.Parallel()
				m := newMergedAlbum(t, ids, func(*trackSpec) {})
				group := scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id")
				if err := c.do(m); err != nil {
					t.Fatal(err)
				}
				if got := scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id"); got != group {
					t.Errorf("the album's group = %s, want %s", got, group)
				}
				m.want(t, c.name, c.retagged)
			})
		}
	}
}

// TestAMergedAlbumFollowsItsFiles: an organize that gives the album's own songs and the ones
// merged into it folders by their titles leaves one album, in whatever order it moves them, and
// leaves the folders they came from free. So does a folder renamed by hand and scanned.
func TestAMergedAlbumFollowsItsFiles(t *testing.T) {
	t.Parallel()
	for _, ids := range releaseIDs {
		for _, byHand := range []bool{false, true} {
			for _, bonusFirst := range []bool{false, true} {
				for _, together := range []bool{false, true} {
					if ids != "no ids" && bonusFirst != together {
						continue
					}
					name := map[bool]string{false: "organized", true: "by hand"}[byHand] +
						map[bool]string{false: ", the bonus last", true: ", the bonus first"}[bonusFirst] +
						map[bool]string{false: "", true: ", out of one folder"}[together] + ", " + ids
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						m := newMergedAlbum(t, ids, func(s *trackSpec) {
							if together {
								s.path = "/lib/in/" + s.title + ".flac"
							}
						})
						order, left := []int{0, 1, 2}, []string{m.specs[0].path, m.specs[2].path}
						if bonusFirst {
							slices.Reverse(order)
						}
						for _, i := range order {
							s := &m.specs[i]
							from := s.path
							if byHand {
								s.path = strings.Replace(from, "/lib/", "/lib/new ", 1)
								putTrack(t, m.st, m.lib.ID, *s)
								continue
							}
							s.path = "/lib/Sorted/" + s.album + "/" + s.title + ".flac"
							organizeMove(t, m.st, from, s.path)
						}
						if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM entity_fold WHERE key LIKE 'al:%'"); n > 1 || n == 0 && m.specs[2].mbRelease == "" {
							t.Errorf("folds of a folder = %d, want the bonus folder's alone", n)
						}
						if got := scalarStr(t, m.st, "SELECT match_key FROM album"); strings.HasPrefix(got, "al:rg:") && identity.KeyTitle(got) != "one" {
							t.Errorf("the album is keyed on %q, want its own title", got)
						}
						m.want(t, name, func(*trackSpec) {})
						for i, path := range left {
							s := m.specs[2*i]
							s.path, s.essence, s.content, s.mbRelease = path, s.essence+"other", s.content+"other", ""
							if got := albumPIDByItem(t, m.st, putTrack(t, m.st, m.lib.ID, s).ItemPID); got == m.album {
								t.Errorf("a song put where song %d was joined the album, which has left the folder", 2*i+1)
							}
						}
					})
				}
			}
		}
	}
}

// TestAMergedSongStaysUnderItsTitle: a song merged into an album is given another artist, or the
// album's own title, edited or retagged on disk. Neither is a reason to leave the album. Another
// title is one, for a song no release id ties to it.
func TestAMergedSongStaysUnderItsTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, ids string
		edits     map[string]string
		leaves    bool
	}{
		{"the album's title", "no ids", map[string]string{"album": "One"}, false},
		{"the album's title", "an id on the album", map[string]string{"album": "One"}, false},
		{"the album's title", "ids in its files", map[string]string{"album": "One"}, false},
		{"another artist", "no ids", map[string]string{"artist": "Beta"}, false},
		{"another artist", "ids in its files", map[string]string{"artist": "Beta"}, false},
		{"the album's title and another artist", "ids in its files", map[string]string{"album": "One", "artist": "Beta"}, false},
		{"another title", "no ids", map[string]string{"album": "Two"}, true},
		{"another title", "an id on the album", map[string]string{"album": "Two"}, true},
	} {
		for _, how := range []string{"edited", "retagged", "edited in the trash"} {
			t.Run(c.name+", "+c.ids+", "+how, func(t *testing.T) {
				t.Parallel()
				m := newMergedAlbum(t, c.ids, func(*trackSpec) {})
				retagged := func(s *trackSpec) {
					if s.title == m.specs[2].title {
						s.album, s.artist = cmp.Or(c.edits["album"], s.album), cmp.Or(c.edits["artist"], s.artist)
					}
				}
				if how == "edited in the trash" {
					m.trash(t, 2)
				}
				if how != "retagged" {
					if err := m.st.EditItemFields(ctx, m.pids[2], c.edits, userAttr, model.LockUnchanged, false); err != nil {
						t.Fatal(err)
					}
				}
				if !c.leaves {
					m.want(t, c.name, retagged)
					return
				}
				for range 2 {
					if got := albumPIDByItem(t, m.st, m.pids[2]); how != "retagged" && got == m.album {
						t.Errorf("the song stays on an album of another title")
					}
					how = "edited"
					retagged(&m.specs[2])
					m.specs[2].content += "b"
					putTrack(t, m.st, m.lib.ID, m.specs[2])
				}
			})
		}
	}
}

// TestAMergedSongGoesToTheAlbumThatHasItsNames: a merged song comes to the names and folder of
// another album, by an edit of its artist or by an organize, and is that one's from then on.
func TestAMergedSongGoesToTheAlbumThatHasItsNames(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, ids string
		organized bool
	}{
		{"edited", "no ids", false},
		{"organized", "no ids", true},
		{"organized from an album with a release id", "ids in its files", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, c.ids, func(*trackSpec) {})
			bonus := &m.specs[2]
			other := xTrack("Beta", "One Bonus", "9")
			if c.organized {
				other = xTrack("Alfa", "One Bonus", "9")
				other.path = "/lib/Sorted/9.flac"
			}
			want := albumPIDByItem(t, m.st, putTrack(t, m.st, m.lib.ID, other).ItemPID)
			seq := latestSeq(t, m.st)
			if c.organized {
				organizeMove(t, m.st, bonus.path, "/lib/Sorted/3.flac")
				bonus.path = "/lib/Sorted/3.flac"
			} else {
				if err := m.st.EditItemFields(context.Background(), m.pids[2], map[string]string{"artist": "Beta"}, userAttr, model.LockUnchanged, false); err != nil {
					t.Fatal(err)
				}
				bonus.artist = "Beta"
			}
			if n := updatesSince(t, m.st, seq, "item")[m.pids[2]]; n == 0 {
				t.Error("the song changed album and the change log does not say so")
			}
			for _, when := range []string{"at once", "read again"} {
				if got := albumPIDByItem(t, m.st, m.pids[2]); got != want {
					t.Errorf("%s: the song is on %s, want %s", when, got, want)
				}
				bonus.content += "b"
				putTrack(t, m.st, m.lib.ID, *bonus)
			}
			assertVerifyClean(t, m.st)
		})
	}
}

// TestAMergedAlbumsOwnSongsLeaveItOneByOne: a song the album was keyed by leaves it when it is
// retitled, or moved by hand without the rest, as one of any album does. The merged song stays.
// Retitled together they take the album along (TestAnAlbumRetitledElsewhereStaysWhole).
func TestAMergedAlbumsOwnSongsLeaveItOneByOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		leave  []int
		change func(s *trackSpec)
	}{
		{"one retitled", []int{0}, func(s *trackSpec) { s.album = "Three" }},
		{"one moved", []int{0}, func(s *trackSpec) { s.path = "/lib/apart/" + s.title + ".flac" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
			for _, i := range c.leave {
				s := m.specs[i]
				s.content += "b"
				c.change(&s)
				putTrack(t, m.st, m.lib.ID, s)
			}
			for i, pid := range m.pids {
				if stays := albumPIDByItem(t, m.st, pid) == m.album; stays == slices.Contains(c.leave, i) {
					t.Errorf("song %d on the album: %v, want %v", i+1, stays, !stays)
				}
			}
			assertVerifyClean(t, m.st)
		})
	}
}

// TestAnAlbumRenamedOutOfItsGroupKeepsItsArtist: an album renamed away from another of its release
// group gets a group of its own by the same artist, whatever release id a merge gave it.
func TestAnAlbumRenamedOutOfItsGroupKeepsItsArtist(t *testing.T) {
	t.Parallel()
	m := newMergedAlbum(t, "an id in the bonus", func(s *trackSpec) {
		if s.album == "One Bonus" {
			s.artist = "Beta"
		}
	})
	other := xTrack("Alfa", "One", "9")
	other.path = "/lib/elsewhere/9.flac"
	putTrack(t, m.st, m.lib.ID, other)
	if _, err := m.st.RenameEntity(context.Background(), model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, m.st, `SELECT rg.title || ' by ' || COALESCE(a.name, 'nobody') FROM album al JOIN release_group rg ON rg.id = al.release_group_id
		LEFT JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(m.album)); got != "Uno by Alfa" {
		t.Errorf("the renamed album's group is %s, want Uno by Alfa", got)
	}
	assertVerifyClean(t, m.st)
}

// TestAMergedRipFollowsItsFile: two rips merged into one album are moved by hand, and then one's
// sheet corrected. Its tracks stay, and nothing goes on answering for the folders they left.
func TestAMergedRipFollowsItsFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	rip := func(folder, disc, title string) model.PID {
		t.Helper()
		in := vtrackSpecInput(lib.ID, "/lib/"+folder+"/"+disc+"/album.flac", "e"+disc, "c"+disc, 3000, [][2]int64{{0, 75}, {75, 0}})
		for i := range in.Tracks {
			in.Tracks[i].Track.Artist, in.Tracks[i].Track.Album = "Alfa", "Live "+disc
			in.Tracks[i].Item.Title = title + strconv.Itoa(i+1)
		}
		if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
			t.Fatal(err)
		}
		return ripTrackPIDs(t, st, "/lib/"+folder+"/"+disc+"/album.flac")[0]
	}
	first, second := rip("in", "one", "Song "), rip("in", "two", "Song ")
	album := albumPIDByItem(t, st, first)
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, second)); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Song ", "Songs "} {
		for _, disc := range []string{"two", "one"} {
			if got := albumPIDByItem(t, st, rip("moved", disc, title)); got != album {
				t.Errorf("disc %s, %q: on album %s, want %s", disc, title, got, album)
			}
		}
	}
	if n := scalarInt(t, st, "SELECT (SELECT COUNT(*) FROM album WHERE match_key LIKE '%lib in%') + (SELECT COUNT(*) FROM entity_fold WHERE key LIKE '%lib in%')"); n != 0 {
		t.Errorf("%d keys still name the folders the rips left", n)
	}
	assertVerifyClean(t, st)
}

// TestASongComesBackFromTheTrashToItsAlbum: while a song is in the trash its album is organized
// into another folder, renamed, or both. Restored to where it was, it is on its album again,
// under the name the album has now.
func TestASongComesBackFromTheTrashToItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name               string
		song               int // 0 is the album's own, 2 one merged into it
		organized, renamed bool
	}{
		{"organized", 0, true, false},
		{"renamed", 0, false, true},
		{"organized and renamed", 0, true, true},
		{"merged, organized", 2, true, false},
		{"merged, renamed", 2, false, true},
		{"merged, organized and renamed", 2, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
			m.trash(t, c.song)
			for i := range m.specs {
				if s := &m.specs[i]; c.organized && i != c.song {
					to := "/lib/Sorted/" + s.album + "/" + s.title + ".flac"
					organizeMove(t, m.st, s.path, to)
					s.path = to
				}
			}
			want := m.specs[c.song].album
			if c.renamed {
				want = "Uno"
				if _, err := m.st.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": want}, userAttr, model.LockUnchanged, false); err != nil {
					t.Fatal(err)
				}
			}
			if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM album"); n != 1 {
				t.Errorf("albums = %d while the song is in the trash, want one", n)
			}
			if err := m.st.EditItemFields(ctx, m.pids[c.song], map[string]string{"genre": "Filled"},
				model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			m.specs[c.song].genre = "Rock"
			in := trackSpecInput(m.lib.ID, m.specs[c.song])
			in.PreserveLocks = true
			res, err := m.st.PutScannedTrack(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			if got := albumPIDByItem(t, m.st, m.pids[c.song]); res.ItemPID != m.pids[c.song] || got != m.album {
				t.Errorf("restored as %s on album %s, want %s on %s", res.ItemPID, got, m.pids[c.song], m.album)
			}
			if got := scalarStr(t, m.st, "SELECT t.album || ', ' || t.genre FROM track t JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(m.pids[c.song])); got != want+", Rock" {
				t.Errorf("restored, the song's album and genre are %q, want %q and the file's Rock", got, want)
			}
			if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM album"); n != 1 {
				t.Errorf("albums = %d, want one", n)
			}
			assertVerifyClean(t, m.st)
		})
	}
}

// TestAMergedAlbumKeepsItsArtist: more songs by another artist are merged into an album. It stays
// by its own, read again or not, for as long as a song of it names them.
func TestAMergedAlbumKeepsItsArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Other", "2"), xTrack("Beta", "Other", "3")}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	by := func(when, want string) {
		t.Helper()
		if got := scalarStr(t, st, `SELECT a.name FROM album al JOIN release_group rg ON rg.id = al.release_group_id
			JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(album)); got != want {
			t.Errorf("%s: the album is by %s, want %s", when, got, want)
		}
	}
	by("merged", "Alfa")
	for i := range specs {
		specs[i].content += "b"
		putTrack(t, st, lib.ID, specs[i])
	}
	by("read again", "Alfa")
	trashFile(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[0].path)))
	by("its own song gone", "Beta")
	assertVerifyClean(t, st)
}

// TestAnIdentifiedAlbumOfMergedSongsAlone: the songs that brought an album its release id are
// gone, and those merged into it sit in two folders. It is renamed all the same, on its id.
func TestAnIdentifiedAlbumOfMergedSongsAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMergedAlbum(t, "ids in its files", func(*trackSpec) {})
	more := putTrack(t, m.st, m.lib.ID, xTrack("Alfa", "One Extra", "4")).ItemPID
	if _, err := m.st.MergeEntity(ctx, model.MergeAlbum, m.album, albumPIDByItem(t, m.st, more)); err != nil {
		t.Fatal(err)
	}
	m.trash(t, 0)
	m.trash(t, 1)
	key := scalarStr(t, m.st, "SELECT match_key FROM album WHERE pid = ?", string(m.album))
	if _, err := m.st.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, m.st, "SELECT title || ' ' || match_key FROM album WHERE pid = ?", string(m.album)); got != "Uno "+key {
		t.Errorf("the album is %q, want it renamed on its id", got)
	}
	for _, pid := range []model.PID{m.pids[2], more} {
		if got := albumPIDByItem(t, m.st, pid); got != m.album {
			t.Errorf("a merged song is on %s, want %s", got, m.album)
		}
	}
	assertVerifyClean(t, m.st)
}

// TestTwoReleasesOfOneTitleStayTwo: an album known by one release is given the names of another
// in its folder known by a second. They are two albums of that title.
func TestTwoReleasesOfOneTitleStayTwo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	st, lib := entityFixture(t)
	song := func(album, n, release string) model.PID {
		s := xTrack("Alfa", album, n)
		s.path, s.mbRelease = "/lib/in/"+n+".flac", release
		return albumPIDByItem(t, st, putTrack(t, st, lib.ID, s).ItemPID)
	}
	one, two := song("One", "1", x), song("Two", "2", "")
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, two, map[string]string{"mbid": y}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, one, map[string]string{"album": "Two"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE title = 'Two'"); n != 2 {
		t.Errorf("albums titled Two = %d, want each release's", n)
	}
	assertVerifyClean(t, st)
}

// TestAMergedSongStaysOnTheReleaseItsFileNames: a song merged into an album still names the
// release its own was matched to. It is organized into the folder of another album of its old
// title, and stays where the release has gone, there and once it is read there.
func TestAMergedSongStaysOnTheReleaseItsFileNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	st, lib := entityFixture(t)
	song, other := xTrack("Alfa", "One Bonus", "3"), xTrack("Alfa", "One Bonus", "9")
	other.path = "/lib/other/9.flac"
	album := albumPIDByItem(t, st, putTrack(t, st, lib.ID, xTrack("Alfa", "One", "1")).ItemPID)
	pid := putTrack(t, st, lib.ID, song).ItemPID
	putTrack(t, st, lib.ID, other)
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPIDByItem(t, st, pid), map[string]string{"mbid": release},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	song.mbRelease, song.content = release, song.content+"b"
	putTrack(t, st, lib.ID, song)
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pid)); err != nil {
		t.Fatal(err)
	}
	organizeMove(t, st, song.path, "/lib/other/3.flac")
	song.path = "/lib/other/3.flac"
	for _, when := range []string{"organized", "read there"} {
		if got := albumPIDByItem(t, st, pid); got != album {
			t.Errorf("%s: the song is on %s, want %s", when, got, album)
		}
		song.content += "b"
		putTrack(t, st, lib.ID, song)
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumOfAReleaseGroupAloneMerges: the files of an album name its release group and no
// release, as they do once a wrong release is cleared. It is merged into another, which is
// renamed and then organized. The songs stay together, read again or not.
func TestAnAlbumOfAReleaseGroupAloneMerges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	for _, named := range []string{"by the merged songs", "by its own", "by all"} {
		t.Run(named, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One Bonus", "3")}
			var pids []model.PID
			for i := range specs {
				if own := i < 2; named == "by all" || own == (named == "by its own") {
					specs[i].mbReleaseGroup = group
				}
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[2])); err != nil {
				t.Fatal(err)
			}
			together := func(when string) {
				t.Helper()
				for _, again := range []string{"", ", read again"} {
					for i, pid := range pids {
						if got := albumPIDByItem(t, st, pid); got != album {
							t.Errorf("%s%s: song %d is on %s, want %s", when, again, i+1, got, album)
						}
						specs[i].content += "b"
						putTrack(t, st, lib.ID, specs[i])
					}
				}
			}
			together("merged")
			if err := st.EditItemField(ctx, pids[2], "artist", "Beta", userAttr, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			specs[2].artist = "Beta"
			together("a merged song by another artist")
			if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			for i := range specs {
				specs[i].album = "Uno"
			}
			together("renamed")
			for i := range specs {
				to := fmt.Sprintf("/lib/new/%d.flac", i+1)
				organizeMove(t, st, specs[i].path, to)
				specs[i].path = to
			}
			together("organized")
			assertVerifyClean(t, st)
		})
	}
}

// TestARenameTakesASongItsReleaseGroupHolds: a match gave an album's release group its id and a
// song of it was then retagged under another title, which the group's id keeps on the album. A
// rename of the album takes that song along.
func TestARenameTakesASongItsReleaseGroupHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	rg := model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	specs[1].album = "One Bonus"
	read := func(when string) {
		t.Helper()
		for i := range specs {
			specs[i].mbReleaseGroup = group
			specs[i].content += "b"
			putTrack(t, st, lib.ID, specs[i])
		}
		for i, pid := range pids {
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Fatalf("%s: song %d is on %s, want %s", when, i+1, got, album)
			}
		}
	}
	read("retagged")
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	specs[0].album, specs[1].album = "Uno", "Uno"
	read("renamed")
	assertVerifyClean(t, st)
}

// TestAMergedSongsTitleIsNotTheAlbums: an album has two songs of another merged into it, whose
// title says nothing of it. They leave it its name when they are read again, though its own song
// is gone, and when that one is given another title elsewhere the album takes it.
func TestAMergedSongsTitleIsNotTheAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, ids := range []string{"no ids", "ids"} {
		t.Run(ids, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One Bonus", "2"), xTrack("Alfa", "One Bonus", "3")}
			if ids == "ids" {
				for i, id := range []string{"6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"} {
					specs[i].mbRelease = id
				}
			}
			var pids []model.PID
			for _, s := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
				t.Fatal(err)
			}
			title := func(when, want string) {
				t.Helper()
				if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != want {
					t.Errorf("%s: the album is titled %q, want %q", when, got, want)
				}
			}
			read := func(songs ...int) {
				for _, i := range songs {
					specs[i].content += "b"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			if ids == "ids" {
				specs[0].album = "Uno"
				read(0)
				title("its own song retitled", "Uno")
			}
			want := specs[0].album
			trashFile(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[0].path)))
			read(1, 2)
			title("its own song gone", want)
			assertVerifyClean(t, st)
		})
	}
}

// TestAMergedAlbumFollowsItsOwnArtist: an album has a song by another artist merged into it. Its
// artist is renamed, or its own songs are credited to another in one edit, one by one or on
// disk. It is the album it was, with the merged song on it, and that one's artist can be renamed
// as well.
func TestAMergedAlbumFollowsItsOwnArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	artist := func(t *testing.T, m *mergedAlbum, from, to string, lock model.LockChange) {
		t.Helper()
		if _, err := m.st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, m.st, "SELECT pid FROM artist WHERE name = ?", from)), map[string]string{"name": to}, userAttr, lock, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, how := range []string{"renamed", "renamed and locked", "one edit", "one by one", "on disk"} {
		for _, ids := range releaseIDs {
			t.Run(how+", "+ids, func(t *testing.T) {
				t.Parallel()
				m := newMergedAlbum(t, ids, func(s *trackSpec) {
					if s.album != "One" {
						s.artist = "Beta"
					}
				})
				lock := model.LockUnchanged
				switch how {
				case "renamed and locked":
					lock = model.LockOn
					fallthrough
				case "renamed":
					artist(t, m, "Alfa", "Alpha", lock)
				case "one edit":
					edits := []model.ItemFieldEdit{{ItemPID: m.pids[0], Fields: map[string]string{"artist": "Alpha"}}, {ItemPID: m.pids[1], Fields: map[string]string{"artist": "Alpha"}}}
					if _, err := m.st.EditItemsFields(ctx, edits, userAttr, lock, false, false); err != nil {
						t.Fatal(err)
					}
				case "one by one":
					for _, pid := range m.pids[:2] {
						if err := m.st.EditItemField(ctx, pid, "artist", "Alpha", userAttr, lock, false); err != nil {
							t.Fatal(err)
						}
					}
				}
				own := func(s *trackSpec) {
					if s.artist == "Alfa" {
						s.artist = "Alpha"
					}
				}
				m.want(t, how, own)
				artist(t, m, "Beta", "Gamma", lock)
				for i, pid := range m.pids {
					if got := albumPIDByItem(t, m.st, pid); got != m.album {
						t.Errorf("the merged song's artist renamed: song %d is on %s, want %s", i+1, got, m.album)
					}
				}
				if got := scalarStr(t, m.st, "SELECT title FROM album WHERE pid = ?", string(m.album)); got != "One" {
					t.Errorf("the album is titled %q, want One", got)
				}
			})
		}
	}
}

// TestAMergedAlbumJoinsAnother: an album with a song merged into it is organized, out of one
// folder, into that of another album of its title. They are one album, which answers for the
// folder they are in by both titles, each fold under its own, and for the one left by none.
func TestAMergedAlbumJoinsAnother(t *testing.T) {
	t.Parallel()
	for _, ids := range releaseIDs {
		for i, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {0, 2, 1}, {2, 0, 1}} {
			t.Run(fmt.Sprint(ids, " ", order), func(t *testing.T) {
				t.Parallel()
				m := newMergedAlbum(t, ids, func(s *trackSpec) { s.path = "/lib/in/" + s.title + ".flac" })
				if strings.HasPrefix(scalarStr(t, m.st, "SELECT match_key FROM album"), "al:mbid:") || strings.HasPrefix(scalarStr(t, m.st, "SELECT match_key FROM album"), "mbid:") {
					return // it answers to no title, so the other stays another
				}
				var beside model.PID
				for n := range []int{1, 5}[i%2] { // the album with more songs is the one that stands
					other := xTrack("Alfa", "One", strconv.Itoa(9+n))
					other.path = "/lib/new/" + other.title + ".flac"
					beside = putTrack(t, m.st, m.lib.ID, other).ItemPID
				}
				for _, i := range order {
					to := "/lib/new/" + m.specs[i].title + ".flac"
					organizeMove(t, m.st, m.specs[i].path, to)
					m.specs[i].path = to
				}
				album := albumPIDByItem(t, m.st, beside)
				for _, when := range []string{"organized", "read there"} {
					for i, pid := range m.pids {
						if got := albumPIDByItem(t, m.st, pid); got != album {
							t.Errorf("%s: song %d is on %s, want %s with the rest", when, i+1, got, album)
						}
						m.specs[i].content += "b"
						putTrack(t, m.st, m.lib.ID, m.specs[i])
					}
				}
				folds, err := m.st.EntityFolds(context.Background(), model.MergeAlbum, "", 10)
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range folds.Folds {
					if strings.HasPrefix(f.Key, "al:") && !strings.HasSuffix(f.Key, "lib new") {
						t.Errorf("a fold of the folder they left stays: %q", f.Key)
					}
					if title := identity.KeyTitle(f.Key); title != "" && title != identity.MatchKey(f.Name) {
						t.Errorf("the fold %q is named %q", f.Key, f.Name)
					}
				}
				assertVerifyClean(t, m.st)
			})
		}
	}
}

// TestRenamesLeaveSongsOnTheirAlbums: an artist or an album is renamed where a release id, a
// release group's or a merge holds an album together, or beside another of its names. No song
// changes albums over it, and reading the files as the rename wrote them changes nothing.
func TestRenamesLeaveSongsOnTheirAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	song := func(folder, artist, albumArtist, album, release, group string) trackSpec {
		s := xTrack(artist, album, folder+artist+release+group)
		s.path, s.albumArt, s.mbRelease, s.mbReleaseGroup = "/lib/"+folder+"/"+s.title+".flac", albumArtist, release, group
		return s
	}
	for _, c := range []struct {
		name   string
		songs  []trackSpec
		merges [][2]int
		clear  bool // the id of the first song's album, whose files are then without it
	}{
		{name: "a release of two artists", songs: []trackSpec{song("one", "Alfa", "", "One", x, ""), song("one", "Beta", "", "One", x, "")}},
		{name: "a release of two folders", songs: []trackSpec{song("one", "Alfa", "Alfa", "One", x, ""), song("more", "Alfa", "Alfa", "One", x, "")}},
		{name: "a release beside songs of its names", songs: []trackSpec{song("one", "Alfa", "", "One", x, ""), song("one", "Alfa", "", "One", "", ""), song("bonus", "Beta", "", "One", "", "")}, merges: [][2]int{{1, 2}}},
		{name: "a group's album with songs of its names merged into it", songs: []trackSpec{song("one", "Alfa", "Alfa", "One", "", g), song("one", "Beta", "Alfa", "One", "", ""), song("hits", "Alfa", "Alfa", "Hits", "", "")}, merges: [][2]int{{0, 1}, {0, 2}}},
		{name: "a release cleared of its id with an older song merged into it", songs: []trackSpec{song("bonus", "Alfa", "Alfa", "Bonus", "", ""), song("one", "Alfa", "Alfa", "One", x, ""), song("one", "Gamma", "Alfa", "One", x, "")}, merges: [][2]int{{1, 0}}, clear: true},
	} {
		for _, kind := range []model.MergeEntity{model.MergeArtist, model.MergeAlbum} {
			t.Run(c.name+", "+string(kind), func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				specs := slices.Clone(c.songs)
				var pids []model.PID
				for _, s := range specs {
					pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
				}
				on := func() []model.PID {
					var out []model.PID
					for _, pid := range pids {
						out = append(out, albumPIDByItem(t, st, pid))
					}
					return out
				}
				for _, m := range c.merges {
					if _, err := st.MergeEntity(ctx, model.MergeAlbum, on()[m[0]], on()[m[1]]); err != nil {
						t.Fatal(err)
					}
				}
				last := on()[len(pids)-1]
				if c.clear {
					if _, err := st.EditEntityFields(ctx, model.MergeAlbum, last, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged, false); err != nil {
						t.Fatal(err)
					}
					for i := range specs {
						specs[i].mbRelease = ""
						writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[i].path)), model.ReleaseIDs{})
					}
				}
				before, titles := on(), scalarStr(t, st, "SELECT group_concat(title, '+') FROM (SELECT title FROM album ORDER BY id)")
				pid, fields := last, map[string]string{"album": "Uno"}
				if kind == model.MergeArtist {
					pid, fields = model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Alfa'")), map[string]string{"name": "Alpha"}
				}
				if _, err := st.RenameEntity(ctx, kind, pid, fields, userAttr, model.LockUnchanged, false); err != nil {
					t.Fatal(err)
				}
				for i := range specs {
					if kind == model.MergeAlbum && before[i] == last {
						specs[i].album = "Uno"
					}
					if kind == model.MergeArtist {
						for _, credit := range []*string{&specs[i].artist, &specs[i].albumArt} {
							if *credit == "Alfa" {
								*credit = "Alpha"
							}
						}
					}
				}
				for _, when := range []string{"renamed", "read again"} {
					if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_fold ef JOIN album al ON al.match_key = ef.key WHERE ef.entity_type = 'album'"); n != 0 {
						t.Errorf("%s: %d folds of a key an album has", when, n)
					}
					if got := on(); !slices.Equal(got, before) {
						t.Errorf("%s: the songs are on %v, want %v", when, got, before)
					}
					if got := scalarStr(t, st, "SELECT group_concat(title, '+') FROM (SELECT title FROM album ORDER BY id)"); kind == model.MergeArtist && got != titles {
						t.Errorf("%s: the albums are titled %q, want %q", when, got, titles)
					}
					if got := scalarStr(t, st, "SELECT al.title || ' in ' || rg.title FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(last)); kind == model.MergeAlbum && got != "Uno in Uno" {
						t.Errorf("%s: the album and its group are %q, want both renamed", when, got)
					}
					for i := range specs {
						specs[i].content += "b"
						putTrack(t, st, lib.ID, specs[i])
					}
				}
				if kind == model.MergeAlbum {
					later := song("later", "Alfa", "", "One", "", "")
					if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, later).ItemPID); scalarInt(t, st, `SELECT COUNT(DISTINCT release_group_id) FROM album WHERE pid IN (?, ?)`, string(got), string(last)) != 2 {
						t.Errorf("an album of the old title is in the group of the renamed one")
					}
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// TestAnArtistRenamedOnAnAlbumOfMergedSongsAlone: an album's own song is in the trash, and the
// one merged into it is left. Renaming that one's artist renames nothing of the album, then or
// when the song is read again.
func TestAnArtistRenamedOnAnAlbumOfMergedSongsAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	own, merged := xTrack("Alfa", "One", "1"), xTrack("Beta", "Bonus", "2")
	first, pid := putTrack(t, st, lib.ID, own).ItemPID, putTrack(t, st, lib.ID, merged).ItemPID
	album := albumPIDByItem(t, st, first)
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pid)); err != nil {
		t.Fatal(err)
	}
	trashFile(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", own.path)))
	if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Beta'")), map[string]string{"name": "Gamma"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	merged.artist = "Gamma"
	for _, when := range []string{"renamed", "read again"} {
		if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "One" || albumPIDByItem(t, st, pid) != album {
			t.Errorf("%s: the album is titled %q and the song is on %s, want One and %s", when, got, albumPIDByItem(t, st, pid), album)
		}
		merged.content += "b"
		putTrack(t, st, lib.ID, merged)
	}
	assertVerifyClean(t, st)
}

// TestAClearGoesByTheAlbumsOwnSongs: an album or its release group is cleared of its id with an
// older song of another title merged into it. It goes on under its own names: they are what an
// album added later shares its group by, and the merged song's stay a fold.
func TestAClearGoesByTheAlbumsOwnSongs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for et, id := range map[model.MergeEntity]trackSpec{model.MergeAlbum: {mbRelease: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"}, model.MergeReleaseGroup: {mbReleaseGroup: "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"}} {
		t.Run(string(et), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			older := putTrack(t, st, lib.ID, xTrack("Alfa", "Bonus", "1")).ItemPID
			own := xTrack("Alfa", "One", "2")
			own.mbRelease, own.mbReleaseGroup = id.mbRelease, id.mbReleaseGroup
			res := putTrack(t, st, lib.ID, own)
			album := albumPIDByItem(t, st, res.ItemPID)
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, older)); err != nil {
				t.Fatal(err)
			}
			const groupOf = "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?"
			pid, group := album, scalarStr(t, st, groupOf, string(album))
			if et == model.MergeReleaseGroup {
				pid = model.PID(group)
			}
			if _, err := st.EditEntityFields(ctx, et, pid, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", own.path)), model.ReleaseIDs{})
			if got := scalarStr(t, st, groupOf, string(album)); got != group {
				t.Errorf("the album is in group %s, want the one it was in, %s", got, group)
			}
			folds, err := st.EntityFolds(ctx, model.MergeAlbum, "", 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range folds.Folds {
				if f.EntityPID == album && identity.KeyTitle(f.Key) == "one" {
					t.Errorf("the album's own names are folded into it: %q", f.Key)
				}
			}
			for title, shares := range map[string]bool{"One": true, "Bonus": false} {
				later := xTrack("Alfa", title, "later")
				later.path = "/lib/later " + title + "/1.flac"
				got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, later).ItemPID)
				if a, b := scalarStr(t, st, groupOf, string(got)), scalarStr(t, st, groupOf, string(album)); (a == b) != shares {
					t.Errorf("a later album %s shares the group: %v, want %v", title, a == b, shares)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestASongItsGroupHoldsStaysInItsFolder: an album's songs are moved to another folder by hand,
// but for one whose file names the album's release group. It is the album's by its key, in the
// folder it is in, so the album stays there with it as the next read has it.
func TestASongItsGroupHoldsStaysInItsFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Uno", "2"), xTrack("Gamma", "Bonus", "3")}
	specs[1].path = "/lib/One/2.flac"
	var pids []model.PID
	put := func(i int) model.PID { return putTrack(t, st, lib.ID, specs[i]).ItemPID }
	pids = append(pids, put(0))
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, model.PID(scalarStr(t, st, "SELECT pid FROM release_group")), map[string]string{"mbid": group}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	specs[1].mbReleaseGroup = group
	pids = append(pids, put(1), put(2))
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[2])); err != nil {
		t.Fatal(err)
	}
	if got := albumPIDByItem(t, st, pids[1]); got != album {
		t.Fatalf("the song of the group is on %s, want %s; the test's premise is gone", got, album)
	}
	specs[0].path = "/lib/moved/1.flac"
	put(0)
	moved := albumPIDByItem(t, st, pids[1])
	specs[1].content += "b"
	put(1)
	if got := albumPIDByItem(t, st, pids[1]); got != moved || got != album {
		t.Errorf("the song of the group is on %s, and on %s read again, want %s", moved, got, album)
	}
	assertVerifyClean(t, st)
}

// TestAnUnchangedEditMovesNoGroup: a release of two artists has one of its songs in the trash
// when its id is cleared, so it goes on under the names of the other, in the group those make.
// The song comes back, on the release its file still names. A form saved on the other with
// nothing changed leaves that one's album in its group.
func TestAnUnchangedEditMovesNoGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "One", "2")}
	var pids []model.PID
	for i := range specs {
		specs[i].mbRelease = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	trashFile(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[0].path)))
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[1].path)), model.ReleaseIDs{})
	specs[0].content += "b"
	putTrack(t, st, lib.ID, specs[0])
	const groups = "SELECT group_concat(g) FROM (SELECT rg.pid || ' ' || (SELECT COUNT(*) FROM album WHERE release_group_id = rg.id) AS g FROM release_group rg ORDER BY rg.id)"
	before := scalarStr(t, st, groups)
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE substr(al.match_key, 4, length(rg.match_key)) <> rg.match_key AND al.match_key LIKE 'al:%'"); n != 0 {
		t.Errorf("albums keyed by other names than their group's = %d, want none", n)
	}
	edits := []model.ItemFieldEdit{{ItemPID: pids[1], Fields: map[string]string{"artist": "Beta", "album": "One"}}}
	if _, err := st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged, false, false); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, groups); got != before {
		t.Errorf("the groups and their albums are %q, want %q", got, before)
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumRetitledElsewhereStaysWhole: the songs of an album that folds hold together, one
// merged into it under its own title or under another, are given a new title by another
// program, in place or in a folder that was renamed as well. The album goes with the songs it
// is keyed by, in whatever order the files are read: it is the album it was, under the new
// title, with every song that states it or was merged into it.
func TestAnAlbumRetitledElsewhereStaysWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, bonus := range []string{"One", "One Bonus"} {
		for i, order := range [][]int{{0, 1, 2}, {2, 0, 1}, {0, 2, 1}, {0, 1, 2}} {
			moved := i == 3
			t.Run(fmt.Sprint(bonus, " ", order, " moved ", moved), func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", bonus, "3")}
				specs[2].path = "/lib/more/3.flac"
				var pids []model.PID
				for _, s := range specs {
					pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
				}
				album := albumPIDByItem(t, st, pids[0])
				if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[2])); err != nil {
					t.Fatal(err)
				}
				if _, err := st.SetEntityStar(ctx, "", model.MergeAlbum, album, true, nil); err != nil {
					t.Fatal(err)
				}
				for _, i := range order {
					if specs[i].album != "One" {
						continue // it has a title of its own, which nobody changed
					}
					specs[i].album, specs[i].content = "Uno", specs[i].content+"b"
					if moved && i < 2 {
						specs[i].path = "/lib/One renamed/" + specs[i].title + ".flac"
					}
					putTrack(t, st, lib.ID, specs[i])
				}
				for _, when := range []string{"retitled", "read again"} {
					for i, pid := range pids {
						if got := albumPIDByItem(t, st, pid); got != album {
							t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
						}
						specs[i].content += "b"
						putTrack(t, st, lib.ID, specs[i])
					}
				}
				if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "Uno" {
					t.Errorf("the album is titled %q, want Uno", got)
				}
				if n := scalarInt(t, st, "SELECT COUNT(*) FROM album al WHERE EXISTS(SELECT 1 FROM track WHERE album_id = al.id)"); n != 1 {
					t.Errorf("albums with songs = %d, want one", n)
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// TestAMergedSongLeavingAloneTakesNothing: an album's own song is in the trash, and two songs
// of another title in its folder were merged into it. One of them is given a third title. It
// goes alone: the album it leaves is not that song's to take along.
func TestAMergedSongLeavingAloneTakesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "Bonus", "2"), xTrack("Alfa", "Bonus", "3")}
	var pids []model.PID
	for i := range specs {
		specs[i].path = "/lib/in/" + specs[i].title + ".flac"
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	trashFile(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[0].path)))
	if err := st.EditItemField(ctx, pids[1], "album", "Solo", userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "One" {
		t.Errorf("the album is titled %q, want One", got)
	}
	if a, b := albumPIDByItem(t, st, pids[1]), albumPIDByItem(t, st, pids[2]); a == album || b != album {
		t.Errorf("the merged songs are on %s and %s, want the first alone off %s", a, b, album)
	}
	assertVerifyClean(t, st)
}

// TestAClearKeepsAnAlbumInItsGroup: an older song of the same title, whose file names another
// release group, was merged into an album known by its release. The release id is cleared. The
// album goes on under the names of its own songs, in the group it is in, and stays there when
// the merged song's folder, which has another album in it, is renamed by hand.
func TestAClearKeepsAnAlbumInItsGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	older := xTrack("Alfa", "One", "0")
	older.path, older.mbReleaseGroup = "/lib/older/0.flac", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	beside := xTrack("Alfa", "One", "9")
	beside.path = "/lib/older/9.flac"
	specs := []trackSpec{older, xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	var pids []model.PID
	for i := range specs {
		if i > 0 {
			specs[i].mbRelease = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
		}
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	other := albumPIDByItem(t, st, putTrack(t, st, lib.ID, beside).ItemPID)
	album := albumPIDByItem(t, st, pids[1])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[0])); err != nil {
		t.Fatal(err)
	}
	const groupOf = "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?"
	group := scalarStr(t, st, groupOf, string(album))
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	for i := range specs[1:] {
		specs[i+1].mbRelease = ""
		writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[i+1].path)), model.ReleaseIDs{})
	}
	together := func(when string) {
		t.Helper()
		for i, pid := range pids {
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Errorf("%s: song %d is on %s, want %s", when, i, got, album)
			}
		}
		if got := scalarStr(t, st, groupOf, string(album)); got != group {
			t.Errorf("%s: the album is in group %s, want %s", when, got, group)
		}
	}
	together("cleared")
	specs[0].path, beside.path = "/lib/older renamed/0.flac", "/lib/older renamed/9.flac"
	putTrack(t, st, lib.ID, specs[0])
	if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, beside).ItemPID); got != other {
		t.Errorf("the song beside it is on %s, want its own album still, %s", got, other)
	}
	together("the merged song's folder renamed")
	for i := range specs {
		specs[i].content += "b"
		putTrack(t, st, lib.ID, specs[i])
	}
	together("read again")
	assertVerifyClean(t, st)
}

// TestRenamingOneArtistOfAReleaseMovesNoGroup: a release has songs by two artists, and its
// release group another edition. One of the artists is renamed, the one the group is filed
// under or the other. The album stays in its group.
func TestRenamingOneArtistOfAReleaseMovesNoGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, renamed := range []string{"Zed", "Alfa"} {
		t.Run(renamed, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Zed", "Hits", "1"), xTrack("Alfa", "Hits", "2"), xTrack("Zed", "Hits", "3")}
			specs[0].mbRelease, specs[1].mbRelease = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
			specs[2].path = "/lib/another edition/3.flac"
			var pids []model.PID
			for _, s := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			const groupOf = "SELECT rg.pid FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id WHERE pi.pid = ?"
			group := scalarStr(t, st, groupOf, string(pids[0]))
			if scalarStr(t, st, groupOf, string(pids[2])) != group || albumPIDByItem(t, st, pids[0]) != albumPIDByItem(t, st, pids[1]) {
				t.Fatal("the editions are of two groups, or the release is two albums; the test's premise is gone")
			}
			if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = ?", renamed)), map[string]string{"name": renamed + " Two"}, userAttr, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			for i := range specs {
				if specs[i].artist == renamed {
					specs[i].artist = renamed + " Two"
				}
			}
			for _, when := range []string{"renamed", "read again"} {
				for i, pid := range pids {
					if got := scalarStr(t, st, groupOf, string(pid)); got != group {
						t.Errorf("%s: song %d is in group %s, want %s", when, i+1, got, group)
					}
					specs[i].content += "b"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestGivingMergedSongsTheAlbumsTitleRetitlesNothing: an album found by the release group its
// file names has a song of another title merged into it, and beside it sits an album of its
// names that names no group. One edit gives all its songs the title it has. The album is not
// retitled by that, so it stays apart from the one beside it, as the files are read.
func TestGivingMergedSongsTheAlbumsTitleRetitlesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "Bonus", "3")}
	specs[0].mbReleaseGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album, beside := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[1])
	if album == beside {
		t.Fatal("the songs of the folder are one album; the test's premise is gone")
	}
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[2])); err != nil {
		t.Fatal(err)
	}
	edits := []model.ItemFieldEdit{{ItemPID: pids[0], Fields: map[string]string{"album": "One"}}, {ItemPID: pids[2], Fields: map[string]string{"album": "One"}}}
	if _, err := st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged, false, false); err != nil {
		t.Fatal(err)
	}
	specs[2].album = "One"
	for _, when := range []string{"edited", "read again"} {
		for i, want := range []model.PID{album, beside, album} {
			if got := albumPIDByItem(t, st, pids[i]); got != want {
				t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, want)
			}
			specs[i].content += "b"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	assertVerifyClean(t, st)
}

// TestAnArtistRenamedWhereOneSongNamesAnother: a release id holds two songs on one album, and
// one of them was given another album artist. The artist the album is by can be renamed all
// the same, and the album is theirs under the new name.
func TestAnArtistRenamedWhereOneSongNamesAnother(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	var pids []model.PID
	for i := range specs {
		specs[i].albumArt, specs[i].mbRelease = "Alfa", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if err := st.EditItemField(ctx, pids[0], "album_artist", "Beta", userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	specs[0].albumArt = "Beta"
	if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Alfa'")), map[string]string{"name": "Alpha"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	for i := range specs {
		specs[i].artist = "Alpha"
	}
	specs[1].albumArt = "Alpha"
	for _, when := range []string{"renamed", "read again"} {
		if a, b := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[1]); a != album || b != album {
			t.Errorf("%s: the songs are on %s and %s, want %s", when, a, b, album)
		}
		if got := scalarStr(t, st, `SELECT a.name FROM album al JOIN release_group rg ON rg.id = al.release_group_id
			JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(album)); got != "Alpha" {
			t.Errorf("%s: the album is by %q, want Alpha", when, got)
		}
		for i := range specs {
			specs[i].content += "b"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	assertVerifyClean(t, st)
}

// TestASongFoundByItsGroupFollowsAFolderRenamedByHand: a song whose file names a release group
// was merged into the album of its folder and names, which names none. The folder is renamed by
// hand and scanned, in either order. The songs are one album still.
func TestASongFoundByItsGroupFollowsAFolderRenamedByHand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, order := range [][]int{{0, 1, 2}, {1, 2, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One", "3")}
			specs[0].mbReleaseGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
			var pids []model.PID
			for _, s := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[1])
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[0])); err != nil {
				t.Fatal(err)
			}
			for _, i := range order {
				specs[i].path = "/lib/One renamed/" + specs[i].title + ".flac"
				putTrack(t, st, lib.ID, specs[i])
			}
			for _, when := range []string{"renamed", "read again"} {
				for i, pid := range pids {
					if got := albumPIDByItem(t, st, pid); got != album {
						t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
					}
					specs[i].content += "b"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestSongsFoundByAGroupFollowItsNewKey: songs whose files named a release group of their own
// were merged into an album, and its release group was then matched, which put that group's id
// in every file. The album's own song is given another title, or the album is renamed, so the
// album and its group go on under that. The merged songs, which a scan finds by the group their
// files name and by nothing else, are on it still.
func TestSongsFoundByAGroupFollowItsNewKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	for _, how := range []string{"its own song retitled", "renamed", "all given an album artist"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Bonus", "2"), xTrack("Beta", "Bonus", "3")}
			specs[1].mbReleaseGroup, specs[2].mbReleaseGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0b", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0b"
			if how == "all given an album artist" {
				// The merged songs name him already, so the edit is none for them.
				specs[1].albumArt, specs[2].albumArt = "Gamma", "Gamma"
			}
			var pids []model.PID
			for _, s := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
				t.Fatal(err)
			}
			rg := model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
			if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group}, userAttr, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			for i := range specs {
				specs[i].mbReleaseGroup = group
				writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[i].path)), model.ReleaseIDs{Group: group})
			}
			switch how {
			case "renamed":
				if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false); err != nil {
					t.Fatal(err)
				}
				specs[0].album, specs[1].album, specs[2].album = "Uno", "Uno", "Uno"
			case "all given an album artist":
				var edits []model.ItemFieldEdit
				for _, pid := range pids {
					edits = append(edits, model.ItemFieldEdit{ItemPID: pid, Fields: map[string]string{"album_artist": "Gamma"}})
				}
				if _, err := st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged, false, false); err != nil {
					t.Fatal(err)
				}
				specs[0].albumArt, specs[1].albumArt, specs[2].albumArt = "Gamma", "Gamma", "Gamma"
			default:
				if err := st.EditItemField(ctx, pids[0], "album", "Uno", userAttr, model.LockUnchanged, false); err != nil {
					t.Fatal(err)
				}
				specs[0].album = "Uno"
			}
			for _, when := range []string{how, "read again"} {
				for i, pid := range pids {
					if got := albumPIDByItem(t, st, pid); got != album {
						t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
					}
					specs[i].content += "b"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestARenameOntoAFoldedNameLeavesTheFold: a song by The X was merged into an album of another
// folder, which answers to its names by a fold. In the song's folder Beta has an album known by
// its release id and one that is not. Beta is renamed The X. The second album's names are the
// fold's now, so it joins the merged album, and the merged song stays where it was.
func TestARenameOntoAFoldedNameLeavesTheFold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := func(artist, folder, n, release, group string) trackSpec {
		s := xTrack(artist, "Hits", n)
		s.path, s.mbRelease, s.mbReleaseGroup = "/lib/"+folder+"/"+n+".flac", release, group
		return s
	}
	specs := []trackSpec{
		song("Zed", "f0", "0", "", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"),
		song("Beta", "f1", "1", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", ""),
		song("The X", "f1", "2", "", ""),
		song("Beta", "f1", "3", "", ""),
	}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album, release := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[1])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[2])); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Beta'")), map[string]string{"name": "The X"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	specs[1].artist, specs[3].artist = "The X", "The X"
	for _, when := range []string{"renamed", "read again"} {
		for i, want := range []model.PID{album, release, album, album} {
			if got := albumPIDByItem(t, st, pids[i]); got != want {
				t.Errorf("%s: song %d is on %s, want %s", when, i, got, want)
			}
			specs[i].content += "b"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	assertVerifyClean(t, st)
}

// TestAFolderRenamedByHandKeepsTheAlbumsTitle: an album has songs of another title merged into
// it, and its release group was matched, so every file names the group. It is organized into
// one folder, which is then renamed by hand and scanned, the merged songs first. It is the album
// it was, under its own title.
func TestAFolderRenamedByHandKeepsTheAlbumsTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "Two", "1"), xTrack("Alfa", "Two", "2"), xTrack("Alfa", "One", "3")}
	for i := range specs {
		specs[i].path = "/lib/in/" + specs[i].title + ".flac"
	}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[2])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[0])); err != nil {
		t.Fatal(err)
	}
	rg := model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	for i := range specs {
		specs[i].mbReleaseGroup = group
		writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[i].path)), model.ReleaseIDs{Group: group})
	}
	for i := range specs {
		to := "/lib/sorted/" + specs[i].title + ".flac"
		organizeMove(t, st, specs[i].path, to)
		specs[i].path = to
	}
	for i := range specs {
		specs[i].path = "/lib/sorted renamed/" + specs[i].title + ".flac"
		putTrack(t, st, lib.ID, specs[i])
	}
	for _, when := range []string{"renamed", "read again"} {
		for i, pid := range pids {
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
			}
			specs[i].content += "b"
			putTrack(t, st, lib.ID, specs[i])
		}
		if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "One" {
			t.Errorf("%s: the album is titled %q, want One", when, got)
		}
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumFoundByItsGroupRenamedOntoAnother: a song's file names a release group, which keeps
// it apart from the album of its names in its folder. That album is renamed, and then the
// song's own to the same title, which makes them one. The song is on it still when its file,
// which names the group as before, is read again.
func TestAnAlbumFoundByItsGroupRenamedOntoAnother(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "Two", "1"), xTrack("Alfa", "Two", "2")}
	specs[0].mbReleaseGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	own, beside := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[1])
	if own == beside {
		t.Fatal("the songs are one album; the test's premise is gone")
	}
	for _, album := range []model.PID{beside, own} {
		if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "One"}, userAttr, model.LockUnchanged, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, when := range []string{"renamed", "read again"} {
		for i, pid := range pids {
			if got := albumPIDByItem(t, st, pid); got != beside {
				t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, beside)
			}
			specs[i].album, specs[i].content = "One", specs[i].content+"b"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumWhoseOwnSongWasOrganizedAwayIsRenamed: an album found by the release group its
// one file names had the album beside it merged into it. Its own song alone is organized into
// another folder. The album can be renamed all the same, and keeps both songs.
func TestAnAlbumWhoseOwnSongWasOrganizedAwayIsRenamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	specs[0].mbReleaseGroup = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	organizeMove(t, st, specs[0].path, "/lib/sorted/1.flac")
	specs[0].path = "/lib/sorted/1.flac"
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"renamed", "read again"} {
		for i, pid := range pids {
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
			}
			specs[i].album, specs[i].content = "Uno", specs[i].content+"b"
			putTrack(t, st, lib.ID, specs[i])
		}
		if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "Uno" {
			t.Errorf("%s: the album is titled %q, want Uno", when, got)
		}
	}
	assertVerifyClean(t, st)
}

// TestARenameTakesASongOfAnotherArtistItsGroupHolds: a match gave an album's release group its
// id, which every file names, and one song was then credited to another artist elsewhere, so
// only the group holds it on the album. The album is renamed, and the artist it is by. Neither
// is refused over that song, and it stays.
func TestARenameTakesASongOfAnotherArtistItsGroupHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	for _, kind := range []model.MergeEntity{model.MergeAlbum, model.MergeArtist} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
			var pids []model.PID
			for _, s := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			rg := model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
			if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group},
				model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			specs[1].artist = "Beta"
			read := func(when string) {
				t.Helper()
				for i := range specs {
					specs[i].mbReleaseGroup = group
					specs[i].content += "b"
					putTrack(t, st, lib.ID, specs[i])
				}
				for i, pid := range pids {
					if got := albumPIDByItem(t, st, pid); got != album {
						t.Fatalf("%s: song %d is on %s, want %s", when, i+1, got, album)
					}
				}
			}
			read("credited to another")
			pid, fields := album, map[string]string{"album": "Uno"}
			if kind == model.MergeArtist {
				pid, fields = model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Alfa'")), map[string]string{"name": "Alpha"}
			}
			if _, err := st.RenameEntity(ctx, kind, pid, fields, userAttr, model.LockUnchanged, false); err != nil {
				t.Fatal(err)
			}
			if kind == model.MergeAlbum {
				specs[0].album, specs[1].album = "Uno", "Uno"
			} else {
				specs[0].artist = "Alpha"
			}
			read("renamed")
			assertVerifyClean(t, st)
		})
	}
}

// TestAMergedSongOutlivesTheIDInItsFile: another program takes the release ids out of the file
// of a song that a merge put on an album. The song stays where the merge put it.
func TestAMergedSongOutlivesTheIDInItsFile(t *testing.T) {
	t.Parallel()
	for _, ids := range []string{"an id in the bonus", "ids in all", "both matched", "a group in the bonus", "groups in all"} {
		t.Run(ids, func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, ids, func(*trackSpec) {})
			m.want(t, "the ids taken from the bonus", func(s *trackSpec) {
				if s.album == "One Bonus" {
					s.mbRelease, s.mbReleaseGroup = "", ""
				}
			})
		})
	}
}

// TestAMergedRipOutlivesTheIDInItsFile: a rip whose file names a release is merged into another
// album. Another program then takes the id out and a track title in its sheet is corrected, and
// the tracks stay where the merge put them.
func TestAMergedRipOutlivesTheIDInItsFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	rip := func(disc, title, release string) model.PID {
		t.Helper()
		in := vtrackSpecInput(lib.ID, "/lib/in/"+disc+"/album.flac", "e"+disc, "c"+disc+title+release, 3000, [][2]int64{{0, 75}, {75, 0}})
		for i := range in.Tracks {
			in.Tracks[i].Track.Artist, in.Tracks[i].Track.Album, in.Tracks[i].Track.MBReleaseID = "Alfa", "Live "+disc, release
			in.Tracks[i].Item.Title = title + strconv.Itoa(i+1)
		}
		if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
			t.Fatal(err)
		}
		return ripTrackPIDs(t, st, "/lib/in/"+disc+"/album.flac")[0]
	}
	album := albumPIDByItem(t, st, rip("one", "Song ", ""))
	second := rip("two", "Song ", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02")
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, second)); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Songs ", "Song "} {
		if got := albumPIDByItem(t, st, rip("two", title, "")); got != album {
			t.Errorf("%q: on album %s, want %s", title, got, album)
		}
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("albums = %d, want one", n)
	}
	assertVerifyClean(t, st)
}

// TestAMergedAlbumIsItselfUnderAnyRelease: another program gives the files of a merged album
// release ids, those of its own songs, of the one merged into it or of all of them, or takes
// the ones they had. It stays the one album.
func TestAMergedAlbumIsItselfUnderAnyRelease(t *testing.T) {
	t.Parallel()
	const own, bonus = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	const other = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"
	for _, c := range []struct {
		name, ids   string
		own, merged string
	}{
		{"its own songs given a release", "no ids", own, ""},
		{"the merged song given one", "no ids", "", bonus},
		{"all given theirs", "no ids", own, bonus},
		{"its own songs lose theirs", "ids in its files", "", ""},
		{"all lose theirs", "ids in all", "", ""},
		{"its own songs given another", "ids in all", other, bonus},
		{"the merged song given another", "ids in all", own, other},
		{"all given the one release", "no ids", other, other},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, c.ids, func(*trackSpec) {})
			m.want(t, c.name, func(s *trackSpec) {
				if s.mbRelease = c.own; s.album == "One Bonus" {
					s.mbRelease = c.merged
				}
			})
		})
		// The same with every id taken again afterwards.
		t.Run(c.name+", then none", func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, c.ids, func(*trackSpec) {})
			for i := range m.specs {
				s := &m.specs[i]
				if s.mbRelease = c.own; s.album == "One Bonus" {
					s.mbRelease = c.merged
				}
				s.content += "a"
				putTrack(t, m.st, m.lib.ID, *s)
			}
			m.want(t, c.name+", then none", func(s *trackSpec) { s.mbRelease = "" })
		})
	}
}

// TestAMergedSongGivenAnothersReleaseGoesThere: the file of a song merged into an album is given
// the release id of another album, which a match holds and whose own files name. The song goes
// to that album, and the album's own songs stay on it when they are read again.
func TestAMergedSongGivenAnothersReleaseGoesThere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
	other := xTrack("Beta", "Kay", "1")
	pid := putTrack(t, m.st, m.lib.ID, other).ItemPID
	kay := albumPIDByItem(t, m.st, pid)
	if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, kay, map[string]string{"mbid": x},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	other.mbRelease, other.content = x, other.content+"x"
	putTrack(t, m.st, m.lib.ID, other)
	m.specs[2].mbRelease, m.specs[2].content = x, m.specs[2].content+"x"
	putTrack(t, m.st, m.lib.ID, m.specs[2])
	for _, when := range []string{"given the id", "read again"} {
		if got := albumPIDByItem(t, m.st, m.pids[2]); got != kay {
			t.Errorf("%s: the merged song is on %s, want %s", when, got, kay)
		}
		if got := albumPIDByItem(t, m.st, pid); got != kay {
			t.Errorf("%s: the other album's song is on %s, want %s", when, got, kay)
		}
		other.content += "x"
		putTrack(t, m.st, m.lib.ID, other)
	}
	assertVerifyClean(t, m.st)
}

// TestAClearedAlbumOfMergedSongsAloneTakesTheirTitle: the own songs of an album known by its
// release were each given another album, which leaves it the song merged into it. Its release
// id is then cleared. It takes the key that song makes, and with the key its title, as the
// next read of the file would give it.
func TestAClearedAlbumOfMergedSongsAloneTakesTheirTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMergedAlbum(t, "ids in its files", func(*trackSpec) {})
	for _, pid := range m.pids[:2] {
		if err := m.st.EditItemField(ctx, pid, "album", "Solo", userAttr, model.LockUnchanged, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"cleared", "read again"} {
		if got := scalarStr(t, m.st, "SELECT title FROM album WHERE pid = ?", string(albumPIDByItem(t, m.st, m.pids[2]))); got != "One Bonus" {
			t.Errorf("%s: the album is titled %q, want One Bonus", when, got)
		}
		if got := albumPIDByItem(t, m.st, m.pids[2]); got != m.album {
			t.Errorf("%s: the song is on %s, want %s", when, got, m.album)
		}
		m.specs[2].content += "b"
		putTrack(t, m.st, m.lib.ID, m.specs[2])
	}
	assertVerifyClean(t, m.st)
}

// TestAMovedFolderChangesNoArtist: the songs merged into an album come to name its release and
// its group, and are then retitled by another program, so nothing holds them there but the
// release. Renaming their folder by hand afterwards leaves the album's group the artist it had.
func TestAMovedFolderChangesNoArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "Two", "1"), xTrack("Beta", "One", "2"), xTrack("Beta", "One", "3")}
	var pids []model.PID
	for i := range specs {
		specs[i].albumArt = specs[i].artist
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	read := func(change func(i int, s *trackSpec)) {
		t.Helper()
		for i := range specs {
			change(i, &specs[i])
			specs[i].content += "x"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	read(func(_ int, s *trackSpec) { s.mbRelease, s.mbReleaseGroup = x, "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a" })
	read(func(i int, s *trackSpec) {
		if i > 0 {
			s.album = "New"
		}
	})
	artist := func() string {
		return scalarStr(t, st, `SELECT a.name FROM album al JOIN release_group rg ON rg.id = al.release_group_id
			JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(album))
	}
	was := artist()
	read(func(i int, s *trackSpec) {
		if i > 0 {
			s.path = "/lib/One moved/" + strconv.Itoa(i) + ".flac"
		}
	})
	if got := artist(); got != was {
		t.Errorf("moved, the album is by %s, want %s as before", got, was)
	}
	for i, pid := range pids {
		if got := albumPIDByItem(t, st, pid); got != album {
			t.Errorf("song %d is on %s, want %s", i+1, got, album)
		}
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumLeftByItsTitleTakesItsOwnSongs: an album known by its release has a song of its
// own under another title, the same title as a song merged into it has. The songs that state
// the album's title are given another album. It takes the title its own song states, as the
// next read of that file would give it.
func TestAnAlbumLeftByItsTitleTakesItsOwnSongs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "Two", "2"), xTrack("Beta", "Two", "3")}
	specs[0].mbRelease, specs[1].mbRelease, specs[1].path = x, x, "/lib/One/2.flac"
	var pids []model.PID
	for i := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[2])); err != nil {
		t.Fatal(err)
	}
	if err := st.EditItemField(ctx, pids[0], "album", "Solo", userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"left", "read again"} {
		if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "Two" {
			t.Errorf("%s: the album is called %q, want Two", when, got)
		}
		specs[1].content += "x"
		putTrack(t, st, lib.ID, specs[1])
	}
	assertVerifyClean(t, st)
}

// TestASongFoundByItsGroupStillTitlesItsAlbum: the files of an album name its release group and
// no release, and one was organized into another folder, where the album answers by a fold. One song
// states another title already. The other is then retitled by another program, and no song
// states the album's title any more. The album is renamed at that read, not at the one after.
func TestASongFoundByItsGroupStillTitlesItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	rg := model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album)))
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group}, userAttr, model.LockUnchanged, false); err != nil {
		t.Fatal(err)
	}
	read := func(i int, change func(s *trackSpec)) {
		t.Helper()
		change(&specs[i])
		specs[i].content += "x"
		putTrack(t, st, lib.ID, specs[i])
	}
	for i := range specs {
		read(i, func(s *trackSpec) { s.mbReleaseGroup = group })
	}
	organizeMove(t, st, specs[1].path, "/lib/elsewhere/2.flac")
	specs[1].path = "/lib/elsewhere/2.flac"
	read(0, func(s *trackSpec) { s.album = "New" })
	read(1, func(s *trackSpec) { s.album = "Two" })
	title := func() string { return scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)) }
	was := title()
	if was == "One" {
		t.Errorf("the album is still called One, which no song of it states")
	}
	for i := range specs {
		read(i, func(*trackSpec) {})
	}
	if got := title(); got != was {
		t.Errorf("read again, the album is called %q, want %q as before", got, was)
	}
	for i, pid := range pids {
		if got := albumPIDByItem(t, st, pid); got != album {
			t.Errorf("song %d is on %s, want %s", i+1, got, album)
		}
	}
	assertVerifyClean(t, st)
}

// TestAMergedAlbumStaysOneInAnyOrder: another program gives every file of a merged album the
// one release id, and then another. Whichever file is read first, the one merged into it or
// one of its own, it stays the one album it was.
func TestAMergedAlbumStaysOneInAnyOrder(t *testing.T) {
	t.Parallel()
	const x, y, g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	for _, group := range []string{"", g} {
		for _, order := range [][]int{{0, 1, 2}, {2, 0, 1}, {0, 2, 1}} {
			t.Run(fmt.Sprint(order, " group ", group != ""), func(t *testing.T) {
				t.Parallel()
				m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
				for _, id := range []string{x, y} {
					for _, i := range order {
						m.specs[i].mbRelease, m.specs[i].mbReleaseGroup, m.specs[i].content = id, group, m.specs[i].content+"a"
						putTrack(t, m.st, m.lib.ID, m.specs[i])
					}
					if got := scalarStr(t, m.st, "SELECT GROUP_CONCAT(pid, ' | ') FROM album"); got != string(m.album) {
						t.Errorf("given %s, albums = %q, want the one", id, got)
					}
				}
				m.want(t, "all given the one release", func(*trackSpec) {})
			})
		}
	}
}
