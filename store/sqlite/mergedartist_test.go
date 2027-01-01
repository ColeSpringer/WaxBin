package sqlite

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
)

// mergedArtist catalogs "One" by The X in three tracks naming no album artist, and "Two" by
// X, then merges The X into X. The tracks of "One" come back in order.
func mergedArtist(t *testing.T) (*Store, *model.Library, []model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	var pids []model.PID
	for _, n := range []string{"1", "2", "3"} {
		pids = append(pids, putTrack(t, st, lib.ID, xTrack("The X", "One", n)).ItemPID)
	}
	putTrack(t, st, lib.ID, xTrack("X", "Two", "1"))
	if _, err := st.MergeEntity(context.Background(), model.MergeArtist, entityPID(t, st, "artist", "X"), entityPID(t, st, "artist", "The X")); err != nil {
		t.Fatalf("merge: %v", err)
	}
	return st, lib, pids
}

// xTrack is track n of an album in a folder of its title, naming no album artist.
func xTrack(artist, album, n string) trackSpec {
	id := artist + album + n
	return trackSpec{path: "/lib/" + album + "/" + n + ".flac", essence: "e" + id, content: "c" + id, title: album + n, artist: artist, album: album}
}

// albumPIDByItem reads the album an item's track sits on.
func albumPIDByItem(t *testing.T, st *Store, item model.PID) model.PID {
	t.Helper()
	return model.PID(scalarStr(t, st, `SELECT COALESCE(al.pid, '') FROM track t LEFT JOIN album al ON al.id = t.album_id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(item)))
}

// wantOneAlbum checks that every item sits on album and that the catalog holds albums
// albums under groups release groups.
func wantOneAlbum(t *testing.T, st *Store, album model.PID, items []model.PID, albums, groups int) {
	t.Helper()
	for i, pid := range items {
		if got := albumPIDByItem(t, st, pid); got != album {
			t.Errorf("track %d sits on album %s, want %s", i+1, got, album)
		}
	}
	if a, g := countRows(t, st, "album"), countRows(t, st, "release_group"); a != albums || g != groups {
		t.Errorf("albums, groups = %d, %d, want %d, %d", a, g, albums, groups)
	}
	assertVerifyClean(t, st)
}

// TestAMergedArtistsAlbumAnswersToEitherSpelling: an album naming no album artist is keyed
// on the artist as its files spell it. Once that spelling is merged into another, a track
// spelled the survivor's way belongs on the same album, whether an edit or a file says so,
// and whether the album was there before the merge or came after it.
func TestAMergedArtistsAlbumAnswersToEitherSpelling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("an edit of one track at a time", func(t *testing.T) {
		t.Parallel()
		st, _, pids := mergedArtist(t)
		album := albumPIDByItem(t, st, pids[0])
		for _, pid := range pids {
			if err := st.EditItemField(ctx, pid, "artist", "X", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			wantOneAlbum(t, st, album, pids, 2, 2)
		}
	})
	t.Run("an edit after an organize", func(t *testing.T) {
		t.Parallel()
		st, _, pids := mergedArtist(t)
		album := albumPIDByItem(t, st, pids[0])
		for _, n := range []string{"1", "2", "3"} {
			organizeMove(t, st, "/lib/One/"+n+".flac", "/lib/X/One/"+n+".flac")
		}
		for _, pid := range pids {
			if err := st.EditItemField(ctx, pid, "artist", "X", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			wantOneAlbum(t, st, album, pids, 2, 2)
		}
	})
	t.Run("an edit of a joint credit", func(t *testing.T) {
		t.Parallel()
		st, lib, _ := mergedArtist(t)
		var pids []model.PID
		for _, n := range []string{"1", "2"} {
			pids = append(pids, putTrack(t, st, lib.ID, xTrack("The X feat. Y", "Duets", n)).ItemPID)
		}
		album := albumPIDByItem(t, st, pids[0])
		if err := st.EditItemField(ctx, pids[0], "artist", "X feat. Y", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		wantOneAlbum(t, st, album, pids, 3, 3)
	})
	t.Run("a file spelled the other way", func(t *testing.T) {
		t.Parallel()
		st, lib, pids := mergedArtist(t)
		album := albumPIDByItem(t, st, pids[0])
		pids = append(pids, putTrack(t, st, lib.ID, xTrack("X", "One", "4")).ItemPID)
		wantOneAlbum(t, st, album, pids, 2, 2)
	})
	t.Run("a name another artist's stands in", func(t *testing.T) {
		t.Parallel()
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, xTrack("Bill Evans", "Alone", "1"))
		putTrack(t, st, lib.ID, xTrack("Bill Evans Trio", "Portrait", "1"))
		pids := []model.PID{putTrack(t, st, lib.ID, xTrack("The Bill Evans Trio", "Waltz", "1")).ItemPID}
		if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Bill Evans Trio"), entityPID(t, st, "artist", "The Bill Evans Trio")); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, putTrack(t, st, lib.ID, xTrack("Bill Evans Trio", "Waltz", "2")).ItemPID)
		wantOneAlbum(t, st, albumPIDByItem(t, st, pids[0]), pids, 3, 3)
	})
	t.Run("an album that came after the merge", func(t *testing.T) {
		t.Parallel()
		st, lib, _ := mergedArtist(t)
		var pids []model.PID
		for i, artist := range []string{"The X", "X", "The X"} {
			pids = append(pids, putTrack(t, st, lib.ID, xTrack(artist, "Three", string(rune('1'+i)))).ItemPID)
		}
		wantOneAlbum(t, st, albumPIDByItem(t, st, pids[0]), pids, 3, 3)
	})
	t.Run("an unfold takes it back", func(t *testing.T) {
		t.Parallel()
		st, lib, pids := mergedArtist(t)
		album := albumPIDByItem(t, st, pids[0])
		if err := st.UnfoldEntity(ctx, model.MergeArtist, "the x"); err != nil {
			t.Fatal(err)
		}
		other := putTrack(t, st, lib.ID, xTrack("X", "One", "4")).ItemPID
		wantOneAlbum(t, st, album, pids, 3, 3)
		if got := albumPIDByItem(t, st, other); got == album {
			t.Error("a track by X joined The X's album after the unfold")
		}
	})
	t.Run("an album artist nobody answers to after an unfold", func(t *testing.T) {
		t.Parallel()
		st, lib, _ := mergedArtist(t)
		var pids []model.PID
		for _, n := range []string{"1", "2"} {
			spec := xTrack("Guest", "Three", n)
			spec.albumArt = "The X"
			pids = append(pids, putTrack(t, st, lib.ID, spec).ItemPID)
		}
		if err := st.UnfoldEntity(ctx, model.MergeArtist, "the x"); err != nil {
			t.Fatal(err)
		}
		// Neither name has an artist now, which does not make them one.
		if err := st.EditItemField(ctx, pids[0], "album_artist", "Newcomer", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if albumPIDByItem(t, st, pids[0]) == albumPIDByItem(t, st, pids[1]) {
			t.Error("a track given somebody new for its album artist stayed on The X's album")
		}
	})
	t.Run("an album of that spelling already in the folder", func(t *testing.T) {
		t.Parallel()
		st, lib := entityFixture(t)
		var pids []model.PID
		for i, artist := range []string{"The X", "The X", "X"} {
			pids = append(pids, putTrack(t, st, lib.ID, xTrack(artist, "Mix", string(rune('1'+i)))).ItemPID)
		}
		if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "X"), entityPID(t, st, "artist", "The X")); err != nil {
			t.Fatal(err)
		}
		if err := st.EditItemField(ctx, pids[0], "artist", "X", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if got, want := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[2]); got != want {
			t.Errorf("the track sent the other spelling sits on %s, want %s, where a scan of it would file it", got, want)
		}
		assertVerifyClean(t, st)
	})
}

// TestAStrayStatingItsArtistsJoinsTheAlbum: one track of X's album states its artists one by
// one, the first of them The X, so it was filed on an album of its own. With The X merged into
// X, giving the track X's name puts it on the album, which keeps its pid, where a scan of the
// file would file it.
func TestAStrayStatingItsArtistsJoinsTheAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	stray := xTrack("The X, Y", "Mix", "1")
	stray.artists = []string{"The X", "Y"}
	pids := []model.PID{putTrack(t, st, lib.ID, stray).ItemPID}
	for _, n := range []string{"2", "3"} {
		pids = append(pids, putTrack(t, st, lib.ID, xTrack("X", "Mix", n)).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[1])
	if albumPIDByItem(t, st, pids[0]) == album {
		t.Fatal("the stray was filed on the album already; the test's premise is gone")
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "X"), entityPID(t, st, "artist", "The X")); err != nil {
		t.Fatal(err)
	}
	if err := st.EditItemField(ctx, pids[0], "artist", "X", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	wantOneAlbum(t, st, album, pids, 1, 2) // the group of the album the stray left stays
	stray.artist, stray.artists, stray.content = "X", nil, stray.content+"b"
	putTrack(t, st, lib.ID, stray)
	wantOneAlbum(t, st, album, pids, 1, 2) // the group of the album the stray left stays
}

// TestReSendingAMergedNameRenamesNobody: every track left to a merged artist reads the name
// the merge retired, and a form saves them all as they stand. That changes nothing, so the
// survivor keeps its own name.
func TestReSendingAMergedNameRenamesNobody(t *testing.T) {
	t.Parallel()
	st, _, pids := mergedArtist(t)
	leaveMemberless(t, st, "Two1")
	x := entityPID(t, st, "artist", "X")
	if _, err := st.EditManyFields(context.Background(), pids, map[string]string{"artist": "The X", "album": "One"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid = ?", string(x)); got != "X" {
		t.Errorf("the survivor is named %q, want X", got)
	}
}

// TestAnAlbumSpelledBothWaysMovesWhole: an album some of whose tracks spell its artist one
// way and some the other is one album, so a retitle carries it and its group in place at
// every rung rather than splitting it by spelling or refusing over it.
func TestAnAlbumSpelledBothWaysMovesWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		retitle func(st *Store, album, group model.PID, items []model.PID) error
	}{
		{"a batch edit", func(st *Store, _, _ model.PID, items []model.PID) error {
			_, err := st.EditManyFields(ctx, items, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}},
		{"an album rename", func(st *Store, album, _ model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}},
		{"a group rename", func(st *Store, _, group model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}},
		{"a rename of a group of one edition", func(st *Store, _, group model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}},
	} {
		for _, id := range []string{"", "34343434-3434-3434-3434-343434343434"} {
			t.Run(c.name+map[bool]string{true: " of an album holding an id"}[id != ""], func(t *testing.T) {
				t.Parallel()
				st, lib, pids := mergedArtist(t)
				if err := st.EditItemField(ctx, pids[1], "artist", "X", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
				album := albumPIDByItem(t, st, pids[0])
				group := model.PID(scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(album)))
				if id != "" {
					if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": id}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
						t.Fatal(err)
					}
				}
				albums := 2
				if c.name == "a group rename" {
					// Another edition of the title, every track of it spelled the survivor's way.
					spec := xTrack("X", "One", "9")
					spec.path = "/lib/One Deluxe/9.flac"
					if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, spec).ItemPID); got == album {
						t.Fatal("the other edition joined the first; the test's premise is gone")
					}
					albums = 3
				}
				if err := c.retitle(st, album, group, pids); err != nil {
					t.Fatalf("retitle: %v", err)
				}
				wantOneAlbum(t, st, album, pids, albums, 2)
				if got := scalarStr(t, st, "SELECT title FROM release_group WHERE pid = ?", string(group)); got != "Uno" {
					t.Errorf("the group's title = %q, want it carried to Uno", got)
				}
				if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE match_key LIKE 'mbid:%'"); n != 0 {
					t.Error("the retitle keyed the album on the id its column holds")
				}
				if n := scalarInt(t, st, `SELECT COUNT(*) FROM release_group rg JOIN artist a ON a.id = rg.primary_artist_id
					WHERE rg.pid = ? AND rg.match_key = 'rg:' || a.match_key || char(31) || 'uno'`, string(group)); n != 1 {
					t.Error("the group is not keyed on its artist's own spelling, which its tracks disagree on")
				}
			})
		}
	}
}

// TestAJointCreditSpelledBothWaysIsOneAlbum: an album whose tracks all read "The X feat. The Y"
// and name no album artist is anchored on that whole credit. With both artists merged into
// other spellings, a track reading "X feat. Y" is one of the album's, whether an edit or a
// file says so, and the album can be renamed while its tracks read some of each.
func TestAJointCreditSpelledBothWaysIsOneAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		albums int
		then   func(t *testing.T, st *Store, lib *model.Library, album, group model.PID, items []model.PID) error
	}{
		{"edits alone", 3, func(*testing.T, *Store, *model.Library, model.PID, model.PID, []model.PID) error { return nil }},
		{"a file spelled the other way", 3, func(t *testing.T, st *Store, lib *model.Library, album, _ model.PID, _ []model.PID) error {
			if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, xTrack("X feat. Y", "Duets", "4")).ItemPID); got != album {
				t.Errorf("the file's track sits on album %s, want %s", got, album)
			}
			return nil
		}},
		{"the edited file read again", 3, func(t *testing.T, st *Store, lib *model.Library, _, _ model.PID, _ []model.PID) error {
			spec := xTrack("The X feat. The Y", "Duets", "1")
			spec.artist, spec.content = "X feat. Y", spec.content+"b"
			putTrack(t, st, lib.ID, spec)
			return nil
		}},
		{"a batch retitle", 3, func(_ *testing.T, st *Store, _ *model.Library, _, _ model.PID, items []model.PID) error {
			_, err := st.EditManyFields(ctx, items, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}},
		{"an album rename", 3, func(_ *testing.T, st *Store, _ *model.Library, album, _ model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}},
		{"a group rename", 3, func(_ *testing.T, st *Store, _ *model.Library, _, group model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var pids []model.PID
			for _, n := range []string{"1", "2", "3"} {
				pids = append(pids, putTrack(t, st, lib.ID, xTrack("The X feat. The Y", "Duets", n)).ItemPID)
			}
			for _, artist := range []string{"X", "Y"} {
				putTrack(t, st, lib.ID, xTrack(artist, artist+" alone", "1"))
				if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", artist), entityPID(t, st, "artist", "The "+artist)); err != nil {
					t.Fatal(err)
				}
			}
			album := albumPIDByItem(t, st, pids[0])
			group := model.PID(scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(album)))
			if err := st.EditItemField(ctx, pids[0], "artist", "X feat. Y", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if err := c.then(t, st, lib, album, group, pids); err != nil {
				t.Fatal(err)
			}
			wantOneAlbum(t, st, album, pids, c.albums, 3)
			if got := scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(album)); got != string(group) {
				t.Errorf("the album's group = %s, want %s", got, group)
			}
		})
	}
}

// TestARetitleJoinsAMergedArtistsGroup: X's album retitled to one The X's files name lands
// in that album's group, as a scan of the title would.
func TestARetitleJoinsAMergedArtistsGroup(t *testing.T) {
	t.Parallel()
	st, _, pids := mergedArtist(t)
	two := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title = 'Two'"))
	rep, err := st.RenameEntity(context.Background(), model.MergeAlbum, two, map[string]string{"album": "One"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Outcome != model.EntityRenamed {
		t.Errorf("outcome = %s, want the album kept in its own folder", rep.Outcome)
	}
	wantOneAlbum(t, st, albumPIDByItem(t, st, pids[0]), pids, 2, 1)
}

// TestDetachOfARespelledMemberSaysItsTagsKeepIt: a member spelling its merged artist the
// survivor's way keys the album it is on, so a detach would leave it there and says to
// retag or move the file, not to forget a fold no album has.
func TestDetachOfARespelledMemberSaysItsTagsKeepIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _, pids := mergedArtist(t)
	if err := st.EditItemField(ctx, pids[0], "artist", "X", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": "45454545-4545-4545-4545-454545454545"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	group := model.PID(scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(album)))
	_, err := st.DetachItemFromMBIDAlbum(ctx, pids[0], false)
	wantRefusal(t, err, model.ReasonDetachOwnTags,
		model.DetachRefusal{ItemPID: pids[0], AlbumPID: album, ReleaseGroupPID: group, Holder: model.MergeAlbum}, album)
}

// TestAlbumLookupsReadEitherSpelling: the lookups that name an import's album before its
// files land read a merged artist's album under both spellings, as the scan of them will.
func TestAlbumLookupsReadEitherSpelling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, pids := mergedArtist(t)
	album := albumPIDByItem(t, st, pids[0])
	joint := xTrack("The X feat. Y", "Duets", "1")
	joint.albumArt = joint.artist
	duets := albumPIDByItem(t, st, putTrack(t, st, lib.ID, joint).ItemPID)
	ask := func(artist, title string) model.AlbumAsk {
		return model.AlbumAsk{Track: model.Track{AlbumArtist: artist, Album: title}, Path: []byte("/lib/" + title + "/9.mp3")}
	}
	got, err := st.AlbumsLed(ctx, []model.AlbumAsk{ask("The X", "One"), ask("X", "One"), ask("The X", "Two"), ask("Nobody", "One"), ask("X feat. Y", "Duets")})
	if err != nil {
		t.Fatal(err)
	}
	two := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title = 'Two'"))
	for i, want := range []model.PID{album, album, two, "", duets} {
		if got[i].PID != want {
			t.Errorf("album %d = %+v, want %q", i, got[i], want)
		}
	}
	if got[1].Title != "One" {
		t.Errorf("title = %q, want One", got[1].Title)
	}
}

// TestARecreditLeavesTheOldNamesFoldsBehind: "The X" was merged into X, and every song of X is
// credited to somebody else, who stands already or does not. That says nothing of The X, so a
// song by them read later is not the new artist's, and neither is the id its file lists. It is
// X's where that stays, with the names merged into it, and The X's own where X went along.
func TestARecreditLeavesTheOldNamesFoldsBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, standing := range []bool{false, true} {
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, xTrack("X", "One", "1"))
		gone := putTrack(t, st, lib.ID, xTrack("The X", "One", "2")).ItemPID
		if standing {
			putTrack(t, st, lib.ID, xTrack("Beta", "Two", "1"))
		}
		pid := func(name string) model.PID { return entityPID(t, st, "artist", name) }
		if _, err := st.MergeEntity(ctx, model.MergeArtist, pid("X"), pid("The X")); err != nil {
			t.Fatal(err)
		}
		items := []model.PID{gone, model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'One1'"))}
		if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": "Beta"}, userAttr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
		later := xTrack("The X", "Three", "1")
		later.mbArtists = []string{alphaID}
		item := putTrack(t, st, lib.ID, later).ItemPID
		if got := scalarStr(t, st, "SELECT a.name || ' ' || COALESCE(a.mbid, '') FROM track t JOIN artist a ON a.id = t.artist_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(item)); got != map[bool]string{false: "The X ", true: "X "}[standing]+alphaID {
			t.Errorf("Beta standing %v: the song read later is by %q, want The X, or X whose name that is, with their id", standing, got)
		}
		if got := artistMBID(t, st, "Beta"); got != "" {
			t.Errorf("Beta standing %v: Beta's id = %q, want none of The X's", standing, got)
		}
		assertVerifyClean(t, st)
	}
}

// TestARecreditToAnArtistsOwnNameKeepsItWhole: "The X" and "X, The" were merged into X, and every
// song of X is then credited to The X. That is one of the artist's own names, so it stays the
// artist it was, id and all, and a song read later under any of the three is its.
func TestARecreditToAnArtistsOwnNameKeepsItWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	var items []model.PID
	for i, name := range []string{"X", "The X", "X, The"} {
		s := xTrack(name, "Album"+string(rune('A'+i)), "1")
		s.mbArtists = []string{alphaID}
		items = append(items, putTrack(t, st, lib.ID, s).ItemPID)
	}
	artist := entityPID(t, st, "artist", "X")
	for _, name := range []string{"The X", "X, The"} {
		if _, err := st.MergeEntity(ctx, model.MergeArtist, artist, entityPID(t, st, "artist", name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": "The X"}, userAttr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"X", "The X", "X, The"} {
		items = append(items, putTrack(t, st, lib.ID, xTrack(name, "Later"+string(rune('A'+i)), "1")).ItemPID)
	}
	for _, item := range items {
		if got := scalarStr(t, st, "SELECT a.pid || ' ' || a.name || ' ' || COALESCE(a.mbid, '') FROM track t JOIN artist a ON a.id = t.artist_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(item)); got != string(artist)+" The X "+alphaID {
			t.Errorf("%s is by %q, want the one artist, %s The X with its id", scalarStr(t, st, "SELECT title FROM playable_item WHERE pid = ?", string(item)), got, artist)
		}
	}
	assertVerifyClean(t, st)
}

// TestSongsCreditedBackFindTheArtistAsItWas: every song of an artist is credited to a name nobody
// has, which renames the artist, and then back. It is who it was under the first name: an id a
// person gave it in between was somebody else's, its own is its own again, and so are the names
// merged into it. A name put right is no way back, and keeps the id.
func TestSongsCreditedBackFindTheArtistAsItWas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	type step func(t *testing.T, st *Store, song model.PID)
	credit := func(name string) step {
		return func(t *testing.T, st *Store, song model.PID) {
			t.Helper()
			if err := st.EditItemField(ctx, song, "artist", name, userAttr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
		}
	}
	rename := func(name, to string) step {
		return func(t *testing.T, st *Store, _ model.PID) {
			t.Helper()
			if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", name), map[string]string{"name": to}, userAttr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
		}
	}
	give := func(name, id string, lock model.LockChange) step {
		return func(t *testing.T, st *Store, _ model.PID) {
			t.Helper()
			if _, err := st.EditEntityFields(ctx, model.MergeArtist, entityPID(t, st, "artist", name), map[string]string{"mbid": id}, userAttr, lock.By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
		}
	}
	find := func(name, id string) step {
		return func(t *testing.T, st *Store, _ model.PID) {
			t.Helper()
			findArtistID(t, st, name, id)
		}
	}
	for _, c := range []struct {
		name  string
		tags  string // the id the song's file lists
		steps []step
		want  string // the artist's name, id and who holds it
	}{
		{"an id given in between", alphaID, []step{credit("Gamma"), give("Gamma", gammaID, model.LockUnchanged), credit("Alpha")}, "Alpha " + alphaID + " by nobody"},
		{"an id given and locked in between", alphaID, []step{credit("Gamma"), give("Gamma", gammaID, model.LockOn), credit("Alpha")}, "Alpha " + alphaID + " by nobody"},
		{"held without one in between", alphaID, []step{credit("Gamma"), give("Gamma", "", model.LockOn), credit("Alpha")}, "Alpha " + alphaID + " by nobody"},
		{"an id given to an artist that had none", "", []step{credit("Gamma"), give("Gamma", gammaID, model.LockUnchanged), credit("Alpha")}, "Alpha  by nobody"},
		{"through two names", alphaID, []step{credit("Gamma"), give("Gamma", gammaID, model.LockUnchanged), credit("Delta"), credit("Alpha")}, "Alpha " + alphaID + " by nobody"},
		{"nothing given", alphaID, []step{credit("Gamma"), credit("Alpha")}, "Alpha " + alphaID + " by nobody"},
		{"its own by hand", "", []step{give("Alpha", alphaID, model.LockOn), credit("Gamma"), credit("Alpha")}, "Alpha " + alphaID + " by user, locked"},
		{"its own by hand and another in between", "", []step{give("Alpha", alphaID, model.LockOn), credit("Gamma"), give("Gamma", gammaID, model.LockOn), credit("Alpha")},
			"Alpha " + alphaID + " by user, locked"},
		{"a match", "", []step{find("Alpha", alphaID), credit("Gamma"), credit("Alpha")}, "Alpha " + alphaID + " by enrichment"},
		{"a match and another in between", "", []step{find("Alpha", alphaID), credit("Gamma"), find("Gamma", gammaID), credit("Alpha")}, "Alpha " + alphaID + " by enrichment"},
		{"locked without one, and one given in between", "", []step{give("Alpha", "", model.LockOn), credit("Gamma"), give("Gamma", gammaID, model.LockOn), credit("Alpha")},
			"Alpha  by user, locked"},
		{"given another since it was back", alphaID, []step{credit("Gamma"), credit("Alpha"), give("Alpha", gammaID, model.LockUnchanged), rename("Alpha", "Zeta"), credit("Alpha")},
			"Alpha " + gammaID + " by user"},
		{"given another since it was renamed back", alphaID, []step{credit("Gamma"), rename("Gamma", "Alpha"), give("Alpha", gammaID, model.LockUnchanged), rename("Alpha", "Zeta"), credit("Alpha")},
			"Alpha " + gammaID + " by user"},
		{"a name put right", "", []step{give("Alpha", alphaID, model.LockUnchanged), credit("Alfa")}, "Alfa " + alphaID + " by user"},
		{"a name put right after another credit", "", []step{credit("Gama"), give("Gama", gammaID, model.LockUnchanged), credit("Gamma")}, "Gamma " + gammaID + " by user"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			s := xTrack("Alpha", "One", "1")
			if c.tags != "" {
				s.mbArtists = []string{c.tags}
			}
			song := putTrack(t, st, lib.ID, s).ItemPID
			artist := entityPID(t, st, "artist", "Alpha")
			for _, do := range c.steps {
				do(t, st, song)
			}
			if got := scalarStr(t, st, `SELECT a.name || ' ' || COALESCE(a.mbid, '') || ' by ' || COALESCE(ec.source || CASE ec.locked WHEN 1 THEN ', locked' ELSE '' END, 'nobody')
				FROM artist a LEFT JOIN entity_curation ec ON ec.entity_type = 'artist' AND ec.entity_id = a.id AND ec.field = 'mbid' WHERE a.pid = ?`, string(artist)); got != c.want {
				t.Errorf("the artist is %q, want %q", got, c.want)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestSongsCreditedBackBringTheMergedNames: "The X" was merged into X and "Ex" renamed to it. Every
// song is credited to Beta and back to X. The three are X's names again, but for one a song read
// in between has made an artist of its own.
func TestSongsCreditedBackBringTheMergedNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, taken := range []bool{false, true} {
		st, lib := entityFixture(t)
		items := []model.PID{putTrack(t, st, lib.ID, xTrack("Ex", "One", "1")).ItemPID, putTrack(t, st, lib.ID, xTrack("The X", "One", "2")).ItemPID}
		if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Ex"), map[string]string{"name": "X"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "X"), entityPID(t, st, "artist", "The X")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Beta", "X"} {
			if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": name}, userAttr, model.LockUnchanged.By(nil), model.ForceAll, false); err != nil {
				t.Fatal(err)
			}
			if taken && name == "Beta" {
				putTrack(t, st, lib.ID, xTrack("The X", "Two", "1"))
			}
		}
		x, err := st.CreditArtists(ctx, []string{"X"})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"ex", "the x", "x"}
		if taken {
			want = []string{"ex", "x"}
		}
		if slices.Sort(x[0].Keys); !slices.Equal(x[0].Keys, want) {
			t.Errorf("The X an artist by now %v: X goes by %q, want %q", taken, x[0].Keys, want)
		}
		later := putTrack(t, st, lib.ID, xTrack("The X", "Three", "1")).ItemPID
		by := map[bool]string{false: "X", true: "The X"}[taken]
		if got := scalarStr(t, st, "SELECT a.name FROM track t JOIN artist a ON a.id = t.artist_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(later)); got != by {
			t.Errorf("The X an artist by now %v: a later song by The X is by %q, want %s", taken, got, by)
		}
		assertVerifyClean(t, st)
	}
}

// songCredits is who a song is by and who wrote it, by name and pid.
func songCredits(t *testing.T, st *Store, item model.PID) string {
	t.Helper()
	return scalarStr(t, st, `SELECT GROUP_CONCAT(v, '; ') FROM (SELECT ic.role || ' ' || a.name || ' ' || a.pid AS v FROM item_contributor ic JOIN artist a ON a.id = ic.artist_id
		JOIN playable_item pi ON pi.id = ic.item_id WHERE pi.pid = ? ORDER BY ic.role, ic.position)`, string(item))
}

// TestASingerWhoWroteTheirSongsIsCreditedAwayAndBack: the songs of a starred singer, who wrote them too,
// are credited to a singer who stands. The writer stays who they are, and is the singer again once the
// songs are credited back.
func TestASingerWhoWroteTheirSongsIsCreditedAwayAndBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	var items []model.PID
	for _, n := range []string{"1", "2"} {
		s := xTrack("Ann", "One", n)
		s.credits = map[model.ContributorRole][]string{model.RoleLyricist: {"Ann"}}
		items = append(items, putTrack(t, st, lib.ID, s).ItemPID)
	}
	putTrack(t, st, lib.ID, xTrack("Bea", "Two", "1"))
	ann, bea := entityPID(t, st, "artist", "Ann"), entityPID(t, st, "artist", "Bea")
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, ann, true, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		pid  model.PID
	}{{"Bea", bea}, {"Ann", ann}} {
		if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": c.name}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if got, want := songCredits(t, st, item), "artist "+c.name+" "+string(c.pid)+"; lyricist Ann "+string(ann); got != want {
				t.Errorf("credited to %s: %q, want %q", c.name, got, want)
			}
		}
		if got := scalarStr(t, st, "SELECT a.pid FROM entity_play_state es JOIN artist a ON a.id = es.entity_id WHERE es.starred_at IS NOT NULL"); got != string(ann) {
			t.Errorf("credited to %s: the star is on %s, want Ann, %s", c.name, got, ann)
		}
		assertVerifyClean(t, st)
	}
}

// TestANameLeftThatIsAnothersNow: the songs of Old are credited to New, a name nobody has, and Old is
// then merged into Else as another of its names. Credited back to Old the songs are by Else, who keeps
// their songs, and New stays without any.
func TestANameLeftThatIsAnothersNow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := putTrack(t, st, lib.ID, xTrack("Old", "One", "1")).ItemPID
	putTrack(t, st, lib.ID, xTrack("Else", "Two", "1"))
	edit := func(name string) {
		t.Helper()
		if err := st.EditItemField(ctx, song, "artist", name, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	edit("New")
	renamed := entityPID(t, st, "artist", "New")
	later := putTrack(t, st, lib.ID, xTrack("Old", "Three", "1")).ItemPID
	other := entityPID(t, st, "artist", "Else")
	if _, err := st.MergeEntity(ctx, model.MergeArtist, other, entityPID(t, st, "artist", "Old")); err != nil {
		t.Fatal(err)
	}
	edit("Old")
	for _, item := range []model.PID{song, later} {
		if got, want := songCredits(t, st, item), "artist Else "+string(other); got != want {
			t.Errorf("%s is by %q, want %q", item, got, want)
		}
	}
	if got := entityPID(t, st, "artist", "New"); got != renamed {
		t.Errorf("New = %s, want %s left without a song", got, renamed)
	}
	assertVerifyClean(t, st)
}

// TestAWriterWithANameOfTheirOwnIsLeft: the songs of a singer are credited to a name that somebody has for
// writing a song of another's. With nothing of their own the writer joins the singer, who has the name then
// (TestASingerTakesTheNameAWriterGivesUp). With a star they stay, and the songs are theirs.
func TestAWriterWithANameOfTheirOwnIsLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := putTrack(t, st, lib.ID, xTrack("Singer", "One", "1")).ItemPID
	other := xTrack("Else", "Two", "1")
	other.credits = map[model.ContributorRole][]string{model.RoleLyricist: {"Writer"}}
	putTrack(t, st, lib.ID, other)
	singer, writer := entityPID(t, st, "artist", "Singer"), entityPID(t, st, "artist", "Writer")
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, writer, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.EditItemField(ctx, song, "artist", "Writer", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got, want := songCredits(t, st, song), "artist Writer "+string(writer); got != want {
		t.Errorf("the song is by %q, want %q", got, want)
	}
	if got := entityPID(t, st, "artist", "Singer"); got != singer {
		t.Errorf("Singer = %s, want %s kept", got, singer)
	}
	assertVerifyClean(t, st)
}

// TestKeptRowsAreNoDuplicates: an artist and a release group left without a song by an edit are in no
// finding of the audit, by their names or by the id they share with another, and no page lists an album,
// a group or an artist without one.
func TestKeptRowsAreNoDuplicates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2f0a"
	st, lib := entityFixture(t)
	moved := putTrack(t, st, lib.ID, xTrack("The Band", "Upload", "1")).ItemPID
	putTrack(t, st, lib.ID, xTrack("Band", "Record", "1"))
	alone := putTrack(t, st, lib.ID, xTrack("Band", "Alone", "1")).ItemPID
	left := map[read.EntityKind]model.PID{read.EntityArtist: entityPID(t, st, "artist", "The Band"), read.EntityAlbum: albumPIDByItem(t, st, alone),
		read.EntityReleaseGroup: model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE title = 'Upload'"))}
	for kind, pid := range map[model.MergeEntity]model.PID{model.MergeArtist: left[read.EntityArtist], model.MergeReleaseGroup: left[read.EntityReleaseGroup]} {
		if _, err := st.EditEntityFields(ctx, kind, pid, map[string]string{"mbid": id}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	if sets, err := st.DuplicateArtists(ctx); err != nil || len(sets) != 1 {
		t.Fatalf("duplicates with both artists live = %+v (err %v), want the two; the test's premise is gone", sets, err)
	}
	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: moved, Fields: map[string]string{"artist": "Band", "album": "Record"}},
		{ItemPID: alone, Album: model.AlbumTarget{On: albumPIDByItem(t, st, moved)}}},
		userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	live := entityPID(t, st, "artist", "Band")
	for kind, pid := range map[model.MergeEntity]model.PID{model.MergeArtist: live, model.MergeReleaseGroup: model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE title = 'Record'"))} {
		if _, err := st.EditEntityFields(ctx, kind, pid, map[string]string{"mbid": id}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Errorf("the live %s given the id: %v", kind, err)
		}
	}
	for name, find := range map[string]func(context.Context) ([]model.DuplicateSet, error){"artists": st.DuplicateArtists, "release groups": st.DuplicateReleaseGroups} {
		if sets, err := find(ctx); err != nil || len(sets) != 0 {
			t.Errorf("duplicate %s = %+v (err %v), want none", name, sets, err)
		}
	}
	for kind, pid := range left {
		page, err := st.EntityPage(ctx, kind, "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Entities) == 0 || slices.ContainsFunc(page.Entities, func(e *read.EntityInfo) bool { return e.PID == pid }) {
			t.Errorf("the %s left without a song is listed among %d", kind, len(page.Entities))
		}
	}
	// A file that names the group's id goes to the live one.
	named := xTrack("Band", "Another", "1")
	named.mbReleaseGroup = id
	item := putTrack(t, st, lib.ID, named).ItemPID
	if got := scalarStr(t, st, "SELECT rg.title FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id WHERE pi.pid = ?", string(item)); got != "Record" {
		t.Errorf("a file naming the group's id is in the group %q, want the live one", got)
	}
	assertVerifyClean(t, st)
}

// TestACreditLeavesTheGroupItTookAnAlbumFrom: a credit gives an album's songs the album artist of another
// release group of its title. That group has the album then, and the one left stays as it is.
func TestACreditLeavesTheGroupItTookAnAlbumFrom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	var items []model.PID
	for i, artist := range []string{"Alfa", "Beta", "Beta"} {
		s := xTrack(artist, "Hits", strconv.Itoa(i+1))
		s.albumArt, s.path = artist, "/lib/"+artist+"/Hits/"+s.title+".flac"
		items = append(items, putTrack(t, st, lib.ID, s).ItemPID)
	}
	group := func(item model.PID) string {
		return scalarStr(t, st, "SELECT rg.pid FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id WHERE pi.pid = ?", string(item))
	}
	standing, was, album := group(items[0]), group(items[1]), albumPIDByItem(t, st, items[1])
	if _, err := st.SetEntityStar(ctx, "", model.MergeReleaseGroup, model.PID(was), true, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ artist, want string }{{"Alfa", standing}, {"Beta", was}} {
		var edits []model.ItemCreditEdit
		for _, item := range items[1:] {
			edits = append(edits, model.ItemCreditEdit{ItemPID: item, Role: model.RoleAlbumArtist, Names: []string{c.artist}})
		}
		if _, err := st.SetItemCreditsBatch(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
		for _, item := range items[1:] {
			if got := group(item); got != c.want || albumPIDByItem(t, st, item) != album {
				t.Errorf("credited to %s: the song is in the group %s on %s, want %s on %s", c.artist, got, albumPIDByItem(t, st, item), c.want, album)
			}
		}
		if got := scalarStr(t, st, "SELECT rg.pid FROM entity_play_state es JOIN release_group rg ON rg.id = es.entity_id WHERE es.starred_at IS NOT NULL"); got != was {
			t.Errorf("credited to %s: the star is on %s, want %s", c.artist, got, was)
		}
		assertVerifyClean(t, st)
	}
}

// TestTwoArtistsGivenANameOneOfThemHas: The X was merged into X, and the songs of X and of Beta are
// credited to The X in one call. X has that name, and takes it with all it is. Beta stays without a song.
func TestTwoArtistsGivenANameOneOfThemHas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, pids := mergedArtist(t)
	leaveMemberless(t, st, "Two1")
	pids = append(pids, putTrack(t, st, lib.ID, xTrack("Beta", "Three", "1")).ItemPID)
	x, beta := entityPID(t, st, "artist", "X"), entityPID(t, st, "artist", "Beta")
	if _, err := st.EditManyFields(ctx, pids[:3], map[string]string{"artist": "X"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"artist": "The X"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	for i, pid := range pids {
		if got, want := songCredits(t, st, pid), "artist The X "+string(x); got != want {
			t.Errorf("song %d is by %q, want %q", i+1, got, want)
		}
	}
	if got := entityPID(t, st, "artist", "Beta"); got != beta {
		t.Errorf("Beta = %s, want %s kept", got, beta)
	}
	assertVerifyClean(t, st)
}

// TestANameLeftBareByItsSongIsItsOwnStill: the one song of New is credited to Old, who is starred, and both
// songs are then credited to New. New's files had the name, so the songs are New's and Old is left as it is.
func TestANameLeftBareByItsSongIsItsOwnStill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	items := []model.PID{putTrack(t, st, lib.ID, xTrack("New", "One", "1")).ItemPID, putTrack(t, st, lib.ID, xTrack("Old", "Two", "1")).ItemPID}
	was, old := entityPID(t, st, "artist", "New"), entityPID(t, st, "artist", "Old")
	starArtists(t, st, old)
	for _, name := range []string{"Old", "New"} {
		if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": name}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
	}
	for i, pid := range items {
		if got, want := songCredits(t, st, pid), "artist New "+string(was); got != want {
			t.Errorf("song %d is by %q, want %q", i+1, got, want)
		}
	}
	if got := starredArtists(t, st); got != "Old "+string(old) {
		t.Errorf("starred artists = %q, want Old kept with its star", got)
	}
	assertVerifyClean(t, st)
}

func starArtists(t *testing.T, st *Store, artists ...model.PID) {
	t.Helper()
	for _, a := range artists {
		if _, err := st.SetEntityStar(context.Background(), "", model.MergeArtist, a, true, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func starredArtists(t *testing.T, st *Store) string {
	t.Helper()
	return scalarStr(t, st, `SELECT COALESCE(GROUP_CONCAT(v, '; '), '') FROM (SELECT a.name || ' ' || a.pid AS v FROM entity_play_state es JOIN artist a ON a.id = es.entity_id
		WHERE es.entity_type = 'artist' AND es.starred_at IS NOT NULL ORDER BY a.name)`)
}

// TestGoingHomeLeavesAnArtistAPersonMarked: the one song of Prince is approved to Madonna, which renames the
// artist, and albums by Prince come in after. Undone, the song is by Prince. Where a person starred that one
// they stay who they are, and where only the artist who had the name is starred, that one takes them in, star
// and all. With no star on either they stay too.
func TestGoingHomeLeavesAnArtistAPersonMarked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct{ first, marked bool }{{true, true}, {true, false}, {false, false}} {
		marked := c.marked
		st, lib := entityFixture(t)
		song := putTrack(t, st, lib.ID, xTrack("Prince", "Upload", "1")).ItemPID
		was := entityPID(t, st, "artist", "Prince")
		if c.first {
			starArtists(t, st, was)
		}
		edit := func(name string) {
			t.Helper()
			if err := st.EditItemField(ctx, song, "artist", name, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}
		edit("Madonna")
		later := putTrack(t, st, lib.ID, xTrack("Prince", "1999", "1")).ItemPID
		want := was
		if marked || !c.first {
			want = entityPID(t, st, "artist", "Prince")
		}
		if marked {
			starArtists(t, st, want)
		}
		edit("Prince")
		for _, item := range []model.PID{song, later} {
			if got := songCredits(t, st, item); got != "artist Prince "+string(want) {
				t.Errorf("starred %+v: a song is by %q, want %s", c, got, want)
			}
		}
		stars := map[bool]string{true: "Madonna " + string(was) + "; Prince " + string(want), false: "Prince " + string(want)}[marked]
		if !c.first {
			stars = ""
			if got := entityPID(t, st, "artist", "Madonna"); got != was {
				t.Errorf("starred %+v: Madonna = %s, want %s left without a song", c, got, was)
			}
		}
		if got := starredArtists(t, st); got != stars {
			t.Errorf("starred %+v: starred artists = %q, want %q", c, got, stars)
		}
		assertVerifyClean(t, st)
	}
}

// TestTwoApprovalsToOneNameAreUndone: Aaa is approved to Nnn, which renames the artist, and Bbb after. Both
// are undone, in either order. Each has its song back with the star it had, or none.
func TestTwoApprovalsToOneNameAreUndone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, order := range [][]string{{"Aaa", "Bbb"}, {"Bbb", "Aaa"}} {
		for _, starred := range []string{"Aaa", "Bbb"} {
			t.Run(order[0]+" first, "+starred+" starred", func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				songs, pids := map[string]model.PID{}, map[string]model.PID{}
				for _, name := range []string{"Aaa", "Bbb"} {
					songs[name] = putTrack(t, st, lib.ID, xTrack(name, "Upload "+name, "1")).ItemPID
					pids[name] = entityPID(t, st, "artist", name)
				}
				starArtists(t, st, pids[starred])
				edit := func(song, name string) {
					t.Helper()
					if err := st.EditItemField(ctx, songs[song], "artist", name, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
						t.Fatal(err)
					}
				}
				edit("Aaa", "Nnn")
				edit("Bbb", "Nnn")
				for _, name := range order {
					edit(name, name)
				}
				for name, song := range songs {
					if got, want := songCredits(t, st, song), "artist "+name+" "+string(pids[name]); got != want {
						t.Errorf("the song of %s is by %q, want %q", name, got, want)
					}
				}
				if got, want := starredArtists(t, st), starred+" "+string(pids[starred]); got != want {
					t.Errorf("starred artists = %q, want %q", got, want)
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// groupOf is the release group an item's album is in, with its title and whether it is starred.
func groupOf(t *testing.T, st *Store, item model.PID) string {
	t.Helper()
	return scalarStr(t, st, `SELECT COALESCE((SELECT rg.title || ' ' || rg.pid || ' star ' || EXISTS(SELECT 1 FROM entity_play_state es WHERE es.entity_type = 'release_group' AND es.entity_id = rg.id AND es.starred_at IS NOT NULL)
		FROM release_group rg WHERE rg.id = al.release_group_id), 'none') FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id WHERE pi.pid = ?`, string(item))
}

// TestTwoAlbumsRetitledToOneNameAreUndone is TestTwoApprovalsToOneNameAreUndone for two release groups, whose
// albums are given one title and their own back.
func TestTwoAlbumsRetitledToOneNameAreUndone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		st, lib := entityFixture(t)
		titles := []string{"Aaa", "Bbb"}
		var songs []model.PID
		var was []string
		for i, title := range titles {
			songs = append(songs, putTrack(t, st, lib.ID, xTrack("Alfa", title, "1")).ItemPID)
			if i == 0 {
				if _, err := st.SetEntityStar(ctx, "", model.MergeReleaseGroup, model.PID(scalarStr(t, st, "SELECT pid FROM release_group")), true, nil); err != nil {
					t.Fatal(err)
				}
			}
			was = append(was, groupOf(t, st, songs[i]))
		}
		edit := func(i int, title string) {
			t.Helper()
			if err := st.EditItemField(ctx, songs[i], "album", title, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}
		edit(0, "Nnn")
		edit(1, "Nnn")
		for _, i := range order {
			edit(i, titles[i])
		}
		for i, song := range songs {
			if got := groupOf(t, st, song); got != was[i] {
				t.Errorf("order %v: the album %s is in %q, want %q", order, titles[i], got, was[i])
			}
		}
		assertVerifyClean(t, st)
	}
}

// TestGoingHomeLeavesAGroupAPersonMarked: an album is retitled, which renames its release group, another of
// its old title comes in and its group is starred, and the first has its title back. Both are in that group.
func TestGoingHomeLeavesAGroupAPersonMarked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := putTrack(t, st, lib.ID, xTrack("Alfa", "Hits", "1")).ItemPID
	edit := func(title string) {
		t.Helper()
		if err := st.EditItemField(ctx, song, "album", title, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	edit("Hits II")
	other := xTrack("Alfa", "Hits", "2")
	other.path = "/lib/Hits again/2.flac"
	later := putTrack(t, st, lib.ID, other).ItemPID
	if _, err := st.SetEntityStar(ctx, "", model.MergeReleaseGroup, model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE title = 'Hits'")), true, nil); err != nil {
		t.Fatal(err)
	}
	want := groupOf(t, st, later)
	edit("Hits")
	if a, b := groupOf(t, st, song), groupOf(t, st, later); a != want || b != want {
		t.Errorf("the albums are in %q and %q, want %q", a, b, want)
	}
	assertVerifyClean(t, st)
}

// creditSongs gives each song an artist in one call.
func creditSongs(t *testing.T, st *Store, to map[model.PID]string) {
	t.Helper()
	var edits []model.ItemFieldEdit
	for song, name := range to {
		edits = append(edits, model.ItemFieldEdit{ItemPID: song, Fields: map[string]string{"artist": name}})
	}
	if _, err := st.EditItemsFields(context.Background(), edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
}

// TestOneCallMovesAnArtistAndTheOneMadeForIt: two songs by Old are approved to New and one is undone, which
// makes an artist for it. One call then credits the other to an artist who stands and that one to a name
// nobody has. Both land, and nothing is said of an artist once it is deleted.
func TestOneCallMovesAnArtistAndTheOneMadeForIt(t *testing.T) {
	t.Parallel()
	for _, last := range []string{"Fresh", "Taken"} {
		st, lib := entityFixture(t)
		one, two := putTrack(t, st, lib.ID, xTrack("Old", "Upload A", "1")).ItemPID, putTrack(t, st, lib.ID, xTrack("Old", "Upload B", "1")).ItemPID
		putTrack(t, st, lib.ID, xTrack("Taken", "Record", "1"))
		creditSongs(t, st, map[model.PID]string{one: "New", two: "New"})
		creditSongs(t, st, map[model.PID]string{one: "Old"})
		made := entityPID(t, st, "artist", "Old")
		creditSongs(t, st, map[model.PID]string{two: "Taken", one: last})
		for song, name := range map[model.PID]string{two: "Taken", one: last} {
			if got, want := songCredits(t, st, song), "artist "+name+" "+string(entityPID(t, st, "artist", name)); got != want {
				t.Errorf("%s: a song is by %q, want %q", last, got, want)
			}
		}
		if got := scalarStr(t, st, "SELECT COALESCE((SELECT GROUP_CONCAT(op) FROM (SELECT op FROM change_log WHERE entity_type = 'artist' AND entity_pid = ? ORDER BY seq)), '')", string(made)); strings.Contains(got, string(model.OpDelete)+",") {
			t.Errorf("%s: the artist taken in has the deltas %q, want nothing after its delete", last, got)
		}
		assertVerifyClean(t, st)
	}
}

// TestALeftoverNameGivesWay: another program retags the one song of Right, which leaves the artist without
// any. The songs of Wrong, who is starred, are credited to Right. Nobody is that any longer, so Wrong takes
// the name with the star, and the id a lookup found for it where one did. One a person starred stays.
func TestALeftoverNameGivesWay(t *testing.T) {
	t.Parallel()
	for _, holds := range []string{"nothing", "an id found", "a star"} {
		st, lib := entityFixture(t)
		left := putTrack(t, st, lib.ID, xTrack("Right", "Record", "1"))
		song := putTrack(t, st, lib.ID, xTrack("Wrong", "One", "1")).ItemPID
		wrong, right := entityPID(t, st, "artist", "Wrong"), entityPID(t, st, "artist", "Right")
		starArtists(t, st, wrong)
		id, want, stars := "", wrong, "Right "+string(wrong)
		switch holds {
		case "an id found":
			id = alphaID
			findArtistID(t, st, "Right", id)
		case "a star":
			starArtists(t, st, right)
			want, stars = right, "Right "+string(right)+"; Wrong "+string(wrong)
		}
		retagged := xTrack("Right", "Record", "1")
		retagged.artist, retagged.album, retagged.content = "Somebody Else", "Another", "retagged"
		if got := putTrack(t, st, lib.ID, retagged).ItemPID; got != left.ItemPID {
			t.Fatal("the retag made another item; the test's premise is gone")
		}
		creditSongs(t, st, map[model.PID]string{song: "Right"})
		if got := songCredits(t, st, song); got != "artist Right "+string(want) || artistMBID(t, st, "Right") != id {
			t.Errorf("%s: the song is by %q with the id %q, want %s with %q", holds, got, artistMBID(t, st, "Right"), want, id)
		}
		if got := starredArtists(t, st); got != stars {
			t.Errorf("%s: starred artists = %q, want %q", holds, got, stars)
		}
		assertVerifyClean(t, st)
	}
}

// TestALeftoverTitleGivesWay is TestALeftoverNameGivesWay for a release group.
func TestALeftoverTitleGivesWay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alfa", "Right", "1"))
	song := putTrack(t, st, lib.ID, xTrack("Alfa", "Wrong", "1")).ItemPID
	if _, err := st.SetEntityStar(ctx, "", model.MergeReleaseGroup, model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE title = 'Wrong'")), true, nil); err != nil {
		t.Fatal(err)
	}
	group := strings.TrimPrefix(groupOf(t, st, song), "Wrong ")
	leaveMemberless(t, st, "Right1")
	if err := st.EditItemField(ctx, song, "album", "Right", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got, want := groupOf(t, st, song), "Right "+group; got != want {
		t.Errorf("the album is in %q, want %q", got, want)
	}
	assertVerifyClean(t, st)
}

// TestAnArtistKeptByAnEditIsNoLeftover: the songs of Xavier are credited to two others in one call, and the
// song of Wrong to Xavier. Xavier's songs are to come back to it, so Wrong is left as it is. Once they are
// back and another program retags them, nothing is, and Wrong takes the name.
func TestAnArtistKeptByAnEditIsNoLeftover(t *testing.T) {
	t.Parallel()
	for _, retag := range []bool{false, true} {
		st, lib := entityFixture(t)
		specs := []trackSpec{xTrack("Xavier", "A", "1"), xTrack("Xavier", "B", "1")}
		a, b := putTrack(t, st, lib.ID, specs[0]).ItemPID, putTrack(t, st, lib.ID, specs[1]).ItemPID
		song := putTrack(t, st, lib.ID, xTrack("Wrong", "One", "1")).ItemPID
		xavier, wrong := entityPID(t, st, "artist", "Xavier"), entityPID(t, st, "artist", "Wrong")
		creditSongs(t, st, map[model.PID]string{a: "Yves", b: "Zoe"})
		want := xavier
		if retag {
			creditSongs(t, st, map[model.PID]string{a: "Xavier", b: "Xavier"})
			for i := range specs {
				specs[i].artist, specs[i].content = "Yves", specs[i].content+"b"
				putTrack(t, st, lib.ID, specs[i])
			}
			want = wrong
		}
		creditSongs(t, st, map[model.PID]string{song: "Xavier"})
		if got := songCredits(t, st, song); got != "artist Xavier "+string(want) {
			t.Errorf("retagged %v: the song is by %q, want %s", retag, got, want)
		}
		assertVerifyClean(t, st)
	}
}

// TestAStandInIsMadeOfTheArtistsOwnSongs: two songs by a starred Queen are approved to Stone Age, and a song
// by another artist to Queen, which makes a new one. The two are then credited to an artist who stands. The
// new Queen is nobody's doing but that other song's, and stays who it is.
func TestAStandInIsMadeOfTheArtistsOwnSongs(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	a, b := putTrack(t, st, lib.ID, xTrack("Queen", "Upload A", "1")).ItemPID, putTrack(t, st, lib.ID, xTrack("Queen", "Upload B", "1")).ItemPID
	other := putTrack(t, st, lib.ID, xTrack("Guest", "Live", "1")).ItemPID
	putTrack(t, st, lib.ID, xTrack("Guest", "Live", "2"))
	putTrack(t, st, lib.ID, xTrack("QOTSA", "Record", "1"))
	queen := entityPID(t, st, "artist", "Queen")
	starArtists(t, st, queen)
	creditSongs(t, st, map[model.PID]string{a: "Stone Age", b: "Stone Age"})
	creditSongs(t, st, map[model.PID]string{other: "Queen"})
	made := entityPID(t, st, "artist", "Queen")
	creditSongs(t, st, map[model.PID]string{a: "QOTSA", b: "QOTSA"})
	if got, want := songCredits(t, st, other), "artist Queen "+string(made); got != want {
		t.Errorf("the other song is by %q, want %q", got, want)
	}
	if got, want := starredArtists(t, st), "Stone Age "+string(queen); got != want {
		t.Errorf("starred artists = %q, want %q left as it was", got, want)
	}
	creditSongs(t, st, map[model.PID]string{a: "Queen", b: "Queen"})
	assertVerifyClean(t, st)
}
