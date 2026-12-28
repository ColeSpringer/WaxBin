package sqlite

import (
	"context"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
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
			if err := st.EditItemField(ctx, pid, "artist", "X", userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
			if err := st.EditItemField(ctx, pid, "artist", "X", userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
		if err := st.EditItemField(ctx, pids[0], "artist", "X feat. Y", userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
		if err := st.EditItemField(ctx, pids[0], "album_artist", "Newcomer", userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
		if err := st.EditItemField(ctx, pids[0], "artist", "X", userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
	if err := st.EditItemField(ctx, pids[0], "artist", "X", userAttr, model.LockUnchanged.By(nil), false); err != nil {
		t.Fatal(err)
	}
	wantOneAlbum(t, st, album, pids, 1, 1)
	stray.artist, stray.artists, stray.content = "X", nil, stray.content+"b"
	putTrack(t, st, lib.ID, stray)
	wantOneAlbum(t, st, album, pids, 1, 1)
}

// TestReSendingAMergedNameRenamesNobody: every track left to a merged artist reads the name
// the merge retired, and a form saves them all as they stand. That changes nothing, so the
// survivor keeps its own name.
func TestReSendingAMergedNameRenamesNobody(t *testing.T) {
	t.Parallel()
	st, _, pids := mergedArtist(t)
	leaveMemberless(t, st, "Two1")
	x := entityPID(t, st, "artist", "X")
	if _, err := st.EditManyFields(context.Background(), pids, map[string]string{"artist": "The X", "album": "One"}, userAttr, model.LockUnchanged.By(nil), false, false); err != nil {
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
			_, err := st.EditManyFields(ctx, items, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), false, false)
			return err
		}},
		{"an album rename", func(st *Store, album, _ model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), false)
			return err
		}},
		{"a group rename", func(st *Store, _, group model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), false)
			return err
		}},
		{"a rename of a group of one edition", func(st *Store, _, group model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), false)
			return err
		}},
	} {
		for _, id := range []string{"", "34343434-3434-3434-3434-343434343434"} {
			t.Run(c.name+map[bool]string{true: " of an album holding an id"}[id != ""], func(t *testing.T) {
				t.Parallel()
				st, lib, pids := mergedArtist(t)
				if err := st.EditItemField(ctx, pids[1], "artist", "X", userAttr, model.LockUnchanged.By(nil), false); err != nil {
					t.Fatal(err)
				}
				album := albumPIDByItem(t, st, pids[0])
				group := model.PID(scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(album)))
				if id != "" {
					if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": id}, userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
			_, err := st.EditManyFields(ctx, items, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), false, false)
			return err
		}},
		{"an album rename", 3, func(_ *testing.T, st *Store, _ *model.Library, album, _ model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), false)
			return err
		}},
		{"a group rename", 3, func(_ *testing.T, st *Store, _ *model.Library, _, group model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), false)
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
			if err := st.EditItemField(ctx, pids[0], "artist", "X feat. Y", userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
	rep, err := st.RenameEntity(context.Background(), model.MergeAlbum, two, map[string]string{"album": "One"}, userAttr, model.LockUnchanged.By(nil), false)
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
	if err := st.EditItemField(ctx, pids[0], "artist", "X", userAttr, model.LockUnchanged.By(nil), false); err != nil {
		t.Fatal(err)
	}
	album := albumPIDByItem(t, st, pids[0])
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": "45454545-4545-4545-4545-454545454545"}, userAttr, model.LockUnchanged.By(nil), false); err != nil {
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
	key := func(artist, title string) string {
		return identity.AlbumKey("", identity.ReleaseGroupKey("", identity.NameKey(artist), title), 0, "/lib/"+title)
	}
	keys := []string{key("The X", "One"), key("X", "One"), key("The X", "Two"), key("Nobody", "One"), key("X feat. Y", "Duets")}
	got, err := st.AlbumPIDs(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	two := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title = 'Two'"))
	if got[keys[0]] != album || got[keys[1]] != album || got[keys[2]] != two || got[keys[3]] != "" || got[keys[4]] != duets {
		t.Errorf("album pids = %v, want %s under both spellings of One, %s for Two and %s for Duets", got, album, two, duets)
	}
	titles, err := st.AlbumTitles(ctx, keys[1:2])
	if err != nil || titles[keys[1]] != "One" {
		t.Errorf("album titles = %v (err %v), want One", titles, err)
	}
}

// TestARecreditLeavesTheOldNamesFoldsBehind: "The X" was merged into X, and every song of X is
// credited to somebody else, who stands already or does not. That says nothing of The X, so a
// song by them read later is theirs and not the new artist's, and so is the id its file lists.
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
		if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": "Beta"}, userAttr, model.LockOn.By(nil), false, false); err != nil {
			t.Fatal(err)
		}
		later := xTrack("The X", "Three", "1")
		later.mbArtists = []string{alphaID}
		item := putTrack(t, st, lib.ID, later).ItemPID
		if got := scalarStr(t, st, "SELECT a.name || ' ' || COALESCE(a.mbid, '') FROM track t JOIN artist a ON a.id = t.artist_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(item)); got != "The X "+alphaID {
			t.Errorf("Beta standing %v: the song read later is by %q, want The X with their id", standing, got)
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
	if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": "The X"}, userAttr, model.LockOn.By(nil), false, false); err != nil {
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
			if err := st.EditItemField(ctx, song, "artist", name, userAttr, model.LockUnchanged.By(nil), true); err != nil {
				t.Fatal(err)
			}
		}
	}
	rename := func(name, to string) step {
		return func(t *testing.T, st *Store, _ model.PID) {
			t.Helper()
			if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", name), map[string]string{"name": to}, userAttr, model.LockUnchanged.By(nil), true); err != nil {
				t.Fatal(err)
			}
		}
	}
	give := func(name, id string, lock model.LockChange) step {
		return func(t *testing.T, st *Store, _ model.PID) {
			t.Helper()
			if _, err := st.EditEntityFields(ctx, model.MergeArtist, entityPID(t, st, "artist", name), map[string]string{"mbid": id}, userAttr, lock.By(nil), true); err != nil {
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
		if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Ex"), map[string]string{"name": "X"}, userAttr, model.LockUnchanged.By(nil), false); err != nil {
			t.Fatal(err)
		}
		if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "X"), entityPID(t, st, "artist", "The X")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Beta", "X"} {
			if _, err := st.EditManyFields(ctx, items, map[string]string{"artist": name}, userAttr, model.LockUnchanged.By(nil), true, false); err != nil {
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
