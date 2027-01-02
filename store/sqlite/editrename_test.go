package sqlite

import (
	"context"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// renameFixture scans a two-track heuristic album "One" by Alpha and returns the
// member pids in track order.
func renameFixture(t *testing.T) (*Store, *model.Library, []model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "r1", content: "c1",
		title: "R1", artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/02.flac", essence: "r2", content: "c2",
		title: "R2", artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock", year: 2001,
	})
	pids := []model.PID{
		model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='R1'")),
		model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='R2'")),
	}
	return st, lib, pids
}

func assertVerifyClean(t *testing.T, st *Store) {
	t.Helper()
	rep, err := st.VerifyDerived(context.Background())
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean: %+v (err %v)", rep, err)
	}
}

// memberAlbumID reads the album row id an item currently belongs to.
func memberAlbumID(t *testing.T, st *Store, pid model.PID) int {
	t.Helper()
	return scalarInt(t, st, `SELECT COALESCE(t.album_id, 0) FROM track t
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid=?`, string(pid))
}

// changeCountFor counts change_log rows for one entity's pid and op past a sequence.
func changeCountFor(t *testing.T, st *Store, seq int64, entityType, pid string, op model.ChangeOp) int {
	t.Helper()
	return scalarInt(t, st,
		"SELECT COUNT(*) FROM change_log WHERE seq>? AND entity_type=? AND entity_pid=? AND op=?",
		seq, entityType, pid, string(op))
}

// changeCount counts change_log rows for one entity type and op past a sequence.
func changeCount(t *testing.T, st *Store, seq int64, entityType string, op model.ChangeOp) int {
	t.Helper()
	return scalarInt(t, st,
		"SELECT COUNT(*) FROM change_log WHERE seq>? AND entity_type=? AND op=?",
		seq, entityType, string(op))
}

