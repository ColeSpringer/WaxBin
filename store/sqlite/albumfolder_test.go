package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testpath"
	"github.com/colespringer/waxbin/model"
)

// TestAnAlbumAnswersWhereItsFilesAre: the key names a folder the album has files in and its
// folds the others, so a song added where any of them is joins it, and one put in a folder
// they have all left starts an album of its own.
func TestAnAlbumAnswersWhereItsFilesAre(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	at := map[string]string{}
	add := func(folder, n string) model.PID {
		spec := xTrack("Alpha", "One", folder+n)
		spec.path = "/lib/" + folder + "/" + n + ".flac"
		at[n] = spec.path
		return albumPIDByItem(t, st, putTrack(t, st, lib.ID, spec).ItemPID)
	}
	album := add("in", "1")
	add("in", "2")
	add("in", "3")
	move := func(n, folder string) {
		to := "/lib/" + folder + "/" + n + ".flac"
		organizeMove(t, st, at[n], to)
		at[n] = to
	}
	want := func(step, key string, folds ...string) {
		t.Helper()
		if got := albumKeyFolder(scalarStr(t, st, "SELECT match_key FROM album WHERE pid = ?", string(album))); got != identity.MatchKey("/lib/"+key) {
			t.Errorf("%s: the key names %q, want %s", step, got, key)
		}
		got := scalarStr(t, st, "SELECT COALESCE(GROUP_CONCAT(name || ' in ' || folder, ', '), '') FROM (SELECT * FROM entity_fold ORDER BY folder)")
		list := ""
		for i, f := range folds {
			if i > 0 {
				list += ", "
			}
			list += "One in " + f
		}
		if got != list {
			t.Errorf("%s: folds = %q, want %q", step, got, list)
		}
	}
	move("1", "a")
	want("one song gone to a", "in", "a")
	move("2", "b")
	want("another gone to b", "in", "a", "b")
	if got := add("a", "4"); got != album {
		t.Errorf("a song added in a joined %s, want %s", got, album)
	}
	move("4", "b")
	want("one of the two in a gone to b", "in", "a", "b")
	move("1", "b")
	want("a empty again", "in", "b")
	if got := add("a", "5"); got == album {
		t.Error("a song put in a, which the album has left, joined it")
	}
	move("3", "b")
	want("all in b", "b")
	if got := add("in", "6"); got == album {
		t.Error("a song put in the folder the album was scanned in joined it")
	}
	move("5", "b")
	move("6", "b")
	want("the later ones organized in beside them", "b")
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("albums = %d, want one", n)
	}
	if _, err := st.wdb().ExecContext(context.Background(), "UPDATE playable_item SET state = 'missing' WHERE title = 'Onea5'"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1", "2", "3", "4", "6"} {
		move(n, "c")
	}
	want("all but one gone from disk in c", "c")
	assertVerifyClean(t, st)
}

// TestPartOfAnAlbumMovedIntoAnothersFolder: one song of an album put in the folder of another
// edition of it is the other's there, and the rest of its own album stays as it was.
func TestPartOfAnAlbumMovedIntoAnothersFolder(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	song := func(folder, n string) trackSpec {
		spec := xTrack("Alpha", "One", folder+n)
		spec.path = "/lib/" + folder + "/" + n + ".flac"
		return spec
	}
	moved := song("cd", "1")
	pid := putTrack(t, st, lib.ID, moved).ItemPID
	cd := albumPIDByItem(t, st, pid)
	stayed := putTrack(t, st, lib.ID, song("cd", "2")).ItemPID
	vinyl := albumPIDByItem(t, st, putTrack(t, st, lib.ID, song("vinyl", "1")).ItemPID)

	organizeMove(t, st, "/lib/cd/1.flac", "/lib/vinyl/9.flac")
	for _, step := range []string{"moved", "read there"} {
		if got, other := albumPIDByItem(t, st, pid), albumPIDByItem(t, st, stayed); got != vinyl || other != cd {
			t.Errorf("%s: the songs sit on %s and %s, want %s and %s", step, got, other, vinyl, cd)
		}
		assertVerifyClean(t, st)
		moved.path, moved.content = "/lib/vinyl/9.flac", moved.content+"b"
		putTrack(t, st, lib.ID, moved)
	}
	wantSearchInStep(t, st)
}

