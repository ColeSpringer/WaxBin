package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// This file holds the scan-side lock preservation: when the user has locked a field
// (a curated edit), a re-derive-from-disk scan (`scan --force`) must not overwrite
// it. Rather than making every downstream writer (upsertItem/upsertTrack/upsertBook/
// resolveAndLinkEntities/syncItemGenres/resolveContributors) individually
// lock-aware, the scanned model is OVERLAID with the item's current locked-field
// values before those writers run. A locked identity field then re-resolves to the
// same entity (the denormalized column, its FK, and the genre links stay in sync),
// which is the delicate case the writers would otherwise get wrong.
//
// The lookup is gated on PreserveLocks (off only for `scan --force --ignore-locks`)
// and reads the field_provenance_locked partial index, which covers only locked rows.
// An unlocked item therefore costs an empty index probe, and a catalog with no locks
// costs nothing.

// lockedFieldSetTx returns the set of an item's fields a lock holds against a write, a credit's
// twin included (withTwinLocks).
func lockedFieldSetTx(ctx context.Context, tx *sql.Tx, itemID int64) (map[string]bool, error) {
	out, err := lockedRowsTx(ctx, tx, itemID)
	withTwinLocks(out)
	return out, err
}

// lockedRowsTx returns the set of an item's fields locked by name, draining its cursor before
// returning so the caller can write to the same transaction.
func lockedRowsTx(ctx context.Context, tx *sql.Tx, itemID int64) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT field FROM field_provenance WHERE item_id=? AND locked=1", itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			return nil, err
		}
		out[field] = true
	}
	return out, rows.Err()
}

// withTwinLocks marks the twin of each locked spelling locked too: the two share one column
// (twinOf), so a lock on either holds both against a write. A read of the file goes by the rows
// themselves, since a lock on the year alone leaves it the day.
func withTwinLocks(locked map[string]bool) {
	for f := range locked {
		if twin, ok := twinOf(f); ok {
			locked[twin] = true
		}
	}
}

// lockSpellings returns the spellings whose locks hold field: itself, and its twin when
// it has one.
func lockSpellings(field string) []string {
	if twin, ok := twinOf(field); ok {
		return []string{field, twin}
	}
	return []string{field}
}

