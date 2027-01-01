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
	"github.com/colespringer/waxbin/waxerr"
)

// The names two downloads came with, and those of the release they are approved to.
var (
	uploadA  = map[string]string{"artist": "Channel", "album_artist": "", "album": "Upload A"}
	uploadB  = map[string]string{"artist": "Channel", "album_artist": "", "album": "Upload B"}
	approved = map[string]string{"artist": "Alfa", "album_artist": "Alfa", "album": "One"}
)

// twoDownloads is a library of two downloads in folders of their own, approved to one release: the
// first given its names and its id, which its file names too where written, and the second put on that
// album with them. The album has a star, a cover and what the release says. more songs come after.
func twoDownloads(t *testing.T, ctx context.Context, written bool, more ...taggedSong) *identified {
	t.Helper()
	m := newSongs(t, ctx, append([]taggedSong{{folder: "d1", artist: "Channel", album: "Upload A"}, {folder: "d2", artist: "Channel", album: "Upload B"}}, more...)...)
	m.star(t, ctx, m.album)
	m.names(t, ctx, 0, approved, model.AlbumTarget{})
	if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": releaseX}, waxbin.EntityEditOptions{WriteBack: written}); err != nil {
		t.Fatal(err)
	}
	if rep, err := m.lib.ApplyAlbumFacts(ctx, m.album, model.ReleaseFacts{MBID: releaseX, Labels: []string{"EMI"}, Barcode: "077774600125", Whole: true}); err != nil || len(rep.Filled) != 2 {
		t.Fatalf("facts = %+v (err %v), want two filled", rep, err)
	}
	if err := m.lib.SetEntityArt(ctx, model.ArtAlbum, m.album, model.ArtRoleFront, coverPNG(t), waxbin.ArtEditOptions{}); err != nil {
		t.Fatal(err)
	}
	m.names(t, ctx, 1, approved, model.AlbumTarget{On: m.album})
	if got := m.releaseLine(t, ctx); got != wholeRelease || m.on(t, 0) != m.album || m.on(t, 1) != m.album {
		t.Fatalf("approved, the album is %q and the songs are on albums %s; the test's premise is gone", got, m.albums(t))
	}
	return m
}

// names gives song i fields, and a place on an album or off it, written to its file.
func (m *identified) names(t *testing.T, ctx context.Context, i int, fields map[string]string, album model.AlbumTarget) {
	t.Helper()
	if err := m.lib.EditFields(ctx, m.pids[i], fields, waxbin.EditOptions{WriteBack: true, Album: album}); err != nil {
		t.Fatal(err)
	}
}

const wholeRelease = "One id " + releaseX + " EMI 077774600125 cover 1 star 1"

// releaseLine is the album the downloads were approved to.
func (m *identified) releaseLine(t *testing.T, ctx context.Context) string {
	t.Helper()
	return catalogScalar[string](t, ctx, m.db, `SELECT COALESCE((SELECT al.title || ' id ' || COALESCE(al.mbid, '-') || ' ' || COALESCE(al.label, '-') || ' ' || COALESCE(al.barcode, '-') ||
		' cover ' || (SELECT COUNT(*) FROM art_map am WHERE am.entity_type = 'album' AND am.entity_id = al.id AND am.role = 'front') ||
		' star ' || (SELECT COUNT(*) FROM entity_play_state es WHERE es.entity_type = 'album' AND es.entity_id = al.id AND es.starred_at IS NOT NULL)
		FROM album al WHERE al.pid = ?), 'gone')`, string(m.album))
}

// twice runs check now and once the files have been read again by force, which is to change nothing.
func (m *identified) twice(t *testing.T, check func(when string)) {
	t.Helper()
	check("done")
	was := seqState(t, m.db)
	m.reread(t)
	check("read again")
	if d := seqDiff(was, reread(was, seqState(t, m.db))); d != "" {
		t.Errorf("reading the files again changed%s", d)
	}
}

