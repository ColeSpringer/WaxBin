package sqlite

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// flaggedSong is a song of an album titled Album in the folder its path names, as iTunes leaves the
// songs of one artist's best-of: with the compilation flag and no album artist.
func flaggedSong(path, artist string) trackSpec {
	s := anchorSong(path, artist)
	s.compilation = true
	return s
}

// bestOf is a catalog of a starred best-of by A in the folder x.
type bestOf struct {
	st           *Store
	lib          *model.Library
	specs        []trackSpec
	pids         []model.PID
	album, group model.PID
}

func newBestOf(t *testing.T, specs ...trackSpec) *bestOf {
	t.Helper()
	b := &bestOf{}
	b.st, b.lib = entityFixture(t)
	for _, s := range specs {
		b.add(t, s)
	}
	b.album = albumPIDByItem(t, b.st, b.pids[0])
	b.group = b.groupOf(t, b.pids[0])
	for kind, pid := range map[model.MergeEntity]model.PID{model.MergeAlbum: b.album, model.MergeReleaseGroup: b.group} {
		if _, err := b.st.SetEntityStar(context.Background(), "", kind, pid, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func (b *bestOf) add(t *testing.T, s trackSpec) model.PID {
	t.Helper()
	pid := putTrack(t, b.st, b.lib.ID, s).ItemPID
	b.specs, b.pids = append(b.specs, s), append(b.pids, pid)
	return pid
}

// retag reads song i again as change leaves its tags.
func (b *bestOf) retag(t *testing.T, i int, change func(s *trackSpec)) {
	t.Helper()
	change(&b.specs[i])
	b.specs[i].content += "b"
	putTrack(t, b.st, b.lib.ID, b.specs[i])
}

func (b *bestOf) groupOf(t *testing.T, item model.PID) model.PID {
	t.Helper()
	return model.PID(scalarStr(t, b.st, `SELECT rg.pid FROM track t JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(item)))
}

// want checks the albums there are, and that the songs on are on the album and the release group the
// best-of was made as.
func (b *bestOf) want(t *testing.T, step string, on []int, albums ...string) {
	t.Helper()
	wantAlbums(t, b.st, step, albums...)
	for _, i := range on {
		if got := albumPIDByItem(t, b.st, b.pids[i]); got != b.album {
			t.Errorf("%s: song %d is on album %s, want %s", step, i+1, got, b.album)
		}
		if got := b.groupOf(t, b.pids[i]); got != b.group {
			t.Errorf("%s: song %d is in group %s, want %s", step, i+1, got, b.group)
		}
	}
	wantSearchInStep(t, b.st)
}

// filedUnder is who each song's track row is filed under, by title.
func filedUnder(t *testing.T, st *Store) map[string]string {
	t.Helper()
	rows, err := st.rdb().Query(`SELECT pi.title, COALESCE(a.name, '') || ', ' || COALESCE(ga.name, '') FROM track t JOIN playable_item pi ON pi.id = t.item_id AND pi.state <> 'archived'
		LEFT JOIN artist a ON a.id = t.album_artist_id LEFT JOIN album al ON al.id = t.album_id LEFT JOIN release_group rg ON rg.id = al.release_group_id
		LEFT JOIN artist ga ON ga.id = rg.primary_artist_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var title, filed string
		if err := rows.Scan(&title, &filed); err != nil {
			t.Fatal(err)
		}
		out[title] = filed
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestAFlaggedBestOfIsItsArtists: one artist's songs with the flag and no album artist are an album of
// that artist's, whichever is read first and whoever is a guest on it, and go on stating no album artist.
func TestAFlaggedBestOfIsItsArtists(t *testing.T) {
	t.Parallel()
	songs := []trackSpec{flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A feat. B"), flaggedSong("/lib/x/three.flac", "A; C")}
	for first := range songs {
		st, lib := entityFixture(t)
		for i := range songs {
			putTrack(t, st, lib.ID, songs[(first+i)%len(songs)])
		}
		wantAlbums(t, st, "scan", "Album by A of 3")
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_artist <> ''"); n != 0 {
			t.Errorf("%d songs state an album artist, want none", n)
		}
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM item_contributor WHERE role = 'album_artist'"); n != 0 {
			t.Errorf("%d album artists credited, want none", n)
		}
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name = 'Various Artists'"); n != 0 {
			t.Error("the catalog has a Various Artists that nothing is by")
		}
	}
}

// TestASecondArtistMakesACompilation: a song by somebody else turns a best-of into a compilation, in
// whatever order its songs are read, and its going turns it back. It is one album all along.
func TestASecondArtistMakesACompilation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const mine, various = "Album by A of 2", "Album by Various Artists of 3"
	for name, c := range map[string]struct {
		do   func(t *testing.T, b *bestOf) error
		want []string
	}{
		"trashed": {func(t *testing.T, b *bestOf) error { trashFile(t, b.st, memberFile(t, b.st, b.pids[2])); return nil }, []string{mine}},
		"another title": {func(t *testing.T, b *bestOf) error {
			b.retag(t, 2, func(s *trackSpec) { s.album = "Other" })
			return nil
		}, []string{mine, "Other by B of 1"}},
		"an album artist": {func(t *testing.T, b *bestOf) error {
			b.retag(t, 2, func(s *trackSpec) { s.albumArt = "B" })
			return nil
		}, []string{mine, "Album by B of 1"}},
		"no flag": {func(t *testing.T, b *bestOf) error {
			b.retag(t, 2, func(s *trackSpec) { s.compilation = false })
			return nil
		}, []string{mine, "Album by B of 1"}},
		"the artist's after all": {func(t *testing.T, b *bestOf) error {
			b.retag(t, 2, func(s *trackSpec) { s.artist = "A" })
			return nil
		}, []string{"Album by A of 3"}},
		"its title edited": {func(t *testing.T, b *bestOf) error {
			return b.st.EditItemFields(ctx, b.pids[2], map[string]string{"album": "Other"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
		}, []string{mine, "Other by B of 1"}},
		"its flag edited": {func(t *testing.T, b *bestOf) error {
			return b.st.EditItemFields(ctx, b.pids[2], map[string]string{"compilation": "false"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
		}, []string{mine, "Album by B of 1"}},
		"its artist edited": {func(t *testing.T, b *bestOf) error {
			return b.st.EditItemFields(ctx, b.pids[2], map[string]string{"artist": "A"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
		}, []string{"Album by A of 3"}},
		"its artist credited": {func(t *testing.T, b *bestOf) error {
			_, _, err := b.st.SetItemCredits(ctx, b.pids[2], model.RoleArtist, []string{"A"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}, []string{"Album by A of 3"}},
		"an album artist credited": {func(t *testing.T, b *bestOf) error {
			_, _, err := b.st.SetItemCredits(ctx, b.pids[2], model.RoleAlbumArtist, []string{"B"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}, []string{mine, "Album by B of 1"}},
		"put on another album": {func(t *testing.T, b *bestOf) error {
			other := putTrack(t, b.st, b.lib.ID, trackSpec{path: "/lib/y/four.flac", essence: "e4", content: "c4", title: "four", artist: "B", album: "Mine"}).ItemPID
			_, err := b.st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: b.pids[2], Album: model.AlbumTarget{On: albumPIDByItem(t, b.st, other)}}},
				userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}, []string{mine, "Mine by B of 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"))
			b.want(t, "a best-of", []int{0, 1}, mine)
			b.add(t, flaggedSong("/lib/x/three.flac", "B"))
			b.want(t, "a song by B", []int{0, 1, 2}, various)
			if err := c.do(t, b); err != nil {
				t.Fatal(err)
			}
			b.want(t, "without it", []int{0, 1}, slices.Sorted(slices.Values(c.want))...)
		})
	}
	for first := range 3 {
		songs := []trackSpec{flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), flaggedSong("/lib/x/three.flac", "B")}
		b := newBestOf(t, songs[first])
		b.add(t, songs[(first+1)%3])
		b.add(t, songs[(first+2)%3])
		b.want(t, "read from song "+songs[first].title, []int{0, 1, 2}, various)
	}
}

// TestTwoBestOfsOfOneTitleAreTwoGroups: two artists' Greatest Hits in folders of their own are two
// albums in two groups, and neither is Various Artists'.
func TestTwoBestOfsOfOneTitleAreTwoGroups(t *testing.T) {
	t.Parallel()
	b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"))
	b.add(t, flaggedSong("/lib/y/three.flac", "B"))
	b.add(t, flaggedSong("/lib/y/four.flac", "B"))
	b.want(t, "scan", []int{0, 1}, "Album by A of 2", "Album by B of 2")
	if n := scalarInt(t, b.st, "SELECT COUNT(*) FROM release_group"); n != 2 {
		t.Errorf("%d release groups, want 2", n)
	}
}

// TestAMergedBestOfIsJudgedWhole: the halves of a best-of lie in two folders and are merged. A song by
// somebody else beside either, or merged in, makes all of it a compilation, and its going takes that back.
func TestAMergedBestOfIsJudgedWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	merged := func(t *testing.T) *bestOf {
		b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), flaggedSong("/lib/y/three.flac", "A"))
		if _, err := b.st.MergeEntity(ctx, model.MergeAlbum, b.album, albumPIDByItem(t, b.st, b.pids[2])); err != nil {
			t.Fatal(err)
		}
		b.want(t, "merged", []int{0, 1, 2}, "Album by A of 3")
		return b
	}
	again := func(t *testing.T, b *bestOf) {
		for i := range b.specs {
			b.retag(t, i, func(*trackSpec) {})
		}
	}

	b := merged(t)
	b.add(t, flaggedSong("/lib/x/four.flac", "B"))
	b.want(t, "a song by B beside the first half", []int{0, 1, 2, 3}, "Album by Various Artists of 4")
	again(t, b)
	b.want(t, "read again", []int{0, 1, 2, 3}, "Album by Various Artists of 4")
	b.add(t, flaggedSong("/lib/y/five.flac", "C"))
	b.want(t, "and one beside the second", []int{0, 1, 2, 3, 4}, "Album by Various Artists of 5")
	trashFile(t, b.st, memberFile(t, b.st, b.pids[3]))
	trashFile(t, b.st, memberFile(t, b.st, b.pids[4]))
	b.want(t, "both gone", []int{0, 1, 2}, "Album by A of 3")
	b.add(t, flaggedSong("/lib/y/six.flac", "A"))
	b.want(t, "one more by A beside the second half", []int{0, 1, 2, 5}, "Album by A of 4")

	b = merged(t)
	b.add(t, flaggedSong("/lib/z/four.flac", "B"))
	if _, err := b.st.MergeEntity(ctx, model.MergeAlbum, b.album, albumPIDByItem(t, b.st, b.pids[3])); err != nil {
		t.Fatal(err)
	}
	b.want(t, "B's merged in", []int{0, 1, 2, 3}, "Album by Various Artists of 4")
	again(t, b)
	b.want(t, "B's merged in and read again", []int{0, 1, 2, 3}, "Album by Various Artists of 4")
}

// TestABestOfGoesAlongWhole: a best-of has a song with no flag merged into it and one that somebody put
// there. They stay on it as a song by somebody else makes a compilation of it, and as that one goes.
func TestABestOfGoesAlongWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bonus, guest := anchorSong("/lib/y/three.flac", "A"), anchorSong("/lib/z/four.flac", "Z")
	bonus.album, guest.album = "Bonus", "Mine"
	b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), bonus, guest)
	if _, err := b.st.MergeEntity(ctx, model.MergeAlbum, b.album, albumPIDByItem(t, b.st, b.pids[2])); err != nil {
		t.Fatal(err)
	}
	if _, err := b.st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: b.pids[3], Album: model.AlbumTarget{On: b.album}}}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	b.want(t, "a best-of", []int{0, 1, 2, 3}, "Album by A of 4")
	b.add(t, flaggedSong("/lib/x/five.flac", "B"))
	b.want(t, "a song by B", []int{0, 1, 2, 3, 4}, "Album by Various Artists of 5")
	for i := range b.specs {
		b.retag(t, i, func(*trackSpec) {})
	}
	b.want(t, "read again", []int{0, 1, 2, 3, 4}, "Album by Various Artists of 5")
	trashFile(t, b.st, memberFile(t, b.st, b.pids[4]))
	b.want(t, "B's gone", []int{0, 1, 2, 3}, "Album by A of 4")
}

