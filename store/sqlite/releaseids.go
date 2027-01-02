package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// This file holds what a file's tags say of its MusicBrainz release (file.release_mbid and
// release_group_mbid). A scan files a track by them ahead of its names and its folder, so an
// edit has to know them to leave the track where the next read will. They tie it to the album
// they lead to until an edit gives it an album of another title: then they are the wrong ones,
// owed a strip that the write of that title carries. A write that changes them leaves the track
// where it was (writtenReleaseIDsTx).

// releaseIDsOf is the release ids a track's tags name.
func releaseIDsOf(tr model.Track) model.ReleaseIDs {
	return model.ReleaseIDs{Release: tr.MBReleaseID, Group: tr.MBReleaseGroupID}
}

// recordReleaseIDsTx records the release ids a file's tags name, as a read or a write of the
// file found them.
func recordReleaseIDsTx(ctx context.Context, tx *sql.Tx, fileID int64, ids model.ReleaseIDs) error {
	_, err := tx.ExecContext(ctx, `UPDATE file SET release_mbid = ?1, release_group_mbid = ?2
		WHERE id = ?3 AND (release_mbid <> ?1 OR release_group_mbid <> ?2)`, normMBID(ids.Release), normMBID(ids.Group), fileID)
	return err
}

// namedBefore is the release ids a file named until the read under way recorded others.
type namedBefore struct {
	file int64
	ids  model.ReleaseIDs
}

// readReleaseIDsTx records the release ids a read found in a file. Where they are other ids
// than it named, it returns those, which are what its tracks' albums held them by (heldTx).
func readReleaseIDsTx(ctx context.Context, tx *sql.Tx, fileID int64, ids model.ReleaseIDs) (*namedBefore, error) {
	had, err := fileReleaseIDsTx(ctx, tx, fileID)
	if err != nil {
		return nil, err
	}
	was := &namedBefore{file: fileID, ids: had}
	if was.ids == (model.ReleaseIDs{Release: normMBID(ids.Release), Group: normMBID(ids.Group)}) {
		return nil, nil
	}
	return was, recordReleaseIDsTx(ctx, tx, fileID, ids)
}

// statedReleaseIDsTx is the release ids a track's own file names, none for a track with no file.
func statedReleaseIDsTx(ctx context.Context, tx *sql.Tx, itemID int64) (model.ReleaseIDs, error) {
	var ids model.ReleaseIDs
	err := tx.QueryRowContext(ctx, `SELECT f.release_mbid, f.release_group_mbid FROM item_file itf JOIN file f ON f.id = itf.file_id
		WHERE itf.item_id = ? AND itf.role = 'primary'`, itemID).Scan(&ids.Release, &ids.Group)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return ids, err
}

// lastNamedIDsTx returns the release ids a track's primary file names, or with no file those the last
// one did when its row went (track.gone_ids).
func lastNamedIDsTx(ctx context.Context, tx *sql.Tx, itemID int64) (ids model.ReleaseIDs, err error) {
	var both string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT f.release_mbid || ' ' || f.release_group_mbid FROM item_file jf JOIN file f ON f.id = jf.file_id
		WHERE jf.item_id = t.item_id AND jf.role = 'primary'), t.gone_ids) FROM track t WHERE t.item_id = ?`, itemID).Scan(&both)
	ids.Release, ids.Group, _ = strings.Cut(both, " ")
	return ids, err
}

// fileReleaseIDsTx is the release ids a file names.
func fileReleaseIDsTx(ctx context.Context, tx *sql.Tx, fileID int64) (model.ReleaseIDs, error) {
	var ids model.ReleaseIDs
	err := tx.QueryRowContext(ctx, "SELECT release_mbid, release_group_mbid FROM file WHERE id = ?", fileID).Scan(&ids.Release, &ids.Group)
	return ids, err
}

// statedTx is the release ids the file of a track at the place names, or named there, as the album
// it is on has them where one is locked (asLockedTx). An edit goes by these as a scan does, so that
// one of a name leaves the track on an album whose id another program wrote over in the file.
func (p trackPlace) statedTx(ctx context.Context, tx *sql.Tx, itemID int64) (model.ReleaseIDs, error) {
	var ids model.ReleaseIDs
	var on sql.NullInt64
	var album, group lockedID
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(f.release_mbid, ''), COALESCE(f.release_group_mbid, ''), t.album_id, `+lockedIDCols+` FROM track t
		LEFT JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' LEFT JOIN file f ON f.id = jf.file_id
		LEFT JOIN album al ON al.id = t.album_id LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?`, itemID).Scan(&ids.Release, &ids.Group, &on, &album.id, &album.locked, &group.id, &group.locked)
	if errors.Is(err, sql.ErrNoRows) {
		return ids, nil
	}
	if err != nil {
		return ids, err
	}
	if p.named != nil {
		ids = *p.named
	}
	tr, _, err := asLockedTx(ctx, tx, model.Track{MBReleaseID: ids.Release, MBReleaseGroupID: ids.Group}, album, group, p, "", on.Int64)
	return releaseIDsOf(tr), err
}

