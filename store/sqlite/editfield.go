package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// trackEditFields are the fields editable on a track item.
var trackEditFields = map[string]bool{
	"title": true, "title_sort": true, "artist": true, "album_artist": true, "album": true, "album_sort": true,
	"composer": true, "composer_sort": true, "comment": true, "genre": true, "year": true, "date": true,
	"track_no": true, "track_total": true, "disc_no": true, "disc_total": true, "bpm": true,
	"isrc": true, "mbid": true, "compilation": true, "media": true, "explicit": true,
	"label": true, "barcode": true, "catalog_number": true, "country": true, "artist_sort": true, "album_artist_sort": true,
}

// bookEditFields are the fields editable on a book item.
var bookEditFields = map[string]bool{
	"title": true, "title_sort": true, "author": true, "author_sort": true, "narrator": true, "series": true,
	"subtitle": true, "genre": true, "year": true, "date": true,
	"asin": true, "isbn": true, "publisher": true, "edition": true,
	"description": true, "mbid": true,
}

// editEntityFields are the track fields whose edit re-resolves normalized entities
// and their maintained rollups. genre drives item_genre + the genre rollup, so it
// routes through the entity path alongside artist/album_artist/album. A year or a medium
// keys no entity and re-resolves nothing (albumVoteFields).
var editEntityFields = map[string]bool{
	"artist": true, "album_artist": true, "album": true, "compilation": true, "genre": true,
}

// albumVoteFields are the track fields an album takes its year and its values from, and the
// ones that say which of its tracks comes first (albumMoves). An edit of one marks the album.
var albumVoteFields = map[string]bool{"year": true, "date": true, "media": true, "label": true, "barcode": true,
	"catalog_number": true, "country": true, "disc_no": true, "track_no": true}

// editKeyFields are the track fields that participate in the album-chain identity keys
// (albumChainKeys), so editing any of them can move a member onto another entity chain
// and makes the item a rename pre-pass participant. artist and compilation are present
// because a track with a blank album_artist is filed under the first credited artist, or as a
// compilation's under Various Artists (anchorCredit).
var editKeyFields = map[string]bool{
	"artist": true, "album_artist": true, "album": true, "compilation": true,
}

// bookKeyFields are the book fields whose edit can move the item onto another author
// artist or series entity, which makes the book a rename pre-pass participant. Unlike
// a track's chain keys, they do not move the item's own identity key: a DB-only book
// edit deliberately leaves that alone and write-back is what re-anchors it.
var bookKeyFields = map[string]bool{"author": true, "series": true}

// bookCreditFields are the book fields whose value names artists. The rename pre-pass
// overlays all of them, not just the key-bearing author, so a batch handing the old
// author's name to another credit is visible to the fold-back guard rather than
// renaming the entity out from under it.
var bookCreditFields = map[string]bool{"author": true, "narrator": true}

// episodeEditFields are the fields editable on a podcast episode item.
var episodeEditFields = map[string]bool{
	"title": true, "description": true, "pinned": true, "season": true,
	"episode_no": true, "episode_type": true, "explicit": true, "link": true,
}

// editableFieldsForKind returns the editable-field set for an item kind, or nil for a
// kind with no edit path.
func editableFieldsForKind(kind string) map[string]bool {
	switch kind {
	case string(model.KindTrack):
		return trackEditFields
	case string(model.KindBook):
		return bookEditFields
	case string(model.KindEpisode):
		return episodeEditFields
	default:
		return nil
	}
}

// EditItemField edits one metadata field on an item. It is EditItemFields with a
// single-entry map; see there for the full contract.
func (s *Store) EditItemField(ctx context.Context, itemPID model.PID, field, value string, attr model.Attribution, lock model.LockWrite, force model.Force) error {
	return s.EditItemFields(ctx, itemPID, map[string]string{field: value}, attr, lock, force)
}

// normalizeEdits validates and normalizes one edit map for the field-edit
// surfaces, returning the field names in sorted order (a deterministic apply
// regardless of Go's map ordering) and the normalized value map. Every field
// must be a scalar metadata field. Values are whitespace-trimmed once, up
// front, so the denormalized column, the resolved entity (whose match key
// trims), and the recorded provenance all store the same value regardless of
// how the caller spaced it; this is the storage source of truth for every
// caller, and the facade's tag write-back mirrors it. The external-identifier
// fields (isrc, isbn, asin) additionally normalize to their canonical stored
// form here, ahead of the norm map being built, so provenance records the
// normalized value; a malformed identifier rejects the whole edit, as a date that is
// none does, and a year beside a date of another.
func normalizeEdits(edits map[string]string, op string) ([]string, map[string]string, error) {
	fields, norm, sent, err := readEdits(edits, op)
	if err == nil {
		for _, f := range fields {
			if err := sent[f].invalid; err != nil {
				return nil, nil, err
			}
		}
	}
	return fields, norm, err
}

// sentValue is an edit's value as it was sent, where that is not the form the catalog keeps one in, and
// the refusal of one that has none.
type sentValue struct {
	value   string
	invalid error
}

// readEdits is normalizeEdits for an edit of an item that can hold what it is sent already, as a form
// saved whole sends back a country or a barcode as the file states it (settleSentTx).
func readEdits(edits map[string]string, op string) ([]string, map[string]string, map[string]sentValue, error) {
	if len(edits) == 0 {
		return nil, nil, nil, waxerr.New(waxerr.CodeInvalid, op, "no fields to edit")
	}
	fields := make([]string, 0, len(edits))
	for f := range edits {
		if !model.IsMetadataField(f) {
			return nil, nil, nil, waxerr.New(waxerr.CodeInvalid, op, "not an editable metadata field: "+f)
		}
		fields = append(fields, f)
	}
	sort.Strings(fields)
	norm := make(map[string]string, len(edits))
	sent := map[string]sentValue{}
	for _, f := range fields {
		trimmed := strings.TrimSpace(edits[f])
		v, ok := model.NormalizeIdentifierField(f, trimmed)
		if !ok {
			msg := "invalid " + f + " value: " + trimmed
			switch f {
			case "date":
				msg += wantDate
			case "country":
				msg += wantCountry
			}
			sent[f] = sentValue{trimmed, waxerr.New(waxerr.CodeInvalid, op, msg)}
		} else if v != trimmed {
			sent[f] = sentValue{value: trimmed}
		}
		norm[f] = v
	}
	date, dated := norm["date"]
	if year, ok := norm["year"]; ok && dated && sent["date"].invalid == nil && yearNumber(year) != model.DateYear(date) {
		return nil, nil, nil, waxerr.New(waxerr.CodeInvalid, op, "year "+strconv.Quote(year)+" is not that of the date "+strconv.Quote(date)+" beside it")
	}
	return fields, norm, sent, nil
}

// settleSentTx takes for each value an entry sent in a form of its own the one its item holds, where they
// are the same. A malformed one that is not is refused.
func settleSentTx(ctx context.Context, tx *sql.Tx, e *editEntry) error {
	if len(e.sent) == 0 {
		return nil
	}
	held, err := editFieldValuesTx(ctx, tx, e.itemID, e.kind, slices.Sorted(maps.Keys(e.sent)))
	if err != nil {
		return err
	}
	for _, f := range e.fields {
		s, ok := e.sent[f]
		if has, known := held[f]; ok && known && s.value == has && (s.invalid != nil || slices.Contains(writtenValueFields, f)) {
			e.norm[f] = has
		} else if s.invalid != nil {
			return s.invalid
		}
	}
	return nil
}

// wantDate ends the refusal of a date with what one looks like.
const wantDate = " (want a year, a month or a day: 2019, 2019-03 or 2019-03-08)"

// wantCountry is wantDate for a country. It does not promise that the code exists.
const wantCountry = " (want one two-letter code, e.g. GB, an alpha-3 or UK alias, or XW/XE)"

// yearNumber is the year a value gives, 0 for none and for what is no number.
func yearNumber(value string) int {
	n, _ := strconv.Atoi(value)
	return n
}

// EditItemFields applies metadata-field edits to a track or book item in one
// transaction. It writes the denormalized subtype columns, re-resolves the affected
// normalized entities (a track's artist, release group, and album, or a book's
// contributors and series) and their rollups, and rebuilds the FTS row. Each edited
// field gets a provenance row recording the caller's attribution and the curated value,
// and the lock follows the caller's instruction: LockOn locks the field, LockOff clears
// the lock, and LockUnchanged leaves whatever was there. One item change delta is
// emitted at the end.
//
// A track's artist, album artist or album set to the value it holds is recorded like any
// other field and re-resolves nothing: the artists a file states one by one stay those
// artists, and the track stays on its album (editEntry.overlayTrack).
//
// The edit is DB-only. On-disk tags are left alone; the facade's opt-in write-back
// handles those. A locked field is refused with CodeLocked unless force passes the lock. A
// field that does not apply to the item's kind, such as artist on a book or author on
// a track, returns CodeInvalid, and an episode returns CodeUnsupported.
//
// Re-resolution can leave an entity with no items behind it. That ghost keeps a zero
// rollup row instead of being deleted here, which db verify reads as clean (its
// rollup query LEFT JOINs from the entity, so every entity has a row). The standing
// orphan-GC pass removes it later, so the edit needs no in-transaction GC.
func (s *Store) EditItemFields(ctx context.Context, itemPID model.PID, edits map[string]string, attr model.Attribution, lock model.LockWrite, force model.Force) error {
	const op = "store.EditItemFields"
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return err
	}
	if err := checkLockWrite(lock, op); err != nil {
		return err
	}
	if err := checkForce(force, op); err != nil {
		return err
	}
	// Validate every field name and normalize every value up front so a bad field
	// or a malformed identifier rejects the whole edit before any write.
	fields, norm, sent, err := readEdits(edits, op)
	if err != nil {
		return err
	}

	return s.writeTx(ctx, func(tx *sql.Tx) error {
		entries, err := collectEditEntriesTx(ctx, tx,
			[]editEntry{{pid: itemPID, fields: fields, norm: norm, sent: sent}}, force, false, op, nil)
		if err != nil {
			return err
		}
		_, err = applyEditEntriesTx(ctx, tx, s.log, entries, attr, lock, true, op)
		return err
	})
}

