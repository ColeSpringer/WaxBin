package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds the reads behind a payment of what files owe (Library.PayOwed): what the catalog has
// now of each thing an owed row names.

// ItemFieldValues returns an item's values for fields, as an edit would give them.
func (s *Store) ItemFieldValues(ctx context.Context, itemPID model.PID, fields []string) (map[string]string, error) {
	const op = "store.ItemFieldValues"
	tx, err := s.rdb().BeginTx(ctx, nil)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer func() { _ = tx.Rollback() }()
	id, kind, err := itemIDKindByPIDTx(ctx, tx, itemPID, op)
	if err != nil {
		return nil, err
	}
	out, err := editFieldValuesTx(ctx, tx, id, kind, fields)
	return out, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// OwnFront returns the front cover an item or an album holds of its own, and none where it shows
// another's or nothing.
func (s *Store) OwnFront(ctx context.Context, entityType model.ArtEntity, pid model.PID) ([]byte, error) {
	const op = "store.OwnFront"
	table := map[model.ArtEntity]string{model.ArtTrack: "playable_item", model.ArtAlbum: "album"}[entityType]
	if table == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no cover of its own in the files of a "+string(entityType))
	}
	var data []byte
	err := s.rdb().QueryRowContext(ctx, `SELECT src.data FROM `+table+` e JOIN art_map am ON am.entity_type = ? AND am.entity_id = e.id AND am.role = 'front'
		JOIN art_source src ON src.hash = am.source_hash WHERE e.pid = ?`, string(entityType), string(pid)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return data, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// FilesLackingID lists the files of an album's or a release group's own songs that do not name the
// id it holds. Those of a song somebody put there are apart from them.
func (s *Store) FilesLackingID(ctx context.Context, et model.MergeEntity, pid model.PID) ([]model.ItemFileRef, error) {
	const op = "store.FilesLackingID"
	table, ok := entityTableFor(et)
	if !ok || idStampColumn(et) == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "a "+string(et)+"'s id goes on no set of files")
	}
	of, col := "al.id", "release_mbid"
	if et == model.MergeReleaseGroup {
		of, col = "al.release_group_id", "release_group_mbid"
	}
	var out []model.ItemFileRef
	err := queryEach(ctx, s.rdb(), `SELECT DISTINCT f.pid, f.path, f.display_path FROM `+table+` e JOIN album al ON `+of+` = e.id JOIN track t ON t.album_id = al.id `+liveMembers+`
		JOIN item_file jf ON jf.item_id = t.item_id JOIN file f ON f.id = jf.file_id
		WHERE e.pid = ? AND NOT `+guestTrack+` AND f.`+col+` <> COALESCE(e.mbid, '') COLLATE NOCASE ORDER BY f.id`, []any{string(pid)}, func(scan func(...any) error) error {
		var ref model.ItemFileRef
		err := scan(&ref.FilePID, &ref.Path, &ref.DisplayPath)
		out = append(out, ref)
		return err
	})
	return out, waxerr.Wrap(waxerr.CodeIO, op, err)
}
