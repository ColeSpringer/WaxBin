package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// A heuristic album key names the folder the album's files sit in, which is how a scan tells
// two editions apart and how a song finds the album it belongs to. A scan that finds files
// elsewhere re-keys their album as it reads them (scanreconcile.go), unless a release id in
// them or a fold leads it to the album all the same. Then, and where files move through the
// catalog unread, the key itself is moved: on the folder they left, the next song read again or
// added there would find no album and start another. The songs an album holds by a fold, those
// merged into it above all, are keyed by nothing else, so their folds follow every move and
// every change of name that leaves them on it (staysFoldedTx). A song whose file names a release
// group and no release needs no fold while the album is that group's and answers for the song's
// folder (albumOfGroupTx), and one of the id itself once it is not (foldGroupedTx).
//
// An album that holds a release id is one album wherever its files are. Those naming the id lead
// to it from any folder, so the ones that do not are kept on it too when they are moved by hand
// (movedOnlyTx), and the key or a fold follows them as for an organize.

// albumFollowsFileTx has the album of a track answer to the folder its file has just gone to,
// from one path to another. The key names a folder the album has files in, so it stays while
// any is left there and moves on with the last of them. Another folder that holds some of them
// is folded into the album as a merge would leave it, and forgotten once they leave it. A song
// put in a folder another album is keyed on, as later songs of an album are when they are
// organized in beside the rest, is that album's unless its file names a release this one has,
// and the last of them makes the two one unless they are different releases.
func albumFollowsFileTx(ctx context.Context, tx *sql.Tx, log logger, fileID int64, from, to []byte) error {
	songs, err := queryInt64sTx(ctx, tx, `SELECT t.item_id FROM item_file jf JOIN track t ON t.item_id = jf.item_id
		WHERE jf.file_id = ? AND jf.role = 'primary' AND t.album_id IS NOT NULL AND NOT `+guestTrack+` ORDER BY t.item_id`, fileID)
	if err != nil || len(songs) == 0 {
		return err
	}
	m, err := albumMoveTx(ctx, tx, fileID, from, to)
	if err != nil || m.from == m.to || m.to == "" {
		return err
	}
	for _, song := range songs {
		if err := m.followTx(ctx, tx, log, song); err != nil {
			return err
		}
	}
	return settleFiledTx(ctx, tx, log, m.affected, nowNS())
}

// albumMove is a file's move from oldPath to newPath in the library at root, between the two
// album folders whose match keys are from and to. sp is how a fold of the new one is spelled,
// less its title.
type albumMove struct {
	root, from, to   string
	oldPath, newPath []byte
	sp               foldSpelling
	affected         *affectedRollups
}

// albumMoveTx is the move of a file from one path to another.
func albumMoveTx(ctx context.Context, tx *sql.Tx, fileID int64, from, to []byte) (*albumMove, error) {
	var libID int64
	var root []byte
	if err := tx.QueryRowContext(ctx, "SELECT l.id, l.root FROM file f JOIN library l ON l.id = f.library_id WHERE f.id = ?", fileID).
		Scan(&libID, &root); err != nil {
		return nil, err
	}
	m := &albumMove{root: string(root), oldPath: from, newPath: to, affected: newAffectedRollups()}
	m.from, m.to = m.folder(string(from)), m.folder(string(to))
	m.sp = foldSpellingAt(foldSpelling{}, m.root, string(to), libID)
	return m, nil
}

// folder is the match key of the folder that keys the album of a file at path.
func (m *albumMove) folder(path string) string {
	return identity.MatchKey(identity.AlbumFolder(m.root, path))
}

// followTx has the album of one song follow the move, which may make it one with another. No
// album the song was or is on answers any longer for a folder that the last of its files left.
func (m *albumMove) followTx(ctx context.Context, tx *sql.Tx, log logger, song int64) error {
	var id, now sql.NullInt64
	const on = "SELECT album_id FROM track WHERE item_id = ?"
	if err := tx.QueryRowContext(ctx, on, song).Scan(&id); err != nil {
		return err
	}
	al, err := loadRekeyAlbumTx(ctx, tx, id.Int64)
	if err != nil || al == nil {
		return err
	}
	if err := m.takeKeyTx(ctx, tx, log, al, song); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, on, song).Scan(&now); err != nil {
		return err
	}
	if now != id {
		if err := m.leaveTx(ctx, tx, now.Int64); err != nil {
			return err
		}
	}
	return m.leaveTx(ctx, tx, id.Int64)
}

