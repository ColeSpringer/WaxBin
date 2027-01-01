package sqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/colespringer/waxbin/model"
)

// TestGCOrphans verifies the manual orphan sweep leaves referenced entities intact,
// respects the grace window, and then deletes a childless album -> release_group ->
// artist chain.
func TestGCOrphans(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()

	r := putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album", year: 2001,
	})

	// While the track is present, nothing is orphaned.
	rep, err := st.GCOrphans(ctx, 0)
	if err != nil {
		t.Fatalf("gc (present): %v", err)
	}
	if rep.Total() != 0 {
		t.Fatalf("gc with a present track deleted %d entities, want 0", rep.Total())
	}
	artistsBefore := scalarInt(t, st, "SELECT COUNT(*) FROM artist")
	if artistsBefore == 0 {
		t.Fatal("fixture created no artist entity")
	}

	// Delete the item (cascades its track), orphaning the artist/album/release_group.
	if _, err := st.wdb().ExecContext(ctx, "DELETE FROM playable_item WHERE pid = ?", string(r.ItemPID)); err != nil {
		t.Fatalf("delete item: %v", err)
	}

	// A long grace window records candidates but deletes nothing yet.
	rep, err = st.GCOrphans(ctx, time.Hour.Nanoseconds())
	if err != nil {
		t.Fatalf("gc (grace): %v", err)
	}
	if rep.Total() != 0 {
		t.Fatalf("gc within grace deleted %d entities, want 0", rep.Total())
	}
	if rep.Pending == 0 {
		t.Fatal("gc within grace recorded no pending candidates")
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != artistsBefore {
		t.Fatalf("artist deleted within grace: %d, want %d", n, artistsBefore)
	}

	// grace=0 sweeps the now-confirmed orphans, children-first.
	rep, err = st.GCOrphans(ctx, 0)
	if err != nil {
		t.Fatalf("gc (sweep): %v", err)
	}
	if rep.Artists == 0 || rep.Albums == 0 || rep.ReleaseGroups == 0 {
		t.Fatalf("sweep report = %+v, want album+release_group+artist deleted", rep)
	}
	for _, tbl := range []string{"artist", "album", "release_group"} {
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM "+tbl); n != 0 {
			t.Errorf("%s rows after sweep = %d, want 0", tbl, n)
		}
	}
	// The candidate table is emptied as entities are swept.
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM orphan_candidate"); n != 0 {
		t.Errorf("orphan_candidate rows after sweep = %d, want 0", n)
	}
}

// TestOrphanRGSweepDropsAuxMarker: the group-art backfill marker is keyed by the release
// group's id under its own entity_type, so the sweep's delete (which keys on the
// entity's own type) misses it. Release-group rowids are reused, and a marker left
// behind would silently suppress the backfill for whatever new group inherits the id.
func TestOrphanRGSweepDropsAuxMarker(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	r := putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album",
	})
	var rgID int64
	var rgPID string
	if err := st.rdb().QueryRowContext(ctx, "SELECT id, pid FROM release_group").Scan(&rgID, &rgPID); err != nil {
		t.Fatalf("resolve release group: %v", err)
	}
	if err := st.ApplyReleaseGroupArtBackfill(ctx,
		model.ReleaseGroupArtBackfill{ReleaseGroupID: rgID, PID: model.PID(rgPID), Front: model.ArtHalf{Asked: true}, Aux: model.ArtHalf{Asked: true}}); err != nil {
		t.Fatalf("mark: %v", err)
	}
	// The album fields marker sits the same way, under its own entity_type on an album
	// rowid, so it is swept here too.
	var albumID int64
	var albumPID string
	if err := st.rdb().QueryRowContext(ctx, "SELECT id, pid FROM album").Scan(&albumID, &albumPID); err != nil {
		t.Fatalf("resolve album: %v", err)
	}
	if err := st.ApplyAlbumFields(ctx,
		model.AlbumFieldsEnrichment{AlbumID: albumID, PID: model.PID(albumPID)}); err != nil {
		t.Fatalf("mark album fields: %v", err)
	}

	// Through the cascade helper, as the real prune path does: a raw DELETE strands the
	// item's FTS row and the verify below would fail for an unrelated reason.
	itemID := int64(scalarInt(t, st, "SELECT id FROM playable_item WHERE pid = ?", string(r.ItemPID)))
	if err := st.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := deleteItemCascade(ctx, tx, itemID, nil)
		return err
	}); err != nil {
		t.Fatalf("delete item: %v", err)
	}
	if _, err := st.GCOrphans(ctx, 0); err != nil {
		t.Fatalf("gc: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 0 {
		t.Fatalf("release groups after sweep = %d, want 0", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type IN ('group_art','group_front')"); n != 0 {
		t.Errorf("group-art marker rows after sweep = %d, want 0", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='fields_album'"); n != 0 {
		t.Errorf("fields_album marker rows after sweep = %d, want 0", n)
	}
	assertVerifyClean(t, st)
}

// TestGCOrphansEmitsDeltas confirms a swept entity emits a change_log delete.
func TestGCOrphansEmitsDeltas(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	r := putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/A/Al/1.flac", essence: "e1", content: "c1", title: "T", artist: "A", album: "Al",
	})
	if _, err := st.wdb().ExecContext(ctx, "DELETE FROM playable_item WHERE pid = ?", string(r.ItemPID)); err != nil {
		t.Fatal(err)
	}
	before, _ := st.LatestChangeSeq(ctx)
	if _, err := st.GCOrphans(ctx, 0); err != nil {
		t.Fatalf("gc: %v", err)
	}
	after, _ := st.LatestChangeSeq(ctx)
	if after <= before {
		t.Error("orphan GC emitted no change_log deltas")
	}
	// The deltas are typed deletes for the swept entity kinds.
	var artistDeletes int
	if err := st.rdb().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM change_log WHERE entity_type = 'artist' AND op = 'delete'").Scan(&artistDeletes); err != nil {
		t.Fatal(err)
	}
	if artistDeletes == 0 {
		t.Error("no artist delete delta emitted")
	}
	_ = model.OpDelete
}