// TestEditAlbumRenamesInPlace: a whole-set album rename rewrites the album and its
// release group in place, keeping ids, pids, curation, art, stars, and the matched
// enrichment marker, and emits entity updates rather than a create/delete pair.
func TestEditAlbumRenamesInPlace(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")
	albPID := albumPID(t, st)
	rgID := scalarInt(t, st, "SELECT id FROM release_group")
	rgPID := model.PID(scalarStr(t, st, "SELECT pid FROM release_group"))

	// The attachments that must survive: a locked curation row, a front cover, a
	// star, and a matched RG enrichment marker (matched explicitly, since an
	// unmatched one is cleared by design on a rename).
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albPID, map[string]string{"barcode": "1234567890128"},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("seed curation: %v", err)
	}
	cover := testPNG(t, 64, 64)
	if _, err := st.SetEntityArt(ctx, model.ArtAlbum, albPID, model.ArtRoleFront, cover.Data, "",
		model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone); err != nil {
		t.Fatalf("seed art: %v", err)
	}
	if _, err := st.SetEntityStar(ctx, "", model.MergeAlbum, albPID, true, nil); err != nil {
		t.Fatalf("seed star: %v", err)
	}
	if _, err := st.wdb().ExecContext(ctx, `INSERT INTO entity_enrichment(entity_type, entity_id, provider, matched, mbid, enriched_at)
		VALUES ('release_group', ?, 'musicbrainz', 1, NULL, 1)`, rgID); err != nil {
		t.Fatalf("seed marker: %v", err)
	}

	seq0, _ := st.LatestChangeSeq(ctx)
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "Renamed"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1 (renamed in place)", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != albumID {
		t.Fatalf("album id = %d, want kept %d", id, albumID)
	}
	if pid := scalarStr(t, st, "SELECT pid FROM album"); pid != string(albPID) {
		t.Fatalf("album pid = %s, want kept %s", pid, albPID)
	}
	wantRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "Renamed")
	wantAlbumKey := identity.AlbumKey("", wantRGKey, 0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != wantAlbumKey {
		t.Fatalf("album match_key = %q, want %q", k, wantAlbumKey)
	}
	var title, sortKey string
	if err := st.rdb().QueryRowContext(ctx, "SELECT title, sort_key FROM album").Scan(&title, &sortKey); err != nil {
		t.Fatalf("read album: %v", err)
	}
	if title != "Renamed" || sortKey != model.SortKey("Renamed") {
		t.Fatalf("album title/sort = %q/%q, want Renamed with matching sort", title, sortKey)
	}
	if id := scalarInt(t, st, "SELECT id FROM release_group"); id != rgID {
		t.Fatalf("rg id changed")
	}
	if pid := scalarStr(t, st, "SELECT pid FROM release_group"); pid != string(rgPID) {
		t.Fatalf("rg pid changed")
	}
	var rgTitle, rgKey string
	if err := st.rdb().QueryRowContext(ctx, "SELECT title, match_key FROM release_group").Scan(&rgTitle, &rgKey); err != nil {
		t.Fatalf("read rg: %v", err)
	}
	if rgTitle != "Renamed" || rgKey != wantRGKey {
		t.Fatalf("rg title/key = %q/%q, want Renamed/%q", rgTitle, rgKey, wantRGKey)
	}

	// All four attachments survive.
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_curation WHERE entity_type='album' AND entity_id=? AND field='barcode' AND locked=1", albumID); n != 1 {
		t.Errorf("curation rows = %d, want 1", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM art_map WHERE entity_type='album' AND entity_id=? AND role='front'", albumID); n != 1 {
		t.Errorf("art rows = %d, want 1", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_play_state WHERE entity_type='album' AND entity_id=? AND starred_at IS NOT NULL", albumID); n != 1 {
		t.Errorf("star rows = %d, want 1", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='release_group' AND entity_id=? AND matched=1", rgID); n != 1 {
		t.Errorf("matched marker rows = %d, want 1 (a matched marker survives a rename)", n)
	}

	// Entity updates, no create/delete pair.
	if n := changeCount(t, st, seq0, "album", model.OpUpdate); n != 1 {
		t.Errorf("album updates = %d, want 1", n)
	}
	if n := changeCount(t, st, seq0, "release_group", model.OpUpdate); n != 1 {
		t.Errorf("rg updates = %d, want 1", n)
	}
	for _, et := range []string{"album", "release_group", "artist"} {
		for _, op := range []model.ChangeOp{model.OpCreate, model.OpDelete} {
			if n := changeCount(t, st, seq0, et, op); n != 0 {
				t.Errorf("%s %s deltas = %d, want 0", et, op, n)
			}
		}
	}
	assertVerifyClean(t, st)
}

// TestEditAlbumRenameRequeuesUnmatchedRG: a rename is new search evidence, so a
// whole-set title rename deletes the RG's unmatched enrichment marker and the entity
// re-enters the enrichment queue.
func TestEditAlbumRenameRequeuesUnmatchedRG(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	rgID := scalarInt(t, st, "SELECT id FROM release_group")
	if _, err := st.wdb().ExecContext(ctx, `INSERT INTO entity_enrichment(entity_type, entity_id, provider, matched, mbid, enriched_at)
		VALUES ('release_group', ?, 'musicbrainz', 0, NULL, 1)`, rgID); err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "Renamed"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if id := scalarInt(t, st, "SELECT id FROM release_group"); id != rgID {
		t.Fatalf("rg id changed")
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='release_group' AND entity_id=?", rgID); n != 0 {
		t.Errorf("unmatched marker rows = %d, want 0 (rename re-queues the entity)", n)
	}
	assertVerifyClean(t, st)
}

// TestEditAlbumPartialMemberSplits pins today's contract: an edit that moves only
// some of an album's members forks those members off and the old entity stays.
func TestEditAlbumPartialMemberSplits(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")

	if err := st.EditItemField(ctx, pids[0], "album", "Renamed",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want 2 (split)", n)
	}
	if id := memberAlbumID(t, st, pids[1]); id != albumID {
		t.Errorf("unedited member album = %d, want kept %d", id, albumID)
	}
	if id := memberAlbumID(t, st, pids[0]); id == albumID {
		t.Errorf("edited member still on the old album")
	}
	assertVerifyClean(t, st)
}

// TestEditYearKeepsTheAlbumKey: the year keys neither the album nor the release group,
// so a whole-set year edit leaves both rows on the keys they had.
func TestEditYearKeepsTheAlbumKey(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")
	rgKey0 := scalarStr(t, st, "SELECT match_key FROM release_group")

	seq0, _ := st.LatestChangeSeq(ctx)
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"year": "1999"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit year: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != albumID {
		t.Fatalf("album id = %d, want kept %d", id, albumID)
	}
	wantRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One")
	wantKey := identity.AlbumKey("", wantRGKey, 0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != wantKey {
		t.Fatalf("album match_key = %q, want %q", k, wantKey)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM release_group"); k != rgKey0 {
		t.Fatalf("rg match_key moved on a year edit: %q", k)
	}
	if y := scalarInt(t, st, "SELECT year FROM album"); y != 1999 {
		t.Errorf("album year = %d, want its members' 1999", y)
	}
	if n := changeCount(t, st, seq0, "album", model.OpUpdate); n < 1 {
		t.Errorf("album updates = %d, want the year change logged", n)
	}
	for _, op := range []model.ChangeOp{model.OpCreate, model.OpDelete} {
		if n := changeCount(t, st, seq0, "album", op); n != 0 {
			t.Errorf("album %s deltas = %d, want 0", op, n)
		}
	}
	assertVerifyClean(t, st)
}

// TestEditAlbumCaseOnlyRefreshesDisplay: a case-only rename folds to the same match
// key, so the row is untouched except for the display title and sort refresh.
func TestEditAlbumCaseOnlyRefreshesDisplay(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")
	key0 := scalarStr(t, st, "SELECT match_key FROM album")

	seq0, _ := st.LatestChangeSeq(ctx)
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "ONE"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != albumID {
		t.Fatalf("album id changed")
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != key0 {
		t.Fatalf("match_key = %q, want unchanged %q", k, key0)
	}
	if title := scalarStr(t, st, "SELECT title FROM album"); title != "ONE" {
		t.Fatalf("title = %q, want ONE", title)
	}
	// The release group folds to the same key too, and its title is the facet
	// display, so the whole-set respelling refreshes it as well.
	if title := scalarStr(t, st, "SELECT title FROM release_group"); title != "ONE" {
		t.Fatalf("rg title = %q, want ONE", title)
	}
	if n := changeCount(t, st, seq0, "album", model.OpUpdate); n != 1 {
		t.Errorf("album updates = %d, want 1", n)
	}
	assertVerifyClean(t, st)
}

// TestEditAlbumCollisionMergesIntoIncumbent: renaming a whole release onto a key
// another row already owns auto-merges the old entity into the incumbent, which keeps
// its pid and attachments; the loser emits an OpDelete.
func TestEditAlbumCollisionMergesIntoIncumbent(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	// One folder for all three tracks, so the album keys differ only through the rg
	// (title) segment and the rename lands exactly on the incumbent's key.
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/shared/a1.flac", essence: "a1", content: "a1",
		title: "A1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/shared/a2.flac", essence: "a2", content: "a2",
		title: "A2", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/shared/b1.flac", essence: "b1", content: "b1",
		title: "B1", artist: "Alpha", albumArt: "Alpha", album: "Two", year: 2001,
	})
	pidA1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='A1'"))
	pidA2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='A2'"))
	bID := scalarInt(t, st, "SELECT id FROM album WHERE title='Two'")
	bPID := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title='Two'"))
	aPID := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title='One'"))
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, bPID, map[string]string{"barcode": "1234567890128"},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("seed incumbent curation: %v", err)
	}
	cover := testPNG(t, 64, 64)
	if _, err := st.SetEntityArt(ctx, model.ArtAlbum, bPID, model.ArtRoleFront, cover.Data, "",
		model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone); err != nil {
		t.Fatalf("seed incumbent art: %v", err)
	}

	seq0, _ := st.LatestChangeSeq(ctx)
	if _, err := st.EditManyFields(ctx, []model.PID{pidA1, pidA2}, map[string]string{"album": "Two"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("rename onto incumbent: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1 (merged into the incumbent)", n)
	}
	if pid := scalarStr(t, st, "SELECT pid FROM album"); pid != string(bPID) {
		t.Fatalf("surviving album pid = %s, want the incumbent %s", pid, bPID)
	}
	for _, pid := range []model.PID{pidA1, pidA2} {
		if id := memberAlbumID(t, st, pid); id != bID {
			t.Errorf("member %s album = %d, want the incumbent %d", pid, id, bID)
		}
	}
	if got := scalarStr(t, st, `SELECT GROUP_CONCAT(title || ' ' || (SELECT COUNT(*) FROM album al WHERE al.release_group_id = rg.id), ', ')
		FROM (SELECT * FROM release_group ORDER BY title) rg`); got != "One 0, Two 1" {
		t.Fatalf("release groups = %q, want the one the album left kept without it", got)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_curation WHERE entity_type='album' AND entity_id=?", bID); n != 1 {
		t.Errorf("incumbent curation rows = %d, want 1", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM art_map WHERE entity_type='album' AND entity_id=? AND role='front'", bID); n != 1 {
		t.Errorf("incumbent art rows = %d, want 1", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM change_log WHERE seq>? AND entity_type='album' AND entity_pid=? AND op=?",
		seq0, string(aPID), string(model.OpDelete)); n != 1 {
		t.Errorf("loser OpDelete deltas = %d, want 1", n)
	}
	assertVerifyClean(t, st)
}

// TestEditItemsFieldsNonUniformAlbumCarries: per-item maps with two different target
// titles fail the uniformity check, so the pre-pass falls back to the split. The old
// row still drains, though, and the scan-side reconciliation carries it onto the last
// member's new album: the edit never moved a file, so both keys name the same folder.
func TestEditItemsFieldsNonUniformAlbumCarries(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")
	albPID := albumPID(t, st)

	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{
		{ItemPID: pids[0], Fields: map[string]string{"album": "Beta"}},
		{ItemPID: pids[1], Fields: map[string]string{"album": "Gamma"}},
	}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want 2 (one per target title, no ghost)", n)
	}
	if pid := scalarStr(t, st, "SELECT pid FROM album WHERE id=?", albumID); pid != string(albPID) {
		t.Fatalf("carried album pid = %s, want kept %s", pid, albPID)
	}
	if id := memberAlbumID(t, st, pids[1]); id != albumID {
		t.Errorf("last edited member sits on album %d, want the carried %d", id, albumID)
	}
	if a, b := memberAlbumID(t, st, pids[0]), memberAlbumID(t, st, pids[1]); a == b {
		t.Errorf("members share album %d, want distinct", a)
	}
	wantRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "Gamma")
	wantKey := identity.AlbumKey("", wantRGKey, 0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != wantKey {
		t.Errorf("carried album match_key = %q, want %q", k, wantKey)
	}
	assertVerifyClean(t, st)
}

// TestEditSkipLockedMemberBreaksAllMembers: a skipped (locked) member is not a
// participant, so the all-members condition fails and the edited members split off
// while the locked one keeps the old entity.
func TestEditSkipLockedMemberBreaksAllMembers(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")
	key0 := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID)

	if err := st.LockFields(ctx, pids[1], model.Attribution{}, "album"); err != nil {
		t.Fatalf("lock: %v", err)
	}
	res, err := st.EditManyFields(ctx, pids, map[string]string{"album": "Renamed"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, true)
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if len(res.Skipped) != 1 || res.Skipped[0] != pids[1] {
		t.Fatalf("skipped = %v, want [%s]", res.Skipped, pids[1])
	}
	if id := memberAlbumID(t, st, pids[1]); id != albumID {
		t.Errorf("locked member album = %d, want kept %d", id, albumID)
	}
	if id := memberAlbumID(t, st, pids[0]); id == albumID {
		t.Errorf("edited member still on the old album (should have split)")
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != key0 {
		t.Errorf("old album match_key = %q, want unchanged %q", k, key0)
	}
	assertVerifyClean(t, st)
}

// TestEditRenameAlongsideGenre: a rename combined with a genre edit renames in place
// while the genre links and rollups flow through the unchanged per-item path.
func TestEditRenameAlongsideGenre(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")

	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "Renamed", "genre": "Jazz"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != albumID {
		t.Fatalf("album id changed")
	}
	if title := scalarStr(t, st, "SELECT title FROM album"); title != "Renamed" {
		t.Fatalf("album title = %q, want Renamed", title)
	}
	for _, pid := range pids {
		if n := scalarInt(t, st, `SELECT COUNT(*) FROM item_genre ig
			JOIN genre g ON g.id = ig.genre_id
			JOIN playable_item pi ON pi.id = ig.item_id
			WHERE pi.pid=? AND g.name='Jazz'`, string(pid)); n != 1 {
			t.Errorf("member %s Jazz links = %d, want 1", pid, n)
		}
	}
	assertVerifyClean(t, st)
}

// TestEditVirtualCueRipRenames: the pre-pass sees CUE-carved virtual tracks like any
// other members. Editing the album on all of them renames in place; editing one
// splits as today.
func TestEditVirtualCueRipRenames(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	windows := [][2]int64{{0, 300}, {300, 600}}
	tracks := make([]model.VirtualTrack, len(windows))
	for i, w := range windows {
		n := i + 1
		title := "VT" + string(rune('0'+n))
		tracks[i] = model.VirtualTrack{
			Item: model.PlayableItem{
				Kind: model.KindTrack, State: model.StatePresent,
				Title:       title,
				IdentityKey: identity.VirtualTrackKey("ve", n, w[0]),
			},
			Track:       model.Track{Artist: "Rip Artist", AlbumArtist: "Rip Artist", Album: "Rip Album", TrackNo: n},
			StartFrames: w[0], EndFrames: w[1],
		}
	}
	if _, err := st.PutScannedVirtualTracks(ctx, model.PutScannedVirtualTracksInput{
		LibraryID: lib.ID,
		File: model.File{
			Path: []byte("/lib/rip.flac"), DisplayPath: "/lib/rip.flac", RelPath: []byte("rip.flac"),
			Kind: model.FileAudio, Size: 4, MTimeNS: 1,
			ContentHash: "vc", EssenceHash: "ve", DurationMS: 8000, ScanState: model.ScanIndexed,
		},
		Tracks: tracks,
	}); err != nil {
		t.Fatalf("put vtracks: %v", err)
	}
	pids := []model.PID{
		model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='VT1'")),
		model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='VT2'")),
	}
	albumID := scalarInt(t, st, "SELECT id FROM album")

	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "Rip Renamed"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("rename all: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1 (renamed in place)", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != albumID {
		t.Fatalf("album id changed")
	}
	if title := scalarStr(t, st, "SELECT title FROM album"); title != "Rip Renamed" {
		t.Fatalf("album title = %q, want Rip Renamed", title)
	}

	if err := st.EditItemField(ctx, pids[0], "album", "Solo",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit one: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want 2 (single-member edit splits)", n)
	}
	if id := memberAlbumID(t, st, pids[1]); id != albumID {
		t.Errorf("unedited vtrack album = %d, want kept %d", id, albumID)
	}
	assertVerifyClean(t, st)
}

// TestEditMBIDAlbumDisplayRefresh: on an mbid-keyed album a whole-set title edit
// cannot move the key, so it refreshes the display columns on the kept row.
func TestEditMBIDAlbumDisplayRefresh(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const rgMBID = "44444444-4444-4444-4444-444444444444"
	const relMBID = "55555555-5555-5555-5555-555555555555"
	for i, title := range []string{"M1", "M2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/1" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One",
			year: 2001, mbReleaseGroup: rgMBID, mbRelease: relMBID,
		})
	}
	pids := []model.PID{
		model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='M1'")),
		model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='M2'")),
	}
	albumID := scalarInt(t, st, "SELECT id FROM album")

	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "Fresh Title"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != albumID {
		t.Fatalf("album id changed")
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != "mbid:"+relMBID {
		t.Fatalf("album match_key = %q, want the mbid key kept", k)
	}
	if title := scalarStr(t, st, "SELECT title FROM album"); title != "Fresh Title" {
		t.Fatalf("album title = %q, want Fresh Title", title)
	}
	// The mbid-keyed release group cannot move its key either, so the whole-set
	// rename refreshes its display title the same way.
	if title := scalarStr(t, st, "SELECT title FROM release_group"); title != "Fresh Title" {
		t.Fatalf("rg title = %q, want Fresh Title", title)
	}
	assertVerifyClean(t, st)
}

// TestEditArtistWholeSetRenamesInPlace: when every reference to an artist moves at
// once to one new primary name, the artist row is rewritten in place, and its curation,
// a hand-set id, star, and RG primary pointer all survive. The edit keeps no alias of
// the name the items left.
func TestEditArtistWholeSetRenamesInPlace(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
		title: "S", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S'"))
	artistID := scalarInt(t, st, "SELECT id FROM artist")
	artPID := model.PID(scalarStr(t, st, "SELECT pid FROM artist"))
	rgID := scalarInt(t, st, "SELECT id FROM release_group")

	if _, err := st.EditEntityFields(ctx, model.MergeArtist, artPID,
		map[string]string{"mbid": "66666666-6666-6666-6666-666666666666"},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("seed curation: %v", err)
	}
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, artPID, true, nil); err != nil {
		t.Fatalf("seed star: %v", err)
	}
	if _, err := st.wdb().ExecContext(ctx, `INSERT INTO entity_enrichment(entity_type, entity_id, provider, matched, mbid, enriched_at)
		VALUES ('artist', ?, 'musicbrainz', 0, NULL, 1)`, artistID); err != nil {
		t.Fatalf("seed marker: %v", err)
	}

	seq0, _ := st.LatestChangeSeq(ctx)
	if err := st.EditItemFields(ctx, pid, map[string]string{"artist": "Beta", "album_artist": "Beta"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 1 {
		t.Fatalf("artist rows = %d, want 1 (renamed in place)", n)
	}
	var name, matchKey, gotPID string
	if err := st.rdb().QueryRowContext(ctx, "SELECT name, match_key, pid FROM artist WHERE id=?", artistID).
		Scan(&name, &matchKey, &gotPID); err != nil {
		t.Fatalf("read artist: %v", err)
	}
	if name != "Beta" || matchKey != identity.MatchKey("Beta") || gotPID != string(artPID) {
		t.Fatalf("artist = %q/%q/%s, want Beta with kept pid %s", name, matchKey, gotPID, artPID)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM artist_alias WHERE artist_id=? AND name='Alpha' AND is_primary=0", artistID); n != 0 {
		t.Errorf("alias rows = %d, want none: an edit of the items keeps no alias of the name they left", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_play_state WHERE entity_type='artist' AND entity_id=? AND starred_at IS NOT NULL", artistID); n != 1 {
		t.Errorf("star rows = %d, want 1", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_curation WHERE entity_type='artist' AND entity_id=? AND field='mbid' AND locked=1", artistID); n != 1 {
		t.Errorf("curation rows = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT primary_artist_id FROM release_group WHERE id=?", rgID); id != artistID {
		t.Errorf("rg primary = %d, want still %d", id, artistID)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='artist' AND entity_id=?", artistID); n != 0 {
		t.Errorf("unmatched artist marker rows = %d, want 0 (rename re-queues)", n)
	}
	if n := changeCount(t, st, seq0, "artist", model.OpUpdate); n != 1 {
		t.Errorf("artist updates = %d, want 1", n)
	}
	for _, op := range []model.ChangeOp{model.OpCreate, model.OpDelete} {
		if n := changeCount(t, st, seq0, "artist", op); n != 0 {
			t.Errorf("artist %s deltas = %d, want 0", op, n)
		}
	}
	if v, _ := st.ItemByPID(ctx, pid); v.Artist != "Beta" {
		t.Errorf("denormalized artist = %q, want Beta", v.Artist)
	}
	assertVerifyClean(t, st)
}

// TestEditArtistEmptyAlbumArtistMovesWholeChain pins the anchor-fallback finding: with
// a blank album_artist the release group anchors on the credited artist, so editing
// artist alone renames the artist, the release group, and the album in place.
func TestEditArtistEmptyAlbumArtistMovesWholeChain(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/one/01.flac", essence: "e1", content: "c1",
		title: "S", artist: "Alpha", album: "One", year: 2001,
	})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S'"))
	artistID := scalarInt(t, st, "SELECT id FROM artist")
	rgID := scalarInt(t, st, "SELECT id FROM release_group")
	albumID := scalarInt(t, st, "SELECT id FROM album")
	if _, err := st.wdb().ExecContext(ctx, `INSERT INTO entity_enrichment(entity_type, entity_id, provider, matched, mbid, enriched_at)
		VALUES ('artist', ?, 'musicbrainz', 1, NULL, 1)`, artistID); err != nil {
		t.Fatalf("seed marker: %v", err)
	}

	if err := st.EditItemField(ctx, pid, "artist", "Beta",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 1 {
		t.Fatalf("artist rows = %d, want 1", n)
	}
	if name := scalarStr(t, st, "SELECT name FROM artist WHERE id=?", artistID); name != "Beta" {
		t.Fatalf("artist name = %q, want Beta", name)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("rg rows = %d, want 1", n)
	}
	wantRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Beta"), "One")
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", rgID); k != wantRGKey {
		t.Fatalf("rg match_key = %q, want %q", k, wantRGKey)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != albumID {
		t.Fatalf("album id changed")
	}
	// The artist holds no id, so the match it holds was made on the name the edit left,
	// and it goes with that name: the new one is asked again.
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='artist' AND entity_id=?", artistID); n != 0 {
		t.Errorf("artist marker rows = %d, want the old name's match given up", n)
	}
	assertVerifyClean(t, st)
}

// TestEditArtistOntoATakenNameKeepsTheArtist: a whole-set edit onto a name another artist
// row already owns credits the items to that one and leaves the old artist as it was, star and
// all, with one delta that says it has lost them.
func TestEditArtistOntoATakenNameKeepsTheArtist(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/b/01.flac", essence: "e2", content: "c2",
		title: "S2", artist: "Beta", albumArt: "Beta", album: "Other", year: 2002,
	})
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S1'"))
	alphaPID := entityPID(t, st, "artist", "Alpha")
	betaID := scalarInt(t, st, "SELECT id FROM artist WHERE name='Beta'")
	betaPID := entityPID(t, st, "artist", "Beta")
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, alphaPID, true, nil); err != nil {
		t.Fatalf("seed star: %v", err)
	}

	seq0, _ := st.LatestChangeSeq(ctx)
	if err := st.EditItemFields(ctx, pid1, map[string]string{"artist": "Beta", "album_artist": "Beta"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 2 {
		t.Fatalf("artist rows = %d, want 2", n)
	}
	if got := entityPID(t, st, "artist", "Alpha"); got != alphaPID {
		t.Fatalf("Alpha = %s, want %s kept", got, alphaPID)
	}
	if id := scalarInt(t, st, `SELECT t.artist_id FROM track t
		JOIN playable_item pi ON pi.id=t.item_id WHERE pi.pid=?`, string(pid1)); id != betaID {
		t.Errorf("track artist = %d, want %s, %d", id, betaPID, betaID)
	}
	if got := scalarStr(t, st, `SELECT GROUP_CONCAT(a.name) FROM entity_play_state es JOIN artist a ON a.id = es.entity_id
		WHERE es.entity_type='artist' AND es.starred_at IS NOT NULL`); got != "Alpha" {
		t.Errorf("starred artists = %q, want Alpha alone", got)
	}
	if got := scalarStr(t, st, "SELECT COALESCE(GROUP_CONCAT(op), '') FROM change_log WHERE seq>? AND entity_type='artist' AND entity_pid=?",
		seq0, string(alphaPID)); got != string(model.OpUpdate) {
		t.Errorf("Alpha's deltas = %q, want one update", got)
	}
	assertVerifyClean(t, st)
}

// TestEditArtistRetainedAsFeatureSplits: a rename whose new credit still names the
// old artist ("Alpha" to "Beta feat. Alpha") must not rename Alpha, whose curation
// belongs to the still-referenced featured credit; the primary forks off as today.
func TestEditArtistRetainedAsFeatureSplits(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/one/01.flac", essence: "e1", content: "c1",
		title: "S", artist: "Alpha", album: "One", year: 2001,
	})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S'"))
	alphaPID := entityPID(t, st, "artist", "Alpha")

	if err := st.EditItemField(ctx, pid, "artist", "Beta feat. Alpha",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 2 {
		t.Fatalf("artist rows = %d, want 2 (Alpha kept, Beta created)", n)
	}
	if pid := entityPID(t, st, "artist", "Alpha"); pid != alphaPID {
		t.Fatalf("Alpha pid = %s, want kept %s", pid, alphaPID)
	}
	betaID := scalarInt(t, st, "SELECT id FROM artist WHERE name='Beta'")
	if id := scalarInt(t, st, `SELECT t.artist_id FROM track t
		JOIN playable_item pi ON pi.id=t.item_id WHERE pi.pid=?`, string(pid)); id != betaID {
		t.Errorf("track primary artist = %d, want Beta %d", id, betaID)
	}
	if n := scalarInt(t, st, `SELECT COUNT(*) FROM item_contributor ic
		JOIN artist a ON a.id=ic.artist_id WHERE a.name='Alpha' AND ic.role='artist'`); n != 1 {
		t.Errorf("Alpha featured credit rows = %d, want 1", n)
	}
	assertVerifyClean(t, st)
}

// TestEditArtistOutsideReferenceBlocks: an item outside the batch that is by the artist too, here
// as a guest, keeps the artist referenced, so the rename falls back to split and the old artist
// survives. One they only produced does not (TestAnArtistKeepsWhoTheyAreThroughARename).
func TestEditArtistOutsideReferenceBlocks(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/b/01.flac", essence: "e2", content: "c2",
		title: "S2", artist: "Other; Alpha", albumArt: "Other", album: "Two", year: 2002,
	})
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S1'"))
	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S2'"))
	alphaPID := entityPID(t, st, "artist", "Alpha")

	if err := st.EditItemFields(ctx, pid1, map[string]string{"artist": "Beta", "album_artist": "Beta"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}

	// Alpha survives under its old name; Beta is a fresh row (split, not rename).
	if pid := entityPID(t, st, "artist", "Alpha"); pid != alphaPID {
		t.Fatalf("Alpha pid = %s, want kept %s", pid, alphaPID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name='Beta'"); n != 1 {
		t.Fatalf("Beta rows = %d, want 1", n)
	}
	if n := scalarInt(t, st, `SELECT COUNT(*) FROM item_contributor ic
		JOIN artist a ON a.id=ic.artist_id
		JOIN playable_item pi ON pi.id=ic.item_id
		WHERE a.name='Alpha' AND ic.role='artist' AND pi.pid=?`, string(pid2)); n != 1 {
		t.Errorf("guest credit rows = %d, want the credit still on Alpha", n)
	}
	assertVerifyClean(t, st)
}

// TestEditBatchSecondaryCreditMovesWithItsField: an artist credited as a second name on
// a batch item moves with that item's artist edit, because the edit rewrites the whole
// credit rather than the primary alone. Guest holds the second credit on S1 and the only
// credit on S2, both of which this batch rewrites, so every reference moves and Guest
// renames in place instead of forking a fresh row and leaving a ghost behind.
func TestEditBatchSecondaryCreditMovesWithItsField(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "Alpha; Guest", albumArt: "Alpha", album: "One", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/b/01.flac", essence: "e2", content: "c2",
		title: "S2", artist: "Guest", albumArt: "Guest", album: "Two", year: 2002,
	})
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S1'"))
	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S2'"))
	guestID := entityIDByCol(t, st, "artist", "name", "Guest")
	guestPID := entityPID(t, st, "artist", "Guest")

	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{
		{ItemPID: pid1, Fields: map[string]string{"artist": "Alpha; Guest2"}},
		{ItemPID: pid2, Fields: map[string]string{"artist": "Guest2", "album_artist": "Guest2"}},
	}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 2 {
		t.Fatalf("artist rows = %d, want 2 (Alpha kept, Guest renamed in place)", n)
	}
	var name, gotPID string
	if err := st.rdb().QueryRowContext(ctx, "SELECT name, pid FROM artist WHERE id=?", guestID).
		Scan(&name, &gotPID); err != nil {
		t.Fatalf("read Guest: %v", err)
	}
	if name != "Guest2" || gotPID != string(guestPID) {
		t.Fatalf("Guest = %q/%s, want Guest2 with kept pid %s", name, gotPID, guestPID)
	}
	if id := entityIDByCol(t, st, "artist", "name", "Guest2"); id != guestID {
		t.Fatalf("Guest2 id = %d, want the renamed row %d rather than a fresh one", id, guestID)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM artist_alias WHERE artist_id=? AND name='Guest' AND is_primary=0", guestID); n != 0 {
		t.Errorf("alias rows = %d, want none: an edit of the items keeps no alias of the name they left", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name='Guest'"); n != 0 {
		t.Errorf("rows still named Guest = %d, want none left behind", n)
	}
	assertVerifyClean(t, st)
}

// TestEditAlbumRenameUnderMultiBackedRG: when the old release group backs another
// album, it keeps that album (no ghost) and the renamed album moves under a
// found-or-created new release group.
func TestEditAlbumRenameUnderMultiBackedRG(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	// Two editions of "One" under one release group (same rg key, different album
	// keys through the folder).
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/b/01.flac", essence: "e2", content: "c2",
		title: "S2", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2002,
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("rg rows = %d, want 1", n)
	}
	rgID := scalarInt(t, st, "SELECT id FROM release_group")
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S1'"))
	album1 := memberAlbumID(t, st, pid1)

	seq0, _ := st.LatestChangeSeq(ctx)
	if err := st.EditItemField(ctx, pid1, "album", "Two",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 2 {
		t.Fatalf("rg rows = %d, want 2 (new group created, old one kept)", n)
	}
	// The album said so twice: once for the group repoint (its membership is
	// readable state a delta consumer must refetch on) and once for the key rewrite.
	if n := changeCount(t, st, seq0, "album", model.OpUpdate); n != 2 {
		t.Errorf("album updates = %d, want 2 (repoint plus key rewrite)", n)
	}
	if id := memberAlbumID(t, st, pid1); id != album1 {
		t.Fatalf("album id = %d, want kept %d (renamed in place)", id, album1)
	}
	newRG := scalarInt(t, st, "SELECT release_group_id FROM album WHERE id=?", album1)
	if newRG == rgID {
		t.Fatalf("renamed album still under the old rg")
	}
	if title := scalarStr(t, st, "SELECT title FROM album WHERE id=?", album1); title != "Two" {
		t.Fatalf("album title = %q, want Two", title)
	}
	// The old group keeps the other edition.
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE release_group_id=?", rgID); n != 1 {
		t.Errorf("old rg albums = %d, want 1", n)
	}
	assertVerifyClean(t, st)
}

// TestEditAlbumRenameMovesWholeMultiAlbumRG: a set split across two folders that are
// not disc folders is two album rows under one release group, and a batch renaming every
// track of both moves the whole group in place. A per-album walk would have the first
// fork the group off to a fresh pid and the second then merge the original into it,
// destroying the pid the pre-pass exists to preserve.
func TestEditAlbumRenameMovesWholeMultiAlbumRG(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for _, d := range []struct{ folder, essence, title string }{
		{"d1", "m1", "D1T1"}, {"d1", "m2", "D1T2"}, {"d2", "m3", "D2T1"}, {"d2", "m4", "D2T2"},
	} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/" + d.folder + "/" + d.essence + ".flac", essence: d.essence, content: d.essence,
			title: d.title, artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
		})
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want 2 (one per folder)", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("rg rows = %d, want 1", n)
	}
	rgID := scalarInt(t, st, "SELECT id FROM release_group")
	rgPID := scalarStr(t, st, "SELECT pid FROM release_group")
	albumIDs := []int{
		scalarInt(t, st, "SELECT MIN(id) FROM album"),
		scalarInt(t, st, "SELECT MAX(id) FROM album"),
	}
	var pids []model.PID
	for _, title := range []string{"D1T1", "D1T2", "D2T1", "D2T2"} {
		pids = append(pids, model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title=?", title)))
	}

	seq0, _ := st.LatestChangeSeq(ctx)
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"album": "Renamed"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("rg rows = %d, want 1 (renamed in place)", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM release_group"); id != rgID {
		t.Fatalf("rg id = %d, want kept %d", id, rgID)
	}
	if pid := scalarStr(t, st, "SELECT pid FROM release_group"); pid != rgPID {
		t.Fatalf("rg pid changed")
	}
	wantRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "Renamed")
	if k := scalarStr(t, st, "SELECT match_key FROM release_group"); k != wantRGKey {
		t.Fatalf("rg match_key = %q, want %q", k, wantRGKey)
	}
	if title := scalarStr(t, st, "SELECT title FROM release_group"); title != "Renamed" {
		t.Fatalf("rg title = %q, want Renamed", title)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want the same 2", n)
	}
	for _, id := range albumIDs {
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE id=? AND title='Renamed'", id); n != 1 {
			t.Errorf("album %d not renamed in place", id)
		}
	}
	for _, op := range []model.ChangeOp{model.OpCreate, model.OpDelete} {
		if n := changeCount(t, st, seq0, "release_group", op); n != 0 {
			t.Errorf("rg %s deltas = %d, want 0", op, n)
		}
	}
	assertVerifyClean(t, st)
}