// takeKeyTx has the album al answer to the folder a song of it went to: by its key once it has
// no file left where that says, and until then by a fold.
func (m *albumMove) takeKeyTx(ctx context.Context, tx *sql.Tx, log logger, al *rekeyAlbum, song int64) error {
	held := albumKeyFolder(al.key)
	own := strings.TrimSuffix(al.key, held)
	names, err := m.namesTx(ctx, tx, al, own, song)
	if err != nil {
		return err
	}
	pinned, _, err := heldTrackTx(ctx, tx, song)
	if err != nil {
		return err
	}
	if pinned && held != "" {
		names = own // of an album all of whose songs are held, whose key they take along
	}
	stays := held == "" // keyed on its release id, which no move changes
	if !stays {
		if stays, err = m.holdsFileTx(ctx, tx, al.id, held); err != nil {
			return err
		}
	}
	key, follows := names+m.to, names == own
	var folded entityRow
	if names != "" {
		if folded, err = entityByFoldTx(ctx, tx, model.MergeAlbum, key, 0); err != nil {
			return err
		}
	}
	if names != "" && key != al.key && folded.id != al.id {
		holder, err := keyHolderTx(ctx, tx, model.MergeAlbum, key, al.id)
		if err != nil {
			return err
		}
		if holder != "" && pinned {
			return nil
		}
		if holder == "" && (stays || !follows) {
			m.sp.name = al.title
			if !follows {
				if err := tx.QueryRowContext(ctx, "SELECT album FROM track WHERE item_id = ?", song).Scan(&m.sp.name); err != nil {
					return err
				}
			}
			if err := writeFoldTx(ctx, tx, model.MergeAlbum, key, model.PID(al.pid), m.sp, keyNamesID(key)); err != nil {
				return err
			}
		}
		if holder != "" {
			// The folder is another album's, whose own the song is there unless its file names
			// this one's release. It may be the last this one had, which the reconcile has then
			// made one with it.
			follows = false
			released, err := onItsReleaseTx(ctx, tx, song, al.id)
			if err != nil {
				return err
			}
			if !released {
				if err := m.refileTx(ctx, tx, log, al.id, song); err != nil {
					return err
				}
				if left, err := loadRekeyAlbumTx(ctx, tx, al.id); err != nil || left == nil || left.key != al.key {
					return err
				}
			}
		}
	}
	if stays {
		return nil
	}
	if !follows {
		// The last file to leave the folder went where the key cannot follow it, so the key
		// goes where the songs it is for went before.
		if key, err = m.foldedKeyTx(ctx, tx, al, own); err != nil {
			return err
		}
		if key == "" {
			return m.joinTx(ctx, tx, al, own+m.to)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE album SET match_key = ? WHERE id = ?", key, al.id); err != nil {
		return err
	}
	m.affected.rekeyed(al.id, al.key)
	return dropFoldTx(ctx, tx, model.MergeAlbum, key)
}

// joinTx makes one album of al, whose songs have no folder of their own left, and the one that
// answers to key, its own in the folder the last of them went to. Different releases stay two.
func (m *albumMove) joinTx(ctx context.Context, tx *sql.Tx, al *rekeyAlbum, key string) error {
	holder, err := keyHolderTx(ctx, tx, model.MergeAlbum, key, al.id)
	if err != nil || holder == "" {
		return err
	}
	if holds, err := holdsSongsTx(ctx, tx, al.id); err != nil || holds {
		return err // it stands for the songs somebody put on it
	}
	var id int64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM album WHERE pid = ?", string(holder)).Scan(&id); err != nil {
		return err
	}
	dest, err := loadRekeyAlbumTx(ctx, tx, id)
	if err != nil || dest == nil {
		return err
	}
	return carryAlbumTx(ctx, tx, al, dest, false, false, m.affected)
}

