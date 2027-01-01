package sqlite

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// entityPIDByCol reads an entity's public id from a column lookup (test-only).
func entityPIDByCol(t *testing.T, st *Store, table, col, val string) model.PID {
	t.Helper()
	var pid string
	if err := st.rdb().QueryRowContext(context.Background(),
		"SELECT pid FROM "+table+" WHERE "+col+" = ?", val).Scan(&pid); err != nil {
		t.Fatalf("no %s with %s=%q: %v", table, col, val, err)
	}
	return model.PID(pid)
}

func entityIDByCol(t *testing.T, st *Store, table, col, val string) int64 {
	t.Helper()
	var id int64
	if err := st.rdb().QueryRowContext(context.Background(),
		"SELECT id FROM "+table+" WHERE "+col+" = ?", val).Scan(&id); err != nil {
		t.Fatalf("no %s with %s=%q: %v", table, col, val, err)
	}
	return id
}

func TestEditEntityAlbumIdentifiers(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "One",
		artist: "Artist", album: "Album", genre: "Rock", durationMS: 100,
	})
	albumPID := entityPIDByCol(t, st, "album", "title", "Album")

	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPID,
		map[string]string{"barcode": "036000291452", "catalog_number": "CAT-1", "label": "Indie Co"},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit album: %v", err)
	}

	var barcode, catalog, label string
	if err := st.rdb().QueryRowContext(ctx,
		"SELECT COALESCE(barcode,''), COALESCE(catalog_number,''), COALESCE(label,'') FROM album WHERE pid=?",
		string(albumPID)).Scan(&barcode, &catalog, &label); err != nil {
		t.Fatalf("read album cols: %v", err)
	}
	if barcode != "036000291452" || catalog != "CAT-1" || label != "Indie Co" {
		t.Fatalf("album identifiers not written: barcode=%q catalog=%q label=%q", barcode, catalog, label)
	}

	rows, err := st.EntityCuration(ctx, model.MergeAlbum, albumPID)
	if err != nil {
		t.Fatalf("entity curation: %v", err)
	}
	locked := map[string]bool{}
	for _, r := range rows {
		locked[r.Field] = r.Locked
	}
	for _, f := range []string{"barcode", "catalog_number", "label"} {
		if !locked[f] {
			t.Fatalf("field %q should be locked after a user edit", f)
		}
	}

	// db verify stays clean.
	rep, err := st.VerifyDerived(ctx)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !rep.Consistent() {
		t.Fatalf("db verify not consistent after entity edit: %+v", rep)
	}
}

func TestScanPopulatesAlbumIdentifiers(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	// A scanned track carries album-level release identifiers; they land on the album
	// entity, not the denormalized track row.
	in := model.PutScannedTrackInput{
		LibraryID: lib.ID,
		File: model.File{
			Path: []byte("/lib/1.flac"), DisplayPath: "/lib/1.flac", RelPath: []byte("1.flac"),
			Kind: model.FileAudio, Size: 3, MTimeNS: 1, ContentHash: "c1", EssenceHash: "e1",
			ScanState: model.ScanIndexed,
		},
		Item: model.PlayableItem{
			Kind: model.KindTrack, State: model.StatePresent, Title: "One",
			IdentityKey: "essence:e1",
		},
		Track: model.Track{
			Artist: "Artist", Album: "Album",
			Barcode: "0123456789", Label: "Indie Co", CatalogNumber: "CAT-1",
		},
	}
	if _, err := st.PutScannedTrack(ctx, in); err != nil {
		t.Fatalf("put: %v", err)
	}
	var barcode, label, catalog string
	if err := st.rdb().QueryRowContext(ctx,
		"SELECT COALESCE(barcode,''), COALESCE(label,''), COALESCE(catalog_number,'') FROM album WHERE title='Album'").
		Scan(&barcode, &label, &catalog); err != nil {
		t.Fatalf("read album: %v", err)
	}
	// The scanned barcode is stored verbatim, checksum or not: identifier
	// validation is an edit-surface contract, and the scan stays faithful to the
	// file's tags.
	if barcode != "0123456789" || label != "Indie Co" || catalog != "CAT-1" {
		t.Fatalf("scan did not populate album identifiers: barcode=%q label=%q catalog=%q", barcode, label, catalog)
	}
}

func TestEditEntitySortOverride(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "One",
		artist: "Miles Davis", album: "Album", genre: "Jazz", durationMS: 100,
	})
	artistPID := entityPIDByCol(t, st, "artist", "name", "Miles Davis")

	if _, err := st.EditEntityFields(ctx, model.MergeArtist, artistPID,
		map[string]string{"sort": "Davis, Miles"}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit sort: %v", err)
	}
	var sortKey string
	if err := st.rdb().QueryRowContext(ctx, "SELECT sort_key FROM artist WHERE pid=?", string(artistPID)).Scan(&sortKey); err != nil {
		t.Fatalf("read sort_key: %v", err)
	}
	if want := model.SortKey("Davis, Miles"); sortKey != want {
		t.Fatalf("sort_key = %q, want %q", sortKey, want)
	}

	// A curated sort override must not count as db-verify drift.
	rep, err := st.VerifyDerived(ctx)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if rep.SortKeyDrift != 0 {
		t.Fatalf("curated sort override counted as drift: %+v", rep)
	}

	// Clearing the override regenerates the sort key from the display name.
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, artistPID,
		map[string]string{"sort": ""}, model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceAll); err != nil {
		t.Fatalf("clear sort: %v", err)
	}
	if err := st.rdb().QueryRowContext(ctx, "SELECT sort_key FROM artist WHERE pid=?", string(artistPID)).Scan(&sortKey); err != nil {
		t.Fatalf("read sort_key: %v", err)
	}
	if want := model.SortKey("Miles Davis"); sortKey != want {
		t.Fatalf("cleared sort_key = %q, want regenerated %q", sortKey, want)
	}
}

func TestEnrichRespectsReleaseGroupTypeLock(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "One",
		artist: "Artist", album: "Live Set", genre: "Rock", durationMS: 100,
	})
	rgPID := entityPIDByCol(t, st, "release_group", "title", "Live Set")
	rgID := entityIDByCol(t, st, "release_group", "title", "Live Set")

	// User curates the release-group type and locks it.
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rgPID,
		map[string]string{"type": "ep"}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit type: %v", err)
	}

	// Enrichment tries to set a different type; the lock must hold.
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
		ReleaseGroupID: rgID, PID: rgPID, Matched: true, Type: "album",
	}); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	var typ string
	if err := st.rdb().QueryRowContext(ctx, "SELECT COALESCE(type,'') FROM release_group WHERE id=?", rgID).Scan(&typ); err != nil {
		t.Fatalf("read type: %v", err)
	}
	if typ != "ep" {
		t.Fatalf("locked release-group type was overwritten by enrichment: got %q, want ep", typ)
	}

	// An invalid type is rejected.
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rgPID,
		map[string]string{"type": "bootleg"}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceAll); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("invalid type should be CodeInvalid, got %v", err)
	}
}

func TestEnrichRespectsArtistMBIDLock(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "One",
		artist: "Artist", album: "Album", genre: "Rock", durationMS: 100,
	})
	artistPID := entityPIDByCol(t, st, "artist", "name", "Artist")
	artistID := entityIDByCol(t, st, "artist", "name", "Artist")

	// User clears and locks the artist MBID (a locked-empty value the fill-when-empty
	// enrich guard would otherwise refill).
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, artistPID,
		map[string]string{"mbid": ""}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit mbid: %v", err)
	}
	if err := st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{
		ArtistID: artistID, PID: artistPID, Matched: true,
		MBID: "11111111-1111-1111-1111-111111111111",
	}); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	var mbid string
	if err := st.rdb().QueryRowContext(ctx, "SELECT COALESCE(mbid,'') FROM artist WHERE id=?", artistID).Scan(&mbid); err != nil {
		t.Fatalf("read mbid: %v", err)
	}
	if mbid != "" {
		t.Fatalf("locked-empty artist mbid was refilled by enrichment: %q", mbid)
	}
}

func TestEditEntityRejectsDuplicateMBID(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "One",
		artist: "Alpha", album: "A1", genre: "Rock", durationMS: 100,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/b/2.flac", essence: "e2", content: "c2", title: "Two",
		artist: "Beta", album: "A2", genre: "Rock", durationMS: 100,
	})
	alpha := entityPIDByCol(t, st, "artist", "name", "Alpha")
	beta := entityPIDByCol(t, st, "artist", "name", "Beta")

	mbid := "22222222-2222-2222-2222-222222222222"
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, alpha,
		map[string]string{"mbid": mbid}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit alpha: %v", err)
	}
	// Setting the SAME mbid on another artist must be refused (enrichment relies on
	// entity-mbid uniqueness).
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, beta,
		map[string]string{"mbid": mbid}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("duplicate mbid should be CodeConflict, got %v", err)
	}
}

func TestMergeEntityCurationLockedWins(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "One",
		artist: "Beatles", album: "A1", genre: "Rock", durationMS: 100,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/b/2.flac", essence: "e2", content: "c2", title: "Two",
		artist: "The Beatles", album: "A2", genre: "Rock", durationMS: 200,
	})
	survivor := entityPIDByCol(t, st, "artist", "name", "The Beatles")
	loser := entityPIDByCol(t, st, "artist", "name", "Beatles")

	// Survivor curates sort unlocked; loser curates the same field locked.
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, survivor,
		map[string]string{"sort": "SSort"}, model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit survivor: %v", err)
	}
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, loser,
		map[string]string{"sort": "LSort"}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit loser: %v", err)
	}

	if _, err := st.MergeEntity(ctx, model.MergeArtist, survivor, loser); err != nil {
		t.Fatalf("merge: %v", err)
	}

	rows, err := st.EntityCuration(ctx, model.MergeArtist, survivor)
	if err != nil {
		t.Fatalf("entity curation: %v", err)
	}
	if len(rows) != 1 || rows[0].Field != "sort" {
		t.Fatalf("expected one sort curation row after merge, got %+v", rows)
	}
	// Locked-wins: the value a person locked replaces the unlocked one, lock and all.
	if rows[0].Value != "LSort" {
		t.Fatalf("the locked value should win on conflict: got %q", rows[0].Value)
	}
	if !rows[0].Locked {
		t.Fatalf("the value that won should have kept its lock")
	}
}

// TestEntityCurationCarriesAttributionAndLockChange is the entity-side twin of
// TestEditCarriesTheCallersAttribution and TestEditWithLockUnchangedLeavesTheLockStanding:
// entity_curation carries its own provider column and the same preserving upsert, so
// both are pinned here rather than left to the item side's coverage.
func TestEntityCurationCarriesAttributionAndLockChange(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "One",
		artist: "Artist", album: "Album", genre: "Rock", durationMS: 100,
	})
	albumPID := entityPIDByCol(t, st, "album", "title", "Album")

	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPID,
		map[string]string{"barcode": "036000291452"},
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("stamped entity edit: %v", err)
	}
	rows, err := st.EntityCuration(ctx, model.MergeAlbum, albumPID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("curation = %+v (err %v), want one row", rows, err)
	}
	if rows[0].Source != model.SourceEnrichment || rows[0].Provider != "musicbrainz" || !rows[0].Locked {
		t.Fatalf("row = %+v, want a locked musicbrainz row", rows[0])
	}

	// A later edit that says nothing about the lock leaves it standing, and an unstated
	// origin is a user edit whose provider goes with the source it belonged to.
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPID,
		map[string]string{"barcode": "012345678905"},
		model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
		t.Fatalf("unchanged-lock entity edit: %v", err)
	}
	rows, err = st.EntityCuration(ctx, model.MergeAlbum, albumPID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("curation = %+v (err %v), want one row", rows, err)
	}
	if !rows[0].Locked || rows[0].Source != model.SourceUser || rows[0].Provider != "" {
		t.Errorf("row = %+v, want a still-locked user row with no provider", rows[0])
	}
	if rows[0].Value != "012345678905" {
		t.Errorf("value = %q, want the second edit to have applied", rows[0].Value)
	}

	// A fresh row under LockUnchanged inserts unlocked.
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPID,
		map[string]string{"label": "Indie Co"}, model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("fresh unchanged-lock entity edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT locked FROM entity_curation WHERE field='label'"); n != 0 {
		t.Errorf("fresh label row locked = %d, want 0", n)
	}
}