// albumByReleaseIDTx finds the album a scan files a track naming release under: the one keyed on
// it, else the one a merge folded it into, else the one that holds it. It is nil for none.
func albumByReleaseIDTx(ctx context.Context, tx *sql.Tx, release string) (*rekeyAlbum, error) {
	if release == "" {
		return nil, nil
	}
	e, _, err := albumLedTx(ctx, tx, quietLog, chainKeys{album: mbidKeyPrefix + release}, 0, onKey|onFold|onID)
	if err != nil || e.id == 0 {
		return nil, err
	}
	return loadRekeyAlbumTx(ctx, tx, e.id)
}

// albumByIDsTx finds the album a scan files a track at place under by the ids its file names:
// the release's, or for a file naming no release its group's in the file's folder. It is nil for
// none.
func albumByIDsTx(ctx context.Context, tx *sql.Tx, ids model.ReleaseIDs, place trackPlace) (*rekeyAlbum, error) {
	if ids.Release != "" || ids.Group == "" {
		return albumByReleaseIDTx(ctx, tx, ids.Release)
	}
	keys, err := albumChainKeys(ctx, tx, model.Track{MBReleaseGroupID: ids.Group}, place)
	if err != nil {
		return nil, err
	}
	e, _, err := albumLedTx(ctx, tx, quietLog, keys, 0, onGroup|onKey|onFold)
	if err != nil || e.id == 0 {
		return nil, err
	}
	return loadRekeyAlbumTx(ctx, tx, e.id)
}

// namesGroupTx reports whether the release group id a file names leads to the group rgID.
func namesGroupTx(ctx context.Context, tx *sql.Tx, ids model.ReleaseIDs, rgID int64) (bool, error) {
	group := normMBID(ids.Group)
	if group == "" {
		return false, nil
	}
	id, _, err := findReleaseGroupTx(ctx, tx, quietLog, mbidKeyPrefix+group)
	return id != 0 && id == rgID, err
}

