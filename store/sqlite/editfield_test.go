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

// editFixture scans one track and returns its item pid.
func editFixture(t *testing.T) (*Store, model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
		title: "Original", artist: "Alpha", albumArt: "Alpha", album: "One",
		genre: "Rock", year: 2001, composer: "Writer",
	})
	return st, itemPID(t, st)
}

func TestEditPlainFieldAndProvenance(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "comment", "hello world", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit comment: %v", err)
	}

	var comment string
	if err := st.rdb().QueryRowContext(ctx,
		"SELECT comment FROM track t JOIN playable_item pi ON pi.id=t.item_id WHERE pi.pid=?", string(pid)).Scan(&comment); err != nil {
		t.Fatalf("read comment: %v", err)
	}
	if comment != "hello world" {
		t.Fatalf("comment = %q, want %q", comment, "hello world")
	}

	rows, err := st.FieldProvenance(ctx, pid)
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("provenance rows = %d, want 1", len(rows))
	}
	got := rows[0]
	if got.Field != "comment" || got.Source != model.SourceUser || !got.Locked ||
		got.Value != "hello world" || got.Provider != "" {
		t.Fatalf("provenance = %+v, want user+locked comment with empty provider", got)
	}
}

func TestEditTitleRebuildsFTSAndSortKey(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "title", "Renamed Song", model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit title: %v", err)
	}

	v, err := st.ItemByPID(ctx, pid)
	if err != nil {
		t.Fatalf("get item: %v", err)
	}
	if v.Title != "Renamed Song" {
		t.Fatalf("title = %q, want %q", v.Title, "Renamed Song")
	}

	// sort_key follows the new title.
	var sortKey string
	if err := st.rdb().QueryRowContext(ctx, "SELECT sort_key FROM playable_item WHERE pid=?", string(pid)).Scan(&sortKey); err != nil {
		t.Fatalf("read sort_key: %v", err)
	}
	if want := model.SortKey("Renamed Song"); sortKey != want {
		t.Fatalf("sort_key = %q, want %q", sortKey, want)
	}

	// FTS finds the new title and not the old one.
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM search_fts WHERE search_fts MATCH 'renamed'"); n != 1 {
		t.Errorf("FTS match for new title = %d, want 1", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM search_fts WHERE search_fts MATCH 'original'"); n != 0 {
		t.Errorf("FTS still matches old title (%d), want 0", n)
	}

	// --no-lock recorded a user row that is not locked.
	rows, _ := st.FieldProvenance(ctx, pid)
	if len(rows) != 1 || rows[0].Locked {
		t.Fatalf("provenance = %+v, want one unlocked user row", rows)
	}
}

func TestEditArtistReResolvesEntitiesAndRollups(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "artist", "Beta", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit artist: %v", err)
	}

	v, err := st.ItemByPID(ctx, pid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v.Artist != "Beta" {
		t.Fatalf("artist = %q, want Beta", v.Artist)
	}

	// A new Beta artist exists and the track's FK points at it.
	var artistName string
	if err := st.rdb().QueryRowContext(ctx, `SELECT a.name FROM artist a
		JOIN track t ON t.artist_id = a.id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid=?`, string(pid)).Scan(&artistName); err != nil {
		t.Fatalf("read artist entity: %v", err)
	}
	if artistName != "Beta" {
		t.Fatalf("linked artist = %q, want Beta", artistName)
	}

	// Every artist keeps a rollup row (the recompute LEFT JOINs from artist), so an
	// artist that lost its last track is a harmless zero row, not db-verify drift.
	rep, err := st.VerifyDerived(ctx)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !rep.Consistent() {
		t.Fatalf("db verify not clean after artist edit: %+v", rep)
	}
}

// TestEditOrphansEntityKeepsVerifyClean fully orphans Alpha with a genuinely
// non-uniform batch (its two tracks move to two different artists, so the whole-set
// rename-in-place path pinned in editrename_test.go does not apply) and asserts Alpha
// survives as a zero-rollup ghost with db verify still clean (the edit adds no
// in-transaction entity GC).
func TestEditOrphansEntityKeepsVerifyClean(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Alpha/One/02.flac", essence: "e2", content: "c2",
		title: "S2", artist: "Alpha", albumArt: "Alpha", album: "One", year: 2001,
	})
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S1'"))
	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S2'"))

	_, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{
		{ItemPID: pid1, Fields: map[string]string{"artist": "Beta", "album_artist": "Beta"}},
		{ItemPID: pid2, Fields: map[string]string{"artist": "Gamma", "album_artist": "Gamma"}},
	}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone, false)
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	// Alpha is now unreferenced but keeps a zero rollup row.
	if n := scalarInt(t, st,
		"SELECT track_count FROM artist_rollup ar JOIN artist a ON a.id=ar.artist_id WHERE a.name='Alpha'"); n != 0 {
		t.Errorf("orphaned Alpha rollup track_count = %d, want 0", n)
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean after orphaning edit: %+v (err %v)", rep, err)
	}
}

func TestEditGenreUpdatesLinksAndVerifyClean(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "genre", "Jazz; Blues", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit genre: %v", err)
	}

	// item_genre now links Jazz and Blues, not Rock.
	names := map[string]bool{}
	rows, err := st.rdb().QueryContext(ctx, `SELECT g.name FROM item_genre ig
		JOIN genre g ON g.id = ig.genre_id
		JOIN playable_item pi ON pi.id = ig.item_id WHERE pi.pid=?`, string(pid))
	if err != nil {
		t.Fatalf("read genres: %v", err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names[n] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterating genres: %v", err)
	}
	rows.Close()
	if !names["Jazz"] || !names["Blues"] || names["Rock"] {
		t.Fatalf("genres = %v, want Jazz+Blues and not Rock", names)
	}

	// The denormalized column reflects the edit too.
	v, _ := st.ItemByPID(ctx, pid)
	if v.Genre != "Jazz; Blues" {
		t.Errorf("denormalized genre = %q, want %q", v.Genre, "Jazz; Blues")
	}

	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean after genre edit: %+v (err %v)", rep, err)
	}
}

