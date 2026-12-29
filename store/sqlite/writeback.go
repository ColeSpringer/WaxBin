package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds the read helpers that back the facade's on-disk write-back fan-outs:
// re-anchoring a book's identity after a title/author edit reaches its files, and
// enumerating the member files an entity-level edit fans across.

// RekeyBook updates a book item's stored identity key to newKey, so a later scan --force
// of its edited, written-back file resolves to the same item and keeps its pid and its
// locks, rather than re-keying to the new on-disk title and author. It is deliberately
// conservative. It is a no-op when newKey is empty, when it already matches the item's
// key, or when another book already holds it (the next scan resolves that collision the
// normal way), and for any item other than a book. It reports whether the key changed.
func (s *Store) RekeyBook(ctx context.Context, itemPID model.PID, newKey string) (bool, error) {
	return s.rekeyItem(ctx, "store.RekeyBook", itemPID, model.KindBook, func(context.Context, *sql.Tx, int64) (string, error) {
		return newKey, nil
	})
}

// RekeyTrack keys a track on the recording id a write-back just landed in its primary
// file, mbid, or on the file's stored essence when the write cleared it, which is what a
// scan of the file computes. No file is read. Without it the item keeps a key nothing on
// disk names, and a file tagged with the id it gave up would land on it. A track of a cue
// rip keeps its key, and so does one whose new key another track holds, left for the
// scan to merge. It reports whether the key changed.
func (s *Store) RekeyTrack(ctx context.Context, itemPID model.PID, mbid string) (bool, error) {
	return s.rekeyItem(ctx, "store.RekeyTrack", itemPID, model.KindTrack, func(ctx context.Context, tx *sql.Tx, itemID int64) (string, error) {
		var essence sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT f.essence_hash FROM item_file e JOIN file f ON f.id = e.file_id
			WHERE e.item_id = ? AND e.role = 'primary' AND e.start_frames IS NULL`, itemID).Scan(&essence)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil || !essence.Valid || essence.String == "" {
			return "", err
		}
		return identity.TrackKey(mbid, essence.String), nil
	})
}

// rekeyItem moves an item of kind onto the key keyFor works out, unless the key is
// empty, already the item's, or held by another item of its kind.
func (s *Store) rekeyItem(ctx context.Context, op string, itemPID model.PID, want model.Kind, keyFor func(context.Context, *sql.Tx, int64) (string, error)) (bool, error) {
	changed := false
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := itemIDKindByPIDTx(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		if kind != string(want) {
			return nil
		}
		newKey, err := keyFor(ctx, tx, itemID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if newKey == "" {
			return nil
		}
		var cur sql.NullString
		if err := tx.QueryRowContext(ctx,
			"SELECT identity_key FROM playable_item WHERE id = ?", itemID).Scan(&cur); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if cur.Valid && cur.String == newKey {
			return nil
		}
		// A key already owned by another item of the same kind would violate the
		// (kind, identity_key) unique index. Leave it to the next scan, which merges the two
		// onto the shared key the normal way, rather than forcing the collision here.
		var other int64
		switch err := tx.QueryRowContext(ctx,
			"SELECT id FROM playable_item WHERE kind = ? AND identity_key = ? AND id <> ?",
			kind, newKey, itemID).Scan(&other); {
		case err == nil:
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		left, err := titleInKeyTx(ctx, tx, itemID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE playable_item SET identity_key = ? WHERE id = ?", newKey, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		changed = true
		if want == model.KindBook {
			return waxerr.Wrap(waxerr.CodeIO, op, assignTrashedPartsTx(ctx, tx, itemID, left, ""))
		}
		return nil
	})
	return changed, err
}

// entityMemberFilesFrom selects the primary files of an entity's members (see
// EntityMemberFiles), aliased f, with the entity's id as its one argument. The selection
// mirrors affectedItemPIDs (merge.go): an album or release group gathers its tracks, and
// an artist the tracks it is the primary artist of, since ARTISTSORT is that artist's
// tag and an album-artist or contributor track must not receive it.
func entityMemberFilesFrom(et model.MergeEntity) string {
	switch et {
	case model.MergeAlbum:
		return `FROM track t
			JOIN item_file itf ON itf.item_id = t.item_id AND itf.role IN ('primary', 'alternate')
			JOIN file f ON f.id = itf.file_id
			WHERE t.album_id = ?`
	case model.MergeReleaseGroup:
		return `FROM track t
			JOIN album al ON al.id = t.album_id
			JOIN item_file itf ON itf.item_id = t.item_id AND itf.role IN ('primary', 'alternate')
			JOIN file f ON f.id = itf.file_id
			WHERE al.release_group_id = ?`
	default:
		return `FROM track t
			JOIN item_file itf ON itf.item_id = t.item_id AND itf.role IN ('primary', 'alternate')
			JOIN file f ON f.id = itf.file_id
			WHERE t.artist_id = ?`
	}
}

// takingValues narrows entityMemberFilesFrom to the files that take what is said of an album or a
// release group beside its id, which a guest under a title of its own does not (ownTitled).
func takingValues(et model.MergeEntity) string {
	if et == model.MergeArtist {
		return ""
	}
	return " AND NOT " + ownTitled
}

// EntityMemberFiles returns the primary and alternate files of every item an entity-level
// edit fans onto, so a copy carries the value too. For an album or release group that is
// its member tracks, less those that take no value of it (takingValues). For an artist it is
// only the tracks the artist is the primary artist of, and that restriction matters: the
// one artist field that fans out is its sort, and ARTISTSORT is the primary artist's tag.
// Writing it to a track where the artist is merely the album-artist or a featured
// contributor would put the wrong artist's sort into that track's ARTISTSORT and its
// artist_sort column. A file that carries an offset window or is shared by several items
// is still returned; the caller's write-back guard refuses it. A file backing more than
// one member appears once.
func (s *Store) EntityMemberFiles(ctx context.Context, et model.MergeEntity, entityPID model.PID) ([]model.ItemFileRef, error) {
	const op = "store.EntityMemberFiles"
	table, ok := entityTableFor(et)
	if !ok {
		return nil, waxerr.New(waxerr.CodeUnsupported, op, "no member-file fan-out for a "+string(et)+" entity")
	}
	var id int64
	err := s.rdb().QueryRowContext(ctx, "SELECT id FROM "+table+" WHERE pid = ?", string(entityPID)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, waxerr.New(waxerr.CodeNotFound, op, "no such "+string(et)+": "+string(entityPID))
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}

	// DISTINCT collapses a file that backs several members to one row.
	rows, err := s.rdb().QueryContext(ctx,
		"SELECT DISTINCT f.pid, f.path, f.display_path, itf.position, "+fileFactCols+" "+entityMemberFilesFrom(et)+takingValues(et), id)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.ItemFileRef
	for rows.Next() {
		var ref model.ItemFileRef
		if err := rows.Scan(append([]any{&ref.FilePID, &ref.Path, &ref.DisplayPath, &ref.Position}, fileFactDests(&ref)...)...); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// MemberFiles returns the files of the given items, each file once: the parts of a book too,
// and the alternates of either. It is EntityMemberFiles over a member list an edit read before
// it moved anything, so the fan reaches those members wherever a clear took them, and no one
// else's files.
func (s *Store) MemberFiles(ctx context.Context, items []model.PID) ([]model.ItemFileRef, error) {
	const op = "store.MemberFiles"
	var out []model.ItemFileRef
	seen := map[model.PID]bool{}
	err := chunkSlice(uniquePIDs(items), idBatchSize, func(chunk []model.PID) error {
		rows, err := s.rdb().QueryContext(ctx, `SELECT f.pid, f.path, f.display_path, itf.position, `+fileFactCols+`
			FROM playable_item pi
			JOIN item_file itf ON itf.item_id = pi.id
			JOIN file f ON f.id = itf.file_id
			WHERE pi.pid IN `+inArray+` ORDER BY pi.id, itf.position, f.id`, pidArray(chunk))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ref model.ItemFileRef
			if err := rows.Scan(append([]any{&ref.FilePID, &ref.Path, &ref.DisplayPath, &ref.Position}, fileFactDests(&ref)...)...); err != nil {
				return err
			}
			if !seen[ref.FilePID] {
				seen[ref.FilePID] = true
				out = append(out, ref)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// writtenEditionTx gives the track a file is the primary of what a write left the file stating of
// its edition and its original date, as the next scan of it would read, and settles its album and
// release group from it. Either is nil for a write that named none. A release date that was the
// file's goes on being so, as where the original date is all the file has to give one; a locked one
// stays, and the file owes it (heldDateTx).
func writtenEditionTx(ctx context.Context, tx *sql.Tx, fileID int64, ed *model.FileEdition, date *string) error {
	if ed == nil && date == nil {
		return nil
	}
	var dateWas, dateIs string
	if err := tx.QueryRowContext(ctx, "SELECT release_date FROM file WHERE id = ?", fileID).Scan(&dateWas); err != nil {
		return err
	}
	if dateIs = dateWas; date != nil {
		dateIs = *date
	}
	if err := wroteDateTx(ctx, tx, fileID, dateIs); err != nil {
		return err
	}
	items, err := queryInt64sTx(ctx, tx, `SELECT t.item_id FROM item_file jf JOIN track t ON t.item_id = jf.item_id
		WHERE jf.file_id = ? AND jf.role = 'primary'`, fileID)
	if err != nil {
		return err
	}
	affected := newAffectedRollups()
	for _, item := range items {
		was, err := readTrackColumnsTx(ctx, tx, item)
		if err != nil {
			return err
		}
		is := was
		if ed != nil {
			is.Label, is.CatalogNumber, is.Barcode, is.Country, is.OriginalDate = ed.Label, ed.CatalogNumber, ed.Barcode, ed.Country, ed.OriginalDate
		}
		if dateIs != dateWas && was.Date == dateWas {
			held, by, err := heldDateTx(ctx, tx, item, dateIs)
			if err != nil {
				return err
			}
			if held != "" {
				if err := noteOwedTx(ctx, tx, []int64{fileID}, []string{held}, by); err != nil {
					return err
				}
			} else {
				is.Date, is.Year = dateIs, model.DateYear(dateIs)
				gone := []string{"date"}
				if is.Year != was.Year {
					gone = append(gone, "year")
				}
				if _, err := retireProvenanceTx(ctx, tx, item, gone, true); err != nil {
					return err
				}
			}
		}
		moved := false
		for _, f := range append([]string{"date", originalDateField}, albumValueFields...) {
			moved = moved || scanFieldValue(f, itemTitle{}, was) != scanFieldValue(f, itemTitle{}, is)
		}
		if !moved {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE track SET label = ?, catalog_number = ?, barcode = ?, country = ?, original_date = ?, date = ? WHERE item_id = ?`,
			is.Label, is.CatalogNumber, is.Barcode, is.Country, is.OriginalDate, is.Date, item); err != nil {
			return err
		}
		if err := setReleaseYearTx(ctx, tx, item, is.Year); err != nil {
			return err
		}
		if err := affected.collectAlbumOf(ctx, tx, item, true); err != nil {
			return err
		}
		if err := appendItemUpdateTx(ctx, tx, item); err != nil {
			return err
		}
	}
	if err := settleStatedDatesTx(ctx, tx, "file_id = ?1", fileID); err != nil || affected.empty() {
		return err
	}
	return maintainRollupsTx(ctx, tx, affected, nowNS())
}

