package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds the tracks somebody put on an album by its pid (track.album_held). Neither the
// track's names nor its file say it is there, so the flag does: a read, a move, an organize and a
// return from the trash leave the track where it is (resolveAndLinkEntities), and a merge takes it
// along. A fold would do the same for every song of the track's folder with its names.
//
// A held track is a guest on the album while that has a live song of its own. What it states has no
// say in the album or its group then (votingMembers), it leads no clear (representativeQ), and it
// neither holds the album back nor takes it along when the album's own songs go to another row
// (ownSongsGoneTx, takesReleaseTx) or folder (albumFollowsFileTx). It makes no fold and keeps none
// (foldSongsTx, namingSongsTx), and an edit of it moves no entity but its artists. The album in turn
// lends its file the ids that its own files name, which come off with the hold, and gives one that goes
// by another title nothing else (ownTitled).
//
// It counts as a song of the album when an edit takes the album's own songs away. The album is renamed in
// place by an edit that names every song on it, the guests too, and by one of the guests alone where it
// has no others (leftToTx). By any other the songs edited leave,
// and with the last of its own gone the album is left to its guests as it is, with its star, its cover
// and its ids: they say its year and other values from then on, and one of their files lends the next
// song put there its release (leftReleaseIDs). Another program that writes other names or another release
// into its own files takes the album along, guests and all.
//
// It is let go by an edit that says so (takeOffAlbumTx) or gives it an album title of its own, and
// by a read that finds its file to name another release than it did.

const (
	ownSiblingOn = `EXISTS (SELECT 1 FROM track vt JOIN playable_item vi ON vi.id = vt.item_id AND vi.state <> 'archived'
		WHERE vt.album_held = 0 AND vt.album_id = `

	// ownSibling is true of a track t whose album has a live track that is not held there.
	ownSibling = ownSiblingOn + `t.album_id)`

	// guestTrack is true of a track t held on an album that has songs of its own.
	guestTrack = `(t.album_held = 1 AND ` + ownSibling + `)`

	// heldGuest is guestTrack of a track ht.
	heldGuest = `(ht.album_held = 1 AND ` + ownSiblingOn + `ht.album_id))`

	// ownTitled is true of a track t held on an album whose title is neither that one's nor one of a song of
	// the album's own. It goes by that title again once it is off, so what an edit or a lookup says of the
	// album is not written in its file, also where it is the only song left there.
	ownTitled = `(t.album_held = 1 AND NOT EXISTS (SELECT 1 FROM album ta WHERE ta.id = t.album_id AND wb_title_key(ta.title) = wb_title_key(t.album))
		AND NOT EXISTS (SELECT 1 FROM track tt WHERE tt.album_id = t.album_id AND tt.album_held = 0 AND wb_title_key(tt.album) = wb_title_key(t.album)))`
)

// heldTrackTx reports whether a track is held on its album, and whether it is a guest there.
func heldTrackTx(ctx context.Context, tx *sql.Tx, itemID int64) (held, guest bool, err error) {
	err = tx.QueryRowContext(ctx, "SELECT t.album_held, "+guestTrack+" FROM track t WHERE t.item_id = ? AND t.album_id IS NOT NULL", itemID).Scan(&held, &guest)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return held, guest, err
}

// holdsSongsTx reports whether somebody put a live song on an album.
func holdsSongsTx(ctx context.Context, tx *sql.Tx, albumID int64) (holds bool, err error) {
	return holdsOthersTx(ctx, tx, albumID, nil)
}

// holdsOthersTx is holdsSongsTx for a song that is none of named, the items an edit names.
func holdsOthersTx(ctx context.Context, tx *sql.Tx, albumID int64, named []int64) (holds bool, err error) {
	songs, err := queryInt64sTx(ctx, tx, "SELECT t.item_id FROM track t "+liveMembers+" WHERE t.album_id = ? AND t.album_held = 1", albumID)
	return slices.ContainsFunc(songs, func(id int64) bool { return !slices.Contains(named, id) }), err
}