// writtenReleaseIDsTx records the ids a write left in a file, whose songs stay on their albums
// though the ids may have been what found them. A song of its album's own title, or one a fold
// held there, is found by what its tags make from now on. One that only the id had put there
// goes to the album its tags name.
func (s *Store) writtenReleaseIDsTx(ctx context.Context, tx *sql.Tx, fileID int64, ids model.ReleaseIDs) error {
	ids = model.ReleaseIDs{Release: normMBID(ids.Release), Group: normMBID(ids.Group)}
	had, err := fileReleaseIDsTx(ctx, tx, fileID)
	if err != nil || had == ids {
		return err
	}
	songs, err := queryInt64sTx(ctx, tx, `SELECT t.item_id FROM item_file jf JOIN track t ON t.item_id = jf.item_id
		WHERE jf.file_id = ? AND jf.role = 'primary' AND t.album_id IS NOT NULL ORDER BY t.item_id`, fileID)
	if err != nil {
		return err
	}
	folded := map[int64]bool{}
	for _, song := range songs {
		tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
		if err != nil {
			return err
		}
		f, err := filingTx(ctx, tx, song, tr, place)
		if err != nil {
			return err
		}
		folded[song] = f.folded
	}
	if err := recordReleaseIDsTx(ctx, tx, fileID, ids); err != nil {
		return err
	}
	affected := newAffectedRollups()
	for _, song := range songs {
		// Where the album is locked, the id its file names says whether the song has a say in it.
		if err := affected.collectAlbumOf(ctx, tx, song, true); err != nil {
			return err
		}
		if err := s.keepWrittenTx(ctx, tx, song, ids, folded[song], affected); err != nil {
			return err
		}
	}
	var path []byte
	if err := tx.QueryRowContext(ctx, "SELECT path FROM file WHERE id = ?", fileID).Scan(&path); err != nil {
		return err
	}
	key, err := idAlbumKeyTx(ctx, tx, had, path)
	if err != nil {
		return err
	}
	for _, song := range songs {
		if err := settleNamedFoldsTx(ctx, tx, song, key, "", affected); err != nil {
			return err
		}
		// A song a fold had held there without a say is one of the release's now, and may be all
		// there is to state a title.
		albums, err := queryInt64sTx(ctx, tx, "SELECT album_id FROM track WHERE item_id = ? AND album_id IS NOT NULL", song)
		if err != nil {
			return err
		}
		for _, album := range albums {
			if err := titleFollowsRestTx(ctx, tx, s.log, album, affected); err != nil {
				return err
			}
		}
	}
	return settleFiledTx(ctx, tx, s.log, affected, nowNS())
}

// keepWrittenTx leaves one song on its album where the ids now in its file are ids, or files it
// by its tags. folded says a fold held it there. Such a song is to be found without a release
// id as well, which may be taken from it again. One that a locked id keeps there stays by that,
// whatever the write took off its file.
func (s *Store) keepWrittenTx(ctx context.Context, tx *sql.Tx, song int64, ids model.ReleaseIDs, folded bool, affected *affectedRollups) error {
	if ids.Release != "" && !folded {
		return nil
	}
	if held, _, err := heldTrackTx(ctx, tx, song); err != nil || held {
		return err
	}
	tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
	if err != nil {
		return err
	}
	if held, err := place.statedTx(ctx, tx, song); err != nil {
		return err
	} else if held != ids {
		var album int64
		if err := tx.QueryRowContext(ctx, "SELECT album_id FROM track WHERE item_id = ?", song).Scan(&album); err != nil {
			return err
		}
		if led, err := albumByIDsTx(ctx, tx, held, place); err != nil || led != nil && led.id == album {
			return err
		}
	}
	tr.MBReleaseID, tr.MBReleaseGroupID = "", ids.Group
	if ids.Release != "" {
		tr.MBReleaseGroupID = ""
	}
	keys, err := albumChainKeys(ctx, tx, tr, place)
	if err != nil {
		return err
	}
	had := ""
	if folded {
		had = identity.TitleKey(tr.Album)
	}
	if stays, err := staysFoldedTx(ctx, tx, song, had, keys, tr.Album, place); err != nil || stays || ids.Release != "" {
		return err
	}
	if err := affected.collect(ctx, tx, song); err != nil {
		return err
	}
	if _, err := resolveAndLinkEntities(ctx, tx, s.log, resolveIn{itemID: song, tr: tr, place: place}, affected); err != nil {
		return err
	}
	if err := appendItemUpdateTx(ctx, tx, song); err != nil {
		return err
	}
	return affected.collect(ctx, tx, song)
}

// foldByNameTx has an album, or the albums of a release group, answer to the names of the songs
// a fold holds there. Clearing an id calls it first, since the id may be what the fold is of,
// and once it is gone nothing else finds them.
func foldByNameTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64) error {
	of := map[model.MergeEntity]string{model.MergeAlbum: "al.id", model.MergeReleaseGroup: "al.release_group_id"}[et]
	if of == "" {
		return nil
	}
	songs, err := queryInt64sTx(ctx, tx, "SELECT t.item_id FROM track t "+liveMembers+" JOIN album al ON al.id = t.album_id WHERE "+of+` = ?
		AND t.album_held = 0 AND EXISTS(SELECT 1 FROM entity_fold ef WHERE ef.entity_type = 'album' AND ef.entity_pid = al.pid) ORDER BY t.item_id`, id)
	if err != nil {
		return err
	}
	for _, song := range songs {
		tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
		if err != nil {
			return err
		}
		f, err := filingTx(ctx, tx, song, tr, place)
		if err != nil {
			return err
		}
		if !f.folded {
			continue
		}
		named, err := namedChainKeys(ctx, tx, tr, place)
		if err != nil {
			return err
		}
		if _, err := staysFoldedTx(ctx, tx, song, f.title, named, tr.Album, place); err != nil {
			return err
		}
	}
	return nil
}