// groupedTx is the ids a song's file names where that is a release group and no release, and
// they found the album in the folder the file left. A scan goes by them ahead of the names.
func (m *albumMove) groupedTx(ctx context.Context, tx *sql.Tx, album, song int64) (model.ReleaseIDs, error) {
	place := trackPlace{path: m.oldPath}
	ids, err := place.statedTx(ctx, tx, song)
	if err != nil || ids.Release != "" || ids.Group == "" {
		return model.ReleaseIDs{}, err
	}
	led, err := albumByIDsTx(ctx, tx, ids, place)
	if err != nil || led == nil || led.id != album {
		return model.ReleaseIDs{}, err
	}
	return ids, nil
}

// refileTx files one song of an album by its tags as the catalog has them and the folder it
// went to, as a scan that read it there would.
func (m *albumMove) refileTx(ctx context.Context, tx *sql.Tx, log logger, album, song int64) error {
	tr, err := loadTrackAtTx(ctx, tx, song, trackPlace{path: m.oldPath})
	if err != nil {
		return err
	}
	if ids, err := m.groupedTx(ctx, tx, album, song); err != nil {
		return err
	} else if ids.Group != "" {
		tr.MBReleaseGroupID = ids.Group
	}
	if err := m.affected.collect(ctx, tx, song); err != nil {
		return err
	}
	if _, err := resolveAndLinkEntities(ctx, tx, log, resolveIn{itemID: song, tr: tr, place: trackPlace{path: m.newPath}, priorPath: string(m.oldPath)}, m.affected); err != nil {
		return err
	}
	if err := appendItemUpdateTx(ctx, tx, song); err != nil {
		return err
	}
	return m.affected.collect(ctx, tx, song)
}

