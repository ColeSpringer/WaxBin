package sqlite

import (
	"context"
	"database/sql"
	"errors"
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
	"composer": true, "composer_sort": true, "comment": true, "genre": true, "year": true,
	"track_no": true, "track_total": true, "disc_no": true, "disc_total": true, "bpm": true,
	"isrc": true, "mbid": true, "compilation": true,
}

// bookEditFields are the fields editable on a book item.
var bookEditFields = map[string]bool{
	"title": true, "title_sort": true, "author": true, "author_sort": true, "narrator": true, "series": true,
	"subtitle": true, "genre": true, "year": true,
	"asin": true, "isbn": true, "publisher": true, "edition": true,
	"description": true, "mbid": true,
}

// editEntityFields are the track fields whose edit re-resolves normalized entities
// and their maintained rollups. genre drives item_genre + the genre rollup, so it
// routes through the entity path alongside artist/album_artist/album. A year edit
// re-resolves nothing, since the year keys no entity; it only marks the album, whose
// year follows its members.
var editEntityFields = map[string]bool{
	"artist": true, "album_artist": true, "album": true, "genre": true,
}

// editKeyFields are the track fields that participate in the album-chain identity keys
// (albumChainKeys), so editing any of them can move a member onto another entity chain
// and makes the item a rename pre-pass participant. artist is present because a blank
// album_artist anchors the release group on the first credited artist.
var editKeyFields = map[string]bool{
	"artist": true, "album_artist": true, "album": true,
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
func (s *Store) EditItemField(ctx context.Context, itemPID model.PID, field, value string, attr model.Attribution, lock model.LockChange, force bool) error {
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
// normalized value; a malformed identifier rejects the whole edit.
func normalizeEdits(edits map[string]string, op string) ([]string, map[string]string, error) {
	if len(edits) == 0 {
		return nil, nil, waxerr.New(waxerr.CodeInvalid, op, "no fields to edit")
	}
	fields := make([]string, 0, len(edits))
	for f := range edits {
		if !model.IsMetadataField(f) {
			return nil, nil, waxerr.New(waxerr.CodeInvalid, op, "not an editable metadata field: "+f)
		}
		fields = append(fields, f)
	}
	sort.Strings(fields)
	norm := make(map[string]string, len(edits))
	for _, f := range fields {
		trimmed := strings.TrimSpace(edits[f])
		v, ok := model.NormalizeIdentifierField(f, trimmed)
		if !ok {
			return nil, nil, waxerr.New(waxerr.CodeInvalid, op, "invalid "+f+" value: "+trimmed)
		}
		norm[f] = v
	}
	return fields, norm, nil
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
// The edit is DB-only. On-disk tags are left alone; the facade's opt-in write-back
// handles those. A locked field is refused with CodeLocked unless force is set. A
// field that does not apply to the item's kind, such as artist on a book or author on
// a track, returns CodeInvalid, and an episode returns CodeUnsupported.
//
// Re-resolution can leave an entity with no items behind it. That ghost keeps a zero
// rollup row instead of being deleted here, which db verify reads as clean (its
// rollup query LEFT JOINs from the entity, so every entity has a row). The standing
// orphan-GC pass removes it later, so the edit needs no in-transaction GC.
func (s *Store) EditItemFields(ctx context.Context, itemPID model.PID, edits map[string]string, attr model.Attribution, lock model.LockChange, force bool) error {
	const op = "store.EditItemFields"
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return err
	}
	if err := checkLockChange(lock, op); err != nil {
		return err
	}
	// Validate every field name and normalize every value up front so a bad field
	// or a malformed identifier rejects the whole edit before any write.
	fields, norm, err := normalizeEdits(edits, op)
	if err != nil {
		return err
	}

	return s.writeTx(ctx, func(tx *sql.Tx) error {
		entries, err := collectEditEntriesTx(ctx, tx,
			[]editEntry{{pid: itemPID, fields: fields, norm: norm}}, force, false, op, nil)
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
// since enrichment tracks what it owes the files on its own (enrich_settled_at).
func applyEditEntriesTx(ctx context.Context, tx *sql.Tx, log logger, entries []editEntry, attr model.Attribution, lock model.LockChange, owe bool, op string) ([]model.PID, error) {
	var before []map[string]string
	if owe {
		var err error
		if before, err = entryValuesTx(ctx, tx, entries); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	affected := newAffectedRollups()
	if err := renameEntitiesForEditsTx(ctx, tx, log, entries, nil, mergeByItems, affected, op); err != nil {
		return nil, err
	}
	edited := make([]model.PID, 0, len(entries))
	for i, e := range entries {
		cleared, err := applyItemEditTx(ctx, tx, log, e.pid, e.itemID, e.kind, e.fields, e.norm, attr, lock, op, affected)
		if err != nil {
			return nil, err
		}
		if owe {
			if err := noteOwedEntryTx(ctx, tx, e, before[i], cleared, attr); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		edited = append(edited, e.pid)
	}
	if !affected.empty() {
		if err := maintainRollupsTx(ctx, tx, affected, nowNS()); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return edited, nil
}

// editEntry is one resolved and validated batch-edit target: the item, the sorted
// field names, and the normalized values it will be edited with.
type editEntry struct {
	pid    model.PID
	itemID int64
	kind   string
	fields []string
	norm   map[string]string
	// credits is the credit path's already-cleaned name list, used by the rename
	// pre-pass verbatim. The norm value is the joined display, and no splitter can
	// recover the list from it: "Gaiman & Pratchett" is one author, and "A, B" is two.
	// Nil on the scalar edit path, which splits the value as it always did.
	credits []string
}

// collectEditEntriesTx resolves and validates every edit target in caller order, ahead
// of any apply, so the rename pre-pass can see the whole batch before the first write.
// A locked target is appended to skipped when skipLocked is set, exactly as the apply
// loops used to do in-line; skipped may be nil only when skipLocked is false. The
// first hard error aborts. Hoisting validation ahead of the applies is observably
// identical: everything runs in the one write transaction, and a batch never contains
// the same item twice, so no target is validated against state an earlier apply
// changed.
func collectEditEntriesTx(ctx context.Context, tx *sql.Tx, targets []editEntry, force, skipLocked bool, op string, skipped *[]model.PID) ([]editEntry, error) {
	entries := make([]editEntry, 0, len(targets))
	for _, e := range targets {
		itemID, kind, err := itemIDKindByPIDTx(ctx, tx, e.pid, op)
		if err != nil {
			return nil, err
		}
		if err := validateEditTargetTx(ctx, tx, itemID, kind, e.fields, force, op); err != nil {
			// A locked field is skippable when skipLocked is set; a kind mismatch
			// always aborts the batch (the field set is wrong for that item).
			if skipLocked && waxerr.Is(err, waxerr.CodeLocked) {
				*skipped = append(*skipped, e.pid)
				continue
			}
			return nil, err
		}
		e.itemID, e.kind = itemID, kind
		entries = append(entries, e)
	}
	return entries, nil
}

// validateEditTargetTx checks that every field applies to the item's kind and, unless
// force is set, that no target field is locked. A kind mismatch (album on a book,
// author on a track) or a missing edit path is CodeInvalid/CodeUnsupported; a locked
// field is CodeLocked.
func validateEditTargetTx(ctx context.Context, tx *sql.Tx, itemID int64, kind string, fields []string, force bool, op string) error {
	allowed := editableFieldsForKind(kind)
	if allowed == nil {
		return waxerr.New(waxerr.CodeUnsupported, op, "metadata editing is not supported for a "+kind+" item")
	}
	for _, f := range fields {
		if !allowed[f] {
			return waxerr.New(waxerr.CodeInvalid, op, "field "+f+" is not editable on a "+kind+" item")
		}
	}
	if force {
		return nil
	}
	// One query for the item's locked set, then membership checks, rather than a
	// per-field probe (which is N×F queries across a batch).
	locked, err := lockedFieldSetTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	for _, f := range fields {
		if locked[f] {
			return waxerr.New(waxerr.CodeLocked, op, "field is locked (use force to override): "+f)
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
func applyItemEditTx(ctx context.Context, tx *sql.Tx, log logger, itemPID model.PID, itemID int64, kind string, fields []string, norm map[string]string, attr model.Attribution, lock model.LockChange, op string, affected *affectedRollups) ([]string, error) {
	var cleared []string
	switch kind {
	case string(model.KindTrack):
		c, err := editTrackFieldsTx(ctx, tx, log, itemID, fields, norm, op, affected)
		if err != nil {
			return nil, err
		}
		cleared = c
	case string(model.KindBook):
		if err := editBookFieldsTx(ctx, tx, itemID, fields, norm, op, affected); err != nil {
			return nil, err
		}
	case string(model.KindEpisode):
		if err := editEpisodeFieldsTx(ctx, tx, itemID, fields, norm, op); err != nil {
			return nil, err
		}
	}

	// Record a provenance row for every edited field with the caller's attribution and
	// the curated value. A user or organize edit names no provider; an enrichment one
	// names the service that supplied the value. This runs in the same transaction as
	// the column writes, so the whole edit commits or rolls back together.
	now := nowNS()
	for _, f := range fields {
		if err := upsertEditProvenanceTx(ctx, tx, itemID, f, attr, norm[f], lock, now); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := supersedeTwinTx(ctx, tx, itemID, f, lock, affected); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	// A total the edit cleared beside a number is recorded as the edit's, but never
	// locked by it: the next edit sets that total without force, and a locked number
	// keeps it clear on a rescan by the same rule (overlayStoredTrackTx).
	for _, f := range cleared {
		if err := upsertEditProvenanceTx(ctx, tx, itemID, f, attr, "", model.LockUnchanged, now); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return cleared, appendChange(ctx, tx, "item", itemPID, model.OpUpdate)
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
// field whose stored value moved from before, and each total the apply cleared.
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
	return noteOwedItemTx(ctx, tx, e.itemID, e.kind, changed, attr)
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
// CodeLocked unless force is set; with skipLocked the locked item is skipped (and
// reported) instead of failing the batch. The touched entities' rollups are
// recomputed once over the union of every edited item. Duplicate pids are collapsed.
func (s *Store) EditManyFields(ctx context.Context, itemPIDs []model.PID, edits map[string]string, attr model.Attribution, lock model.LockChange, force, skipLocked bool) (model.BatchEditResult, error) {
	const op = "store.EditManyFields"
	var res model.BatchEditResult
	if len(itemPIDs) == 0 {
		return res, waxerr.New(waxerr.CodeInvalid, op, "no items to edit")
	}
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return res, err
	}
	if err := checkLockChange(lock, op); err != nil {
		return res, err
	}
	fields, norm, err := normalizeEdits(edits, op)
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
			targets = append(targets, editEntry{pid: pid, fields: fields, norm: norm})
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
// CodeLocked unless force is set; with skipLocked the locked item is skipped and
// reported instead. A duplicate pid is CodeInvalid, since two maps for one item
// are a caller bug rather than something to merge.
func (s *Store) EditItemsFields(ctx context.Context, edits []model.ItemFieldEdit, attr model.Attribution, lock model.LockChange, force, skipLocked bool) (model.BatchEditResult, error) {
	const op = "store.EditItemsFields"
	var res model.BatchEditResult
	if len(edits) == 0 {
		return res, waxerr.New(waxerr.CodeInvalid, op, "no items to edit")
	}
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return res, err
	}
	if err := checkLockChange(lock, op); err != nil {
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
		fields, norm, err := normalizeEdits(e.Fields, op)
		if err != nil {
			return res, err
		}
		targets = append(targets, editEntry{pid: e.ItemPID, fields: fields, norm: norm})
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
		return nil
	})
	if err != nil {
		return model.BatchEditResult{}, err
	}
	return res, nil
}

// editTrackFieldsTx applies the edits to a track item. It mutates the loaded track,
// updates the title on playable_item, and when an entity field changed re-resolves
// the entities and their rollups and rebuilds the FTS row. It returns the totals it
// cleared beside a renumbering (clearStaleTotalsTx).
func editTrackFieldsTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, fields []string, edits map[string]string, op string, affected *affectedRollups) ([]string, error) {
	tr, title, filePath, err := loadTrackForEditTx(ctx, tx, itemID)
	if err != nil {
		return nil, err
	}
	origComposerSort, origAlbumSort := tr.ComposerSort, tr.AlbumSort

	var touchTitle, touchTrack, touchEntities, relink, editedComposer, editedComposerSort, editedYear bool
	var editedAlbum, editedAlbumSort bool
	newTitle := title
	for _, f := range fields {
		if f == "title" || f == "title_sort" {
			newTitle = applyTitleEdit(newTitle, f, edits[f])
			touchTitle = true
			continue
		}
		if err := applyTrackEdit(&tr, f, edits[f], op); err != nil {
			return nil, err
		}
		touchTrack = true
		editedComposer = editedComposer || f == "composer"
		editedComposerSort = editedComposerSort || f == "composer_sort"
		editedAlbum = editedAlbum || f == "album"
		editedAlbumSort = editedAlbumSort || f == "album_sort"
		editedYear = editedYear || f == "year"
		if editEntityFields[f] {
			touchEntities = true
			// A genre moves the item between genres alone: no artist, album or release
			// group counts it, and none takes a spelling from it.
			relink = relink || f != "genre"
		}
	}

	// A composer, album or title edit drops the spelling beside it, but a locked spelling
	// the edit did not name is curated state it must not clobber. The lock validation
	// above checks only the target fields, so probe the side-cleared one here and restore
	// it. An explicitly edited spelling passed that validation (or was forced), so the
	// edit wins.
	for _, side := range []struct {
		edited, named bool
		field         string
		restore       func()
	}{
		{editedComposer, editedComposerSort, "composer_sort", func() { tr.ComposerSort = origComposerSort }},
		{editedAlbum, editedAlbumSort, "album_sort", func() { tr.AlbumSort = origAlbumSort }},
		{newTitle.title != title.title, slices.Contains(fields, "title_sort"), "title_sort", func() { newTitle.sort = title.sort }},
	} {
		if !side.edited || side.named {
			continue
		}
		locked, err := fieldLockedTx(ctx, tx, itemID, side.field)
		if err != nil {
			return nil, err
		}
		if locked {
			side.restore()
		}
	}
	cleared, err := clearStaleTotalsTx(ctx, tx, itemID, &tr, edits)
	if err != nil {
		return nil, err
	}

	// Title first, so the FTS rebuild below (which reads the item's title from
	// playable_item) picks up the new value.
	if touchTitle {
		if err := writeItemTitleTx(ctx, tx, itemID, newTitle); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if touchTrack {
		if err := upsertTrack(ctx, tx, itemID, tr); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := setReleaseYearTx(ctx, tx, itemID, tr.Year); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	// The album's year follows its members' years, and the album and its release group
	// take their spellings from what members state.
	if editedYear || editedAlbumSort {
		if err := affected.collectAlbumOf(ctx, tx, itemID, editedAlbumSort); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}

	switch {
	case touchEntities && !relink:
		if err := affected.collectGenres(ctx, tx, itemID); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := syncItemGenres(ctx, tx, itemID, tr.Genres, tr.Genre); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := syncSearchFTS(ctx, tx, itemID, tr); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := affected.collectGenres(ctx, tx, itemID); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	case touchEntities:
		// Collect the entities the item belongs to now, re-resolve its FKs and genres
		// from the mutated track (this also rebuilds FTS), and collect the entities it
		// belongs to after into the caller-supplied set. The caller finalizes the rollups
		// so a batch unions every item's touched entities and recomputes once.
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// No prior path and no file id: an edit moves no file, so the folder the album
		// key names is the one the item still sits in.
		if err := resolveAndLinkEntities(ctx, tx, log, itemID, tr, filePath, "", 0, affected); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	case touchTitle || editedComposer:
		// The title and the composer feed the search row too, and the entity branch
		// above is what rebuilds it otherwise.
		if err := syncSearchFTS(ctx, tx, itemID, tr); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return cleared, nil
}

// editBookFieldsTx applies the edits to a book item. It mutates the loaded book,
// updates the title on playable_item, and re-upserts the book, which re-resolves the
// contributor artists and series, rebuilds the item genres and FTS row, and refreshes
// the touched entities' rollups. Reusing upsertBook, the scanner's own book writer,
// means a user edit resolves identity the same way a scan does.
func editBookFieldsTx(ctx context.Context, tx *sql.Tx, itemID int64, fields []string, edits map[string]string, op string, affected *affectedRollups) error {
	b, title, err := loadBookForEditTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	origAuthorSort := b.AuthorSort

	var touchTitle, touchBook, editedAuthor, editedAuthorSort bool
	newTitle := title
	for _, f := range fields {
		if f == "title" || f == "title_sort" {
			newTitle = applyTitleEdit(newTitle, f, edits[f])
			touchTitle = true
			continue
		}
		if err := applyBookEdit(&b, f, edits[f], op); err != nil {
			return err
		}
		touchBook = true
		editedAuthor = editedAuthor || f == "author"
		editedAuthorSort = editedAuthorSort || f == "author_sort"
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
			return err
		}
		if locked {
			b.AuthorSort = origAuthorSort
		}
	}
	if newTitle.title != title.title && !slices.Contains(fields, "title_sort") {
		locked, err := fieldLockedTx(ctx, tx, itemID, "title_sort")
		if err != nil {
			return err
		}
		if locked {
			newTitle.sort = title.sort
		}
	}

	if touchTitle {
		if err := writeItemTitleTx(ctx, tx, itemID, newTitle); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}

	switch {
	case touchBook:
		// upsertBook re-resolves the series and contributors, adding the touched artists
		// to the caller-supplied affected set, then rewrites the book row, syncs item
		// genres, and rebuilds the book FTS row from the title updated above. Collecting
		// genres before and after keeps the genre rollup current; the caller finalizes.
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := upsertBook(ctx, tx, itemID, b, affected); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := setReleaseYearTx(ctx, tx, itemID, b.Year); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	case touchTitle:
		// The book row is not rewritten, so the row indexes the author it stores.
		if err := syncBookSearchFTS(ctx, tx, itemID, b, b.Author); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return nil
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
		// release-group anchor falls back to the raw string rather than the split
		// primary, so a credit edit cannot move a grouping key the same value in a
		// tag would not move. A new name drops the sort spelling of the one it replaced.
		if value != tr.Artist {
			tr.ArtistSort = ""
		}
		tr.Artist = value
		tr.Artists = nil
	case "album_artist":
		// A new album artist drops the spelling of the one it replaced, as the artist does.
		if value != tr.AlbumArtist {
			tr.AlbumArtistSort = ""
		}
		tr.AlbumArtist = value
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
	case "year":
		n, err := parseIntField(value, "year", op)
		if err != nil {
			return err
		}
		tr.Year = n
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
		// stand as they are rather than becoming one artist named after the line;
		// changing the people goes through the credit surface. A new author drops the
		// sort spelling of the name it replaced, so the key follows the new author. When
		// author_sort is locked and not itself edited, editBookFieldsTx restores the
		// locked spelling after the apply loop.
		names, display := identity.CreditDisplay(value)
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
		names, display := identity.CreditDisplay(value)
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
		n, err := parseIntField(value, "year", op)
		if err != nil {
			return err
		}
		b.Year = n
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
// file path anchors the folder-keyed AlbumKey, which keeps the album identity stable
// across re-resolution. The path is nil when the item has no primary file.
func loadTrackForEditTx(ctx context.Context, tx *sql.Tx, itemID int64) (model.Track, itemTitle, []byte, error) {
	tr, err := readTrackColumnsTx(ctx, tx, itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return tr, itemTitle{}, nil, waxerr.New(waxerr.CodeNotFound, "store.EditItemFields", "item has no track row")
	}
	if err != nil {
		return tr, itemTitle{}, nil, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}

	genres, err := currentItemGenresTx(ctx, tx, itemID)
	if err != nil {
		return tr, itemTitle{}, nil, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}
	tr.Genres = genres

	// The credited artists in credited order, exactly as Genres comes from item_genre.
	// The scan-lock overlay carries this list, so it cannot be left to a re-derive.
	artists, err := contributorNamesForRoleTx(ctx, tx, itemID, model.RoleArtist)
	if err != nil {
		return tr, itemTitle{}, nil, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}
	tr.Artists = artists

	// When the list folds to what splitting the credit yields, it was derived from
	// the credit rather than stated or curated, so re-resolution must re-split it the
	// way the scan did: the release-group anchor then falls back to the raw credit
	// string instead of the split primary, and an unrelated edit (or the scan-lock
	// overlay on a forced rescan) cannot move the grouping key. A differing list is a
	// curated credit or a file-stated multi-value one and is kept. The compare folds
	// each name through MatchKey because the list holds entity display names, and
	// resolution keeps the first-seen casing: a credit "alpha feat. beta" whose names
	// resolved onto an existing "Alpha" would never compare equal as spellings. A
	// merge that renamed an entity away from the credit's name still reads as
	// stated (the fold differs), which re-anchors that member on the merged name;
	// the merge doc already owns that a heuristic merge can be re-derived over.
	if artistListDerived(tr.Artists, identity.SplitPerformerCredit(tr.Artist)) {
		tr.Artists = nil
	}

	// The primary file's path anchors the folder-keyed album identity. A missing primary
	// (an archived item) is fine here. Re-resolution then keys the album by folder ".",
	// the same as a fully rootless scan would. It is read before the id adoption below,
	// which needs it to work out which key this member computes on its own.
	var path []byte
	err = tx.QueryRowContext(ctx, `SELECT f.path FROM item_file itf JOIN file f ON f.id = itf.file_id
		WHERE itf.item_id = ? AND itf.role = 'primary'`, itemID).Scan(&path)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return tr, itemTitle{}, nil, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}

	if err := adoptEntityKeyMBIDs(ctx, tx, itemID, path, &tr); err != nil {
		return tr, itemTitle{}, nil, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}

	title, err := readItemTitleTx(ctx, tx, itemID)
	if err != nil {
		return tr, itemTitle{}, nil, waxerr.Wrap(waxerr.CodeIO, "store.EditItemFields", err)
	}
	return tr, title, path, nil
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

// readTrackColumnsTx reads a track row's denormalized columns, the values upsertTrack
// writes. A missing row is sql.ErrNoRows.
func readTrackColumnsTx(ctx context.Context, q queryer, itemID int64) (model.Track, error) {
	tr := model.Track{ItemID: itemID}
	var trackNo, trackTotal, discNo, discTotal, year, bpm sql.NullInt64
	var compilation int
	var mbid sql.NullString
	err := q.QueryRowContext(ctx, `SELECT artist, artist_sort, album, album_sort, album_artist, album_artist_sort,
		composer, composer_sort, comment, track_no, track_total, disc_no, disc_total, year, bpm, genre, compilation,
		isrc, mbid
		FROM track WHERE item_id = ?`, itemID).Scan(
		&tr.Artist, &tr.ArtistSort, &tr.Album, &tr.AlbumSort, &tr.AlbumArtist, &tr.AlbumArtistSort,
		&tr.Composer, &tr.ComposerSort, &tr.Comment, &trackNo, &trackTotal, &discNo, &discTotal, &year, &bpm,
		&tr.Genre, &compilation, &tr.ISRC, &mbid)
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

// artistListDerived reports whether a contributor list is the split of the credit,
// folded element-wise through MatchKey since the list carries entity display names.
func artistListDerived(names, split []string) bool { return foldedNamesEqual(names, split) }

// foldedNamesEqual reports whether two name lists match element-wise through MatchKey.
func foldedNamesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if identity.MatchKey(a[i]) != identity.MatchKey(b[i]) {
			return false
		}
	}
	return true
}

// adoptEntityKeyMBIDs carries the release ids an item's current album and release_group
// rows are keyed on into the loaded track, so re-resolution computes the keys those rows
// actually own and an MBID-identified album is never re-keyed heuristically. Keys store
// the id lowercase and the identity functions lowercase again, so the round trip is
// stable. An item with no album is a no-op.
//
// It reads the match_key prefix first, and the mbid column only as a fallback, for a
// member whose own computed key would not find the album it is on. The column alone is
// not enough evidence: enrichment fills it on heuristically keyed rows too, and lending
// it to every member would make the whole album compute an mbid: key, which the chain
// rename would then write onto the row, and the album's untagged members would miss it
// forever. Lending it only where the heuristic key misses is exactly the population
// resolve-time adoption creates, a member joined to a heuristically keyed album by the id
// in its own file. Without the fallback that member drops its ids on any entity-touching
// edit and forks onto an album of its own until something re-resolves it.
//
// Taking one member out of an identified album is therefore a gesture of its own rather
// than something an edit can express: DetachItemFromMBIDAlbum (detach.go) re-resolves the
// member with both ids emptied.
func adoptEntityKeyMBIDs(ctx context.Context, tx *sql.Tx, itemID int64, path []byte, tr *model.Track) error {
	var albumKey, rgKey, albumMBID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT al.match_key, rg.match_key, al.mbid FROM track t
		LEFT JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?`, itemID).Scan(&albumKey, &rgKey, &albumMBID)
	if err != nil {
		return err
	}
	if id, ok := strings.CutPrefix(rgKey.String, "mbid:"); ok {
		tr.MBReleaseGroupID = id
	}
	if id, ok := strings.CutPrefix(albumKey.String, "mbid:"); ok {
		tr.MBReleaseID = id
		return nil
	}
	if albumKey.String == "" || albumMBID.String == "" {
		return nil
	}
	_, _, own, err := albumChainKeys(ctx, tx, *tr, path)
	if err != nil {
		return err
	}
	if own != albumKey.String {
		tr.MBReleaseID = albumMBID.String
	}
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
		series_seq, year, publisher, asin, isbn, edition, abridged, description, genre, mbid, track_total
		FROM book WHERE item_id = ?`, itemID).Scan(
		&b.Subtitle, &b.Author, &b.AuthorSort, &b.Narrator, &seriesID,
		&b.SeriesSeq, &year, &b.Publisher, &b.ASIN, &b.ISBN, &b.Edition, &abridged, &b.Description, &b.Genre, &mbid, &trackTotal)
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
// the curated value, and the lock the caller asked for. LockUnchanged leaves the stored
// lock exactly as it stands, which is what stops a write that formed no lock intent from
// rewriting one it never read; a fresh row inserts unlocked. The provider is stored NULL
// when empty so the table stays sparse.
func upsertEditProvenanceTx(ctx context.Context, tx *sql.Tx, itemID int64, field string, attr model.Attribution, value string, lock model.LockChange, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO field_provenance(item_id, field, source, locked, value, provider, updated_at)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(item_id, field) DO UPDATE SET
			source=excluded.source,
			locked=CASE WHEN ? THEN excluded.locked ELSE locked END,
			value=excluded.value,
			provider=excluded.provider, updated_at=excluded.updated_at`,
		itemID, field, string(attr.Source), boolInt(lock == model.LockOn), value, nullStr(attr.Provider), now,
		boolInt(lock != model.LockUnchanged))
	return err
}

// checkLockChange refuses a lock instruction outside the closed vocabulary, the way an
// unknown art role is refused.
func checkLockChange(lock model.LockChange, op string) error {
	if !lock.Valid() {
		return waxerr.New(waxerr.CodeInvalid, op, "unknown lock instruction: "+string(lock))
	}
	return nil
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