// leftToOthersTx reports whether an album stays with the songs on it that are none of named, the items
// an edit names, when one it gives the names of now leaves. A song somebody put there keeps it whatever
// the names. One that a merge or an organize has there does unless a song left goes by those names
// itself, so that giving one half of a merged album the names of the other parts nothing.
func leftToOthersTx(ctx context.Context, tx *sql.Tx, albumID int64, named []int64, now model.Track, place trackPlace) (bool, error) {
	if holds, err := holdsOthersTx(ctx, tx, albumID, named); err != nil || holds {
		return holds, err
	}
	// One song of each set of names answers for the rest.
	songs, err := queryInt64sTx(ctx, tx, "SELECT MIN(t.item_id) FROM track t "+liveMembers+` WHERE t.album_id = ? AND t.item_id NOT IN `+inArray+`
		GROUP BY t.album, t.artist, t.album_artist, t.compilation`, albumID, idArray(named))
	if err != nil || len(songs) == 0 {
		return false, err
	}
	to, err := namedChainKeys(ctx, tx, now, place)
	if err != nil {
		return false, err
	}
	for _, song := range songs {
		tr, _, at, err := loadTrackForEditTx(ctx, tx, song)
		if err != nil {
			return false, err
		}
		its, err := namedChainKeys(ctx, tx, tr, at)
		if err != nil {
			return false, err
		}
		if _, same, err := oneKeyTx(ctx, tx, []string{to.group, its.group}); err != nil || same && to.group != "" {
			return false, err
		}
	}
	return true, nil
}

// checkAlbumTarget refuses a target that says two things.
func checkAlbumTarget(t model.AlbumTarget, op string) error {
	if t.On != "" && t.Off {
		return waxerr.New(waxerr.CodeInvalid, op, "an edit puts a track on an album or takes it off one, not both")
	}
	return nil
}

// targetAlbumTx finds the album a track is to go on, which has to be in the track's library.
func targetAlbumTx(ctx context.Context, tx *sql.Tx, itemID int64, album model.PID, op string) (int64, error) {
	id, err := entityIDByPID(ctx, tx, "album", album, op)
	if err != nil {
		return 0, err
	}
	// Where a track's file is, or was until it went to the trash.
	const libraries = `SELECT f.library_id FROM track t JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id WHERE `
	const trashed = ` UNION SELECT tr.library_id FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN trash_item ti ON ti.item_pid = pi.pid
		JOIN trash tr ON tr.id = ti.trash_id AND tr.restored_at IS NULL AND tr.library_id IS NOT NULL WHERE `
	var apart bool
	if err := tx.QueryRowContext(ctx, `WITH mine(lib) AS (`+libraries+`t.item_id = ?1`+trashed+`t.item_id = ?1), its(lib) AS (`+libraries+`t.album_id = ?2`+trashed+`t.album_id = ?2)
		SELECT EXISTS (SELECT 1 FROM mine) AND EXISTS (SELECT 1 FROM its) AND NOT EXISTS (SELECT 1 FROM mine JOIN its USING (lib))`, itemID, id).Scan(&apart); err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if apart {
		return 0, waxerr.New(waxerr.CodeInvalid, op, "album "+string(album)+" is in another library than the track").WithReason(model.ReasonAlbumOtherLibrary)
	}
	return id, nil
}

// belongsTx reports whether a scan of a track's file as the catalog has it files it on the album
// albumID by an id it names or by its own names, and by no fold.
func belongsTx(ctx context.Context, tx *sql.Tx, itemID, albumID int64) (bool, error) {
	tr, _, place, err := loadTrackForEditTx(ctx, tx, itemID)
	if err != nil {
		return false, err
	}
	ids, err := statedReleaseIDsTx(ctx, tx, itemID)
	if err != nil {
		return false, err
	}
	tr.MBReleaseID, tr.MBReleaseGroupID = ids.Release, ids.Group
	keys, err := albumChainKeys(ctx, tx, tr, place)
	if err != nil || keys.album == "" {
		return false, err
	}
	led, how, err := albumLedTx(ctx, tx, quietLog, keys, 0, onGroup|onKey|onFold|onSpelling|onID)
	return led.id == albumID && how != ledFold, err
}