// idHolderTx finds the entity that keeps a MusicBrainz id from self: one whose row holds it, or
// an album or release group a file naming it leads to, by its key or a fold, while a file of
// its songs names it. It is 0 for none. One whose files have all gone on to another id stops
// answering to this one. An artist nothing credits and a release group with no track, which an edit
// leaves for its items to come back to, keep no id from one that has some.
func idHolderTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, mbid string, self int64) (int64, error) {
	table, ok := entityTableFor(et)
	if !ok {
		return 0, nil
	}
	holds := map[model.MergeEntity]string{
		model.MergeArtist:       " AND (" + itemsBy("e.id") + " OR EXISTS (SELECT 1 FROM item_contributor hc WHERE hc.artist_id = e.id))",
		model.MergeReleaseGroup: " AND " + groupHasTracks("e.id"),
	}[et]
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT e.id FROM "+table+" e WHERE e.mbid = ? AND e.id <> ?"+holds+" ORDER BY e.id LIMIT 1", mbid, self).Scan(&id)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	named := map[model.MergeEntity]string{
		model.MergeAlbum:        "WHERE t.album_id = e.id AND t.album_held = 0 AND f.release_mbid = ?1",
		model.MergeReleaseGroup: "JOIN album al ON al.id = t.album_id WHERE al.release_group_id = e.id AND t.album_held = 0 AND f.release_group_mbid = ?1",
	}[et]
	if named == "" {
		return 0, nil
	}
	named = "SELECT e.mbid, EXISTS(SELECT 1 FROM track t JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id " +
		named + ") FROM " + table + " e WHERE e.id = ?2"
	key := mbidKeyPrefix + mbid
	for _, find := range []func(context.Context, *sql.Tx, model.MergeEntity, string, int64) (entityRow, error){entityByKeyTx, entityByFoldTx} {
		e, err := find(ctx, tx, et, key, self)
		if err != nil {
			return 0, err
		}
		if e.id == 0 {
			continue
		}
		var col sql.NullString
		var names bool
		if err := tx.QueryRowContext(ctx, named, mbid, e.id).Scan(&col, &names); err != nil || names {
			return e.id, err
		}
		if err := dropFoldTx(ctx, tx, et, key); err != nil {
			return 0, err
		}
		if col.String == "" {
			continue
		}
		to := mbidKeyPrefix + normMBID(col.String)
		res, err := tx.ExecContext(ctx, "UPDATE OR IGNORE "+table+" SET match_key = ? WHERE id = ? AND match_key = ?", to, e.id, key)
		if err != nil {
			return 0, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 || et != model.MergeReleaseGroup {
			if err != nil {
				return 0, err
			}
			continue
		}
		// The keys of a group's albums, and their folds, begin with its own.
		from, to := heuristicAlbumKeyPrefix+key+"\x1f", heuristicAlbumKeyPrefix+to+"\x1f"
		for _, q := range []string{
			"UPDATE OR IGNORE album SET match_key = ?2 || substr(match_key, length(?1) + 1) WHERE release_group_id = ?3 AND substr(match_key, 1, length(?1)) = ?1",
			`UPDATE OR IGNORE entity_fold SET key = ?2 || substr(key, length(?1) + 1) WHERE entity_type = 'album' AND substr(key, 1, length(?1)) = ?1
				AND entity_pid IN (SELECT pid FROM album WHERE release_group_id = ?3)`,
		} {
			if _, err := tx.ExecContext(ctx, q, from, to, e.id); err != nil {
				return 0, err
			}
		}
	}
	return 0, nil
}