// TestSongsWithNoFlagKeepTheirAlbum: some of one artist's album have the flag. They are on it until a song
// by somebody else beside them makes a compilation of those that have it, and again once that goes.
func TestSongsWithNoFlagKeepTheirAlbum(t *testing.T) {
	t.Parallel()
	b := newBestOf(t, anchorSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), flaggedSong("/lib/x/three.flac", "A"))
	b.want(t, "scan", []int{0, 1, 2}, "Album by A of 3")
	b.add(t, flaggedSong("/lib/x/four.flac", "B"))
	b.want(t, "a song by B", []int{0}, "Album by A of 1", "Album by Various Artists of 3")
	trashFile(t, b.st, memberFile(t, b.st, b.pids[3]))
	b.want(t, "B's gone", []int{0, 1, 2}, "Album by A of 3")
}

// TestABestOfWithAnIDIsJudgedByItsSongs: an album keyed by the release or the release group its files
// name has no title in its key, and is its artist's or a compilation all the same.
func TestABestOfWithAnIDIsJudgedByItsSongs(t *testing.T) {
	t.Parallel()
	const id = "e0000000-0000-4000-8000-000000000002"
	for name, tag := range map[string]func(s *trackSpec){
		"release":             func(s *trackSpec) { s.mbRelease = id },
		"release group":       func(s *trackSpec) { s.mbReleaseGroup = id },
		"release and a group": func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = id, "e0000000-0000-4000-8000-000000000003" },
	} {
		tagged := func(path, artist string) trackSpec {
			s := flaggedSong(path, artist)
			tag(&s)
			return s
		}
		b := newBestOf(t, tagged("/lib/x/one.flac", "A"), tagged("/lib/x/two.flac", "A"))
		b.want(t, name, []int{0, 1}, "Album by A of 2")
		b.add(t, tagged("/lib/x/three.flac", "B"))
		b.add(t, tagged("/lib/x/four.flac", "B"))
		b.want(t, name+", two by B", []int{0, 1, 2, 3}, "Album by Various Artists of 4")
		for _, s := range filedUnder(t, b.st) {
			if s != "Various Artists, Various Artists" {
				t.Errorf("%s: a song is filed under %s", name, s)
			}
		}
		b.retag(t, 2, func(s *trackSpec) { s.artist = "A" })
		b.retag(t, 3, func(s *trackSpec) { s.artist = "A" })
		b.want(t, name+", all A's", []int{0, 1, 2, 3}, "Album by A of 4")
	}
}