// applyEditEntriesTx is the shared tail of the three item-edit surfaces and the album
// fields walk: the rename pre-pass over the whole batch, then one apply per entry, then
// the union rollup refresh. It returns the pids it edited in entry order, which is what
// a batch surface reports back.
//
// The pre-pass runs first and once, over every entry, which is what lets a batch moving
// several members of an album onto one new key rewrite the entity in place rather than
// splitting it per item.
//
// owe records each value an entry changed as owed to the item's files
// (model.DiagTagWriteOwed). The edit surfaces set it; the album fields walk does not,
// since enrichment tracks what it owes the files on its own (EnrichmentWriteback).
func applyEditEntriesTx(ctx context.Context, tx *sql.Tx, log logger, entries []editEntry, attr model.Attribution, lock model.LockWrite, owe bool, op string) ([]model.PID, error) {
	for i := range entries {
		if err := dropUnchangedFactsTx(ctx, tx, &entries[i], lock); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := settleAdvisoryTx(ctx, tx, &entries[i], op); err != nil {
			return nil, err
		}
	}
	var before []map[string]string
	if owe {
		var err error
		if before, err = entryValuesTx(ctx, tx, entries); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	was, err := heldItemsTx(ctx, tx, itemsOf(entries))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	affected := newAffectedRollups()
	// Ahead of the renames, which then see the albums these leave without them.
	for i := range entries {
		if entries[i].album.On == "" {
			continue
		}
		if err := placeTx(ctx, tx, log, &entries[i], affected, op); err != nil {
			return nil, err
		}
	}
	if err := renameEntitiesForEditsTx(ctx, tx, log, entries, nil, nil, mergeByItems, affected, op); err != nil {
		return nil, err
	}
	named, off := itemsOf(entries), itemsOf(takenOff(entries))
	order, err := heldFirstTx(ctx, tx, named)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	for _, i := range order {
		e := entries[i]
		e.named = named
		if e.album.Off {
			e.named = off
		}
		cleared, err := applyItemEditTx(ctx, tx, log, e, attr, lock, op, affected)
		if err != nil {
			return nil, err
		}
		if owe {
			if err := noteOwedEntryTx(ctx, tx, e, before[i], cleared, attr); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		err = settlePlacedTx(ctx, tx, log, e, affected)
		if e.album.Off {
			err = takeOffAlbumTx(ctx, tx, log, e.itemID, e.pid, affected)
		}
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if !affected.empty() {
		err := markEditedTx(ctx, tx, was, affected)
		if err == nil {
			err = settleFiledTx(ctx, tx, log, affected, nowNS())
		}
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	edited := make([]model.PID, len(entries))
	for i, e := range entries {
		edited[i] = e.pid
	}
	return edited, nil
}

// settleAdvisoryTx puts the advisory that an edit of a track's explicit field comes to in place of the
// value given, which for a no depends on the one the track has.
func settleAdvisoryTx(ctx context.Context, tx *sql.Tx, e *editEntry, op string) error {
	value, ok := e.norm["explicit"]
	if !ok || e.kind != string(model.KindTrack) {
		return nil
	}
	tr, err := readTrackColumnsTx(ctx, tx, e.itemID)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := applyTrackEdit(&tr, "explicit", value, op); err != nil {
		return err
	}
	e.norm["explicit"] = string(tr.Advisory)
	return nil
}

// itemsOf lists the items of a batch.
func itemsOf(entries []editEntry) []int64 {
	items := make([]int64, len(entries))
	for i, e := range entries {
		items[i] = e.itemID
	}
	return items
}

// takenOff is the entries of a batch that take their track off its album.
func takenOff(entries []editEntry) []editEntry {
	return slices.DeleteFunc(slices.Clone(entries), func(e editEntry) bool { return !e.album.Off })
}

// heldFirstTx is the order a batch is applied in, as indexes of items: the songs held on an album ahead
// of the rest. An album whose songs all get other titles then has one of its own left to go along with,
// and not only guests that leave it later.
func heldFirstTx(ctx context.Context, tx *sql.Tx, items []int64) ([]int, error) {
	held, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM track WHERE album_held = 1 AND item_id IN "+inArray, idArray(items))
	if err != nil {
		return nil, err
	}
	is := make(map[int64]bool, len(held))
	for _, id := range held {
		is[id] = true
	}
	order := make([]int, 0, len(items))
	for _, first := range []bool{true, false} {
		for i, id := range items {
			if is[id] == first {
				order = append(order, i)
			}
		}
	}
	return order, nil
}

// editEntry is one resolved and validated batch-edit target: the item, the sorted
// field names, and the normalized values it will be edited with.
type editEntry struct {
	pid    model.PID
	itemID int64
	kind   string
	fields []string
	norm   map[string]string
	sent   map[string]sentValue // see settleSentTx
	// lists holds the names of a field whose credit somebody states name by name: the
	// credit path's already-cleaned list, or a rename's. The norm value is the joined
	// display, and no splitter can recover the list from it: "Gaiman & Pratchett" is one
	// author, and "A, B" is two. The scalar edit path has none and splits the value as it
	// always did.
	lists map[string][]string
	// settled are the fields of an artist rename's entry whose value the item holds already.
	// They count for the pre-pass and the report, and are neither applied nor refused over a
	// lock.
	settled []string
	// spared are the fields of an album rename's entry that say what the album is called and not the song,
	// which was put there under a title of its own. They count for the pre-pass alone.
	spared []string
	// album is the album the edit puts the track on, or takes it off, and owns the one it is put on
	// where it was a song of that already (placeTx).
	album model.AlbumTarget
	owns  int64
	// artistIDs are ids for artists the item credits after the edit, by name (landArtistIDsTx).
	artistIDs map[string]string
	// was is how a track was filed before the batch's rename pre-pass, which has since renamed
	// the artists its stored credits name and moved its album (buildRenameMember). It is nil
	// for an entry that edits no key.
	was *filing
	// named are the items the album may go along with where the track leaves it: the whole batch, or for
	// one taken off its album those taken off too.
	named []int64
	// filed says how a flagged track is filed from now on, for an entry that the store makes of it and that
	// edits nothing (fileAnewTx).
	filed *filedAs
}

// writes lists the entry's fields less the settled and the spared ones, those an edit writes to the item.
func (e editEntry) writes() []string {
	return slices.DeleteFunc(slices.Clone(e.fields), func(f string) bool { return slices.Contains(e.settled, f) || slices.Contains(e.spared, f) })
}

// overlayTrack applies the entry's value for field f to tr, and reports whether the value
// is one tr did not hold. A chain-key field sent as it stands is not applied, so the artists
// a file states one by one stay those artists and nothing files the track again.
func (e editEntry) overlayTrack(tr *model.Track, f, op string) (bool, error) {
	changed := e.norm[f] != scanFieldValue(f, itemTitle{}, *tr)
	names := e.lists[f]
	if !changed && names == nil && editKeyFields[f] {
		return false, nil
	}
	if err := applyTrackEdit(tr, f, e.norm[f], op); err != nil {
		return false, err
	}
	switch {
	case names == nil:
	case f == "artist":
		tr.Artists = names
	case f == "album_artist":
		tr.AlbumArtists = names
	}
	return changed || names != nil, nil
}

// collectEditEntriesTx resolves and validates every edit target in caller order, ahead
// of any apply, so the rename pre-pass can see the whole batch before the first write.
// A locked target is appended to skipped when skipLocked is set, exactly as the apply
// loops used to do in-line; skipped may be nil only when skipLocked is false. The
// first hard error aborts. Hoisting validation ahead of the applies is observably
// identical: everything runs in the one write transaction, and a batch never contains
// the same item twice, so no target is validated against state an earlier apply
// changed.
func collectEditEntriesTx(ctx context.Context, tx *sql.Tx, targets []editEntry, force model.Force, skipLocked bool, op string, skipped *[]model.PID) ([]editEntry, error) {
	entries := make([]editEntry, 0, len(targets))
	for _, e := range targets {
		itemID, kind, err := itemIDKindByPIDTx(ctx, tx, e.pid, op)
		if err != nil {
			return nil, err
		}
		if e.album.Named() && kind != string(model.KindTrack) {
			return nil, waxerr.New(waxerr.CodeInvalid, op, "a "+kind+" item goes on no album")
		}
		e.itemID, e.kind = itemID, kind
		if err := settleSentTx(ctx, tx, &e); err != nil {
			return nil, err
		}
		if err := validateEditTargetTx(ctx, tx, itemID, kind, e.writes(), force, op); err != nil {
			// A locked field is skippable when skipLocked is set; a kind mismatch
			// always aborts the batch (the field set is wrong for that item).
			if skipLocked && waxerr.Is(err, waxerr.CodeLocked) {
				*skipped = append(*skipped, e.pid)
				continue
			}
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// validateEditTargetTx checks that every field applies to the item's kind and, unless
// force passes its lock, that no target field is locked. A kind mismatch (album on a book,
// author on a track) or a missing edit path is CodeInvalid/CodeUnsupported; a locked
// field is CodeLocked.
func validateEditTargetTx(ctx context.Context, tx *sql.Tx, itemID int64, kind string, fields []string, force model.Force, op string) error {
	allowed := editableFieldsForKind(kind)
	if allowed == nil {
		return waxerr.New(waxerr.CodeUnsupported, op, "metadata editing is not supported for a "+kind+" item")
	}
	for _, f := range fields {
		if !allowed[f] {
			return waxerr.New(waxerr.CodeInvalid, op, "field "+f+" is not editable on a "+kind+" item")
		}
	}
	if force == model.ForceAll {
		return nil
	}
	// One query for the item's locked set, then membership checks, rather than a
	// per-field probe (which is N×F queries across a batch).
	locks, err := fieldLocksTx(ctx, tx, itemID)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	for _, f := range fields {
		if err := locks[f].refusal(force, op, "field "+f); err != nil {
			return err
		}
	}
	return nil
}

// applyItemEditTx applies the edits to one already-validated item: it writes the
// kind-specific columns and re-resolves entities into the shared affected set (the
// caller finalizes the rollups so a batch can union them once), records a provenance
// row per field, and emits one item change delta. It does NOT call maintainRollupsTx.
// It returns the totals it cleared beside a renumbered track's number, which the edit
// changed as surely as the fields it names.
func applyItemEditTx(ctx context.Context, tx *sql.Tx, log logger, e editEntry, attr model.Attribution, lock model.LockWrite, op string, affected *affectedRollups) ([]string, error) {
	var cleared []string
	var kept map[string]bool
	var err error
	switch e.kind {
	case string(model.KindTrack):
		cleared, kept, err = editTrackFieldsTx(ctx, tx, log, e, op, affected)
	case string(model.KindBook):
		kept, err = editBookFieldsTx(ctx, tx, e.itemID, e.fields, e.norm, op, affected)
	case string(model.KindEpisode):
		err = editEpisodeFieldsTx(ctx, tx, e.itemID, e.fields, e.norm, op)
	}
	if err != nil {
		return nil, err
	}

	// Record a provenance row for every edited field with the caller's attribution and
	// the curated value. A user or organize edit names no provider; an enrichment one
	// names the service that supplied the value. This runs in the same transaction as
	// the column writes, so the whole edit commits or rolls back together.
	now := nowNS()
	for _, f := range e.fields {
		if said, err := saysOfItselfTx(ctx, tx, e, f, kept[f]); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		} else if !said {
			if lock.Change == model.LockOn {
				if _, err := itemFieldKey(e.itemID, f).lockTx(ctx, tx, model.SourceTag, lock.Holder(attr), now); err != nil {
					return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			continue
		}
		if err := upsertEditProvenanceTx(ctx, tx, e.itemID, f, attr, e.norm[f], lock, now); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := supersedeTwinTx(ctx, tx, e.itemID, f, attr, lock, kept[f], affected); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if lock.Change == model.LockOff && e.norm[f] == "" {
			if err := emptyUnlockedItemTx(ctx, tx, e.itemID, e.kind, f); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if lock.Change != model.LockUnchanged && e.kind == string(model.KindTrack) && (f == "artist_sort" || f == "album_artist_sort") {
			settle := settleArtistSortOwedTx
			if lock.Change == model.LockOff && e.norm[f] == "" {
				settle = oweOtherSortsTx // it is the artist's to spell again
			}
			if err := settle(ctx, tx, e.itemID); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
	}
	// A total the edit cleared beside a number is recorded as the edit's, but never
	// locked by it: the next edit sets that total without force, and a locked number
	// keeps it clear on a rescan by the same rule (overlayStoredTrackTx).
	for _, f := range cleared {
		if err := upsertEditProvenanceTx(ctx, tx, e.itemID, f, attr, "", model.LockUnchanged.By(nil), now); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return cleared, appendChange(ctx, tx, "item", e.pid, model.OpUpdate)
}

// entryValuesTx reads each entry's edited fields (editFieldValuesTx) before anything in
// the edit runs: the rename pre-pass rewrites a shared entity in place, ahead of every
// apply, so a read inside the apply would already see the new name.
func entryValuesTx(ctx context.Context, tx *sql.Tx, entries []editEntry) ([]map[string]string, error) {
	out := make([]map[string]string, len(entries))
	for i, e := range entries {
		v, err := editFieldValuesTx(ctx, tx, e.itemID, e.kind, e.fields)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// noteOwedEntryTx records what an applied entry changed as owed to its item's files: each
// field whose stored value moved from before, and each total the apply cleared. A year or a date is
// owed by the files alone that a write of it would change (fileDateExpr).
func noteOwedEntryTx(ctx context.Context, tx *sql.Tx, e editEntry, before map[string]string, cleared []string, attr model.Attribution) error {
	if before == nil {
		return nil
	}
	after, err := editFieldValuesTx(ctx, tx, e.itemID, e.kind, e.fields)
	if err != nil {
		return err
	}
	changed := cleared
	for _, f := range e.fields {
		if before[f] != after[f] {
			changed = append(changed, f)
		}
	}
	if e.kind == string(model.KindTrack) {
		if err := spokeTx(ctx, tx, e.itemID, e.fields, changed); err != nil {
			return err
		}
	}
	dates := slices.ContainsFunc(e.fields, func(f string) bool { return f == "year" || f == "date" })
	if dates && slices.Contains(changed, "year") {
		// The date owed until now is not the item's any more.
		if err := deleteOwedTx(ctx, tx, "file_id IN (SELECT file_id FROM item_file WHERE item_id = ?)", e.itemID, []string{"date"}); err != nil {
			return err
		}
	}
	if err := noteOwedItemTx(ctx, tx, e.itemID, e.kind, changed, attr); err != nil || !dates {
		return err
	}
	return settleStatedDatesTx(ctx, tx, "item_id = ?1", e.itemID)
}

// editFieldValuesTx reads the stored values of an item's edited fields, as the strings
// the owed comparison uses. An episode, which owes its files nothing, and an item with no
// subtype row read as nil; the edit reports the missing row itself.
func editFieldValuesTx(ctx context.Context, tx *sql.Tx, itemID int64, kind string, fields []string) (map[string]string, error) {
	out := make(map[string]string, len(fields))
	switch kind {
	case string(model.KindTrack):
		tr, err := readTrackColumnsTx(ctx, tx, itemID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		title, err := readItemTitleTx(ctx, tx, itemID)
		if err != nil {
			return nil, err
		}
		for _, f := range fields {
			out[f] = scanFieldValue(f, title, tr)
		}
	case string(model.KindBook):
		b, title, err := loadBookForEditTx(ctx, tx, itemID)
		if waxerr.Is(err, waxerr.CodeNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, f := range fields {
			switch f {
			case "title", "title_sort":
				out[f] = scanFieldValue(f, title, model.Track{})
			default:
				out[f] = bookFieldValue(f, b)
			}
		}
	default:
		return nil, nil
	}
	return out, nil
}

// EditManyFields applies the same field edits to several track and/or book items in
// one transaction, so the whole batch commits or rolls back together. Validation runs
// per item up front inside the transaction: a field that does not apply to an item's
// kind is CodeInvalid and aborts the batch. A locked target field aborts with
// CodeLocked unless force passes the lock; with skipLocked the locked item is skipped (and
// reported) instead of failing the batch. The touched entities' rollups are
// recomputed once over the union of every edited item. Duplicate pids are collapsed.
func (s *Store) EditManyFields(ctx context.Context, itemPIDs []model.PID, edits map[string]string, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) (model.BatchEditResult, error) {
	const op = "store.EditManyFields"
	var res model.BatchEditResult
	if len(itemPIDs) == 0 {
		return res, waxerr.New(waxerr.CodeInvalid, op, "no items to edit")
	}
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return res, err
	}
	if err := checkLockWrite(lock, op); err != nil {
		return res, err
	}
	if err := checkForce(force, op); err != nil {
		return res, err
	}
	fields, norm, sent, err := readEdits(edits, op)
	if err != nil {
		return res, err
	}

	// Collapse duplicate pids, preserving first-seen order, so an item is edited once.
	unique := make([]model.PID, 0, len(itemPIDs))
	seen := make(map[model.PID]struct{}, len(itemPIDs))
	for _, pid := range itemPIDs {
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		unique = append(unique, pid)
	}

	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		targets := make([]editEntry, 0, len(unique))
		for _, pid := range unique {
			// A map each, since a book's edit records in it the display the text made there.
			targets = append(targets, editEntry{pid: pid, fields: fields, norm: maps.Clone(norm), sent: sent})
		}
		entries, err := collectEditEntriesTx(ctx, tx, targets, force, skipLocked, op, &res.Skipped)
		if err != nil {
			return err
		}
		edited, err := applyEditEntriesTx(ctx, tx, s.log, entries, attr, lock, true, op)
		if err != nil {
			return err
		}
		res.Edited = append(res.Edited, edited...)
		return nil
	})
	if err != nil {
		return model.BatchEditResult{}, err
	}
	return res, nil
}

// EditItemsFields applies a per-item field-edit map to several track and/or book
// items in one transaction, so the whole batch commits or rolls back together (the
// per-unit atomicity a caller writing distinct titles and track numbers across an
// album needs). It is EditManyFields with each item carrying its own map: the same
// validation, normalization, and lock semantics apply per entry, every touched
// entity lands in one shared affected set, and the rollups are recomputed once
// over the union. Any hard failure (a bad field, a malformed identifier, a missing
// item, a kind mismatch) rolls the whole batch back. A locked target aborts with
// CodeLocked unless force passes the lock; with skipLocked the locked item is skipped and
// reported instead. A duplicate pid is CodeInvalid, since two maps for one item
// are a caller bug rather than something to merge.
//
// An entry can put its track on an album, or take it off the one it is on, with its fields or
// alone (model.AlbumTarget). Only a track goes on one, and only of its own library. It can give the
// artists its item credits ids, with fields or alone (model.ItemFieldEdit.ArtistIDs); a name the item
// does not credit is CodeInvalid.
func (s *Store) EditItemsFields(ctx context.Context, edits []model.ItemFieldEdit, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) (model.BatchEditResult, error) {
	const op = "store.EditItemsFields"
	var res model.BatchEditResult
	if len(edits) == 0 {
		return res, waxerr.New(waxerr.CodeInvalid, op, "no items to edit")
	}
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return res, err
	}
	if err := checkLockWrite(lock, op); err != nil {
		return res, err
	}
	if err := checkForce(force, op); err != nil {
		return res, err
	}
	// Validate and normalize every entry before the transaction opens, so a bad
	// entry anywhere rejects the batch without a write.
	targets := make([]editEntry, 0, len(edits))
	seen := make(map[model.PID]struct{}, len(edits))
	for _, e := range edits {
		if _, dup := seen[e.ItemPID]; dup {
			return res, waxerr.New(waxerr.CodeInvalid, op, "duplicate item in batch: "+string(e.ItemPID))
		}
		seen[e.ItemPID] = struct{}{}
		if err := checkAlbumTarget(e.Album, op); err != nil {
			return res, err
		}
		target := editEntry{pid: e.ItemPID, norm: map[string]string{}, album: e.Album}
		if target.artistIDs, err = checkArtistIDs(e.ArtistIDs, op); err != nil {
			return res, err
		}
		if len(e.Fields) > 0 || !e.Album.Named() && len(e.ArtistIDs) == 0 {
			if target.fields, target.norm, target.sent, err = readEdits(e.Fields, op); err != nil {
				return res, err
			}
		}
		targets = append(targets, target)
	}

	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		entries, err := collectEditEntriesTx(ctx, tx, targets, force, skipLocked, op, &res.Skipped)
		if err != nil {
			return err
		}
		edited, err := applyEditEntriesTx(ctx, tx, s.log, entries, attr, lock, true, op)
		if err != nil {
			return err
		}
		res.Edited = append(res.Edited, edited...)
		res.KeptIDs, err = landArtistIDsTx(ctx, tx, entries, op)
		return err
	})
	if err != nil {
		return model.BatchEditResult{}, err
	}
	return res, nil
}

// editTrackFieldsTx applies the edits to a track item. It mutates the loaded track,
// updates the title on playable_item, and when an entity field changed re-resolves
// the entities and their rollups and rebuilds the FTS row. It returns the totals it
// cleared beside a renumbering (clearStaleTotalsTx), and the fields whose value was the one
// the track held (editEntry.overlayTrack).
func editTrackFieldsTx(ctx context.Context, tx *sql.Tx, log logger, e editEntry, op string, affected *affectedRollups) (cleared []string, kept map[string]bool, err error) {
	itemID, fields, edits := e.itemID, e.fields, e.norm
	tr, title, place, err := loadTrackForEditTx(ctx, tx, itemID)
	if err != nil {
		return nil, nil, err
	}
	loaded := tr
	kept = map[string]bool{}

	var touchTitle, touchTrack, touchEntities, relink, resent, editedComposer, editedComposerSort, editedVote bool
	var editedAlbum, editedAlbumSort, respelled bool
	newTitle := title
	for _, f := range fields {
		if f == "title" || f == "title_sort" {
			newTitle = applyTitleEdit(newTitle, f, edits[f])
			touchTitle = true
			continue
		}
		changed, err := e.overlayTrack(&tr, f, op)
		if err != nil {
			return nil, nil, err
		}
		kept[f] = !changed
		if kept[f] && editKeyFields[f] {
			resent = true
			continue
		}
		touchTrack = true
		editedComposer = editedComposer || f == "composer"
		editedComposerSort = editedComposerSort || f == "composer_sort"
		editedAlbum = editedAlbum || f == "album"
		editedAlbumSort = editedAlbumSort || f == "album_sort"
		respelled = respelled || f == "artist_sort" || f == "album_artist_sort"
		editedVote = editedVote || albumVoteFields[f]
		if editEntityFields[f] {
			touchEntities = true
			// A genre moves the item between genres alone: no artist, album or release
			// group counts it, and none takes a spelling from it.
			relink = relink || f != "genre"
		}
	}

	// A new year finds the file's own day again, where the file gives one of it or did.
	if tr.Year != loaded.Year && tr.Date == "" {
		if tr.Date, err = statedDateTx(ctx, tx, itemID, tr.Year); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}

	// A composer, artist, album or title edit drops the spelling beside it, but a locked spelling
	// the edit did not name is curated state it must not clobber. The lock validation
	// above checks only the target fields, so probe the side-cleared one here and restore
	// it. An explicitly edited spelling passed that validation (or was forced), so the
	// edit wins.
	for _, side := range []struct {
		edited, named bool
		field         string
		restore       func()
	}{
		{editedComposer, editedComposerSort, "composer_sort", func() { tr.ComposerSort = loaded.ComposerSort }},
		{editedAlbum, editedAlbumSort, "album_sort", func() { tr.AlbumSort = loaded.AlbumSort }},
		{tr.Artist != loaded.Artist, slices.Contains(fields, "artist_sort"), "artist_sort", func() { tr.ArtistSort = loaded.ArtistSort }},
		{tr.AlbumArtist != loaded.AlbumArtist, slices.Contains(fields, "album_artist_sort"), "album_artist_sort", func() { tr.AlbumArtistSort = loaded.AlbumArtistSort }},
		{newTitle.title != title.title, slices.Contains(fields, "title_sort"), "title_sort", func() { newTitle.sort = title.sort }},
	} {
		if !side.edited || side.named {
			continue
		}
		locked, err := fieldLockedTx(ctx, tx, itemID, side.field)
		if err != nil {
			return nil, nil, err
		}
		if locked {
			side.restore()
		}
	}
	if cleared, err = clearStaleTotalsTx(ctx, tx, itemID, &tr, edits); err != nil {
		return nil, nil, err
	}

	// Title first, so the FTS rebuild below (which reads the item's title from
	// playable_item) picks up the new value.
	if touchTitle {
		if err := writeItemTitleTx(ctx, tx, itemID, newTitle); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if touchTrack {
		if err := upsertTrack(ctx, tx, itemID, tr); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := setReleaseYearTx(ctx, tx, itemID, tr.Year); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	// The album's year and values follow its members', and the album, its release group and the
	// artists take their spellings from what members state.
	if editedVote || editedAlbumSort {
		if err := affected.collectAlbumOf(ctx, tx, itemID, editedAlbumSort); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}

	if respelled {
		if err := affected.collectFilers(ctx, tx, itemID); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}

	switch {
	case touchEntities && !relink:
		if err := affected.collectGenres(ctx, tx, itemID); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := syncItemGenres(ctx, tx, itemID, tr.Genres, tr.Genre); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := syncSearchFTS(ctx, tx, itemID, tr); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := affected.collectGenres(ctx, tx, itemID); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	case touchEntities:
		from := e.was
		if from == nil {
			f, err := filingTx(ctx, tx, itemID, loaded, place)
			if err != nil {
				return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			from = &f
		}
		from.put = e.album.On != ""
		if err := refileTrackTx(ctx, tx, log, itemID, *from, tr, place, e.named, affected); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	case touchTitle || editedComposer || resent:
		// The title and the composer feed the search row too, and so does the name of an
		// artist the batch renamed around a track that read it already. The entity branch
		// above is what rebuilds it otherwise.
		if err := syncSearchFTS(ctx, tx, itemID, tr); err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return cleared, kept, nil
}

// refileTrackTx re-resolves the FKs and genres of a track an edit left as now, which also
// rebuilds its search row, and adds the entities it belongs to before and after to the
// caller-supplied set. from is how it was filed before the edit and before anything the edit
// renamed. Release ids of its files that lead to another album than the edit's are owed a
// strip. The caller finalizes the rollups, so a batch unions every item's touched entities and
// recomputes once.
//
// named are the items the edit names. A song that leaves an album with others that are none of them
// leaves it to those as it is, though it is the last of its own (leftToOthersTx).
func refileTrackTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, from filing, now model.Track, place trackPlace, named []int64, affected *affectedRollups) error {
	if err := affected.collect(ctx, tx, itemID); err != nil {
		return err
	}
	as, err := ownAfterTx(ctx, tx, itemID, from.flagged, now, place)
	if err != nil {
		return err
	}
	as.file(&now)
	stays, err := staysHeldTx(ctx, tx, itemID, from, now.Album)
	if err != nil {
		return err
	}
	keepAlbum := stays
	if stays {
		now.MBReleaseID, now.MBReleaseGroupID = "", ""
	} else if keepAlbum, err = editKeepsAlbumTx(ctx, tx, itemID, from, &now, place); err != nil {
		return err
	}
	leaves := from.held && !stays
	if !from.held && !keepAlbum {
		var on sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT album_id FROM track WHERE item_id = ?", itemID).Scan(&on); err != nil {
			return err
		}
		if leaves, err = leftToOthersTx(ctx, tx, on.Int64, named, now, place); err != nil {
			return err
		}
	}
	// No prior path and no file id: an edit moves no file, so the folder the album
	// key names is the one the item still sits in.
	if _, err := resolveAndLinkEntities(ctx, tx, log, resolveIn{itemID: itemID, tr: now, place: place, held: from, keepAlbum: keepAlbum, leaves: leaves, edit: true}, affected); err != nil {
		return err
	}
	if err := dropMootIDsOwedTx(ctx, tx, itemID); err != nil {
		return err
	}
	if keepAlbum {
		return affected.collect(ctx, tx, itemID)
	}
	// What the file itself names, which a lock on the album it left may have set aside.
	if stated, err := statedReleaseIDsTx(ctx, tx, itemID); err != nil {
		return err
	} else if stated != (model.ReleaseIDs{}) {
		if err := releaseStripsFollowTx(ctx, tx, itemID, model.Attribution{Source: model.SourceUser}); err != nil {
			return err
		}
	}
	return affected.collect(ctx, tx, itemID)
}

// editKeepsAlbumTx reports whether an edit that left a track, filed as from, as now leaves it on
// its album, and gives now the release ids that go with where it is.
//
// The ids its file names hold a track on the album they lead to (albumByIDsTx) under the title
// it had or the album's own, and take it there when the edit gives it that album's. Under a
// third title the edit has taken it off that release, and one detached from it stays off
// through any other. A track no id holds goes by its names: it stays while its key does
// not move, moves to another spelling of the same artists that no other album answers to, or is
// one the album goes on answering by a fold (staysFoldedTx). Both keys are taken under the
// file's one path, so a folder an organize moved it out of, which the album's key goes on naming
// while any of it is still there, is no reason to leave.
//
// One that leaves an album whose locked id had set aside what its file names (setAsideIDsTx) goes
// where the file says, as the next read of it would take it.
func editKeepsAlbumTx(ctx context.Context, tx *sql.Tx, itemID int64, from filing, now *model.Track, place trackPlace) (bool, error) {
	now.MBReleaseID, now.MBReleaseGroupID = "", ""
	title := identity.TitleKey(now.Album)
	var al rekeyAlbum
	err := tx.QueryRowContext(ctx, "SELECT al.id, al.title, al.match_key FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).Scan(&al.id, &al.title, &al.key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	kept := title == from.title || title == identity.TitleKey(al.title)
	led, err := albumByIDsTx(ctx, tx, from.stated, place)
	if err != nil {
		return false, err
	}
	if led != nil && (led.id == al.id && kept || title != from.title && title == identity.TitleKey(led.title)) {
		now.MBReleaseID, now.MBReleaseGroupID = from.stated.Release, from.stated.Group
		return led.id == al.id, nil
	}
	if kept {
		now.MBReleaseGroupID = from.groupID
	}
	named, err := namedChainKeys(ctx, tx, *now, place)
	if err != nil {
		return false, err
	}
	if from.foldKey != "" {
		if stays, err := heldStaysFoldedTx(ctx, tx, itemID, from, named, now.Album, place); err != nil || stays {
			return stays, err
		}
	}
	to, err := albumChainKeys(ctx, tx, *now, place)
	if err != nil || from.same(to) || to.album != "" && to.album == al.key {
		return err == nil, err
	}
	_, respelled, err := oneKeyTx(ctx, tx, []string{from.album, to.album})
	if err != nil {
		return false, err
	}
	holder, err := keyHolderTx(ctx, tx, model.MergeAlbum, to.album, al.id)
	if err != nil || holder == "" && respelled {
		return err == nil, err
	}
	if holder == "" {
		// Names its own album answers to by a fold, as a rename that merged it there leaves them.
		if mine, err := entityByFoldTx(ctx, tx, model.MergeAlbum, to.album, 0); err != nil || mine.id == al.id && al.id != 0 {
			return err == nil, err
		}
	}
	if title == from.title {
		aside, err := setAsideIDsTx(ctx, tx, itemID, al.id, place)
		if err != nil || aside != (model.ReleaseIDs{}) {
			now.MBReleaseID, now.MBReleaseGroupID = aside.Release, aside.Group
			return false, err
		}
	}
	if holder != "" {
		return false, nil
	}
	into, err := identifiedAlbumNamedTx(ctx, tx, named.album)
	if err != nil || into == nil {
		return false, err
	}
	return into.id == al.id, foldSongTx(ctx, tx, model.PID(into.pid), named.album, now.Album, place)
}

// editBookFieldsTx applies the edits to a book item. It mutates the loaded book,
// updates the title on playable_item, and re-upserts the book, which re-resolves the
// contributor artists and series, rebuilds the item genres and FTS row, and refreshes
// the touched entities' rollups. Reusing upsertBook, the scanner's own book writer,
// means a user edit resolves identity the same way a scan does. It returns the fields whose
// value was the one the book held, as editTrackFieldsTx does.
func editBookFieldsTx(ctx context.Context, tx *sql.Tx, itemID int64, fields []string, edits map[string]string, op string, affected *affectedRollups) (map[string]bool, error) {
	b, title, err := loadBookForEditTx(ctx, tx, itemID)
	if err != nil {
		return nil, err
	}
	loaded := b

	var touchTitle, touchBook, editedAuthor, editedAuthorSort bool
	newTitle := title
	for _, f := range fields {
		if f == "title" || f == "title_sort" {
			newTitle = applyTitleEdit(newTitle, f, edits[f])
			touchTitle = true
			continue
		}
		if err := applyBookEdit(&b, f, edits[f], op); err != nil {
			return nil, err
		}
		touchBook = true
		editedAuthor = editedAuthor || f == "author"
		editedAuthorSort = editedAuthorSort || f == "author_sort"
	}
	if b.Year != loaded.Year && b.Date == "" { // see editTrackFieldsTx
		if b.Date, err = statedDateTx(ctx, tx, itemID, b.Year); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	kept := map[string]bool{}
	for _, f := range fields {
		kept[f] = bookFieldValue(f, b) == bookFieldValue(f, loaded)
	}
	// The value recorded for a credit-backed field is the display the column holds,
	// not the text typed, so the row goes on describing the column: a later credit
	// write naming the same people keeps it (supersedeTwinTx, twinReproduces) and a
	// rescan finds the file reproducing it.
	if editedAuthor {
		edits["author"] = b.Author
	}
	if slices.Contains(fields, "narrator") {
		edits["narrator"] = b.Narrator
	}

	// An author edit drops the author_sort spelling, but a locked spelling the edit did
	// not name is curated state that must survive it. The lock validation above checks
	// only the target fields, so probe the side-cleared one here and restore it (the
	// composer_sort probe in editTrackFieldsTx is the same pattern).
	if editedAuthor && !editedAuthorSort {
		locked, err := fieldLockedTx(ctx, tx, itemID, "author_sort")
		if err != nil {
			return nil, err
		}
		if locked {
			b.AuthorSort = loaded.AuthorSort
		}
	}
	if newTitle.title != title.title && !slices.Contains(fields, "title_sort") {
		locked, err := fieldLockedTx(ctx, tx, itemID, "title_sort")
		if err != nil {
			return nil, err
		}
		if locked {
			newTitle.sort = title.sort
		}
	}

	if touchTitle {
		if err := writeItemTitleTx(ctx, tx, itemID, newTitle); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}

	switch {
	case touchBook:
		// upsertBook re-resolves the series and contributors, adding the touched artists
		// to the caller-supplied affected set, then rewrites the book row, syncs item
		// genres, and rebuilds the book FTS row from the title updated above. Collecting
		// genres before and after keeps the genre rollup current; the caller finalizes.
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := dropBookFactsTx(ctx, tx, itemID, &b, fields, nil, 0); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := upsertBook(ctx, tx, itemID, b, affected); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := setReleaseYearTx(ctx, tx, itemID, b.Year); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	case touchTitle:
		// The book row is not rewritten, so the row indexes the author it stores.
		if err := syncBookSearchFTS(ctx, tx, itemID, b, b.Author); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return kept, nil
}

// numberTotals pairs each numbering field with the total that qualifies it.
var numberTotals = []struct{ number, total string }{
	{"track_no", "track_total"},
	{"disc_no", "disc_total"},
}

// clearStaleTotalsTx clears the total a renumbering left behind: a number edited past a
// total the edit did not name would read as "7 of 1", so that total goes unless it is
// locked. It returns the totals it cleared, in numberTotals order.
func clearStaleTotalsTx(ctx context.Context, tx *sql.Tx, itemID int64, tr *model.Track, edits map[string]string) ([]string, error) {
	var cleared []string
	for _, p := range numberTotals {
		_, renumbered := edits[p.number]
		_, named := edits[p.total]
		if !renumbered || named {
			continue
		}
		number, total := tr.TrackNo, &tr.TrackTotal
		if p.number == "disc_no" {
			number, total = tr.DiscNo, &tr.DiscTotal
		}
		if !staleTotal(number, *total) {
			continue
		}
		locked, err := fieldLockedTx(ctx, tx, itemID, p.total)
		if err != nil {
			return nil, err
		}
		if !locked {
			*total = 0
			cleared = append(cleared, p.total)
		}
	}
	return cleared, nil
}

// staleTotal reports a total that cannot qualify its number: one the number has passed.
func staleTotal(number, total int) bool { return total > 0 && total < number }

// applyTrackEdit mutates one field of tr in place, parsing the numeric fields. An
// empty numeric value clears the field (nullInt stores 0 as NULL). It never handles
// title, which lives on playable_item and is applied by the caller.
func applyTrackEdit(tr *model.Track, field, value, op string) error {
	switch field {
	case "artist":
		// The credit is stored raw and left for resolution to split (creditNames
		// splits a nil list), exactly as a scanned single-frame credit is: the
		// contributor rows still follow through resolveAndLinkEntities, and the
		// album is filed under the artist the same value in a tag would file it
		// under. A list stated name by name is edited as the list it is
		// (identity.EditedCredit). A new name drops the sort spelling of the one it replaced.
		if value != tr.Artist {
			tr.ArtistSort = ""
		}
		tr.Artist = value
		tr.Artists = identity.EditedCredit(value, tr.Artists, identity.SplitPerformerCredit)
	case "album_artist":
		// A new album artist drops the spelling of the one it replaced, as the artist does.
		if value != tr.AlbumArtist {
			tr.AlbumArtistSort = ""
		}
		tr.AlbumArtist = value
		tr.AlbumArtists = identity.EditedCredit(value, tr.AlbumArtists, identity.SplitPerformerCredit)
	case "album":
		// So does a new album; editTrackFieldsTx restores a locked album_sort.
		if value != tr.Album {
			tr.AlbumSort = ""
		}
		tr.Album = value
	case "album_sort":
		tr.AlbumSort = value
	case "composer":
		// A new composer drops the sort spelling of the name it replaced (like the artist
		// case above), so the key follows the new composer. When composer_sort is locked
		// and not itself edited, editTrackFieldsTx restores the locked spelling after the
		// apply loop.
		if value != tr.Composer {
			tr.ComposerSort = ""
		}
		tr.Composer = value
	case "composer_sort":
		// The literal spelling is stored and upsertTrack folds the key from it; an empty
		// value clears it, so the key folds the composer again. The sorted field order
		// applies "composer" first, so a combined edit keeps the explicit spelling.
		tr.ComposerSort = value
	case "comment":
		tr.Comment = value
	case "media":
		tr.Media = value
	case "label":
		tr.Label = value
	case "barcode":
		tr.Barcode = value
	case "catalog_number":
		tr.CatalogNumber = value
	case "country":
		tr.Country = value
	case "artist_sort":
		tr.ArtistSort = value
	case "album_artist_sort":
		tr.AlbumArtistSort = value
	case "genre":
		tr.Genre = value
		tr.Genres = identity.SplitGenres(value)
	case "isrc":
		tr.ISRC = value
	case "mbid":
		if err := validateMBIDField(value, op); err != nil {
			return err
		}
		tr.MBID = value
	case "compilation":
		b, err := parseBoolField(value, "compilation", op)
		if err != nil {
			return err
		}
		tr.Compilation = b
	case "explicit":
		a, ok := model.ParseAdvisory(value, tr.Advisory)
		if !ok {
			return waxerr.New(waxerr.CodeInvalid, op, "field explicit must be a boolean or clean: "+value)
		}
		tr.Advisory = a
	case "year":
		n, err := parseYearField(value, op)
		if err != nil {
			return err
		}
		// A date of that year already goes on saying the day.
		if n != tr.Year {
			tr.Year, tr.Date = n, ""
		}
	case "date":
		tr.Year, tr.Date = model.DateYear(value), value
	case "track_no":
		n, err := parseIntField(value, "track_no", op)
		if err != nil {
			return err
		}
		tr.TrackNo = n
	case "disc_no":
		n, err := parseIntField(value, "disc_no", op)
		if err != nil {
			return err
		}
		tr.DiscNo = n
	case "track_total":
		n, err := parseIntField(value, "track_total", op)
		if err != nil {
			return err
		}
		tr.TrackTotal = n
	case "disc_total":
		n, err := parseIntField(value, "disc_total", op)
		if err != nil {
			return err
		}
		tr.DiscTotal = n
	case "bpm":
		// Integers only. The BPM tag itself accepts a fraction on disk and the reader
		// rounds one on the way in, but an edit is someone stating a number, so "120.5"
		// is rejected here rather than silently rounded to something they did not type.
		n, err := parseIntField(value, "bpm", op)
		if err != nil {
			return err
		}
		if n > model.MaxBPM {
			return waxerr.New(waxerr.CodeInvalid, op, "field bpm is out of range: "+value)
		}
		tr.BPM = n
	default:
		// Unreachable: the caller validated field against trackEditFields and split off
		// title, so every remaining case is handled above.
		return waxerr.New(waxerr.CodeInvalid, op, "unhandled track field: "+field)
	}
	return nil
}

// editedPeople is the people an edit of a book's credit to value names, and the display they
// make: the list the credit held with the names the edit changed, or value split.
func editedPeople(value string, held []string) ([]string, string) {
	if names := identity.EditedCredit(value, held, identity.SplitCredits); names != nil {
		return names, identity.JoinCredits(names)
	}
	return identity.CreditDisplay(value)
}

// applyBookEdit mutates one field of b in place. An author or narrator value splits
// into contributor entities the same way the scanner splits a credit. It never handles
// title, which lives on playable_item and is applied by the caller.
func applyBookEdit(b *model.Book, field, value, op string) error {
	switch field {
	case "author":
		// The text names the people to credit and the display they make
		// (identity.CreditDisplay): "A & B" is two authors shown as "A, B", and text
		// naming nobody clears the role. A comma is not a separator, so restating the
		// display the catalog shows makes the same display again, and then the credits
		// stand as they are rather than becoming one artist named after the line, and an
		// edit of one name in it leaves the others theirs (editedPeople). A new author drops
		// the sort spelling of the name it replaced, so the key follows the new author. When
		// author_sort is locked and not itself edited, editBookFieldsTx restores the
		// locked spelling after the apply loop.
		names, display := editedPeople(value, b.Authors)
		if display == b.Author {
			return nil
		}
		b.Authors, b.Author, b.AuthorSort = names, display, ""
	case "author_sort":
		// The literal spelling is stored and upsertBook folds the key from it; an empty
		// value clears it, so the key folds the author again. The sorted field order
		// applies "author" first, so a combined edit keeps the explicit spelling.
		b.AuthorSort = value
	case "narrator":
		// The author's rule, without a sort spelling to drop.
		names, display := editedPeople(value, b.Narrators)
		if display == b.Narrator {
			return nil
		}
		b.Narrators, b.Narrator = names, display
	case "series":
		b.Series = value
	case "subtitle":
		b.Subtitle = value
	case "genre":
		b.Genre = value
		b.Genres = identity.SplitGenres(value)
	case "publisher":
		b.Publisher = value
	case "asin":
		b.ASIN = value
	case "isbn":
		b.ISBN = value
	case "edition":
		b.Edition = value
	case "description":
		b.Description = value
	case "mbid":
		if err := validateMBIDField(value, op); err != nil {
			return err
		}
		b.MBID = value
	case "year":
		n, err := parseYearField(value, op)
		if err != nil {
			return err
		}
		if n != b.Year { // see applyTrackEdit
			b.Year, b.Date = n, ""
		}
	case "date":
		b.Year, b.Date = model.DateYear(value), value
	default:
		// Unreachable: the caller validated field against bookEditFields and split off
		// title.
		return waxerr.New(waxerr.CodeInvalid, op, "unhandled book field: "+field)
	}
	return nil
}

// parseIntField parses an integer field value, treating an empty string as 0 (a
// clear). A non-numeric value is a usage error.
func parseIntField(value, field, op string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, waxerr.New(waxerr.CodeInvalid, op, "field "+field+" must be an integer: "+value)
	}
	// year, track_no, and disc_no are all non-negative. A negative value is a usage
	// error rather than a clear. An empty string clears the field, and 0 stores as NULL.
	if n < 0 {
		return 0, waxerr.New(waxerr.CodeInvalid, op, "field "+field+" cannot be negative: "+value)
	}
	return n, nil
}

// parseYearField is parseIntField for a year, which a file states in four digits.
func parseYearField(value, op string) (int, error) {
	if len(value) > 4 && model.ValidPartialDate(value) {
		return 0, waxerr.New(waxerr.CodeInvalid, op, "field year takes a year alone, and field date the day: "+value)
	}
	n, err := parseIntField(value, "year", op)
	if err == nil && n > 9999 {
		return 0, waxerr.New(waxerr.CodeInvalid, op, "field year is out of range: "+value)
	}
	return n, err
}

// parseBoolField parses a boolean field value via the shared model vocabulary. An
// empty string clears the field to false. A value it does not recognize is a usage
// error.
func parseBoolField(value, field, op string) (bool, error) {
	v, ok := model.ParseBoolValue(value)
	if !ok {
		return false, waxerr.New(waxerr.CodeInvalid, op, "field "+field+" must be a boolean: "+value)
	}
	return v, nil
}

// validateMBIDField accepts an empty value (a clear) or a canonical UUID. The
// MusicBrainz identifiers WaxBin stores are UUIDs; a malformed one is a usage error
// rather than something to persist and later fail to match.
func validateMBIDField(value, op string) error {
	if value == "" || isCanonicalUUID(value) {
		return nil
	}
	return waxerr.New(waxerr.CodeInvalid, op, "mbid must be a UUID or empty: "+value)
}

// isCanonicalUUID reports whether s is a canonical 8-4-4-4-12 hex UUID.
func isCanonicalUUID(s string) bool { return model.IsMBID(s) }

// loadTrackForEditTx reads a track item's current denormalized columns, title, and
// primary-file path so an edit can change one field and re-resolve. Genres come from
// the item_genre links by display name rather than from re-splitting the joined genre
// column, so an edit that does not touch genre re-applies the same set it read. The
// place anchors the folder-keyed AlbumKey, which keeps the album identity stable across
// re-resolution.
func loadTrackForEditTx(ctx context.Context, tx *sql.Tx, itemID int64) (model.Track, itemTitle, trackPlace, error) {
	const op = "store.EditItemFields"
	// The primary file's path anchors the folder-keyed album identity, and a track without
	// one (an archived item) stays keyed by the folder of the album it is on.
	var place trackPlace
	err := tx.QueryRowContext(ctx, `SELECT f.path FROM item_file itf JOIN file f ON f.id = itf.file_id
		WHERE itf.item_id = ? AND itf.role = 'primary'`, itemID).Scan(&place.path)
	if errors.Is(err, sql.ErrNoRows) {
		var key string
		err = tx.QueryRowContext(ctx, "SELECT al.match_key, "+inTrashExpr+` FROM track t
			JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id WHERE t.item_id = ?`, itemID).Scan(&key, &place.trashed)
		place.folder = albumKeyFolder(key)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.Track{}, itemTitle{}, trackPlace{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	tr, err := loadTrackAtTx(ctx, tx, itemID, place)
	if err != nil {
		return tr, itemTitle{}, trackPlace{}, err
	}
	title, err := readItemTitleTx(ctx, tx, itemID)
	if err != nil {
		return tr, itemTitle{}, trackPlace{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return tr, title, place, nil
}

// loadTrackAtTx is the track of loadTrackForEditTx for a file at place, which says whether its
// album knows it by a release id (adoptEntityKeyMBIDs).
func loadTrackAtTx(ctx context.Context, tx *sql.Tx, itemID int64, place trackPlace) (model.Track, error) {
	const op = "store.EditItemFields"
	tr, err := readTrackTx(ctx, tx, itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return tr, waxerr.New(waxerr.CodeNotFound, op, "item has no track row")
	}
	if err != nil {
		return tr, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if tr.Genres, err = currentItemGenresTx(ctx, tx, itemID); err != nil {
		return tr, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if tr.Artists, err = statedList(ctx, tx, itemID, model.RoleArtist, tr.Artist, identity.SplitPerformerCredit); err == nil {
		tr.AlbumArtists, err = statedList(ctx, tx, itemID, model.RoleAlbumArtist, tr.AlbumArtist, identity.SplitPerformerCredit)
	}
	if err == nil {
		err = adoptEntityKeyMBIDs(ctx, tx, itemID, place, &tr)
	}
	return tr, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// applyTitleEdit applies a title or title_sort edit. A new title drops the spelling of the
// one it replaced, as a new artist drops artist_sort; the sorted field order applies
// "title" first, so a combined edit keeps an explicit spelling.
func applyTitleEdit(t itemTitle, field, value string) itemTitle {
	if field == "title_sort" {
		t.sort = value
		return t
	}
	if value != t.title {
		t.sort = ""
	}
	t.title = value
	return t
}

// readItemTitleTx reads an item's title and its spelling.
func readItemTitleTx(ctx context.Context, q queryer, itemID int64) (itemTitle, error) {
	var t itemTitle
	err := q.QueryRowContext(ctx, "SELECT title, title_sort FROM playable_item WHERE id = ?", itemID).Scan(&t.title, &t.sort)
	return t, err
}

// writeItemTitleTx writes an item's title and spelling with the key they fold to.
func writeItemTitleTx(ctx context.Context, tx *sql.Tx, itemID int64, t itemTitle) error {
	_, err := tx.ExecContext(ctx, "UPDATE playable_item SET title=?, title_sort=?, sort_key=?, title_key=?, updated_at=? WHERE id=?",
		t.title, t.sort, itemSortKey(t.title, t.sort), model.SortKey(t.title), nowNS(), itemID)
	return err
}

// readTrackTx reads a track's columns (readTrackColumnsTx) and the credits that show in none.
func readTrackTx(ctx context.Context, q queryer, itemID int64) (model.Track, error) {
	tr, err := readTrackColumnsTx(ctx, q, itemID)
	if err == nil {
		_, tr.Credits, err = trackCreditsTx(ctx, q, itemID)
	}
	return tr, err
}

// readTrackColumnsTx reads a track row's denormalized columns, the values upsertTrack
// writes. A missing row is sql.ErrNoRows.
func readTrackColumnsTx(ctx context.Context, q queryer, itemID int64) (model.Track, error) {
	tr := model.Track{ItemID: itemID}
	var trackNo, trackTotal, discNo, discTotal, year, bpm sql.NullInt64
	var compilation int
	var mbid sql.NullString
	err := q.QueryRowContext(ctx, `SELECT artist, artist_sort, album, album_sort, album_artist, album_artist_sort,
		composer, composer_sort, comment, track_no, track_total, disc_no, disc_total, year, date, bpm, genre, compilation, own_compilation,
		CASE WHEN own_compilation = 1 THEN COALESCE((SELECT a.name FROM artist a WHERE a.id = album_artist_id AND a.id <> artist_id), '') ELSE '' END, advisory,
		isrc, mbid, media, label, barcode, catalog_number, country, original_date
		FROM track WHERE item_id = ?`, itemID).Scan(
		&tr.Artist, &tr.ArtistSort, &tr.Album, &tr.AlbumSort, &tr.AlbumArtist, &tr.AlbumArtistSort,
		&tr.Composer, &tr.ComposerSort, &tr.Comment, &trackNo, &trackTotal, &discNo, &discTotal, &year, &tr.Date, &bpm,
		&tr.Genre, &compilation, &tr.OwnCompilation, &tr.CompilationArtist, &tr.Advisory, &tr.ISRC, &mbid, &tr.Media, &tr.Label, &tr.Barcode, &tr.CatalogNumber,
		&tr.Country, &tr.OriginalDate)
	if err != nil {
		return tr, err
	}
	tr.TrackNo, tr.TrackTotal = int(trackNo.Int64), int(trackTotal.Int64)
	tr.DiscNo, tr.DiscTotal = int(discNo.Int64), int(discTotal.Int64)
	tr.Year = int(year.Int64)
	tr.BPM = int(bpm.Int64)
	tr.Compilation = compilation != 0
	tr.MBID = mbid.String
	return tr, nil
}

// statedList returns the artists an item credits in role, in credited order and spelled as
// text, the credit's display, spells them, where splitting the text does not give them: a
// curated credit, or one its file states name by name. It is nil for a list the text gives,
// which was split from it: re-resolution has to split it again the way the scan did, so that
// an edit of another field (or the scan-lock overlay on a forced rescan) cannot move the
// grouping key.
func statedList(ctx context.Context, q queryer, itemID int64, role model.ContributorRole, text string, split func(string) []string) ([]string, error) {
	credited, err := roleCredit(ctx, q, itemID, role)
	if err != nil {
		return nil, err
	}
	if given, err := creditsNames(ctx, q, credited, split(text)); err != nil || given {
		return nil, err
	}
	return spellCredit(ctx, q, text, credited)
}

// creditsNames reports whether a credit's artists are the ones names file under, one named
// twice counted once. It goes by the artists where the names differ, since a credit's text
// goes on spelling what its file does after a merge or a respelling renamed the artist.
func creditsNames(ctx context.Context, q queryer, credited creditState, names []string) (bool, error) {
	if foldedNamesEqual(credited.names, names) {
		return true, nil
	}
	keys := artistKeys(names)
	spellings, err := artistSpellings(ctx, q, keys)
	if err != nil {
		return false, err
	}
	var filed []string
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		s := spellings[k]
		if s == nil {
			return false, nil
		}
		if !seen[s[0]] {
			seen[s[0]], filed = true, append(filed, s[0])
		}
	}
	return slices.Equal(artistKeys(credited.names), filed), nil
}

// artistByKey returns the id of the artist a match key files under, the one holding it or
// else the one a fold of it names, and 0 for none.
func artistByKey(ctx context.Context, q queryer, key string) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, "SELECT COALESCE("+artistByKeySQL+", 0)", key).Scan(&id)
	return id, err
}

// foldedNamesEqual reports whether two lists of artists match element-wise through NameKey.
func foldedNamesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if identity.NameKey(a[i]) != identity.NameKey(b[i]) {
			return false
		}
	}
	return true
}

// artistKeys folds each of names, which are artists' (identity.NameKey).
func artistKeys(names []string) []string {
	keys := make([]string, len(names))
	for i, n := range names {
		keys[i] = identity.NameKey(n)
	}
	return keys
}

// adoptEntityKeyMBIDs gives a loaded track the release ids its album knows it by: those its file
// names (file.release_mbid), where they lead to the album and the group it is on. They then
// make the keys a scan of the file does, and an album keyed on its release id is not re-keyed
// by the names of its tracks.
//
// A track of an album keyed by its names is lent the id only where its own names miss that
// key. The album's other tracks may have no id, and were all of them to compute the id's key,
// the chain rename would write it onto the row and lose those for good. One whose file names
// no more than the release group is lent that id the same way.
func adoptEntityKeyMBIDs(ctx context.Context, tx *sql.Tx, itemID int64, place trackPlace, tr *model.Track) error {
	stated, err := place.statedTx(ctx, tx, itemID)
	if err != nil || stated == (model.ReleaseIDs{}) {
		return err
	}
	var albumID, rgID sql.NullInt64
	var albumKey, rgKey sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT al.id, al.match_key, rg.id, rg.match_key FROM track t
		LEFT JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?`, itemID).Scan(&albumID, &albumKey, &rgID, &rgKey); err != nil {
		return err
	}
	if strings.HasPrefix(rgKey.String, mbidKeyPrefix) {
		if named, err := namesGroupTx(ctx, tx, stated, rgID.Int64); err != nil {
			return err
		} else if named {
			tr.MBReleaseGroupID = stated.Group
		}
	}
	led, err := albumByIDsTx(ctx, tx, stated, place)
	if err != nil || led == nil || led.id != albumID.Int64 {
		return err
	}
	if !strings.HasPrefix(albumKey.String, mbidKeyPrefix) {
		own, err := albumChainKeys(ctx, tx, *tr, place)
		if err != nil {
			return err
		}
		if _, keyed, err := oneKeyTx(ctx, tx, []string{own.album, albumKey.String}); err != nil || keyed {
			return err
		}
	}
	if stated.Release == "" {
		tr.MBReleaseGroupID = stated.Group
	}
	tr.MBReleaseID = stated.Release
	return nil
}

// loadBookForEditTx reads a book item's current columns, contributor role-lists,
// genres, and title, rebuilding the full model.Book so an edit can change one field
// and re-upsert with everything else preserved. Genres and contributors come from
// their link tables rather than being re-derived, so an edit that touches neither
// re-applies the same sets it read.
func loadBookForEditTx(ctx context.Context, tx *sql.Tx, itemID int64) (model.Book, itemTitle, error) {
	b := model.Book{ItemID: itemID}
	var seriesID, year, abridged, trackTotal sql.NullInt64
	var mbid sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT subtitle, author, author_sort, narrator, series_id,
		series_seq, year, date, publisher, asin, isbn, edition, abridged, description, genre, mbid, track_total
		FROM book WHERE item_id = ?`, itemID).Scan(
		&b.Subtitle, &b.Author, &b.AuthorSort, &b.Narrator, &seriesID,
		&b.SeriesSeq, &year, &b.Date, &b.Publisher, &b.ASIN, &b.ISBN, &b.Edition, &abridged, &b.Description, &b.Genre, &mbid, &trackTotal)
	if errors.Is(err, sql.ErrNoRows) {
		return b, itemTitle{}, waxerr.New(waxerr.CodeNotFound, "store.EditItemFields", "item has no book row")
	}
	if err != nil {
		return b, itemTitle{}, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}
	b.Year = int(year.Int64)
	b.MBID = mbid.String
	b.TrackTotal = int(trackTotal.Int64)
	if abridged.Valid {
		v := abridged.Int64 != 0
		b.Abridged = &v
	}
	if seriesID.Valid {
		if err := tx.QueryRowContext(ctx, "SELECT name FROM series WHERE id = ?", seriesID.Int64).Scan(&b.Series); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return b, itemTitle{}, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
		}
	}

	if err := loadBookContributorsTx(ctx, tx, itemID, &b); err != nil {
		return b, itemTitle{}, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}
	// The people a display shows are named as it names them, as a track's are (statedList).
	if b.Authors, err = spellCredit(ctx, tx, b.Author, creditState{names: b.Authors}); err == nil {
		b.Narrators, err = spellCredit(ctx, tx, b.Narrator, creditState{names: b.Narrators})
	}
	if err != nil {
		return b, itemTitle{}, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}

	genres, err := currentItemGenresTx(ctx, tx, itemID)
	if err != nil {
		return b, itemTitle{}, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}
	b.Genres = genres

	title, err := readItemTitleTx(ctx, tx, itemID)
	if err != nil {
		return b, itemTitle{}, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}
	return b, title, nil
}

// loadBookContributorsTx fills a book's Authors/Narrators/Translators/Editors lists
// from the item_contributor relation in credited order, draining and closing its
// cursor before returning so the caller can write to the same transaction.
func loadBookContributorsTx(ctx context.Context, tx *sql.Tx, itemID int64, b *model.Book) error {
	rows, err := tx.QueryContext(ctx, `SELECT a.name, ic.role FROM item_contributor ic
		JOIN artist a ON a.id = ic.artist_id WHERE ic.item_id = ? ORDER BY ic.role, ic.position`, itemID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, role string
		if err := rows.Scan(&name, &role); err != nil {
			return err
		}
		switch model.ContributorRole(role) {
		case model.RoleAuthor:
			b.Authors = append(b.Authors, name)
		case model.RoleNarrator:
			b.Narrators = append(b.Narrators, name)
		case model.RoleTranslator:
			b.Translators = append(b.Translators, name)
		case model.RoleEditor:
			b.Editors = append(b.Editors, name)
		}
	}
	return rows.Err()
}

// currentItemGenresTx returns an item's genre display names in id order, draining
// and closing its cursor before returning so the caller can safely write to the same
// single-connection transaction afterward.
func currentItemGenresTx(ctx context.Context, tx *sql.Tx, itemID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT g.name FROM item_genre ig
		JOIN genre g ON g.id = ig.genre_id WHERE ig.item_id = ? ORDER BY g.id`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// upsertEditProvenanceTx writes an edit's provenance row with the caller's attribution,
// the curated value, and the lock the caller asked for, held by whoever lock names.
// LockUnchanged leaves the stored lock and its holder exactly as they stand, which is what
// stops a write that formed no lock intent from rewriting one it never read; a fresh row
// inserts unlocked. The provider is stored NULL when empty so the table stays sparse.
func upsertEditProvenanceTx(ctx context.Context, tx *sql.Tx, itemID int64, field string, attr model.Attribution, value string, lock model.LockWrite, now int64) error {
	on, source, provider := lockColumns(lock, attr)
	_, err := tx.ExecContext(ctx, `INSERT INTO field_provenance(item_id, field, source, value, provider, updated_at, locked, lock_source, lock_provider)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(item_id, field) DO UPDATE SET
			source=excluded.source, value=excluded.value,
			provider=excluded.provider, updated_at=excluded.updated_at`+lockUpsert(lock),
		itemID, field, string(attr.Source), value, nullStr(attr.Provider), now, on, source, provider)
	return err
}

// lockColumns are a row's locked, lock_source and lock_provider as a write made by own sets
// them.
func lockColumns(lock model.LockWrite, own model.Attribution) (locked int, source, provider any) {
	if lock.Change != model.LockOn {
		return 0, nil, nil
	}
	by := lock.Holder(own)
	return 1, string(by.Source), nullStr(by.Provider)
}

// lockUpsert is the part of a provenance upsert that writes the three over a standing row,
// empty for a write that leaves the lock alone.
func lockUpsert(lock model.LockWrite) string {
	if lock.Change == model.LockUnchanged {
		return ""
	}
	return ", locked=excluded.locked, lock_source=excluded.lock_source, lock_provider=excluded.lock_provider"
}

// checkLockWrite refuses a lock instruction outside the closed vocabulary, the way an
// unknown art role is refused, and a holder no lock can name.
func checkLockWrite(lock model.LockWrite, op string) error {
	if !lock.Change.Valid() {
		return waxerr.New(waxerr.CodeInvalid, op, "unknown lock instruction: "+string(lock.Change))
	}
	if lock.By == nil {
		return nil
	}
	_, err := checkLockHolder(*lock.By, op)
	return err
}

// checkLockHolder returns whose lock by names, a person's where it names nobody. Any source
// may hold one, since an edit's lock is its own by default and a cover can come from any.
func checkLockHolder(by model.Attribution, op string) (model.Attribution, error) {
	by = by.OrUser()
	if err := checkAttribution(by, by.Valid, op); err != nil {
		return by, err
	}
	if by.SourceURL != "" {
		return by, waxerr.New(waxerr.CodeInvalid, op, "a lock records no fetch URL: "+by.SourceURL)
	}
	return by, nil
}

// itemIDKindByPIDTx resolves an item pid to its rowid and kind inside a transaction.
func itemIDKindByPIDTx(ctx context.Context, tx *sql.Tx, pid model.PID, op string) (int64, string, error) {
	var id int64
	var kind string
	err := tx.QueryRowContext(ctx, "SELECT id, kind FROM playable_item WHERE pid = ?", string(pid)).Scan(&id, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", waxerr.New(waxerr.CodeNotFound, op, "no such item: "+string(pid))
	}
	if err != nil {
		return 0, "", waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return id, kind, nil
}

// FileSharedOrVirtual reports whether a file backs more than one item, or its edge to
// any item carries a start/end offset window. Either case makes the file's on-disk
// tags unsafe to rewrite for one item, since the tags belong to the whole file and a
// per-item edit would clobber the siblings that share it. The facade checks this
// before a tag write-back. A file with no edges (an orphan) is not shared.
func (s *Store) FileSharedOrVirtual(ctx context.Context, filePID model.PID) (bool, error) {
	const op = "store.FileSharedOrVirtual"
	var shared int
	err := s.rdb().QueryRowContext(ctx,
		"SELECT "+fileSharedOrVirtualExpr+" FROM file f WHERE f.pid = ?", string(filePID)).Scan(&shared)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return shared == 1, nil
}

// fileSharedOrVirtualExpr is FileSharedOrVirtual's test as a predicate over the file
// alias f, for a select that has to apply it per row.
const fileSharedOrVirtualExpr = `((SELECT COUNT(DISTINCT o.item_id) FROM item_file o WHERE o.file_id = f.id) > 1
	OR EXISTS (SELECT 1 FROM item_file o WHERE o.file_id = f.id
	           AND (o.start_frames IS NOT NULL OR o.end_frames IS NOT NULL)))`