// onItsReleaseTx reports whether a track's own file names a release that leads to album, which
// is where a scan files it whatever its names and folder.
func onItsReleaseTx(ctx context.Context, tx *sql.Tx, itemID, album int64) (bool, error) {
	stated, err := trackPlace{}.statedTx(ctx, tx, itemID)
	if err != nil {
		return false, err
	}
	led, err := albumByReleaseIDTx(ctx, tx, stated.Release)
	return led != nil && led.id == album, err
}

// identifiedAlbumNamedTx finds the album keyed on a release id that has the title of key, an
// album key made of names, and a song whose names and folder make that key. It is nil for none.
// Such an album answers to no names, so giving a song beside it the same ones would otherwise
// start a second album of them.
func identifiedAlbumNamedTx(ctx context.Context, tx *sql.Tx, key string) (*rekeyAlbum, error) {
	title := identity.KeyTitle(key)
	if title == "" || albumKeyFolder(key) == "" {
		return nil, nil
	}
	type song struct{ item, album int64 }
	songs, err := func() ([]song, error) {
		rows, err := tx.QueryContext(ctx, `SELECT t.item_id, al.id, t.album, t.artist, t.album_artist, t.compilation, f.path FROM album al
			JOIN track t ON t.album_id = al.id AND t.album_held = 0 JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id
			WHERE al.title_joined_key = ? AND al.match_key LIKE 'mbid:%' ORDER BY al.id, t.item_id`, strings.ReplaceAll(title, " ", ""))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []song
		seen := map[[6]string]bool{}
		for rows.Next() {
			var s song
			var names [6]string
			var path []byte
			if err := rows.Scan(&s.item, &s.album, &names[0], &names[1], &names[2], &names[5], &path); err != nil {
				return nil, err
			}
			names[3], names[4] = filepath.Dir(string(path)), strconv.FormatInt(s.album, 10)
			if !seen[names] && identity.TitleKey(names[0]) == title {
				seen[names] = true
				out = append(out, s)
			}
		}
		return out, rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	for _, s := range songs {
		tr, _, place, err := loadTrackForEditTx(ctx, tx, s.item)
		if err != nil {
			return nil, err
		}
		keys, err := namedChainKeys(ctx, tx, tr, place)
		if err != nil {
			return nil, err
		}
		if _, same, err := oneKeyTx(ctx, tx, []string{key, keys.album}); err != nil {
			return nil, err
		} else if same {
			return loadRekeyAlbumTx(ctx, tx, s.album)
		}
	}
	return nil, nil
}

// owesReleaseStripTx reports whether a file is owed the strip of a release id it named.
func owesReleaseStripTx(ctx context.Context, tx *sql.Tx, fileID int64) (bool, error) {
	var owes bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ? AND tag_key IN (?, ?) AND strip <> '')`,
		fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedAlbumMBID, model.OwedReleaseGroupMBID).Scan(&owes)
	return owes, err
}

// keepsGroupIDTx reports whether a track's own file is to go on naming the release group it names.
func keepsGroupIDTx(ctx context.Context, tx *sql.Tx, itemID int64) (bool, error) {
	var owes bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM item_file jf JOIN file_diagnostic d ON d.file_id = jf.file_id
		WHERE jf.item_id = ? AND jf.role = 'primary' AND d.origin = ? AND d.code = ? AND d.tag_key = ? AND d.strip <> '')`,
		itemID, string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedReleaseGroupMBID).Scan(&owes)
	return !owes, err
}