// namesTx is what the song's album key says before its folder: own, the album's, unless a fold
// holds the song there, as those of a merged album are held under a title of their own. It is
// empty for a song the album knows by a release id, wherever its file is.
func (m *albumMove) namesTx(ctx context.Context, tx *sql.Tx, al *rekeyAlbum, own string, song int64) (string, error) {
	if ids, err := m.groupedTx(ctx, tx, al.id, song); err != nil {
		return "", err
	} else if ids.Group != "" {
		keys, err := albumChainKeys(ctx, tx, model.Track{MBReleaseGroupID: ids.Group}, trackPlace{path: m.oldPath})
		return strings.TrimSuffix(keys.album, albumKeyFolder(keys.album)), err
	}
	var others bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entity_fold WHERE entity_type = 'album' AND entity_pid = ?1
		AND substr(key, 1, length(?2)) <> ?2)`, al.pid, own).Scan(&others); err != nil {
		return "", err
	}
	if others {
		place := trackPlace{path: m.oldPath}
		tr, err := loadTrackAtTx(ctx, tx, song, place)
		if err != nil {
			return "", err
		}
		f, err := filingTx(ctx, tx, song, tr, place)
		if err != nil {
			return "", err
		}
		if folder := albumKeyFolder(f.foldKey); folder != "" {
			return strings.TrimSuffix(f.foldKey, folder), nil
		}
		if f.releaseID != "" {
			return "", nil
		}
	}
	if own == al.key {
		return "", nil
	}
	return own, nil
}

// foldedKeyTx is a key folded into the album that is its own but for the folder, one the album
// has files in, or empty for none.
func (m *albumMove) foldedKeyTx(ctx context.Context, tx *sql.Tx, al *rekeyAlbum, own string) (string, error) {
	keys, err := queryColumnTx[string](ctx, tx, `SELECT key FROM entity_fold WHERE entity_type = 'album' AND entity_pid = ?1
		AND substr(key, 1, length(?2)) = ?2 ORDER BY key`, al.pid, own)
	if err != nil {
		return "", err
	}
	for _, key := range keys {
		if holds, err := m.holdsFileTx(ctx, tx, al.id, albumKeyFolder(key)); err != nil || holds {
			return key, err
		}
	}
	return "", nil
}

// leaveTx forgets the album's folds of the folder the file left, once no other file of the
// album is there, and until then those that stood for the song that went.
func (m *albumMove) leaveTx(ctx context.Context, tx *sql.Tx, albumID int64) error {
	const there = ` FROM entity_fold WHERE entity_type = 'album' AND entity_pid = (SELECT pid FROM album WHERE id = ?1) AND substr(key, -length(?2)) = ?2`
	left := "\x1f" + m.from
	var folds bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+there+")", albumID, left).Scan(&folds); err != nil || !folds {
		return err
	}
	if stays, err := m.holdsFileTx(ctx, tx, albumID, m.from); err != nil {
		return err
	} else if stays {
		return dropNamedFoldsTx(ctx, tx, albumID, "", m.affected)
	}
	if _, err := tx.ExecContext(ctx, "DELETE"+there, albumID, left); err != nil {
		return err
	}
	// The songs held on an album merged here go by its key (track.held_key), wherever its own went.
	if _, err := tx.ExecContext(ctx, `UPDATE track SET held_key = substr(held_key, 1, length(held_key) - length(?2)) || ?3
		WHERE album_id = ?1 AND album_held = 1 AND substr(held_key, -length(?2)) = ?2`, albumID, left, "\x1f"+m.to); err != nil {
		return err
	}
	return groupUnfoldedTx(ctx, tx, albumID, m.affected)
}

// holdsFileTx reports whether any file an album has on disk sits in folder. It reads the
// songs added last first, which an organize working through an album in order moves last, so
// that a large album is not read whole for each of its files.
func (m *albumMove) holdsFileTx(ctx context.Context, tx *sql.Tx, albumID int64, folder string) (bool, error) {
	// Those held on the album count where it has no other (guestTrack), asked apart so that both reads
	// come off the index in order.
	for _, which := range []string{"t.album_held = 0", "t.album_held = 1 AND NOT " + ownSibling} {
		if holds, err := m.holdsAnyTx(ctx, tx, albumID, folder, which); err != nil || holds {
			return holds, err
		}
	}
	return false, nil
}

func (m *albumMove) holdsAnyTx(ctx context.Context, tx *sql.Tx, albumID int64, folder, which string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT f.path FROM track t
		JOIN playable_item pi ON pi.id = t.item_id AND pi.state = 'present'
		JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary'
		JOIN file f ON f.id = jf.file_id WHERE t.album_id = ? AND `+which+` ORDER BY t.item_id DESC`, albumID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	dir := ""
	for rows.Next() {
		var path []byte
		if err := rows.Scan(&path); err != nil {
			return false, err
		}
		if d := filepath.Dir(string(path)); d != dir {
			if dir = d; m.folder(string(path)) == folder {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

// staysFoldedTx reports whether a track that a fold held on its album stays there under k, the
// keys it makes at place now, and folds them into the album if so, once it has a file there. It
// does while the album title it states has the match key had, or has become the album's own:
// another artist or another folder says nothing about the album. A key another album answers to
// is that album's, and one that leads here without a fold needs none.
func staysFoldedTx(ctx context.Context, tx *sql.Tx, itemID int64, had string, k chainKeys, title string, place trackPlace) (bool, error) {
	key := k.album
	var al rekeyAlbum
	if err := tx.QueryRowContext(ctx, "SELECT al.id, al.pid, al.match_key, al.title FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).
		Scan(&al.id, &al.pid, &al.key, &al.title); err != nil {
		return false, err
	}
	if t := identity.TitleKey(title); key == "" || t != had && t != identity.TitleKey(al.title) {
		return false, nil
	}
	// A release id leads to the album that holds it as well as to one keyed on it.
	if release, ok := strings.CutPrefix(key, mbidKeyPrefix); ok {
		if led, err := albumByReleaseIDTx(ctx, tx, release); err != nil || led != nil {
			return led != nil && led.id == al.id, err
		}
	}
	if led, _, err := albumLedTx(ctx, tx, quietLog, k, 0, onGroup); err != nil || led.id != 0 {
		return led.id == al.id, err
	}
	if holder, err := keyHolderTx(ctx, tx, model.MergeAlbum, key, 0); err != nil || holder != "" {
		return holder == model.PID(al.pid), err
	}
	return true, foldSongTx(ctx, tx, model.PID(al.pid), key, title, place)
}

// foldSongTx folds key into the album pid, spelled with title and the folder of the song's file.
// It does nothing for a song that has none.
func foldSongTx(ctx context.Context, tx *sql.Tx, pid model.PID, key, title string, place trackPlace) error {
	path := string(place.path)
	if path == "" {
		return nil
	}
	libID, root, err := libraryOfTx(ctx, tx, path)
	if err != nil {
		return err
	}
	return writeFoldTx(ctx, tx, model.MergeAlbum, key, pid, foldSpellingAt(foldSpelling{name: title}, root, path, libID), true)
}

// titleFollowsFilesTx gives an album the title most of its songs state, once none states the one
// it has, and its key and its release group with it. A scan calls it where a file read under
// another title is on the album it was on, by a release id or the same key, since nothing else
// says that the album is called otherwise now. tr is that song at place, as the scan has it. The
// title of songs that a fold holds, as a merge leaves them, or that somebody put there is not the
// album's and has no say.
func titleFollowsFilesTx(ctx context.Context, tx *sql.Tx, log logger, albumID int64, tr model.Track, place trackPlace, albumArtistID int64, affected *affectedRollups) error {
	al, err := loadRekeyAlbumTx(ctx, tx, albumID)
	if err != nil || al == nil || tr.Album == "" || tr.Album == al.title {
		return err
	}
	const songs = "FROM track t " + liveMembers + " WHERE t.album_id = ?1 AND t.album_held = 0 AND t.album <> ''"
	var stated bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 "+songs+" AND t.album = ?2)", albumID, al.title).Scan(&stated); err != nil || stated {
		return err
	}
	titles, err := queryColumnTx[string](ctx, tx, "SELECT t.album "+songs+" GROUP BY t.album ORDER BY COUNT(*) DESC, MIN(t.item_id)", albumID)
	if err != nil {
		return err
	}
	folds, err := queryColumnTx[string](ctx, tx, "SELECT name FROM entity_fold WHERE entity_type = 'album' AND entity_pid = ?", al.pid)
	if err != nil {
		return err
	}
	for i := range folds {
		folds[i] = identity.TitleKey(folds[i])
	}
	if i := slices.IndexFunc(titles, func(s string) bool { return !slices.Contains(folds, identity.TitleKey(s)) }); i >= 0 {
		tr.Album = titles[i]
	}
	named, err := namedChainKeys(ctx, tx, tr, place)
	if err != nil {
		return err
	}
	key := al.key
	if t := identity.KeyTitle(key); t != "" && named.album != "" && t != identity.KeyTitle(named.album) {
		to := strings.TrimSuffix(named.album, albumKeyFolder(named.album)) + albumKeyFolder(key)
		if holder, err := keyHolderTx(ctx, tx, model.MergeAlbum, to, albumID); err != nil {
			return err
		} else if holder == "" {
			key = to
		} else if tr.MBReleaseID != "" {
			key = mbidKeyPrefix + normMBID(tr.MBReleaseID) // the title is another's here
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE album SET match_key = ?, title = ?, title_key = ?, title_joined_key = ? WHERE id = ?",
		key, tr.Album, model.SortKey(tr.Album), joinedKey(tr.Album), albumID); err != nil {
		return err
	}
	affected.rekeyed(albumID, al.key)
	if err := dropFoldTx(ctx, tx, model.MergeAlbum, key); err != nil {
		return err
	}
	if err := refreshEntitySortKeyTx(ctx, tx, model.MergeAlbum, albumID); err != nil {
		return err
	}
	if err := appendChange(ctx, tx, "album", model.PID(al.pid), model.OpUpdate); err != nil {
		return err
	}
	return groupFollowsTitleTx(ctx, tx, log, al, tr, named.group, albumArtistID, affected)
}

// titleOfAlbumTx is titleFollowsRestTx for the album a track is on, if any.
func titleOfAlbumTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, affected *affectedRollups) error {
	albums, err := queryInt64sTx(ctx, tx, "SELECT album_id FROM track WHERE item_id = ? AND album_id IS NOT NULL", itemID)
	if err != nil || len(albums) == 0 {
		return err
	}
	return titleFollowsRestTx(ctx, tx, log, albums[0], affected)
}

// titleFollowsRestTx is titleFollowsFilesTx for the album a song has just left, by the songs
// still on it: the one that went may have been the last to state the title it has. It reads
// the first of them that no fold holds there, since a song merged into it has no say.
func titleFollowsRestTx(ctx context.Context, tx *sql.Tx, log logger, albumID int64, affected *affectedRollups) error {
	const songs = "FROM track t " + liveMembers + " JOIN album al ON al.id = t.album_id WHERE t.album_id = ? AND t.album_held = 0 AND t.album <> ''"
	var stated bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 "+songs+" AND t.album = al.title)", albumID).Scan(&stated); err != nil || stated {
		return err
	}
	left, err := queryInt64sTx(ctx, tx, "SELECT t.item_id "+songs+" ORDER BY t.item_id", albumID)
	if err != nil {
		return err
	}
	for _, song := range left {
		tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
		if err != nil {
			return err
		}
		if f, err := filingTx(ctx, tx, song, tr, place); err != nil {
			return err
		} else if f.foldKey != "" {
			continue
		}
		var artist sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT album_artist_id FROM track WHERE item_id = ?", song).Scan(&artist); err != nil {
			return err
		}
		return titleFollowsFilesTx(ctx, tx, log, albumID, tr, place, artist.Int64, affected)
	}
	return nil
}

