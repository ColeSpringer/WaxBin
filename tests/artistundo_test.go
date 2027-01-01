package tests

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
)

// TestAnArtistUndoneByAReviewKeepsTheirIdentity: a file with an artist and no album artist is
// approved to another artist, and the approval is undone, both written to the file. The artist keeps
// their pid, star and MusicBrainz id, and reading the file again changes nothing.
func TestAnArtistUndoneByAReviewKeepsTheirIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const mbid = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2faa"
	for _, c := range []struct {
		name                string
		compilation         bool
		artist, albumArtist string
		dj                  bool // the album artist is somebody else, who keeps their own row
	}{
		{"plain", false, "New", "New", false},
		{"a guest in the approved artist", false, "New feat. Guest", "New", false},
		{"flagged a compilation", true, "New", "New", false},
		{"somebody else's album", false, "New", "DJ X", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			path := filepath.Join(root, "a", "1.mp3")
			writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 1", Artist: "Old", Album: "Upload", Track: 1,
				Compilation: c.compilation, Audio: testaudio.AudioWithSeed(1)}))
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			pid := itemPIDByTitle(t, ctx, lib, "Song 1")
			star := func(artist model.PID) {
				t.Helper()
				if _, err := lib.SetEntityStar(ctx, "", model.MergeArtist, artist, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			old := artistPIDByName(t, ctx, db, "Old")
			star(old)
			if _, err := lib.EditEntity(ctx, model.MergeArtist, old, map[string]string{"mbid": mbid}, waxbin.EntityEditOptions{}); err != nil {
				t.Fatal(err)
			}
			edit := func(artist, albumArtist string) {
				t.Helper()
				if err := lib.EditFields(ctx, pid, map[string]string{"artist": artist, "album_artist": albumArtist}, waxbin.EditOptions{WriteBack: true}); err != nil && !idsKeptOut(err) {
					t.Fatal(err)
				}
			}
			const identityQ = `SELECT a.name || ' ' || COALESCE(a.mbid, '-') || ' starred=' || EXISTS(SELECT 1 FROM entity_play_state es
				WHERE es.entity_type = 'artist' AND es.entity_id = a.id AND es.starred_at IS NOT NULL) FROM artist a WHERE a.pid = ?`
			edit(c.artist, c.albumArtist)
			var dj model.PID
			if c.dj {
				dj = artistPIDByName(t, ctx, db, "DJ X")
				star(dj)
			}
			edit("Old", "")
			for _, when := range []string{"undone", "read again"} {
				v, err := lib.Get(ctx, pid)
				if err != nil {
					t.Fatal(err)
				}
				if c.dj {
					if got := catalogScalar[string](t, ctx, db, identityQ, string(dj)); got != "DJ X - starred=1" || v.ArtistPID == dj {
						t.Errorf("%s: the album artist cleared is %q (the song by %s), want DJ X with the star", when, got, v.ArtistPID)
					}
				} else if got := catalogScalar[string](t, ctx, db, identityQ, string(v.ArtistPID)); v.ArtistPID != old || got != "Old "+mbid+" starred=1" {
					t.Errorf("%s: the song is by %s (%s), want %s as they were", when, v.ArtistPID, got, old)
				}
				if tags := fileTags(t, ctx, path); tags.Artist != "Old" || tags.AlbumArtist != "" {
					t.Errorf("%s: the file says artist %q and album artist %q, want Old and none", when, tags.Artist, tags.AlbumArtist)
				}
				if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// artistLine is what the catalog holds of an artist, with how many items are by them.
func (m *identified) artistLine(t *testing.T, ctx context.Context, artist model.PID) string {
	t.Helper()
	return catalogScalar[string](t, ctx, m.db, `SELECT COALESCE((SELECT a.name || ' id ' || COALESCE(a.mbid, '-') ||
		' star ' || EXISTS(SELECT 1 FROM entity_play_state es WHERE es.entity_type = 'artist' AND es.entity_id = a.id AND es.starred_at IS NOT NULL) ||
		' pictures ' || (SELECT COUNT(*) FROM art_map am WHERE am.entity_type = 'artist' AND am.entity_id = a.id) ||
		' songs ' || (SELECT COUNT(*) FROM track t WHERE t.artist_id = a.id) FROM artist a WHERE a.pid = ?), 'gone')`, string(artist))
}

// by is the artist song i is by.
func (m *identified) by(t *testing.T, ctx context.Context, i int) model.PID {
	t.Helper()
	v, err := m.lib.Get(ctx, m.pids[i])
	if err != nil {
		t.Fatal(err)
	}
	return v.ArtistPID
}

// known gives an artist a star, a picture and an id by hand, which their files take.
func (m *identified) known(t *testing.T, ctx context.Context, artist model.PID, mbid string) {
	t.Helper()
	m.starArtist(t, ctx, artist)
	if err := m.lib.SetEntityArt(ctx, model.ArtArtist, artist, model.ArtRoleFront, coverPNG(t), waxbin.ArtEditOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.lib.EditEntity(ctx, model.MergeArtist, artist, map[string]string{"mbid": mbid}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (m *identified) starArtist(t *testing.T, ctx context.Context, artist model.PID) {
	t.Helper()
	if _, err := m.lib.SetEntityStar(ctx, "", model.MergeArtist, artist, true, nil); err != nil {
		t.Fatal(err)
	}
}

// credit gives songs an artist and an album artist in one call, or song by song.
func (m *identified) credit(t *testing.T, ctx context.Context, together bool, artists map[int][2]string) {
	t.Helper()
	var edits []model.ItemFieldEdit
	for i := range m.pids {
		if a, ok := artists[i]; ok {
			edits = append(edits, model.ItemFieldEdit{ItemPID: m.pids[i], Fields: map[string]string{"artist": a[0], "album_artist": a[1]}})
		}
	}
	for _, batch := range slices.Collect(slices.Chunk(edits, map[bool]int{true: len(edits), false: 1}[together])) {
		res, err := m.lib.EditItemsFields(ctx, batch, waxbin.EditOptions{WriteBack: true})
		if err != nil || len(res.WriteBackErrors) > 0 {
			t.Fatalf("edit = %+v (err %v)", res, err)
		}
	}
}

// listed reports whether the entities of a kind a host pages through hold one.
func (m *identified) listed(t *testing.T, ctx context.Context, kind read.EntityKind, pid model.PID) bool {
	t.Helper()
	page, err := m.lib.EntityPage(ctx, kind, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(page.Entities, func(e *read.EntityInfo) bool { return e.PID == pid })
}

const undoneID = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2faa"

// TestAnArtistApprovedToOneThatStandsIsUndone: every song of an artist is credited to another who has
// songs of their own, and the approval is undone. The artist is kept without a song in between, and has
// them back with the pid, star, picture and id. The other gained nothing but the songs.
func TestAnArtistApprovedToOneThatStandsIsUndone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "a", artist: "Old", album: "Upload"}, taggedSong{folder: "a", artist: "Old", album: "Upload"},
		taggedSong{folder: "b", artist: "New", albumArtist: "New", album: "Record"})
	was, standing := m.by(t, ctx, 0), m.by(t, ctx, 2)
	m.known(t, ctx, was, undoneID)
	m.credit(t, ctx, true, map[int][2]string{0: {"New", "New"}, 1: {"New", "New"}})
	m.twice(t, func(when string) {
		if got, want := m.artistLine(t, ctx, was), "Old id "+undoneID+" star 1 pictures 1 songs 0"; got != want {
			t.Errorf("approved, %s: the artist left is %q, want %q", when, got, want)
		}
		if got, want := m.artistLine(t, ctx, standing), "New id - star 0 pictures 0 songs 3"; got != want {
			t.Errorf("approved, %s: the other artist is %q, want %q", when, got, want)
		}
		if m.listed(t, ctx, read.EntityArtist, was) || !m.listed(t, ctx, read.EntityArtist, standing) {
			t.Errorf("approved, %s: the artist with no song is listed, or the other is not", when)
		}
	})
	m.credit(t, ctx, false, map[int][2]string{0: {"Old", ""}, 1: {"Old", ""}})
	m.twice(t, func(when string) {
		if got, want := m.artistLine(t, ctx, was), "Old id "+undoneID+" star 1 pictures 1 songs 2"; got != want {
			t.Errorf("undone, %s: the artist is %q, want %q", when, got, want)
		}
		if got, want := m.artistLine(t, ctx, standing), "New id - star 0 pictures 0 songs 1"; got != want {
			t.Errorf("undone, %s: the other artist is %q, want %q", when, got, want)
		}
	})
}

// TestTwoArtistsApprovedToOneNameAreUndone: two artists, one of them starred, are credited to one name
// nobody has in one call. Neither is renamed, so each is found again, whichever is undone first.
func TestTwoArtistsApprovedToOneNameAreUndone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"together", "the first first", "the second first"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "a", artist: "Guest", album: "Upload"}, taggedSong{folder: "a", artist: "Star", album: "Upload"})
			guest, star := m.by(t, ctx, 0), m.by(t, ctx, 1)
			m.known(t, ctx, star, undoneID)
			m.credit(t, ctx, true, map[int][2]string{0: {"New", "New"}, 1: {"New", "New"}})
			if a, b := m.by(t, ctx, 0), m.by(t, ctx, 1); a != b || a == guest || a == star {
				t.Errorf("approved: the songs are by %s and %s, want one artist who is neither %s nor %s", a, b, guest, star)
			}
			back := []map[int][2]string{{0: {"Guest", ""}}, {1: {"Star", ""}}}
			switch how {
			case "together":
				back = []map[int][2]string{{0: {"Guest", ""}, 1: {"Star", ""}}}
			case "the second first":
				slices.Reverse(back)
			}
			for _, songs := range back {
				m.credit(t, ctx, true, songs)
			}
			m.twice(t, func(when string) {
				if a, b := m.by(t, ctx, 0), m.by(t, ctx, 1); a != guest || b != star {
					t.Errorf("%s: the songs are by %s and %s, want %s and %s", when, a, b, guest, star)
				}
				if got, want := m.artistLine(t, ctx, star), "Star id "+undoneID+" star 1 pictures 1 songs 1"; got != want {
					t.Errorf("%s: the starred artist is %q, want %q", when, got, want)
				}
			})
		})
	}
}