// TestTwoReleasesInOneFolderAreJudgedApart: two best-ofs of one title share a folder and name the
// release each is, or its group, so neither says whose the other is.
func TestTwoReleasesInOneFolderAreJudgedApart(t *testing.T) {
	t.Parallel()
	for _, group := range []bool{false, true} {
		x, y := flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "B")
		at, other := &x.mbRelease, &y.mbRelease
		if group {
			at, other = &x.mbReleaseGroup, &y.mbReleaseGroup
		}
		*at, *other = "e0000000-0000-4000-8000-000000000002", "e0000000-0000-4000-8000-000000000003"
		b := newBestOf(t, x, y)
		b.want(t, "scan", []int{0}, "Album by A of 1", "Album by B of 1")
	}
}

// TestABestOfAndACompilationShareAFolder: a song of each of two albums of one title is organized into one
// folder, as a layout by artist has it. Read again each is on its own album, and a song more is on the one
// that is its artist's, or with none of theirs there on the compilation.
func TestABestOfAndACompilationShareAFolder(t *testing.T) {
	t.Parallel()
	for _, alone := range []bool{true, false} {
		songs := []trackSpec{flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/z/two.flac", "A"), flaggedSong("/lib/z/three.flac", "B")}
		if !alone {
			songs = append(songs, flaggedSong("/lib/x/four.flac", "A"))
		}
		b := newBestOf(t, songs...)
		various := albumPIDByItem(t, b.st, b.pids[1])
		for _, i := range []int{0, 1} {
			to := "/lib/y/" + filepath.Base(b.specs[i].path)
			organizeMove(t, b.st, b.specs[i].path, to)
			b.specs[i].path = to
		}
		for i := range b.specs {
			b.retag(t, i, func(*trackSpec) {})
		}
		best := []int{0, 3}[:len(songs)-2]
		b.want(t, "read again", best, []string{"Album by A of 1", "Album by A of 2"}[len(songs)-3], "Album by Various Artists of 2")
		mine, theirs := b.add(t, flaggedSong("/lib/y/five.flac", "A")), b.add(t, flaggedSong("/lib/y/six.flac", "C"))
		if got := albumPIDByItem(t, b.st, mine); got != b.album {
			t.Errorf("one more by A is on %s, want %s", got, b.album)
		}
		if got := albumPIDByItem(t, b.st, theirs); got != various {
			t.Errorf("one by C is on %s, want %s", got, various)
		}
	}
}

// TestAnEditOfABestOf: an edit that leaves a best-of by one artist leaves it that artist's, and one that
// gives a song to somebody else makes a compilation of it.
func TestAnEditOfABestOf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	plain := func() []trackSpec {
		return []trackSpec{anchorSong("/lib/x/one.flac", "A"), anchorSong("/lib/x/two.flac", "A"), anchorSong("/lib/x/three.flac", "A feat. B")}
	}
	flagged := func() []trackSpec {
		out := plain()
		for i := range out {
			out[i].compilation = true
		}
		return out
	}
	for name, c := range map[string]struct {
		songs []trackSpec
		edits []map[string]string // of each song in order, the last of every one left
		on    []int
		want  []string
	}{
		"flagged":                 {plain(), []map[string]string{{"compilation": "true"}}, []int{0, 1, 2}, []string{"Album by A of 3"}},
		"the flag taken off":      {flagged(), []map[string]string{{"compilation": "false"}}, []int{0, 1, 2}, []string{"Album by A of 3"}},
		"one flagged":             {plain(), []map[string]string{{"compilation": "true"}, nil}, []int{0, 1, 2}, []string{"Album by A of 3"}},
		"another name":            {flagged(), []map[string]string{{"artist": "Z"}}, []int{0, 1, 2}, []string{"Album by Z of 3"}},
		"one by B":                {flagged(), []map[string]string{{"artist": "B"}, nil}, []int{0, 1, 2}, []string{"Album by Various Artists of 3"}},
		"each by another":         {flagged(), []map[string]string{{"artist": "B"}, {"artist": "C"}, {"artist": "D"}}, []int{0, 1, 2}, []string{"Album by Various Artists of 3"}},
		"another title":           {flagged(), []map[string]string{{"album": "Hits"}}, []int{0, 1, 2}, []string{"Hits by A of 3"}},
		"one retitled":            {flagged(), []map[string]string{{"album": "Hits"}, nil}, []int{1, 2}, []string{"Album by A of 2", "Hits by A of 1"}},
		"one retitled, B's":       {flagged(), []map[string]string{{"album": "Hits", "artist": "B"}, nil}, []int{1, 2}, []string{"Album by A of 2", "Hits by B of 1"}},
		"an album artist":         {flagged(), []map[string]string{{"album_artist": "Various Artists"}}, []int{0, 1, 2}, []string{"Album by Various Artists of 3"}},
		"no artist on any of it":  {flagged(), []map[string]string{{"artist": ""}}, nil, []string{"Album by Various Artists of 3"}},
		"no artist on one":        {flagged(), []map[string]string{{"artist": ""}, nil}, []int{0, 1, 2}, []string{"Album by Various Artists of 3"}},
		"no title on one of them": {flagged(), []map[string]string{{"album": ""}, nil}, []int{1, 2}, []string{"Album by A of 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBestOf(t, c.songs...)
			b.want(t, "scan", []int{0, 1, 2}, "Album by A of 3")
			var edits []model.ItemFieldEdit
			for i, pid := range b.pids {
				if fields := c.edits[min(i, len(c.edits)-1)]; fields != nil {
					edits = append(edits, model.ItemFieldEdit{ItemPID: pid, Fields: fields})
				}
			}
			if _, err := b.st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
				t.Fatal(err)
			}
			b.want(t, "edited", c.on, c.want...)
		})
	}
}