// TestEditRenameWithAReDatedMemberKeepsChainInPlace: a batch that renames the whole
// set's artist while re-dating one member renames the artist, the release group and the
// album in place, since the year keys none of them. It used to split the album by year,
// and before the batch-level RG stage that non-uniformity vetoed the whole chain after
// the artist had already committed, leaving a ghost group double-counted in the
// artist's rollup.
func TestEditRenameWithAReDatedMemberKeepsChainInPlace(t *testing.T) {
	t.Parallel()
	st, _, pids := renameFixture(t)
	ctx := context.Background()
	artistID := scalarInt(t, st, "SELECT id FROM artist")
	rgID := scalarInt(t, st, "SELECT id FROM release_group")
	albumID := scalarInt(t, st, "SELECT id FROM album")

	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{
		{ItemPID: pids[0], Fields: map[string]string{"artist": "Beta", "album_artist": "Beta", "year": "1999"}},
		{ItemPID: pids[1], Fields: map[string]string{"artist": "Beta", "album_artist": "Beta"}},
	}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 1 {
		t.Fatalf("artist rows = %d, want 1 (renamed in place)", n)
	}
	if name := scalarStr(t, st, "SELECT name FROM artist WHERE id=?", artistID); name != "Beta" {
		t.Fatalf("artist name = %q, want Beta", name)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("rg rows = %d, want 1 (renamed in place, no fork)", n)
	}
	wantRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Beta"), "One")
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", rgID); k != wantRGKey {
		t.Fatalf("rg match_key = %q, want %q", k, wantRGKey)
	}
	// Both members stay on the one album, renamed in place under the renamed group.
	for _, pid := range pids {
		if id := memberAlbumID(t, st, pid); id != albumID {
			t.Errorf("member %s album = %d, want the renamed %d", pid, id, albumID)
		}
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1 (renamed in place, no split)", n)
	}
	wantKey := identity.AlbumKey("", wantRGKey, 0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != wantKey {
		t.Errorf("album match_key = %q, want %q", k, wantKey)
	}
	assertVerifyClean(t, st)
}