// TestAnArtistRenamedByAnApprovalGoesHome: both songs of an artist are credited to a name nobody has,
// which renames the artist, and are credited back one at a time. The first finds an artist made for it.
// The last takes the name back for the artist it was, who takes the other in.
func TestAnArtistRenamedByAnApprovalGoesHome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "a", artist: "Old", album: "Upload A"}, taggedSong{folder: "b", artist: "Old", album: "Upload B"})
	was := m.by(t, ctx, 0)
	m.known(t, ctx, was, undoneID)
	m.credit(t, ctx, true, map[int][2]string{0: {"New", "New"}, 1: {"New", "New"}})
	if m.by(t, ctx, 0) != was || m.by(t, ctx, 1) != was {
		t.Fatal("the approval did not rename the artist; the test's premise is gone")
	}
	m.credit(t, ctx, false, map[int][2]string{0: {"Old", ""}, 1: {"Old", ""}})
	m.twice(t, func(when string) {
		if got, want := m.artistLine(t, ctx, was), "Old id "+undoneID+" star 1 pictures 1 songs 2"; got != want {
			t.Errorf("%s: the artist is %q, want %q", when, got, want)
		}
		if n := catalogScalar[int](t, ctx, m.db, "SELECT COUNT(*) FROM artist"); n != 1 {
			t.Errorf("%s: artists = %d, want one", when, n)
		}
	})
}

