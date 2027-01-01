package sqlite

import (
	"context"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// TestARenameKeepsWhoHoldsTheSameID: a person set and locked an artist's id and the pass found the same
// one for the other spelling. Renaming one onto the other keeps the person's hold on it, and the
// files of both owe it.
func TestARenameKeepsWhoHoldsTheSameID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	putTrack(t, st, lib.ID, xTrack("Alfa", "Two", "2"))
	alpha, alfa := entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Alfa")
	editEntity(t, st, model.MergeArtist, alfa, "mbid", alphaID, userAttr, model.LockOn.By(nil))
	findArtistID(t, st, "Alpha", alphaID)
	if _, err := st.RenameEntity(ctx, model.MergeArtist, alfa, map[string]string{"name": "Alpha"}, userAttr, model.LockOff.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	if got := curationOf(t, st, model.MergeArtist, alpha, "mbid"); got != alphaID+" by user, locked by user" {
		t.Errorf("the id is %s, want the person's", got)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM file_diagnostic WHERE tag_key = ?", model.OwedArtistMBID); n != 2 {
		t.Errorf("%d files owe the id, want both", n)
	}
}

// TestAStarredStrayLeavesAMatchedAlbumItsPID: a starred one-song album's file is retagged to an album
// the pass matched. The song joins it, and the star with it: the album people know stays.
func TestAStarredStrayLeavesAMatchedAlbumItsPID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	const groupID = "bbbbbbbb-1111-4111-8111-111111111111"
	for _, n := range []string{"1", "2", "3", "4"} {
		s := xTrack("Beta", "Kay", n)
		s.mbRelease, s.mbReleaseGroup = betaID, groupID
		putTrack(t, st, lib.ID, s)
	}
	stray := xTrack("Beta", "Kai", "5")
	song := putTrack(t, st, lib.ID, stray).ItemPID
	kay, kai := entityPIDByCol(t, st, "album", "title", "Kay"), entityPIDByCol(t, st, "album", "title", "Kai")
	group, strayGroup := entityPIDByCol(t, st, "release_group", "title", "Kay"), entityPIDByCol(t, st, "release_group", "title", "Kai")
	findLabel(t, st, kay, "Harvest")
	findGroup(t, st, "Kay", groupID, "ep")
	for kind, pid := range map[model.MergeEntity]model.PID{model.MergeAlbum: kai, model.MergeReleaseGroup: strayGroup} {
		if _, err := st.SetEntityStar(ctx, "", kind, pid, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	stray.content, stray.album, stray.mbRelease, stray.mbReleaseGroup = "retagged", "Kay", betaID, groupID
	putTrack(t, st, lib.ID, stray)
	if got := albumPIDByItem(t, st, song); got != kay {
		t.Errorf("the song is on %s, want the matched album %s", got, kay)
	}
	if got := scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.title = 'Kay'"); got != string(group) {
		t.Errorf("the album's group is %s, want %s", got, group)
	}
	assertVerifyClean(t, st)
}

// TestWhatWasFoundForAReplacedIDGoesWithIt: a group and an album were matched to the wrong ids. A merge
// gives them the ids a person set on the others, and what the pass found under those.
func TestWhatWasFoundForAReplacedIDGoesWithIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct{ was, found, want string }{
		{"album", "ep", "ep"}, {"single", "ep", "ep"}, {"ep", "album", "album"},
	} {
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
		putTrack(t, st, lib.ID, xTrack("Alpha", "Two", "2"))
		one, two := entityPIDByCol(t, st, "release_group", "title", "One"), entityPIDByCol(t, st, "release_group", "title", "Two")
		findGroup(t, st, "One", alphaID, c.was)
		editEntity(t, st, model.MergeReleaseGroup, two, "mbid", betaID, userAttr, model.LockOn.By(nil))
		findGroup(t, st, "Two", betaID, c.found)
		if _, err := st.MergeEntity(ctx, model.MergeReleaseGroup, one, two); err != nil {
			t.Fatal(err)
		}
		if got := scalarStr(t, st, "SELECT mbid || ' ' || type FROM release_group WHERE pid = ?", string(one)); got != betaID+" "+c.want {
			t.Errorf("%s matched wrongly, %s under the right id: the group is %q, want the right id's %s", c.was, c.found, got, c.want)
		}
	}
	st, lib := entityFixture(t)
	one := albumPIDByItem(t, st, putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1")).ItemPID)
	two := albumPIDByItem(t, st, putTrack(t, st, lib.ID, xTrack("Alpha", "Two", "2")).ItemPID)
	findAlbum(t, st, one, alphaID)
	findLabel(t, st, one, "Harvest")
	editEntity(t, st, model.MergeAlbum, two, "mbid", betaID, userAttr, model.LockOn.By(nil))
	findLabel(t, st, two, "Capitol")
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, one, two); err != nil {
		t.Fatal(err)
	}
	if got := curationOf(t, st, model.MergeAlbum, one, "label"); got != "Capitol by enrichment/musicbrainz" {
		t.Errorf("the album's label is %s, want the one found under the right id", got)
	}
	assertVerifyClean(t, st)
}