// TestEditYearKeepsTheAlbum: the year keys no album, so editing it leaves the item on
// the album it was on, under the key that album already had.
func TestEditYearKeepsTheAlbum(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()
	albumID := scalarInt(t, st, "SELECT id FROM album")
	key0 := scalarStr(t, st, "SELECT match_key FROM album")

	if err := st.EditItemField(ctx, pid, "year", "1999", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit year: %v", err)
	}
	v, _ := st.ItemByPID(ctx, pid)
	if v.Year != 1999 {
		t.Fatalf("year = %d, want 1999", v.Year)
	}
	if n := countRows(t, st, "album"); n != 1 {
		t.Fatalf("albums = %d, want the item kept on its album", n)
	}
	if id := memberAlbumID(t, st, pid); id != albumID {
		t.Errorf("item album = %d, want kept %d", id, albumID)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != key0 {
		t.Errorf("album match_key = %q, want unchanged %q", k, key0)
	}
	if y := scalarInt(t, st, "SELECT year FROM album"); y != 1999 {
		t.Errorf("album year = %d, want its one member's 1999", y)
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean after year edit: %+v (err %v)", rep, err)
	}
}

func TestEditMultipleFieldsOneDelta(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	seq0, _ := st.LatestChangeSeq(ctx)
	err := st.EditItemFields(ctx, pid, map[string]string{
		"artist": "Gamma", "title": "New Title", "composer": "New Writer",
	}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone)
	if err != nil {
		t.Fatalf("edit fields: %v", err)
	}
	// Exactly one item delta for the whole multi-field edit.
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM change_log WHERE seq>? AND entity_type='item'", seq0); n != 1 {
		t.Errorf("item deltas = %d, want 1 for a multi-field edit", n)
	}
	// All three fields recorded provenance.
	rows, _ := st.FieldProvenance(ctx, pid)
	if len(rows) != 3 {
		t.Fatalf("provenance rows = %d, want 3", len(rows))
	}
}

// TestEditTrimsValueEverywhere verifies a store edit trims surrounding whitespace so
// the denormalized column, the resolved entity, and the recorded provenance all store
// the same value (not just the CLI-facing input).
func TestEditTrimsValueEverywhere(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "artist", "  Spaced Artist  ", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}
	// Denormalized column is trimmed.
	v, _ := st.ItemByPID(ctx, pid)
	if v.Artist != "Spaced Artist" {
		t.Errorf("view artist = %q, want %q", v.Artist, "Spaced Artist")
	}
	// The resolved artist entity name is trimmed (and matches the column).
	var name string
	if err := st.rdb().QueryRowContext(ctx, `SELECT a.name FROM artist a
		JOIN track t ON t.artist_id = a.id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid=?`, string(pid)).Scan(&name); err != nil {
		t.Fatalf("read entity: %v", err)
	}
	if name != "Spaced Artist" {
		t.Errorf("entity name = %q, want %q", name, "Spaced Artist")
	}
	// Provenance records the trimmed curated value.
	rows, _ := st.FieldProvenance(ctx, pid)
	if len(rows) != 1 || rows[0].Value != "Spaced Artist" {
		t.Errorf("provenance value = %+v, want trimmed %q", rows, "Spaced Artist")
	}
}

func TestEditRespectsLock(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.LockFields(ctx, pid, model.Attribution{}, "artist"); err != nil {
		t.Fatalf("lock: %v", err)
	}
	// Without force, editing a locked field is refused with CodeLocked.
	err := st.EditItemField(ctx, pid, "artist", "Delta", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone)
	if !waxerr.Is(err, waxerr.CodeLocked) {
		t.Fatalf("edit locked field: want CodeLocked, got %v", err)
	}
	v, _ := st.ItemByPID(ctx, pid)
	if v.Artist != "Alpha" {
		t.Fatalf("artist changed despite lock: %q", v.Artist)
	}
	// With force it goes through.
	if err := st.EditItemField(ctx, pid, "artist", "Delta", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceAll); err != nil {
		t.Fatalf("forced edit: %v", err)
	}
	v, _ = st.ItemByPID(ctx, pid)
	if v.Artist != "Delta" {
		t.Fatalf("forced artist = %q, want Delta", v.Artist)
	}
}

// TestEditLocksAgainstEnrichment checks that once a user edit auto-locks a field, a
// later enrichment write to it is refused.
func TestEditLocksAgainstEnrichment(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "genre", "Jazz", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit genre: %v", err)
	}
	// Enrichment (fill-when-empty, lock-respecting) must not overwrite the locked field.
	err := st.SetFieldProvenance(ctx, pid, "genre",
		model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}, "Pop", false)
	if !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("enrichment over user-locked field: want CodeConflict, got %v", err)
	}
}

func TestEditRejectsBadInput(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "not_a_field", "x", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("unknown field: want CodeInvalid, got %v", err)
	}
	if err := st.EditItemField(ctx, pid, "year", "not-a-number", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("bad year: want CodeInvalid, got %v", err)
	}
	for _, f := range []string{"year", "track_no", "disc_no"} {
		if err := st.EditItemField(ctx, pid, f, "-5", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("negative %s: want CodeInvalid, got %v", f, err)
		}
	}
	if err := st.EditItemField(ctx, "01J0NONEXISTENT0000000000", "title", "x", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("unknown item: want CodeNotFound, got %v", err)
	}
}

