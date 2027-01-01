package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// provKey names one provenance row, an item's field_provenance or an entity's
// entity_curation one, for a write to its lock alone.
type provKey struct {
	table, cols string
	vals        []any
}

func itemFieldKey(itemID int64, field string) provKey {
	return provKey{"field_provenance", "item_id, field", []any{itemID, field}}
}

func entityFieldKey(entityType string, entityID int64, field string) provKey {
	return provKey{"entity_curation", "entity_type, entity_id, field", []any{entityType, entityID, field}}
}

// lockTx locks the row as by's and reports whether that changed it, which it does not where by
// holds the lock already. A row that was not there names source; one that was keeps what it says
// of its value, updated_at included, which is when the value was given (the tag writes go by it).
func (k provKey) lockTx(ctx context.Context, tx *sql.Tx, source model.ProvenanceSource, by model.Attribution, now int64) (bool, error) {
	args := append(slices.Clone(k.vals), string(source), now, string(by.Source), nullStr(by.Provider))
	return changedTx(ctx, tx, "INSERT INTO "+k.table+"("+k.cols+`, source, updated_at, locked, lock_source, lock_provider)
		VALUES (`+strings.Repeat("?,", len(k.vals))+`?,?,1,?,?) ON CONFLICT(`+k.cols+`) DO UPDATE SET
			locked = 1, lock_source = excluded.lock_source, lock_provider = excluded.lock_provider
		WHERE locked = 0 OR lock_source IS NOT excluded.lock_source OR lock_provider IS NOT excluded.lock_provider`, args...)
}

// unlockTx clears the row's lock and reports whether it had one.
func (k provKey) unlockTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	return changedTx(ctx, tx, "UPDATE "+k.table+" SET locked = 0, lock_source = NULL, lock_provider = NULL WHERE locked = 1 AND ("+
		k.cols+") = ("+strings.TrimSuffix(strings.Repeat("?,", len(k.vals)), ",")+")", k.vals...)
}

