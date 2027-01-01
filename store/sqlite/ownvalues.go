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

// A label, a catalog number, a barcode and a country are an album's, and each of its tracks states
// them too (writtenValueFields). A track speaks for itself in one while it has a provenance row of its
// own for the field, from an edit or a lock of the track, and its value is not the album's. What the
// album is given then stays out of its files. An album labelled one track at a time is still one album:
// a row that says what the album says counts for nothing, an edit of the album takes the tracks
// along that said what it did before, and one value given to every track of an album takes the place of one
// an edit gave the album earlier (statedField.songs).

// ownValue is true of a track t that speaks for itself in a field of the album aliased album.
func ownValue(field, album string) string {
	return `(EXISTS (SELECT 1 FROM field_provenance ow WHERE ow.item_id = t.item_id AND ow.field = '` + field + `')
		AND t.` + field + ` <> COALESCE(` + album + `.` + field + `, ''))`
}

// ownValueFilesTx is those of files that a track speaking for itself in a field of its album's backs.
func ownValueFilesTx(ctx context.Context, tx *sql.Tx, field string, files []int64) ([]int64, error) {
	return queryInt64sTx(ctx, tx, `SELECT DISTINCT jf.file_id FROM item_file jf JOIN track t ON t.item_id = jf.item_id JOIN album al ON al.id = t.album_id
		WHERE jf.file_id IN `+inArray+` AND `+ownValue(field, "al"), idArray(files))
}

