package sqlite

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// TestAMergeOfTwoNamedAlikeKeepsWhoFoundIt: two spellings of an artist share an id, one from its files
// and one the pass found, which is how an audit finds them. The merged artist's id is still said
// to be found, whichever side stays.
func TestAMergeOfTwoNamedAlikeKeepsWhoFoundIt(t *testing.T) {
	t.Parallel()
	for _, survivor := range []string{"Alpha", "Alfa"} {
		st, lib := entityFixture(t)
		s := xTrack("Alpha", "One", "1")
		s.mbArtists = []string{alphaID}
		putTrack(t, st, lib.ID, s)
		putTrack(t, st, lib.ID, xTrack("Alfa", "Two", "2"))
		findArtistID(t, st, "Alfa", alphaID)
		loser := map[string]string{"Alpha": "Alfa", "Alfa": "Alpha"}[survivor]
		pid := entityPID(t, st, "artist", survivor)
		if _, err := st.MergeEntity(context.Background(), model.MergeArtist, pid, entityPID(t, st, "artist", loser)); err != nil {
			t.Fatal(err)
		}
		if got := curationOf(t, st, model.MergeArtist, pid, "mbid"); got != alphaID+" by enrichment/musicbrainz" {
			t.Errorf("%s stays: the id is %s, want the pass's", survivor, got)
		}
	}
}

// TestAReplacedReleaseIDStillLeadsToItsAlbum: the pass matched an album and its id went into the
// files. A merge gives the album the id a person set on the other. A song whose file still names
// the first one, read again once something else in it changed, is on the merged album and founds
// no other.
func TestAReplacedReleaseIDStillLeadsToItsAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	songs := []trackSpec{xTrack("Alpha", "One", "1"), xTrack("Alpha", "One", "3")}
	one := albumPIDByItem(t, st, putTrack(t, st, lib.ID, songs[0]).ItemPID)
	putTrack(t, st, lib.ID, songs[1])
	findAlbum(t, st, one, alphaID)
	for i := range songs {
		songs[i].content, songs[i].mbRelease = songs[i].content+" written", alphaID
		putTrack(t, st, lib.ID, songs[i])
	}
	two := albumPIDByItem(t, st, putTrack(t, st, lib.ID, xTrack("Alpha", "Two", "2")).ItemPID)
	editEntity(t, st, model.MergeAlbum, two, "mbid", betaID, userAttr, model.LockUnchanged.By(nil))
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, one, two); err != nil {
		t.Fatal(err)
	}
	songs[0].content += " gained"
	if got := albumPIDByItem(t, st, putTrack(t, st, lib.ID, songs[0]).ItemPID); got != one {
		t.Errorf("the song is on %s, want the merged album %s", got, one)
	}
	if n := scalarInt(t, st, "SELECT COUNT(DISTINCT album_id) FROM track"); n != 1 {
		t.Errorf("the songs are on %d albums, want one", n)
	}
	assertVerifyClean(t, st)
}

// TestAGroupThatGainsAnIDIsAskedForItsArtAgain: a group nobody had a cover for was asked about by its
// title. A merge gives it an id, which the covers are kept under.
func TestAGroupThatGainsAnIDIsAskedForItsArtAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	putTrack(t, st, lib.ID, xTrack("Alpha", "Two", "2"))
	one, two := entityPIDByCol(t, st, "release_group", "title", "One"), entityPIDByCol(t, st, "release_group", "title", "Two")
	if err := st.ApplyReleaseGroupArtBackfill(ctx, model.ReleaseGroupArtBackfill{ReleaseGroupID: entityIDByCol(t, st, "release_group", "title", "One"),
		PID: one, Front: model.ArtHalf{Asked: true}, Aux: model.ArtHalf{Asked: true}}); err != nil {
		t.Fatal(err)
	}
	asked := func() int {
		return scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type IN (?, ?)", enrichEntityGroupFront, enrichEntityGroupArt)
	}
	if asked() != 2 {
		t.Fatalf("%d answers recorded, want both halves'", asked())
	}
	findGroup(t, st, "Two", betaID, "")
	if _, err := st.MergeEntity(ctx, model.MergeReleaseGroup, one, two); err != nil {
		t.Fatal(err)
	}
	if n := asked(); n != 0 {
		t.Errorf("%d answers from before the id still stand, want it asked about again", n)
	}
}