// groupFollowsTitleTx takes an album just given the title of tr, a song of it, out of a release
// group that answers to its old one and that no file of the song's names, into the group key
// names, along with what the group had when that leaves none there. One whose id is locked keeps the
// album as one the song's file names does. A group the album stays in
// takes the title once none of its songs states its own, and where it is keyed by its names the
// key goes with it, unless another group answers to that: an album that comes with the old names
// later is no album of this group.
func groupFollowsTitleTx(ctx context.Context, tx *sql.Tx, log logger, al *rekeyAlbum, tr model.Track, key string, artistID int64, affected *affectedRollups) error {
	if !al.rgID.Valid {
		return nil
	}
	group, err := loadRekeyGroupTx(ctx, tx, al.rgID.Int64)
	if err != nil || group == nil {
		return err
	}
	if t := identity.KeyTitle(group.key); t != "" && t != identity.KeyTitle(key) {
		named, err := namesGroupTx(ctx, tx, releaseIDsOf(tr), group.id)
		if err == nil && !named {
			named, err = entityFieldLockedTx(ctx, tx, string(model.MergeReleaseGroup), group.id, "mbid")
		}
		if err != nil {
			return err
		}
		if !named {
			to := *al
			if to.rgID.Int64, err = resolveReleaseGroup(ctx, tx, log, key, tr.Album, artistID, "", affected); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE album SET release_group_id = ? WHERE id = ?", to.rgID.Int64, al.id); err != nil {
				return err
			}
			if err := noteRegroupedTx(ctx, tx, al.id, group.id, to.rgID.Int64); err != nil {
				return err
			}
			for _, id := range []int64{group.id, to.rgID.Int64} {
				if err := addRGChainToAffected(ctx, tx, id, affected); err != nil {
					return err
				}
			}
			if err := foldDrainedReleaseGroupTx(ctx, tx, al, &to, false, false, false, affected); err != nil {
				return err
			}
			_, err = foldGroupedTx(ctx, tx, model.PID(al.pid), true)
			return err
		}
	}
	var stated bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM album al JOIN track t ON t.album_id = al.id "+liveMembers+` WHERE al.release_group_id = ?1 AND t.album_held = 0 AND t.album = ?2)`,
		group.id, group.title).Scan(&stated); err != nil || stated {
		return err
	}
	to := group.key
	if t := identity.KeyTitle(to); t != "" && identity.TitleKey(tr.Album) != "" {
		to = strings.TrimSuffix(to, t) + identity.TitleKey(tr.Album)
		if holder, err := keyHolderTx(ctx, tx, model.MergeReleaseGroup, to, group.id); err != nil {
			return err
		} else if holder != "" {
			to = group.key
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE release_group SET title = ?, match_key = ? WHERE id = ?", tr.Album, to, group.id); err != nil {
		return err
	}
	if err := dropFoldTx(ctx, tx, model.MergeReleaseGroup, to); err != nil {
		return err
	}
	if err := refreshEntitySortKeyTx(ctx, tx, model.MergeReleaseGroup, group.id); err != nil {
		return err
	}
	return appendChange(ctx, tx, "release_group", model.PID(group.pid), model.OpUpdate)
}