// titleOf is the title and the id of the album song i is on.
func (m *identified) titleOf(t *testing.T, ctx context.Context, i int) string {
	t.Helper()
	return catalogScalar[string](t, ctx, m.db, "SELECT title || ' ' || COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.on(t, i)))
}

// TestTheFirstOfTwoDownloadsIsUndone: the song whose album the release was given to leaves it. It goes
// to an album of its own names, and the second song keeps the release.
func TestTheFirstOfTwoDownloadsIsUndone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	off := model.AlbumTarget{Off: true}
	for _, written := range []bool{true, false} {
		for _, c := range []struct {
			how, title string
			do         func(t *testing.T, m *identified)
		}{
			{"undone", "Upload A -", func(t *testing.T, m *identified) { m.names(t, ctx, 0, uploadA, off) }},
			{"taken off", "One -", func(t *testing.T, m *identified) { m.names(t, ctx, 0, nil, off) }},
			{"detached", "One -", func(t *testing.T, m *identified) {
				rep, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{WriteBack: true})
				if err != nil {
					t.Fatal(err)
				}
				if rep.OldAlbumPID != m.album || rep.NewAlbumPID != m.on(t, 0) || rep.StripsOwed+rep.ValuesOwed != 0 {
					t.Errorf("report = %+v, want album %s left for the song's own and nothing owed", rep, m.album)
				}
			}},
			{"retitled", "Other -", func(t *testing.T, m *identified) {
				m.names(t, ctx, 0, map[string]string{"album": "Other"}, model.AlbumTarget{})
			}},
		} {
			t.Run(fmt.Sprintf("%s, the id written %v", c.how, written), func(t *testing.T) {
				t.Parallel()
				m := twoDownloads(t, ctx, written)
				c.do(t, m)
				m.twice(t, func(when string) {
					if got := m.releaseLine(t, ctx); got != wholeRelease {
						t.Errorf("%s: the album is %q, want %q", when, got, wholeRelease)
					}
					if got := m.titleOf(t, ctx, 0); m.on(t, 0) == m.album || got != c.title {
						t.Errorf("%s: the first song is on %q, want %q of its own", when, got, c.title)
					}
					if m.on(t, 1) != m.album {
						t.Errorf("%s: the second song is on %s, want the release's album", when, m.titleOf(t, ctx, 1))
					}
					if r, _ := fileIDs(t, m.path(t, 0)); r != "" {
						t.Errorf("%s: the first song's file names %s still", when, r)
					}
					if owed := owedFields(t, ctx, m.db, m.pids[0]); owed != "" {
						t.Errorf("%s: the first song's file is owed %q", when, owed)
					}
					// An id no file has named is none that a put lends.
					if r, _ := fileIDs(t, m.path(t, 1)); written && r != releaseX {
						t.Errorf("%s: the second song's file names %q, want the release", when, r)
					}
				})
			})
		}
	}
}

// TestBothDownloadsAreUndoneTogether: the album goes back to the first song, whichever is named first.
func TestBothDownloadsAreUndoneTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		t.Run(fmt.Sprint("in the order ", order), func(t *testing.T) {
			t.Parallel()
			m := twoDownloads(t, ctx, true)
			var edits []model.ItemFieldEdit
			for _, i := range order {
				edits = append(edits, model.ItemFieldEdit{ItemPID: m.pids[i], Fields: []map[string]string{uploadA, uploadB}[i], Album: model.AlbumTarget{Off: true}})
			}
			res, err := m.lib.EditItemsFields(ctx, edits, waxbin.EditOptions{WriteBack: true})
			if err != nil || len(res.WriteBackErrors) > 0 {
				t.Fatalf("batch = %+v (err %v)", res, err)
			}
			if want := []model.PID{edits[0].ItemPID, edits[1].ItemPID}; !slices.Equal(res.Edited, want) {
				t.Errorf("edited = %v, want them in the order given, %v", res.Edited, want)
			}
			m.twice(t, func(when string) {
				if m.on(t, 0) != m.album || m.titleOf(t, ctx, 0) != "Upload A -" || m.titleOf(t, ctx, 1) != "Upload B -" {
					t.Errorf("%s: the songs are on %q and %q, want the first on the album it had", when, m.titleOf(t, ctx, 0), m.titleOf(t, ctx, 1))
				}
				m.wantStarred(t, ctx, m.album)
			})
		})
	}
}

// TestBothDownloadsAreUndoneOneByOne: the first song first, the album is left with no song and stays
// what it was. Found by its id and given a song again, it has all it had. The second song first, it goes
// back to the first.
func TestBothDownloadsAreUndoneOneByOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("the first first", func(t *testing.T) {
		t.Parallel()
		m := twoDownloads(t, ctx, true)
		m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
		m.names(t, ctx, 1, uploadB, model.AlbumTarget{Off: true})
		m.twice(t, func(when string) {
			if a, b := m.titleOf(t, ctx, 0), m.titleOf(t, ctx, 1); a != "Upload A -" || b != "Upload B -" {
				t.Errorf("%s: the songs are on %q and %q", when, a, b)
			}
			if r, _ := fileIDs(t, m.path(t, 1)); r != "" {
				t.Errorf("%s: the second song's file names %s still", when, r)
			}
			if got := m.releaseLine(t, ctx); got != wholeRelease {
				t.Errorf("%s: the album is %q, want %q", when, got, wholeRelease)
			}
		})
		found, err := m.lib.FindAlbums(ctx, []read.AlbumRef{{ReleaseID: releaseX}})
		if err != nil || len(found) != 1 || !slices.Equal(found[0], []model.PID{m.album}) {
			t.Fatalf("albums found by the id = %+v (err %v), want the one left", found, err)
		}
		m.names(t, ctx, 1, approved, model.AlbumTarget{On: m.album})
		if got := m.releaseLine(t, ctx); got != wholeRelease || m.on(t, 1) != m.album {
			t.Errorf("given a song again the album is %q, want %q with it", got, wholeRelease)
		}
	})
	t.Run("the second first", func(t *testing.T) {
		t.Parallel()
		m := twoDownloads(t, ctx, true)
		m.names(t, ctx, 1, uploadB, model.AlbumTarget{Off: true})
		m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
		m.twice(t, func(when string) {
			if m.on(t, 0) != m.album || m.titleOf(t, ctx, 0) != "Upload A -" {
				t.Errorf("%s: the first song is on %q, want the album it had", when, m.titleOf(t, ctx, 0))
			}
			m.wantStarred(t, ctx, m.album)
		})
	})
}