// TestEditConflictingAnchorsBlockArtistRename: two album groups under one release
// group where one group's anchors are not even internally uniform must veto the
// artist rename deterministically, rather than letting map iteration order decide
// whether an earlier group's uniform value stands.
func TestEditConflictingAnchorsBlockArtistRename(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for _, d := range []struct{ folder, essence, title string }{
		{"d1", "c1", "A1T1"}, {"d2", "c2", "A2T1"}, {"d2", "c3", "A2T2"},
	} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/One/" + d.folder + "/" + d.essence + ".flac", essence: d.essence, content: d.essence,
			title: d.title, artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
		})
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want 2", n)
	}
	alphaPID := entityPID(t, st, "artist", "Alpha")
	p1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='A1T1'"))
	p2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='A2T1'"))
	p3 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='A2T2'"))

	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{
		{ItemPID: p1, Fields: map[string]string{"artist": "Beta", "album_artist": "Beta"}},
		{ItemPID: p2, Fields: map[string]string{"artist": "Beta", "album_artist": "Beta"}},
		{ItemPID: p3, Fields: map[string]string{"artist": "Beta", "album_artist": "Gamma"}},
	}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("edit: %v", err)
	}

	// Alpha survives under its old name and pid: the second group's non-uniform
	// anchors blocked the release-group reference check.
	if pid := entityPID(t, st, "artist", "Alpha"); pid != alphaPID {
		t.Fatalf("Alpha pid = %s, want kept %s", pid, alphaPID)
	}
	assertVerifyClean(t, st)
}