// onLockedIDTx reports whether a track is on an album whose release id, or whose release group's, is
// locked.
func onLockedIDTx(ctx context.Context, tx *sql.Tx, itemID int64) (bool, error) {
	var locked bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM track t JOIN album al ON al.id = t.album_id JOIN entity_curation c ON c.field = 'mbid' AND c.locked = 1
			AND (c.entity_type = 'album' AND c.entity_id = al.id OR c.entity_type = 'release_group' AND c.entity_id = al.release_group_id)
		WHERE t.item_id = ?)`, itemID).Scan(&locked)
	return locked, err
}

// disownReleaseIDsTx takes from a scanned track the release ids its file names, where the put
// keeps an album title the file does not have (scanPrior) and they lead to an album of neither
// that title nor the track. The edit that gave the title took the track off that release, and
// the file has not been written since. It reports whether it did.
func disownReleaseIDsTx(ctx context.Context, tx *sql.Tx, prior *scanPrior, file model.Track, tr *model.Track, place trackPlace, preserveLocks bool) (bool, error) {
	title := identity.TitleKey(tr.Album)
	if prior == nil || releaseIDsOf(*tr) == (model.ReleaseIDs{}) || !prior.rows["album"].holds(preserveLocks) || title == identity.TitleKey(file.Album) {
		return false, nil
	}
	ids := releaseIDsOf(*tr)
	led, err := albumByIDsTx(ctx, tx, model.ReleaseIDs{Release: normMBID(ids.Release), Group: normMBID(ids.Group)}, place)
	if err != nil {
		return false, err
	}
	var album sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT album_id FROM track WHERE item_id = ?", prior.itemID).Scan(&album); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if led != nil && (led.id == album.Int64 || title == identity.TitleKey(led.title)) {
		return false, nil
	}
	tr.MBReleaseID, tr.MBReleaseGroupID = "", ""
	return true, nil
}

// releaseStripsFollowTx settles what a track's files owe of the release ids they name, once an
// edit or a read has filed it. A release id that leads to the album it is on stays, and with it
// the group's, but for the strip a clear of the group's own id owes, which names the id. One
// that leads elsewhere comes off, and the group's too unless it leads to the track's own. A file
// goes on owing an id somebody set on the album or the group while it names another.
func releaseStripsFollowTx(ctx context.Context, tx *sql.Tx, itemID int64, attr model.Attribution) error {
	files, err := owableItemFilesTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	var album, group sql.NullInt64
	var albumSet, groupSet string
	if err := tx.QueryRowContext(ctx, `SELECT t.album_id, al.release_group_id,
			CASE WHEN `+userIDSetOn("album", "al")+` THEN COALESCE(al.mbid, '') ELSE '' END,
			CASE WHEN `+userIDSetOn("release_group", "rg")+` THEN COALESCE(rg.mbid, '') ELSE '' END
		FROM track t LEFT JOIN album al ON al.id = t.album_id LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?`, itemID).Scan(&album, &group, &albumSet, &groupSet); err != nil {
		return err
	}
	for _, file := range files {
		ids, err := fileReleaseIDsTx(ctx, tx, file)
		if err != nil {
			return err
		}
		led, err := albumByReleaseIDTx(ctx, tx, ids.Release)
		if err != nil {
			return err
		}
		ledGroup := int64(0)
		if ids.Group != "" {
			if ledGroup, _, err = findReleaseGroupTx(ctx, tx, quietLog, mbidKeyPrefix+ids.Group); err != nil {
				return err
			}
		}
		onRelease := led != nil && led.id == album.Int64
		for _, id := range []struct {
			key, named, set string
			leads, follows  bool
		}{
			{model.OwedAlbumMBID, ids.Release, albumSet, onRelease, false},
			{model.OwedReleaseGroupMBID, ids.Group, groupSet, ledGroup != 0 && ledGroup == group.Int64, onRelease},
		} {
			switch {
			case id.named == "" || id.leads && id.set != "" && !strings.EqualFold(id.set, id.named):
				err = settleOwedStripsTx(ctx, tx, file, []string{id.key})
			case id.leads:
				err = settleTagWriteOwedTx(ctx, tx, file, []string{id.key})
			case id.follows:
				err = settleStripsTx(ctx, tx, file, []string{id.key}, "strip = '"+owedStripAll+"'")
			default:
				// A row that lists the id is a clear's, which gave it up by name.
				var owed model.OwedStrip
				if owed, err = owedStripTx(ctx, tx, file, id.key); err == nil && !slices.Contains(owed.Values, id.named) {
					err = noteOwedStripTx(ctx, tx, []int64{file}, id.key, model.OwedStrip{All: true}, attr)
				}
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// keyedByNames reports whether both albums are keyed by their names and folder. One keyed on a
// release id is where its files name that release.
func keyedByNames(prior, dest *rekeyAlbum) bool {
	return strings.HasPrefix(prior.key, heuristicAlbumKeyPrefix) && strings.HasPrefix(dest.key, heuristicAlbumKeyPrefix)
}

// heldIDTx is the id a drained album or release group holds against the one of the row its
// songs went to. Where a release id in their files took them there (restated), that is what
// they name now, and the id they named before stands against it only if somebody locked it, and
// the scan was not told to ignore that.
func heldIDTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, mbid sql.NullString, restated, ignoreLocks bool) (sql.NullString, error) {
	if !restated || strings.TrimSpace(mbid.String) == "" {
		return mbid, nil
	}
	if ignoreLocks {
		return sql.NullString{}, nil
	}
	locked, err := entityFieldLockedTx(ctx, tx, string(et), id, "mbid")
	if err != nil || locked {
		return mbid, err
	}
	return sql.NullString{}, nil
}

// namedIDTx is the id the one row left of prior and dest holds once a release id in the files
// has taken the songs of the first to the second: the one the files name now, which is dest's,
// and where they name none, the one a match or a person gave prior, which no file took back.
// An id prior had from its files alone goes with them.
func namedIDTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, prior int64, was, now sql.NullString) (string, error) {
	if id := normMBID(now.String); id != "" || normMBID(was.String) == "" {
		return id, nil
	}
	var given bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entity_curation WHERE entity_type = ?1 AND entity_id = ?2
		AND field = 'mbid' AND value = ?3 COLLATE NOCASE)`, string(et), prior, normMBID(was.String)).Scan(&given)
	if err != nil || !given {
		return "", err
	}
	return normMBID(was.String), nil
}