// TestAThirdDownloadPutOnALeftAlbumTakesItsIDs: the release's and its group's, from the file of the song
// left there, which names them.
func TestAThirdDownloadPutOnALeftAlbumTakesItsIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := twoDownloads(t, ctx, true, taggedSong{folder: "d3", artist: "Channel", album: "Upload C"})
	m.setID(t, model.MergeReleaseGroup, m.album, releaseGroupX)
	m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
	m.names(t, ctx, 2, approved, model.AlbumTarget{On: m.album})
	m.twice(t, func(when string) {
		if r, g := fileIDs(t, m.path(t, 2)); r != releaseX || g != releaseGroupX || m.on(t, 2) != m.album {
			t.Errorf("%s: the third song's file names %q in %q and it is on %q, want the release's", when, r, g, m.titleOf(t, ctx, 2))
		}
		if owed := owedFields(t, ctx, m.db, m.pids[2]); owed != "" {
			t.Errorf("%s: its file is owed %q", when, owed)
		}
	})
}

// TestALeftAlbumReadsItsSongsFiles: with no song of its own the album has the year and the label the
// song put on it states, over what was found, as an album whose own songs were deleted does.
func TestALeftAlbumReadsItsSongsFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := twoDownloads(t, ctx, true)
	tagFile(t, ctx, m.path(t, 1), [][]string{{"LABEL", "Uploads Inc"}, {"DATE", "2011"}})
	scanLib(t, ctx, m.lib)
	line := func() string {
		return catalogScalar[string](t, ctx, m.db, "SELECT COALESCE(year, '-') || ' ' || COALESCE(label, '-') || ' ' || COALESCE(barcode, '-') || ' ' || COALESCE(mbid, '-') FROM album WHERE pid = ?", string(m.album))
	}
	if got := line(); got != "- EMI 077774600125 "+releaseX {
		t.Errorf("with its own song the album is %q, want nothing of the one put there", got)
	}
	m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
	m.twice(t, func(when string) {
		if got := line(); got != "2011 Uploads Inc 077774600125 "+releaseX {
			t.Errorf("%s: the album is %q", when, got)
		}
	})
}

// TestAnAlbumRespelledTakesItsGuestsAlong: a title in another case is the same one, so the edit of the
// album's own song respells the album and leaves nothing behind.
func TestAnAlbumRespelledTakesItsGuestsAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := twoDownloads(t, ctx, true)
	m.names(t, ctx, 0, map[string]string{"album": "ONE"}, model.AlbumTarget{})
	m.twice(t, func(when string) {
		if got := m.titleOf(t, ctx, 0); got != "ONE "+releaseX || m.on(t, 0) != m.album || m.on(t, 1) != m.album {
			t.Errorf("%s: the songs are on albums %s, the first on %q, want both on ONE", when, m.albums(t), got)
		}
	})
}

// TestASongPutOnAnAlbumRenamedInTheSameCall: the call names every song the album is to have, the one
// it puts there included, whether it gives that one names or not.
func TestASongPutOnAnAlbumRenamedInTheSameCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, fields := range map[string]map[string]string{"with names": approved, "with none": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "d1", artist: "Channel", album: "Upload A"}, taggedSong{folder: "d2", artist: "Channel", album: "Upload B"})
			m.star(t, ctx, m.album)
			res, err := m.lib.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: m.pids[0], Fields: approved}, {ItemPID: m.pids[1], Fields: fields, Album: model.AlbumTarget{On: m.album}}},
				waxbin.EditOptions{WriteBack: true})
			if err != nil || len(res.WriteBackErrors) > 0 {
				t.Fatalf("batch = %+v (err %v)", res, err)
			}
			m.twice(t, func(when string) {
				if m.on(t, 0) != m.album || m.on(t, 1) != m.album || m.titleOf(t, ctx, 0) != "One -" {
					t.Errorf("%s: the songs are on albums %s, the first on %q, want both on the one it had", when, m.albums(t), m.titleOf(t, ctx, 0))
				}
				m.wantStarred(t, ctx, m.album)
			})
		})
	}
}

// ripWithGuest is a starred album One of two songs in a folder, known by no id, with a download on it.
func ripWithGuest(t *testing.T, ctx context.Context) *identified {
	t.Helper()
	one := taggedSong{folder: "rip", artist: "Alfa", albumArtist: "Alfa", album: "One"}
	m := newSongs(t, ctx, one, one, taggedSong{folder: "d2", artist: "Channel", album: "Upload B"})
	m.star(t, ctx, m.album)
	m.names(t, ctx, 2, approved, model.AlbumTarget{On: m.album})
	return m
}