// clearEntityMBID is the escape-hatch gesture the re-key tests drive: a user edit that
// blanks the entity's mbid and locks the emptiness. It returns the edit's report, which
// names a survivor when the re-key merged the entity away.
func clearEntityMBID(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) *model.EntityEditReport {
	t.Helper()
	rep, err := st.EditEntityFields(context.Background(), et, pid, map[string]string{"mbid": ""},
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("clear %s mbid: %v", et, err)
	}
	return rep
}

// TestEntityEditClearAlbumMBIDRekeysHeuristic pins the escape hatch: clearing an album's
// release id rewrites its match key to the heuristic form a scan of its members computes,
// so a rescan of a member whose file lost the tag lands back on the same row instead of
// forking, and the edit path's key carryover derives the same key.
func TestEntityEditClearAlbumMBIDRekeysHeuristic(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const relMBID = "22222222-2222-2222-2222-222222222222"
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path:    "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac",
			essence: "e" + title, content: "c" + title, title: title,
			artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
			year: 2001, mbRelease: relMBID, durationMS: 100,
		})
	}
	albumPID := entityPIDByCol(t, st, "album", "title", "One")
	albumID := entityIDByCol(t, st, "album", "title", "One")
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != "mbid:"+relMBID {
		t.Fatalf("album match_key = %q, want the mbid form", k)
	}

	rep := clearEntityMBID(t, st, model.MergeAlbum, albumPID)
	if rep.MergedInto != "" {
		t.Fatalf("report = %+v, want no survivor: the row is still there", rep)
	}

	wantKey := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One"),
		0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != wantKey {
		t.Fatalf("album match_key = %q, want the heuristic %q", k, wantKey)
	}
	if p := scalarStr(t, st, "SELECT pid FROM album WHERE id=?", albumID); model.PID(p) != albumPID {
		t.Fatalf("album pid changed: %q", p)
	}
	if m := scalarStr(t, st, "SELECT COALESCE(mbid,'') FROM album WHERE id=?", albumID); m != "" {
		t.Fatalf("album mbid column = %q, want cleared", m)
	}

	// A rescan of a member whose file no longer carries the release id resolves onto the
	// same row rather than creating a heuristic twin.
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "eT1", content: "cT1b", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, durationMS: 100,
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after rescan = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != int(albumID) {
		t.Fatalf("rescan landed on album %d, want %d", id, albumID)
	}

	// The edit path derives the same key from the row it sits on, so an unrelated
	// item edit does not fork the other member off.
	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T2'"))
	if err := st.EditItemField(ctx, pid2, "genre", "Jazz",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit genre: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after item edit = %d, want 1", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_id=?", albumID); n != 2 {
		t.Fatalf("members on the album = %d, want 2", n)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearAlbumMBIDKeepsRGCarryover pins the carryover the re-key makes: only
// the release id is dropped, so an album under an mbid-keyed release group lands on the
// al:mbid:<group> form a scan of the same files computes, and the group keeps its own id.
func TestEntityEditClearAlbumMBIDKeepsRGCarryover(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	const relMBID = "99999999-9999-9999-9999-999999999999"
	const rgMBID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path:    "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac",
			essence: "e" + title, content: "c" + title, title: title,
			artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
			year: 2001, mbRelease: relMBID, mbReleaseGroup: rgMBID, durationMS: 100,
		})
	}
	albumPID := entityPIDByCol(t, st, "album", "match_key", "mbid:"+relMBID)
	albumID := entityIDByCol(t, st, "album", "match_key", "mbid:"+relMBID)
	rgID := entityIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)

	clearEntityMBID(t, st, model.MergeAlbum, albumPID)

	wantKey := identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != wantKey {
		t.Fatalf("album match_key = %q, want the group-carrying %q", k, wantKey)
	}
	if p := scalarStr(t, st, "SELECT pid FROM album WHERE id=?", albumID); model.PID(p) != albumPID {
		t.Fatalf("album pid changed: %q", p)
	}
	// Only the release was disowned, so the group keeps both its key and its column.
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", rgID); k != "mbid:"+rgMBID {
		t.Fatalf("release_group match_key = %q, want it untouched", k)
	}
	if m := scalarStr(t, st, "SELECT COALESCE(mbid,'') FROM release_group WHERE id=?", rgID); m != rgMBID {
		t.Fatalf("release_group mbid column = %q, want it untouched", m)
	}

	// A rescan of a member whose file lost the release id but kept the group's resolves
	// onto the re-keyed row rather than forking a twin.
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "eT1", content: "cT1b", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbReleaseGroup: rgMBID, durationMS: 100,
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after rescan = %d, want 1", n)
	}
	if id := scalarInt(t, st, "SELECT id FROM album"); id != int(albumID) {
		t.Fatalf("rescan landed on album %d, want %d", id, albumID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("release_group rows after rescan = %d, want 1", n)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearAlbumMBIDRetagRescanReadopts pins the durability caveat this edit
// carries on its own, the whole-album twin of TestDetachRetagRescanReadopts. The clear
// re-keys the chain in the catalog, but the members' files still name the release, so a
// scan that re-resolves one of them computes the mbid key again and forks a fresh
// identified album. A byte-identical rescan re-resolves nothing and leaves the clear
// standing; a retag puts the member straight back onto an identified row. Stripping the
// tags is what closes that, and it belongs to the facade's write-back, not here.
func TestEntityEditClearAlbumMBIDRetagRescanReadopts(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	const relMBID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	first := trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "eT1", content: "cT1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbRelease: relMBID, durationMS: 100, preserveLocks: true,
	}
	putTrack(t, st, lib.ID, first)
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/02.flac", essence: "eT2", content: "cT2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbRelease: relMBID, durationMS: 100,
	})
	albumPID := entityPIDByCol(t, st, "album", "match_key", "mbid:"+relMBID)
	albumID := entityIDByCol(t, st, "album", "match_key", "mbid:"+relMBID)

	// Locked, the clear would hold the songs itself (lockedReleaseIDs).
	if _, err := st.EditEntityFields(context.Background(), model.MergeAlbum, albumPID, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}

	// A byte-identical re-put: same path, essence, and content hash. The entity block
	// never runs, so the release id still in the file's tags is not consulted.
	putTrack(t, st, lib.ID, first)
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after a byte-identical rescan = %d, want the re-keyed row alone", n)
	}

	// A retag: the same audio essence with different bytes, which is what a tag write
	// leaves behind. That re-resolves, and the release id in the file wins again.
	first.content = "cT1-retagged"
	putTrack(t, st, lib.ID, first)
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	readopted := memberAlbumID(t, st, pid1)
	if readopted == int(albumID) {
		t.Fatalf("the retagged member stayed on the re-keyed album %d, want a forked identified row", albumID)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", readopted); k != "mbid:"+relMBID {
		t.Errorf("readopted album match_key = %q, want the release id key", k)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Errorf("album rows after the retag = %d, want the re-keyed row and the forked one", n)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearAlbumMBIDMergesIntoHeuristicTwin covers the taken-key half of the
// hatch: when a heuristic sibling already owns the key the clear derives, the disowned
// album folds into it rather than being left on the id it just gave up.
func TestEntityEditClearAlbumMBIDMergesIntoHeuristicTwin(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const relMBID = "33333333-3333-3333-3333-333333333333"
	// Same release group, same folder, same year: one member carries the release id and
	// the other does not, so the scan keyed them onto two album rows.
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbRelease: relMBID, durationMS: 100,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/02.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, durationMS: 100,
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want 2", n)
	}
	heuristicKey := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One"),
		0, "/lib/Alpha/One")
	twinPID := entityPIDByCol(t, st, "album", "match_key", heuristicKey)
	twinID := entityIDByCol(t, st, "album", "match_key", heuristicKey)
	identified := entityPIDByCol(t, st, "album", "match_key", "mbid:"+relMBID)
	seq := latestSeq(t, st)

	rep := clearEntityMBID(t, st, model.MergeAlbum, identified)
	// The edited pid is gone, so the report has to name the row that absorbed it or the
	// caller goes on talking about a deleted entity.
	if rep.MergedInto != twinPID {
		t.Fatalf("report = %+v, want the survivor %q", rep, twinPID)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after the clear = %d, want 1", n)
	}
	if p := scalarStr(t, st, "SELECT pid FROM album"); model.PID(p) != twinPID {
		t.Fatalf("surviving album pid = %q, want the heuristic twin %q", p, twinPID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_id=?", twinID); n != 2 {
		t.Fatalf("members on the twin = %d, want both", n)
	}
	if n := changeCount(t, st, seq, "album", model.OpDelete); n != 1 {
		t.Fatalf("album delete deltas = %d, want 1", n)
	}
	// The locked-empty mbid the clear recorded moves with the merge, so enrichment does
	// not put the disowned id straight back.
	rows, err := st.EntityCuration(ctx, model.MergeAlbum, twinPID)
	if err != nil {
		t.Fatalf("entity curation: %v", err)
	}
	var found bool
	for _, r := range rows {
		if r.Field == "mbid" {
			found = true
			if r.Value != "" || !r.Locked {
				t.Fatalf("carried mbid curation = %+v, want a locked empty value", r)
			}
		}
	}
	if !found {
		t.Fatalf("no mbid curation row carried onto the survivor: %+v", rows)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearRGMBIDRekeysChainAndAlbumKeys pins the release-group half: the group
// key goes back to its heuristic form, the marker that recorded the match goes with it,
// and every dependent album key has the group segment swapped, without which each album
// would sit on a key no scan computes.
func TestEntityEditClearRGMBIDRekeysChainAndAlbumKeys(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const rgMBID = "44444444-4444-4444-4444-444444444444"
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbReleaseGroup: rgMBID, durationMS: 100,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One Deluxe/01.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2002, mbReleaseGroup: rgMBID, durationMS: 100,
	})
	rgPID := entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	rgID := entityIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	albumID1 := entityIDByCol(t, st, "album", "match_key",
		identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One"))
	albumID2 := entityIDByCol(t, st, "album", "match_key",
		identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One Deluxe"))

	// A matched marker to take back with the id.
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
		ReleaseGroupID: rgID, PID: rgPID, Matched: true, MBID: rgMBID, Type: "album",
	}); err != nil {
		t.Fatalf("enrich release group: %v", err)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='release_group' AND entity_id=?", rgID); n != 1 {
		t.Fatalf("marker rows before the clear = %d, want 1", n)
	}
	// The group-art backfill keeps its own markers under their own entity types, and they
	// gate the same queue, so the undo has to take them back too.
	if err := st.ApplyReleaseGroupArtBackfill(ctx, model.ReleaseGroupArtBackfill{
		ReleaseGroupID: rgID, PID: rgPID, Front: model.ArtHalf{Asked: true}, Aux: model.ArtHalf{Asked: true},
	}); err != nil {
		t.Fatalf("mark aux art: %v", err)
	}

	clearEntityMBID(t, st, model.MergeReleaseGroup, rgPID)

	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type IN ('group_art','group_front') AND entity_id=?", rgID); n != 0 {
		t.Errorf("group-art marker rows after the clear = %d, want 0", n)
	}

	wantRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One")
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", rgID); k != wantRGKey {
		t.Fatalf("release_group match_key = %q, want %q", k, wantRGKey)
	}
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM entity_enrichment WHERE entity_type='release_group' AND entity_id=?", rgID); n != 0 {
		t.Fatalf("marker rows after the clear = %d, want 0", n)
	}
	for _, tc := range []struct {
		id     int64
		folder string
	}{{albumID1, "/lib/Alpha/One"}, {albumID2, "/lib/Alpha/One Deluxe"}} {
		want := identity.AlbumKey("", wantRGKey, 0, tc.folder)
		if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", tc.id); k != want {
			t.Fatalf("album %d match_key = %q, want %q", tc.id, k, want)
		}
	}

	// A rescan of a member whose file lost the group id lands on the same chain.
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1b", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, durationMS: 100,
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("release_group rows after rescan = %d, want 1", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows after rescan = %d, want 2", n)
	}
	if id := scalarInt(t, st, `SELECT t.album_id FROM track t
		JOIN playable_item pi ON pi.id=t.item_id WHERE pi.title='T1'`); id != int(albumID1) {
		t.Fatalf("rescan landed T1 on album %d, want %d", id, albumID1)
	}
	assertVerifyClean(t, st)
}