// TestANameLeftBareGivesWay: the songs of an artist are approved to a new name one at a time and undone,
// which leaves the name to an artist with no song and nothing of their own. Approved in one call then,
// the artist takes the name and the other goes.
func TestANameLeftBareGivesWay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "a", artist: "Old", album: "Upload A"}, taggedSong{folder: "b", artist: "Old", album: "Upload B"})
	was := m.by(t, ctx, 0)
	m.starArtist(t, ctx, was)
	approve := map[int][2]string{0: {"New", "New"}, 1: {"New", "New"}}
	m.credit(t, ctx, false, approve)
	bare := m.by(t, ctx, 0)
	m.credit(t, ctx, false, map[int][2]string{0: {"Old", ""}, 1: {"Old", ""}})
	if got := m.artistLine(t, ctx, bare); bare == was || got != "New id - star 0 pictures 0 songs 0" {
		t.Fatalf("the name approved to is left to %q; the test's premise is gone", got)
	}
	m.credit(t, ctx, true, approve)
	m.twice(t, func(when string) {
		if got := m.artistLine(t, ctx, was); got != "New id - star 1 pictures 0 songs 2" {
			t.Errorf("%s: the artist is %q, want New with the star and both songs", when, got)
		}
		if got := m.artistLine(t, ctx, bare); got != "gone" {
			t.Errorf("%s: the other artist is %q, want gone", when, got)
		}
	})
}