// TestEverySongGivenOneOfTwoTitles: the album goes on with a song of its own rather than with none.
func TestEverySongGivenOneOfTwoTitles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := ripWithGuest(t, ctx)
	var edits []model.ItemFieldEdit
	for i, title := range []string{"Uno", "Dos", "Uno"} {
		edits = append(edits, model.ItemFieldEdit{ItemPID: m.pids[i], Fields: map[string]string{"album": title}})
	}
	res, err := m.lib.EditItemsFields(ctx, edits, waxbin.EditOptions{WriteBack: true})
	if err != nil || len(res.WriteBackErrors) > 0 {
		t.Fatalf("batch = %+v (err %v)", res, err)
	}
	m.twice(t, func(when string) {
		if got := m.titleOf(t, ctx, 0) + ", " + m.titleOf(t, ctx, 1) + ", " + m.titleOf(t, ctx, 2); got != "Uno -, Dos -, Uno -" {
			t.Errorf("%s: the songs are on %q", when, got)
		}
		if m.on(t, 0) != m.album && m.on(t, 1) != m.album {
			t.Errorf("%s: neither of its songs is on the album", when)
		}
		m.wantStarred(t, ctx, m.album)
	})
}

// TestAnAlbumCreditedAnewTakesWhomTheBatchNames: the album artist is set on every song of an album, the
// one put there too, and the album keeps its star. Set on its own songs alone, it stays with the other.
func TestAnAlbumCreditedAnewTakesWhomTheBatchNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, whole := range []bool{true, false} {
		t.Run(fmt.Sprintf("the song put there named %v", whole), func(t *testing.T) {
			t.Parallel()
			m := ripWithGuest(t, ctx)
			var edits []model.ItemCreditEdit
			for i, pid := range m.pids {
				if whole || i < 2 {
					edits = append(edits, model.ItemCreditEdit{ItemPID: pid, Role: model.RoleAlbumArtist, Names: []string{"Gamma"}})
				}
			}
			res, err := m.lib.SetCreditsBatch(ctx, edits, waxbin.CreditEditOptions{WriteBack: true})
			if err != nil || len(res.WriteBackErrors) > 0 {
				t.Fatalf("batch = %+v (err %v)", res, err)
			}
			want := map[bool]string{true: "111", false: "112"}[whole]
			m.twice(t, func(when string) {
				if got := m.albums(t); got != want || m.on(t, 2) != m.album {
					t.Errorf("%s: the songs are on albums %s, want %s with the last on the one it was put on", when, got, want)
				}
				m.wantStarred(t, ctx, m.album)
			})
		})
	}
}

// TestALastOwnSongAGroupsIDTies: an album with no release id has nothing to stay by once its last song
// of its own is detached, so it goes with that, and with the songs put on it. One that holds a release id
// as well stays.
func TestALastOwnSongAGroupsIDTies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, release := range []bool{false, true} {
		t.Run(fmt.Sprintf("a release id as well %v", release), func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "d1", artist: "Alfa", albumArtist: "Alfa", album: "One", group: releaseGroupX}, taggedSong{folder: "d2", artist: "Channel", album: "Upload B"})
			if release {
				m.setID(t, model.MergeAlbum, m.album, releaseX)
			}
			m.star(t, ctx, m.album)
			m.names(t, ctx, 1, approved, model.AlbumTarget{On: m.album})
			if _, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{WriteBack: true}); err != nil {
				t.Fatal(err)
			}
			want, line, names := "11", "One -", ""
			if release {
				want, line, names = "12", "One "+releaseX, releaseX
			}
			m.twice(t, func(when string) {
				if got := m.albums(t); got != want || m.on(t, 1) != m.album || m.titleOf(t, ctx, 1) != line {
					t.Errorf("%s: the songs are on albums %s and the last on %q, want %s and %q", when, got, m.titleOf(t, ctx, 1), want, line)
				}
				if r, _ := fileIDs(t, m.path(t, 1)); r != names {
					t.Errorf("%s: the file of the song put there names %q, want %q", when, r, names)
				}
				m.wantStarred(t, ctx, m.album)
			})
		})
	}
}

// TestADownloadUndoneWhileAnotherIsNamed: a review queue applies its decisions in one call. The first
// download is taken off the release while the second is approved to it, now or before, or is given
// something else. The release's album stays with the second as it was.
func TestADownloadUndoneWhileAnotherIsNamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		first  bool // the second is put there for the first time
		second func(album model.PID) model.ItemFieldEdit
	}{
		"approved again": {false, func(p model.PID) model.ItemFieldEdit {
			return model.ItemFieldEdit{Fields: approved, Album: model.AlbumTarget{On: p}}
		}},
		"given a genre": {false, func(model.PID) model.ItemFieldEdit {
			return model.ItemFieldEdit{Fields: map[string]string{"genre": "Rock"}}
		}},
		"approved for the first time": {true, func(p model.PID) model.ItemFieldEdit {
			return model.ItemFieldEdit{Fields: approved, Album: model.AlbumTarget{On: p}}
		}},
	} {
		for _, order := range [][]int{{0, 1}, {1, 0}} {
			t.Run(fmt.Sprintf("%s, in the order %v", name, order), func(t *testing.T) {
				t.Parallel()
				m := twoDownloads(t, ctx, true)
				if c.first {
					m.names(t, ctx, 1, uploadB, model.AlbumTarget{Off: true})
				}
				both := []model.ItemFieldEdit{{Fields: uploadA, Album: model.AlbumTarget{Off: true}}, c.second(m.album)}
				var edits []model.ItemFieldEdit
				for _, i := range order {
					both[i].ItemPID = m.pids[i]
					edits = append(edits, both[i])
				}
				res, err := m.lib.EditItemsFields(ctx, edits, waxbin.EditOptions{WriteBack: true})
				if err != nil || len(res.WriteBackErrors) > 0 {
					t.Fatalf("batch = %+v (err %v)", res, err)
				}
				m.twice(t, func(when string) {
					if got := m.releaseLine(t, ctx); got != wholeRelease || m.on(t, 1) != m.album {
						t.Errorf("%s: the album is %q and the second song on %q, want %q with it", when, got, m.titleOf(t, ctx, 1), wholeRelease)
					}
					if got := m.titleOf(t, ctx, 0); got != "Upload A -" || m.on(t, 0) == m.album {
						t.Errorf("%s: the first song is on %q, want Upload A of its own", when, got)
					}
					if r, _ := fileIDs(t, m.path(t, 1)); r != releaseX {
						t.Errorf("%s: the second song's file names %q, want the release", when, r)
					}
					if owed := owedFields(t, ctx, m.db, m.pids[1]); owed != "" {
						t.Errorf("%s: the second song's file is owed %q", when, owed)
					}
				})
			})
		}
	}
}