// rgArtFixture scans one grouped track under an mbid-keyed release group and returns the
// group's pid and row id, for the art-takeback cases.
func rgArtFixture(t *testing.T, rgMBID string) (*Store, model.PID, int64) {
	t.Helper()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbReleaseGroup: rgMBID, durationMS: 100,
	})
	return st, entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID),
		entityIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
}

// rgEnrichArt is an enrichment-attributed image with a distinct content address, the
// shape the release-group apply stores.
func rgEnrichArt(hash string) *model.ArtImage {
	return &model.ArtImage{
		Data: []byte("img-" + hash), Hash: hash, Format: "png", Width: 4, Height: 4,
		Attribution: model.Attribution{Source: model.SourceEnrichment, Provider: "mock"},
	}
}

// rgArtRoles counts a release group's art rows per role.
func rgArtRoles(t *testing.T, st *Store, rgID int64, role string) int {
	t.Helper()
	return scalarInt(t, st,
		"SELECT COUNT(*) FROM art_map WHERE entity_type='release_group' AND entity_id=? AND role=?", rgID, role)
}

// TestEntityEditClearRGMBIDTakesBackEnrichmentArt: a release group holds art of its own,
// so the clear gives back what enrichment fetched there, its front cover and the aux
// slots it filled, and leaves a hand-set cover standing. It does so whether or not the
// identity pass matched, since the group-art backfill's requests carry the id too.
func TestEntityEditClearRGMBIDTakesBackEnrichmentArt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const rgMBID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	seedArt := func(t *testing.T, st *Store, rgPID model.PID, rgID int64) {
		t.Helper()
		if _, err := st.SetEntityArt(ctx, model.ArtReleaseGroup, rgPID, model.ArtRoleBack,
			[]byte("user-back"), "png", model.Attribution{Source: model.SourceUser},
			model.LockOf(false).By(nil), model.ForceNone); err != nil {
			t.Fatalf("seed user back: %v", err)
		}
		if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
			ReleaseGroupID: rgID, PID: rgPID, Matched: true, MBID: rgMBID, Type: "album",
			Art:    rgEnrichArt("rg-front"),
			AuxArt: map[model.ArtRole]*model.ArtImage{model.ArtRoleDisc: rgEnrichArt("rg-disc")},
		}); err != nil {
			t.Fatalf("enrich release group: %v", err)
		}
		for _, role := range []string{"front", "disc", "back"} {
			if n := rgArtRoles(t, st, rgID, role); n != 1 {
				t.Fatalf("%s rows before the clear = %d, want 1", role, n)
			}
		}
	}

	matched, rgPID, rgID := rgArtFixture(t, rgMBID)
	seedArt(t, matched, rgPID, rgID)

	clearEntityMBID(t, matched, model.MergeReleaseGroup, rgPID)

	for _, role := range []string{"front", "disc"} {
		if n := rgArtRoles(t, matched, rgID, role); n != 0 {
			t.Errorf("%s rows after the clear = %d, want 0 (the match wrote them)", role, n)
		}
	}
	if n := rgArtRoles(t, matched, rgID, "back"); n != 1 {
		t.Errorf("back rows after the clear = %d, want the hand-set cover kept", n)
	}
	assertVerifyClean(t, matched)

	// The same shape with the marker recording no match: the art still came while the
	// group claimed the id, so it goes the same way.
	unmatched, rgPID2, rgID2 := rgArtFixture(t, rgMBID)
	seedArt(t, unmatched, rgPID2, rgID2)
	if err := unmatched.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
		ReleaseGroupID: rgID2, PID: rgPID2,
	}); err != nil {
		t.Fatalf("re-mark unmatched: %v", err)
	}

	clearEntityMBID(t, unmatched, model.MergeReleaseGroup, rgPID2)

	for role, want := range map[string]int{"front": 0, "disc": 0, "back": 1} {
		if n := rgArtRoles(t, unmatched, rgID2, role); n != want {
			t.Errorf("%s rows after an unmatched clear = %d, want %d", role, n, want)
		}
	}
	assertVerifyClean(t, unmatched)
}

// TestEnrichmentFetchingAUsersGroupCoverLeavesItTheirs: a group cover the user chose and
// left unlocked has the same bytes the identity pass fetches. The pass leaves the cover
// in the user's name, so the id clear after it, which takes back what enrichment
// fetched, keeps it.
func TestEnrichmentFetchingAUsersGroupCoverLeavesItTheirs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const rgMBID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	st, rgPID, rgID := rgArtFixture(t, rgMBID)
	chosen := testPNG(t, 30, 30)
	if _, err := st.SetEntityArt(ctx, model.ArtReleaseGroup, rgPID, model.ArtRoleFront, chosen.Data, "",
		model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceNone); err != nil {
		t.Fatalf("set the user's cover: %v", err)
	}
	fetched := *chosen
	fetched.Attribution = model.Attribution{Source: model.SourceEnrichment, Provider: "coverartarchive",
		SourceURL: "http://caa.example/front"}
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
		ReleaseGroupID: rgID, PID: rgPID, Matched: true, MBID: rgMBID, Type: "album", Art: &fetched,
	}); err != nil {
		t.Fatalf("enrich release group: %v", err)
	}
	const sourceQ = "SELECT source FROM art_map WHERE entity_type = 'release_group' AND entity_id = ? AND role = 'front'"
	if got := scalarStr(t, st, sourceQ, rgID); got != string(model.SourceUser) {
		t.Errorf("the cover's source after the pass = %q, want the user's", got)
	}
	clearEntityMBID(t, st, model.MergeReleaseGroup, rgPID)
	if n := rgArtRoles(t, st, rgID, "front"); n != 1 {
		t.Errorf("front rows after the id clear = %d, want the user's cover kept", n)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditMBIDCorrectionTakesBackEnrichmentArt: a corrected id disowns everything
// enrichment fetched under the old one, so on every art rung its front and auxiliary rows
// go on any id edit, not only a clear, and the backfill asks again under the new id. A
// hand-set picture stays, and so does one the user locked.
func TestEntityEditMBIDCorrectionTakesBackEnrichmentArt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const rgMBID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const fixed = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	user := model.Attribution{Source: model.SourceUser}

	t.Run("release group", func(t *testing.T) {
		st, rgPID, rgID := rgArtFixture(t, rgMBID)
		if _, err := st.SetEntityArt(ctx, model.ArtReleaseGroup, rgPID, model.ArtRoleBack,
			[]byte("user-back"), "png", user, model.LockOf(false).By(nil), model.ForceNone); err != nil {
			t.Fatalf("seed user back: %v", err)
		}
		if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
			ReleaseGroupID: rgID, PID: rgPID, Matched: true, MBID: rgMBID, Type: "album",
			Art: rgEnrichArt("rg-front"),
			AuxArt: map[model.ArtRole]*model.ArtImage{
				model.ArtRoleDisc: rgEnrichArt("rg-disc"), model.ArtRoleBooklet: rgEnrichArt("rg-booklet")},
		}); err != nil {
			t.Fatalf("enrich release group: %v", err)
		}
		if _, err := st.SetArtLock(ctx, model.ArtReleaseGroup, rgPID, model.ArtRoleBooklet, true, model.Attribution{}); err != nil {
			t.Fatalf("lock booklet: %v", err)
		}
		if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rgPID,
			map[string]string{"mbid": fixed}, user, model.LockOf(false).By(nil), model.ForceNone); err != nil {
			t.Fatalf("correct mbid: %v", err)
		}
		for role, want := range map[string]int{"front": 0, "disc": 0, "back": 1, "booklet": 1} {
			if n := rgArtRoles(t, st, rgID, role); n != want {
				t.Errorf("%s rows after the correction = %d, want %d", role, n, want)
			}
		}
		assertVerifyClean(t, st)
	})

	t.Run("album", func(t *testing.T) {
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
			title: "T1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001, durationMS: 100})
		albumPID := entityPIDByCol(t, st, "album", "title", "One")
		albumID := entityIDByCol(t, st, "album", "title", "One")
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPID,
			map[string]string{"mbid": "55555555-5555-5555-5555-555555555555"}, user, model.LockOf(false).By(nil), model.ForceNone); err != nil {
			t.Fatalf("set album mbid: %v", err)
		}
		if err := st.ApplyAlbumArtBackfill(ctx, model.AlbumArtBackfill{
			AlbumID: albumID, PID: albumPID, Front: model.ArtHalf{Asked: true, Provider: "mock"}, Aux: model.ArtHalf{Asked: true, Provider: "mock"},
			Art:    rgEnrichArt("al-front"),
			AuxArt: map[model.ArtRole]*model.ArtImage{model.ArtRoleBack: rgEnrichArt("al-back")},
		}); err != nil {
			t.Fatalf("album art backfill: %v", err)
		}
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPID,
			map[string]string{"mbid": "66666666-6666-6666-6666-666666666666"}, user, model.LockOf(false).By(nil), model.ForceNone); err != nil {
			t.Fatalf("correct album mbid: %v", err)
		}
		for _, role := range []string{"front", "back"} {
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM art_map WHERE entity_type='album' AND entity_id=? AND role=?",
				albumID, role); n != 0 {
				t.Errorf("album %s rows after the correction = %d, want 0", role, n)
			}
		}
		assertVerifyClean(t, st)
	})

	t.Run("artist", func(t *testing.T) {
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
			title: "T1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001, durationMS: 100})
		artistPID := entityPIDByCol(t, st, "artist", "name", "Alpha")
		artistID := entityIDByCol(t, st, "artist", "name", "Alpha")
		const old = "77777777-7777-7777-7777-777777777777"
		if err := st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{
			ArtistID: artistID, PID: artistPID, Matched: true, MBID: old,
		}); err != nil {
			t.Fatalf("enrich artist: %v", err)
		}
		if err := st.ApplyArtistArtBackfill(ctx, model.ArtistArtBackfill{
			ArtistID: artistID, PID: artistPID, Art: rgEnrichArt("ar-front"),
			AuxArt: map[model.ArtRole]*model.ArtImage{model.ArtRoleBackground: rgEnrichArt("ar-background")},
			Front:  model.ArtHalf{Asked: true, Provider: "fanart"}, Aux: model.ArtHalf{Asked: true, Provider: "fanart"},
		}); err != nil {
			t.Fatalf("backfill artist art: %v", err)
		}
		if _, err := st.EditEntityFields(ctx, model.MergeArtist, artistPID,
			map[string]string{"mbid": "88888888-8888-8888-8888-888888888888"}, user, model.LockOf(false).By(nil), model.ForceNone); err != nil {
			t.Fatalf("correct artist mbid: %v", err)
		}
		for _, role := range []string{"front", "background"} {
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM art_map WHERE entity_type='artist' AND entity_id=? AND role=?",
				artistID, role); n != 0 {
				t.Errorf("artist %s rows after the correction = %d, want 0", role, n)
			}
		}
		assertVerifyClean(t, st)
	})
}