// TestAnIDLockedAsTheFilesHaveItReachesTheFilesItReplaces: an artist's id came from their files and was
// locked as it stands. Merged into a spelling whose files list another, it is owed to those in
// its place, and still is once the lock is off.
func TestAnIDLockedAsTheFilesHaveItReachesTheFilesItReplaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	one, two := xTrack("Alpha", "One", "1"), xTrack("Alfa", "Two", "2")
	one.mbArtists, two.mbArtists = []string{alphaID}, []string{betaID}
	file := putTrack(t, st, lib.ID, one).FilePID
	putTrack(t, st, lib.ID, two)
	alpha, alfa := entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Alfa")
	if err := st.LockEntityFields(ctx, model.MergeArtist, alfa, userAttr, "mbid"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, alpha, alfa); err != nil {
		t.Fatal(err)
	}
	owes := func(step string) {
		t.Helper()
		if got := scalarStr(t, st, "SELECT COALESCE((SELECT d.detail FROM file_diagnostic d JOIN file f ON f.id = d.file_id WHERE d.tag_key = ? AND f.pid = ?), '')",
			model.OwedArtistMBID, string(file)); got != owedDetail(model.OwedArtistMBID, true) {
			t.Errorf("%s, the file listing the other id owes %q, want the id set", step, got)
		}
	}
	owes("merged")
	if err := st.UnlockEntityFields(ctx, model.MergeArtist, alpha, "mbid"); err != nil {
		t.Fatal(err)
	}
	one.content = "gained"
	putTrack(t, st, lib.ID, one)
	owes("unlocked and read again")
}

// TestUnlockingAnEmptyItemFieldAsksAgain: a pass answered for a field a lock held empty, and the
// answer was refused. Unlocked, the next pass asks again.
func TestUnlockingAnEmptyItemFieldAsksAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"unlock", "edit"} {
		st, lib := entityFixture(t)
		item := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1")).ItemPID
		id := int64(scalarInt(t, st, "SELECT id FROM playable_item"))
		due := func() int {
			t.Helper()
			page, err := st.ItemsNeedingFields(ctx, model.EnrichQueueOptions{}, 0, 10, model.KindTrack, nil)
			if err != nil {
				t.Fatal(err)
			}
			return len(page)
		}
		if err := st.LockFields(ctx, item, userAttr, "isrc"); err != nil {
			t.Fatal(err)
		}
		if err := st.ApplyItemFields(ctx, model.ItemFieldsEnrichment{ItemID: id, PID: item, Matched: true, Provider: "musicbrainz",
			Fields: map[string]string{"isrc": "USRC17607839"}}); err != nil {
			t.Fatal(err)
		}
		if due() != 0 || scalarStr(t, st, "SELECT COALESCE(isrc, '') FROM track") != "" {
			t.Fatal("the lookup should have settled and landed nothing")
		}
		var err error
		if how == "unlock" {
			err = st.UnlockFields(ctx, item, "isrc")
		} else {
			err = st.EditItemField(ctx, item, "isrc", "", userAttr, model.LockOff.By(nil), model.ForceAll)
		}
		if err != nil {
			t.Fatal(err)
		}
		if due() != 1 {
			t.Errorf("%s: the track is not asked about again", how)
		}
	}
}