// existingItemIDByIdentityTx resolves an item's rowid by (kind, identity_key),
// returning ok=false when no such item exists yet (a brand-new item has no locks).
//
// A book falls through to the same identifier adoption upsertItem uses, and has to: this
// runs first, so without it the part about to be adopted misses its lock overlay and a
// forced rescan clobbers the curated fields of the book it is joining.
func existingItemIDByIdentityTx(ctx context.Context, tx *sql.Tx, log logger, kind model.Kind, identityKey string, adopt bookAdoptKey) (int64, bool, error) {
	if identityKey == "" {
		return 0, false, nil
	}
	var id int64
	err := tx.QueryRowContext(ctx,
		"SELECT id FROM playable_item WHERE kind=? AND identity_key=?", string(kind), identityKey).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) && kind == model.KindBook {
		adopted, aerr := adoptBookItemByIdentTx(ctx, tx, log, identityKey, adopt)
		if aerr != nil {
			return 0, false, aerr
		}
		if adopted != 0 {
			return adopted, true, nil
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// storedRow is one provenance row a scan overlay reads: where the value came from,
// whether it is locked, the value it records (when it records one), and when it was
// written. unread marks one the item's files have had no chance to say (markUnreadTx).
type storedRow struct {
	source, provider string
	locked, unread   bool
	value            sql.NullString
	updatedAt        int64
}

// holds reports whether a scan leaves the value to the catalog, honouring locks or not.
func (r storedRow) holds(preserveLocks bool) bool { return (r.locked || r.unread) && preserveLocks }

// storedRowsTx reads an item's provenance rows by field, for a put of the file back, or 0 for
// one the catalog has a row of already (markUnreadTx).
func storedRowsTx(ctx context.Context, tx *sql.Tx, itemID, back int64) (map[string]storedRow, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT field, source, COALESCE(provider, ''), locked, value, updated_at FROM field_provenance WHERE item_id = ?", itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]storedRow{}
	for rows.Next() {
		var f string
		var r storedRow
		if err := rows.Scan(&f, &r.source, &r.provider, &r.locked, &r.value, &r.updatedAt); err != nil {
			return nil, err
		}
		out[f] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, markUnreadTx(ctx, tx, itemID, back, out)
}

// markUnreadTx marks the fields and credits a person has set on an item since the trash took
// the file back, which a put returns to it, or since it took the first of its files where none
// is left. Such a file was in no place to be written, so its tags say nothing against them: the
// put keeps them as it keeps a locked value, and owes them to the file (oweUnreadTx).
func markUnreadTx(ctx context.Context, tx *sql.Tx, itemID, back int64, rows map[string]storedRow) error {
	var kind string
	var since sql.NullInt64
	for f, r := range rows {
		if r.source == string(model.SourceTag) || fillSource(r.source) {
			continue
		}
		if kind == "" {
			err := tx.QueryRowContext(ctx, `SELECT pi.kind, (SELECT MIN(t.trashed_at) FROM trash t JOIN trash_item ti ON ti.trash_id = t.id
				LEFT JOIN file f ON f.id = ?2 WHERE t.restored_at IS NULL AND ti.item_pid = pi.pid
				AND (pi.state = 'archived' OR t.orig_path = f.path OR t.essence_hash = f.essence_hash)) FROM playable_item pi WHERE pi.id = ?1`,
				itemID, back).Scan(&kind, &since)
			if err != nil {
				return err
			}
		}
		if !since.Valid {
			return nil
		}
		role, credit := model.CutCreditPrefix(f)
		if r.updatedAt > since.Int64 && (editableFieldsForKind(kind)[f] || credit && model.CreditWritable(model.ContributorRole(role))) {
			r.unread = true
			rows[f] = r
		}
	}
	return nil
}

// oweUnreadTx owes a file that came back to an item what markUnreadTx found it could not say. A
// value it states after all is settled with the rest the scan reads (settleOwedByScanTx).
func oweUnreadTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64, prior *scanPrior) error {
	if prior = prior.priorFor(itemID); prior == nil {
		return nil
	}
	var file []int64
	for _, f := range slices.Sorted(maps.Keys(prior.rows)) {
		r := prior.rows[f]
		if !r.unread {
			continue
		}
		if file == nil {
			var err error
			if file, err = queryInt64sTx(ctx, tx, "SELECT f.id FROM file f WHERE f.id = ? AND NOT "+fileSharedOrVirtualExpr, fileID); err != nil || len(file) == 0 {
				return err
			}
		}
		if err := noteOwedTx(ctx, tx, file, []string{f}, model.Attribution{Source: model.ProvenanceSource(r.source), Provider: r.provider}); err != nil {
			return err
		}
	}
	return nil
}

// scanPrior is what a scan overlay read about the existing item a put lands on: its
// provenance rows and, when the overlay loaded it, its stored track or book. The
// re-derive after upsertItem reuses it for that item rather than reading the same rows
// again, which nothing between the two rewrites.
type scanPrior struct {
	itemID int64
	rows   map[string]storedRow
	track  *model.Track
	book   *model.Book
}

// priorFor returns p when it describes itemID, else nil.
func (p *scanPrior) priorFor(itemID int64) *scanPrior {
	if p == nil || p.itemID != itemID {
		return nil
	}
	return p
}

// rederivable filters the rows the way rederivableRowsTx selects them.
func (p *scanPrior) rederivable(preserveLocks bool) map[string]rederivable {
	out := map[string]rederivable{}
	for f, r := range p.rows {
		if r.source == string(model.SourceTag) || !r.value.Valid || strings.HasPrefix(f, "tag.") || r.holds(preserveLocks) {
			continue
		}
		out[f] = rederivable{value: r.value.String, source: r.source}
	}
	return out
}

// fillSource reports whether a scan keeps a value from this source while the file says
// nothing for the field. What enrichment filled, and what a normalize pass respelled, are
// values the file never carried, so a file silent on the field holds nothing against them.
func fillSource(source string) bool {
	return source == string(model.SourceEnrichment) || source == string(model.SourceNormalize)
}

// partitionStoredRows splits an item's provenance rows into the locked fields a scan
// honours, those set while the item had no file beside them, and the fields a scan carries
// over a silent file, which are the ones a fill source wrote and no lock holds.
func partitionStoredRows(rows map[string]storedRow, preserveLocks bool) (locked map[string]bool, fills []string) {
	locked = map[string]bool{}
	for f, r := range rows {
		if r.holds(preserveLocks) {
			locked[f] = true
		} else if fillSource(r.source) {
			fills = append(fills, f)
		}
	}
	return locked, fills
}

// keepLockedTitle carries the stored title and spelling over a scanned item where they are
// locked: a locked title keeps its spelling beside it, as a locked composer does.
func keepLockedTitle(item *model.PlayableItem, cur itemTitle, locked map[string]bool) {
	if locked["title"] {
		item.Title, item.TitleSort = cur.title, cur.sort
	}
	if locked["title_sort"] {
		item.TitleSort = cur.sort
	}
}

// trackColumnOf maps a provenance field onto the track column it describes: a credit
// writes the same denormalized column as its scalar twin.
func trackColumnOf(field string) string {
	if _, credit := model.CutCreditPrefix(field); credit {
		return cmp.Or(owedTwins[field], field)
	}
	return field
}

// overlayStoredTrackTx carries onto the scanned track what a scan must not re-derive from
// the file, before anything is written: the locked fields when the scan honours locks, so
// a curated edit survives `scan --force`, and what enrichment filled or a normalize pass
// respelled wherever the file states nothing for the field. A fill holds nothing against
// the file, so it is carried on every scan, --ignore-locks included, and the file's own
// value replaces it. derived names the fields the file's tags do not state
// (PutScannedTrackInput.Derived). A nonzero fileID reopens the enrichment write-back for a
// fill a settled write put on that file and the file no longer carries. It must run
// before upsertItem, which writes the title. It returns what it read of the existing item,
// nil for a new one. A non-nil known is the caller's resolution of the item's key, used in
// place of resolving it again.
func overlayStoredTrackTx(ctx context.Context, tx *sql.Tx, log logger, fileID, back int64, tr *model.Track, item *model.PlayableItem, derived []string, preserveLocks bool, known *resolvedItem) (*scanPrior, error) {
	if known == nil {
		var err error
		if known, err = resolveItemTx(ctx, tx, log, item.Kind, item.IdentityKey, bookAdoptKey{}); err != nil {
			return nil, err
		}
	}
	id := known.id
	if id == 0 {
		return nil, nil
	}
	rows, err := storedRowsTx(ctx, tx, id, back)
	if err != nil {
		return nil, err
	}
	prior := &scanPrior{itemID: id, rows: rows}
	if err := keepWholeCreditsTx(ctx, tx, id, tr); err != nil {
		return nil, err
	}
	locked, fills := partitionStoredRows(rows, preserveLocks)
	if len(locked) == 0 && len(fills) == 0 {
		return prior, nil
	}
	cur, curTitle, _, err := loadTrackForEditTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	prior.track = &cur

	keepLockedTitle(item, curTitle, locked)
	file := *tr
	for f := range locked {
		copyTrackField(tr, cur, trackColumnOf(f))
		keepCreditIDsOfTheSamePeople(tr, file, trackColumnOf(f))
	}
	// A locked number past the total the file states would read back as "7 of 1", so
	// that total is cleared the way the renumbering edit cleared it (clearStaleTotalsTx).
	if locked["track_no"] && !locked["track_total"] && staleTotal(tr.TrackNo, tr.TrackTotal) {
		tr.TrackTotal = 0
	}
	if locked["disc_no"] && !locked["disc_total"] && staleTotal(tr.DiscNo, tr.DiscTotal) {
		tr.DiscTotal = 0
	}

	// A date or genre filled for an album belongs to that album, so a file retagged onto
	// another one leaves them behind.
	sameAlbum, err := sameAlbumTagsTx(ctx, tx, *tr, cur)
	if err != nil {
		return nil, err
	}
	var carried []string
	for _, f := range fills {
		col := trackColumnOf(f)
		if !trackFillHolds(col, rows, curTitle, cur) || !trackFieldSilent(col, *tr, derived) {
			continue
		}
		if (col == "year" || col == "date" || col == "genre") && !sameAlbum {
			continue
		}
		if col == "title" {
			item.Title = curTitle.title
		} else {
			copyTrackField(tr, cur, col)
			keepCreditIDsOfTheSamePeople(tr, file, col)
		}
		carried = append(carried, f)
	}
	// A total kept beside a number the file now states past it would read "12 of 10".
	if slices.Contains(carried, "track_total") && staleTotal(tr.TrackNo, tr.TrackTotal) {
		tr.TrackTotal = 0
	}
	if slices.Contains(carried, "disc_total") && staleTotal(tr.DiscNo, tr.DiscTotal) {
		tr.DiscTotal = 0
	}
	return prior, reopenLostFillsTx(ctx, tx, fileID, carried, rows)
}

// fillRowsHold reports whether the fill rows behind a column still describe what it
// holds: no row on any of its fields comes from another source (a later edit owns it), and
// a row recording a value reproduces the stored column. A row that only carries a lock says
// nothing of where the value came from.
func fillRowsHold(fields []string, rows map[string]storedRow, reproduces func(field, value string) bool) bool {
	for _, f := range fields {
		r, ok := rows[f]
		if !ok || r.source == string(model.SourceTag) && !r.value.Valid {
			continue
		}
		if !fillSource(r.source) {
			return false
		}
		if r.value.Valid && !reproduces(f, r.value.String) {
			return false
		}
	}
	return true
}

// trackFillHolds is fillRowsHold for a track column, the credit row behind an artist, album
// artist or composer display included.
func trackFillHolds(col string, rows map[string]storedRow, curTitle itemTitle, cur model.Track) bool {
	return fillRowsHold(lockSpellings(col), rows, func(f, value string) bool {
		if _, ok := creditRoleOf(f); ok {
			return true // an edit since would have written the row over, and a merge only respells the names
		}
		_, ok := rowReproduces(f, value, curTitle, cur)
		return ok
	})
}

// trackFieldSilent reports whether a scanned file states nothing for a column: the value
// is empty for its type, or a display fallback guessed it rather than the tags stating it.
func trackFieldSilent(col string, tr model.Track, derived []string) bool {
	if slices.Contains(derived, col) {
		return true
	}
	switch col {
	case "title":
		return false
	case "artist":
		return tr.Artist == "" && len(tr.Artists) == 0
	case "genre":
		return tr.Genre == "" && len(tr.Genres) == 0
	case "year", "track_no", "track_total", "disc_no", "disc_total", "bpm":
		return scanFieldValue(col, itemTitle{}, tr) == "0"
	case "compilation":
		return !tr.Compilation
	}
	return scanFieldValue(col, itemTitle{}, tr) == ""
}

// sameAlbumTagsTx reports whether a scanned track names the album its stored columns do, by
// the album title and the credit the album is filed under (anchorCredit), in any spelling of
// its artists. What files a track with the compilation flag and no album artist is its album's other
// songs and no tag: it names the one it was on as such a track, its first artist's or Various Artists'.
func sameAlbumTagsTx(ctx context.Context, tx *sql.Tx, tr, cur model.Track) (bool, error) {
	title, was := identity.TitleKey(tr.Album), identity.NameKey(anchorCredit(cur))
	if title != identity.TitleKey(cur.Album) {
		return false, nil
	}
	if filedByItsFlag(tr) {
		if filedByItsFlag(cur) || was == identity.NameKey(identity.VariousArtists) {
			return true, nil
		}
		tr.OwnCompilation, tr.CompilationArtist = true, ""
	}
	artist := identity.NameKey(anchorCredit(tr))
	if artist == was || title == "" {
		return artist == was, nil
	}
	_, same, err := oneKeyTx(ctx, tx, []string{identity.ReleaseGroupKey("", artist, tr.Album), identity.ReleaseGroupKey("", was, tr.Album)})
	return same, err
}

// reopenLostFillsTx owes a file the enrichment write again when a scan carried a fill
// over it that a settled write had put there: the file has lost the value. A file whose
// write reported a value it could not store is left settled, since a retry would only
// lose it again.
func reopenLostFillsTx(ctx context.Context, tx *sql.Tx, fileID int64, carried []string, rows map[string]storedRow) error {
	if fileID == 0 {
		return nil
	}
	var oldest int64
	for _, f := range carried {
		r := rows[f]
		if r.source != string(model.SourceEnrichment) || r.locked {
			continue
		}
		if oldest == 0 || r.updatedAt < oldest {
			oldest = r.updatedAt
		}
	}
	if oldest == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE file SET enrich_settled_at = 0
		WHERE id = ? AND enrich_settled_at >= ?
		  AND NOT EXISTS (SELECT 1 FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ?)`,
		fileID, oldest, fileID, string(model.OriginEnrichment), string(model.DiagTagWriteLost))
	return err
}

// copyTrackField copies one field's stored value from cur onto the scanned track. The
// artist carries its sort and its split list, since a credit set as ["Jay-Z", "Alicia
// Keys"] stores "Jay-Z, Alicia Keys" and the splitter does not split on a comma, so
// re-deriving the list would collapse two artists into one. The composer carries its
// sort the same way, and the genre its list. A field the track has no column for is
// ignored.
func copyTrackField(tr *model.Track, cur model.Track, field string) {
	switch field {
	case "artist":
		tr.Artist, tr.ArtistSort, tr.Artists = cur.Artist, cur.ArtistSort, cur.Artists
	case "album_artist":
		tr.AlbumArtist, tr.AlbumArtistSort, tr.AlbumArtists = cur.AlbumArtist, cur.AlbumArtistSort, cur.AlbumArtists
	case "album":
		tr.Album, tr.AlbumSort = cur.Album, cur.AlbumSort
	case "album_sort":
		tr.AlbumSort = cur.AlbumSort
	case "composer":
		tr.Composer, tr.ComposerSort = cur.Composer, cur.ComposerSort
	case "composer_sort":
		tr.ComposerSort = cur.ComposerSort
	case "comment":
		tr.Comment = cur.Comment
	case "genre":
		tr.Genre, tr.Genres = cur.Genre, cur.Genres
	case "year":
		// The day of that year is the file's to say.
		if tr.Year != cur.Year {
			tr.Year, tr.Date = cur.Year, cur.Date
		}
	case "date":
		tr.Year, tr.Date = cur.Year, cur.Date
	case "track_no":
		tr.TrackNo = cur.TrackNo
	case "disc_no":
		tr.DiscNo = cur.DiscNo
	case "track_total":
		tr.TrackTotal = cur.TrackTotal
	case "disc_total":
		tr.DiscTotal = cur.DiscTotal
	case "bpm":
		tr.BPM = cur.BPM
	case "isrc":
		tr.ISRC = cur.ISRC
	case "mbid":
		tr.MBID = cur.MBID
	case "compilation":
		tr.Compilation = cur.Compilation
	case "explicit":
		tr.Advisory = cur.Advisory
	case "media":
		tr.Media = cur.Media
	case "label":
		tr.Label = cur.Label
	case "barcode":
		tr.Barcode = cur.Barcode
	case "catalog_number":
		tr.CatalogNumber = cur.CatalogNumber
	case "country":
		tr.Country = cur.Country
	case "artist_sort":
		tr.ArtistSort = cur.ArtistSort
	case "album_artist_sort":
		tr.AlbumArtistSort = cur.AlbumArtistSort
	}
	if role, ok := creditRoleOf(field); ok {
		*tr = withTrackCredit(*tr, role, cur.Credits[role])
	}
}

// keepCreditIDsOfTheSamePeople drops the file's MusicBrainz ids for an artist or album
// artist credit the overlay kept when the kept credit names other people than the file's.
// The file pairs its ids with its own names by position, so they say nothing of the kept
// ones, and an id handed to them would land on whoever the credit names now.
func keepCreditIDsOfTheSamePeople(tr *model.Track, file model.Track, col string) {
	switch col {
	case "artist":
		was, _ := creditNames(file.Artist, file.Artists, file.MBArtistIDs)
		now, _ := creditNames(tr.Artist, tr.Artists, file.MBArtistIDs)
		if !foldedNamesEqual(was, now) {
			tr.MBArtistIDs = nil
		}
	case "album_artist":
		was, _ := creditNames(file.AlbumArtist, file.AlbumArtists, file.MBAlbumArtistIDs)
		now, _ := creditNames(tr.AlbumArtist, tr.AlbumArtists, file.MBAlbumArtistIDs)
		if !foldedNamesEqual(was, now) {
			tr.MBAlbumArtistIDs = nil
		}
	}
}

// bookColumnOf maps a provenance field onto the book value it describes: a credit
// writes the same display as its scalar twin.
func bookColumnOf(field string) string {
	switch field {
	case model.CreditField(model.RoleAuthor):
		return "author"
	case model.CreditField(model.RoleNarrator):
		return "narrator"
	}
	return field
}

// overlayStoredBookTx is overlayStoredTrackTx for a book. Author and narrator carry their
// split lists, so upsertBook re-resolves the same contributor entities: a book rescan of
// the primary part rebuilds every contributor role from the scanned lists, which a
// locked role must overlay, whether it was locked as a scalar or a credit, and translator
// and editor have only their credit locks. It must run before upsertItem and upsertBook.
// known is the caller's resolution of the book's key, as for overlayStoredTrackTx. An
// assigned part's put into a standing book (held) keeps the book's title, author and
// identifiers as the catalog holds them, and its count of parts unless the assignment gives
// one: the part's tags name another book, if any, so they say nothing of this one.
func overlayStoredBookTx(ctx context.Context, tx *sql.Tx, log logger, fileID, back int64, b *model.Book, item *model.PlayableItem, derived []string, preserveLocks bool, held *model.AssignedPlace, known *resolvedItem) (*scanPrior, error) {
	if known == nil {
		var err error
		if known, err = resolveItemTx(ctx, tx, log, item.Kind, item.IdentityKey, bookAdoptKey{author: b.Author, title: item.Title}); err != nil {
			return nil, err
		}
	}
	id := known.id
	if id == 0 {
		return nil, nil
	}
	rows, err := storedRowsTx(ctx, tx, id, back)
	if err != nil {
		return nil, err
	}
	prior := &scanPrior{itemID: id, rows: rows}
	locked, fills := partitionStoredRows(rows, preserveLocks)
	if len(locked) == 0 && len(fills) == 0 && held == nil {
		return prior, nil
	}
	cur, curTitle, err := loadBookForEditTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	prior.book = &cur
	if held != nil {
		item.Title, item.TitleSort = curTitle.title, curTitle.sort
		for _, f := range []string{"author", "asin", "isbn", "edition", "mbid"} {
			copyBookField(b, cur, f)
		}
		if held.Total == 0 {
			b.TrackTotal = cur.TrackTotal
		}
	}

	keepLockedTitle(item, curTitle, locked)
	for f := range locked {
		copyBookField(b, cur, bookColumnOf(f))
	}

	var carried []string
	for _, f := range fills {
		col := bookColumnOf(f)
		if !bookFillHolds(col, rows, cur) || !bookFieldSilent(col, *b, derived) {
			continue
		}
		if col == "title" {
			item.Title = curTitle.title
		} else {
			copyBookField(b, cur, col)
		}
		carried = append(carried, f)
	}
	return prior, reopenLostFillsTx(ctx, tx, fileID, carried, rows)
}

// bookFillHolds is trackFillHolds for a book. A title row records no value to reproduce.
func bookFillHolds(col string, rows map[string]storedRow, cur model.Book) bool {
	return fillRowsHold(lockSpellings(col), rows, func(f, value string) bool {
		if f == "title" {
			return true
		}
		_, ok := bookRowReproduces(f, value, cur)
		return ok
	})
}

// bookFieldSilent is trackFieldSilent for a book.
func bookFieldSilent(col string, b model.Book, derived []string) bool {
	if slices.Contains(derived, col) {
		return true
	}
	switch col {
	case "title":
		return false
	case "author":
		return b.Author == "" && len(b.Authors) == 0
	case "narrator":
		return b.Narrator == "" && len(b.Narrators) == 0
	case "genre":
		return b.Genre == "" && len(b.Genres) == 0
	case model.CreditField(model.RoleTranslator):
		return len(b.Translators) == 0
	case model.CreditField(model.RoleEditor):
		return len(b.Editors) == 0
	case "year":
		return b.Year == 0
	}
	return bookFieldValue(col, b) == ""
}

// copyBookField copies one field's stored value from cur onto the scanned book, the
// author and narrator with their split lists. A field the book has no column or credit
// list for is ignored.
func copyBookField(b *model.Book, cur model.Book, field string) {
	switch field {
	case "author":
		if !foldedNamesEqual(b.Authors, cur.Authors) {
			b.AuthorMBIDs = nil // the file's authors' and not these
		}
		b.Authors, b.Author, b.AuthorSort = cur.Authors, cur.Author, cur.AuthorSort
	case "author_sort":
		b.AuthorSort = cur.AuthorSort
	case "narrator":
		b.Narrators, b.Narrator = cur.Narrators, cur.Narrator
	case model.CreditField(model.RoleTranslator):
		b.Translators = cur.Translators
	case model.CreditField(model.RoleEditor):
		b.Editors = cur.Editors
	case "series":
		b.Series = cur.Series
	case "subtitle":
		b.Subtitle = cur.Subtitle
	case "genre":
		b.Genre, b.Genres = cur.Genre, cur.Genres
	case "year":
		if b.Year != cur.Year { // see copyTrackField
			b.Year, b.Date = cur.Year, cur.Date
		}
	case "date":
		b.Year, b.Date = cur.Year, cur.Date
	case "publisher":
		b.Publisher = cur.Publisher
	case "asin":
		b.ASIN = cur.ASIN
	case "isbn":
		b.ISBN = cur.ISBN
	case "edition":
		b.Edition = cur.Edition
	case "description":
		b.Description = cur.Description
	case "mbid":
		b.MBID = cur.MBID
	}
}
