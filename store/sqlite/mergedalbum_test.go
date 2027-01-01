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
				if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, albumPIDByItem(t, m.st, m.pids[i]), map[string]string{"mbid": id}, match, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
		if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": own}, match, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
			_, err := m.st.EditManyFields(ctx, m.pids, map[string]string{"artist": "Alpha"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}, artist},
		{"the artist renamed", func(m *mergedAlbum) error {
			_, err := m.st.RenameEntity(ctx, model.MergeArtist, entityPID(t, m.st, "artist", "Alfa"), map[string]string{"name": "Alpha"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}, artist},
		{"the artist renamed and locked", func(m *mergedAlbum) error {
			_, err := m.st.RenameEntity(ctx, model.MergeArtist, entityPID(t, m.st, "artist", "Alfa"), map[string]string{"name": "Alpha"}, userAttr, model.LockOn.By(nil), model.ForceNone)
			return err
		}, artist},
		{"the title edited on every song", func(m *mergedAlbum) error {
			_, err := m.st.EditManyFields(ctx, m.pids, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}, title},
		{"the album renamed", func(m *mergedAlbum) error {
			_, err := m.st.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}, title},
		{"the group renamed", func(m *mergedAlbum) error {
			group := scalarStr(t, m.st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(m.album))
			_, err := m.st.RenameEntity(ctx, model.MergeReleaseGroup, model.PID(group), map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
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
					if err := m.st.EditItemFields(ctx, m.pids[2], c.edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
				if err := m.st.EditItemFields(context.Background(), m.pids[2], map[string]string{"artist": "Beta"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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

// TestASongLeavesAMergedAlbum: an album is its own song in one folder and two in another, by a merge or by
// an organize of part of it. Its own song leaves it for another title, album artist or artist, one of the
// others for another title (TestAMergedSongStaysUnderItsTitle), and the album keeps its pid, title, star
// and release group with the rest. Given its old names back, the song is on it again. The files say the
// same when they are read.
func TestASongLeavesAMergedAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	halves := func(t *testing.T, how string) *mergedAlbum {
		t.Helper()
		m := &mergedAlbum{}
		m.st, m.lib = entityFixture(t)
		for i, folder := range []string{"a", "b", "b"} {
			s := xTrack("Alfa", "One", strconv.Itoa(i+1))
			s.path = "/lib/" + folder + "/" + s.title + ".flac"
			if how == "organized" {
				s.path = "/lib/a/" + s.title + ".flac"
			}
			m.specs = append(m.specs, s)
			m.pids = append(m.pids, putTrack(t, m.st, m.lib.ID, s).ItemPID)
		}
		m.album = albumPIDByItem(t, m.st, m.pids[0])
		if how == "organized" {
			for i := range m.specs[1:] {
				s := &m.specs[i+1]
				to := "/lib/b/" + s.title + ".flac"
				organizeMove(t, m.st, s.path, to)
				s.path = to
			}
		} else if _, err := m.st.MergeEntity(ctx, model.MergeAlbum, m.album, albumPIDByItem(t, m.st, m.pids[1])); err != nil {
			t.Fatal(err)
		}
		if _, err := m.st.SetEntityStar(ctx, "", model.MergeAlbum, m.album, true, nil); err != nil {
			t.Fatal(err)
		}
		return m
	}
	const line = `SELECT al.title || ' in ' || rg.pid || ' starred ' || (SELECT COUNT(*) FROM entity_play_state es WHERE es.entity_type = 'album' AND es.entity_id = al.id AND es.starred_at IS NOT NULL)
		FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?`
	for _, c := range []struct {
		field, value string
		set          func(s *trackSpec, v string)
	}{
		{"album", "Uno", func(s *trackSpec, v string) { s.album = v }},
		{"album_artist", "Gamma", func(s *trackSpec, v string) { s.albumArt = v }},
		{"artist", "Gamma", func(s *trackSpec, v string) { s.artist = v }},
	} {
		for _, how := range []string{"merged", "organized"} {
			for song := range 3 {
				for _, off := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, song %d given the %s %s, off %v", how, song+1, c.field, c.value, off), func(t *testing.T) {
						t.Parallel()
						m := halves(t, how)
						was := scalarStr(t, m.st, line, string(m.album))
						edit := func(value string) {
							t.Helper()
							if _, err := m.st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: m.pids[song], Fields: map[string]string{c.field: value}, Album: model.AlbumTarget{Off: off}}},
								userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
								t.Fatal(err)
							}
							c.set(&m.specs[song], value)
						}
						check := func(step string, left bool) {
							t.Helper()
							for _, when := range []string{"edited", "read again"} {
								for i, pid := range m.pids {
									if on := albumPIDByItem(t, m.st, pid) == m.album; on == (left && i == song) {
										t.Errorf("%s, %s: song %d is on the album: %v", step, when, i+1, on)
									}
								}
								if got := scalarStr(t, m.st, line, string(m.album)); got != was {
									t.Errorf("%s, %s: the album is %q, want %q", step, when, got, was)
								}
								assertVerifyClean(t, m.st)
								for i := range m.specs {
									m.specs[i].content += "x"
									putTrack(t, m.st, m.lib.ID, m.specs[i])
								}
							}
						}
						before := map[string]string{"album": "One", "artist": "Alfa"}[c.field]
						edit(c.value)
						check("the song given another "+c.field, song == 0 || c.field == "album")
						edit(before)
						check("the song given its "+c.field+" back", false)
					})
				}
			}
		}
	}
}

// TestASongLeavesAMergedAlbumForOneThatStands: the folder the only own song of a merged album is in holds
// another album, which the song is given the title of. It goes there, and both albums stay as they are.
func TestASongLeavesAMergedAlbumForOneThatStands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "Uno", "3")}
	specs[0].path, specs[1].path, specs[2].path = "/lib/a/1.flac", "/lib/b/2.flac", "/lib/a/3.flac"
	var pids, on []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
		on = append(on, albumPIDByItem(t, st, pids[len(pids)-1]))
	}
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, on[0], on[1]); err != nil {
		t.Fatal(err)
	}
	for _, album := range []model.PID{on[0], on[2]} {
		if _, err := st.SetEntityStar(ctx, "", model.MergeAlbum, album, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.EditItemField(ctx, pids[0], "album", "Uno", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	specs[0].album = "Uno"
	for _, when := range []string{"edited", "read again"} {
		for i, want := range []model.PID{on[2], on[0], on[2]} {
			if got := albumPIDByItem(t, st, pids[i]); got != want {
				t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, want)
			}
			specs[i].content += "x"
			putTrack(t, st, lib.ID, specs[i])
		}
		if got := scalarStr(t, st, `SELECT GROUP_CONCAT(title, ', ') FROM (SELECT al.title FROM album al JOIN entity_play_state es ON es.entity_type = 'album' AND es.entity_id = al.id
			WHERE es.starred_at IS NOT NULL ORDER BY al.title)`); got != "One, Uno" {
			t.Errorf("%s: the starred albums are %q, want One and Uno", when, got)
		}
		assertVerifyClean(t, st)
	}
}

// TestAMergedAlbumGoesByTheNamesOfItsOtherHalf: the own song of an album is given the names the songs
// merged into it go by. They are one album still.
func TestAMergedAlbumGoesByTheNamesOfItsOtherHalf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "One Bonus", "2"), xTrack("Beta", "One Bonus", "3")}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	if err := st.EditItemFields(ctx, pids[0], map[string]string{"album": "One Bonus", "artist": "Beta"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	specs[0].album, specs[0].artist = "One Bonus", "Beta"
	wantOneAlbum(t, st, album, pids, 1, 1)
	for i := range specs {
		specs[i].content += "x"
		putTrack(t, st, lib.ID, specs[i])
	}
	wantOneAlbum(t, st, album, pids, 1, 1)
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
	if _, err := m.st.RenameEntity(context.Background(), model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
				if _, err := m.st.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": want}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
			}
			if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM album"); n != 1 {
				t.Errorf("albums = %d while the song is in the trash, want one", n)
			}
			if err := m.st.EditItemFields(ctx, m.pids[c.song], map[string]string{"genre": "Filled"},
				model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := m.st.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, two, map[string]string{"mbid": y}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, one, map[string]string{"album": "Two"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
			if err := st.EditItemField(ctx, pids[2], "artist", "Beta", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			specs[2].artist = "Beta"
			together("a merged song by another artist")
			if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
// artist is renamed, or its own songs are credited to another on disk. It is the album it was, with
// the merged song on it, and that one's artist can be renamed as well. An edit of its own songs, in
// one or one by one, takes them off it, unless the ids in their files hold them there.
func TestAMergedAlbumFollowsItsOwnArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	artist := func(t *testing.T, m *mergedAlbum, from, to string, lock model.LockChange) {
		t.Helper()
		if _, err := m.st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, m.st, "SELECT pid FROM artist WHERE name = ?", from)), map[string]string{"name": to}, userAttr, lock.By(nil), model.ForceNone); err != nil {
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
					if _, err := m.st.EditItemsFields(ctx, edits, userAttr, lock.By(nil), model.ForceNone, false); err != nil {
						t.Fatal(err)
					}
				case "one by one":
					for _, pid := range m.pids[:2] {
						if err := m.st.EditItemField(ctx, pid, "artist", "Alpha", userAttr, lock.By(nil), model.ForceNone); err != nil {
							t.Fatal(err)
						}
					}
				}
				own := func(s *trackSpec) {
					if s.artist == "Alfa" {
						s.artist = "Alpha"
					}
				}
				on := m.pids
				tied := strings.HasPrefix(ids, "ids in") || ids == "both matched" || ids == "groups in all"
				if strings.HasPrefix(how, "one") && !tied {
					on = m.pids[2:]
					for _, when := range []string{"edited", "read again"} {
						a, b, c := albumPIDByItem(t, m.st, m.pids[0]), albumPIDByItem(t, m.st, m.pids[1]), albumPIDByItem(t, m.st, m.pids[2])
						if a != b || a == m.album || c != m.album {
							t.Errorf("%s: the songs are on %s, %s and %s, want the first two off %s together", when, a, b, c, m.album)
						}
						for i := range m.specs {
							own(&m.specs[i])
							m.specs[i].content += "b"
							putTrack(t, m.st, m.lib.ID, m.specs[i])
						}
					}
				} else {
					m.want(t, how, own)
				}
				artist(t, m, "Beta", "Gamma", lock)
				for i, pid := range on {
					if got := albumPIDByItem(t, m.st, pid); got != m.album {
						t.Errorf("the merged song's artist renamed: song %d of %d is on %s, want %s", i+1, len(on), got, m.album)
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
					if _, err := st.EditEntityFields(ctx, model.MergeAlbum, last, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
				if _, err := st.RenameEntity(ctx, kind, pid, fields, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Beta'")), map[string]string{"name": "Gamma"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
			if _, err := st.EditEntityFields(ctx, et, pid, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, model.PID(scalarStr(t, st, "SELECT pid FROM release_group")), map[string]string{"mbid": group}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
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
	if err := st.EditItemField(ctx, pids[1], "album", "Solo", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
			if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = ?", renamed)), map[string]string{"name": renamed + " Two"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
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
	if err := st.EditItemField(ctx, pids[0], "album_artist", "Beta", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	specs[0].albumArt = "Beta"
	if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Alfa'")), map[string]string{"name": "Alpha"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
// in every file. The album is renamed, or all its songs are given an album artist, so the album
// and its group go on under that. The merged songs, which a scan finds by the group their files
// name and by nothing else, are on it still. Its own song given another title leaves it to them.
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
			if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			for i := range specs {
				specs[i].mbReleaseGroup = group
				writeReleaseIDs(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[i].path)), model.ReleaseIDs{Group: group})
			}
			switch how {
			case "renamed":
				if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
				specs[0].album, specs[1].album, specs[2].album = "Uno", "Uno", "Uno"
			case "all given an album artist":
				var edits []model.ItemFieldEdit
				for _, pid := range pids {
					edits = append(edits, model.ItemFieldEdit{ItemPID: pid, Fields: map[string]string{"album_artist": "Gamma"}})
				}
				if _, err := st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
				specs[0].albumArt, specs[1].albumArt, specs[2].albumArt = "Gamma", "Gamma", "Gamma"
			default:
				if err := st.EditItemField(ctx, pids[0], "album", "Uno", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
				// Its file owes the strip of the group's id, which a write-back pays.
				specs[0].album, specs[0].mbReleaseGroup = "Uno", ""
				writeReleaseIDs(t, st, memberFile(t, st, pids[0]), model.ReleaseIDs{})
			}
			for _, when := range []string{how, "read again"} {
				for i, pid := range pids {
					if got, leaves := albumPIDByItem(t, st, pid), i == 0 && how == "its own song retitled"; (got == album) == leaves {
						t.Errorf("%s: song %d is on %s, off %s: want %v", when, i+1, got, album, leaves)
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
	if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Beta'")), map[string]string{"name": "The X"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
		if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "One"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
				model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
			if _, err := st.RenameEntity(ctx, kind, pid, fields, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
		if err := m.st.EditItemField(ctx, pid, "album", "Solo", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if err := st.EditItemField(ctx, pids[0], "album", "Solo", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rg, map[string]string{"mbid": group}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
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
					in := "rg:alfa\x1fone  One"
					if group != "" {
						in = "mbid:" + group + " " + group + " One"
					}
					if got, want := releaseState(t, m.st), "mbid:"+id+" "+id+" One in "+in; got != want {
						t.Errorf("given %s, the album is %q, want %q", id, got, want)
					}
				}
				m.want(t, "all given the one release", func(*trackSpec) {})
			})
		}
	}
}

// releaseState is each album's key, release id and title, with those of the group it is in, and the
// release ids folded into one that none is keyed on or holds itself.
func releaseState(t *testing.T, st *Store) string {
	t.Helper()
	return scalarStr(t, st, `SELECT GROUP_CONCAT(line, ', ') FROM (SELECT al.match_key || ' ' || COALESCE(al.mbid, '') || ' ' || al.title || ' in ' || rg.match_key || ' ' || COALESCE(rg.mbid, '') || ' ' || rg.title
			AS line FROM album al JOIN release_group rg ON rg.id = al.release_group_id ORDER BY al.id)`) +
		scalarStr(t, st, `SELECT COALESCE(GROUP_CONCAT(' and by a fold ' || f.key, ''), '') FROM entity_fold f JOIN album al ON al.pid = f.entity_pid
			WHERE f.entity_type = 'album' AND f.key LIKE 'mbid:%' AND (f.key = al.match_key OR f.key = 'mbid:' || al.mbid)`)
}

// TestAMergedAlbumPartlyGivenAReleaseEndsTheSameInAnyOrder: another program gives a release id to
// one of a merged album's own songs and to the song merged into it. Whichever is read first, the
// two are the album of that release and the other song keeps the album it was on.
func TestAMergedAlbumPartlyGivenAReleaseEndsTheSameInAnyOrder(t *testing.T) {
	t.Parallel()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"
	for _, order := range [][]int{{0, 2}, {2, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
			for _, i := range order {
				m.specs[i].mbRelease, m.specs[i].content = x, m.specs[i].content+"a"
				putTrack(t, m.st, m.lib.ID, m.specs[i])
			}
			for _, when := range []string{"given the release", "read again"} {
				release := albumPIDByItem(t, m.st, m.pids[0])
				if got := scalarStr(t, m.st, "SELECT match_key FROM album WHERE pid = ?", string(release)); release == m.album || got != "mbid:"+x {
					t.Errorf("%s: the album's own song is on %s, keyed %q, want the release's", when, release, got)
				}
				if a, b := albumPIDByItem(t, m.st, m.pids[1]), albumPIDByItem(t, m.st, m.pids[2]); a != m.album || b != release {
					t.Errorf("%s: the song without an id is on %s and the merged one on %s, want %s and %s", when, a, b, m.album, release)
				}
				if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM entity_fold WHERE key = ?", "mbid:"+x); n != 0 {
					t.Errorf("%s: the release leads to the first album by a fold as well", when)
				}
				for _, i := range order {
					m.specs[i].content += "b"
					putTrack(t, m.st, m.lib.ID, m.specs[i])
				}
			}
			assertVerifyClean(t, m.st)
		})
	}
}

// TestAMergedSongsReleaseLeadsToItsAlbum: the release id of a merged album is in every file, and
// another program gives the album's own songs another. The album goes with them, and the song
// merged into it stays, whose file names the first id still: that id leads to the album from then
// on, for a new file that names it and for the song under any title.
func TestAMergedSongsReleaseLeadsToItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04"
	m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
	if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": x}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	read := func(i int, change func(s *trackSpec)) {
		t.Helper()
		change(&m.specs[i])
		m.specs[i].content += "a"
		putTrack(t, m.st, m.lib.ID, m.specs[i])
	}
	for i := range m.specs {
		read(i, func(s *trackSpec) { s.mbRelease = x })
	}
	for _, i := range []int{0, 1} {
		read(i, func(s *trackSpec) { s.mbRelease = y })
	}
	if got := scalarStr(t, m.st, "SELECT mbid FROM album WHERE pid = ?", string(m.album)); got != y {
		t.Fatalf("the album has the id %q, want %s", got, y)
	}
	late := xTrack("Delta", "Late", "9")
	late.mbRelease = x
	if got := albumPIDByItem(t, m.st, putTrack(t, m.st, m.lib.ID, late).ItemPID); got != m.album {
		t.Errorf("a new file naming the first id is on %s, want %s", got, m.album)
	}
	read(2, func(s *trackSpec) { s.album = "Three" })
	m.want(t, "the merged song retitled", func(*trackSpec) {})
}

// TestAnAlbumLeftUnderAFoldOfItsReleaseTakesIt: a catalog from before albums followed their files in
// any order has an album whose every file names a release, which it knows by a fold alone. The
// first file read again gives it the release, whichever that is, and it is the album it was.
func TestAnAlbumLeftUnderAFoldOfItsReleaseTakesIt(t *testing.T) {
	t.Parallel()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"
	for _, song := range []int{0, 1} {
		t.Run(fmt.Sprint("song ", song+1), func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
			for _, stmt := range []string{
				"UPDATE file SET release_mbid = '" + x + "'",
				"INSERT INTO entity_fold(entity_type, key, entity_pid, created_at, name) VALUES ('album', 'mbid:" + x + "', '" + string(m.album) + "', 1, 'One Bonus')",
			} {
				if _, err := m.st.wdb().ExecContext(context.Background(), stmt); err != nil {
					t.Fatal(err)
				}
			}
			for i := range m.specs {
				m.specs[i].mbRelease = x
			}
			m.specs[song].content += "a"
			putTrack(t, m.st, m.lib.ID, m.specs[song])
			if got := releaseState(t, m.st); got != "mbid:"+x+" "+x+" One in rg:alfa\x1fone  One" {
				t.Errorf("the album is %q, want One known by the release", got)
			}
			m.want(t, "read again", func(*trackSpec) {})
		})
	}
}

// TestAMergedAlbumGivenAnotherIDByHandFollowsItsFiles: an album keyed on the release its files
// brought was given another id by hand, which was written into them. Another program then gives
// them all a third. The album has it, whether its own songs or the one merged into it are read first.
func TestAMergedAlbumGivenAnotherIDByHandFollowsItsFiles(t *testing.T) {
	t.Parallel()
	const byHand, x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"
	for _, order := range [][]int{{0, 1, 2}, {2, 0, 1}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, "ids in its files", func(*trackSpec) {})
			if _, err := m.st.EditEntityFields(context.Background(), model.MergeAlbum, m.album, map[string]string{"mbid": byHand}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{byHand, x} {
				for _, i := range order {
					m.specs[i].mbRelease, m.specs[i].content = id, m.specs[i].content+"a"
					putTrack(t, m.st, m.lib.ID, m.specs[i])
				}
			}
			if got := releaseState(t, m.st); got != "mbid:"+x+" "+x+" One in rg:alfa\x1fone  One" {
				t.Errorf("the album is %q, want One known by the release its files name", got)
			}
			if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM entity_curation WHERE entity_type = 'album' AND field = 'mbid'"); n != 0 {
				t.Errorf("%d rows say who gave the album the id it had", n)
			}
			m.want(t, "given a third id", func(*trackSpec) {})
		})
	}
}