// TestALeftAlbumIsRenamedWithEverySongOnIt: an edit that gives every song left on an album another title
// renames the album in place, as it does one with songs of its own. One that leaves a song out takes
// the others off, and so does one that says where the song goes.
func TestALeftAlbumIsRenamedWithEverySongOnIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	left := func(t *testing.T) *identified {
		m := twoDownloads(t, ctx, true, taggedSong{folder: "d3", artist: "Channel", album: "Upload C"})
		m.names(t, ctx, 2, approved, model.AlbumTarget{On: m.album})
		m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
		return m
	}
	for _, c := range []struct {
		name, title string
		songs       []int
		want        string // the albums of the second and the third song, 1 for the one left
	}{
		{"both", "One Deluxe", []int{1, 2}, "11 One Deluxe"},
		{"both, in another case", "ONE", []int{1, 2}, "11 ONE"},
		{"one of them", "One Deluxe", []int{1}, "21 One"},
		{"one of them, in another case", "ONE", []int{1}, "11 One"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := left(t)
			var pids []model.PID
			for _, i := range c.songs {
				pids = append(pids, m.pids[i])
			}
			res, err := m.lib.EditManyFields(ctx, pids, map[string]string{"album": c.title}, waxbin.EditOptions{WriteBack: true})
			if err != nil || len(res.WriteBackErrors) > 0 {
				t.Fatalf("batch = %+v (err %v)", res, err)
			}
			m.twice(t, func(when string) {
				is := map[bool]string{true: "1", false: "2"}
				title := catalogScalar[string](t, ctx, m.db, "SELECT title FROM album WHERE pid = ?", string(m.album))
				if got := is[m.on(t, 1) == m.album] + is[m.on(t, 2) == m.album] + " " + title; got != c.want {
					t.Errorf("%s: the songs and the album left are %q, want %q", when, got, c.want)
				}
				if got := m.titleOf(t, ctx, 2); got != title+" "+releaseX {
					t.Errorf("%s: the last song is on %q, want the release", when, got)
				}
				m.wantStarred(t, ctx, m.album)
			})
		})
	}
	t.Run("the only one left", func(t *testing.T) {
		t.Parallel()
		m := twoDownloads(t, ctx, true)
		m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
		m.names(t, ctx, 1, map[string]string{"album": "One Deluxe"}, model.AlbumTarget{})
		m.twice(t, func(when string) {
			if got := m.titleOf(t, ctx, 1); m.on(t, 1) != m.album || got != "One Deluxe "+releaseX {
				t.Errorf("%s: the song is on %q, want the album left, renamed and on its release", when, got)
			}
			if r, _ := fileIDs(t, m.path(t, 1)); r != releaseX {
				t.Errorf("%s: its file names %q, want the release", when, r)
			}
			m.wantStarred(t, ctx, m.album)
		})
	})
	t.Run("the only one left, taken off", func(t *testing.T) {
		t.Parallel()
		m := twoDownloads(t, ctx, true)
		m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
		m.names(t, ctx, 1, uploadB, model.AlbumTarget{Off: true})
		if got := m.releaseLine(t, ctx); got != wholeRelease || m.titleOf(t, ctx, 1) != "Upload B -" {
			t.Errorf("the album is %q and the song on %q, want it left as it was", got, m.titleOf(t, ctx, 1))
		}
	})
	t.Run("put there under a title of its own", func(t *testing.T) {
		t.Parallel()
		m := twoDownloads(t, ctx, true)
		m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
		m.names(t, ctx, 1, map[string]string{"album": "Mine"}, model.AlbumTarget{On: m.album})
		if got := m.releaseLine(t, ctx); got != wholeRelease || m.on(t, 1) != m.album {
			t.Errorf("the album is %q and the song on %q, want the song there and the album as it was", got, m.titleOf(t, ctx, 1))
		}
	})
}