// TestAMatchedAlbumAnswersWhereItsFilesAre: the folder of an album that a match gave a release
// id, which its files name too, is renamed by hand and scanned. A song with no id added to the
// folder joins the album, and one put in a folder of the old name does not.
func TestAMatchedAlbumAnswersWhereItsFilesAre(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	st, lib := entityFixture(t)
	specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2")}
	var pids []model.PID
	for i := range specs {
		specs[i].path = "/lib/one/" + specs[i].title + ".flac"
		pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": release},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{"one", "one 2001"} {
		for i := range specs {
			specs[i].path = "/lib/" + folder + "/" + specs[i].title + ".flac"
			specs[i].mbRelease, specs[i].content = release, specs[i].content+"b"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	for folder, joins := range map[string]bool{"one 2001": true, "one": false} {
		s := xTrack("Alfa", "One", "new in "+folder)
		s.path = "/lib/" + folder + "/new.flac"
		if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, s).ItemPID); (got == album) != joins {
			t.Errorf("a song added to %q is on the album: %v, want %v", folder, got == album, joins)
		}
	}
	assertVerifyClean(t, st)
}

// TestSameNamedAlbumsOrganizedIntoOneFolder: two albums of one title, in folders of their own
// and as a match left them, are organized into one folder song by song. A song whose file names
// its album's release stays on it, so two releases stay two and part of one stays with the
// rest. Where no more than one has a release they are one album, whichever goes first, once
// neither has songs elsewhere. Reading the files there changes nothing.
func TestSameNamedAlbumsOrganizedIntoOneFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x, y = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01", "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f02"
	for _, c := range []struct {
		name      string
		cd, vinyl string // the release the files of each name
		to        string
		moves     []int  // songs 0 and 1 are the cd's, 2 and 3 the vinyl's
		want      string // the album each song is on, numbered as they come
	}{
		{"part of a release", x, "", "vinyl", []int{0}, "1122"},
		{"a release", x, "", "vinyl", []int{0, 1}, "1111"},
		{"a release after the other", x, "", "new", []int{2, 3, 0, 1}, "1111"},
		{"a release ahead of the other", x, "", "new", []int{0, 1, 2, 3}, "1111"},
		{"part of each", x, "", "new", []int{2, 0}, "1122"},
		{"part of the one with no release", "", y, "vinyl", []int{0}, "1211"},
		{"the one with no release", "", y, "vinyl", []int{0, 1}, "1111"},
		{"part of one of two releases", x, y, "vinyl", []int{0}, "1122"},
		{"one of two releases", x, y, "vinyl", []int{0, 1}, "1122"},
		{"two releases", x, y, "new", []int{0, 1, 2, 3}, "1122"},
		{"two releases in turns", x, y, "new", []int{2, 0, 3, 1}, "1122"},
		{"no release", "", "", "new", []int{2, 0, 3, 1}, "1111"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var specs []trackSpec
			var pids []model.PID
			for i := range 4 {
				s := xTrack("Alfa", "One", strconv.Itoa(i+1))
				s.path = fmt.Sprintf("/lib/%s/%d.flac", []string{"cd", "vinyl"}[i/2], i+1)
				specs, pids = append(specs, s), append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			for i, release := range []string{c.cd, c.vinyl} {
				if release == "" {
					continue
				}
				if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPIDByItem(t, st, pids[2*i]), map[string]string{"mbid": release},
					model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
				specs[2*i].mbRelease, specs[2*i+1].mbRelease = release, release
			}
			read := func() {
				for i := range specs {
					specs[i].content += "b"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
			on := func(when string) {
				t.Helper()
				got, seen := "", map[model.PID]int{}
				for _, pid := range pids {
					album := albumPIDByItem(t, st, pid)
					if seen[album] == 0 {
						seen[album] = len(seen) + 1
					}
					got += strconv.Itoa(seen[album])
				}
				if got != c.want {
					t.Errorf("%s: the songs are on albums %s, want %s", when, got, c.want)
				}
			}
			read()
			for _, i := range c.moves {
				to := fmt.Sprintf("/lib/%s/%d.flac", c.to, i+1)
				if to != specs[i].path {
					organizeMove(t, st, specs[i].path, to)
					specs[i].path = to
				}
			}
			on("organized")
			read()
			on("read there")
			assertVerifyClean(t, st)
		})
	}
}

// TestOrganizedByTheGroupAFileNames: a song whose file names a release group was merged into the
// album of its folder and title that names none, and another folder has an album of that group.
// Organized into one folder, each song is on the album the next read finds for it, whichever
// goes first.
func TestOrganizedByTheGroupAFileNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const group = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 0, 2}, {1}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "One", "1"), xTrack("Alfa", "One", "2"), xTrack("Alfa", "One", "3")}
			var pids []model.PID
			for i, folder := range []string{"one", "one", "other"} {
				specs[i].path = "/lib/" + folder + "/" + specs[i].title + ".flac"
				if i > 0 {
					specs[i].mbReleaseGroup = group
				}
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			}
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[1])); err != nil {
				t.Fatal(err)
			}
			for _, i := range order {
				to := "/lib/new/" + specs[i].title + ".flac"
				organizeMove(t, st, specs[i].path, to)
				specs[i].path = to
			}
			var moved []model.PID
			for _, pid := range pids {
				moved = append(moved, albumPIDByItem(t, st, pid))
			}
			for i := range specs {
				specs[i].content += "b"
				putTrack(t, st, lib.ID, specs[i])
			}
			for i, pid := range pids {
				if got := albumPIDByItem(t, st, pid); got != moved[i] {
					t.Errorf("song %d was moved on %s and is read on %s", i+1, moved[i], got)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestRelocatedLibraryTakesItsAlbumKeys: moving a library moves the folder in the key of each
// of its albums, a deleted one's and a merged one's included, and leaves those of a library
// whose root begins with the same words.
func TestRelocatedLibraryTakesItsAlbumKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, to := range []string{"/lib/music", "/mnt/usb"} {
		t.Run(to, func(t *testing.T) {
			t.Parallel()
			to := filepath.Clean(testpath.Vol() + to)
			st, lib := entityFixture(t)
			beside, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte("/lib 2"), DisplayRoot: "/lib 2", Mode: model.ModeManaged, Profile: "waxbin-native"})
			if err != nil {
				t.Fatal(err)
			}
			put := func(lib *model.Library, rel, n string) *model.ScanItemResult {
				spec := xTrack("Alpha", "One", string(lib.Root)+rel+n)
				spec.path, spec.relPath = string(lib.Root)+"/"+rel+"/"+n+".flac", rel+"/"+n+".flac"
				return putTrack(t, st, lib.ID, spec)
			}
			song := func(lib *model.Library, rel, n string) model.PID { return put(lib, rel, n).ItemPID }
			// One release in four folders, two of them merged and one deleted since.
			plain := song(lib, "x", "1")
			kept, folded, trashed := song(lib, "kept", "1"), song(lib, "folded", "1"), put(lib, "gone", "1")
			gone := trashed.ItemPID
			other := song(beside, "x", "1")
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, kept), albumPIDByItem(t, st, folded)); err != nil {
				t.Fatal(err)
			}
			was := map[model.PID]model.PID{}
			for _, pid := range []model.PID{plain, gone, kept, folded, other} {
				was[pid] = albumPIDByItem(t, st, pid)
			}
			trashItemFile(t, st, trashed)
			if err := st.RelocateLibraryRoot(ctx, lib.PID, to); err != nil {
				t.Fatal(err)
			}
			if lib, err = st.LibraryByRoot(ctx, []byte(to)); err != nil {
				t.Fatal(err)
			}
			// A song added beside each finds the album there.
			for rel, pid := range map[string]model.PID{"x": plain, "gone": gone, "kept": kept, "folded": folded} {
				if got := albumPIDByItem(t, st, song(lib, rel, "2")); got != was[pid] {
					t.Errorf("a song added in %s joined %s, want %s", rel, got, was[pid])
				}
			}
			if got := albumPIDByItem(t, st, song(beside, "x", "2")); got != was[other] {
				t.Errorf("a song added in the other library joined %s, want %s", got, was[other])
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestRelocatedLibraryLeavesAnothersFolder: one library's root is another's and a word, and the
// other has a top folder of that word, so a folder of each reads alike in a key. Moving either
// library takes the keys of its own files and leaves the other's.
func TestRelocatedLibraryLeavesAnothersFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, moved := range []string{"/lib", "/lib 2"} {
		t.Run(moved, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			beside, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte("/lib 2"), DisplayRoot: "/lib 2", Mode: model.ModeManaged, Profile: "waxbin-native"})
			if err != nil {
				t.Fatal(err)
			}
			song := func(lib *model.Library, rel, n string) *model.ScanItemResult {
				spec := xTrack("Alpha", "One", string(lib.Root)+rel+n)
				spec.path, spec.relPath = string(lib.Root)+"/"+rel+"/"+n+".flac", rel+"/"+n+".flac"
				return putTrack(t, st, lib.ID, spec)
			}
			// Each library's album, a live one and one whose only song is in the trash.
			live := albumPIDByItem(t, st, song(lib, "2/x", "1").ItemPID)
			trashed := song(lib, "2/gone", "1")
			gone := albumPIDByItem(t, st, trashed.ItemPID)
			trashItemFile(t, st, trashed)
			other := albumPIDByItem(t, st, song(beside, "y", "1").ItemPID)
			libs := map[string]*model.Library{"/lib": lib, "/lib 2": beside}
			to := filepath.Clean(testpath.Vol() + "/mnt/usb")
			if err := st.RelocateLibraryRoot(ctx, libs[moved].PID, to); err != nil {
				t.Fatal(err)
			}
			if libs[moved], err = st.LibraryByRoot(ctx, []byte(to)); err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct {
				lib   *model.Library
				rel   string
				album model.PID
			}{{libs["/lib"], "2/x", live}, {libs["/lib"], "2/gone", gone}, {libs["/lib 2"], "y", other}} {
				if got := albumPIDByItem(t, st, song(c.lib, c.rel, "2").ItemPID); got != c.album {
					t.Errorf("a song added in %s of %s joined %s, want %s", c.rel, c.lib.Root, got, c.album)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAMatchedAlbumOfMixedFilesFollowsItsFolder: an album was matched to a release, and only
// some of its files name that. Its folder is renamed by hand. Whichever of them a scan reads
// first there, they stay one album.
func TestAMatchedAlbumOfMixedFilesFollowsItsFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const x = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	for _, order := range [][]int{{0, 1, 2}, {2, 0, 1}, {0, 2, 1}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			specs := []trackSpec{xTrack("Alfa", "Two", "1"), xTrack("Alfa", "Two", "2"), xTrack("Alfa", "Two", "3")}
			var pids []model.PID
			for i := range specs {
				pids = append(pids, putTrack(t, st, lib.ID, specs[i]).ItemPID)
			}
			album := albumPIDByItem(t, st, pids[0])
			if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": x},
				model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			specs[2].mbRelease, specs[2].content = x, specs[2].content+"x"
			putTrack(t, st, lib.ID, specs[2])
			for _, i := range order {
				specs[i].path = "/lib/Two renamed/" + strconv.Itoa(i) + ".flac"
				putTrack(t, st, lib.ID, specs[i])
			}
			wantOneAlbum(t, st, album, pids, 1, 1)
			assertVerifyClean(t, st)
		})
	}
}

// movedByHand is a catalog of an album with a release id set by hand, of songs in /lib/one, whose
// files do not all name it.
func movedByHand(t *testing.T, named ...bool) (*Store, *model.Library, []trackSpec, []model.PID) {
	t.Helper()
	const release = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f01"
	st, lib := entityFixture(t)
	var specs []trackSpec
	var pids []model.PID
	for i := range named {
		s := xTrack("Alfa", "One", strconv.Itoa(i+1))
		s.path = "/lib/one/" + s.title + ".flac"
		specs = append(specs, s)
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	if _, err := st.EditEntityFields(context.Background(), model.MergeAlbum, albumPIDByItem(t, st, pids[0]), map[string]string{"mbid": release},
		userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	for i, is := range named {
		if is {
			specs[i].mbRelease, specs[i].content = release, specs[i].content+"a"
			putTrack(t, st, lib.ID, specs[i])
		}
	}
	return st, lib, specs, pids
}

// TestAnIdentifiedAlbumOfMixedFilesMovedByHandStaysOne: an album has a release id that one of its
// files names, one does not, and one, organized into another folder, does not either. The first two
// are moved together by hand and scanned, whichever first. It is one album, keyed on the folder
// they went to, and answers for the third's folder still.
func TestAnIdentifiedAlbumOfMixedFilesMovedByHandStaysOne(t *testing.T) {
	t.Parallel()
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			t.Parallel()
			st, lib, specs, pids := movedByHand(t, true, false, false)
			album := albumPIDByItem(t, st, pids[0])
			organizeMove(t, st, specs[2].path, "/lib/apart/3.flac")
			specs[2].path = "/lib/apart/3.flac"
			for _, i := range order {
				specs[i].path = "/lib/one 2001/" + specs[i].title + ".flac"
				putTrack(t, st, lib.ID, specs[i])
			}
			for _, when := range []string{"moved", "read again"} {
				wantOneAlbum(t, st, album, pids, 1, 1)
				if got := albumKeyFolder(scalarStr(t, st, "SELECT match_key FROM album")); got != identity.MatchKey("/lib/one 2001") {
					t.Errorf("%s: the album is keyed on the folder %q", when, got)
				}
				if got := scalarStr(t, st, "SELECT COALESCE(GROUP_CONCAT(folder), '') FROM entity_fold WHERE entity_type = 'album'"); got != "apart" {
					t.Errorf("%s: the album answers for the folders %q as well, want apart", when, got)
				}
				for i := range specs {
					specs[i].content += "b"
					putTrack(t, st, lib.ID, specs[i])
				}
			}
		})
	}
}

// TestPartOfAnIdentifiedAlbumMovedByHandStaysOnIt: one of two files of an album that has a release
// id is moved to another folder by hand. It is on the album still, which answers for both.
func TestPartOfAnIdentifiedAlbumMovedByHandStaysOnIt(t *testing.T) {
	t.Parallel()
	st, lib, specs, pids := movedByHand(t, false, false)
	album := albumPIDByItem(t, st, pids[0])
	specs[0].path, specs[0].label, specs[0].content = "/lib/apart/1.flac", "Label", specs[0].content+"b"
	putTrack(t, st, lib.ID, specs[0])
	wantOneAlbum(t, st, album, pids, 1, 1)
	if got := scalarStr(t, st, "SELECT COALESCE(label, '') FROM album"); got != "Label" {
		t.Errorf("the album has the label %q, want the one the moved file states", got)
	}
	beside := xTrack("Alfa", "One", "9")
	for _, folder := range []string{"one", "apart"} {
		beside.path, beside.essence, beside.content = "/lib/"+folder+"/9.flac", folder+"9", folder+"9"
		if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, beside).ItemPID); got != album {
			t.Errorf("a song added in %s is on %s, want %s", folder, got, album)
		}
	}
	assertVerifyClean(t, st)
}