// restateIDTx gives an album or release group the id its songs' files name now (namedIDTx).
// What enrichment found for another id, its cover included, says nothing of this one and goes,
// and it looks again. So does a row naming who gave the one it replaces. A locked id stays as it
// is, unless a scan was told to ignore that, and then the row goes on locking the field with no
// value (retireProvenanceTx).
func restateIDTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, mbid string, ignoreLocks bool) error {
	if !ignoreLocks {
		if locked, err := entityFieldLockedTx(ctx, tx, string(et), id, "mbid"); err != nil || locked {
			return err
		}
	}
	const another = ` WHERE entity_type = ? AND entity_id = ? AND field = 'mbid' AND source <> 'tag' AND COALESCE(value, '') <> ? COLLATE NOCASE`
	if _, err := tx.ExecContext(ctx, "DELETE FROM entity_curation"+another+" AND locked = 0", string(et), id, mbid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE entity_curation SET source = 'tag', provider = NULL, value = NULL, found = 0, updated_at = ?"+another,
		nowNS(), string(et), id, mbid); err != nil {
		return err
	}
	var was string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(mbid, '') FROM "+string(et)+" WHERE id = ?", id).Scan(&was); err != nil || was == mbid {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE "+string(et)+" SET mbid = NULLIF(?, '') WHERE id = ?", mbid, id); err != nil {
		return err
	}
	// Nor is any file owed the one it replaces.
	if _, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic WHERE origin = ? AND code = ? AND tag_key = ? AND strip = '' AND file_id IN (
			SELECT jf.file_id FROM album al JOIN track t ON t.album_id = al.id JOIN item_file jf ON jf.item_id = t.item_id WHERE `+
		map[bool]string{true: "al.id", false: "al.release_group_id"}[et == model.MergeAlbum]+" = ?)",
		string(model.OriginEdit), string(model.DiagTagWriteOwed), string(et)+".mbid", id); err != nil {
		return err
	}
	if err := clearEntityMarkerTx(ctx, tx, string(et), id); err != nil {
		return err
	}
	if was != "" {
		return entityIDMovedTx(ctx, tx, et, id, mbid, model.Attribution{Source: model.SourceUser})
	}
	if et == model.MergeAlbum {
		return albumEvidenceLandedTx(ctx, tx, id)
	}
	// A group can have the date of one a pass matched it to and could not give it the id of, since
	// another holds that.
	if err := dropFoundTx(ctx, tx, et, id, mbid, model.Attribution{Source: model.SourceUser}); err != nil {
		return err
	}
	return deleteArtBackfillMarkerTx(ctx, tx, model.ArtReleaseGroup, id)
}