// TestEditRetitleKeepsMergedAnchorSpelling: after a merge the member columns still
// spell the loser's name while the entity spells the survivor's, and a whole-set edit
// of another keying field must not rename the survivor back to the column value
// through the vacuously-passing coverage checks. The anchor pair fires only when the
// edit moved the anchor.
func TestEditRetitleKeepsMergedAnchorSpelling(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	// The survivor's only reference is the merged compilation itself: two loose
	// tracks create the entity (no album, so no chain), then a non-uniform batch
	// moves both credits away, which is the split path and leaves the ghost (a
	// uniform whole-set edit would rename it in place instead).
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/loose/t0.flac", essence: "t0", content: "t0",
		title: "T0", artist: "The Beatles",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/loose/t1.flac", essence: "t1", content: "t1",
		title: "T1", artist: "The Beatles",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/comp/01.flac", essence: "k1", content: "k1",
		title: "K1", artist: "Someone1", albumArt: "Beatles", album: "Comp", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/comp/02.flac", essence: "k2", content: "k2",
		title: "K2", artist: "Someone2", albumArt: "Beatles", album: "Comp", year: 2001,
	})
	p0 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T0'"))
	pl1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{
		{ItemPID: p0, Fields: map[string]string{"artist": "Unrelated1"}},
		{ItemPID: pl1, Fields: map[string]string{"artist": "Unrelated2"}},
	}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("orphan the survivor: %v", err)
	}
	survivorPID := entityPID(t, st, "artist", "The Beatles")
	loserPID := entityPID(t, st, "artist", "Beatles")
	if _, err := st.MergeEntity(ctx, model.MergeArtist, survivorPID, loserPID); err != nil {
		t.Fatalf("merge: %v", err)
	}

	seq0, _ := st.LatestChangeSeq(ctx)
	p1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='K1'"))
	p2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='K2'"))
	if _, err := st.EditManyFields(ctx, []model.PID{p1, p2}, map[string]string{"album": "Comp II"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("retitle: %v", err)
	}

	// The survivor keeps its spelling and pid: no pair fired, so the pre-pass never
	// renamed it back to the column value, and the per-item loop finds it through the
	// spelling the merge folded into it.
	if pid := entityPID(t, st, "artist", "The Beatles"); pid != survivorPID {
		t.Fatalf("survivor pid = %s, want kept %s", pid, survivorPID)
	}
	if n := changeCount(t, st, seq0, "artist", model.OpUpdate); n != 0 {
		t.Errorf("artist updates = %d, want 0 (a retitle renames no artist)", n)
	}
	assertVerifyClean(t, st)
}

// TestEditArtistCaseOnlyRespellKeepsMarker: a whole-set respelling that folds to the
// same match key refreshes the display name but keeps the unmatched enrichment
// marker, since MatchKey folds exactly what the MusicBrainz search is insensitive
// to and re-queueing would burn a rate-limited lookup on the same non-match.
func TestEditArtistCaseOnlyRespellKeepsMarker(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/one/01.flac", essence: "e1", content: "c1",
		title: "S", artist: "alpha", albumArt: "alpha", album: "One", year: 2001,
	})
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S'"))
	artistID := scalarInt(t, st, "SELECT id FROM artist")
	if _, err := st.wdb().ExecContext(ctx, `INSERT INTO entity_enrichment(entity_type, entity_id, provider, matched, mbid, enriched_at)
		VALUES ('artist', ?, 'musicbrainz', 0, NULL, 1)`, artistID); err != nil {
		t.Fatalf("seed marker: %v", err)
	}

	seq0, _ := st.LatestChangeSeq(ctx)
	if err := st.EditItemFields(ctx, pid, map[string]string{"artist": "ALPHA", "album_artist": "ALPHA"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}

	if name := scalarStr(t, st, "SELECT name FROM artist WHERE id=?", artistID); name != "ALPHA" {
		t.Fatalf("artist name = %q, want the respelled ALPHA", name)
	}
	if n := changeCount(t, st, seq0, "artist", model.OpUpdate); n != 1 {
		t.Errorf("artist updates = %d, want 1", n)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='artist' AND entity_id=? AND matched=0", artistID); n != 1 {
		t.Errorf("unmatched marker rows = %d, want 1 (a same-key respell is not new search evidence)", n)
	}
	assertVerifyClean(t, st)
}

// TestEditRenamesAGroupPastAMemberlessAlbum: a batch covering every track of a group renames
// the group in place even when an album under it holds no tracks, rather than moving the
// album under a new group and stranding the old one with its pid and attachments.
func TestEditRenamesAGroupPastAMemberlessAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Album/01.flac", essence: "e1", content: "c1", title: "One",
		artist: "Band", album: "Album"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Album 2/02.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Band", album: "Album"})
	group := rgPIDOf(t, st, "Band", "Album")
	leaveMemberless(t, st, "Two")
	one := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'One'"))

	if _, err := st.EditManyFields(ctx, []model.PID{one}, map[string]string{"album": "Renamed"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("retitle: %v", err)
	}
	if got := rgPIDOf(t, st, "Band", "Renamed"); got != group {
		t.Errorf("group under the new title = %s, want the original %s renamed in place", got, group)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Errorf("release groups = %d, want the one, not a new row beside it", n)
	}
	assertVerifyClean(t, st)
}