// TestEntityEditClearRGMBIDReparentsDifferentlyTitledAlbum: two differently-titled
// editions share one mbid-keyed group. A heuristic album key carries its group's key,
// which carries the album title, so the two cannot land under one heuristic group. The
// clear derives each dependent's chain from its own members, and the sibling gets a group
// of its own rather than a key spliced from the representative's title that nothing would
// ever recompute.
func TestEntityEditClearRGMBIDReparentsDifferentlyTitledAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	const rgMBID = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbReleaseGroup: rgMBID,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One Deluxe/01.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One (Deluxe Edition)", genre: "Rock",
		year: 2002, mbReleaseGroup: rgMBID,
	})
	rgPID := entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	rgID := entityIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	plainKey0 := identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One")
	deluxeKey0 := identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One Deluxe")
	plainID, plainPID := entityIDByCol(t, st, "album", "match_key", plainKey0),
		entityPIDByCol(t, st, "album", "match_key", plainKey0)
	deluxeID, deluxePID := entityIDByCol(t, st, "album", "match_key", deluxeKey0),
		entityPIDByCol(t, st, "album", "match_key", deluxeKey0)
	seq0 := latestSeq(t, st)

	rep := clearEntityMBID(t, st, model.MergeReleaseGroup, rgPID)

	// The re-parented album's members left the edited group, so the group's own member
	// fan no longer reaches them. The report names it, which is what lets the facade's
	// write-back strip their files too.
	if got := rep.MovedAlbums; len(got) != 1 || got[0] != deluxePID {
		t.Errorf("report moved albums = %v, want the re-parented %q alone", got, deluxePID)
	}

	plainRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One")
	deluxeRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One (Deluxe Edition)")
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", rgID); k != plainRGKey {
		t.Fatalf("release_group match_key = %q, want %q", k, plainRGKey)
	}
	deluxeParent := int64(scalarInt(t, st, "SELECT release_group_id FROM album WHERE id=?", deluxeID))
	if deluxeParent == rgID {
		t.Fatalf("the deluxe album stayed under the re-keyed group, which its own title cannot key")
	}
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", deluxeParent); k != deluxeRGKey {
		t.Fatalf("the deluxe album's group match_key = %q, want %q", k, deluxeRGKey)
	}
	for _, tc := range []struct {
		id     int64
		rgKey  string
		folder string
	}{{plainID, plainRGKey, "/lib/Alpha/One"}, {deluxeID, deluxeRGKey, "/lib/Alpha/One Deluxe"}} {
		want := identity.AlbumKey("", tc.rgKey, 0, tc.folder)
		if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", tc.id); k != want {
			t.Errorf("album %d match_key = %q, want the %q its own members compute", tc.id, k, want)
		}
	}
	if p := scalarStr(t, st, "SELECT pid FROM album WHERE id=?", plainID); model.PID(p) != plainPID {
		t.Errorf("album pid = %q, want the kept %q", p, plainPID)
	}
	if p := scalarStr(t, st, "SELECT pid FROM album WHERE id=?", deluxeID); model.PID(p) != deluxePID {
		t.Errorf("deluxe album pid = %q, want the kept %q", p, deluxePID)
	}
	// An item read serves its release group's pid, so both members changed as far as a
	// delta consumer is concerned: T1's group was re-keyed under it, and T2's is a
	// different row entirely.
	for _, title := range []string{"T1", "T2"} {
		pid := scalarStr(t, st, "SELECT pid FROM playable_item WHERE title=?", title)
		if n := changeCountFor(t, st, seq0, "item", pid, model.OpUpdate); n < 1 {
			t.Errorf("item updates for %s = %d, want at least 1", title, n)
		}
	}

	// A re-put of each member with the group tag stripped resolves onto the same rows,
	// which is the whole point of deriving the keys a scan would compute.
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1b", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One Deluxe/01.flac", essence: "e2", content: "c2b", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One (Deluxe Edition)", genre: "Rock", year: 2002,
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Errorf("album rows after the rescan = %d, want 2", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 2 {
		t.Errorf("release_group rows after the rescan = %d, want 2", n)
	}
	for _, tc := range []struct {
		title string
		id    int64
	}{{"T1", plainID}, {"T2", deluxeID}} {
		if id := scalarInt(t, st, `SELECT t.album_id FROM track t
			JOIN playable_item pi ON pi.id=t.item_id WHERE pi.title=?`, tc.title); int64(id) != tc.id {
			t.Errorf("rescan landed %s on album %d, want %d", tc.title, id, tc.id)
		}
	}
	assertVerifyClean(t, st)
}

// TestEntityEditSetMBIDStaysColumnOnly pins the other direction: setting an entity mbid
// fills the column and leaves the key alone, so a member whose own file never carried the
// id is not forked off on its next scan.
func TestEntityEditSetMBIDStaysColumnOnly(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, durationMS: 100,
	})
	albumPID := entityPIDByCol(t, st, "album", "title", "One")
	rgPID := entityPIDByCol(t, st, "release_group", "title", "One")
	albumKey := scalarStr(t, st, "SELECT match_key FROM album WHERE pid=?", string(albumPID))
	rgKey := scalarStr(t, st, "SELECT match_key FROM release_group WHERE pid=?", string(rgPID))

	attr := model.Attribution{Source: model.SourceUser}
	const relMBID = "55555555-5555-5555-5555-555555555555"
	const rgMBID = "66666666-6666-6666-6666-666666666666"
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPID,
		map[string]string{"mbid": relMBID}, attr, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("set album mbid: %v", err)
	}
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, rgPID,
		map[string]string{"mbid": rgMBID}, attr, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("set release-group mbid: %v", err)
	}

	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE pid=?", string(albumPID)); k != albumKey {
		t.Fatalf("album match_key = %q, want the unchanged %q", k, albumKey)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE pid=?", string(rgPID)); k != rgKey {
		t.Fatalf("release_group match_key = %q, want the unchanged %q", k, rgKey)
	}
	if m := scalarStr(t, st, "SELECT COALESCE(mbid,'') FROM album WHERE pid=?", string(albumPID)); m != relMBID {
		t.Fatalf("album mbid column = %q, want %q", m, relMBID)
	}
	if m := scalarStr(t, st, "SELECT COALESCE(mbid,'') FROM release_group WHERE pid=?", string(rgPID)); m != rgMBID {
		t.Fatalf("release_group mbid column = %q, want %q", m, rgMBID)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearMBIDSkipsUngroupableChain covers the not-grouped guard: when the id
// was the chain's only grouping evidence, there is no heuristic key to fall back to, so
// the column clears and the key stands rather than the row moving somewhere no scan looks.
func TestEntityEditClearMBIDSkipsUngroupableChain(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	const rgMBID = "77777777-7777-7777-7777-777777777777"
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/x/01.flac", essence: "e1", content: "c1", title: "T1",
		genre: "Rock", mbReleaseGroup: rgMBID, durationMS: 100,
	})
	rgPID := entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	rgID := entityIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	albumKey := scalarStr(t, st, "SELECT match_key FROM album")

	clearEntityMBID(t, st, model.MergeReleaseGroup, rgPID)

	if k := scalarStr(t, st, "SELECT match_key FROM release_group WHERE id=?", rgID); k != "mbid:"+rgMBID {
		t.Fatalf("release_group match_key = %q, want the key kept", k)
	}
	if m := scalarStr(t, st, "SELECT COALESCE(mbid,'') FROM release_group WHERE id=?", rgID); m != "" {
		t.Fatalf("release_group mbid column = %q, want cleared", m)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != albumKey {
		t.Fatalf("album match_key = %q, want the unchanged %q", k, albumKey)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearMBIDSkipsArchivedRepresentative: the member a re-key derives from
// has to be one with a file, since its folder anchors the album key. An archived lowest
// member is not the entity's answer while a sibling still has one, so the clear derives
// from the sibling instead of skipping half-applied.
func TestEntityEditClearMBIDSkipsArchivedRepresentative(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const relMBID = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path:    "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac",
			essence: "e" + title, content: "c" + title, title: title,
			artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
			year: 2001, mbRelease: relMBID,
		})
	}
	albumPID := entityPIDByCol(t, st, "album", "match_key", "mbid:"+relMBID)
	albumID := entityIDByCol(t, st, "album", "match_key", "mbid:"+relMBID)
	// Dropping the file row is what archiving leaves behind; these members carry no
	// duration, so the maintained rollups stay where the scan put them.
	lowest := scalarInt(t, st, "SELECT MIN(item_id) FROM track WHERE album_id=?", albumID)
	if _, err := st.wdb().ExecContext(ctx, "DELETE FROM item_file WHERE item_id=?", lowest); err != nil {
		t.Fatalf("archive the lowest member: %v", err)
	}

	clearEntityMBID(t, st, model.MergeAlbum, albumPID)

	wantKey := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One"),
		0, "/lib/Alpha/One")
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE id=?", albumID); k != wantKey {
		t.Fatalf("album match_key = %q, want the %q its filed member computes", k, wantKey)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearRGMBIDMergesIntoHeuristicTwin drives the taken-key branch at both