// TestSongsThatJoinAnAlbumBringItNoID: a stray's album has an id a person gave it, and its songs come
// to an album whose files name another release: retitled, renamed, or retagged in Picard. They
// are songs of the album they join, so that keeps its id, its fetched cover and the answer about
// it, and a file of it read again is still its own.
func TestSongsThatJoinAnAlbumBringItNoID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, lock := range []model.LockChange{model.LockUnchanged, model.LockOn} {
		for _, how := range []string{"retitled", "renamed", "retagged"} {
			t.Run(how+" "+string(lock), func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				one, two, stray := xTrack("Beta", "Kay", "1"), xTrack("Beta", "Kay", "2"), xTrack("Beta", "Kai", "3")
				one.path, two.path, stray.path = "/lib/Kay/1.flac", "/lib/Kay/2.flac", "/lib/Kay/3.flac"
				one.preserveLocks, two.preserveLocks, stray.preserveLocks = true, true, true
				row := betaID + " by enrichment/musicbrainz"
				if how == "retagged" { // an album Picard tagged all along
					one.mbRelease, two.mbRelease, row = betaID, betaID, "none"
				}
				song := putTrack(t, st, lib.ID, one).ItemPID
				putTrack(t, st, lib.ID, two)
				joins := putTrack(t, st, lib.ID, stray).ItemPID
				kay, kai := albumPIDByItem(t, st, song), albumPIDByItem(t, st, joins)
				if how != "retagged" {
					findAlbum(t, st, kay, betaID)
				}
				one.content, one.mbRelease, two.content, two.mbRelease = "written 1", betaID, "written 2", betaID
				putTrack(t, st, lib.ID, one)
				putTrack(t, st, lib.ID, two)
				cover := testPNG(t, 9, 9)
				cover.Attribution = model.Attribution{Source: model.SourceEnrichment, Provider: "coverartarchive"}
				if err := st.ApplyAlbumArtBackfill(ctx, model.AlbumArtBackfill{AlbumID: entityIDByCol(t, st, "album", "pid", string(kay)), PID: kay,
					Art: cover, Front: model.ArtHalf{Asked: true, Provider: "coverartarchive"}}); err != nil {
					t.Fatal(err)
				}
				editEntity(t, st, model.MergeAlbum, kai, "mbid", alphaID, userAttr, lock.By(nil))
				var err error
				switch how {
				case "retitled":
					err = st.EditItemField(ctx, joins, "album", "Kay", userAttr, model.LockOn.By(nil), model.ForceAll)
				case "renamed":
					_, err = st.RenameEntity(ctx, model.MergeAlbum, kai, map[string]string{"album": "Kay"}, userAttr, model.LockUnchanged.By(nil), model.ForceAll)
				case "retagged":
					if lock == model.LockOn {
						t.Skip("a locked id holds its song, whatever release the file comes to name")
					}
					stray.content, stray.album, stray.mbRelease = "retagged", "Kay", betaID
					putTrack(t, st, lib.ID, stray)
				}
				if err != nil {
					t.Fatal(err)
				}
				one.content = "gained"
				putTrack(t, st, lib.ID, one)
				if got := scalarStr(t, st, "SELECT group_concat(COALESCE(al.mbid, '') || ' ' || (SELECT COUNT(*) FROM track WHERE album_id = al.id)) FROM album al JOIN track t ON t.album_id = al.id GROUP BY al.id LIMIT 1"); got != betaID+" 3,"+betaID+" 3,"+betaID+" 3" {
					t.Errorf("the albums of the three songs are %q, want one with its own id", got)
				}
				if got := albumPIDByItem(t, st, joins); got != kay {
					t.Errorf("the song that joined is on %s, want %s", got, kay)
				}
				if got := curationOf(t, st, model.MergeAlbum, kay, "mbid"); got != row {
					t.Errorf("the album's id is %s, want %s", got, row)
				}
				if n := scalarInt(t, st, "SELECT COUNT(*) FROM art_map WHERE entity_type = 'album' AND source = 'enrichment'"); n != 1 {
					t.Errorf("%d fetched covers, want the album's", n)
				}
				if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = ?", enrichEntityAlbumFront); n != 1 {
					t.Errorf("%d answers about its cover, want the one", n)
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// TestAStraysGroupGivesWayToTheAlbums: an EP's one track is retagged as a song of the full album. The
// pass had looked both groups up, and the album's keeps its pid and stays an album: what the
// pass found of the EP is no reason to keep the EP's row, nor to call the album one.
func TestAStraysGroupGivesWayToTheAlbums(t *testing.T) {
	t.Parallel()
	const epID, albumID = "aaaaaaaa-1111-4111-8111-111111111111", "bbbbbbbb-1111-4111-8111-111111111111"
	for _, tagged := range []bool{true, false} {
		st, lib := entityFixture(t)
		put := func(n, album, release, group string) (trackSpec, model.PID) {
			s := xTrack("Beta", album, n)
			s.preserveLocks = true
			if tagged {
				s.mbRelease, s.mbReleaseGroup = release, group
			}
			return s, putTrack(t, st, lib.ID, s).ItemPID
		}
		for _, n := range []string{"1", "2", "3"} {
			put(n, "Kay", betaID, albumID)
		}
		stray, song := put("4", "Kay EP", alphaID, epID)
		findGroup(t, st, "Kay", albumID, "album")
		findGroup(t, st, "Kay EP", epID, "ep")
		kay := entityPIDByCol(t, st, "release_group", "title", "Kay")
		stray.album, stray.content = "Kay", "retagged"
		if tagged {
			stray.mbRelease, stray.mbReleaseGroup = betaID, albumID
		}
		putTrack(t, st, lib.ID, stray)
		if got := scalarStr(t, st, `SELECT rg.pid || ' ' || rg.type FROM release_group rg JOIN album al ON al.release_group_id = rg.id
			JOIN track t ON t.album_id = al.id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(song)); got != string(kay)+" album" {
			t.Errorf("files with ids %v: the song's group is %q, want the album's, %s album", tagged, got, kay)
		}
		assertVerifyClean(t, st)
	}
}

// TestAMergedGroupThePassLookedUpKeepsItsType: "album" is what a group starts as, so an EP's type
// comes over it, until the pass has said the group is one.
func TestAMergedGroupThePassLookedUpKeepsItsType(t *testing.T) {
	t.Parallel()
	for looked, want := range map[bool]string{false: "ep", true: "album"} {
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
		putTrack(t, st, lib.ID, xTrack("Alpha", "Two", "2"))
		if looked {
			findGroup(t, st, "One", alphaID, "album")
		}
		findGroup(t, st, "Two", betaID, "ep")
		one := entityPIDByCol(t, st, "release_group", "title", "One")
		if _, err := st.MergeEntity(context.Background(), model.MergeReleaseGroup, one, entityPIDByCol(t, st, "release_group", "title", "Two")); err != nil {
			t.Fatal(err)
		}
		if got := scalarStr(t, st, "SELECT type FROM release_group WHERE pid = ?", string(one)); got != want {
			t.Errorf("looked up %v: type = %q, want %q", looked, got, want)
		}
	}
}

// TestAFoundIDSomebodyLockedReachesTheFilesItReplaces: a reviewer locks the id the pass found for a
// misspelled artist and merges it into the tagged spelling, whose files list another. They owe
// the one that stays in its place, not only the strip of theirs.
func TestAFoundIDSomebodyLockedReachesTheFilesItReplaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	one := xTrack("Alpha", "One", "1")
	one.mbArtists = []string{alphaID}
	file := putTrack(t, st, lib.ID, one).FilePID
	putTrack(t, st, lib.ID, xTrack("Alfa", "Two", "2"))
	findArtistID(t, st, "Alfa", betaID)
	alpha, alfa := entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Alfa")
	if err := st.LockEntityFields(ctx, model.MergeArtist, alfa, userAttr, "mbid"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, alpha, alfa); err != nil {
		t.Fatal(err)
	}
	if got := curationOf(t, st, model.MergeArtist, alpha, "mbid"); got != betaID+" by enrichment/musicbrainz, locked by user" {
		t.Errorf("the id is %s, want the locked one", got)
	}
	if got := scalarStr(t, st, "SELECT d.detail FROM file_diagnostic d JOIN file f ON f.id = d.file_id WHERE d.tag_key = ? AND f.pid = ?",
		model.OwedArtistMBID, string(file)); got != owedDetail(model.OwedArtistMBID, true) {
		t.Errorf("the tagged file owes %q, want the id set", got)
	}
}