// TestALeftAlbumOfTwoFoldersIsRenamed: an album no id identifies is left to two downloads in folders of
// their own. Neither folder is the album's, which has them because somebody put them there, so it is
// renamed all the same, by an edit of both or as a whole.
func TestALeftAlbumOfTwoFoldersIsRenamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, by := range []string{"an edit of both", "a rename"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "d1", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: "d2", artist: "Channel", album: "Upload B"},
				taggedSong{folder: "d3", artist: "Channel", album: "Upload C"})
			m.star(t, ctx, m.album)
			for _, i := range []int{1, 2} {
				m.names(t, ctx, i, approved, model.AlbumTarget{On: m.album})
			}
			m.names(t, ctx, 0, map[string]string{"album": "Other"}, model.AlbumTarget{})
			title := map[string]string{"album": "One Deluxe"}
			var err error
			if by == "a rename" {
				_, err = m.lib.RenameEntity(ctx, model.MergeAlbum, m.album, title, waxbin.RenameOptions{WriteBack: true})
			} else {
				_, err = m.lib.EditManyFields(ctx, m.pids[1:], title, waxbin.EditOptions{WriteBack: true})
			}
			if err != nil {
				t.Fatal(err)
			}
			m.twice(t, func(when string) {
				if got := m.albums(t); got != "122" || m.on(t, 1) != m.album || m.titleOf(t, ctx, 1) != "One Deluxe -" {
					t.Errorf("%s: the songs are on albums %s, the second on %q, want it and the third on the one left", when, got, m.titleOf(t, ctx, 1))
				}
				m.wantStarred(t, ctx, m.album)
			})
		})
	}
}

// TestALeftAlbumTakesItsGroupAlong: the first song is taken off the release under the names it has, so
// that its own album is in the same release group. The album left is given another title, or the song on it
// another artist, and goes to a group of its names, which is the artist's.
func TestALeftAlbumTakesItsGroupAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	title, artist := map[string]string{"album": "One Deluxe"}, map[string]string{"artist": "Beta", "album_artist": "Beta"}
	for _, off := range []string{"detached", "taken off"} {
		for _, c := range []struct {
			how    string
			fields map[string]string
			whole  bool // the album is renamed as such, not its song
			want   string
		}{
			{"renamed", title, true, "One Deluxe by Alfa, rg:alfa|one deluxe"},
			{"retitled by its song", title, false, "One Deluxe by Alfa, rg:alfa|one deluxe"},
			{"given another artist", artist, false, "One by Beta, rg:beta|one"},
		} {
			t.Run(off+", "+c.how, func(t *testing.T) {
				t.Parallel()
				m := twoDownloads(t, ctx, true)
				if off == "taken off" {
					m.names(t, ctx, 0, nil, model.AlbumTarget{Off: true})
				} else if _, err := m.lib.Detach(ctx, m.pids[0], waxbin.DetachOptions{WriteBack: true}); err != nil {
					t.Fatal(err)
				}
				if m.group(t, m.on(t, 0)) != m.group(t, m.album) {
					t.Fatal("the two albums are in groups of their own; the test's premise is gone")
				}
				if c.whole {
					if _, err := m.lib.RenameEntity(ctx, model.MergeAlbum, m.album, c.fields, waxbin.RenameOptions{WriteBack: true}); err != nil {
						t.Fatal(err)
					}
				} else {
					m.names(t, ctx, 1, c.fields, model.AlbumTarget{})
				}
				group := func(i int) string {
					return catalogScalar[string](t, ctx, m.db, `SELECT rg.title || ' by ' || COALESCE((SELECT name FROM artist WHERE id = rg.primary_artist_id), 'nobody') || ', ' || replace(rg.match_key, char(31), '|')
						FROM release_group rg WHERE rg.pid = ?`, string(m.group(t, m.on(t, i))))
				}
				m.twice(t, func(when string) {
					if got := group(1); got != c.want || m.on(t, 1) != m.album {
						t.Errorf("%s: the album left is in the group %q, want %q", when, got, c.want)
					}
					if got := group(0); got != "One by Alfa, rg:alfa|one" {
						t.Errorf("%s: the first song's album is in the group %q", when, got)
					}
					m.wantStarred(t, ctx, m.album)
				})
			})
		}
	}
}

// TestAnArtistOfSongsAnIDTiesIsTheAlbums: the album's own song is given another artist and the one put there
// is not. Its file names the release, so it stays, and the album is found by the new names: a song added to
// the folder later is on it.
func TestAnArtistOfSongsAnIDTiesIsTheAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := twoDownloads(t, ctx, true)
	m.names(t, ctx, 0, map[string]string{"artist": "Beta", "album_artist": "Beta"}, model.AlbumTarget{})
	m.twice(t, func(when string) {
		if got := catalogScalar[string](t, ctx, m.db, "SELECT rg.title || ' by ' || a.name FROM album al JOIN release_group rg ON rg.id = al.release_group_id JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?", string(m.album)); got != "One by Beta" || m.albums(t) != "11" {
			t.Errorf("%s: the songs are on albums %s, in the group %q, want both on the one by Beta", when, m.albums(t), got)
		}
	})
	writeFile(t, filepath.Join(filepath.Dir(m.path(t, 0)), "9.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song 9", Artist: "Beta", AlbumArtist: "Beta", Album: "One", Track: 9, Audio: testaudio.AudioWithSeed(9)}))
	scanLib(t, ctx, m.lib)
	if v, err := m.lib.Get(ctx, itemPIDByTitle(t, ctx, m.lib, "Song 9")); err != nil || v.AlbumPID != m.album {
		t.Errorf("a song added to the folder is on %s (err %v), want the album %s", v.AlbumPID, err, m.album)
	}
}