// levels at once, the shape a partly-tagged library produces: the group folds into the
// heuristic twin it re-keys onto, and its dependent album, whose swapped key the twin's
// own album already owns, folds in behind it.
func TestEntityEditClearRGMBIDMergesIntoHeuristicTwin(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	const rgMBID = "88888888-8888-8888-8888-888888888888"
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbReleaseGroup: rgMBID, durationMS: 100,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/02.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, durationMS: 100,
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 2 {
		t.Fatalf("release_group rows = %d, want 2", n)
	}
	twinRGKey := identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One")
	twinRGPID := entityPIDByCol(t, st, "release_group", "match_key", twinRGKey)
	twinAlbumPID := entityPIDByCol(t, st, "album", "match_key",
		identity.AlbumKey("", twinRGKey, 0, "/lib/Alpha/One"))
	identified := entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	identifiedAlbum := entityPIDByCol(t, st, "album", "match_key",
		identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One"))

	rep := clearEntityMBID(t, st, model.MergeReleaseGroup, identified)

	// The album went with the group, into the twin's album in the same folder, and the
	// report says so beside the group's own survivor.
	if rep.MergedInto != twinRGPID {
		t.Errorf("report merged into %q, want %q", rep.MergedInto, twinRGPID)
	}
	assertMerges(t, rep.Merges, []model.EntityMerge{
		{EntityType: model.MergeReleaseGroup, Loser: identified, Survivor: twinRGPID},
		{EntityType: model.MergeAlbum, Loser: identifiedAlbum, Survivor: twinAlbumPID},
	})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("release_group rows after the clear = %d, want 1", n)
	}
	if p := scalarStr(t, st, "SELECT pid FROM release_group"); model.PID(p) != twinRGPID {
		t.Fatalf("surviving release_group pid = %q, want %q", p, twinRGPID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after the clear = %d, want 1", n)
	}
	if p := scalarStr(t, st, "SELECT pid FROM album"); model.PID(p) != twinAlbumPID {
		t.Fatalf("surviving album pid = %q, want %q", p, twinAlbumPID)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_id IS NOT NULL"); n != 2 {
		t.Fatalf("members still on an album = %d, want 2", n)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearRGMBIDNamesAnEditionItMerged: the differently-titled edition a clear
// re-parents lands on the key of an album already standing under that title in its folder,
// and merges into it. It is gone rather than moved, so the report lists it among the
// merges with the album it went into, not among the moved albums.
func TestEntityEditClearRGMBIDNamesAnEditionItMerged(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	const rgMBID = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", mbReleaseGroup: rgMBID,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One Deluxe/01.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One (Deluxe Edition)", mbReleaseGroup: rgMBID,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One Deluxe/02.flac", essence: "e3", content: "c3", title: "T3",
		artist: "Alpha", albumArt: "Alpha", album: "One (Deluxe Edition)",
	})
	rgPID := entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+rgMBID)
	edition := entityPIDByCol(t, st, "album", "match_key",
		identity.AlbumKey("", "mbid:"+rgMBID, 0, "/lib/Alpha/One Deluxe"))
	standing := albumPIDOf(t, st, "Alpha", "One (Deluxe Edition)", "/lib/Alpha/One Deluxe")

	rep := clearEntityMBID(t, st, model.MergeReleaseGroup, rgPID)

	if rep.MergedInto != "" {
		t.Errorf("report merged into %q, want the group kept", rep.MergedInto)
	}
	if len(rep.MovedAlbums) != 0 {
		t.Errorf("moved albums = %v, want none: the edition that left merged away", rep.MovedAlbums)
	}
	assertMerges(t, rep.Merges, []model.EntityMerge{
		{EntityType: model.MergeAlbum, Loser: edition, Survivor: standing},
	})
	if n := scalarInt(t, st,
		"SELECT COUNT(*) FROM track WHERE album_id=(SELECT id FROM album WHERE pid=?)", string(standing)); n != 2 {
		t.Errorf("members on the standing edition = %d, want both", n)
	}
	assertVerifyClean(t, st)
}

// TestEntityEditClearMBIDWithSiblingFieldsRefusesOnlyOnMerge pins the narrow refusal: a
// clear that merges the entity away takes its sibling field writes with it, so the whole
// call is refused and rolled back, while the far more common clear that simply re-keys in
// place still carries them.
func TestEntityEditClearMBIDWithSiblingFieldsRefusesOnlyOnMerge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	attr := model.Attribution{Source: model.SourceUser}

	// Re-keying in place: no twin owns the derived key, so the row survives and the
	// sibling label lands on it.
	free, lib := entityFixture(t)
	putTrack(t, free, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbRelease: "99999999-9999-9999-9999-999999999999", durationMS: 100,
	})
	albumPID := entityPIDByCol(t, free, "album", "title", "One")
	if _, err := free.EditEntityFields(ctx, model.MergeAlbum, albumPID,
		map[string]string{"mbid": "", "label": "Indie Co"}, attr, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("clear plus label on a free key: %v", err)
	}
	wantKey := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One"),
		0, "/lib/Alpha/One")
	if k := scalarStr(t, free, "SELECT match_key FROM album WHERE pid=?", string(albumPID)); k != wantKey {
		t.Fatalf("album match_key = %q, want the heuristic %q", k, wantKey)
	}
	if l := scalarStr(t, free, "SELECT COALESCE(label,'') FROM album WHERE pid=?", string(albumPID)); l != "Indie Co" {
		t.Fatalf("sibling label = %q, want it applied", l)
	}
	assertVerifyClean(t, free)

	// Merging: the label would have been written to a row the merge deletes, and a merge
	// carries curation rows but no column values, so the call is refused whole.
	taken, lib2 := entityFixture(t)
	const relMBID = "12121212-1212-1212-1212-121212121212"
	putTrack(t, taken, lib2.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, mbRelease: relMBID, durationMS: 100,
	})
	putTrack(t, taken, lib2.ID, trackSpec{
		path: "/lib/Alpha/One/02.flac", essence: "e2", content: "c2", title: "T2",
		artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock",
		year: 2001, durationMS: 100,
	})
	identified := entityPIDByCol(t, taken, "album", "match_key", "mbid:"+relMBID)
	_, err := taken.EditEntityFields(ctx, model.MergeAlbum, identified,
		map[string]string{"mbid": "", "label": "Blue Note"}, attr, model.LockOf(true).By(nil), model.ForceNone)
	if !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("clear plus label on a taken key = %v, want CodeConflict", err)
	}
	// Nothing committed: the merge, the key rewrite, the cleared column, and the label
	// all roll back together.
	if n := scalarInt(t, taken, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows after the refusal = %d, want 2", n)
	}
	if k := scalarStr(t, taken, "SELECT match_key FROM album WHERE pid=?", string(identified)); k != "mbid:"+relMBID {
		t.Fatalf("album match_key after the refusal = %q, want it untouched", k)
	}
	if m := scalarStr(t, taken, "SELECT COALESCE(mbid,'') FROM album WHERE pid=?", string(identified)); m != relMBID {
		t.Fatalf("album mbid after the refusal = %q, want it untouched", m)
	}
	if n := scalarInt(t, taken, "SELECT COUNT(*) FROM entity_curation WHERE field='label'"); n != 0 {
		t.Fatalf("label curation rows after the refusal = %d, want 0", n)
	}
	// The clear on its own still goes through, which is what the refusal message asks for.
	clearEntityMBID(t, taken, model.MergeAlbum, identified)
	if n := scalarInt(t, taken, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after the lone clear = %d, want 1", n)
	}
	assertVerifyClean(t, taken)
}

// TestEntityEditReadsMembersOnlyForAFileEdit: an edit no member file carries (a group's
// type, an album's media) reads no member list, and one that writes a tag reads them all.
func TestEntityEditReadsMembersOnlyForAFileEdit(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
		artist: "Alpha", albumArt: "Alpha", album: "One"})
	group, album := rgPIDOf(t, st, "Alpha", "One"), albumPIDOf(t, st, "Alpha", "One", "/lib/Alpha/One")
	for _, c := range []struct {
		et    model.MergeEntity
		pid   model.PID
		edits map[string]string
		want  int
	}{
		{model.MergeReleaseGroup, group, map[string]string{"type": "ep"}, 0},
		{model.MergeAlbum, album, map[string]string{"media": "CD"}, 0},
		{model.MergeAlbum, album, map[string]string{"label": "Label"}, 1},
	} {
		rep, err := st.EditEntityFields(context.Background(), c.et, c.pid, c.edits,
			model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone)
		if err != nil {
			t.Fatalf("edit %v: %v", c.edits, err)
		}
		if len(rep.MemberPIDs) != c.want {
			t.Errorf("edit %v read %d members, want %d", c.edits, len(rep.MemberPIDs), c.want)
		}
	}
}

// TestEntityEditClearNamesTheIDsItTookBack: a clear names the id in the column, and the
// one the key is anchored on when a set by hand moved the column away from it.
func TestEntityEditClearNamesTheIDsItTookBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const keyed, handSet = "41414141-4141-4141-4141-414141414141", "42424242-4242-4242-4242-424242424242"
	for _, set := range []string{"", handSet} {
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1", title: "T1",
			artist: "Alpha", albumArt: "Alpha", album: "One", mbReleaseGroup: keyed})
		group := entityPIDByCol(t, st, "release_group", "match_key", "mbid:"+keyed)
		want := []string{keyed}
		if set != "" {
			if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": set},
				model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone); err != nil {
				t.Fatalf("set by hand: %v", err)
			}
			want = []string{set, keyed}
		}
		rep := clearEntityMBID(t, st, model.MergeReleaseGroup, group)
		if !slices.Equal(rep.ClearedIDs, want) {
			t.Errorf("column set to %q: cleared ids = %v, want %v", set, rep.ClearedIDs, want)
		}
	}
}

// owedStripsOf reads the strip key's owed rows hold on every file in the catalog.
func owedStripsOf(t *testing.T, st *Store, key string) map[model.PID]model.OwedStrip {
	t.Helper()
	rows, err := st.rdb().Query("SELECT pid FROM file ORDER BY id")
	if err != nil {
		t.Fatalf("files: %v", err)
	}
	defer rows.Close()
	var files []model.PID
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			t.Fatalf("file pid: %v", err)
		}
		files = append(files, model.PID(pid))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("files: %v", err)
	}
	got, err := st.OwedStrips(context.Background(), key, files)
	if err != nil {
		t.Fatalf("owed strips: %v", err)
	}
	return got
}

// owedRowDetail reads the detail of one file's owed row for key, "" when there is none.
func owedRowDetail(t *testing.T, st *Store, file model.PID, key string) string {
	t.Helper()
	return scalarStr(t, st, `SELECT COALESCE((SELECT d.detail FROM file_diagnostic d JOIN file f ON f.id = d.file_id
		WHERE f.pid = ? AND d.origin = 'edit' AND d.code = 'tag_write_owed' AND d.tag_key = ?), '')`, string(file), key)
}

// twoTaggedMembers scans two tracks of one album whose files name the release id.
func twoTaggedMembers(t *testing.T, release string) (*Store, model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock", year: 2001,
			mbRelease: release, durationMS: 100,
		})
	}
	return st, entityPIDByCol(t, st, "album", "match_key", "mbid:"+release)
}