// changedTx runs a write and reports whether it touched a row.
func changedTx(ctx context.Context, tx *sql.Tx, q string, args ...any) (bool, error) {
	r, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

// LockFields marks an item's fields as protected from enrichment and organize writes, as by's
// (a person's where by names nobody), in one transaction: a field that is not the item's
// refuses them all (CodeInvalid). The row's own source and value stay as they are. The last to
// lock a field is the one recorded, on whichever of its two spellings is locked (lockSpellings),
// and a call that changes nothing announces nothing. A date is locked itself beside a locked year,
// which holds no day.
func (s *Store) LockFields(ctx context.Context, itemPID model.PID, by model.Attribution, fields ...string) error {
	const op = "store.LockFields"
	by, err := checkLockHolder(by, op)
	if err != nil {
		return err
	}
	return s.changeFieldLocks(ctx, itemPID, fields, true, op, func(tx *sql.Tx, itemID int64, kind, field string, now int64) (bool, error) {
		spellings := lockSpellings(field)
		on, err := queryColumnTx[string](ctx, tx, "SELECT field FROM field_provenance WHERE item_id = ? AND locked = 1 AND field IN "+
			placeholders(len(spellings)), append([]any{itemID}, anySlice(spellings)...)...)
		if err != nil {
			return false, err
		}
		if len(on) == 0 || field == "date" && !slices.Contains(on, field) {
			on = append(on, field)
		}
		changed := false
		for _, f := range on {
			c, err := itemFieldKey(itemID, f).lockTx(ctx, tx, model.SourceTag, by, now)
			if err != nil {
				return false, err
			}
			changed = changed || c
		}
		if changed && kind == string(model.KindTrack) {
			return true, lockSpokeTx(ctx, tx, itemID, field, true)
		}
		return changed, nil
	})
}

// UnlockFields clears the locks on an item's fields in one transaction, on both spellings of a
// field that has two. A row that was only there to carry the lock goes (dropUnlockedRowTx), and
// a field left empty is looked up again by the next pass (emptyUnlockedItemTx).
func (s *Store) UnlockFields(ctx context.Context, itemPID model.PID, fields ...string) error {
	return s.changeFieldLocks(ctx, itemPID, fields, false, "store.UnlockFields", func(tx *sql.Tx, itemID int64, kind, field string, now int64) (bool, error) {
		changed := false
		for _, f := range lockSpellings(field) {
			c, err := itemFieldKey(itemID, f).unlockTx(ctx, tx)
			if err != nil {
				return false, err
			}
			if c {
				if err := dropUnlockedRowTx(ctx, tx, itemID, f); err != nil {
					return false, err
				}
			}
			changed = changed || c
		}
		if !changed {
			return false, nil
		}
		if kind == string(model.KindTrack) {
			if err := lockSpokeTx(ctx, tx, itemID, field, false); err != nil {
				return false, err
			}
		}
		return true, emptyUnlockedItemTx(ctx, tx, itemID, kind, field)
	})
}

// emptyUnlockedItemTx is emptyUnlockedTx for an item's field: the markers of the lookups that fill
// it say they were answered while the lock refused the answer.
func emptyUnlockedItemTx(ctx context.Context, tx *sql.Tx, itemID int64, kind, field string) error {
	col := trackColumnOf(field)
	if col == "date" {
		col = "year" // what the lookups fill
	}
	table, of := map[string]string{string(model.KindTrack): "track", string(model.KindBook): "book"}[kind], ""
	var markers []string
	switch {
	case field == "lyrics":
		table, col, markers = "lyrics", "1", []string{enrichEntityLyrics}
	case kind == string(model.KindTrack) && col == "genre":
		markers, of = []string{model.EnrichReleaseGroupType}, "SELECT al.release_group_id FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?1"
	case kind == string(model.KindTrack) && col == "year":
		markers, of = []string{enrichEntityAlbumFields}, "SELECT album_id FROM track WHERE item_id = ?1"
	case kind == string(model.KindBook) && slices.Contains([]string{"asin", "isbn", "publisher"}, col):
		markers = []string{enrichEntityFields, model.EnrichBookType}
	case model.EnrichFillFields(model.Kind(kind))[col]:
		markers = []string{enrichEntityFields}
	default:
		return nil
	}
	if of == "" {
		of = "SELECT ?1"
	}
	for _, m := range markers {
		if _, err := tx.ExecContext(ctx, "DELETE FROM entity_enrichment WHERE entity_type = ?2 AND entity_id = ("+of+
			") AND NOT EXISTS (SELECT 1 FROM "+table+" WHERE item_id = ?1 AND COALESCE("+col+", '') NOT IN ('', 0))", itemID, m); err != nil {
			return err
		}
	}
	return nil
}

// changeFieldLocks runs change over each of an item's fields in one transaction and announces
// the item once if any of them moved.
func (s *Store) changeFieldLocks(ctx context.Context, itemPID model.PID, fields []string, locking bool, op string,
	change func(tx *sql.Tx, itemID int64, kind, field string, now int64) (bool, error)) error {
	for _, f := range fields {
		if !model.IsCuratableField(f) {
			return waxerr.New(waxerr.CodeInvalid, op, "not a lockable metadata field: "+f)
		}
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := itemIDKindByPIDTx(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		now, changed := nowNS(), false
		for _, f := range fields {
			// Which fields are lockable depends on the kind. MetadataFields is the union of
			// the track and book vocabularies, and credit.<role> is kind-specific too, so a
			// field of the other kind would leave an inert junk row.
			if !curatableFieldForKind(kind, f) {
				return waxerr.New(waxerr.CodeInvalid, op, "field "+f+" is not valid for a "+kind+" item")
			}
			// A cue track is a window of its rip file, whose kind the whole file decides.
			if f == model.KindLockField && locking {
				windowed, err := windowedTx(ctx, tx, itemID)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if windowed {
					return waxerr.New(waxerr.CodeInvalid, op, "a cue track's kind follows its rip file and cannot be locked")
				}
			}
			c, err := change(tx, itemID, kind, f, now)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			changed = changed || c
		}
		if !changed {
			return nil
		}
		return appendChange(ctx, tx, "item", itemPID, model.OpUpdate)
	})
}

// dropUnlockedRowTx keeps the table sparse after an unlock: it drops a row that now
// carries neither a lock nor a non-tag provenance nor a curated value. An art row goes
// whatever source it carries, because art keeps no value here in any role (the bytes and
// their real attribution live in art_map) and this command has no artifact to attribute,
// so it guesses "tag" where a curation set records what it was told. Without the
// exception an `art lock` followed by `unlock <pid> art` would strand an inert row
// claiming a cover that does not exist, and the same for a role slot after `unlock <pid>
// art.back`. A kind row goes the same way: it records no value, and once unlocked the
// next scan derives the kind again, so a row naming who chose it would report a choice
// that no longer holds. The exception stops there: chapters, lyrics and acquisition
// record a real user attribution with no overlay to re-report it, so dropping their row
// would destroy the only record that the artifact was curated.
func dropUnlockedRowTx(ctx context.Context, tx *sql.Tx, itemID int64, field string) error {
	const sparse = `DELETE FROM field_provenance
		WHERE item_id=? AND field=? AND locked=0 AND (value IS NULL OR value='')`
	q, args := sparse+" AND source=?", []any{itemID, field, string(model.SourceTag)}
	_, isRole := model.CutArtRolePrefix(field)
	if field == "art" || isRole || field == model.KindLockField {
		q, args = sparse, []any{itemID, field}
	}
	_, err := tx.ExecContext(ctx, q, args...)
	return err
}

// checkFieldAttribution is the single gate every scalar curation write runs its
// caller's attribution through. It applies the one rule governing the source (a write
// that names no origin is a user edit, one that names an origin is honoured, one that
// names an impossible origin is refused) and returns the attribution to store.
//
// A non-empty SourceURL is refused rather than dropped, the way setEntityArtRoleTx
// refuses an unstamped image. Neither field_provenance nor entity_curation has a column
// for one, and a URL attributes a fetched artifact rather than a value copied into a
// tag, so there is nowhere honest to put it.
func checkFieldAttribution(attr model.Attribution, op string) (model.Attribution, error) {
	attr = attr.OrUser()
	if err := checkAttribution(attr, attr.ValidForField, op); err != nil {
		return attr, err
	}
	if attr.SourceURL != "" {
		return attr, waxerr.New(waxerr.CodeInvalid, op,
			"a scalar field records no fetch URL: "+attr.SourceURL)
	}
	return attr, nil
}

// checkAttribution refuses an attribution the surface ok guards cannot hold, naming the
// field that is actually wrong. The pairing failures are reported as pairing failures:
// a caller whose provider is missing is not told its source is bad, which is the one
// thing about the write that was right.
func checkAttribution(attr model.Attribution, ok func() bool, op string) error {
	if ok() {
		return nil
	}
	switch {
	case attr.Source == model.SourceEnrichment && attr.Provider == "":
		return waxerr.New(waxerr.CodeInvalid, op,
			"an enrichment source must name the provider that supplied it")
	case attr.Provider != "" && attr.Source.Valid():
		return waxerr.New(waxerr.CodeInvalid, op,
			"only an enrichment source names a provider, not "+string(attr.Source))
	default:
		return waxerr.New(waxerr.CodeInvalid, op, "invalid provenance source: "+string(attr.Source))
	}
}

// SetFieldProvenance records that a field was set by a non-tag source, storing the
// curated value and preserving any lock. Enrichment and edit paths should use this
// method. It does not clobber a locked field unless force is set, such as a user edit
// overriding that user's own lock.
//
// The row is re-attributed whole: the caller's source and provider replace whatever was
// there, so a provider left over from a previous source does not survive a write that
// names a different one. Only the lock is preserved.
func (s *Store) SetFieldProvenance(ctx context.Context, itemPID model.PID, field string, attr model.Attribution, value string, force bool) error {
	const op = "store.SetFieldProvenance"
	if !model.IsMetadataField(field) {
		return waxerr.New(waxerr.CodeInvalid, op, "not a metadata field: "+field)
	}
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return err
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, err := itemIDByPID(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		if !force {
			locked, err := fieldLockedTx(ctx, tx, itemID, field)
			if err != nil {
				return err
			}
			if locked {
				return waxerr.New(waxerr.CodeConflict, op, "field is locked: "+field)
			}
		}
		// The shared upsert with no lock instruction, which is what preserves the stored
		// lock, and what carries the provider a bespoke statement here used to drop.
		if err := upsertEditProvenanceTx(ctx, tx, itemID, field, attr, value, model.LockUnchanged.By(nil), nowNS()); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "item", itemPID, model.OpUpdate)
	})
}