// identifiedArtist gives an artist what a match leaves on it, an id with its identity
// marker, a sort name and an alias from the lookup and a fetched front, and what a user
// leaves, a star and a spelling an earlier merge kept. It returns the artist's row id.
func identifiedArtist(t *testing.T, st *Store, name, mbid string) int64 {
	t.Helper()
	ctx := context.Background()
	pid, id := entityPIDByCol(t, st, "artist", "name", name), entityIDByCol(t, st, "artist", "name", name)
	if err := st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{ArtistID: id, PID: pid, Matched: true, MBID: mbid,
		SortName: name + ", The", Aliases: []string{name + " Band"}}); err != nil {
		t.Fatalf("enrich %s: %v", name, err)
	}
	if err := st.ApplyArtistArtBackfill(ctx, model.ArtistArtBackfill{ArtistID: id, PID: pid,
		Art: rgEnrichArt(name + "-front"), Front: model.ArtHalf{Asked: true, Provider: "fanart"}}); err != nil {
		t.Fatalf("fetch %s's front: %v", name, err)
	}
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, pid, true, nil); err != nil {
		t.Fatalf("star %s: %v", name, err)
	}
	if _, err := st.wdb().ExecContext(ctx, `INSERT INTO artist_alias(artist_id, name, sort_key, is_primary, source)
		VALUES (?, ?, ?, 0, '')`, id, name+" Kept", model.SortKey(name+" Kept")); err != nil {
		t.Fatalf("keep a spelling: %v", err)
	}
	if n := artRows(t, st, model.ArtArtist, id); n != 1 {
		t.Fatalf("fixture: %s holds %d pictures, want the fetched front", name, n)
	}
	return id
}

// artistStarred reports whether an artist row holds a star.
func artistStarred(t *testing.T, st *Store, id int64) bool {
	t.Helper()
	return scalarInt(t, st, `SELECT COUNT(*) FROM entity_play_state
		WHERE entity_type = 'artist' AND entity_id = ? AND starred_at IS NOT NULL`, id) == 1
}

// TestARecreditOntoAStandingArtistLeavesTheIdentityBehind: re-crediting every reference
// of a matched artist to an artist that stands leaves the one with all it has, and the other
// takes nothing of it, whichever surface said it. Credited back, the item is by the artist again.
func TestARecreditOntoAStandingArtistLeavesTheIdentityBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := model.Attribution{Source: model.SourceUser}
	const alphaMBID = "d1d1d1d1-d1d1-d1d1-d1d1-d1d1d1d1d1d1"
	for _, c := range []struct {
		name     string
		book     bool
		recredit func(t *testing.T, st *Store, item model.PID)
	}{
		{"item edit", false, func(t *testing.T, st *Store, item model.PID) {
			if err := st.EditItemFields(ctx, item, map[string]string{"artist": "Beta", "album_artist": "Beta"},
				user, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatalf("edit: %v", err)
			}
		}},
		{"credit batch", false, func(t *testing.T, st *Store, item model.PID) {
			if _, err := st.SetItemCreditsBatch(ctx, []model.ItemCreditEdit{{ItemPID: item, Role: model.RoleArtist, Names: []string{"Beta"}}},
				user, model.LockOn.By(nil), model.ForceNone, false); err != nil {
				t.Fatalf("credit batch: %v", err)
			}
		}},
		{"book author", true, func(t *testing.T, st *Store, item model.PID) {
			if err := st.EditItemFields(ctx, item, map[string]string{"author": "Beta"}, user, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatalf("edit author: %v", err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			if c.book {
				putBook(t, st, lib.ID, bookSpec{path: "/lib/Alpha/Book/book.m4b", essence: "be1", content: "bc1",
					title: "The Book", author: "Alpha"})
			} else {
				// No album artist on Alpha's track, so a credit edit moves the anchor with it.
				putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
					title: "S1", artist: "Alpha", album: "One", year: 2001})
			}
			putTrack(t, st, lib.ID, trackSpec{path: "/lib/Beta/Other/01.flac", essence: "e2", content: "c2",
				title: "S2", artist: "Beta", albumArt: "Beta", album: "Other", year: 2002})
			alpha := identifiedArtist(t, st, "Alpha", alphaMBID)
			if _, err := st.EditEntityFields(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE id = ?", alpha)),
				map[string]string{"mbid": alphaMBID}, user, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatalf("set the id by hand: %v", err)
			}
			item := model.PID(scalarStr(t, st, "SELECT pi.pid FROM playable_item pi WHERE pi.title IN ('S1', 'The Book')"))
			c.recredit(t, st, item)

			beta := entityIDByCol(t, st, "artist", "name", "Beta")
			for _, a := range []struct {
				name     string
				id       int64
				mbid     string
				pictures int
				aliases  []string
				starred  bool
			}{{"Alpha", alpha, alphaMBID, 1, []string{"Alpha Band", "Alpha Kept", "Alpha, The"}, true}, {"Beta", beta, "", 0, nil, false}} {
				if got := scalarStr(t, st, "SELECT name || ' ' || COALESCE(mbid, '') FROM artist WHERE id = ?", a.id); got != a.name+" "+a.mbid {
					t.Errorf("%s is %q now, want the id %q", a.name, got, a.mbid)
				}
				rows := map[bool]int{true: 1}[a.mbid != ""]
				if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_curation WHERE entity_type = 'artist' AND entity_id = ? AND field = 'mbid'", a.id); n != rows {
					t.Errorf("%s's mbid curation rows = %d, want %d", a.name, n, rows)
				}
				if n := artRows(t, st, model.ArtArtist, a.id); n != a.pictures {
					t.Errorf("%s's pictures = %d, want %d", a.name, n, a.pictures)
				}
				if got := artistAliasNames(t, st, a.id); !slices.Equal(got, a.aliases) {
					t.Errorf("%s's aliases = %q, want %q", a.name, got, a.aliases)
				}
				if artistStarred(t, st, a.id) != a.starred {
					t.Errorf("%s starred: %v, want %v", a.name, !a.starred, a.starred)
				}
			}
			credited := "SELECT COALESCE(t.artist_id, b.author_id) FROM playable_item pi LEFT JOIN track t ON t.item_id = pi.id LEFT JOIN book b ON b.item_id = pi.id WHERE pi.pid = ?"
			if got := int64(scalarInt(t, st, credited, string(item))); got != beta {
				t.Errorf("the item is by artist %d, want Beta, %d", got, beta)
			}
			back := map[string]string{"artist": "Alpha", "album_artist": ""}
			if c.book {
				back = map[string]string{"author": "Alpha"}
			}
			if err := st.EditItemFields(ctx, item, back, user, model.LockOn.By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
			if got := int64(scalarInt(t, st, credited, string(item))); got != alpha {
				t.Errorf("credited back, the item is by artist %d, want Alpha, %d", got, alpha)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestARecreditOntoAFreeNameGivesUpAMatchedID: re-crediting every reference of a matched
// artist to a name no artist holds renames it in place, keeping its pid, star and kept
// spelling, but gives up the id enrichment matched and what came with it, keeps no alias
// of the name the items left, and queues the artist to be decided again.
func TestARecreditOntoAFreeNameGivesUpAMatchedID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001})
	alpha := identifiedArtist(t, st, "Alpha", "d2d2d2d2-d2d2-d2d2-d2d2-d2d2d2d2d2d2")
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE id = ?", alpha))
	item := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'S1'"))
	if err := st.EditItemFields(ctx, item, map[string]string{"artist": "Gamma", "album_artist": "Gamma"},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if got := scalarStr(t, st, "SELECT pid || '/' || name FROM artist WHERE id = ?", alpha); got != string(pid)+"/Gamma" {
		t.Fatalf("artist = %s, want Gamma under the kept pid %s", got, pid)
	}
	if mbid := scalarStr(t, st, "SELECT COALESCE(mbid, '') FROM artist WHERE id = ?", alpha); mbid != "" {
		t.Errorf("mbid = %q, want the matched id given up", mbid)
	}
	if n := artRows(t, st, model.ArtArtist, alpha); n != 0 {
		t.Errorf("pictures = %d, want the fetched front taken back", n)
	}
	if got := artistAliasNames(t, st, alpha); !slices.Equal(got, []string{"Alpha Kept"}) {
		t.Errorf("aliases = %q, want only the kept spelling", got)
	}
	if !artistStarred(t, st, alpha) {
		t.Error("the star did not stay")
	}
	if target := queuedArtist(t, st, alpha); target == nil || target.MBID != "" {
		t.Errorf("queued target = %+v, want the artist with no id", target)
	}
	assertVerifyClean(t, st)
}

// TestARecreditKeepsAnIDSetByHand: an id a user set, or one a lock holds, stays on an
// artist a re-credit renames in place; a user's row naming another id than the one the
// artist holds does not count, and that id goes with its row.
func TestARecreditKeepsAnIDSetByHand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "d3d3d3d3-d3d3-d3d3-d3d3-d3d3d3d3d3d3"
	for _, c := range []struct {
		name  string
		attr  model.Attribution
		lock  model.LockChange
		moved bool // the artist's id is moved off what the row names
		kept  bool
	}{
		{"set by hand", model.Attribution{Source: model.SourceUser}, model.LockOff, false, true},
		{"locked", model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockOn, false, true},
		{"a row naming another id", model.Attribution{Source: model.SourceUser}, model.LockOff, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
				title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001})
			alpha := entityPIDByCol(t, st, "artist", "name", "Alpha")
			if _, err := st.EditEntityFields(ctx, model.MergeArtist, alpha, map[string]string{"mbid": id}, c.attr, c.lock.By(nil), model.ForceNone); err != nil {
				t.Fatalf("set the id: %v", err)
			}
			want := id
			if c.moved {
				want = "d4d4d4d4-d4d4-d4d4-d4d4-d4d4d4d4d4d4"
				if _, err := st.wdb().ExecContext(ctx, "UPDATE artist SET mbid = ? WHERE pid = ?", want, string(alpha)); err != nil {
					t.Fatal(err)
				}
			}
			item := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'S1'"))
			if err := st.EditItemFields(ctx, item, map[string]string{"artist": "Gamma", "album_artist": "Gamma"},
				model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatalf("edit: %v", err)
			}
			mbid := scalarStr(t, st, "SELECT COALESCE(mbid, '') FROM artist WHERE pid = ?", string(alpha))
			rows := scalarInt(t, st, `SELECT COUNT(*) FROM entity_curation ec JOIN artist a ON a.id = ec.entity_id
				WHERE ec.entity_type = 'artist' AND a.pid = ? AND ec.field = 'mbid'`, string(alpha))
			switch {
			case c.kept && (mbid != want || rows != 1):
				t.Errorf("mbid %q with %d curation rows, want %s kept with its row", mbid, rows, want)
			case !c.kept && (mbid != "" || rows != 0):
				t.Errorf("mbid %q with %d curation rows, want the id given up with its row", mbid, rows)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestRenameEntityCarriesTheArtistsIdentity: renaming the artist itself says it is called
// otherwise, so its id goes with it onto a name another artist holds, and in place it
// keeps its id and an alias of the name it left.
func TestRenameEntityCarriesTheArtistsIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := model.Attribution{Source: model.SourceUser}
	const alphaMBID = "d5d5d5d5-d5d5-d5d5-d5d5-d5d5d5d5d5d5"

	t.Run("onto a taken name", func(t *testing.T) {
		t.Parallel()
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
			title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001})
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Beta/Other/01.flac", essence: "e2", content: "c2",
			title: "S2", artist: "Beta", albumArt: "Beta", album: "Other", year: 2002})
		alpha := identifiedArtist(t, st, "Alpha", alphaMBID)
		if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE id = ?", alpha)),
			map[string]string{"name": "Beta"}, user, model.LockOff.By(nil), model.ForceNone); err != nil {
			t.Fatalf("rename: %v", err)
		}
		beta := entityIDByCol(t, st, "artist", "name", "Beta")
		if mbid := scalarStr(t, st, "SELECT COALESCE(mbid, '') FROM artist WHERE id = ?", beta); mbid != alphaMBID {
			t.Errorf("Beta's mbid = %q, want Alpha's carried", mbid)
		}
		if !slices.Contains(artistAliasNames(t, st, beta), "Alpha") {
			t.Errorf("Beta's aliases = %q, want Alpha's name kept", artistAliasNames(t, st, beta))
		}
		assertVerifyClean(t, st)
	})

	t.Run("in place", func(t *testing.T) {
		t.Parallel()
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
			title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001})
		alpha := identifiedArtist(t, st, "Alpha", alphaMBID)
		if _, err := st.RenameEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE id = ?", alpha)),
			map[string]string{"name": "Gamma"}, user, model.LockOff.By(nil), model.ForceNone); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if mbid := scalarStr(t, st, "SELECT COALESCE(mbid, '') FROM artist WHERE id = ?", alpha); mbid != alphaMBID {
			t.Errorf("mbid = %q, want it kept", mbid)
		}
		if got := artistAliasNames(t, st, alpha); !slices.Contains(got, "Alpha") || !slices.Contains(got, "Alpha Band") {
			t.Errorf("aliases = %q, want the old name and the lookup's kept", got)
		}
		assertVerifyClean(t, st)
	})
}