// TestEntityEditClearRecordsWhatItsStripTakes: a clear records on each member file's owed
// row the ids a write-back has to take off it. A hand set in between writes the plain owed
// note, which leaves the recorded id in place. The set reached no file, so the next clear
// adds nothing beside it and puts the strip's own sentence back.
func TestEntityEditClearRecordsWhatItsStripTakes(t *testing.T) {
	t.Parallel()
	const keyed, handSet = "45454545-4545-4545-4545-454545454545", "46464646-4646-4646-4646-464646464646"
	st, album := twoTaggedMembers(t, keyed)
	want := func(stage string, ids ...string) {
		t.Helper()
		got := owedStripsOf(t, st, model.OwedAlbumMBID)
		if len(got) != 2 {
			t.Fatalf("%s: strips on %d files, want both members: %v", stage, len(got), got)
		}
		for file, s := range got {
			if s.All || !slices.Equal(s.Values, ids) {
				t.Errorf("%s: %s strips %+v, want %v", stage, file, s, ids)
			}
			if d := owedRowDetail(t, st, file, model.OwedAlbumMBID); !strings.Contains(d, "gave up") {
				t.Errorf("%s: %s detail = %q, want the strip's own sentence", stage, file, d)
			}
		}
	}
	clearEntityMBID(t, st, model.MergeAlbum, album)
	want("first clear", keyed)

	if _, err := st.EditEntityFields(context.Background(), model.MergeAlbum, album, map[string]string{"mbid": handSet},
		model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceAll); err != nil {
		t.Fatalf("set by hand: %v", err)
	}
	got := owedStripsOf(t, st, model.OwedAlbumMBID)
	for file, s := range got {
		if !slices.Equal(s.Values, []string{keyed}) {
			t.Errorf("after the set: %s strips %+v, want the first clear's id kept", file, s)
		}
		if d := owedRowDetail(t, st, file, model.OwedAlbumMBID); strings.Contains(d, "gave up") {
			t.Errorf("after the set: %s detail = %q, want the plain set sentence", file, d)
		}
	}
	if len(got) != 2 {
		t.Fatalf("after the set: strips on %d files, want both members", len(got))
	}

	reclearEntityMBID(t, st, model.MergeAlbum, album)
	want("second clear", keyed)
}

// TestSettledStripKeepsAUserSetIDOwed: once a strip lands, a file's row goes, unless the
// album it sits under holds an id a user set, which the file still lacks; that row stays,
// owing the set.
func TestSettledStripKeepsAUserSetIDOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const keyed, handSet = "47474747-4747-4747-4747-474747474747", "48484848-4848-4848-4848-484848484848"
	st, album := twoTaggedMembers(t, keyed)
	clearEntityMBID(t, st, model.MergeAlbum, album)
	first := model.PID(scalarStr(t, st, "SELECT pid FROM file ORDER BY id LIMIT 1"))
	second := model.PID(scalarStr(t, st, "SELECT pid FROM file ORDER BY id DESC LIMIT 1"))
	if err := st.SettleOwedStrips(ctx, first, []string{model.OwedAlbumMBID}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if d := owedRowDetail(t, st, first, model.OwedAlbumMBID); d != "" {
		t.Errorf("row after the settle = %q, want it gone", d)
	}

	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": handSet},
		model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceAll); err != nil {
		t.Fatalf("set by hand: %v", err)
	}
	if err := st.SettleOwedStrips(ctx, second, []string{model.OwedAlbumMBID}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := owedStripsOf(t, st, model.OwedAlbumMBID); len(got) != 0 {
		t.Errorf("strips after both settles = %v, want none", got)
	}
	d := owedRowDetail(t, st, second, model.OwedAlbumMBID)
	if d == "" || strings.Contains(d, "gave up") {
		t.Errorf("row after the settle = %q, want it kept as the plain set", d)
	}
}

// catalogFiles returns the pids of every file in the catalog, in the order they arrived.
func catalogFiles(t *testing.T, st *Store) []model.PID {
	t.Helper()
	rows, err := st.rdb().Query("SELECT pid FROM file ORDER BY id")
	if err != nil {
		t.Fatalf("files: %v", err)
	}
	defer rows.Close()
	var out []model.PID
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			t.Fatalf("file pid: %v", err)
		}
		out = append(out, model.PID(pid))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("files: %v", err)
	}
	return out
}

// twoUntaggedMembers scans two tracks of one album whose files name no release id.
func twoUntaggedMembers(t *testing.T) (*Store, model.PID, []model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock", year: 2001, durationMS: 100,
		})
	}
	return st, model.PID(scalarStr(t, st, "SELECT pid FROM album")), catalogFiles(t, st)
}

// enrichAlbumID records the release id enrichment matched for an album, and returns the
// time its curation row carries, which a file's tag write of it is stamped with.
func enrichAlbumID(t *testing.T, st *Store, album model.PID, release string) int64 {
	t.Helper()
	id := entityIDByCol(t, st, "album", "pid", string(album))
	if err := st.ApplyAlbumReleaseMatch(context.Background(), model.AlbumReleaseMatch{
		AlbumID: id, PID: album, Matched: true, MBID: release}); err != nil {
		t.Fatalf("release match: %v", err)
	}
	return int64(scalarInt(t, st, `SELECT updated_at FROM entity_curation
		WHERE entity_type = 'album' AND entity_id = ? AND field = 'mbid' AND source = 'enrichment'`, id))
}

// owedRowCount counts the owed rows for key across the catalog, strips or not.
func owedRowCount(t *testing.T, st *Store, key string) int {
	t.Helper()
	return scalarInt(t, st, `SELECT COUNT(*) FROM file_diagnostic
		WHERE origin = 'edit' AND code = 'tag_write_owed' AND tag_key = ?`, key)
}

// wantStrips checks what the owed rows for key strip, file by file: want maps a file to
// the ids its row strips, and a file it leaves out owes none.
func wantStrips(t *testing.T, st *Store, key string, want map[model.PID][]string) {
	t.Helper()
	got := owedStripsOf(t, st, key)
	for file, ids := range want {
		if s := got[file]; s.All || !slices.Equal(s.Values, ids) {
			t.Errorf("%s strips %+v, want %v", file, s, ids)
		}
	}
	for file, s := range got {
		if _, ok := want[file]; !ok {
			t.Errorf("%s strips %+v, want nothing owed", file, s)
		}
	}
}

// writeReleaseIDs has a file's tags name ids from now on, as a tag write that landed records it.
func writeReleaseIDs(t *testing.T, st *Store, file model.PID, ids model.ReleaseIDs) {
	t.Helper()
	ctx := context.Background()
	var size, mtime int64
	if err := st.rdb().QueryRowContext(ctx, "SELECT size, mtime_ns FROM file WHERE pid = ?", string(file)).Scan(&size, &mtime); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.UpdateFileStateIfUnchanged(ctx, model.FileStateUpdate{FilePID: file, ExpectedSize: size, ExpectedMTimeNS: mtime,
		NewSize: size, NewMTimeNS: mtime + 1, NewContentHash: "written " + string(file), ReleaseIDs: &ids}); err != nil || !ok {
		t.Fatalf("record the write: %v, %v", ok, err)
	}
}

// TestAClearOwesItsStripWhereAFileNamesTheID: a clear owes its strip on the member files that
// name the id it took back and on no other, whether enrichment's tag write or a hand set's put
// it there, the files brought it themselves, or a merge did with its own. The row that owed a
// file the set goes.
func TestAClearOwesItsStripWhereAFileNamesTheID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id, keyed = "4c4c4c4c-4c4c-4c4c-4c4c-4c4c4c4c4c4c", "4d4d4d4d-4d4d-4d4d-4d4d-4d4d4d4d4d4d"
	user := model.Attribution{Source: model.SourceUser}
	setByHand := func(t *testing.T, st *Store, album model.PID, release string) {
		t.Helper()
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": release},
			user, model.LockOff.By(nil), model.ForceAll); err != nil {
			t.Fatalf("set by hand: %v", err)
		}
	}
	landed := func(t *testing.T, st *Store, file model.PID) {
		t.Helper()
		if err := st.SettleTagWriteOwed(ctx, file, []string{model.OwedAlbumMBID}); err != nil {
			t.Fatalf("settle the set: %v", err)
		}
		writeReleaseIDs(t, st, file, model.ReleaseIDs{Release: id})
	}

	t.Run("enrichment, never written", func(t *testing.T) {
		t.Parallel()
		st, album, _ := twoUntaggedMembers(t)
		enrichAlbumID(t, st, album, id)
		if rep := clearEntityMBID(t, st, model.MergeAlbum, album); !slices.Equal(rep.ClearedIDs, []string{id}) {
			t.Errorf("cleared ids = %v, want the matched id taken back", rep.ClearedIDs)
		}
		wantStrips(t, st, model.OwedAlbumMBID, nil)
		if n := owedRowCount(t, st, model.OwedAlbumMBID); n != 0 {
			t.Errorf("owed rows = %d, want none", n)
		}
	})
	t.Run("enrichment, written to one file", func(t *testing.T) {
		t.Parallel()
		st, album, files := twoUntaggedMembers(t)
		at := enrichAlbumID(t, st, album, id)
		if err := st.SettleEnrichmentWrite(ctx, files[0], 0, at, 0); err != nil {
			t.Fatalf("settle the write: %v", err)
		}
		writeReleaseIDs(t, st, files[0], model.ReleaseIDs{Release: id})
		clearEntityMBID(t, st, model.MergeAlbum, album)
		wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[0]: {id}})
	})
	t.Run("set by hand, never written", func(t *testing.T) {
		t.Parallel()
		st, album, _ := twoUntaggedMembers(t)
		setByHand(t, st, album, id)
		if n := owedRowCount(t, st, model.OwedAlbumMBID); n != 2 {
			t.Fatalf("owed rows after the set = %d, want both members", n)
		}
		clearEntityMBID(t, st, model.MergeAlbum, album)
		wantStrips(t, st, model.OwedAlbumMBID, nil)
		if n := owedRowCount(t, st, model.OwedAlbumMBID); n != 0 {
			t.Errorf("owed rows after the clear = %d, want the set's rows gone", n)
		}
	})
	t.Run("set by hand, written to one file", func(t *testing.T) {
		t.Parallel()
		st, album, files := twoUntaggedMembers(t)
		setByHand(t, st, album, id)
		landed(t, st, files[0])
		clearEntityMBID(t, st, model.MergeAlbum, album)
		wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[0]: {id}})
		if d := owedRowDetail(t, st, files[1], model.OwedAlbumMBID); d != "" {
			t.Errorf("row on the file the set never reached = %q, want it gone", d)
		}
	})
	t.Run("keyed, under a column set by hand", func(t *testing.T) {
		t.Parallel()
		st, album := twoTaggedMembers(t, keyed)
		files := catalogFiles(t, st)
		setByHand(t, st, album, id)
		landed(t, st, files[0])
		clearEntityMBID(t, st, model.MergeAlbum, album)
		wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[0]: {id}, files[1]: {keyed}})
	})
	t.Run("merged in", func(t *testing.T) {
		t.Parallel()
		st, lib := entityFixture(t)
		for i, release := range []string{"", keyed} {
			putTrack(t, st, lib.ID, trackSpec{
				path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + string(rune('1'+i)), content: "c" + string(rune('1'+i)),
				title: "T" + string(rune('1'+i)), artist: "Alpha", albumArt: "Alpha", album: "One", mbRelease: release, durationMS: 100,
			})
		}
		survivor := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE match_key <> ?", "mbid:"+keyed))
		loser := entityPIDByCol(t, st, "album", "match_key", "mbid:"+keyed)
		if _, err := st.MergeEntity(ctx, model.MergeAlbum, survivor, loser); err != nil {
			t.Fatalf("merge: %v", err)
		}
		files := catalogFiles(t, st)
		clearEntityMBID(t, st, model.MergeAlbum, survivor)
		wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[1]: {keyed}})
	})
}