// TestACompilationsSongsEditedToOneArtist: every song of a compilation is given one artist, in one edit
// or song by song, by the field or by the credit.
func TestACompilationsSongsEditedToOneArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, edit := range map[string]func(t *testing.T, b *bestOf) error{
		"at once": func(t *testing.T, b *bestOf) error {
			_, err := b.st.EditManyFields(ctx, b.pids, map[string]string{"artist": "A"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		},
		"one by one": func(t *testing.T, b *bestOf) error {
			for _, pid := range b.pids {
				if err := b.st.EditItemFields(ctx, pid, map[string]string{"artist": "A"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					return err
				}
			}
			return nil
		},
		"by the credit": func(t *testing.T, b *bestOf) error {
			var edits []model.ItemCreditEdit
			for _, pid := range b.pids {
				edits = append(edits, model.ItemCreditEdit{ItemPID: pid, Role: model.RoleArtist, Names: []string{"A"}})
			}
			_, err := b.st.SetItemCreditsBatch(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		},
	} {
		b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "B"), flaggedSong("/lib/x/three.flac", "C"))
		b.want(t, name+", before", []int{0, 1, 2}, "Album by Various Artists of 3")
		if err := edit(t, b); err != nil {
			t.Fatal(err)
		}
		b.want(t, name, []int{0, 1, 2}, "Album by A of 3")
	}
}

// TestACompilationThatSaysSoStaysOne: most of a compilation's files state Various Artists, and one has
// the flag alone. It is theirs, and stays so as the others lose the name.
func TestACompilationThatSaysSoStaysOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stated := func(path, artist string) trackSpec {
		s := flaggedSong(path, artist)
		s.albumArt = "Various Artists"
		return s
	}
	for _, lastFirst := range []bool{false, true} {
		songs := []trackSpec{stated("/lib/x/one.flac", "A"), stated("/lib/x/two.flac", "B"), flaggedSong("/lib/x/three.flac", "C")}
		if lastFirst {
			slices.Reverse(songs)
		}
		b := newBestOf(t, songs...)
		b.want(t, "scan", []int{0, 1, 2}, "Album by Various Artists of 3")
		if _, err := b.st.EditManyFields(ctx, b.pids, map[string]string{"album_artist": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
		b.want(t, "the name taken off", []int{0, 1, 2}, "Album by Various Artists of 3")
	}
	b := newBestOf(t, stated("/lib/x/one.flac", "A"), stated("/lib/x/two.flac", "A"))
	if _, err := b.st.EditManyFields(ctx, b.pids, map[string]string{"album_artist": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	b.want(t, "a best-of that said Various Artists", []int{0, 1}, "Album by A of 2")
}

// TestASongBackFromTheTrashSaysWhoseTheAlbumIs: what each song of an album says of it goes with the
// song to the trash and comes back with it.
func TestASongBackFromTheTrashSaysWhoseTheAlbumIs(t *testing.T) {
	t.Parallel()
	b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), flaggedSong("/lib/x/three.flac", "B"))
	b.want(t, "scan", []int{0, 1, 2}, "Album by Various Artists of 3")
	back := func(i int) { putTrack(t, b.st, b.lib.ID, b.specs[i]) }
	gone := func(i int) { trashFile(t, b.st, memberFile(t, b.st, b.pids[i])) }
	gone(2)
	b.want(t, "B's gone", []int{0, 1}, "Album by A of 2")
	back(2)
	b.want(t, "B's back", []int{0, 1, 2}, "Album by Various Artists of 3")
	if key := scalarStr(t, b.st, "SELECT match_key FROM album WHERE pid = ?", string(b.album)); identity.KeyTitle(key) != "album" || !strings.Contains(key, "various artists") {
		t.Errorf("the album is keyed by %q", key)
	}
	gone(0)
	gone(1)
	b.want(t, "both A's gone", []int{2}, "Album by B of 1")
	gone(2)
	back(0)
	b.want(t, "one of A's back alone", []int{0}, "Album by A of 1")
	back(2)
	back(1)
	b.want(t, "all back", []int{0, 1, 2}, "Album by Various Artists of 3")
}

// TestAMovedCompilationStaysOne: a folder moved by hand is read again song by song, each of which is
// for a moment alone in the folder it went to.
func TestAMovedCompilationStaysOne(t *testing.T) {
	t.Parallel()
	for name, artists := range map[string][]string{"Various Artists": {"A", "B", "C"}, "A": {"A", "A", "A feat. B"}} {
		b := newBestOf(t, flaggedSong("/lib/x/one.flac", artists[0]), flaggedSong("/lib/x/two.flac", artists[1]), flaggedSong("/lib/x/three.flac", artists[2]))
		b.want(t, "scan", []int{0, 1, 2}, "Album by "+name+" of 3")
		for i := range b.specs {
			b.specs[i].path = "/lib/moved/" + filepath.Base(b.specs[i].path)
			putTrack(t, b.st, b.lib.ID, b.specs[i])
		}
		b.want(t, "moved", []int{0, 1, 2}, "Album by "+name+" of 3")
		if n := scalarInt(t, b.st, "SELECT COUNT(*) FROM album"); n != 1 {
			t.Errorf("%d albums once it is moved, want 1", n)
		}
	}
}

// TestAMergeOfArtistsMakesABestOf: two spellings of one artist read as two, and merging them says the
// compilation was one artist's.
func TestAMergeOfArtistsMakesABestOf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := newBestOf(t, flaggedSong("/lib/x/one.flac", "Queen"), flaggedSong("/lib/x/two.flac", "Queeen"))
	b.want(t, "scan", []int{0, 1}, "Album by Various Artists of 2")
	if _, err := b.st.MergeEntity(ctx, model.MergeArtist, entityPID(t, b.st, "artist", "Queen"), entityPID(t, b.st, "artist", "Queeen")); err != nil {
		t.Fatal(err)
	}
	b.want(t, "merged", []int{0, 1}, "Album by Queen of 2")
	for i := range b.specs {
		b.retag(t, i, func(*trackSpec) {})
	}
	b.want(t, "read again", []int{0, 1}, "Album by Queen of 2")
}

// TestAMergeIntoVariousArtistsMakesACompilation: most of a compilation's files state another spelling of
// Various Artists, and merging that into them says whose the flagged one beside those is.
func TestAMergeIntoVariousArtistsMakesACompilation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stated := func(path, artist string) trackSpec {
		s := flaggedSong(path, artist)
		s.albumArt = "VA"
		return s
	}
	b := newBestOf(t, stated("/lib/x/one.flac", "A"), stated("/lib/x/two.flac", "B"), flaggedSong("/lib/x/three.flac", "C"),
		flaggedSong("/lib/y/four.flac", "A"), flaggedSong("/lib/y/five.flac", "B"))
	b.want(t, "scan", []int{0, 1}, "Album by C of 1", "Album by VA of 2", "Album by Various Artists of 2")
	if _, err := b.st.MergeEntity(ctx, model.MergeArtist, entityPID(t, b.st, "artist", "Various Artists"), entityPID(t, b.st, "artist", "VA")); err != nil {
		t.Fatal(err)
	}
	b.want(t, "merged", []int{0, 1, 2}, "Album by Various Artists of 2", "Album by Various Artists of 3")
}