// ownIDTx is the id by which a file that names ids has its song elsewhere than on the album albumID:
// the release, or with none the release group. It is "" for one that leads there.
func ownIDTx(ctx context.Context, tx *sql.Tx, ids model.ReleaseIDs, albumID int64) (string, error) {
	if ids.Release != "" {
		if led, err := albumByReleaseIDTx(ctx, tx, ids.Release); err != nil || led != nil && led.id == albumID {
			return "", err
		}
		return ids.Release, nil
	}
	var group int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(release_group_id, 0) FROM album WHERE id = ?", albumID).Scan(&group); err != nil {
		return "", err
	}
	if led, err := namesGroupTx(ctx, tx, ids, group); err != nil || led {
		return "", err
	}
	return ids.Group, nil
}

// oweHeldTx has the songs held on the album a track is on owe what its own files name by now, once a
// read has found one of those to name other ids.
func oweHeldTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	held, err := queryInt64sTx(ctx, tx, "SELECT ht.item_id FROM track t JOIN track ht ON ht.album_id = t.album_id AND ht.album_held = 1 WHERE t.item_id = ? AND t.album_held = 0", itemID)
	if err != nil || len(held) == 0 {
		return err
	}
	var album model.PID
	if err := tx.QueryRowContext(ctx, "SELECT al.pid FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).Scan(&album); err != nil {
		return err
	}
	ids, err := ownReleaseIDs(ctx, tx, album)
	if err != nil {
		return err
	}
	for _, song := range held {
		if err := oweIDsTx(ctx, tx, song, 0, ids); err != nil {
			return err
		}
	}
	return nil
}

// guestsGiveUpTx has the songs held on the album a track took along with it (takeAlongTx) give up what
// that lent their files of the release it is off, and owe what its own files name now.
func guestsGiveUpTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	guests, err := queryInt64sTx(ctx, tx, `SELECT ht.item_id FROM track t JOIN track ht ON ht.album_id = t.album_id AND ht.album_held = 1
		WHERE t.item_id = ? AND t.album_held = 0 ORDER BY ht.item_id`, itemID)
	if err != nil {
		return err
	}
	for _, song := range guests {
		if err := dropMootIDsOwedTx(ctx, tx, song); err != nil {
			return err
		}
		if err := releaseStripsFollowTx(ctx, tx, song, model.Attribution{Source: model.SourceUser}); err != nil {
			return err
		}
		if err := appendItemUpdateTx(ctx, tx, song); err != nil {
			return err
		}
	}
	return oweHeldTx(ctx, tx, itemID)
}

// GuestFiles returns the files of the songs held on the album an item is on, which it may have brought
// there with it (takeAlongTx). What those owe the strip of is what an album lent them, and comes off
// with what the item's own do. A file that names the release its song came with is not among them.
func (s *Store) GuestFiles(ctx context.Context, itemPID model.PID) ([]model.ItemFileRef, error) {
	const op = "store.GuestFiles"
	rows, err := s.rdb().QueryContext(ctx, `SELECT f.pid, f.path, f.display_path, jf.position, jf.role, `+fileFactCols+`
		FROM playable_item pi JOIN track t ON t.item_id = pi.id AND t.album_held = 0
		JOIN track ht ON ht.album_id = t.album_id AND ht.album_held = 1
		JOIN item_file jf ON jf.item_id = ht.item_id JOIN file f ON f.id = jf.file_id
		WHERE pi.pid = ? AND (ht.held_own_id = '' OR ht.held_own_id <> COALESCE(NULLIF(f.release_mbid, ''), f.release_group_mbid))
		ORDER BY ht.item_id, f.id`, string(itemPID))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.ItemFileRef
	for rows.Next() {
		var ref model.ItemFileRef
		if err := rows.Scan(append([]any{&ref.FilePID, &ref.Path, &ref.DisplayPath, &ref.Position, &ref.Role}, fileFactDests(&ref)...)...); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, ref)
	}
	return out, waxerr.Wrap(waxerr.CodeIO, op, rows.Err())
}