// TestAHandSetKeepingAnEnrichedIDOwesItWhereItIsNotWritten: a person setting the id
// enrichment matched, to lock it, takes it over from enrichment, whose tag write reached
// one file only. The other file owes the set from then on, and a later clear owes the strip
// on the file the id reached alone.
func TestAHandSetKeepingAnEnrichedIDOwesItWhereItIsNotWritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "59605960-5960-5960-5960-596059605960"
	st, album, files := twoUntaggedMembers(t)
	at := enrichAlbumID(t, st, album, id)
	if err := st.SettleEnrichmentWrite(ctx, files[0], 0, at, 0); err != nil {
		t.Fatalf("settle the write: %v", err)
	}
	writeReleaseIDs(t, st, files[0], model.ReleaseIDs{Release: id})
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": id},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("set the same id by hand: %v", err)
	}
	if d := owedRowDetail(t, st, files[0], model.OwedAlbumMBID); d != "" {
		t.Errorf("row on the written file = %q, want none", d)
	}
	if d := owedRowDetail(t, st, files[1], model.OwedAlbumMBID); d == "" || strings.Contains(d, "gave up") {
		t.Errorf("row on the file the write never reached = %q, want it owing the set", d)
	}
	reclearEntityMBID(t, st, model.MergeAlbum, album)
	wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[0]: {id}})
	if d := owedRowDetail(t, st, files[1], model.OwedAlbumMBID); d != "" {
		t.Errorf("row on the file the id never reached after the clear = %q, want it gone", d)
	}
}

// TestASameIDSetAsEnrichmentKeepsWhereItReached: an edit attributed to enrichment that
// keeps the id names it on the files it reached before, whether enrichment's tag write or
// a hand set's write-back put it there, so a later clear owes the strip on those files.
func TestASameIDSetAsEnrichmentKeepsWhereItReached(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "61626162-6162-6162-6162-616261626162"
	enrichment := model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}
	reassert := func(t *testing.T, st *Store, album model.PID) {
		t.Helper()
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": id},
			enrichment, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
			t.Fatalf("set the same id as enrichment: %v", err)
		}
	}
	t.Run("after enrichment's write", func(t *testing.T) {
		t.Parallel()
		st, album, files := twoUntaggedMembers(t)
		at := enrichAlbumID(t, st, album, id)
		if err := st.SettleEnrichmentWrite(ctx, files[0], 0, at, 0); err != nil {
			t.Fatalf("settle the write: %v", err)
		}
		writeReleaseIDs(t, st, files[0], model.ReleaseIDs{Release: id})
		reassert(t, st, album)
		reclearEntityMBID(t, st, model.MergeAlbum, album)
		wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[0]: {id}})
	})
	t.Run("after a hand set's write-back", func(t *testing.T) {
		t.Parallel()
		st, album, files := twoUntaggedMembers(t)
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"mbid": id},
			model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceNone); err != nil {
			t.Fatalf("set by hand: %v", err)
		}
		if err := st.SettleTagWriteOwed(ctx, files[0], []string{model.OwedAlbumMBID}); err != nil {
			t.Fatalf("settle the set: %v", err)
		}
		writeReleaseIDs(t, st, files[0], model.ReleaseIDs{Release: id})
		reassert(t, st, album)
		reclearEntityMBID(t, st, model.MergeAlbum, album)
		wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[0]: {id}})
	})
}

// TestARetagNamingTheEnrichedIDOwesItsStrip: a file retagged by hand with the id
// enrichment matched names it, though no tag write put it there, so the scan reading it
// records that, and a clear owes that file its strip.
func TestARetagNamingTheEnrichedIDOwesItsStrip(t *testing.T) {
	t.Parallel()
	const id = "4e4f4e4f-4e4f-4e4f-4e4f-4e4f4e4f4e4f"
	st, album, files := twoUntaggedMembers(t)
	enrichAlbumID(t, st, album, id)
	libID := int64(scalarInt(t, st, "SELECT id FROM library"))
	putTrack(t, st, libID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "eT1", content: "cT1-retagged",
		title: "T1", artist: "Alpha", albumArt: "Alpha", album: "One", genre: "Rock", year: 2001, durationMS: 100,
		mbRelease: id,
	})
	if got := scalarStr(t, st, "SELECT a.pid FROM album a JOIN track t ON t.album_id = a.id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title = 'T1'"); got != string(album) {
		t.Fatalf("the retagged member sits on %s, want %s", got, album)
	}
	clearEntityMBID(t, st, model.MergeAlbum, album)
	wantStrips(t, st, model.OwedAlbumMBID, map[model.PID][]string{files[0]: {id}})
}

// artMarkers counts an entity's art backfill markers.
func artMarkers(t *testing.T, st *Store, et model.ArtEntity, id int64) int {
	t.Helper()
	front, aux := artBackfillHalfTypes(et)
	return scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type IN (?, ?) AND entity_id = ?", front, aux, id)
}

// artRows counts an entity's art rows.
func artRows(t *testing.T, st *Store, et model.ArtEntity, id int64) int {
	t.Helper()
	return scalarInt(t, st, "SELECT COUNT(*) FROM art_map WHERE entity_type = ? AND entity_id = ?", string(et), id)
}

// TestEntityEditSameIDKeepsArtAndMarkers: setting the id an entity already holds asks
// nothing new of a provider, so the art enrichment fetched under it and the backfill's
// markers stand. That is how a host pays an owed id, by setting it again with write-back.
func TestEntityEditSameIDKeepsArtAndMarkers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := model.Attribution{Source: model.SourceUser}
	front := model.ArtHalf{Asked: true, Provider: "mock"}
	check := func(t *testing.T, st *Store, et model.MergeEntity, art model.ArtEntity, pid model.PID, id int64, mbid string) {
		t.Helper()
		rows, markers := artRows(t, st, art, id), artMarkers(t, st, art, id)
		if rows == 0 || markers == 0 {
			t.Fatalf("fixture: %d art rows and %d markers, want some of each", rows, markers)
		}
		if _, err := st.EditEntityFields(ctx, et, pid, map[string]string{"mbid": strings.ToUpper(mbid)},
			user, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatalf("set the same id: %v", err)
		}
		if n := artRows(t, st, art, id); n != rows {
			t.Errorf("art rows after the same id = %d, want %d", n, rows)
		}
		if n := artMarkers(t, st, art, id); n != markers {
			t.Errorf("art markers after the same id = %d, want %d", n, markers)
		}
		assertVerifyClean(t, st)
	}

	t.Run("album", func(t *testing.T) {
		const release = "49494949-4949-4949-4949-494949494949"
		st, album := twoTaggedMembers(t, release)
		id := entityIDByCol(t, st, "album", "pid", string(album))
		if err := st.ApplyAlbumArtBackfill(ctx, model.AlbumArtBackfill{
			AlbumID: id, PID: album, Front: front, Aux: front, Art: rgEnrichArt("al-front"),
			AuxArt: map[model.ArtRole]*model.ArtImage{model.ArtRoleBack: rgEnrichArt("al-back")},
		}); err != nil {
			t.Fatalf("album art backfill: %v", err)
		}
		check(t, st, model.MergeAlbum, model.ArtAlbum, album, id, release)
	})

	t.Run("release group", func(t *testing.T) {
		const rgMBID = "4a4a4a4a-4a4a-4a4a-4a4a-4a4a4a4a4a4a"
		st, group, id := rgArtFixture(t, rgMBID)
		if err := st.ApplyReleaseGroupArtBackfill(ctx, model.ReleaseGroupArtBackfill{
			ReleaseGroupID: id, PID: group, Front: front, Aux: front, Art: rgEnrichArt("rg-front"),
			AuxArt: map[model.ArtRole]*model.ArtImage{model.ArtRoleDisc: rgEnrichArt("rg-disc")},
		}); err != nil {
			t.Fatalf("group art backfill: %v", err)
		}
		check(t, st, model.MergeReleaseGroup, model.ArtReleaseGroup, group, id, rgMBID)
	})

	t.Run("artist", func(t *testing.T) {
		const artistMBID = "4b4b4b4b-4b4b-4b4b-4b4b-4b4b4b4b4b4b"
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
			title: "T1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001, durationMS: 100})
		artist := entityPIDByCol(t, st, "artist", "name", "Alpha")
		id := entityIDByCol(t, st, "artist", "name", "Alpha")
		if err := st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{
			ArtistID: id, PID: artist, Matched: true, MBID: artistMBID,
		}); err != nil {
			t.Fatalf("enrich artist: %v", err)
		}
		if err := st.ApplyArtistArtBackfill(ctx, model.ArtistArtBackfill{
			ArtistID: id, PID: artist, Front: front, Aux: front, Art: rgEnrichArt("ar-front"),
			AuxArt: map[model.ArtRole]*model.ArtImage{model.ArtRoleBackground: rgEnrichArt("ar-background")},
		}); err != nil {
			t.Fatalf("artist art backfill: %v", err)
		}
		check(t, st, model.MergeArtist, model.ArtArtist, artist, id, artistMBID)
	})
}

// TestEntityEditUnchangedBarcodeKeepsMarkers: an album's barcode set to the value it
// already holds is no new evidence, so a release match that found nothing and the art
// backfill's markers both stand.
func TestEntityEditUnchangedBarcodeKeepsMarkers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	const barcode = "0075992739429"
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
		title: "T1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001, barcode: barcode, durationMS: 100})
	album := entityPIDByCol(t, st, "album", "title", "One")
	id := entityIDByCol(t, st, "album", "title", "One")
	if err := st.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: id, PID: album, Provider: "musicbrainz:edition"}); err != nil {
		t.Fatalf("release match: %v", err)
	}
	if err := st.ApplyAlbumArtBackfill(ctx, model.AlbumArtBackfill{
		AlbumID: id, PID: album, Front: model.ArtHalf{Asked: true, Provider: "mock"}, Art: rgEnrichArt("al-front"),
	}); err != nil {
		t.Fatalf("album art backfill: %v", err)
	}
	const identity = "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'album' AND entity_id = ? AND matched = 0"
	markers := artMarkers(t, st, model.ArtAlbum, id)
	if scalarInt(t, st, identity, id) != 1 || markers == 0 {
		t.Fatalf("fixture: want the unmatched marker and art markers")
	}
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"barcode": barcode},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit barcode: %v", err)
	}
	if n := scalarInt(t, st, identity, id); n != 1 {
		t.Errorf("unmatched markers after the same barcode = %d, want 1", n)
	}
	if n := artMarkers(t, st, model.ArtAlbum, id); n != markers {
		t.Errorf("art markers after the same barcode = %d, want %d", n, markers)
	}
}

// reclearEntityMBID repeats clearEntityMBID over the lock the first clear set, as a retry
// of its strip does.
func reclearEntityMBID(t *testing.T, st *Store, et model.MergeEntity, pid model.PID) *model.EntityEditReport {
	t.Helper()
	rep, err := st.EditEntityFields(context.Background(), et, pid, map[string]string{"mbid": ""},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceAll)
	if err != nil {
		t.Fatalf("clear %s mbid again: %v", et, err)
	}
	return rep
}