// TestALeftAlbumRenamedLeavesASongItsTitle: a song put on the album under a title of its own keeps that,
// in the catalog and its file, when the album is renamed, whether another song there goes by the
// album's or none does. Given another title itself, it is the song that is called so and not the album.
func TestALeftAlbumRenamedLeavesASongItsTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	left := func(t *testing.T, more bool) *identified {
		m := twoDownloads(t, ctx, true, taggedSong{folder: "d3", artist: "Channel", album: "Upload C"})
		if more {
			m.names(t, ctx, 2, approved, model.AlbumTarget{On: m.album})
		}
		m.names(t, ctx, 0, uploadA, model.AlbumTarget{Off: true})
		if err := m.lib.EditFields(ctx, m.pids[1], map[string]string{"album": "Mine"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockOn, Album: model.AlbumTarget{On: m.album}}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for _, more := range []bool{false, true} {
		for _, et := range []model.MergeEntity{model.MergeAlbum, model.MergeReleaseGroup} {
			t.Run(fmt.Sprintf("the %s, another song there %v", et, more), func(t *testing.T) {
				t.Parallel()
				m := left(t, more)
				pid := m.album
				if et == model.MergeReleaseGroup {
					pid = m.group(t, m.album)
				}
				if _, err := m.lib.RenameEntity(ctx, et, pid, map[string]string{"album": "One Deluxe"}, waxbin.RenameOptions{WriteBack: true}); err != nil {
					t.Fatal(err)
				}
				m.twice(t, func(when string) {
					if got := m.titleOf(t, ctx, 1); got != "One Deluxe "+releaseX || m.on(t, 1) != m.album {
						t.Errorf("%s: the song is on %q, want the album renamed", when, got)
					}
					v, err := m.lib.Get(ctx, m.pids[1])
					if err != nil {
						t.Fatal(err)
					}
					if tag := rawTag(t, ctx, m.path(t, 1), "ALBUM"); v.Album != "Mine" || !slices.Equal(tag, []string{"Mine"}) {
						t.Errorf("%s: the song says %q and its file %q, want Mine", when, v.Album, tag)
					}
					if more {
						if tag := rawTag(t, ctx, m.path(t, 2), "ALBUM"); !slices.Equal(tag, []string{"One Deluxe"}) || m.on(t, 2) != m.album {
							t.Errorf("%s: the other song's file says %q, want One Deluxe", when, tag)
						}
					}
				})
			})
		}
	}
	t.Run("known by no id, beside a song of its names", func(t *testing.T) {
		t.Parallel()
		m := newSongs(t, ctx, taggedSong{folder: "d1", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: "d2", artist: "Channel", album: "Upload B"},
			taggedSong{folder: "d3", artist: "Channel", album: "Upload C"})
		m.names(t, ctx, 1, nil, model.AlbumTarget{On: m.album})
		m.names(t, ctx, 2, approved, model.AlbumTarget{On: m.album})
		m.names(t, ctx, 0, map[string]string{"album": "Other"}, model.AlbumTarget{})
		if _, err := m.lib.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "One Deluxe"}, waxbin.RenameOptions{WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		m.twice(t, func(when string) {
			if got := m.albums(t); got != "122" || m.on(t, 1) != m.album || m.titleOf(t, ctx, 1) != "One Deluxe -" {
				t.Errorf("%s: the songs are on albums %s, the second on %q, want it and the third on One Deluxe", when, got, m.titleOf(t, ctx, 1))
			}
			if tag := rawTag(t, ctx, m.path(t, 1), "ALBUM"); !slices.Equal(tag, []string{"Upload B"}) {
				t.Errorf("%s: the second song's file says %q, want Upload B", when, tag)
			}
		})
	})
	t.Run("with an album artist nobody carries", func(t *testing.T) {
		t.Parallel()
		m := left(t, false)
		rename := func(albumArtist string) error {
			_, err := m.lib.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "One Deluxe", "album_artist": albumArtist}, waxbin.RenameOptions{WriteBack: true})
			return err
		}
		if err := rename("Gamma"); !waxerr.Is(err, waxerr.CodeInvalid) || m.titleOf(t, ctx, 1) != "One "+releaseX {
			t.Errorf("another album artist: %v, and the album is %q, want it refused", err, m.titleOf(t, ctx, 1))
		}
		// The one it has, as a form sends it back.
		if err := rename("Alfa"); err != nil || m.titleOf(t, ctx, 1) != "One Deluxe "+releaseX {
			t.Errorf("the album artist it has: %v, and the album is %q", err, m.titleOf(t, ctx, 1))
		}
	})
	t.Run("the album's own song in the trash", func(t *testing.T) {
		t.Parallel()
		m := twoDownloads(t, ctx, true)
		m.names(t, ctx, 1, map[string]string{"album": "Mine"}, model.AlbumTarget{On: m.album})
		trashOne(t, ctx, m.lib, m.pids[0], model.DeleteTrash)
		if _, err := m.lib.RenameEntity(ctx, model.MergeAlbum, m.album, map[string]string{"album": "One Deluxe"}, waxbin.RenameOptions{WriteBack: true}); err != nil {
			t.Fatal(err)
		}
		m.twice(t, func(when string) {
			if tag := rawTag(t, ctx, m.path(t, 1), "ALBUM"); !slices.Equal(tag, []string{"Mine"}) || m.titleOf(t, ctx, 1) != "One Deluxe "+releaseX {
				t.Errorf("%s: the song's file says %q and it is on %q, want Mine on One Deluxe", when, tag, m.titleOf(t, ctx, 1))
			}
		})
	})
	t.Run("the song retitled", func(t *testing.T) {
		t.Parallel()
		m := left(t, false)
		if err := m.lib.EditFields(ctx, m.pids[1], map[string]string{"album": "Mine 2"}, waxbin.EditOptions{WriteBack: true, Force: model.ForceAll}); err != nil {
			t.Fatal(err)
		}
		m.twice(t, func(when string) {
			if got := m.releaseLine(t, ctx); got != wholeRelease || m.titleOf(t, ctx, 1) != "Mine 2 -" {
				t.Errorf("%s: the album is %q and the song on %q, want the album as it was and the song off it", when, got, m.titleOf(t, ctx, 1))
			}
		})
	})
}