// FollowAlbumSortWrite gives each track of the album whose primary file is among files the
// ALBUMSORT a write-back just put in those files, as the next scan of them would read it,
// and settles the album's and its release group's derived spellings from it. A track whose
// album_sort is locked keeps it, and its file, which now states the album's, owes it.
func (s *Store) FollowAlbumSortWrite(ctx context.Context, albumPID model.PID, files []model.PID, spelling string) error {
	const op = "store.FollowAlbumSortWrite"
	if len(files) == 0 {
		return nil
	}
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var albumID int64
		var groupID sql.NullInt64
		err := tx.QueryRowContext(ctx, "SELECT id, release_group_id FROM album WHERE pid = ?", string(albumPID)).
			Scan(&albumID, &groupID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		err = chunkSlice(uniquePIDs(files), idBatchSize, func(chunk []model.PID) error {
			args := []any{albumID, spelling}
			for _, p := range chunk {
				args = append(args, string(p))
			}
			const lockOn = `fp.item_id = t.item_id AND fp.field = 'album_sort' AND fp.locked = 1`
			joins := ` FROM track t
				JOIN item_file e ON e.item_id = t.item_id AND e.role = 'primary'
				JOIN file f ON f.id = e.file_id`
			where := ` WHERE t.album_id = ? AND t.album_sort != ? AND f.pid IN ` + placeholders(len(chunk))
			if err := noteHeldAlbumSortsTx(ctx, tx, `SELECT f.id, fp.source, COALESCE(fp.provider, '')`+joins+
				` JOIN field_provenance fp ON `+lockOn+where, args); err != nil {
				return err
			}
			members := "SELECT t.item_id" + joins + where + " AND NOT EXISTS (SELECT 1 FROM field_provenance fp WHERE " + lockOn + ")"
			if _, err := tx.ExecContext(ctx, `INSERT INTO change_log(ts, entity_type, entity_pid, op)
				SELECT ?, 'item', pi.pid, 'update' FROM playable_item pi WHERE pi.id IN (`+members+`)`,
				append([]any{nowNS()}, args...)...); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "UPDATE track SET album_sort = ? WHERE item_id IN ("+members+")",
				append([]any{spelling}, args...)...)
			return err
		})
		if err != nil {
			return err
		}
		if _, _, err := settleSpellingsTx(ctx, tx, albumSpelling, []int64{albumID}); err != nil {
			return err
		}
		if !groupID.Valid {
			return nil
		}
		_, _, err = settleSpellingsTx(ctx, tx, releaseGroupSpelling, []int64{groupID.Int64})
		return err
	})
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return nil
}