// TestAGroupApprovedOntoAnotherIsUndone: an album whose release group is starred and known by an id is
// given the title of another group of its artist. That group has the album then, and the one left stays
// without one: it is not listed, and its id may go to the live group. Undone, the album is in it again.
func TestAGroupApprovedOntoAnotherIsUndone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, songs := range []int{1, 2} { // the album is moved whole by the one edit, or by the last of two
		t.Run(fmt.Sprint(songs, " songs"), func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, []taggedSong{{folder: "b", artist: "Alfa", albumArtist: "Alfa", album: "Record"}, {folder: "a", artist: "Alfa", albumArtist: "Alfa", album: "Upload"},
				{folder: "a", artist: "Alfa", albumArtist: "Alfa", album: "Upload"}}[:songs+1]...)
			standing, was := m.group(t, m.on(t, 0)), m.group(t, m.on(t, 1))
			if _, err := m.lib.SetEntityStar(ctx, "", model.MergeReleaseGroup, was, true, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := m.lib.EditEntity(ctx, model.MergeReleaseGroup, was, map[string]string{"mbid": releaseGroupX}, waxbin.EntityEditOptions{}); err != nil {
				t.Fatal(err)
			}
			line := func(group model.PID) string {
				return catalogScalar[string](t, ctx, m.db, `SELECT COALESCE((SELECT rg.title || ' id ' || COALESCE(rg.mbid, '-') ||
					' star ' || EXISTS(SELECT 1 FROM entity_play_state es WHERE es.entity_type = 'release_group' AND es.entity_id = rg.id AND es.starred_at IS NOT NULL) ||
					' albums ' || (SELECT COUNT(*) FROM album al WHERE al.release_group_id = rg.id) FROM release_group rg WHERE rg.pid = ?), 'gone')`, string(group))
			}
			title := func(to string) {
				t.Helper()
				for i := range songs {
					m.names(t, ctx, i+1, map[string]string{"album": to}, model.AlbumTarget{})
				}
			}
			title("Record")
			m.twice(t, func(when string) {
				if got := line(was); got != "Upload id "+releaseGroupX+" star 1 albums 0" {
					t.Errorf("approved, %s: the group left is %q, want it as it was with no album", when, got)
				}
				if got := line(standing); got != "Record id - star 0 albums 2" {
					t.Errorf("approved, %s: the other group is %q, want it with both albums and nothing else", when, got)
				}
				if m.listed(t, ctx, read.EntityReleaseGroup, was) || !m.listed(t, ctx, read.EntityReleaseGroup, standing) {
					t.Errorf("approved, %s: the group with no album is listed, or the other is not", when)
				}
			})
			title("Upload")
			m.twice(t, func(when string) {
				if got := line(was); got != "Upload id "+releaseGroupX+" star 1 albums 1" {
					t.Errorf("undone, %s: the group is %q, want it as it was", when, got)
				}
			})
			title("Record")
			if _, err := m.lib.EditEntity(ctx, model.MergeReleaseGroup, standing, map[string]string{"mbid": releaseGroupX}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
				t.Errorf("the live group given the id of the one kept: %v", err)
			}
			m.twice(t, func(when string) {
				if got := line(standing); got != "Record id "+releaseGroupX+" star 0 albums 2" {
					t.Errorf("identified, %s: the live group is %q, want it with the id and both albums", when, got)
				}
			})
		})
	}
}