// TestLockIsKindAware verifies lock/unlock reject a field that does not apply to the
// item's kind (the whitelist is the track∪book union, but a track cannot carry an
// author lock, nor a book an album_artist lock), while a valid same-kind field works.
func TestLockIsKindAware(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	track, trackPID := editFixture(t)
	book, bookPID := bookEditFixture(t)

	// A track field on a track and a book field on a book are lockable.
	if err := track.LockFields(ctx, trackPID, model.Attribution{}, "artist"); err != nil {
		t.Errorf("lock track artist: %v", err)
	}
	if err := book.LockFields(ctx, bookPID, model.Attribution{}, "author"); err != nil {
		t.Errorf("lock book author: %v", err)
	}
	// Cross-kind fields are rejected as invalid, not stored as junk provenance.
	if err := track.LockFields(ctx, trackPID, model.Attribution{}, "author"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("lock track author: want CodeInvalid, got %v", err)
	}
	if err := book.LockFields(ctx, bookPID, model.Attribution{}, "album_artist"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("lock book album_artist: want CodeInvalid, got %v", err)
	}
	// No junk rows landed for the rejected cross-kind locks.
	if n := scalarInt(t, track, "SELECT COUNT(*) FROM field_provenance WHERE field='author'"); n != 0 {
		t.Errorf("track author provenance rows = %d, want 0", n)
	}
}

func TestFileSharedOrVirtual(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "S", artist: "X", album: "A"})

	var filePID string
	if err := st.rdb().QueryRowContext(ctx, "SELECT pid FROM file LIMIT 1").Scan(&filePID); err != nil {
		t.Fatalf("read file pid: %v", err)
	}
	// A normal single-item file is not shared.
	shared, err := st.FileSharedOrVirtual(ctx, model.PID(filePID))
	if err != nil {
		t.Fatalf("shared check: %v", err)
	}
	if shared {
		t.Fatalf("single-item file reported as shared")
	}

	// Give the file an offset-bearing edge to a second item, which makes it virtual.
	var fileID int64
	_ = st.rdb().QueryRowContext(ctx, "SELECT id FROM file WHERE pid=?", filePID).Scan(&fileID)
	_, err = st.wdb().ExecContext(ctx, `INSERT INTO playable_item(pid, kind, state, title, sort_key, identity_key, created_at, updated_at)
		VALUES ('01J0VIRTUAL00000000000000','track','present','V','v','virt:1',1,1)`)
	if err != nil {
		t.Fatalf("insert virtual item: %v", err)
	}
	var vid int64
	_ = st.rdb().QueryRowContext(ctx, "SELECT id FROM playable_item WHERE pid='01J0VIRTUAL00000000000000'").Scan(&vid)
	if _, err := st.wdb().ExecContext(ctx,
		"INSERT INTO item_file(item_id, file_id, role, position, start_frames, end_frames) VALUES (?,?,'primary',0,0,75)", vid, fileID); err != nil {
		t.Fatalf("insert virtual edge: %v", err)
	}
	shared, err = st.FileSharedOrVirtual(ctx, model.PID(filePID))
	if err != nil {
		t.Fatalf("shared check 2: %v", err)
	}
	if !shared {
		t.Fatalf("multi-item offset-bearing file not reported as shared")
	}
}

// TestEditCarriesTheCallersAttribution: an edit records the source and provider the
// caller supplied rather than a source the store invented, which is what lets a program
// that fetched a value say so.
func TestEditCarriesTheCallersAttribution(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "comment", "fetched",
		model.Attribution{Source: model.SourceEnrichment, Provider: "itunes"}, model.LockOf(false).By(nil), model.ForceNone); err != nil {
		t.Fatalf("stamped edit: %v", err)
	}
	var source, provider string
	if err := st.rdb().QueryRowContext(ctx,
		"SELECT source, COALESCE(provider,'') FROM field_provenance WHERE field='comment'").
		Scan(&source, &provider); err != nil {
		t.Fatalf("read provenance: %v", err)
	}
	if source != string(model.SourceEnrichment) || provider != "itunes" {
		t.Errorf("row = %q/%q, want enrichment/itunes", source, provider)
	}

	// And an edit that names no origin is still a user edit, which is what keeps every
	// existing caller writing exactly what it always did.
	if err := st.EditItemField(ctx, pid, "comment", "typed", model.Attribution{}, model.LockOf(false).By(nil), model.ForceNone); err != nil {
		t.Fatalf("unstamped edit: %v", err)
	}
	if err := st.rdb().QueryRowContext(ctx,
		"SELECT source, COALESCE(provider,'') FROM field_provenance WHERE field='comment'").
		Scan(&source, &provider); err != nil {
		t.Fatalf("read provenance: %v", err)
	}
	if source != string(model.SourceUser) || provider != "" {
		t.Errorf("row = %q/%q, want user with no provider", source, provider)
	}
}

// TestScalarEditRefusesWhatAScalarRowCannotHold: the artifact-only sources have no
// meaning on a scalar field, and a scalar row has no column for a fetch URL, so both
// are refused rather than dropped.
func TestScalarEditRefusesWhatAScalarRowCannotHold(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	for _, attr := range []model.Attribution{
		{Source: model.SourceSidecar},
		{Source: model.SourceFeed},
		{Source: model.SourceEnrichment},
		{Source: model.SourceUser, SourceURL: "https://example/cover.png"},
	} {
		if err := st.EditItemField(ctx, pid, "comment", "x", attr, model.LockOf(true).By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("edit with %+v = %v, want CodeInvalid", attr, err)
		}
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM field_provenance WHERE field='comment'"); n != 0 {
		t.Errorf("%d comment provenance rows after refused edits, want 0", n)
	}
}