// TestASweptGroupIsNotCounted: an artist's album is given the title of another, which leaves its release
// group with none. The artist counts one group, before that is swept and after.
func TestASweptGroupIsNotCounted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Band", "Album", "1"))
	moved := putTrack(t, st, lib.ID, xTrack("Band", "Upload", "1")).ItemPID
	if err := st.EditItemField(ctx, moved, "album", "Album", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, st, "release_group"); n != 2 {
		t.Fatalf("release groups = %d, want the one left and the other; the test's premise is gone", n)
	}
	if n := scalarInt(t, st, "SELECT release_group_count FROM artist_rollup"); n != 1 {
		t.Errorf("the artist counts %d groups, want the one with an album", n)
	}
	assertVerifyClean(t, st)
	if rep, err := st.GCOrphans(ctx, 0); err != nil || rep.ReleaseGroups != 1 {
		t.Fatalf("sweep = %+v (err %v), want one group gone", rep, err)
	}
	if n := scalarInt(t, st, "SELECT release_group_count FROM artist_rollup"); n != 1 {
		t.Errorf("the artist counts %d groups, want one", n)
	}
	assertVerifyClean(t, st)
}

// TestTheSweepLeavesWhatAPersonMarked: an artist, a release group and an album whose songs are gone are
// kept through any number of sweeps while they hold a star, a rating, or a value or a picture a person
// gave or locked. What a lookup left on one keeps nothing, and one whose star is taken off goes with the
// next sweep.
func TestTheSweepLeavesWhatAPersonMarked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	found := model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}
	star := func(on bool) func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) {
		return func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) {
			if _, err := st.SetEntityStar(ctx, "", et, pid, on, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	value := func(attr model.Attribution, lock model.LockChange) func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) {
		return func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) {
			if _, err := st.EditEntityFields(ctx, et, pid, map[string]string{"sort": "Sorted"}, attr, lock.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}
	}
	picture := func(attr model.Attribution) func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) {
		return func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) {
			if _, err := st.SetEntityArt(ctx, model.ArtEntity(et), pid, model.ArtRoleFront, testPNG(t, 8, 8).Data, "", attr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name  string
		mark  func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID)
		kept  bool
		after func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID)
	}{
		{"nothing", func(*testing.T, *Store, model.MergeEntity, model.PID) {}, false, nil},
		{"a star", star(true), true, star(false)},
		{"a rating", func(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) {
			rating := 80
			if _, err := st.SetEntityRating(ctx, "", et, pid, &rating, nil); err != nil {
				t.Fatal(err)
			}
		}, true, nil},
		{"a value by hand", value(userAttr, model.LockUnchanged), true, nil},
		{"a service's value, locked", value(found, model.LockOn), true, nil},
		{"a service's value", value(found, model.LockUnchanged), false, nil},
		{"a picture by hand", picture(userAttr), true, nil},
		{"a service's picture", picture(found), false, nil},
	} {
		for _, et := range []model.MergeEntity{model.MergeArtist, model.MergeReleaseGroup, model.MergeAlbum} {
			t.Run(c.name+" on the "+string(et), func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				putTrack(t, st, lib.ID, xTrack("Band", "Album", "1"))
				pid := model.PID(scalarStr(t, st, "SELECT pid FROM "+string(et)))
				c.mark(t, st, et, pid)
				leaveMemberless(t, st, "Album1")
				swept := func() bool {
					t.Helper()
					if _, err := st.GCOrphans(ctx, 0); err != nil {
						t.Fatal(err)
					}
					return scalarInt(t, st, "SELECT COUNT(*) FROM "+string(et)+" WHERE pid = ?", string(pid)) == 0
				}
				first, second := swept(), swept()
				if second == c.kept || first == c.kept {
					t.Errorf("swept after one pass: %v, after two: %v, want %v", first, second, !c.kept)
				}
				if c.after != nil {
					c.after(t, st, et, pid)
					if !swept() {
						t.Errorf("not swept with the mark taken off")
					}
				}
				assertVerifyClean(t, st)
			})
		}
	}
}