// TestEntityEditClearWithNothingToDisownKeepsArt: a clear repeated once the entity holds
// no id (the way a host retries a strip) takes back nothing, so what enrichment found
// since the first clear stands, its identity marker included.
func TestEntityEditClearWithNothingToDisownKeepsArt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	front := model.ArtHalf{Asked: true, Provider: "mock"}

	t.Run("album", func(t *testing.T) {
		st, album := twoTaggedMembers(t, "4c4c4c4c-4c4c-4c4c-4c4c-4c4c4c4c4c4c")
		id := entityIDByCol(t, st, "album", "pid", string(album))
		clearEntityMBID(t, st, model.MergeAlbum, album)
		if err := st.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: id, PID: album, Provider: "musicbrainz:edition"}); err != nil {
			t.Fatalf("release match: %v", err)
		}
		if err := st.ApplyAlbumArtBackfill(ctx, model.AlbumArtBackfill{AlbumID: id, PID: album, Front: front, Art: rgEnrichArt("al-front")}); err != nil {
			t.Fatalf("album art backfill: %v", err)
		}
		rows, markers := artRows(t, st, model.ArtAlbum, id), artMarkers(t, st, model.ArtAlbum, id)
		rep := reclearEntityMBID(t, st, model.MergeAlbum, album)
		if len(rep.ClearedIDs) != 0 {
			t.Errorf("cleared ids = %v, want none", rep.ClearedIDs)
		}
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'album' AND entity_id = ?", id); n != 1 {
			t.Errorf("identity markers after the repeat = %d, want 1", n)
		}
		if n := artRows(t, st, model.ArtAlbum, id); n != rows {
			t.Errorf("art rows after the repeat = %d, want %d", n, rows)
		}
		if n := artMarkers(t, st, model.ArtAlbum, id); n != markers {
			t.Errorf("art markers after the repeat = %d, want %d", n, markers)
		}
	})

	t.Run("release group", func(t *testing.T) {
		st, group, id := rgArtFixture(t, "4d4d4d4d-4d4d-4d4d-4d4d-4d4d4d4d4d4d")
		clearEntityMBID(t, st, model.MergeReleaseGroup, group)
		if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{ReleaseGroupID: id, PID: group}); err != nil {
			t.Fatalf("group enrichment: %v", err)
		}
		if err := st.ApplyReleaseGroupArtBackfill(ctx, model.ReleaseGroupArtBackfill{
			ReleaseGroupID: id, PID: group, Front: front, Art: rgEnrichArt("rg-front"),
		}); err != nil {
			t.Fatalf("group art backfill: %v", err)
		}
		rows, markers := artRows(t, st, model.ArtReleaseGroup, id), artMarkers(t, st, model.ArtReleaseGroup, id)
		reclearEntityMBID(t, st, model.MergeReleaseGroup, group)
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'release_group' AND entity_id = ?", id); n != 1 {
			t.Errorf("identity markers after the repeat = %d, want 1", n)
		}
		if n := artRows(t, st, model.ArtReleaseGroup, id); n != rows {
			t.Errorf("art rows after the repeat = %d, want %d", n, rows)
		}
		if n := artMarkers(t, st, model.ArtReleaseGroup, id); n != markers {
			t.Errorf("art markers after the repeat = %d, want %d", n, markers)
		}
	})
}

// TestEntityEditUnchangedValueAnnouncesOnlyTheEntity: an edit that moves no value still
// writes its curation row, so the entity's delta goes out, but no member changed and none
// is announced. A changed value announces every member as well.
func TestEntityEditUnchangedValueAnnouncesOnlyTheEntity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One", label: "Harvest", durationMS: 100,
		})
	}
	album := entityPIDByCol(t, st, "album", "title", "One")
	for _, c := range []struct {
		label string
		items int
	}{{"Harvest", 0}, {"EMI", 2}} {
		seq, err := st.LatestChangeSeq(ctx)
		if err != nil {
			t.Fatalf("seq: %v", err)
		}
		if _, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"label": c.label},
			model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceNone); err != nil {
			t.Fatalf("edit label %q: %v", c.label, err)
		}
		if n := changeCountFor(t, st, seq, "album", string(album), model.OpUpdate); n != 1 {
			t.Errorf("label %q: album updates = %d, want 1", c.label, n)
		}
		if n := changeCount(t, st, seq, "item", model.OpUpdate); n != c.items {
			t.Errorf("label %q: item updates = %d, want %d", c.label, n, c.items)
		}
	}
}

// matchedArtistFixture scans Alpha, Beta and Alfa, has enrichment match Beta and then
// Alpha on its id with a sort name, two alternate names and a relation each way with Beta,
// and merges Alfa into Alpha, which keeps that spelling although enrichment listed it
// first. It returns the store and Alpha's pid and row id.
func matchedArtistFixture(t *testing.T, alphaMBID string) (*Store, model.PID, int64) {
	t.Helper()
	ctx := context.Background()
	st, lib := entityFixture(t)
	for _, a := range []string{"Alpha", "Beta", "Alfa"} {
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/" + a + "/01.flac", essence: "e" + a, content: "c" + a,
			title: "T" + a, artist: a, albumArt: a, album: "One " + a, durationMS: 100})
	}
	alpha, alphaID := entityPIDByCol(t, st, "artist", "name", "Alpha"), entityIDByCol(t, st, "artist", "name", "Alpha")
	beta, betaID := entityPIDByCol(t, st, "artist", "name", "Beta"), entityIDByCol(t, st, "artist", "name", "Beta")
	const betaMBID = "b0b0b0b0-b0b0-b0b0-b0b0-b0b0b0b0b0b0"
	for _, e := range []model.ArtistEnrichment{
		{ArtistID: betaID, PID: beta, Matched: true, MBID: betaMBID},
		{ArtistID: alphaID, PID: alpha, Matched: true, MBID: alphaMBID, SortName: "Alpha, The",
			Aliases:   []string{"Alpha Band", "Alfa"},
			Relations: []model.ArtistRelationInput{{TargetMBID: betaMBID, Kind: model.RelationMemberOf}}},
		{ArtistID: betaID, PID: beta, Matched: true, MBID: betaMBID,
			Relations: []model.ArtistRelationInput{{TargetMBID: alphaMBID, Kind: model.RelationSimilar}}},
	} {
		if err := st.ApplyArtistEnrichment(ctx, e); err != nil {
			t.Fatalf("enrich %s: %v", e.PID, err)
		}
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, alpha, entityPIDByCol(t, st, "artist", "name", "Alfa")); err != nil {
		t.Fatalf("merge Alfa: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist_relation WHERE src_id = ? OR dst_id = ?", alphaID, alphaID); n != 2 {
		t.Fatalf("fixture: %d relations name Alpha, want 2", n)
	}
	return st, alpha, alphaID
}

// artistAliasNames lists an artist's alternate names in name order.
func artistAliasNames(t *testing.T, st *Store, artistID int64) []string {
	t.Helper()
	rows, err := st.rdb().QueryContext(context.Background(),
		"SELECT name FROM artist_alias WHERE artist_id = ? AND is_primary = 0 ORDER BY name", artistID)
	if err != nil {
		t.Fatalf("aliases: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// queuedArtist returns the target the artist walk pages out for an artist, nil when it is
// not queued.
func queuedArtist(t *testing.T, st *Store, artistID int64) *model.EnrichTarget {
	t.Helper()
	targets, err := st.ArtistsNeedingEnrichment(context.Background(), model.EnrichQueueOptions{}, 0, 100, nil)
	if err != nil {
		t.Fatalf("artist queue: %v", err)
	}
	for i := range targets {
		if targets[i].ID == artistID {
			return &targets[i]
		}
	}
	return nil
}

// TestArtistIDClearTakesBackWhatWasMatchedOnIt: clearing an artist's id, lock and all as
// the CLI does, drops the identity marker, enrichment's alternate names and the relations
// naming the artist, keeps a spelling a merge kept, and queues the artist again.
func TestArtistIDClearTakesBackWhatWasMatchedOnIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, alpha, id := matchedArtistFixture(t, "a1a1a1a1-a1a1-a1a1-a1a1-a1a1a1a1a1a1")
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, alpha, map[string]string{"mbid": ""},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'artist' AND entity_id = ?", id); n != 0 {
		t.Errorf("identity markers after the clear = %d, want 0", n)
	}
	if got := artistAliasNames(t, st, id); !slices.Equal(got, []string{"Alfa"}) {
		t.Errorf("aliases after the clear = %q, want only the kept Alfa", got)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist_relation WHERE src_id = ? OR dst_id = ?", id, id); n != 0 {
		t.Errorf("relations naming the artist after the clear = %d, want 0", n)
	}
	if queuedArtist(t, st, id) == nil {
		t.Error("the cleared artist is not queued for enrichment")
	}
	assertVerifyClean(t, st)
}

// TestArtistIDCorrectionAsksAgainUnderTheNewID: correcting an artist's id takes back what
// the old one was matched on, as a clear does, queues the artist with the new id, and the
// lookup of that id lands its names.
func TestArtistIDCorrectionAsksAgainUnderTheNewID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const fixed = "a2a2a2a2-a2a2-a2a2-a2a2-a2a2a2a2a2a2"
	st, alpha, id := matchedArtistFixture(t, "a1a1a1a1-a1a1-a1a1-a1a1-a1a1a1a1a1a1")
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, alpha, map[string]string{"mbid": fixed},
		model.Attribution{Source: model.SourceUser}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("correct: %v", err)
	}
	if got := artistAliasNames(t, st, id); !slices.Equal(got, []string{"Alfa"}) {
		t.Errorf("aliases after the correction = %q, want only the kept Alfa", got)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist_relation WHERE src_id = ? OR dst_id = ?", id, id); n != 0 {
		t.Errorf("relations naming the artist after the correction = %d, want 0", n)
	}
	target := queuedArtist(t, st, id)
	if target == nil || target.MBID != fixed {
		t.Fatalf("queued target after the correction = %+v, want the artist with the new id", target)
	}
	if err := st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{
		ArtistID: id, PID: alpha, Matched: true, MBID: fixed, Aliases: []string{"Alpha Ensemble"},
	}); err != nil {
		t.Fatalf("enrich under the new id: %v", err)
	}
	if got := artistAliasNames(t, st, id); !slices.Equal(got, []string{"Alfa", "Alpha Ensemble"}) {
		t.Errorf("aliases after the new lookup = %q, want the kept Alfa and the new id's name", got)
	}
	assertVerifyClean(t, st)
}

// TestReleaseGroupIDCorrectionAsksAgain: a corrected release-group id drops the identity
// marker as a clear does, so the group's type and genres are asked under the new id.
func TestReleaseGroupIDCorrectionAsksAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const rgMBID = "c1c1c1c1-c1c1-c1c1-c1c1-c1c1c1c1c1c1"
	const fixed = "c2c2c2c2-c2c2-c2c2-c2c2-c2c2c2c2c2c2"
	st, group, id := rgArtFixture(t, rgMBID)
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
		ReleaseGroupID: id, PID: group, Matched: true, MBID: rgMBID, Type: "album",
	}); err != nil {
		t.Fatalf("enrich group: %v", err)
	}
	queued := func() *model.EnrichTarget {
		targets, err := st.ReleaseGroupsNeedingEnrichment(ctx, model.EnrichQueueOptions{}, 0, 100, false, nil)
		if err != nil {
			t.Fatalf("group queue: %v", err)
		}
		for i := range targets {
			if targets[i].ID == id {
				return &targets[i]
			}
		}
		return nil
	}
	if queued() != nil {
		t.Fatal("fixture: the matched group is still queued")
	}
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": fixed},
		model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceNone); err != nil {
		t.Fatalf("correct: %v", err)
	}
	if target := queued(); target == nil || target.MBID != fixed {
		t.Errorf("queued target after the correction = %+v, want the group with the new id", target)
	}
	assertVerifyClean(t, st)
}