// TestABestOfFollowsItsArtistsRename: the album of a best-of goes by its artist's name.
func TestABestOfFollowsItsArtistsRename(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A feat. B"))
	artist := entityPID(t, b.st, "artist", "A")
	if _, err := b.st.RenameEntity(ctx, model.MergeArtist, artist, map[string]string{"name": "Alpha"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	b.want(t, "renamed", []int{0, 1}, "Album by Alpha of 2")
	if got := entityPID(t, b.st, "artist", "Alpha"); got != artist {
		t.Errorf("Alpha is %s, want %s", got, artist)
	}
	next := flaggedSong("/lib/x/three.flac", "A")
	b.add(t, next)
	b.want(t, "a song read after it", []int{0, 1, 2}, "Album by Alpha of 3")
}

// TestAPartOfACompilationTakesItsTitle: one artist's songs of a flagged compilation have a title of their
// own. Renaming that album, or its release group, to the title of the rest makes them one.
func TestAPartOfACompilationTakesItsTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, n := range [][2]int{{1, 1}, {1, 3}, {3, 3}, {5, 3}} {
		for _, et := range []model.MergeEntity{model.MergeAlbum, model.MergeReleaseGroup} {
			for _, lock := range []model.LockChange{model.LockUnchanged, model.LockOn} {
				st, lib := entityFixture(t)
				var pids []model.PID
				for i := range n[0] + n[1] {
					s := flaggedSong("/lib/x/"+string(rune('a'+i))+".flac", "John Williams")
					if s.album = "Star Wars OST"; i >= n[0] {
						s.album, s.artist = "Star Wars", "Band "+string(rune('A'+i))
					}
					pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
				}
				pid := albumPIDByItem(t, st, pids[0])
				if et == model.MergeReleaseGroup {
					pid = model.PID(scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(pid)))
				}
				rep, err := st.RenameEntity(ctx, et, pid, map[string]string{"album": "Star Wars"}, userAttr, lock.By(nil), model.ForceNone)
				if err != nil {
					t.Errorf("%d and %d songs, %s, lock %q: %v", n[0], n[1], et, lock, err)
					continue
				}
				wantAlbums(t, st, "renamed", "Star Wars by Various Artists of "+strconv.Itoa(len(pids)))
				if stands := cmp.Or(rep.MergedInto, pid); scalarInt(t, st, "SELECT COUNT(*) FROM "+string(et)+" WHERE pid = ?", string(stands)) != 1 {
					t.Errorf("%d and %d songs, %s: the report names %s, which is gone", n[0], n[1], et, stands)
				}
			}
		}
	}
}