// TestAKeptAlbumKeepsItsGroup: a starred album whose files are gone outlives the sweep, and so does the release
// group it is in. The files back, it is in that group again.
func TestAKeptAlbumKeepsItsGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := xTrack("Band", "Album", "1")
	item := putTrack(t, st, lib.ID, song).ItemPID
	album, group := albumPIDByItem(t, st, item), groupOf(t, st, item)
	if _, err := st.SetEntityStar(ctx, "", model.MergeAlbum, album, true, nil); err != nil {
		t.Fatal(err)
	}
	leaveMemberless(t, st, "Album1")
	for range 2 {
		if _, err := st.GCOrphans(ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	song.content, song.essence = "again", "again"
	item = putTrack(t, st, lib.ID, song).ItemPID
	if got := albumPIDByItem(t, st, item); got != album {
		t.Errorf("the song is on %s, want %s", got, album)
	}
	if got := groupOf(t, st, item); got != group {
		t.Errorf("the album is in the group %q, want %q", got, group)
	}
	assertVerifyClean(t, st)
}

// TestAGroupsLastSongLeavesItsArtist: an album of Alfa's has a song by Beta merged into it, and Alfa's own is
// removed. Once Beta's is put on an album elsewhere Alfa counts one release group fewer.
func TestAGroupsLastSongLeavesItsArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	own, merged := putTrack(t, st, lib.ID, xTrack("Alfa", "One", "1")).ItemPID, putTrack(t, st, lib.ID, xTrack("Beta", "Bonus", "2")).ItemPID
	elsewhere := putTrack(t, st, lib.ID, xTrack("Gamma", "Other", "3")).ItemPID
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, own), albumPIDByItem(t, st, merged)); err != nil {
		t.Fatal(err)
	}
	leaveMemberless(t, st, "One1")
	assertVerifyClean(t, st)
	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: merged, Album: model.AlbumTarget{On: albumPIDByItem(t, st, elsewhere)}}},
		userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	assertVerifyClean(t, st)
}

// TestAnEntityWithItemsAgainStartsTheGraceAnew: a sweep finds an artist, and the release group and album
// beside, without a song. They have it back before the next, and lose it again. The next sweep gives them
// the whole grace.
func TestAnEntityWithItemsAgainStartsTheGraceAnew(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	old := xTrack("Old", "One", "1")
	old.albumArt = "New" // whose release group the artist is not, which would keep it
	song := putTrack(t, st, lib.ID, old).ItemPID
	stays := putTrack(t, st, lib.ID, xTrack("New", "Two", "1")).ItemPID
	album := albumPIDByItem(t, st, song)
	move := func(artist string, on model.AlbumTarget) {
		t.Helper()
		if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: song, Fields: map[string]string{"artist": artist}, Album: on}}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
	}
	away, back := model.AlbumTarget{On: albumPIDByItem(t, st, stays)}, model.AlbumTarget{Off: true}
	move("New", away)
	if rep, err := st.GCOrphans(ctx, time.Hour.Nanoseconds()); err != nil || rep.Pending != 3 {
		t.Fatalf("sweep = %+v (err %v), want the artist, the group and the album pending", rep, err)
	}
	move("Old", back)
	if got := albumPIDByItem(t, st, song); got != album {
		t.Fatalf("the song is on %s, want %s again; the test's premise is gone", got, album)
	}
	if _, err := st.wdb().ExecContext(ctx, "UPDATE orphan_candidate SET first_seen = 1"); err != nil {
		t.Fatal(err)
	}
	move("New", away)
	if rep, err := st.GCOrphans(ctx, time.Hour.Nanoseconds()); err != nil || rep.Total() != 0 || rep.Pending != 3 {
		t.Errorf("sweep = %+v (err %v), want all three pending from now", rep, err)
	}
}