// GuestsAmong returns the files of those of items that are guests on their album, or held there under an
// album title of their own (ownTitled), each with whether its song goes by such a title. A file that a song of the album's own plays too
// is that one's.
func (s *Store) GuestsAmong(ctx context.Context, items []model.PID) (map[model.PID]bool, error) {
	const op = "store.GuestsAmong"
	out := map[model.PID]bool{}
	err := chunkSlice(uniquePIDs(items), idBatchSize, func(chunk []model.PID) error {
		rows, err := s.rdb().QueryContext(ctx, `SELECT f.pid, `+ownTitled+` FROM playable_item pi JOIN track t ON t.item_id = pi.id
			JOIN item_file jf ON jf.item_id = pi.id JOIN file f ON f.id = jf.file_id
			WHERE pi.pid IN `+inArray+` AND (`+guestTrack+` OR `+ownTitled+`) AND NOT EXISTS (SELECT 1 FROM item_file oj JOIN track ot ON ot.item_id = oj.item_id
				WHERE oj.file_id = f.id AND ot.album_id = t.album_id AND ot.album_held = 0)`, pidArray(chunk))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pid string
			var apart bool
			if err := rows.Scan(&pid, &apart); err != nil {
				return err
			}
			out[model.PID(pid)] = apart
		}
		return rows.Err()
	})
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// placeTx puts the track of an entry on the album the entry names, ahead of its fields. One that is
// there by its own names or ids stays its own song, which the renames that a batch makes count it as,
// and its fields leave it there (staysHeldTx). It is held where they turn out to lead elsewhere
// (settlePlacedTx).
func placeTx(ctx context.Context, tx *sql.Tx, log logger, e *editEntry, affected *affectedRollups, op string) error {
	album, err := targetAlbumTx(ctx, tx, e.itemID, e.album.On, op)
	if err != nil {
		return err
	}
	var own bool
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(album_id, 0) = ? AND album_held = 0 FROM track WHERE item_id = ?", album, e.itemID).Scan(&own); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if own {
		if own, err = belongsTx(ctx, tx, e.itemID, album); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if !own {
		return waxerr.Wrap(waxerr.CodeIO, op, putOnAlbumTx(ctx, tx, log, e.itemID, album, affected))
	}
	e.owns = album
	return nil
}

// settlePlacedTx holds an own song of the album its entry put it on there, if the names it has now lead
// elsewhere.
func settlePlacedTx(ctx context.Context, tx *sql.Tx, log logger, e editEntry, affected *affectedRollups) error {
	if e.owns == 0 {
		return nil
	}
	if belongs, err := belongsTx(ctx, tx, e.itemID, e.owns); err != nil {
		return err
	} else if !belongs {
		return putOnAlbumTx(ctx, tx, log, e.itemID, e.owns, affected)
	}
	return oweOwnIDsTx(ctx, tx, e.itemID, 0)
}