// TestTheOwnSongOfAMergedAlbumIsRetitled: two songs of one release came in folders of their own and their
// albums were merged. The one the album is keyed by is given another title. It is that song's alone, and
// the album is left to the other with its star, its cover and its id, whether the files name that or not.
func TestTheOwnSongOfAMergedAlbumIsRetitled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, id := range []string{"", releaseX} {
		t.Run("id "+id, func(t *testing.T) {
			t.Parallel()
			m := newSongs(t, ctx, taggedSong{folder: "d1", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: "d2", artist: "Alfa", albumArtist: "Alfa", album: "One"})
			if _, err := m.lib.Merge(ctx, model.MergeAlbum, m.album, m.on(t, 1)); err != nil {
				t.Fatal(err)
			}
			m.star(t, ctx, m.album)
			if err := m.lib.SetEntityArt(ctx, model.ArtAlbum, m.album, model.ArtRoleFront, coverPNG(t), waxbin.ArtEditOptions{}); err != nil {
				t.Fatal(err)
			}
			if id != "" {
				if _, err := m.lib.EditEntity(ctx, model.MergeAlbum, m.album, map[string]string{"mbid": id}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
					t.Fatal(err)
				}
			}
			was := m.releaseLine(t, ctx)
			m.names(t, ctx, 0, map[string]string{"album": "Other"}, model.AlbumTarget{})
			m.twice(t, func(when string) {
				if got := m.releaseLine(t, ctx); got != was || m.on(t, 1) != m.album {
					t.Errorf("%s: the album is %q and the second song on %q, want it on %q", when, got, m.titleOf(t, ctx, 1), was)
				}
				if got := m.titleOf(t, ctx, 0); got != "Other -" {
					t.Errorf("%s: the first song is on %q, want Other of its own", when, got)
				}
				if r, _ := fileIDs(t, m.path(t, 0)); r != "" {
					t.Errorf("%s: the first song's file names %s still", when, r)
				}
				if owed := owedFields(t, ctx, m.db, m.pids[0]); owed != "" {
					t.Errorf("%s: the first song's file is owed %q", when, owed)
				}
			})
			m.names(t, ctx, 0, map[string]string{"album": "One"}, model.AlbumTarget{})
			m.twice(t, func(when string) {
				if got := m.albums(t); got != "11" {
					t.Errorf("%s: given its title back the songs are on albums %s, want one", when, got)
				}
			})
		})
	}
}

// TestTheOwnSongOfAnAlbumOfPutOnSongsIsRetitled: two songs somebody put on the album keep it.
func TestTheOwnSongOfAnAlbumOfPutOnSongsIsRetitled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newSongs(t, ctx, taggedSong{folder: "d1", artist: "Alfa", albumArtist: "Alfa", album: "One"}, taggedSong{folder: "d2", artist: "Channel", album: "Upload B"},
		taggedSong{folder: "d3", artist: "Channel", album: "Upload C"})
	m.star(t, ctx, m.album)
	m.names(t, ctx, 1, approved, model.AlbumTarget{On: m.album})
	m.names(t, ctx, 2, approved, model.AlbumTarget{On: m.album})
	m.names(t, ctx, 0, map[string]string{"album": "Other"}, model.AlbumTarget{})
	m.twice(t, func(when string) {
		if got := m.albums(t); got != "122" || m.on(t, 1) != m.album || m.titleOf(t, ctx, 1) != "One -" || m.titleOf(t, ctx, 0) != "Other -" {
			t.Errorf("%s: the songs are on albums %s, %q and %q, want the two put there on One", when, got, m.titleOf(t, ctx, 0), m.titleOf(t, ctx, 1))
		}
		m.wantStarred(t, ctx, m.album)
	})
}