// TestABestOfMovedBesideAnother: a layout puts two artists' best-ofs of one title in one folder, or one
// beside a compilation. They are one compilation once the last song is there, as a read of them has it.
func TestABestOfMovedBesideAnother(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		artists []string
		moved   int // how many of the songs, the first of which are in x and the others in y
		to      string
	}{
		"two best-ofs":           {[]string{"A", "A", "B", "B"}, 4, "/lib/v/"},
		"beside a compilation":   {[]string{"A", "A", "B", "C"}, 2, "/lib/y/"},
		"beside another's alone": {[]string{"A", "A", "B", "B"}, 2, "/lib/y/"},
	} {
		b := newBestOf(t, flaggedSong("/lib/x/one.flac", c.artists[0]), flaggedSong("/lib/x/two.flac", c.artists[1]), flaggedSong("/lib/y/three.flac", c.artists[2]), flaggedSong("/lib/y/four.flac", c.artists[3]))
		for i := range c.moved {
			to := c.to + filepath.Base(b.specs[i].path)
			organizeMove(t, b.st, b.specs[i].path, to)
			b.specs[i].path = to
			if rep, err := b.st.VerifyDerived(context.Background()); err != nil || !rep.Consistent() {
				t.Errorf("%s, %d moved: db verify: %+v, %v", name, i+1, rep, err)
			}
		}
		wantAlbums(t, b.st, name, "Album by Various Artists of 4")
		for i := range b.specs {
			b.retag(t, i, func(*trackSpec) {})
		}
		wantAlbums(t, b.st, name+", read again", "Album by Various Artists of 4")
	}
}

// TestADetachSaysWhereTheSongIs: a song by somebody else is taken off a wrong release beside a best-of and
// makes a compilation of that. The report names the album it is on then.
func TestADetachSaysWhereTheSongIs(t *testing.T) {
	t.Parallel()
	wrong := flaggedSong("/lib/x/three.flac", "B")
	wrong.mbRelease = "e0000000-0000-4000-8000-000000000002"
	b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), wrong)
	rep, err := b.st.DetachItemFromMBIDAlbum(context.Background(), b.pids[2], true)
	if err != nil {
		t.Fatal(err)
	}
	b.want(t, "detached", []int{0, 1, 2}, "Album by Various Artists of 3")
	if rep.NewAlbumPID != b.album || rep.NewReleaseGroupPID != b.group {
		t.Errorf("the report names album %s and group %s, want %s and %s", rep.NewAlbumPID, rep.NewReleaseGroupPID, b.album, b.group)
	}
}