// TestARecreditOntoAFreeNameTakesBackArtFetchedByName: an artist MusicBrainz never matched
// holds a portrait a provider found by its name. A re-credit to a free name renames it in
// place, and the portrait of the old name goes with what else was matched on it.
func TestARecreditOntoAFreeNameTakesBackArtFetchedByName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001})
	alpha, id := entityPIDByCol(t, st, "artist", "name", "Alpha"), entityIDByCol(t, st, "artist", "name", "Alpha")
	if err := st.ApplyArtistArtBackfill(ctx, model.ArtistArtBackfill{ArtistID: id, PID: alpha,
		Art: rgEnrichArt("alpha-front"), Front: model.ArtHalf{Asked: true, Provider: "byname"}}); err != nil {
		t.Fatalf("fetch by name: %v", err)
	}
	item := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'S1'"))
	if err := st.EditItemFields(ctx, item, map[string]string{"artist": "Gamma", "album_artist": "Gamma"},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE id = ?", id); got != "Gamma" {
		t.Fatalf("artist = %q, want Gamma renamed in place", got)
	}
	if n := artRows(t, st, model.ArtArtist, id); n != 0 {
		t.Errorf("pictures = %d, want the old name's portrait taken back", n)
	}
	assertVerifyClean(t, st)
}

// wantSearchInStep checks that no item's search row lags what the item holds.
func wantSearchInStep(t *testing.T, st *Store) {
	t.Helper()
	if n, err := st.RebuildSearchIndex(context.Background()); err != nil || n != 0 {
		t.Errorf("search rows out of step = %d (err %v), want none", n, err)
	}
}

// TestABatchRespellsAnArtistSomeTracksSpellSoAlready: sending one spelling to all of an
// artist's tracks respells the artist, though some of them read it before the edit, and
// each track's search row names the artist as it now is.
func TestABatchRespellsAnArtistSomeTracksSpellSoAlready(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	pids := []model.PID{putTrack(t, st, lib.ID, xTrack("Beyonce", "One", "1")).ItemPID,
		putTrack(t, st, lib.ID, xTrack("Beyoncé", "One", "2")).ItemPID}
	artist := entityPID(t, st, "artist", "Beyonce")
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"artist": "Beyoncé"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE pid = ?", string(artist)); got != "Beyoncé" {
		t.Errorf("artist name = %q, want the spelling every track was sent", got)
	}
	wantSearchInStep(t, st)
	assertVerifyClean(t, st)
}

// TestAnAlbumWithADeletedTrackMovesWhole: a track deleted for good keeps its row for its
// play history and has no file, so no folder to be keyed by. It goes with the album it is
// on: a batch edit, an album rename and an artist rename all carry the album and its group
// in place, under the folder its key held, the deleted track along with the rest.
func TestAnAlbumWithADeletedTrackMovesWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name          string
		artist, title string
		move          func(st *Store, album model.PID, items []model.PID) error
	}{
		{"a batch edit", "Band", "New", func(st *Store, _ model.PID, items []model.PID) error {
			_, err := st.EditManyFields(ctx, items, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}},
		{"an album rename", "Band", "New", func(st *Store, album model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}},
		{"an artist rename", "The Band", "One", func(st *Store, _ model.PID, _ []model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Band"), map[string]string{"name": "The Band"},
				userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}},
		{"an edit of the deleted track's genre and artist", "Band", "One", func(st *Store, _ model.PID, items []model.PID) error {
			return st.EditItemFields(ctx, items[1], map[string]string{"genre": "Rock", "artist": "Band", "album": "one"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
		}},
	} {
		for _, all := range []bool{false, true} {
			t.Run(c.name+map[bool]string{true: ", every track deleted"}[all], func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				one, two := putTrack(t, st, lib.ID, xTrack("Band", "One", "1")), putTrack(t, st, lib.ID, xTrack("Band", "One", "2"))
				items, album := []model.PID{one.ItemPID, two.ItemPID}, albumPIDByItem(t, st, one.ItemPID)
				gone := []*model.ScanItemResult{two}
				if all {
					gone = append(gone, one)
				}
				for _, r := range gone {
					if _, err := st.DetachFile(ctx, r.FilePID, model.ArchivePermanent, ""); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.move(st, album, items); err != nil {
					t.Fatalf("move: %v", err)
				}
				wantOneAlbum(t, st, album, items, 1, 1)
				want := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey(c.artist), c.title), 0, "/lib/One")
				if got := scalarStr(t, st, "SELECT match_key FROM album"); got != want {
					t.Errorf("album key = %q, want %q", got, want)
				}
				wantSearchInStep(t, st)
			})
		}
	}
}