// OwnValues lists, for each file of items whose track speaks for itself in some of its album's
// values, the fields it does.
func (s *Store) OwnValues(ctx context.Context, items []model.PID) (map[model.PID][]string, error) {
	const op = "store.OwnValues"
	out := map[model.PID][]string{}
	err := chunkSlice(uniquePIDs(items), idBatchSize, func(chunk []model.PID) error {
		for _, field := range writtenValueFields {
			if err := queryEach(ctx, s.rdb(), `SELECT DISTINCT f.pid FROM playable_item pi JOIN track t ON t.item_id = pi.id JOIN album al ON al.id = t.album_id
				JOIN item_file jf ON jf.item_id = pi.id JOIN file f ON f.id = jf.file_id WHERE pi.pid IN `+inArray+` AND `+ownValue(field, "al"),
				[]any{pidArray(chunk)}, func(scan func(...any) error) error {
					var pid model.PID
					err := scan(&pid)
					out[pid] = append(out[pid], field)
					return err
				}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// songsSayTx reads statedField.songs for the albums an edit gave a value, or a lock holds at one. A lock on
// what a song had gives it none.
func songsSayTx(ctx context.Context, q queryer, albums []*statedEntity) error {
	for i, field := range albumValueFields {
		if !slices.Contains(writtenValueFields, field) {
			continue
		}
		of := map[int64]*statedField{}
		var ids []int64
		for _, a := range albums {
			if f := &a.fields[i]; f.row.given() {
				of[a.id], ids = f, append(ids, a.id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		if err := queryEach(ctx, q, `SELECT t.album_id, MIN(t.`+field+`) FROM track t `+votingMembers+`
			LEFT JOIN field_provenance ow ON ow.item_id = t.item_id AND ow.field = ? WHERE t.album_id IN `+inArray+`
			GROUP BY t.album_id HAVING SUM(COALESCE(ow.source, 'tag') <> 'tag') = COUNT(*) AND COUNT(DISTINCT t.`+field+`) = 1`, []any{field, idArray(ids)}, func(scan func(...any) error) error {
			var id int64
			var value string
			err := scan(&id, &value)
			of[id].songs = &value
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// takeOwnAlongTx has the tracks of an album that state was for a field, in a row of their own, say it
// as the album's again, which an edit is giving the value is, and reports whether any did. Where that is
// another, it is what their
// files owe. A song under an album title of its own takes none (ownTitled), and keeps its row.
func takeOwnAlongTx(ctx context.Context, tx *sql.Tx, albumID int64, field, was, is string) (bool, error) {
	tracks := `(SELECT t.item_id FROM track t WHERE t.album_id = ? AND t.` + field + ` = ? AND NOT ` + ownTitled + `)`
	took, err := changedTx(ctx, tx, `DELETE FROM field_provenance WHERE field = ? AND item_id IN `+tracks, field, albumID, was)
	if err != nil || is == was {
		return took, err
	}
	owed, err := changedTx(ctx, tx, `DELETE FROM file_diagnostic WHERE origin = 'edit' AND code = 'tag_write_owed' AND tag_key = ?
		AND file_id IN (SELECT file_id FROM item_file WHERE item_id IN `+tracks+`)`, field, albumID, was)
	return took || owed, err
}

// LetSongsGo has the songs of an album that say what it does for fields, in rows of their own, say it as
// the album's, for a write that takes those values out of the files. A clear that stays in the catalog
// leaves the songs theirs.
func (s *Store) LetSongsGo(ctx context.Context, albumPID model.PID, fields []string) error {
	const op = "store.LetSongsGo"
	return waxerr.Wrap(waxerr.CodeIO, op, s.writeTx(ctx, func(tx *sql.Tx) error {
		for _, f := range fields {
			if !slices.Contains(writtenValueFields, f) {
				continue
			}
			var id int64
			var has string
			err := tx.QueryRowContext(ctx, "SELECT id, COALESCE("+f+", '') FROM album WHERE pid = ?", string(albumPID)).Scan(&id, &has)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err == nil && has != "" {
				_, err = takeOwnAlongTx(ctx, tx, id, f, has, has)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}))
}

// dropAgreeingTx drops the unlocked rows of albums' tracks that say what their album does.
func dropAgreeingTx(ctx context.Context, tx *sql.Tx, albums []int64) error {
	for _, field := range writtenValueFields {
		if _, err := tx.ExecContext(ctx, `DELETE FROM field_provenance WHERE field = ? AND locked = 0 AND item_id IN (
			SELECT t.item_id FROM track t JOIN album al ON al.id = t.album_id WHERE al.id IN `+inArray+` AND t.`+field+` = COALESCE(al.`+field+`, ''))`,
			field, idArray(albums)); err != nil {
			return err
		}
	}
	return nil
}

// keptEditionTx is those of writtenValueFields that a read of what a write left a track's file stating
// does not settle: the track has a row of its own for them, or the file owes them.
func keptEditionTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64) ([]string, error) {
	list := quotedList(writtenValueFields)
	return queryColumnTx[string](ctx, tx, `SELECT field FROM field_provenance WHERE item_id = ? AND field IN (`+list+`)
		UNION SELECT tag_key FROM file_diagnostic WHERE file_id = ? AND origin = 'edit' AND code = 'tag_write_owed' AND tag_key IN (`+list+`)`, itemID, fileID)
}

// saysOfItselfTx reports whether an entry's value for a field is to be recorded as the item's. One of
// writtenValueFields that is what the track holds already, sent to a track with no row of its own for it,
// is a form sent back, and says nothing. A lock sent with it is a lock on what the track has.
func saysOfItselfTx(ctx context.Context, tx *sql.Tx, e editEntry, field string, kept bool) (bool, error) {
	if !kept || e.kind != string(model.KindTrack) || !slices.Contains(writtenValueFields, field) {
		return true, nil
	}
	var has bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM field_provenance WHERE item_id = ? AND field = ?)", e.itemID, field).Scan(&has)
	return has, err
}

// spokeTx has the files of a track owe no more of its album's values where the track says its own, in
// one of fields: it was changed, which its files owe now, or speaks for itself.
func spokeTx(ctx context.Context, tx *sql.Tx, itemID int64, fields, changed []string) error {
	var keys []string
	for _, f := range fields {
		if !slices.Contains(writtenValueFields, f) {
			continue
		}
		own := slices.Contains(changed, f)
		if !own {
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ? AND "+ownValue(f, "al")+")", itemID).Scan(&own); err != nil {
				return err
			}
		}
		if own {
			keys = append(keys, model.AlbumValueOwed(f))
		}
	}
	if len(keys) == 0 {
		return nil
	}
	files, err := owableItemFilesTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	return valueOwedNoMoreTx(ctx, tx, files, keys)
}

// lockSpokeTx settles what a track's files owe once a lock on one of its fields came or went: of its
// album's value, which a track that speaks for itself takes none of, and of its artists' sorts, which one
// held to its spelling does not take.
func lockSpokeTx(ctx context.Context, tx *sql.Tx, itemID int64, field string, locked bool) error {
	switch {
	case field == "artist_sort" || field == "album_artist_sort":
		if locked {
			return settleArtistSortOwedTx(ctx, tx, itemID)
		}
		return oweOtherSortsTx(ctx, tx, itemID)
	case !slices.Contains(writtenValueFields, field):
		return nil
	}
	if err := spokeTx(ctx, tx, itemID, []string{field}, nil); err != nil {
		return err
	}
	albums, err := queryInt64sTx(ctx, tx, "SELECT album_id FROM track WHERE item_id = ? AND album_id IS NOT NULL", itemID)
	if err == nil {
		_, err = settleAlbumsTx(ctx, tx, albums)
	}
	if err != nil || locked {
		return err
	}
	// The album's value is for its copies again too, whose tags only a read knows.
	var by model.Attribution
	err = tx.QueryRowContext(ctx, `SELECT ec.source, COALESCE(ec.provider, '') FROM track t JOIN album al ON al.id = t.album_id
		JOIN entity_curation ec ON ec.entity_type = 'album' AND ec.entity_id = al.id AND ec.field = ?1 AND `+somebodyGave+`
		WHERE t.item_id = ?2 AND t.`+field+` <> COALESCE(al.`+field+`, '') AND NOT `+ownTitled, field, itemID).Scan(&by.Source, &by.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	copies, err := queryInt64sTx(ctx, tx, "SELECT file_id FROM item_file WHERE role = 'alternate' AND item_id = ?", itemID)
	if err != nil {
		return err
	}
	return noteOwedCopiesTx(ctx, tx, model.MergeAlbum, copies, field, by)
}

// claimedTx is those of fields that are a file's track's own: it has a row for them, or the file owes them.
// A write of any other says no more than the file did.
func claimedTx(ctx context.Context, tx *sql.Tx, fileID int64, fields []string) ([]string, error) {
	var own []string
	for _, f := range fields {
		if slices.Contains(writtenValueFields, f) {
			own = append(own, f)
		}
	}
	if len(own) == 0 {
		return nil, nil
	}
	list := quotedList(own)
	return queryColumnTx[string](ctx, tx, `SELECT fp.field FROM item_file jf JOIN field_provenance fp ON fp.item_id = jf.item_id WHERE jf.file_id = ?1 AND fp.field IN (`+list+`)
		UNION SELECT tag_key FROM file_diagnostic WHERE file_id = ?1 AND origin = 'edit' AND code = 'tag_write_owed' AND tag_key IN (`+list+`)`, fileID)
}

// valueOwedNoMoreTx drops what files owe of their album's values under keys, and keeps what the rows
// take off, less a value that is the track's own.
func valueOwedNoMoreTx(ctx context.Context, tx *sql.Tx, files []int64, keys []string) error {
	if len(files) == 0 || len(keys) == 0 {
		return nil
	}
	type owed struct {
		file               int64
		key, strip, states string
	}
	var rows []owed
	if err := queryEach(ctx, tx, `SELECT d.file_id, d.tag_key, d.strip, CASE d.tag_key WHEN 'album.label' THEN t.label WHEN 'album.barcode' THEN t.barcode
			WHEN 'album.catalog_number' THEN t.catalog_number ELSE t.country END
		FROM file_diagnostic d JOIN item_file jf ON jf.file_id = d.file_id JOIN track t ON t.item_id = jf.item_id
		WHERE d.file_id IN `+inArray+` AND d.origin = 'edit' AND d.code = 'tag_write_owed' AND d.tag_key IN (`+quotedList(keys)+`)`, []any{idArray(files)}, func(scan func(...any) error) error {
		var o owed
		err := scan(&o.file, &o.key, &o.strip, &o.states)
		rows = append(rows, o)
		return err
	}); err != nil {
		return err
	}
	for _, o := range rows {
		own := statedValues(strings.TrimPrefix(o.key, "album."), o.states)
		strip := parseOwedStrip(o.strip)
		strip.Values = slices.DeleteFunc(strip.Values, func(v string) bool {
			return slices.ContainsFunc(own, func(s string) bool { return strings.EqualFold(s, v) })
		})
		var err error
		if strip.Empty() {
			err = deleteOwedTx(ctx, tx, "file_id = ?", o.file, []string{o.key})
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE file_diagnostic SET writes = 0, strip = ?, detail = ? WHERE file_id = ? AND origin = 'edit' AND code = 'tag_write_owed' AND tag_key = ?`,
				formatOwedStrip(strip), owedDetail(o.key, false), o.file, o.key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// settleOwnByAlbumTx drops what a file owes of its track's own value once the album's has landed in the
// same tag and is what the track says.
func settleOwnByAlbumTx(ctx context.Context, tx *sql.Tx, fileID int64, keys []string) error {
	for _, field := range writtenValueFields {
		if !slices.Contains(keys, model.AlbumValueOwed(field)) {
			continue
		}
		if err := deleteOwedTx(ctx, tx, `file_id = (SELECT MIN(jf.file_id) FROM item_file jf JOIN track t ON t.item_id = jf.item_id
			JOIN album al ON al.id = t.album_id WHERE jf.file_id = ? AND t.`+field+` = COALESCE(al.`+field+`, ''))`, fileID, []string{field}); err != nil {
			return err
		}
	}
	return nil
}

// ownValueKeys is the album keys (model.AlbumValueOwed) of those of fields a track states of its
// album's.
func ownValueKeys(fields []string) []string {
	var keys []string
	for _, f := range fields {
		if slices.Contains(writtenValueFields, f) {
			keys = append(keys, model.AlbumValueOwed(f))
		}
	}
	return keys
}