// FieldProvenance returns an item's provenance rows (only the non-default fields
// are present), with the item's own front cover reported as an "art" row. An item with
// no curated/locked fields and no cover returns an empty slice; a nonexistent item
// returns CodeNotFound (distinguished from "all tag-sourced", so a bad pid is reported
// rather than rendered as a clean tag-only item).
//
// The "art" and "lyrics" rows are overlays, never replacements. A field_provenance row
// for either can exist with no artifact attached at all, which is what locking one to
// stop the scanner filling it looks like, so that row survives on its own; when the
// item does carry the artifact, its own source, provider, URL and timestamp are laid
// over the row, and when there is no row at all one is inserted in sort position. The
// overlay is what makes them truthful when the artifact is present, because a lock row
// only ever carries what its own write knew: a curation set records the attribution it
// was given, while LockFields has only "tag" to say. Whose lock it is stays the row's own.
// Enrichment writes no provenance row for lyrics at all.
//
// Only the item's own cover appears; art inherited from an album or artist is not the
// item's field, matching has_art's semantics. Value stays empty on both overlaid rows,
// since the value is bytes.
func (s *Store) FieldProvenance(ctx context.Context, itemPID model.PID) ([]model.FieldProvenance, error) {
	const op = "store.FieldProvenance"
	itemID, err := itemIDByPIDRead(ctx, s.rdb(), itemPID, op)
	if err != nil {
		return nil, err
	}
	rows, err := s.rdb().QueryContext(ctx, `SELECT fp.field, fp.source, fp.locked, COALESCE(fp.lock_source,''),
		COALESCE(fp.lock_provider,''), COALESCE(fp.value,''), COALESCE(fp.provider,''), fp.updated_at
		FROM field_provenance fp WHERE fp.item_id = ? ORDER BY fp.field`, itemID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.FieldProvenance
	for rows.Next() {
		fp := model.FieldProvenance{ItemPID: itemPID}
		if err := rows.Scan(&fp.Field, &fp.Source, &fp.Locked, &fp.LockSource, &fp.LockProvider, &fp.Value, &fp.Provider, &fp.UpdatedAt); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, fp)
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// The item's own cover sits under the kind-switched art slot the query fields use:
	// a track's and a book's under 'track', an episode's under 'episode'.
	out, err = s.overlayArtifact(ctx, itemPID, itemID, out, "art",
		`SELECT am.source, am.provider, am.source_url, am.updated_at
		 FROM art_map am JOIN playable_item pi ON pi.id = am.entity_id
		 WHERE pi.id = ? AND am.entity_type = `+itemArtSlotExpr+` AND am.role = 'front'`)
	if err != nil {
		return nil, err
	}
	return s.overlayArtifact(ctx, itemPID, itemID, out, "lyrics",
		"SELECT source, provider, '', updated_at FROM lyrics WHERE item_id = ?")
}

// overlayArtifact folds one structured artifact's own attribution into an item's
// provenance rows: it rewrites that field's row or inserts one in sort position, and
// leaves the rows alone when the item carries no such artifact. q selects the
// artifact's source, provider, url, and timestamp for one item id. rows is ordered by
// field, which the insert preserves.
func (s *Store) overlayArtifact(ctx context.Context, itemPID model.PID, itemID int64, rows []model.FieldProvenance, field, q string) ([]model.FieldProvenance, error) {
	const op = "store.FieldProvenance"
	var source string
	fp := model.FieldProvenance{ItemPID: itemPID, Field: field}
	err := s.rdb().QueryRowContext(ctx, q, itemID).Scan(&source, &fp.Provider, &fp.SourceURL, &fp.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return rows, nil
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	fp.Source = model.ProvenanceSource(source)
	at, found := slices.BinarySearchFunc(rows, field,
		func(r model.FieldProvenance, f string) int { return strings.Compare(r.Field, f) })
	if found {
		fp.Locked, fp.LockSource, fp.LockProvider = rows[at].Locked, rows[at].LockSource, rows[at].LockProvider
		rows[at] = fp
		return rows, nil
	}
	return slices.Insert(rows, at, fp), nil
}

// LockedFields returns the set of an item's locked fields in one query, so a writer
// checking several fields (organize tag write-back) does not issue one SELECT per
// field. A credit and the field it fills are both in it when either is locked. An item
// with no locks returns an empty (non-nil) map.
func (s *Store) LockedFields(ctx context.Context, itemPID model.PID) (map[string]bool, error) {
	rows, err := s.rdb().QueryContext(ctx, `SELECT fp.field
		FROM field_provenance fp JOIN playable_item pi ON pi.id = fp.item_id
		WHERE pi.pid = ? AND fp.locked = 1`, string(itemPID))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.LockedFields", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, "store.LockedFields", err)
		}
		out[field] = true
	}
	withTwinLocks(out)
	return out, rows.Err()
}