// TestAStraysValuesStayBehind: a stray's album has a label, and its group a type, a person locked. Its
// song is retitled, or retagged in Picard, as one of an album that has its own. The album keeps
// them, unlocked, and its files owe nothing.
func TestAStraysValuesStayBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, how := range []string{"retitled", "retagged"} {
		st, lib := entityFixture(t)
		stray := xTrack("Beta", "Kai", "4")
		stray.path, stray.preserveLocks = "/lib/Kay/4.flac", true
		for _, n := range []string{"1", "2", "3"} {
			s := xTrack("Beta", "Kay", n)
			s.path, s.label, s.mbRelease = "/lib/Kay/"+n+".flac", "Harvest", betaID
			putTrack(t, st, lib.ID, s)
		}
		song := putTrack(t, st, lib.ID, stray).ItemPID
		kay := entityPIDByCol(t, st, "album", "title", "Kay")
		editEntity(t, st, model.MergeAlbum, entityPIDByCol(t, st, "album", "title", "Kai"), "label", "Capitol", userAttr, model.LockOn.By(nil))
		editEntity(t, st, model.MergeReleaseGroup, entityPIDByCol(t, st, "release_group", "title", "Kai"), "type", "single", userAttr, model.LockOn.By(nil))
		if how == "retitled" {
			if err := st.EditItemField(ctx, song, "album", "Kay", userAttr, model.LockOn.By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
		} else {
			// A starred album is the one that stays when a retag brings the two together.
			for kind, pid := range map[model.MergeEntity]model.PID{model.MergeAlbum: kay, model.MergeReleaseGroup: entityPIDByCol(t, st, "release_group", "title", "Kay")} {
				if _, err := st.SetEntityStar(ctx, "", kind, pid, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			stray.content, stray.album, stray.label, stray.mbRelease = "retagged", "Kay", "Harvest", betaID
			putTrack(t, st, lib.ID, stray)
		}
		if got := scalarStr(t, st, `SELECT al.label || ' ' || rg.type FROM track t JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id
			JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(song)); got != "Harvest album" {
			t.Errorf("%s: the album is %q, want its own label and type", how, got)
		}
		if got := albumPIDByItem(t, st, song); got != kay {
			t.Errorf("%s: the song is on %s, want %s", how, got, kay)
		}
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM file_diagnostic d JOIN file f ON f.id = d.file_id JOIN item_file jf ON jf.file_id = f.id JOIN playable_item pi ON pi.id = jf.item_id WHERE d.tag_key = 'album.label' AND pi.pid <> ?", string(song)); n != 0 {
			t.Errorf("%s: %d of the album's files owe a label, want none", how, n)
		}
		assertVerifyClean(t, st)
	}
}

// TestALockedSortHoldsTheOrder: an artist's sort locked as it stands keeps its place when a file comes
// to state another spelling, and follows the files again once unlocked.
func TestALockedSortHoldsTheOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, stated := range []string{"", "Alpha, The"} {
		st, lib := entityFixture(t)
		s := xTrack("Alpha", "One", "1")
		s.artistSort = stated
		putTrack(t, st, lib.ID, s)
		artist := entityPID(t, st, "artist", "Alpha")
		key := func() string { return scalarStr(t, st, "SELECT sort_key FROM artist WHERE name = 'Alpha'") }
		was := key()
		if err := st.LockEntityFields(ctx, model.MergeArtist, artist, userAttr, "sort"); err != nil {
			t.Fatal(err)
		}
		s.content, s.artistSort = "retagged", "Zed"
		putTrack(t, st, lib.ID, s)
		if got := key(); got != was {
			t.Errorf("spelled %q and locked, the artist sorts as %q, want %q", stated, got, was)
		}
		assertVerifyClean(t, st)
		if err := st.UnlockEntityFields(ctx, model.MergeArtist, artist, "sort"); err != nil {
			t.Fatal(err)
		}
		if got := key(); got != model.SortKey("Zed") {
			t.Errorf("unlocked, the artist sorts as %q, want the files'", got)
		}
		if got := curationOf(t, st, model.MergeArtist, artist, "sort"); got != "none" {
			t.Errorf("unlocked, the sort is %s, want no row", got)
		}
		assertVerifyClean(t, st)
	}
}

// TestUnlockingAGroupsDefaultTypeAsksAgain: "album" is what a group starts as, so a lock on it held
// nothing anybody said, and what the pass found meanwhile is asked for again.
func TestUnlockingAGroupsDefaultTypeAsksAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	group := entityPIDByCol(t, st, "release_group", "title", "One")
	if err := st.LockEntityFields(ctx, model.MergeReleaseGroup, group, userAttr, "type"); err != nil {
		t.Fatal(err)
	}
	findGroup(t, st, "One", alphaID, "ep")
	if err := st.UnlockEntityFields(ctx, model.MergeReleaseGroup, group, "type"); err != nil {
		t.Fatal(err)
	}
	page, err := st.ReleaseGroupsNeedingEnrichment(ctx, model.EnrichQueueOptions{}, 0, 10, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 {
		t.Errorf("%d groups are due, want the unlocked one", len(page))
	}
}

// TestAPictureKeepsItsOwnLocksHolder: both artists hold a locked picture. The one that stays keeps its
// own, locked by whoever locked it, unless that is a service and a person locked the other's. Where it
// has none, the other's comes with its lock.
func TestAPictureKeepsItsOwnLocksHolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fanart := model.Attribution{Source: model.SourceEnrichment, Provider: "fanart"}
	for _, role := range []model.ArtRole{model.ArtRoleFront, model.ArtRoleBackground} {
		for _, c := range []struct {
			has  bool
			by   model.Attribution // who set and locked the other's
			want string
		}{{true, serviceAttr, "enrichment/fanart, locked by enrichment/fanart"}, {true, userAttr, "user, locked by user"}, {false, userAttr, "user, locked by user"}} {
			st, lib := entityFixture(t)
			putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
			putTrack(t, st, lib.ID, xTrack("Alfa", "Two", "2"))
			alpha, alfa := entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Alfa")
			var err error
			if c.has {
				_, err = st.SetEntityArt(ctx, model.ArtArtist, alpha, role, tinyPNG(t), "", fanart, model.LockOn.By(nil), model.ForceNone)
			} else {
				_, err = st.SetArtLock(ctx, model.ArtArtist, alpha, role, true, fanart)
			}
			if err == nil {
				_, err = st.SetEntityArt(ctx, model.ArtArtist, alfa, role, testPNG(t, 7, 7).Data, "", c.by, model.LockOn.By(nil), model.ForceNone)
			}
			if err == nil {
				_, err = st.MergeEntity(ctx, model.MergeArtist, alpha, alfa)
			}
			if err != nil {
				t.Fatal(err)
			}
			roles, err := st.ArtRoles(ctx, model.EntityRef{Type: model.ArtArtist, PID: alpha})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(roles, func(r model.ArtRoleInfo) bool {
				return r.Role == role && nameOf(r.Source, r.Provider)+", locked by "+nameOf(r.LockSource, r.LockProvider) == c.want
			}) {
				t.Errorf("%s, with a picture of its own %v, the other by %s: the roles are %+v, want %s", role, c.has, c.by.Source, roles, c.want)
			}
		}
	}
}

// TestALockMovesNoTimeOfItsValue: the tag writes go by when a value was given, so a found id that was
// written, locked and unlocked again is owed to no file.
func TestALockMovesNoTimeOfItsValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	res := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	album := albumPIDByItem(t, st, res.ItemPID)
	findAlbum(t, st, album, alphaID)
	at := int64(scalarInt(t, st, "SELECT updated_at FROM entity_curation WHERE field = 'mbid'"))
	if err := st.SettleEnrichmentWrite(ctx, res.FilePID, 0, at, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.LockEntityFields(ctx, model.MergeAlbum, album, userAttr, "mbid"); err != nil {
		t.Fatal(err)
	}
	if err := st.UnlockEntityFields(ctx, model.MergeAlbum, album, "mbid"); err != nil {
		t.Fatal(err)
	}
	files, err := st.EnrichedAlbumFiles(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Errorf("%d files are owed the id they were written, want none", len(files))
	}
}