// TestACopyBackFromTheTrashHasItsOwnGroup: a best-of has a copy in another folder, which is in the trash
// while the one that stands becomes a compilation, or is given another artist. Brought back it is its
// artist's, in a release group of theirs.
func TestACopyBackFromTheTrashHasItsOwnGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		do   func(t *testing.T, b *bestOf) error
		want string
	}{
		"a compilation": {func(t *testing.T, b *bestOf) error { b.add(t, flaggedSong("/lib/x/three.flac", "B")); return nil }, "Album by Various Artists of 2"},
		"another artist": {func(t *testing.T, b *bestOf) error {
			return b.st.EditItemFields(ctx, b.pids[0], map[string]string{"artist": "Z"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
		}, "Album by Z of 1"},
	} {
		b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/y/two.flac", "A"))
		b.want(t, name, []int{0}, "Album by A of 1", "Album by A of 1")
		trashFile(t, b.st, memberFile(t, b.st, b.pids[1]))
		if err := c.do(t, b); err != nil {
			t.Fatal(err)
		}
		b.want(t, name+", the copy gone", []int{0}, c.want)
		for range 2 {
			b.retag(t, 1, func(*trackSpec) {})
			b.want(t, name+", the copy back", []int{0}, "Album by A of 1", c.want)
			if got := b.groupOf(t, b.pids[1]); got == b.group {
				t.Errorf("%s: the copy is in the group of the other", name)
			}
		}
	}
}

// TestAFlaggedSongWithNoArtistIsListed: a soundtrack's file has the flag and an album artist and names nobody.
func TestAFlaggedSongWithNoArtistIsListed(t *testing.T) {
	t.Parallel()
	s := flaggedSong("/lib/x/one.flac", "")
	s.albumArt = "Soundtrack"
	b := newBestOf(t, s)
	items, err := b.st.QueryItems(context.Background(), query.Query{Entity: query.EntityItems}, "")
	if err != nil || len(items) != 1 || items[0].OwnCompilation {
		t.Errorf("listed %+v, %v", items, err)
	}
}

// TestABestOfKeepsWhatAPassFilled: a date a pass filled on a song of a flagged best-of is its album's, and
// stays as the file is read again, and as another program sets the flag or takes it off.
func TestABestOfKeepsWhatAPassFilled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		flagged bool
		retag   func(s *trackSpec)
	}{
		"read again":    {true, func(*trackSpec) {}},
		"flag set":      {false, func(s *trackSpec) { s.compilation = true }},
		"flag off":      {true, func(s *trackSpec) { s.compilation = false }},
		"by another":    {true, func(s *trackSpec) { s.artist = "B" }},
		"never flagged": {false, func(*trackSpec) {}},
	} {
		song := anchorSong
		if c.flagged {
			song = flaggedSong
		}
		b := newBestOf(t, song("/lib/x/one.flac", "A"), song("/lib/x/two.flac", "A"))
		if err := b.st.EditItemFields(ctx, b.pids[0], map[string]string{"year": "1999"}, model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"},
			model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		c.retag(&b.specs[0])
		b.specs[0].content += "b"
		in := trackSpecInput(b.lib.ID, b.specs[0])
		in.ReResolve, in.PreserveLocks = true, true
		if _, err := b.st.PutScannedTrack(ctx, in); err != nil {
			t.Fatal(err)
		}
		if got := scalarInt(t, b.st, "SELECT COALESCE(t.year, 0) FROM track t JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(b.pids[0])); got != 1999 {
			t.Errorf("%s: the song's year is %d, want the 1999 that was filled", name, got)
		}
	}
}