// TestADeletedTrackFollowsAnOrganizedAlbum: a song an organize left in its folder keeps the
// album keyed on it, and once that song is deleted the folder is no file's. A rename keys the
// album by the files and takes the deleted track along rather than refusing over two folders.
func TestADeletedTrackFollowsAnOrganizedAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	one, two := putTrack(t, st, lib.ID, xTrack("Band", "One", "1")), putTrack(t, st, lib.ID, xTrack("Band", "One", "2"))
	album := albumPIDByItem(t, st, one.ItemPID)
	organizeMove(t, st, "/lib/One/1.flac", "/lib/Band/One/1.flac")
	if _, err := st.DetachFile(ctx, two.FilePID, model.ArchivePermanent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, album, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("rename: %v", err)
	}
	wantOneAlbum(t, st, album, []model.PID{one.ItemPID, two.ItemPID}, 1, 1)
	want := identity.AlbumKey("", identity.ReleaseGroupKey("", "band", "New"), 0, "/lib/Band/One")
	if got := scalarStr(t, st, "SELECT match_key FROM album"); got != want {
		t.Errorf("album key = %q, want %q, the folder its file is in", got, want)
	}
}

// TestABatchMayGiveASurvivorTheMergedName: every track of a merged artist is sent the name
// the merge retired. The track that reads it already stays as it is and the other moves,
// while the artist takes the name on its own row. Each track's search row then goes by that
// name, so nothing is found under the one no track has any more.
func TestABatchMayGiveASurvivorTheMergedName(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	pids := []model.PID{putTrack(t, st, lib.ID, xTrack("Shawn Carter", "One", "1")).ItemPID, putTrack(t, st, lib.ID, xTrack("Jay-Z", "Two", "1")).ItemPID}
	albums := []model.PID{albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[1])}
	jay := entityPID(t, st, "artist", "Jay-Z")
	if _, err := st.MergeEntity(ctx, model.MergeArtist, jay, entityPID(t, st, "artist", "Shawn Carter")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"artist": "Shawn Carter"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, st, "artist"); n != 1 || entityPID(t, st, "artist", "Shawn Carter") != jay {
		t.Errorf("artists = %d, want the survivor alone under the name sent", n)
	}
	for i, pid := range pids {
		if got := albumPIDByItem(t, st, pid); got != albums[i] {
			t.Errorf("track %d sits on album %s, want %s", i+1, got, albums[i])
		}
	}
	wantSearchInStep(t, st)
	assertVerifyClean(t, st)
}

// TestADeletedTrackHoldsNoAlbumBack: a deleted track is no part of its album, so a host that
// edits the tracks it can see moves the whole album: the batch renames it and its group in
// place with their pids, past a deleted track and past an edition deleted whole. So does a
// scan of files retagged on disk.
func TestADeletedTrackHoldsNoAlbumBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, rescan := range []bool{false, true} {
		t.Run(map[bool]string{false: "a batch edit", true: "a retag on disk"}[rescan], func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			del := func(r *model.ScanItemResult) {
				if _, err := st.DetachFile(ctx, r.FilePID, model.ArchivePermanent, ""); err != nil {
					t.Fatal(err)
				}
			}
			specs := []trackSpec{xTrack("Band", "One", "1"), xTrack("Band", "One", "2"), xTrack("Band", "One", "3"), xTrack("Band", "One", "4")}
			specs[3].path = "/lib/One Deluxe/4.flac"
			var puts []*model.ScanItemResult
			for _, s := range specs {
				puts = append(puts, putTrack(t, st, lib.ID, s))
			}
			album := albumPIDByItem(t, st, puts[0].ItemPID)
			group := scalarStr(t, st, "SELECT pid FROM release_group")
			del(puts[2])
			del(puts[3])
			visible := []model.PID{puts[0].ItemPID, puts[1].ItemPID}
			if rescan {
				for _, s := range specs[:2] {
					s.album, s.content = "New", s.content+"b"
					putTrack(t, st, lib.ID, s)
				}
			} else if _, err := st.EditManyFields(ctx, visible, map[string]string{"album": "New"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
				t.Fatal(err)
			}
			for i, pid := range visible {
				if got := albumPIDByItem(t, st, pid); got != album {
					t.Errorf("track %d sits on album %s, want %s renamed in place", i+1, got, album)
				}
			}
			if got := scalarStr(t, st, "SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?", string(album)); !rescan && got != group {
				t.Errorf("the album's group = %s, want %s renamed in place", got, group)
			}
			if got := scalarStr(t, st, "SELECT title FROM album WHERE pid = ?", string(album)); got != "New" {
				t.Errorf("album title = %q, want New", got)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAnArtistRenamedAndUndoneIsTheSameArtist: a review gives a song that states no album artist
// another artist and that name as its album artist, and undoing it clears the album artist again.
// The artist goes back to the old name in place wherever they perform the song.
func TestAnArtistRenamedAndUndoneIsTheSameArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	song := trackSpec{path: "/lib/a/01.flac", essence: "e1", content: "c1", title: "S1", artist: "Old", album: "Upload"}
	flagged := song
	flagged.compilation = true
	other := trackSpec{path: "/lib/b/01.flac", essence: "e2", content: "c2", title: "S2", artist: "Old", album: "Else"}
	theirs := trackSpec{path: "/lib/a/02.flac", essence: "e3", content: "c3", title: "S3", artist: "Else", album: "Upload", compilation: true}
	for _, c := range []struct {
		name                string
		songs               []trackSpec
		artist, albumArtist string
		undone              map[string]string
		undoneSongs         int
		want                string // whose name the first row has once it is undone, and the artists somebody is credited by
	}{
		{"plain", []trackSpec{song}, "New", "New", map[string]string{"artist": "Old", "album_artist": ""}, 1, "Old: Old"},
		{"a guest beside them", []trackSpec{song}, "New feat. Guest", "New", map[string]string{"artist": "Old", "album_artist": ""}, 1, "Old: Old"},
		{"a flagged best-of", []trackSpec{flagged}, "New", "New", map[string]string{"artist": "Old", "album_artist": ""}, 1, "Old: Old"},
		{"a flagged compilation", []trackSpec{flagged}, "New", "New", map[string]string{"artist": "Old", "album_artist": ""}, 1, "Old: Else Old Various Artists"},
		{"two songs", []trackSpec{song, other}, "New", "New", map[string]string{"artist": "Old", "album_artist": ""}, 2, "Old: Old"},
		{"one song of two", []trackSpec{song, other}, "New", "New", map[string]string{"artist": "Old", "album_artist": ""}, 1, "New: New Old"},
		{"the album artist alone", []trackSpec{song}, "New", "New", map[string]string{"album_artist": ""}, 1, "New: New"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var pids []model.PID
			for _, s := range c.songs {
				pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
			}
			if c.name == "a flagged compilation" {
				putTrack(t, st, lib.ID, theirs)
			}
			id := entityIDByCol(t, st, "artist", "name", "Old")
			edit := func(pids []model.PID, fields map[string]string) {
				t.Helper()
				var entries []model.ItemFieldEdit
				for _, pid := range pids {
					entries = append(entries, model.ItemFieldEdit{ItemPID: pid, Fields: fields})
				}
				if _, err := st.EditItemsFields(ctx, entries, model.Attribution{Source: model.SourceUser}, model.LockWrite{}, model.ForceNone, false); err != nil {
					t.Fatalf("edit: %v", err)
				}
			}
			edit(pids, map[string]string{"artist": c.artist, "album_artist": c.albumArtist})
			if got := scalarStr(t, st, "SELECT name FROM artist WHERE id = ?", id); got != "New" {
				t.Fatalf("the artist is called %q once approved, want New", got)
			}
			edit(pids[:c.undoneSongs], c.undone)
			got := scalarStr(t, st, `SELECT (SELECT name FROM artist WHERE id = ?) || ': ' || (SELECT group_concat(name, ' ' ORDER BY name) FROM artist a
				WHERE EXISTS (SELECT 1 FROM track t WHERE a.id IN (t.artist_id, t.album_artist_id)) OR EXISTS (SELECT 1 FROM item_contributor ic WHERE ic.artist_id = a.id))`, id)
			if got != c.want {
				t.Errorf("the first artist, and those credited = %q, want %q", got, c.want)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAnAlbumArtistClearedIsNobodyElse: an album artist a review gave a song by another artist is
// not that artist once it is cleared, and keeps their own row.
func TestAnAlbumArtistClearedIsNobodyElse(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	pid := putTrack(t, st, lib.ID, trackSpec{path: "/lib/a/01.flac", essence: "e1", content: "c1", title: "S1", artist: "Old", album: "Upload"}).ItemPID
	edit := func(fields map[string]string) {
		t.Helper()
		if err := st.EditItemFields(ctx, pid, fields, model.Attribution{Source: model.SourceUser}, model.LockWrite{}, model.ForceNone); err != nil {
			t.Fatalf("edit: %v", err)
		}
	}
	edit(map[string]string{"artist": "New", "album_artist": "DJ X"})
	dj := entityIDByCol(t, st, "artist", "name", "DJ X")
	edit(map[string]string{"artist": "Old", "album_artist": ""})
	if got := scalarStr(t, st, "SELECT name FROM artist WHERE id = ?", dj); got != "DJ X" {
		t.Errorf("DJ X's row is called %q once cleared", got)
	}
	if got := scalarStr(t, st, "SELECT a.name FROM track t JOIN artist a ON a.id = t.artist_id"); got != "Old" {
		t.Errorf("the song is by %q once undone, want Old", got)
	}
	assertVerifyClean(t, st)
}