// TestEditWithLockUnchangedLeavesTheLockStanding is the fix for a caller that only meant
// to change a value: it no longer has to state a lock intent it never formed, and a
// forced edit no longer releases a lock it never read.
func TestEditWithLockUnchangedLeavesTheLockStanding(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()

	if err := st.EditItemField(ctx, pid, "comment", "first", model.Attribution{}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("locking edit: %v", err)
	}
	if err := st.EditItemField(ctx, pid, "comment", "second", model.Attribution{}, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
		t.Fatalf("forced edit leaving the lock alone: %v", err)
	}
	if n := scalarInt(t, st, "SELECT locked FROM field_provenance WHERE field='comment'"); n != 1 {
		t.Errorf("locked = %d after an unchanged-lock edit, want the lock still standing", n)
	}
	var value string
	if err := st.rdb().QueryRowContext(ctx,
		"SELECT COALESCE(value,'') FROM field_provenance WHERE field='comment'").Scan(&value); err != nil {
		t.Fatalf("read value: %v", err)
	}
	if value != "second" {
		t.Errorf("value = %q, want the edit to have applied", value)
	}

	// An unlocked field left unchanged stays unlocked, and a fresh row inserts unlocked.
	if err := st.EditItemField(ctx, pid, "title", "T", model.Attribution{}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("fresh unchanged-lock edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT locked FROM field_provenance WHERE field='title'"); n != 0 {
		t.Errorf("locked = %d on a fresh row, want 0", n)
	}
	if err := st.EditItemField(ctx, pid, "comment", "third", model.Attribution{}, model.LockOff.By(nil), model.ForceAll); err != nil {
		t.Fatalf("unlocking edit: %v", err)
	}
	if n := scalarInt(t, st, "SELECT locked FROM field_provenance WHERE field='comment'"); n != 0 {
		t.Errorf("locked = %d after an explicit unlock, want 0", n)
	}
}

// TestEditRefusesAnUnknownLockInstruction keeps the lock vocabulary closed the way the
// art-role one is.
func TestEditRefusesAnUnknownLockInstruction(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	if err := st.EditItemField(context.Background(), pid, "comment", "x",
		model.Attribution{}, model.LockChange("yes").By(nil), model.ForceNone); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("unknown lock instruction = %v, want CodeInvalid", err)
	}
}

// TestEditKeepsMBIDKeyedAlbum: the release id a track's file names holds it on the album keyed
// on that id through an edit of anything but its album title, and nothing re-keys the album.
// Another title takes that track, and it alone, to an album of its own.
func TestEditKeepsMBIDKeyedAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const release, group = "22222222-2222-2222-2222-222222222222", "11111111-1111-1111-1111-111111111111"
	var pids []model.PID
	for _, n := range []string{"1", "2"} {
		s := xTrack("Alpha", "One", n)
		s.albumArt, s.genre, s.year, s.mbReleaseGroup, s.mbRelease = "Alpha", "Rock", 2001, group, release
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	for _, edits := range []map[string]string{{"genre": "Jazz"}, {"year": "1999"}, {"artist": "Beta"}, {"album_artist": "Beta"}} {
		if err := st.EditItemFields(ctx, pids[0], edits, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatalf("edit %v: %v", edits, err)
		}
		wantOneAlbum(t, st, album, pids, 1, 1)
	}
	if err := st.EditItemField(ctx, pids[1], "album", "Renamed", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit album: %v", err)
	}
	if a, b := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[1]); a != album || b == album {
		t.Errorf("the tracks sit on %s and %s, want the first alone on %s", a, b, album)
	}
	for title, key := range map[string]string{"One": "mbid:" + release, "Renamed": "al:rg:alpha\x1frenamed\x1f\x1f\x1flib one"} {
		if got := scalarStr(t, st, "SELECT match_key FROM album WHERE title = ?", title); got != key {
			t.Errorf("album %s is keyed %q, want %q", title, got, key)
		}
	}
	assertVerifyClean(t, st)
}

// TestEditYearUnderMBIDReleaseGroup is the heuristic-album sibling: with only the
// release-group mbid set, a partial-member year edit leaves that member on its album
// (the year keys nothing), under the same mbid-keyed RG row.
func TestEditYearUnderMBIDReleaseGroup(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const rgMBID = "33333333-3333-3333-3333-333333333333"
	for i, title := range []string{"T1", "T2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/Alpha/One/0" + string(rune('1'+i)) + ".flac", essence: "e" + title, content: "c" + title,
			title: title, artist: "Alpha", albumArt: "Alpha", album: "One",
			year: 2001, mbReleaseGroup: rgMBID,
		})
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("rg rows = %d, want 1", n)
	}
	rgID := scalarInt(t, st, "SELECT id FROM release_group")
	albumID := scalarInt(t, st, "SELECT id FROM album")

	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='T1'"))
	if err := st.EditItemField(ctx, pid1, "year", "1999",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit year: %v", err)
	}
	// The member stays on its album, under the same RG.
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("rg rows after year edit = %d, want 1", n)
	}
	if n := countRows(t, st, "album"); n != 1 {
		t.Fatalf("album rows after year edit = %d, want 1", n)
	}
	if id := memberAlbumID(t, st, pid1); id != albumID {
		t.Fatalf("member's album = %d, want kept %d", id, albumID)
	}
	if y := scalarInt(t, st, "SELECT year FROM album"); y != 2001 {
		t.Errorf("album year = %d, want 2001: its two members disagree, so the later", y)
	}
	if id := scalarInt(t, st, `SELECT al.release_group_id FROM track t
		JOIN album al ON al.id = t.album_id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid=?`, string(pid1)); id != rgID {
		t.Fatalf("member's release group = %d, want %d", id, rgID)
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean: %+v (err %v)", rep, err)
	}
}