// TestAGroupRenamedByAnApprovalGoesHome: the two albums of a starred release group are given another title
// in one call, which renames the group, and given their own back one at a time. The group is the one of
// both again, and took in the one made for the first.
func TestAGroupRenamedByAnApprovalGoesHome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "a", artist: "Alfa", albumArtist: "Alfa", album: "Upload"}, taggedSong{folder: "b", artist: "Alfa", albumArtist: "Alfa", album: "Upload"})
	was := m.group(t, m.album)
	if _, err := m.lib.SetEntityStar(ctx, "", model.MergeReleaseGroup, was, true, nil); err != nil {
		t.Fatal(err)
	}
	res, err := m.lib.EditManyFields(ctx, m.pids, map[string]string{"album": "Record"}, waxbin.EditOptions{WriteBack: true})
	if err != nil || len(res.WriteBackErrors) > 0 || m.group(t, m.on(t, 0)) != was {
		t.Fatalf("edit = %+v (err %v), with the albums in %s, want %s renamed", res, err, m.group(t, m.on(t, 0)), was)
	}
	for i := range m.pids {
		m.names(t, ctx, i, map[string]string{"album": "Upload"}, model.AlbumTarget{})
	}
	m.twice(t, func(when string) {
		if a, b := m.group(t, m.on(t, 0)), m.group(t, m.on(t, 1)); a != was || b != was {
			t.Errorf("%s: the albums are in %s and %s, want %s", when, a, b, was)
		}
		if got := catalogScalar[string](t, ctx, m.db, `SELECT GROUP_CONCAT(rg.title || ' starred ' || EXISTS(SELECT 1 FROM entity_play_state es
			WHERE es.entity_type = 'release_group' AND es.entity_id = rg.id AND es.starred_at IS NOT NULL)) FROM release_group rg`); got != "Upload starred 1" {
			t.Errorf("%s: release groups = %q, want the one, starred", when, got)
		}
	})
}

// albumArtist is the artist the album of song i is filed under.
func (m *identified) albumArtist(t *testing.T, ctx context.Context, i int) model.PID {
	t.Helper()
	return model.PID(catalogScalar[string](t, ctx, m.db, "SELECT a.pid FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN artist a ON a.id = t.album_artist_id WHERE pi.pid = ?", string(m.pids[i])))
}

// TestAnApprovalOverAnotherAlbumArtistIsTheArtists: the songs of a starred artist, on an album of somebody
// else's, are approved to one new name for both. The artist has it, star and all, and the album artist is
// left as they were, with an album elsewhere or none. Undone, each has their own name again.
func TestAnApprovalOverAnotherAlbumArtistIsTheArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, channel := range []string{"Some Channel", "Various Artists"} {
		for _, other := range []bool{false, true} { // the album artist has another album
			for _, how := range []string{"one song", "together", "one by one"} {
				t.Run(fmt.Sprintf("%s, another album %v, %s", channel, other, how), func(t *testing.T) {
					t.Parallel()
					var songs []taggedSong
					if other { // ahead of the rest, so the album artist is the older row
						songs = append(songs, taggedSong{folder: "z", artist: "Guest", albumArtist: channel, album: "Else"})
					}
					first := len(songs)
					songs = append(songs, taggedSong{folder: "a", artist: "Beatels", albumArtist: channel, album: "Upload"})
					if how != "one song" {
						songs = append(songs, taggedSong{folder: "a", artist: "Beatels", albumArtist: channel, album: "Upload"})
					}
					m := newSongs(t, ctx, songs...)
					was, filed := m.by(t, ctx, first), m.albumArtist(t, ctx, first)
					m.known(t, ctx, was, undoneID)
					n := len(songs) - first
					approve, undo := map[int][2]string{}, map[int][2]string{}
					for i := first; i < len(songs); i++ {
						approve[i], undo[i] = [2]string{"Beatles", "Beatles"}, [2]string{"Beatels", channel}
					}
					m.credit(t, ctx, true, approve)
					m.twice(t, func(when string) {
						if got, want := m.artistLine(t, ctx, was), fmt.Sprintf("Beatles id %s star 1 pictures 1 songs %d", undoneID, n); got != want {
							t.Errorf("approved, %s: the artist is %q, want %q", when, got, want)
						}
						if got, want := m.artistLine(t, ctx, filed), channel+" id - star 0 pictures 0 songs 0"; got != want || m.albumArtist(t, ctx, first) != was {
							t.Errorf("approved, %s: the album artist is %q, want %q and the album the artist's", when, got, want)
						}
					})
					m.credit(t, ctx, how != "one by one", undo)
					m.twice(t, func(when string) {
						if got, want := m.artistLine(t, ctx, was), fmt.Sprintf("Beatels id %s star 1 pictures 1 songs %d", undoneID, n); got != want {
							t.Errorf("undone, %s: the artist is %q, want %q", when, got, want)
						}
						for i := first; i < len(songs); i++ {
							if a, b := m.by(t, ctx, i), m.albumArtist(t, ctx, i); a != was || b != filed {
								t.Errorf("undone, %s: song %d is by %s on an album by %s, want %s and %s", when, i+1, a, b, was, filed)
							}
						}
					})
				})
			}
		}
	}
}