// relocateAlbumKeysTx moves the album keys that name a folder below oldRoot, the ones merges
// folded away included, to the same folder below newRoot, for the library libID, whose files
// are all about to go there. A key another album holds already stays as it is.
func relocateAlbumKeysTx(ctx context.Context, tx *sql.Tx, libID int64, oldRoot, newRoot string) error {
	from, to := identity.MatchKey(oldRoot), identity.MatchKey(newRoot)
	if from == "" || to == "" || from == to {
		return nil
	}
	// Match keys run words together, so "/music 2" reads as a folder of "/music", and its folder
	// "x" as the "2/x" of that. Where another root reads alike, the files in a folder say whose
	// it is, and for a folder with none the library whose root says the most of it.
	under := func(folder, root string) bool { return folder == root || strings.HasPrefix(folder, root+" ") }
	alike := map[int64]string{libID: oldRoot}
	if err := eachRowTx(ctx, tx, "SELECT id, root FROM library WHERE id <> ?", []any{libID}, func(id int64, root []byte) {
		if r := identity.MatchKey(string(root)); under(r, from) || under(from, r) {
			alike[id] = string(root)
		}
	}); err != nil {
		return err
	}
	const mine, theirs = 1, 2
	held := map[string]int{}
	if len(alike) > 1 {
		for _, q := range []string{"SELECT library_id, path FROM file", "SELECT library_id, orig_path FROM trash WHERE restored_at IS NULL AND library_id IS NOT NULL"} {
			if err := eachRowTx(ctx, tx, q, nil, func(lib int64, path []byte) {
				if root, ok := alike[lib]; ok {
					whose := theirs
					if lib == libID {
						whose = mine
					}
					held[identity.MatchKey(identity.AlbumFolder(root, string(path)))] |= whose
				}
			}); err != nil {
				return err
			}
		}
	}
	for _, q := range []struct{ read, write string }{
		{"SELECT match_key FROM album", "UPDATE OR IGNORE album SET match_key = ? WHERE match_key = ?"},
		{"SELECT key FROM entity_fold WHERE entity_type = 'album'", "UPDATE OR IGNORE entity_fold SET key = ? WHERE entity_type = 'album' AND key = ?"},
		{"SELECT DISTINCT held_key FROM track WHERE held_key <> ''", "UPDATE track SET held_key = ? WHERE held_key = ?"},
	} {
		keys, err := queryColumnTx[string](ctx, tx, q.read)
		if err != nil {
			return err
		}
		for _, key := range keys {
			folder := albumKeyFolder(key)
			if !under(folder, from) || held[folder]&theirs != 0 {
				continue
			}
			if held[folder] == 0 {
				longer := false
				for id, root := range alike {
					r := identity.MatchKey(root)
					longer = longer || id != libID && len(r) > len(from) && under(folder, r)
				}
				if longer {
					continue
				}
			}
			moved := strings.TrimSuffix(key, folder) + to + strings.TrimPrefix(folder, from)
			if _, err := tx.ExecContext(ctx, q.write, moved, key); err != nil {
				return err
			}
		}
	}
	return nil
}

// eachRowTx calls fn with the integer and the bytes of each row q returns.
func eachRowTx(ctx context.Context, tx *sql.Tx, q string, args []any, fn func(int64, []byte)) error {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var b []byte
		if err := rows.Scan(&n, &b); err != nil {
			return err
		}
		fn(n, b)
	}
	return rows.Err()
}