// IsFieldLocked reports whether an item field is locked, through its own row or its
// twin's (lockSpellings). It is the guard a writer (organize tag write-back,
// enrichment) calls before overwriting a field, so curated data survives. A missing
// row means unlocked.
func (s *Store) IsFieldLocked(ctx context.Context, itemPID model.PID, field string) (bool, error) {
	spellings := lockSpellings(field)
	var locked bool
	err := s.rdb().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1
		FROM field_provenance fp JOIN playable_item pi ON pi.id = fp.item_id
		WHERE pi.pid = ? AND fp.locked = 1 AND fp.field IN `+placeholders(len(spellings))+`)`,
		append([]any{string(itemPID)}, anySlice(spellings)...)...).Scan(&locked)
	if err != nil {
		return false, waxerr.Wrap(waxerr.CodeIO, "store.IsFieldLocked", err)
	}
	return locked, nil
}

// fieldLockedTx reports whether an item field is locked in field_provenance, through
// its own row or its twin's. It takes a queryer for the same reason
// entityFieldLockedTx does.
func fieldLockedTx(ctx context.Context, q queryer, itemID int64, field string) (bool, error) {
	spellings := lockSpellings(field)
	var locked bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM field_provenance WHERE item_id = ? AND locked = 1 AND field IN "+
		placeholders(len(spellings))+")", append([]any{itemID}, anySlice(spellings)...)...).Scan(&locked)
	if err != nil {
		return false, waxerr.Wrap(waxerr.CodeIO, "store.fieldLocked", err)
	}
	return locked, nil
}

// itemIDByPID resolves a public item id to its rowid, or CodeNotFound.
func itemIDByPID(ctx context.Context, tx *sql.Tx, pid model.PID, op string) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM playable_item WHERE pid = ?", string(pid)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, waxerr.New(waxerr.CodeNotFound, op, "no such item: "+string(pid))
	}
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return id, nil
}