// putOnAlbumTx holds a track on an album, whatever its names and its file say. The album it was on
// is left as it is, without a song. Its files owe the ids the album's own files name, and the strip
// of any other release's.
func putOnAlbumTx(ctx context.Context, tx *sql.Tx, log logger, itemID, albumID int64, affected *affectedRollups) error {
	var prior sql.NullInt64
	var known bool
	var own string
	if err := tx.QueryRowContext(ctx, "SELECT album_id, album_held = 1 OR ids_off = 1, held_own_id FROM track WHERE item_id = ?", itemID).Scan(&prior, &known, &own); err != nil {
		return err
	}
	if !known {
		// One held already may name by now what it was lent there.
		ids, err := lastNamedIDsTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if own, err = ownIDTx(ctx, tx, ids, albumID); err != nil {
			return err
		}
	}
	if err := affected.collect(ctx, tx, itemID); err != nil {
		return err
	}
	if err := affected.watchAlbum(ctx, tx, albumID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE track SET held_at = CASE WHEN album_held = 1 AND album_id = ?1 THEN held_at ELSE ?4 END,
		album_id = ?1, album_held = 1, held_own_id = ?2, held_key = '', ids_off = 0 WHERE item_id = ?3`, albumID, own, itemID, nowNS()); err != nil {
		return err
	}
	if prior.Int64 != albumID {
		// The ids lent by an album it was held on are that one's.
		if err := deleteOwedTx(ctx, tx, "strip = '' AND file_id IN (SELECT file_id FROM item_file WHERE item_id = ?)", itemID,
			[]string{model.OwedAlbumMBID, model.OwedReleaseGroupMBID}); err != nil {
			return err
		}
		if err := oweItemStripsTx(ctx, tx, itemID, 0); err != nil {
			return err
		}
		if prior.Valid {
			if err := dropLeftEntityOwedTx(ctx, tx, itemID, "album", prior, albumID); err != nil {
				return err
			}
		}
		if err := idsFollowMoveTx(ctx, tx, itemID, prior); err != nil {
			return err
		}
	}
	// Neither answers for the song any longer, and it may have been what stated the title of one.
	for _, id := range []int64{prior.Int64, albumID} {
		if id == 0 {
			continue
		}
		if err := titleFollowsRestTx(ctx, tx, log, id, affected); err != nil {
			return err
		}
		if err := dropNamedFoldsTx(ctx, tx, id, "", affected); err != nil {
			return err
		}
	}
	if err := dropMootIDsOwedTx(ctx, tx, itemID); err != nil {
		return err
	}
	if err := releaseStripsFollowTx(ctx, tx, itemID, model.Attribution{Source: model.SourceUser}); err != nil {
		return err
	}
	if err := oweOwnIDsTx(ctx, tx, itemID, 0); err != nil {
		return err
	}
	return affected.collect(ctx, tx, itemID)
}

// takeOffAlbumTx takes a track off the album it is held on, or that an id ties it to as a detach
// does. One its own names, or a merge, have where it is stays there.
func takeOffAlbumTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, pid model.PID, affected *affectedRollups) error {
	if held, _, err := heldTrackTx(ctx, tx, itemID); err != nil {
		return err
	} else if held {
		return letGoTx(ctx, tx, log, itemID, affected)
	}
	err := detachTx(ctx, tx, log, itemID, false, &model.DetachReport{ItemPID: pid})
	if waxerr.ReasonOf(err) == model.ReasonDetachUnmoved {
		return err // it has written by then
	}
	if _, refused := errors.AsType[*model.DetachRefusal](err); refused {
		return nil
	}
	return err
}

// letGoTx files a held track by its names and folder, which may be on the album it was held on. The
// ids in its files that lead to that album come off them. A release of its own that the album had
// set aside stays, and takes the track back.
func letGoTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, affected *affectedRollups) error {
	var albumID, groupID int64
	var own string
	if err := tx.QueryRowContext(ctx, "SELECT al.id, COALESCE(al.release_group_id, 0), t.held_own_id FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).
		Scan(&albumID, &groupID, &own); err != nil {
		return err
	}
	tr, _, place, err := loadTrackForEditTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	aside, err := setAsideIDsTx(ctx, tx, itemID, albumID, place)
	if err != nil {
		return err
	}
	files, err := owableItemFilesTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	var named map[int64][]string
	if aside == (model.ReleaseIDs{}) {
		if named, err = namingGroupTx(ctx, tx, groupID, files); err != nil {
			return err
		}
	}
	// What the files owed of the album's ids goes with it. The move owes them those of the next.
	if err := deleteOwedTx(ctx, tx, "strip = '' AND file_id IN "+inArray, idArray(files), []string{model.OwedAlbumMBID, model.OwedReleaseGroupMBID}); err != nil {
		return err
	}
	if err := affected.collect(ctx, tx, itemID); err != nil {
		return err
	}
	tr.MBReleaseID, tr.MBReleaseGroupID = aside.Release, aside.Group
	if _, err := resolveAndLinkEntities(ctx, tx, log, resolveIn{itemID: itemID, tr: tr, place: place, leaves: true}, affected); err != nil {
		return err
	}
	if err := releaseStripsFollowTx(ctx, tx, itemID, model.Attribution{Source: model.SourceUser}); err != nil {
		return err
	}
	var now sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT album_id FROM track WHERE item_id = ?", itemID).Scan(&now); err != nil {
		return err
	}
	if now.Int64 != albumID {
		if err := oweGroupStripTx(ctx, tx, named); err != nil {
			return err
		}
	}
	if err := giveUpIDsTx(ctx, tx, itemID, own); err != nil {
		return err
	}
	return affected.collect(ctx, tx, itemID)
}

// giveUpIDsTx has a track just taken off its album whose file is in the trash give up the ids that
// named once it is back, but for own, a release of its own (dropLeftIDsTx). A file on hand owes their
// strip instead.
func giveUpIDsTx(ctx context.Context, tx *sql.Tx, itemID int64, own string) error {
	_, err := tx.ExecContext(ctx, `UPDATE track SET ids_off = 1, held_own_id = ? WHERE item_id = ?
		AND NOT EXISTS (SELECT 1 FROM item_file jf WHERE jf.item_id = track.item_id AND jf.role = 'primary')`, own, itemID)
	return err
}

// dropLeftIDsTx takes from a scanned track, whose file is back, the release ids it was to give up
// (giveUpIDsTx), and reports whether it did. Another release in a new copy of the track is none of those.
func dropLeftIDsTx(ctx context.Context, tx *sql.Tx, prior *scanPrior, tr *model.Track) (bool, error) {
	if prior == nil || releaseIDsOf(*tr) == (model.ReleaseIDs{}) {
		return false, nil
	}
	var off bool
	var own string
	err := tx.QueryRowContext(ctx, "SELECT ids_off, held_own_id FROM track WHERE item_id = ?", prior.itemID).Scan(&off, &own)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !off {
		return false, err
	}
	last, err := lastNamedIDsTx(ctx, tx, prior.itemID)
	if err != nil {
		return false, err
	}
	names := cmp.Or(normMBID(tr.MBReleaseID), normMBID(tr.MBReleaseGroupID))
	if names == own || names != cmp.Or(last.Release, last.Group) {
		return false, nil
	}
	tr.MBReleaseID, tr.MBReleaseGroupID = "", ""
	return true, nil
}

// takeHeldAlongTx has the songs that a merge took from an album go back to it, once a song that went
// the same way has made it anew: the one of key from, whose fold an unfold has forgotten.
func takeHeldAlongTx(ctx context.Context, tx *sql.Tx, log logger, from, to int64, affected *affectedRollups) error {
	songs, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM track WHERE album_id = ? AND album_held = 1 AND held_key = (SELECT match_key FROM album WHERE id = ?) ORDER BY item_id", from, to)
	if err != nil {
		return err
	}
	for _, song := range songs {
		if err := putOnAlbumTx(ctx, tx, log, song, to, affected); err != nil {
			return err
		}
		if err := appendItemUpdateTx(ctx, tx, song); err != nil {
			return err
		}
	}
	return nil
}

// heldStaysFoldedTx is staysFoldedTx for a track that was filed as from. Where no other song makes the
// key it went by any longer, the songs that a merge took along from the album of that key (track.held_key)
// go by the one it makes now, as an unfold gives them back by it.
func heldStaysFoldedTx(ctx context.Context, tx *sql.Tx, itemID int64, from filing, k chainKeys, title string, place trackPlace) (bool, error) {
	stays, err := staysFoldedTx(ctx, tx, itemID, from.title, k, title, place)
	if err != nil || !stays || from.foldKey == k.album {
		return stays, err
	}
	var album int64
	err = tx.QueryRowContext(ctx, `SELECT t.album_id FROM track t WHERE t.item_id = ?
		AND EXISTS (SELECT 1 FROM track ht WHERE ht.album_id = t.album_id AND ht.album_held = 1 AND ht.held_key = ?)`, itemID, from.foldKey).Scan(&album)
	if errors.Is(err, sql.ErrNoRows) {
		return stays, nil
	}
	if err != nil {
		return stays, err
	}
	songs, err := foldSongsTx(ctx, tx, album)
	if err != nil {
		return stays, err
	}
	for _, s := range songs {
		if s.item == itemID {
			continue
		}
		if makes, err := s.makesTx(ctx, tx, from.foldKey); err != nil || makes {
			return stays, err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE track SET held_key = ? WHERE album_id = ? AND album_held = 1 AND held_key = ?", k.album, album, from.foldKey)
	return stays, err
}

// staysHeldTx reports whether a track that was filed as from stays on its album under an album title
// whatever its names lead to: one held there under the title it had or the album's, and any in an edit
// that puts it there.
func staysHeldTx(ctx context.Context, tx *sql.Tx, itemID int64, from filing, title string) (bool, error) {
	if !from.held || from.put {
		return from.put, nil
	}
	var album string
	if err := tx.QueryRowContext(ctx, "SELECT al.title FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).Scan(&album); err != nil {
		return false, err
	}
	key := identity.TitleKey(title)
	return key == from.title || key == identity.TitleKey(album), nil
}

// ownReleaseIDs is the release and the release group that an album's own files name: the release the
// album holds or is keyed on, or for an album with none the first any names, and the group where it
// leads to the album's. An id that is in none of them, as a guessed edition's or one yet to be
// written, is not among them, nor is another release's, as that of songs merged into the album, or one
// that somebody has locked the album or the group against.
func ownReleaseIDs(ctx context.Context, tx *sql.Tx, album model.PID) (model.ReleaseIDs, error) {
	songs, err := namingSongsTx(ctx, tx, album)
	if err != nil {
		return model.ReleaseIDs{}, err
	}
	if len(songs) == 0 {
		return leftReleaseIDs(ctx, tx, album)
	}
	var key string
	var group int64
	var holds, groupHolds lockedID
	if err := tx.QueryRowContext(ctx, "SELECT al.match_key, COALESCE(al.release_group_id, 0), "+lockedIDCols+` FROM album al
		LEFT JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?`, string(album)).
		Scan(&key, &group, &holds.id, &holds.locked, &groupHolds.id, &groupHolds.locked); err != nil {
		return model.ReleaseIDs{}, err
	}
	var ids model.ReleaseIDs
	best := -1
	known := holds.id != "" || strings.HasPrefix(key, mbidKeyPrefix)
	for _, s := range songs {
		rank := 0
		switch {
		case s.ids.Release == "":
		case s.ids.Release == normMBID(holds.id) || mbidKeyPrefix+s.ids.Release == key:
			rank = 4
		case known:
			continue
		default:
			rank = 2
		}
		if s.ids.Group != "" {
			rank++
		}
		if rank > best {
			best, ids = rank, s.ids
		}
	}
	led, err := namesGroupTx(ctx, tx, ids, group)
	if !led || groupHolds.locked && ids.Group != normMBID(groupHolds.id) {
		ids.Group = ""
	}
	if holds.locked && ids.Release != normMBID(holds.id) {
		ids.Release = ""
	}
	return ids, err
}

// leftReleaseIDs is ownReleaseIDs for an album left to the songs put on it: the release it holds and its
// group's id, where one of their files names them or was lent them and is yet to be written.
func leftReleaseIDs(ctx context.Context, tx *sql.Tx, album model.PID) (ids model.ReleaseIDs, err error) {
	const owes = ` OR EXISTS (SELECT 1 FROM file_diagnostic d WHERE d.file_id = f.id AND d.origin = 'edit' AND d.code = 'tag_write_owed' AND d.strip = '' AND d.tag_key = `
	err = tx.QueryRowContext(ctx, `SELECT lower(al.mbid), CASE WHEN f.release_group_mbid = rg.mbid COLLATE NOCASE`+owes+`?1) THEN lower(COALESCE(rg.mbid, '')) ELSE '' END AS in_group
		FROM album al LEFT JOIN release_group rg ON rg.id = al.release_group_id
		JOIN track t ON t.album_id = al.id AND t.album_held = 1 `+liveMembers+`
		JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id
		WHERE al.pid = ?3 AND al.mbid <> '' AND (f.release_mbid = al.mbid COLLATE NOCASE`+owes+`?2)) AND NOT `+ownSiblingOn+`al.id)
		ORDER BY in_group = '', t.item_id LIMIT 1`, model.OwedReleaseGroupMBID, model.OwedAlbumMBID, string(album)).Scan(&ids.Release, &ids.Group)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return ids, err
}

// oweOwnIDsTx has a track's files owe the ids its album's own files name (ownReleaseIDs), where
// they name others or none. fileID, here and in oweIDsTx, is the one a scan is putting, which has
// no edge to the item yet, and 0 otherwise.
func oweOwnIDsTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64) error {
	var album model.PID
	if err := tx.QueryRowContext(ctx, "SELECT al.pid FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).Scan(&album); err != nil {
		return err
	}
	ids, err := ownReleaseIDs(ctx, tx, album)
	if err != nil {
		return err
	}
	return oweIDsTx(ctx, tx, itemID, fileID, ids)
}

// oweIDsTx has a track's files owe those of ids that they do not name.
func oweIDsTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64, ids model.ReleaseIDs) error {
	if ids == (model.ReleaseIDs{}) {
		return nil
	}
	files, err := owableItemFilesTx(ctx, tx, itemID)
	if fileID != 0 {
		files, err = queryInt64sTx(ctx, tx, "SELECT f.id FROM file f WHERE f.id = ? AND NOT "+fileSharedOrVirtualExpr, fileID)
	}
	if err != nil {
		return err
	}
	for _, f := range files {
		names, err := fileReleaseIDsTx(ctx, tx, f)
		if err != nil {
			return err
		}
		var keys []string
		if ids.Release != "" && names.Release != ids.Release {
			keys = append(keys, model.OwedAlbumMBID)
		}
		if ids.Group != "" && names.Group != ids.Group {
			keys = append(keys, model.OwedReleaseGroupMBID)
		}
		if err := noteOwedTx(ctx, tx, []int64{f}, keys, model.Attribution{Source: model.SourceUser}); err != nil {
			return err
		}
	}
	return nil
}

// AlbumFileIDs returns the ids that the own files of the album an item is on name, which a write-back
// puts in the files of a song put there. It is none for an item on no album.
func (s *Store) AlbumFileIDs(ctx context.Context, itemPID model.PID) (model.ReleaseIDs, error) {
	const op = "store.AlbumFileIDs"
	tx, err := s.rdb().BeginTx(ctx, nil)
	if err != nil {
		return model.ReleaseIDs{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer func() { _ = tx.Rollback() }()
	var album model.PID
	err = tx.QueryRowContext(ctx, `SELECT al.pid FROM playable_item pi JOIN track t ON t.item_id = pi.id JOIN album al ON al.id = t.album_id
		WHERE pi.pid = ?`, string(itemPID)).Scan(&album)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ReleaseIDs{}, nil
	}
	var ids model.ReleaseIDs
	if err == nil {
		ids, err = ownReleaseIDs(ctx, tx, album)
	}
	return ids, waxerr.Wrap(waxerr.CodeIO, op, err)
}