// TestEditKeepsSplitCreditAnchor pins the derived-credit anchor: a single-frame
// "A feat. B" credit with no album_artist anchors its release group on the raw string
// at scan time, and an unrelated edit must not move that anchor onto the split primary.
// A stated multi-value list, by contrast, anchors on its first artist and keeps doing
// so across an edit (the curated/stated branch keeps the loaded list).
func TestEditKeepsSplitCreditAnchor(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/one/01.flac", essence: "e1", content: "c1",
		title: "S1", artist: "A feat. B", album: "One",
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/two/01.flac", essence: "e2", content: "c2",
		title: "S2", artist: "X", artists: []string{"X", "Y"}, album: "Two",
	})
	keyOne := scalarStr(t, st, "SELECT match_key FROM album WHERE title='One'")
	keyTwo := scalarStr(t, st, "SELECT match_key FROM album WHERE title='Two'")

	attr := model.Attribution{Source: model.SourceUser}
	pid1 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S1'"))
	if err := st.EditItemField(ctx, pid1, "genre", "Jazz", attr, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit genre: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE title='One'"); n != 1 {
		t.Fatalf("album rows for One = %d, want 1 (derived credit re-anchored on the raw string)", n)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE title='One'"); k != keyOne {
		t.Fatalf("album One match_key = %q, want unchanged %q", k, keyOne)
	}

	pid2 := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='S2'"))
	if err := st.EditItemField(ctx, pid2, "genre", "Jazz", attr, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit genre: %v", err)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE title='Two'"); n != 1 {
		t.Fatalf("album rows for Two = %d, want 1 (stated list keeps its first-artist anchor)", n)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE title='Two'"); k != keyTwo {
		t.Fatalf("album Two match_key = %q, want unchanged %q", k, keyTwo)
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean: %+v (err %v)", rep, err)
	}
}

// TestEditKeepsCaseDriftedDerivedCredit: the contributor list carries entity display
// names in the first-seen casing, so a derived credit whose spelling differs only in
// case from the entities it resolved onto must still read as derived; a genre edit
// then keeps the raw-credit anchor and the chain does not fork.
func TestEditKeepsCaseDriftedDerivedCredit(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	// Track 1 spells the entity "Alpha"; track 2's credit folds onto it lowercase.
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/solo/01.flac", essence: "d1", content: "d1",
		title: "Solo", artist: "Alpha", album: "Solo", year: 2001,
	})
	putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/duet/01.flac", essence: "d2", content: "d2",
		title: "Duet", artist: "alpha feat. beta", album: "Duet", year: 2001,
	})
	keyDuet := scalarStr(t, st, "SELECT match_key FROM album WHERE title='Duet'")

	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='Duet'"))
	if err := st.EditItemField(ctx, pid, "genre", "Jazz",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit genre: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE title='Duet'"); n != 1 {
		t.Fatalf("album rows for Duet = %d, want 1 (case drift must not re-anchor)", n)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album WHERE title='Duet'"); k != keyDuet {
		t.Fatalf("Duet match_key = %q, want unchanged %q", k, keyDuet)
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean: %+v (err %v)", rep, err)
	}
}

// TestEditArtistSameValueKeepsRawAnchor: an artist edit stores the credit raw and
// lets resolution re-split it, so setting the field to the value it already holds on
// one member of a raw-anchored album computes the same keys a scan would and does
// not fork the member off its chain.
func TestEditArtistSameValueKeepsRawAnchor(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for i, title := range []string{"F1", "F2"} {
		putTrack(t, st, lib.ID, trackSpec{
			path: "/lib/feat/0" + string(rune('1'+i)) + ".flac", essence: "f" + title, content: "c" + title,
			title: title, artist: "A feat. B", album: "One", year: 2001,
		})
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1", n)
	}
	key0 := scalarStr(t, st, "SELECT match_key FROM album")

	pid := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title='F1'"))
	if err := st.EditItemField(ctx, pid, "artist", "A feat. B",
		model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit artist: %v", err)
	}

	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want 1 (a value-preserving credit edit must not fork)", n)
	}
	if k := scalarStr(t, st, "SELECT match_key FROM album"); k != key0 {
		t.Fatalf("album match_key = %q, want unchanged %q", k, key0)
	}
	// The credit still splits into two contributor entities.
	if n := scalarInt(t, st, `SELECT COUNT(*) FROM item_contributor ic
		JOIN playable_item pi ON pi.id = ic.item_id
		WHERE pi.pid=? AND ic.role='artist'`, string(pid)); n != 2 {
		t.Errorf("contributor rows = %d, want the split pair", n)
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Fatalf("db verify not clean: %+v (err %v)", rep, err)
	}
}