// noteHeldAlbumSortsTx owes album_sort to each file q names (its id, then the locked
// value's source and provider), set by whoever set the value the lock keeps.
func noteHeldAlbumSortsTx(ctx context.Context, tx *sql.Tx, q string, args []any) error {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	bySetter := map[model.Attribution][]int64{}
	for rows.Next() {
		var id int64
		var a model.Attribution
		if err := rows.Scan(&id, &a.Source, &a.Provider); err != nil {
			rows.Close()
			return err
		}
		bySetter[a] = append(bySetter[a], id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for a, ids := range bySetter {
		if err := noteOwedTx(ctx, tx, ids, []string{"album_sort"}, a); err != nil {
			return err
		}
	}
	return nil
}

// FollowArtistSortWrite gives each track the artist is the primary artist of, whose primary
// file is among files, the sort spelling a write-back just put in those files' ARTISTSORT,
// as the next scan of them would read it, with the key folded from it. A spelling folds to
// one key for all of them, so each batch is two statements; with none, each key folds its
// own track's names.
func (s *Store) FollowArtistSortWrite(ctx context.Context, artistPID model.PID, files []model.PID, spelling string) error {
	const op = "store.FollowArtistSortWrite"
	if len(files) == 0 {
		return nil
	}
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		err := chunkSlice(uniquePIDs(files), idBatchSize, func(chunk []model.PID) error {
			args := []any{string(artistPID), spelling}
			for _, p := range chunk {
				args = append(args, string(p))
			}
			members := `SELECT t.item_id FROM track t JOIN artist a ON a.id = t.artist_id
				JOIN item_file e ON e.item_id = t.item_id AND e.role = 'primary'
				JOIN file f ON f.id = e.file_id
				WHERE a.pid = ? AND t.artist_sort != ? AND f.pid IN ` + placeholders(len(chunk))
			if _, err := tx.ExecContext(ctx, `INSERT INTO change_log(ts, entity_type, entity_pid, op)
				SELECT ?, 'item', pi.pid, 'update' FROM playable_item pi WHERE pi.id IN (`+members+`)`,
				append([]any{nowNS()}, args...)...); err != nil {
				return err
			}
			if spelling != "" {
				_, err := tx.ExecContext(ctx, "UPDATE track SET artist_sort = ?, artist_sort_key = ? WHERE item_id IN ("+members+")",
					append([]any{spelling, model.SortKey(spelling)}, args...)...)
				return err
			}
			ids, err := queryInt64sTx(ctx, tx, members, args...)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if _, err := tx.ExecContext(ctx, "UPDATE track SET artist_sort = '' WHERE item_id = ?", id); err != nil {
					return err
				}
				if err := refreshSortSpellingKeysTx(ctx, tx, id, string(model.KindTrack)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		// The artist's own spelling derives from what its tracks now state.
		ids, err := queryInt64sTx(ctx, tx, "SELECT id FROM artist WHERE pid = ?", string(artistPID))
		if err != nil {
			return err
		}
		_, _, err = settleSpellingsTx(ctx, tx, artistSpelling, ids)
		return err
	})
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return nil
}