// TestAFlagSetOnAMergedSongLeavesNoFold: one half of a merged best-of is given the flag. Nobody else's song
// of that title is the album's by it.
func TestAFlagSetOnAMergedSongLeavesNoFold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := newBestOf(t, anchorSong("/lib/y/one.flac", "A"), anchorSong("/lib/y/two.flac", "A"), anchorSong("/lib/x/three.flac", "A"))
	if _, err := b.st.MergeEntity(ctx, model.MergeAlbum, b.album, albumPIDByItem(t, b.st, b.pids[2])); err != nil {
		t.Fatal(err)
	}
	if err := b.st.EditItemFields(ctx, b.pids[2], map[string]string{"compilation": "true"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	b.want(t, "flagged", []int{0, 1, 2}, "Album by A of 3")
	if n := scalarInt(t, b.st, "SELECT COUNT(*) FROM entity_fold WHERE key LIKE '%various artists%'"); n != 0 {
		t.Errorf("%d folds of Various Artists' name are left, want none", n)
	}
	b.add(t, flaggedSong("/lib/x/four.flac", "B"))
	b.want(t, "a song by B", []int{0, 1, 2}, "Album by A of 3", "Album by B of 1")
}

// TestABestOfWithDuets: songs the artist made with others are credited as one name that begins with theirs.
// They are on the best-of, in whatever order the songs are read, and go with its artist.
func TestABestOfWithDuets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	songs := []trackSpec{flaggedSong("/lib/x/one.flac", "Prince"), flaggedSong("/lib/x/two.flac", "Prince & The Revolution"),
		flaggedSong("/lib/x/three.flac", "Prince and the New Power Generation"), flaggedSong("/lib/x/four.flac", "Prince feat. Eve")}
	const best = "Album by Prince of 4"
	for first := range songs {
		for _, back := range []bool{false, true} {
			order := append(slices.Clone(songs[first:]), songs[:first]...)
			if back {
				slices.Reverse(order)
			}
			b := newBestOf(t, order[0])
			for _, s := range order[1:] {
				b.add(t, s)
			}
			b.want(t, "read from "+order[0].title, []int{0, 1, 2, 3}, best)
			for i := range b.specs {
				b.retag(t, i, func(*trackSpec) {})
			}
			b.want(t, "read again", []int{0, 1, 2, 3}, best)
		}
	}
	b := newBestOf(t, songs...)
	b.add(t, flaggedSong("/lib/x/five.flac", "Eve"))
	b.want(t, "a song by Eve", []int{0, 1, 2, 3, 4}, "Album by Various Artists of 5")
	trashFile(t, b.st, memberFile(t, b.st, b.pids[4]))
	b.want(t, "and without it", []int{0, 1, 2, 3}, best)
	if _, err := b.st.RenameEntity(ctx, model.MergeArtist, entityPID(t, b.st, "artist", "Prince"), map[string]string{"name": "TAFKAP"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	b.want(t, "the artist renamed", []int{0, 1, 2, 3}, "Album by TAFKAP of 4")
	// Somebody else's among them is read between two of his.
	b = newBestOf(t, songs[0], flaggedSong("/lib/x/five.flac", "Eve"), songs[1])
	b.want(t, "a song by Eve between", []int{0, 1, 2}, "Album by Various Artists of 3")
	// A song he made with others is theirs once it is all there is.
	b = newBestOf(t, songs[:2]...)
	trashFile(t, b.st, memberFile(t, b.st, b.pids[0]))
	b.want(t, "the other alone", []int{1}, "Album by Prince & The Revolution of 1")
	// With none left that the artist has alone, each of the rest is somebody's.
	b = newBestOf(t, songs[:3]...)
	trashFile(t, b.st, memberFile(t, b.st, b.pids[0]))
	b.want(t, "no song of his alone", []int{1, 2}, "Album by Various Artists of 2")
	trashFile(t, b.st, memberFile(t, b.st, b.pids[1]))
	b.want(t, "one song", []int{2}, "Album by Prince and the New Power Generation of 1")
}

// TestASongFiledAmissIsRepaired: a best-of is left under Various Artists. The check counts its songs and the
// repair files them.
func TestASongFiledAmissIsRepaired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := newBestOf(t, flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), flaggedSong("/lib/x/three.flac", "B"))
	// As it stood once B's song was gone.
	if _, err := b.st.wdb().ExecContext(ctx, "UPDATE track SET artist = 'A', artist_id = (SELECT id FROM artist WHERE name = 'A'), artist_sort_key = 'a'"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.st.wdb().ExecContext(ctx, "UPDATE item_contributor SET artist_id = (SELECT id FROM artist WHERE name = 'A')"); err != nil {
		t.Fatal(err)
	}
	if rep, err := b.st.VerifyDerived(ctx); err != nil || rep.Consistent() {
		t.Errorf("the check finds nothing: %+v, %v", rep, err)
	}
	if _, err := b.st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	wantAlbums(t, b.st, "repaired", "Album by A of 3")
	if got := albumPIDByItem(t, b.st, b.pids[0]); got != b.album {
		t.Errorf("the album is %s, want %s", got, b.album)
	}
}

// TestARebuildFilesFlaggedSongsAlike: whatever became of a catalog by reads, edits and deletions, one
// built anew of the same files has each song under the same artist.
func TestARebuildFilesFlaggedSongsAlike(t *testing.T) {
	t.Parallel()
	songs := []trackSpec{
		flaggedSong("/lib/x/one.flac", "A"), flaggedSong("/lib/x/two.flac", "A"), anchorSong("/lib/x/three.flac", "A"), anchorSong("/lib/x/four.flac", "B"),
		flaggedSong("/lib/y/five.flac", "A"), flaggedSong("/lib/y/six.flac", "B"), flaggedSong("/lib/z/seven.flac", "B"), flaggedSong("/lib/z/eight.flac", ""),
	}
	b := newBestOf(t, songs...)
	b.retag(t, 3, func(s *trackSpec) { s.compilation = true })
	b.retag(t, 5, func(s *trackSpec) { s.artist = "A feat. B" })
	b.retag(t, 7, func(s *trackSpec) { s.artist = "B" })
	st, lib := entityFixture(t)
	for _, s := range slices.Backward(b.specs) {
		putTrack(t, st, lib.ID, s)
	}
	got, want := filedUnder(t, b.st), filedUnder(t, st)
	for title := range want {
		if got[title] != want[title] {
			t.Errorf("%s is filed under %s, and by a new catalog under %s", title, got[title], want[title])
		}
	}
	wantAlbums(t, b.st, "the catalog", albumsBy(t, st)...)
}

// TestWhatJudgesAnAlbumSeeksItsIndexes: every write asks after the albums it touched, so finding those
// beside one and the flagged songs on them reads neither table through.
func TestWhatJudgesAnAlbumSeeksItsIndexes(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	for name, c := range map[string]struct {
		q     string
		args  []any
		index string
	}{
		"the albums of a title and folder": {judgedAlbumsQ, []any{"x"}, "album_place"},
		"who the flagged songs of one are": {flaggedEndQ("DESC"), []any{1, 0}, "track_flagged (album_id=? AND own_compilation=?)"},
		"the flagged songs beside a file":  {besideQ, []any{"[1]", 1, 1, "x"}, "album_place"},
	} {
		plan := queryPlan(t, st, c.q, c.args...)
		if !strings.Contains(plan, c.index) || strings.Contains(plan, "TEMP B-TREE FOR ORDER BY") || strings.Contains(plan, "SCAN t\n") || strings.Contains(plan, "SCAN al\n") {
			t.Errorf("%s:\n%s", name, plan)
		}
	}
}