// TestEnrichFillFieldsFollowTheEditVocabulary pins the rule the fill sets are derived
// from, against the edit vocabularies they are carved out of. The two live in different
// packages, so a field added to trackEditFields or bookEditFields silently widens what an
// edit can write and would otherwise silently NOT widen what a provider may fill; this
// test is where that divergence surfaces.
//
// The rule: a kind's editable scalar fields, minus its own identity keys (a per-member
// write forks the entity), the title, genre (CapGenres owns it), the recording mbid
// (identity), the positions and flags a file's tags settle, the medium and the rest of the edition,
// which are its album's release's to say, the derived sorts, comment, a track's year, which the album rung fills, and
// the date, which a provider gives for the year.
func TestEnrichFillFieldsFollowTheEditVocabulary(t *testing.T) {
	t.Parallel()
	excluded := map[string]bool{
		"title": true, "genre": true, "mbid": true,
		"track_no": true, "disc_no": true, "track_total": true, "disc_total": true, "compilation": true, "explicit": true, "media": true,
		"composer_sort": true, "author_sort": true, "title_sort": true, "album_sort": true, "comment": true, "date": true,
		"artist_sort": true, "album_artist_sort": true, "barcode": true, "catalog_number": true, "country": true,
	}
	cases := []struct {
		kind  model.Kind
		keys  map[string]bool
		rungs map[string]bool // fields another rung of the walk fills
	}{
		{model.KindTrack, editKeyFields, model.AlbumFillFields()},
		{model.KindBook, bookKeyFields, nil},
	}
	for _, c := range cases {
		want := map[string]bool{}
		for f := range editableFieldsForKind(string(c.kind)) {
			if !excluded[f] && !c.keys[f] && !c.rungs[f] {
				want[f] = true
			}
		}
		got := model.EnrichFillFields(c.kind)
		if len(got) != len(want) {
			t.Errorf("%s fill set = %v, want %v", c.kind, sortedKeys(got), sortedKeys(want))
			continue
		}
		for f := range want {
			if !got[f] {
				t.Errorf("%s fill set is missing %q", c.kind, f)
			}
		}
	}
	// An episode has no fields walk: its metadata is feed-owned.
	if got := model.EnrichFillFields(model.KindEpisode); got != nil {
		t.Errorf("episode fill set = %v, want nil", got)
	}
	// The album rung refuses the release identifiers on purpose: they are the evidence
	// the release matcher searches by.
	album := model.AlbumFillFields()
	for _, f := range []string{"barcode", "catalog_number", "media", "country"} {
		if album[f] {
			t.Errorf("album fill set contains %q; a provider guess must not drive the release matcher", f)
		}
	}
	if !album["label"] || !album["year"] || len(album) != 2 {
		t.Errorf("album fill set = %v, want label + year", sortedKeys(album))
	}
}

// TestEditRecordsNormalizeSource: a batch edit attributed to a normalization pass is
// stored as one, so a consumer can tell a cleaned spelling from a hand edit.
func TestEditRecordsNormalizeSource(t *testing.T) {
	t.Parallel()
	st, pid := editFixture(t)
	ctx := context.Background()
	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: pid, Fields: map[string]string{"genre": "Hip Hop"}}},
		model.Attribution{Source: model.SourceNormalize}, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatalf("normalize edit: %v", err)
	}
	prov, err := st.FieldProvenance(ctx, pid)
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	for _, p := range prov {
		if p.Field == "genre" {
			if p.Source != model.SourceNormalize || p.Value != "Hip Hop" || p.Provider != "" {
				t.Fatalf("genre row = %+v, want normalize with the value", p)
			}
			return
		}
	}
	t.Fatalf("no genre provenance row: %+v", prov)
}

// TestEditTrackAndDiscTotals: the totals are ordinary editable, lockable fields, and a
// number edited past a total it did not name clears that total rather than leaving
// "track 7 of 1", unless the total is locked or still covers the new number.
func TestEditTrackAndDiscTotals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := model.Attribution{Source: model.SourceUser}
	st, lib := entityFixture(t)
	put := func(path, essence string, trackNo, trackTotal, discNo, discTotal int) model.PID {
		t.Helper()
		in := trackSpecInput(lib.ID, trackSpec{path: path, essence: essence, content: essence,
			title: essence, artist: "A", albumArt: "A", album: "One"})
		in.Track.TrackNo, in.Track.TrackTotal, in.Track.DiscNo, in.Track.DiscTotal = trackNo, trackTotal, discNo, discTotal
		res, err := st.PutScannedTrack(ctx, in)
		if err != nil {
			t.Fatalf("put %s: %v", path, err)
		}
		return res.ItemPID
	}
	totals := func(pid model.PID) (int, int) {
		t.Helper()
		v, err := st.ItemByPID(ctx, pid)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		return v.TrackTotal, v.DiscTotal
	}

	a := put("/lib/a.flac", "ea", 1, 1, 1, 1)
	if err := st.EditItemField(ctx, a, "track_total", "12", user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit track_total: %v", err)
	}
	if tt, _ := totals(a); tt != 12 {
		t.Fatalf("track total = %d, want 12", tt)
	}
	if locked, err := st.IsFieldLocked(ctx, a, "track_total"); err != nil || !locked {
		t.Fatalf("track_total locked = %v (err %v), want locked", locked, err)
	}
	// A locked total survives a number edited past it.
	if err := st.EditItemField(ctx, a, "track_no", "15", user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit track_no: %v", err)
	}
	if tt, _ := totals(a); tt != 12 {
		t.Fatalf("locked track total = %d after a renumber, want 12 kept", tt)
	}

	b := put("/lib/b.flac", "eb", 1, 1, 1, 1)
	if err := st.EditItemFields(ctx, b, map[string]string{"track_no": "7", "disc_no": "2"}, user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("renumber: %v", err)
	}
	if tt, dt := totals(b); tt != 0 || dt != 0 {
		t.Fatalf("totals = %d/%d after renumbering past them, want both cleared", tt, dt)
	}
	prov, err := st.FieldProvenance(ctx, b)
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	cleared := map[string]bool{}
	for _, p := range prov {
		if (p.Field == "track_total" || p.Field == "disc_total") && !p.Locked && p.Value == "" && p.Source == model.SourceUser {
			cleared[p.Field] = true
		}
	}
	if !cleared["track_total"] || !cleared["disc_total"] {
		t.Fatalf("provenance = %+v, want the cleared totals recorded with the edit, unlocked", prov)
	}
	// Unlocked, so the total the renumbering cleared can be set next without force.
	if err := st.EditItemField(ctx, b, "track_total", "12", user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("set the cleared total: %v", err)
	}

	c := put("/lib/c.flac", "ec", 1, 12, 1, 0)
	if err := st.EditItemField(ctx, c, "track_no", "7", user, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("renumber within total: %v", err)
	}
	if tt, _ := totals(c); tt != 12 {
		t.Fatalf("track total = %d, want 12 kept while it covers the number", tt)
	}
}