// TestAReleaseASongWasTakenOffLeadsNowhere: an edit took a song off its release and gave it an album
// of another title, and its file names the release until it is written. The release's other song is
// given another by the program that tags them, and so are the other songs of the album. The first
// release is not the album's: a file that comes naming it starts one.
func TestAReleaseASongWasTakenOffLeadsNowhere(t *testing.T) {
	t.Parallel()
	const x, y, z = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f05"
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Beta", "Gone", "3"), xTrack("Beta", "Gone", "4")}
	specs[2].mbRelease, specs[3].mbRelease = x, x
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if err := st.EditItemFields(ctx, pids[3], map[string]string{"album": "Bonus"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[3])); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{y, y, z} {
		specs[i].mbRelease, specs[i].content = id, specs[i].content+"a"
		putTrack(t, st, lib.ID, specs[i])
	}
	// The album's own songs come to one more release, once the first is nobody's.
	for i := range 2 {
		specs[i].mbRelease, specs[i].content = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f06", specs[i].content+"a"
		putTrack(t, st, lib.ID, specs[i])
	}
	if got := scalarStr(t, st, "SELECT match_key FROM album WHERE pid = ?", string(album)); got != "mbid:6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f06" || albumPIDByItem(t, st, pids[3]) != album {
		t.Fatalf("the album is keyed %q, or lost the song; the test's premise is gone", got)
	}
	late := xTrack("Beta", "Gone", "9")
	late.mbRelease = x
	if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, late).ItemPID); got == album {
		t.Error("a file naming the release the song was taken off joined the album")
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumOfMergedSongsAloneTakesTheirRelease: the album's own song is in the trash, which leaves
// those merged into it from other albums. Another program gives their files one release, with its
// group's id or without. Whichever is read first, the album has the release and is the one it was.
func TestAnAlbumOfMergedSongsAloneTakesTheirRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	for _, group := range []string{"", g} {
		for _, order := range [][]int{{1}, {1, 2}, {2, 1}} {
			t.Run(fmt.Sprintf("%v, group %q", order, group), func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Bonus", "2"), xTrack("Gamma", "Extra", "3")}[:len(order)+1]
				var pids []model.PID
				for _, s := range specs {
					pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
				}
				album := albumPIDByItem(t, st, pids[0])
				for _, pid := range pids[1:] {
					if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pid)); err != nil {
						t.Fatal(err)
					}
				}
				trashFile(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[0].path)))
				for _, i := range order {
					specs[i].mbRelease, specs[i].mbReleaseGroup, specs[i].content = x, group, specs[i].content+"a"
					putTrack(t, st, lib.ID, specs[i])
				}
				want := "mbid:" + x + " " + x + " One in rg:alfa\x1fone  One"
				if group != "" {
					want = "mbid:" + x + " " + x + " One in mbid:" + g + " " + g + " One"
				}
				for _, when := range []string{"given the release", "read again"} {
					for _, i := range order {
						if got := albumPIDByItem(t, st, pids[i]); got != album {
							t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
						}
					}
					if got := releaseState(t, st); got != want {
						t.Errorf("%s: the album is %q, want %q", when, got, want)
					}
					for _, i := range order {
						specs[i].content += "b"
						putTrack(t, st, lib.ID, specs[i])
					}
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// TestAnIdentifiedAlbumOfMergedSongsAloneTakesAnother: the song that brought an album its release id
// is in the trash, and another program gives the files of those merged into it another release. The
// album is known by that one and in the group it was, whichever is read first.
func TestAnIdentifiedAlbumOfMergedSongsAloneTakesAnother(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04"
	for _, order := range [][]int{{1, 2}, {2, 1}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Bonus", "2"), xTrack("Gamma", "Extra", "3")}
			specs[0].mbRelease = x
			var pids []model.PID
			for _, s := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			for _, pid := range pids[1:] {
				if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pid)); err != nil {
					t.Fatal(err)
				}
			}
			trashFile(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE display_path = ?", specs[0].path)))
			for range 2 {
				for _, i := range order {
					specs[i].mbRelease, specs[i].content = y, specs[i].content+"a"
					putTrack(t, st, lib.ID, specs[i])
				}
				for _, i := range order {
					if got := albumPIDByItem(t, st, pids[i]); got != album {
						t.Errorf("song %d is on %s, want %s", i+1, got, album)
					}
				}
				if got, want := releaseState(t, st), "mbid:"+y+" "+y+" One in rg:alfa\x1fone  One"; got != want {
					t.Errorf("the album is %q, want %q", got, want)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAMergedAlbumCorrectedByHandTakesARelease: a merged album is known by the release in its own
// songs' files. That is corrected by hand and written to them, and then another program gives them
// a third. The album goes with them each time, and the song merged into it stays on it.
func TestAMergedAlbumCorrectedByHandTakesARelease(t *testing.T) {
	t.Parallel()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04"
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			m := newMergedAlbum(t, "ids in its files", func(*trackSpec) {})
			if _, err := m.st.EditEntityFields(context.Background(), model.MergeAlbum, m.album, map[string]string{"mbid": x}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{x, y, y} {
				for _, i := range order {
					m.specs[i].mbRelease, m.specs[i].content = id, m.specs[i].content+"a"
					putTrack(t, m.st, m.lib.ID, m.specs[i])
				}
				wantOneAlbum(t, m.st, m.album, m.pids, 1, 2) // the merged song's group stays, empty
				if got := scalarStr(t, m.st, "SELECT mbid FROM album"); got != id {
					t.Errorf("the album has the id %q, want %q", got, id)
				}
			}
			assertVerifyClean(t, m.st)
		})
	}
}

// TestAnAlbumRetitledBesideItsSiblingIsItsSongs: a release group with an id holds two albums of one
// title, and their files name the group. A song of the first was organized into a folder of its
// own, and the files of that album were retitled by hand since. One of them is given a release:
// that song goes, and the album stays with the rest, and follows them when they are retitled.
func TestAnAlbumRetitledBesideItsSiblingIsItsSongs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	st, lib := entityFixture(t)
	var specs []trackSpec
	var pids []model.PID
	for _, at := range []string{"A/1", "A/2", "A/3", "B/1"} {
		s := xTrack("Alfa", "One", at)
		s.path = "/lib/" + at + ".flac"
		specs, pids = append(specs, s), append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	group := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": g},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	read := func(change func(*trackSpec), songs ...int) {
		t.Helper()
		for _, i := range songs {
			change(&specs[i])
			specs[i].content += "a"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	read(func(s *trackSpec) { s.mbReleaseGroup = g }, 0, 1, 2, 3)
	album := albumPIDByItem(t, st, pids[0])
	organizeMove(t, st, specs[2].path, "/lib/C/3.flac")
	specs[2].path = "/lib/C/3.flac"
	read(func(s *trackSpec) { s.album = "Remaster" }, 0, 1, 2)
	wantTitle := func(when, want string) {
		t.Helper()
		for _, i := range []int{1, 2} {
			if got := albumPIDByItem(t, st, pids[i]); got != album {
				t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
			}
		}
		if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != want {
			t.Errorf("%s: the album is called %q, want %q", when, got, want)
		}
	}
	wantTitle("retitled", "Remaster")
	read(func(s *trackSpec) { s.album = "Second Remaster" }, 0, 1, 2)
	wantTitle("retitled again", "Second Remaster")
	read(func(s *trackSpec) { s.mbRelease = x }, 0)
	wantTitle("one song given a release", "Second Remaster")
	if got := scalarStr(t, st, "SELECT match_key FROM album WHERE pid = ?", string(albumPIDByItem(t, st, pids[0]))); got != "mbid:"+x {
		t.Errorf("the song given a release is on the album keyed %q, want the release's", got)
	}
	assertVerifyClean(t, st)
}

// TestAnIDNoFileNamesLeadsNowhere: every file of a merged album goes from one release, or release
// group, to another. Whichever is read first, the id they named before leads to no album from then
// on, and a new file that names it starts its own.
func TestAnIDNoFileNamesLeadsNowhere(t *testing.T) {
	t.Parallel()
	const x, y, g, h = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0d"
	for _, tc := range []struct{ name, was, group string }{{"a release", x, ""}, {"a group", "", g}} {
		for _, order := range [][]int{{0, 1, 2}, {2, 0, 1}} {
			t.Run(fmt.Sprintf("%s, %v", tc.name, order), func(t *testing.T) {
				t.Parallel()
				m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
				if tc.was != "" {
					if _, err := m.st.EditEntityFields(context.Background(), model.MergeAlbum, m.album, map[string]string{"mbid": tc.was}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
						t.Fatal(err)
					}
				}
				read := func(release, group string) {
					t.Helper()
					for _, i := range order {
						m.specs[i].mbRelease, m.specs[i].mbReleaseGroup, m.specs[i].content = release, group, m.specs[i].content+"a"
						putTrack(t, m.st, m.lib.ID, m.specs[i])
					}
				}
				read(tc.was, tc.group)
				read(y, h)
				for i, pid := range m.pids {
					if got := albumPIDByItem(t, m.st, pid); got != m.album {
						t.Errorf("song %d is on %s, want %s", i+1, got, m.album)
					}
				}
				if got := scalarStr(t, m.st, "SELECT COALESCE(GROUP_CONCAT(key), '') FROM entity_fold WHERE entity_type = 'album' AND key LIKE '%mbid:%'"); got != "" {
					t.Errorf("the ids %q still lead to the album", got)
				}
				s := xTrack("Alfa", "One Bonus", "9")
				s.mbRelease, s.mbReleaseGroup = tc.was, tc.group
				if tc.was != "" {
					if got := albumPIDByItem(t, m.st, putTrack(t, m.st, m.lib.ID, s).ItemPID); got == m.album {
						t.Error("a new file naming the id is on the album")
					}
				}
				assertVerifyClean(t, m.st)
			})
		}
	}
}

// TestAMergeNamesTheFoldOfItsGroup: the files of an album name its release group, as a match writes
// it, and the album is merged into another. The keys the merge names are all there is to forget,
// though the files name the group no more by then: once they are, the songs go back when read.
func TestAMergeNamesTheFoldOfItsGroup(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{true, false} {
		t.Run(fmt.Sprintf("named still %v", named), func(t *testing.T) {
			t.Parallel()
			testAMergeNamesTheFoldOfItsGroup(t, named)
		})
	}
}

func testAMergeNamesTheFoldOfItsGroup(t *testing.T, named bool) {
	ctx := context.Background()
	const g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "Two", "3")}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	group := model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE title = 'One'"))
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": g},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	read := func(songs ...int) {
		t.Helper()
		for _, i := range songs {
			specs[i].content += "a"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	specs[0].mbReleaseGroup, specs[1].mbReleaseGroup = g, g
	read(0, 1)
	two := albumPIDByItem(t, st, pids[2])
	rep, err := st.MergeEntity(ctx, model.MergeAlbum, two, albumPIDByItem(t, st, pids[0]))
	if err != nil {
		t.Fatal(err)
	}
	read(0, 1, 2)
	wantOneAlbum(t, st, two, pids, 1, 2)
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_fold WHERE entity_type = 'album'"); n != len(rep.Folds) {
		t.Errorf("the merge named %q, and there are %d folds", rep.Folds, n)
	}
	if !named {
		specs[0].mbReleaseGroup, specs[1].mbReleaseGroup = "", ""
		read(0, 1)
	}
	if err := st.UnfoldEntity(ctx, model.MergeAlbum, rep.Folds...); err != nil {
		t.Fatal(err)
	}
	read(0, 1, 2)
	if one := albumPIDByItem(t, st, pids[0]); one == two || albumPIDByItem(t, st, pids[1]) != one || albumPIDByItem(t, st, pids[2]) != two {
		t.Errorf("the songs did not go back: %s", releaseState(t, st))
	}
	assertVerifyClean(t, st)
}

// TestAReleaseGroupKeepsItsPIDUnderNewIDs: an album is given a release and its group by another
// program, or a new title where a release keys it. Its release group is the one it was, whichever
// song is read first, those merged into the album included.
func TestAReleaseGroupKeepsItsPIDUnderNewIDs(t *testing.T) {
	t.Parallel()
	const x, g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	for how, change := range map[string]func(*trackSpec){
		"given ids": func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = x, g },
		"retitled":  func(s *trackSpec) { s.album = "Uno" },
	} {
		for _, order := range [][]int{{0, 1, 2, 3}, {2, 3, 0, 1}} {
			t.Run(fmt.Sprintf("%s, %v", how, order), func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Bonus", "2"), xTrack("Beta", "Bonus", "3"), xTrack("Beta", "Bonus", "4")}
				specs[0].mbRelease = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
				var pids []model.PID
				for _, s := range specs {
					pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
				}
				album := albumPIDByItem(t, st, pids[0])
				groupOf := func() string {
					return scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(album))
				}
				group := groupOf()
				if _, err := st.MergeEntity(context.Background(), model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
					t.Fatal(err)
				}
				for _, i := range order {
					if how == "given ids" || i == 0 {
						change(&specs[i])
						specs[i].content += "a"
						putTrack(t, st, lib.ID, specs[i])
					}
				}
				for i, pid := range pids {
					if got := albumPIDByItem(t, st, pid); got != album {
						t.Errorf("song %d is on %s, want %s", i+1, got, album)
					}
				}
				if got := groupOf(); got != group {
					t.Errorf("the album is in the group %s, want %s: %s", got, group, releaseState(t, st))
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// TestAnOrganizedSongsGroupLeadsNowhereOnceUnnamed: the files of an album name its release group, and
// one was organized into a folder of its own. All are given a release and no group. Whichever is
// read first, the group's id leads to the album in no folder.
func TestAnOrganizedSongsGroupLeadsNowhereOnceUnnamed(t *testing.T) {
	t.Parallel()
	const y, g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One", "3")}
			var pids []model.PID
			for i := range specs {
				specs[i].mbReleaseGroup = g
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			organizeMove(t, st, specs[2].path, "/lib/Alfa/3.flac")
			specs[2].path = "/lib/Alfa/3.flac"
			for _, i := range order {
				specs[i].mbRelease, specs[i].mbReleaseGroup, specs[i].content = y, "", specs[i].content+"a"
				putTrack(t, st, lib.ID, specs[i])
			}
			for i, pid := range pids {
				if got := albumPIDByItem(t, st, pid); got != album {
					t.Errorf("song %d is on %s, want %s", i+1, got, album)
				}
			}
			if got := scalarStr(t, st, "SELECT COALESCE(GROUP_CONCAT(key), '') FROM entity_fold WHERE entity_type = 'album' AND key LIKE '%mbid:%'"); got != "" {
				t.Errorf("the ids %q still lead to the album", got)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAWrittenFileNamesItsOldReleaseNoMore: an album went to another release with its own songs, and
// the song merged into it named the first still. A write-back puts the album's id in that one's
// file too. The first leads to no album from then on.
func TestAWrittenFileNamesItsOldReleaseNoMore(t *testing.T) {
	t.Parallel()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04"
	m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
	if _, err := m.st.EditEntityFields(context.Background(), model.MergeAlbum, m.album, map[string]string{"mbid": x}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		id    string
		songs []int
	}{{x, []int{0, 1, 2}}, {y, []int{0, 1}}} {
		for _, i := range step.songs {
			m.specs[i].mbRelease, m.specs[i].content = step.id, m.specs[i].content+"a"
			putTrack(t, m.st, m.lib.ID, m.specs[i])
		}
	}
	leads := func() int { return scalarInt(t, m.st, "SELECT COUNT(*) FROM entity_fold WHERE key = ?", "mbid:"+x) }
	if leads() != 1 {
		t.Fatal("the release the merged song names does not lead to the album; the test's premise is gone")
	}
	writeReleaseIDs(t, m.st, memberFile(t, m.st, m.pids[2]), model.ReleaseIDs{Release: y})
	if leads() != 0 {
		t.Error("the release no file names leads to the album still")
	}
	wantOneAlbum(t, m.st, m.album, m.pids, 1, 2)
	assertVerifyClean(t, m.st)
}

// TestAClearedIDIsNotFoldedBack: an album's release id is cleared and the files not written, so they
// owe its strip. The song merged into it stops naming another release, and what that one led by goes.
// The cleared id leads nowhere still.
func TestAClearedIDIsNotFoldedBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04"
	m := newMergedAlbum(t, "no ids", func(*trackSpec) {})
	edit := func(id string) {
		t.Helper()
		if _, err := m.st.EditEntityFields(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": id}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string, songs ...int) {
		t.Helper()
		for _, i := range songs {
			m.specs[i].mbRelease, m.specs[i].content = id, m.specs[i].content+"a"
			putTrack(t, m.st, m.lib.ID, m.specs[i])
		}
	}
	edit(x)
	read(x, 0, 1, 2)
	read(y, 0, 1)
	edit("")
	if n := scalarInt(t, m.st, "SELECT COUNT(*) FROM entity_fold WHERE key = ? AND named = 1", "mbid:"+x); n != 1 {
		t.Fatal("the release the merged song names does not lead to the album; the test's premise is gone")
	}
	read("", 2)
	wantOneAlbum(t, m.st, m.album, m.pids, 1, 2)
	if got := scalarStr(t, m.st, "SELECT COALESCE(GROUP_CONCAT(key), '') FROM entity_fold WHERE entity_type = 'album' AND key LIKE 'mbid:%'"); got != "" {
		t.Errorf("the ids %q lead to the album, want none", got)
	}
	assertVerifyClean(t, m.st)
}

// TestATitleNoSongHasLeadsNowhere: an album spans two folders and all of it is given another title twice, and
// then one song of the second folder gets the first of those back. No other song has it, so that
// one goes to an album of its own, whichever folder it is in.
func TestATitleNoSongHasLeadsNowhere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"
	for _, song := range []int{0, 2} {
		t.Run(fmt.Sprintf("song %d", song+1), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var pids []model.PID
			for _, at := range []string{"A/1", "A/2", "B/3", "B/4"} {
				s := xTrack("Alfa", "One", at)
				s.path, s.mbRelease = "/lib/"+at+".flac", x
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			for _, pid := range pids {
				writeReleaseIDs(t, st, memberFile(t, st, pid), model.ReleaseIDs{})
			}
			for _, title := range []string{"Two", "Three"} {
				if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": title}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
			}
			if got := scalarStr(t, st, "SELECT GROUP_CONCAT(DISTINCT al.title) FROM track t JOIN album al ON al.id = t.album_id"); got != "Three" {
				t.Fatalf("the songs are on %q, want Three", got)
			}
			if err := st.EditItemFields(ctx, pids[song], map[string]string{"album": "Two"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if got := scalarStr(t, st, "SELECT al.title FROM track t JOIN album al ON al.id = t.album_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(pids[song])); got != "Two" {
				t.Errorf("the song given the album Two is on %q", got)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestARenameIntoAnAlbumFoldsTheIDsItBrings: an album whose files name a release is renamed onto the
// names of another. The two are one, and the release leads there at once, not from the next read of
// a file that names it.
func TestARenameIntoAnAlbumFoldsTheIDsItBrings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"
	st, lib := entityFixture(t)
	one, two := xTrack("Alfa", "One", "1"), xTrack("Alfa", "Two", "2")
	one.path, two.path = "/lib/A/1.flac", "/lib/A/2.flac"
	pids := []model.PID{putTrack(t, st, lib.ID, one).ItemPID, putTrack(t, st, lib.ID, two).ItemPID}
	from := albumPIDByItem(t, st, pids[1])
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, from, map[string]string{"mbid": x}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	two.mbRelease, two.content = x, "tagged"
	putTrack(t, st, lib.ID, two)
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, from, map[string]string{"album": "One"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	album := albumPIDByItem(t, st, pids[0])
	wantOneAlbum(t, st, album, pids, 1, 1)
	led := two
	led.path, led.essence, led.content, led.title, led.album = "/lib/B/3.flac", "e3", "c3", "Song 3", "One"
	if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, led).ItemPID); got != album {
		t.Errorf("a new file naming the release is on %s, want %s", got, album)
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumTakesItsGroupsFolderFromAFold: a song whose file names a matched release group was merged
// into another album, and the group was retitled since. An album beside it in the folder, whose file
// names no group, is given that title, and is the group's album there from then on. The merged song
// goes to it at once, not when it is next read. One the id of a locked album holds stays.
func TestAnAlbumTakesItsGroupsFolderFromAFold(t *testing.T) {
	t.Parallel()
	for _, locked := range []bool{false, true} {
		t.Run(fmt.Sprintf("locked %v", locked), func(t *testing.T) {
			t.Parallel()
			testAnAlbumTakesItsGroupsFolderFromAFold(t, locked)
		})
	}
}

func testAnAlbumTakesItsGroupsFolderFromAFold(t *testing.T, locked bool) {
	ctx := context.Background()
	const g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Old", "2"), xTrack("Beta", "New", "3"), xTrack("Beta", "Old", "4")}
	for i, at := range []string{"A/1", "B/2", "B/3", "C/4"} {
		specs[i].path = "/lib/" + at + ".flac"
	}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	group := model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE title = 'Old'"))
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": g},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	specs[1].mbReleaseGroup, specs[1].content = g, "matched"
	putTrack(t, st, lib.ID, specs[1])
	one := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, one, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	if locked {
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, one, map[string]string{"mbid": "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	for i := range specs {
		specs[i].preserveLocks = true
	}
	for _, i := range []int{3, 2} {
		specs[i].album, specs[i].content = "Hits", "retitled"
		putTrack(t, st, lib.ID, specs[i])
	}
	for _, when := range []string{"retitled", "read again"} {
		if merged, beside := albumPIDByItem(t, st, pids[1]), albumPIDByItem(t, st, pids[2]); (merged == one) != locked || (merged == beside) == locked {
			t.Errorf("%s: the merged song is on %s and the one beside it on %s (the first album is %s)", when, merged, beside, one)
		}
		for i := range specs {
			specs[i].content += "b"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	assertVerifyClean(t, st)
}

// TestARestoredSongKeepsTheReleaseItComesBackWith: a song goes to the trash, and its album is given
// another release while it is there. It comes back naming the first, is on the album, and stays
// there when it is read again.
func TestARestoredSongKeepsTheReleaseItComesBackWith(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f03", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f04"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	var pids []model.PID
	for i := range specs {
		specs[i].mbRelease = x
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	trashFile(t, st, memberFile(t, st, pids[1]))
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": y}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	specs[0].mbRelease, specs[0].content = y, "written"
	putTrack(t, st, lib.ID, specs[0])
	for _, when := range []string{"back", "read again"} {
		specs[1].content += "a"
		putTrack(t, st, lib.ID, specs[1])
		for i, pid := range pids {
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Errorf("%s: song %d is on %s, want %s", when, i+1, got, album)
			}
		}
	}
	assertVerifyClean(t, st)
}

// TestAnOrganizedSongTakesItsNamesAlong: two songs of a merged album share a folder under titles of
// their own, which folds keep there. One is organized into another folder. The title it had is no
// word for the first folder any more, while that of the song still there is.
func TestAnOrganizedSongTakesItsNamesAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Bonus", "2"), xTrack("Beta", "Bonus", "3")}
	for i, at := range []string{"A/1", "B/2", "B/3"} {
		specs[i].path = "/lib/" + at + ".flac"
	}
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, album, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	for i, artist := range map[int]string{1: "Gamma", 2: "Delta"} {
		specs[i].artist, specs[i].content = artist, "renamed"
		putTrack(t, st, lib.ID, specs[i])
	}
	folds := func(artist, folder string) int {
		return scalarInt(t, st, "SELECT COUNT(*) FROM entity_fold WHERE entity_type = 'album' AND key LIKE ? AND key LIKE ?", "al:rg:"+artist+"%", "%"+folder)
	}
	if folds("gamma", "lib b") != 1 || folds("delta", "lib b") != 1 {
		t.Fatal("no fold keeps the merged songs under their new artists; the test's premise is gone")
	}
	organizeMove(t, st, specs[1].path, "/lib/C/2.flac")
	if folds("gamma", "lib b") != 0 || folds("delta", "lib b") != 1 {
		t.Errorf("folds of the first folder: %d of the song that went and %d of the one still there, want 0 and 1", folds("gamma", "lib b"), folds("delta", "lib b"))
	}
	for i, pid := range pids {
		if got := albumPIDByItem(t, st, pid); got != album {
			t.Errorf("song %d is on %s, want %s", i+1, got, album)
		}
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumTakesTheTitleOfTheSongsThatComeToIt: the songs an album was keyed by are in the trash,
// and one merged into it is all it has. New files come that name its release under another title.
// The album is called that at once, not from the next time one of them is read.
func TestAnAlbumTakesTheTitleOfTheSongsThatComeToIt(t *testing.T) {
	t.Parallel()
	m := newMergedAlbum(t, "ids in its files", func(*trackSpec) {})
	m.trash(t, 0)
	m.trash(t, 1)
	come := xTrack("Alfa", "One Deluxe", "9")
	come.mbRelease = m.specs[0].mbRelease
	pid := putTrack(t, m.st, m.lib.ID, come).ItemPID
	for _, when := range []string{"come", "read again"} {
		if got := albumPIDByItem(t, m.st, pid); got != m.album {
			t.Fatalf("%s: the new song is on %s, want %s", when, got, m.album)
		}
		if got := scalarStr(t, m.st, "SELECT title FROM album WHERE pid = ?", string(m.album)); got != "One Deluxe" {
			t.Errorf("%s: the album is called %q, want One Deluxe", when, got)
		}
		come.content += "a"
		putTrack(t, m.st, m.lib.ID, come)
	}
	assertVerifyClean(t, m.st)
}

// TestASongThatLeavesTakesItsFoldAlong: a song merged into an album was given another artist since,
// and a fold of those names keeps it there. A write puts the id of another album's release group in
// its file, and it goes to that album. The first one answers for its names no more.
func TestASongThatLeavesTakesItsFoldAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const g = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0c"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Beta", "Bonus", "2"), xTrack("Zed", "Other", "3")}
	specs[2].path = "/lib/Bonus/3.flac"
	var pids []model.PID
	for _, s := range specs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	one, other := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[2])
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, one, albumPIDByItem(t, st, pids[1])); err != nil {
		t.Fatal(err)
	}
	specs[1].artist, specs[1].content = "Gamma", "retagged"
	putTrack(t, st, lib.ID, specs[1])
	folds := func() int {
		return scalarInt(t, st, "SELECT COUNT(*) FROM entity_fold WHERE entity_type = 'album' AND key LIKE 'al:rg:gamma%'")
	}
	if got := albumPIDByItem(t, st, pids[1]); got != one || folds() != 1 {
		t.Fatalf("the retagged song is on %s with %d folds of its names, want %s and one", got, folds(), one)
	}
	group := model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(other)))
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": g}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	writeReleaseIDs(t, st, memberFile(t, st, pids[1]), model.ReleaseIDs{Group: g})
	if got := albumPIDByItem(t, st, pids[1]); got != other {
		t.Fatalf("the song is on %s, want the album of the group its file names, %s", got, other)
	}
	if n := folds(); n != 0 {
		t.Errorf("the album it left has %d folds of its names still", n)
	}
	assertVerifyClean(t, st)
}

// TestAMergesFoldGivesWayToTheReleasesOwnAlbum: an album of one release had a song of another merged
// into it, and answers to that release by the merge's fold. One of its own songs is given that
// release. The two are the release's album, the other own song keeps the first, and the fold is gone.
func TestAMergesFoldGivesWayToTheReleasesOwnAlbum(t *testing.T) {
	t.Parallel()
	m := newMergedAlbum(t, "ids in all", func(*trackSpec) {})
	release := m.specs[2].mbRelease
	folds := func() int {
		return scalarInt(t, m.st, "SELECT COUNT(*) FROM entity_fold WHERE key = ?", "mbid:"+release)
	}
	if folds() != 1 {
		t.Fatal("the merge left no fold of the release; the test's premise is gone")
	}
	m.specs[0].mbRelease, m.specs[0].content = release, "tagged"
	putTrack(t, m.st, m.lib.ID, m.specs[0])
	to := albumPIDByItem(t, m.st, m.pids[0])
	if to == m.album || albumPIDByItem(t, m.st, m.pids[2]) != to || albumPIDByItem(t, m.st, m.pids[1]) != m.album {
		t.Errorf("the songs are on %s", releaseState(t, m.st))
	}
	if n := folds(); n != 0 {
		t.Errorf("the first album answers to the release by %d folds still", n)
	}
	assertVerifyClean(t, m.st)
}