// TestAnArtistReSentUnchangedKeepsItsList: a form saving every field sends the artist back
// as it stands, so a credit the file states one name at a time stays those artists, on the
// album it was on, whether one track is sent or all of them. The edit is recorded as any
// other: its provenance, its lock and its change row.
func TestAnArtistReSentUnchangedKeepsItsList(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		sent int
	}{{"one track", 1}, {"every track", 2}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			ctx := context.Background()
			var pids []model.PID
			for _, n := range []string{"1", "2"} {
				pids = append(pids, putTrack(t, st, lib.ID, trackSpec{path: "/lib/One/" + n + ".flac", essence: "e" + n, content: "c" + n,
					title: "T" + n, artist: "Alpha, Beta", artists: []string{"Alpha", "Beta"}, album: "One"}).ItemPID)
			}
			album, seq0 := memberAlbumID(t, st, pids[0]), latestSeq(t, st)
			if _, err := st.EditManyFields(ctx, pids[:c.sent], map[string]string{"artist": "Alpha, Beta", "album": "One"},
				userAttr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
				t.Fatalf("edit: %v", err)
			}
			for _, pid := range pids {
				if got := creditedArtists(t, st, pid); !slices.Equal(got, []string{"Alpha", "Beta"}) {
					t.Errorf("credited artists = %q, want the file's two", got)
				}
				if got := memberAlbumID(t, st, pid); got != album {
					t.Errorf("album = %d, want %d kept", got, album)
				}
			}
			if n := countRows(t, st, "artist"); n != 2 {
				t.Errorf("artists = %d, want the two and none named for the whole credit", n)
			}
			for _, pid := range pids[:c.sent] {
				if provenanceLocked(t, st, pid, "artist") != 1 || provenanceLocked(t, st, pid, "album") != 1 {
					t.Error("the fields sent were not recorded and locked")
				}
				if n := changeCountFor(t, st, seq0, "item", string(pid), model.OpUpdate); n != 1 {
					t.Errorf("item change rows = %d, want the edit's one", n)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAnUnchangedFieldKeepsTheCreditBesideIt: a credit naming the people the file's own
// text names keeps that text, so sending the text back retires neither the credit's row nor
// the people it credits. An unlock sent that way still unlocks the credit.
func TestAnUnchangedFieldKeepsTheCreditBesideIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		role        model.ContributorRole
		field, text string
		names       []string
	}{
		{model.RoleArtist, "artist", "Simon & Garfunkel", []string{"Simon", "Garfunkel"}},
		{model.RoleComposer, "composer", "Lennon & McCartney", []string{"Lennon", "McCartney"}},
	} {
		t.Run(c.field, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			ctx := context.Background()
			pid := putTrack(t, st, lib.ID, trackSpec{path: "/lib/1.flac", essence: "e1", content: "c1", title: "Song",
				artist: "Simon & Garfunkel", composer: "Lennon & McCartney", album: "One"}).ItemPID
			if _, _, err := st.SetItemCredits(ctx, pid, c.role, c.names, userAttr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
				t.Fatalf("credit: %v", err)
			}
			for _, step := range []struct {
				lock model.LockChange
				held int
			}{{model.LockUnchanged, 1}, {model.LockOff, 0}} {
				if err := st.EditItemField(ctx, pid, c.field, c.text, userAttr, step.lock.By(nil), model.ForceAll); err != nil {
					t.Fatalf("edit: %v", err)
				}
				credits, err := st.ItemCredits(ctx, pid)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, cr := range credits {
					if cr.Role == c.role {
						got = append(got, cr.Name)
					}
				}
				if !slices.Equal(got, c.names) {
					t.Errorf("credits = %q, want %q kept", got, c.names)
				}
				if held := provenanceLocked(t, st, pid, model.CreditField(c.role)); held != step.held {
					t.Errorf("credit row lock = %d after %q, want %d", held, step.lock, step.held)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAMergedArtistsTrackKeepsItsAnchor: a merge renames the artist a track is credited to
// and not the text its file holds, so the credit is still that text split and the album
// stays keyed on it. An edit of another field, a scan that keeps a locked artist and an id
// clear all read it that way.
func TestAMergedArtistsTrackKeepsItsAnchor(t *testing.T) {
	t.Parallel()
	fixture := func(t *testing.T, artist string, spec trackSpec) (*Store, *model.Library, []model.PID, []trackSpec) {
		t.Helper()
		st, lib := entityFixture(t)
		var pids []model.PID
		var specs []trackSpec
		for _, n := range []string{"1", "2"} {
			s := spec
			s.path, s.essence, s.content, s.title = "/lib/One/"+n+".flac", "e"+n, "c"+n, "T"+n
			s.artist, s.album = artist, "One"
			pids, specs = append(pids, putTrack(t, st, lib.ID, s).ItemPID), append(specs, s)
		}
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Two/1.flac", essence: "e3", content: "c3", title: "T3", artist: "X", album: "Two"})
		if _, err := st.MergeEntity(context.Background(), model.MergeArtist, entityPID(t, st, "artist", "X"), entityPID(t, st, "artist", "The X")); err != nil {
			t.Fatalf("merge: %v", err)
		}
		return st, lib, pids, specs
	}
	for _, artist := range []string{"The X", "The X feat. Y", "The X feat. X"} {
		t.Run("an edit beside "+artist, func(t *testing.T) {
			t.Parallel()
			st, _, pids, _ := fixture(t, artist, trackSpec{})
			key, album := scalarStr(t, st, "SELECT match_key FROM album WHERE title = 'One'"), memberAlbumID(t, st, pids[0])
			if err := st.EditItemField(context.Background(), pids[0], "album_artist", "", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if err := st.EditItemField(context.Background(), pids[0], "genre", "Rock", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if _, err := st.EditManyFields(context.Background(), pids, map[string]string{"album": "Uno"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
				t.Fatal(err)
			}
			for _, pid := range pids {
				if got := memberAlbumID(t, st, pid); got != album {
					t.Errorf("album = %d, want %d renamed in place", got, album)
				}
			}
			if got, want := scalarStr(t, st, "SELECT match_key FROM album WHERE id = ?", album), strings.Replace(key, "\x1fone\x1f", "\x1funo\x1f", 1); got != want {
				t.Errorf("album key = %q, want %q, keyed on the text its files hold", got, want)
			}
			assertVerifyClean(t, st)
		})
	}
	t.Run("a scan keeping a locked artist", func(t *testing.T) {
		t.Parallel()
		st, lib, pids, specs := fixture(t, "The X", trackSpec{preserveLocks: true})
		album := memberAlbumID(t, st, pids[0])
		if err := st.LockFields(context.Background(), pids[0], model.Attribution{}, "artist"); err != nil {
			t.Fatal(err)
		}
		specs[0].content = "c1b"
		putTrack(t, st, lib.ID, specs[0])
		if got := memberAlbumID(t, st, pids[0]); got != album {
			t.Errorf("album after the rescan = %d, want %d kept", got, album)
		}
		assertVerifyClean(t, st)
	})
	t.Run("an id clear", func(t *testing.T) {
		t.Parallel()
		const id = "12121212-1212-1212-1212-121212121212"
		st, _, pids, _ := fixture(t, "The X", trackSpec{mbRelease: id})
		album := model.PID(scalarStr(t, st, "SELECT pid FROM album WHERE title = 'One'"))
		if _, err := st.EditEntityFields(context.Background(), model.MergeAlbum, album, map[string]string{"mbid": ""}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		want := identity.AlbumKey("", identity.ReleaseGroupKey("", identity.MatchKey("The X"), "One"), 0, "/lib/One")
		if got := scalarStr(t, st, "SELECT match_key FROM album WHERE pid = ?", string(album)); got != want {
			t.Errorf("album key after the clear = %q, want %q, what a scan of its files computes", got, want)
		}
		if got := memberAlbumID(t, st, pids[1]); got != memberAlbumID(t, st, pids[0]) {
			t.Error("the clear split the album")
		}
	})
}

// TestAnArtistEditAfterAnOrganizeKeepsTheAlbum: an organize moves files and leaves the
// album's key naming the old folder until a scan catches up. An artist edit does not touch
// that key where an album artist holds it, so the tracks stay on their album, edited one at
// a time or all at once.
func TestAnArtistEditAfterAnOrganizeKeepsTheAlbum(t *testing.T) {
	t.Parallel()
	for _, all := range []bool{false, true} {
		t.Run(map[bool]string{false: "one at a time", true: "all at once"}[all], func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			ctx := context.Background()
			put := func(n, folder string) model.PID {
				return putTrack(t, st, lib.ID, trackSpec{path: "/lib/" + folder + "/" + n + ".flac", essence: "e" + n, content: "c" + n,
					title: "T" + n, artist: "Alpha", albumArt: "Alpha", album: "Hits"}).ItemPID
			}
			// Two editions of one title. The second is organized out of its folder and the
			// first into it.
			first, second := []model.PID{put("1", "Hits"), put("2", "Hits")}, put("3", "Hits 2004")
			organizeMove(t, st, "/lib/Hits 2004/3.flac", "/lib/Alpha/Hits (2004)/3.flac")
			for _, n := range []string{"1", "2"} {
				organizeMove(t, st, "/lib/Hits/"+n+".flac", "/lib/Hits 2004/"+n+".flac")
			}
			album, other := memberAlbumID(t, st, first[0]), memberAlbumID(t, st, second)
			edits := map[string]string{"artist": "Alpha feat. Guest"}
			if all {
				if _, err := st.EditManyFields(ctx, first, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, pid := range first {
					if err := st.EditItemFields(ctx, pid, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, pid := range first {
				if got := memberAlbumID(t, st, pid); got != album {
					t.Errorf("album = %d, want %d kept", got, album)
				}
			}
			if got := memberAlbumID(t, st, second); got != other || other == album {
				t.Errorf("the other edition's album = %d, want its own %d", got, other)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestRespellingAnAlbumArtistMovesTheGroupsArtist: "AC / DC" splits into two artists and
// "AC/DC" is one, though both key an album the same way. Correcting the text makes the band
// the album artist, and the release group's once most of its tracks say so, while each track
// stays on its album.
func TestRespellingAnAlbumArtistMovesTheGroupsArtist(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	var pids []model.PID
	for _, n := range []string{"1", "2"} {
		pids = append(pids, putTrack(t, st, lib.ID, trackSpec{path: "/lib/Back in Black/" + n + ".flac", essence: "e" + n, content: "c" + n,
			title: "T" + n, artist: "AC/DC", albumArt: "AC / DC", album: "Back in Black"}).ItemPID)
	}
	album := memberAlbumID(t, st, pids[0])
	for i, want := range []string{"AC", "AC/DC"} {
		if err := st.EditItemField(ctx, pids[i], "album_artist", "AC/DC", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if got := scalarStr(t, st, `SELECT a.name FROM track t JOIN artist a ON a.id = t.album_artist_id
			JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(pids[i])); got != "AC/DC" {
			t.Errorf("album artist = %q, want AC/DC", got)
		}
		if got := scalarStr(t, st, "SELECT a.name FROM release_group rg JOIN artist a ON a.id = rg.primary_artist_id"); got != want {
			t.Errorf("%d of 2 corrected: the group's artist = %q, want %s", i+1, got, want)
		}
	}
	for _, pid := range pids {
		if got := memberAlbumID(t, st, pid); got != album {
			t.Errorf("album = %d, want %d kept", got, album)
		}
	}
	assertVerifyClean(t, st)
}
