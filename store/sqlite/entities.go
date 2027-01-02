package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
)

// resolveIn is one track to resolve: its item, the values it has now, and where its file is.
type resolveIn struct {
	itemID int64
	tr     model.Track
	place  trackPlace
	// priorPath and fileID are what the album re-key reconciliation corroborates a folder move
	// with: the path this scan relinked the file from, empty when it was found where it already
	// was, and the file's id for the organize journal. An edit has neither, and an organize the
	// path alone.
	priorPath string
	fileID    int64
	// held is how the track's album held it before a scan wrote the names it has now (heldTx) or
	// an edit gave it them, the zero filing where the album has no fold and for any other caller.
	held filing
	// keepAlbum is an edit whose values leave the track's album key as it was: the track stays
	// on the album it is on, whatever key that album holds, and the rest resolves as ever. A file
	// that only moved is kept the same way (movedOnlyTx).
	keepAlbum bool
	// ignoreLocks is a scan told to take the files' word over a locked release id. A caller that is
	// no scan has nothing a lock could hold (lockedReleaseIDs).
	ignoreLocks bool
	// retagged is a scan whose file states another label, barcode, catalog number, country or medium
	// than it did: a tagger wrote the set, and what it left as it was is the file's own too.
	retagged bool
	// leaves is a track taken off its album, which stays as it is whatever is left on it. One held
	// there is let go.
	leaves bool
	// restated is a scan whose file names other release ids than it did.
	restated bool
	// back is a scan of a file that has a row only from it, which may be one the catalog had before.
	back bool
	// edit is an item or credit edit, which leaves a release group it takes the last album from as it is.
	edit bool
}

// resolveAndLinkEntities resolves the normalized entities a scanned track
// implies (artist, album-artist, release_group, album, genres), links them onto
// the track/item, and refreshes the item's FTS row. New entities are emitted to
// the change_log so delta consumers can update browse/facet caches. It runs
// inside the PutScannedTrack write transaction.
//
// affected collects the artists the credit resolved to, which the caller's rollup
// maintenance then recomputes. It is not optional: a featured artist backs no
// track's artist_id, so without a rollup row of its own db verify reads the missing
// row as -1 against a recompute of 0 and reports permanent drift.
//
// It reports whether a locked id kept the track where its file does not say it is.
func resolveAndLinkEntities(ctx context.Context, tx *sql.Tx, log logger, in resolveIn, affected *affectedRollups) (lockHeld bool, err error) {
	if in.fileID != 0 {
		// A file does not say it, nor does the track a caller read from one.
		as, err := ownCompilationTx(ctx, tx, in.itemID, in.tr, in.place)
		if err != nil {
			return false, err
		}
		as.file(&in.tr)
	}
	itemID, tr, place, fileID, held := in.itemID, in.tr, in.place, in.fileID, in.held
	// The album the track sat on before this resolve, read while the FK still
	// points at it. upsertTrack never writes it, so this is exactly what the last
	// resolve left, and a track row created moments ago reads NULL.
	var priorAlbumID sql.NullInt64
	var albumLock, groupLock lockedID
	var wasHeld bool
	if err := tx.QueryRowContext(ctx, "SELECT t.album_id, t.album_id IS NOT NULL AND t.album_held = 1, "+lockedIDCols+`
		FROM track t LEFT JOIN album al ON al.id = t.album_id LEFT JOIN release_group rg ON rg.id = al.release_group_id WHERE t.item_id = ?`, itemID).
		Scan(&priorAlbumID, &wasHeld, &albumLock.id, &albumLock.locked, &groupLock.id, &groupLock.locked); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return lockHeld, err
	}
	if fileID != 0 && !in.ignoreLocks {
		if tr, lockHeld, err = asLockedTx(ctx, tx, in.tr, albumLock, groupLock, place, in.priorPath, priorAlbumID.Int64); err != nil {
			return lockHeld, err
		}
	}
	artistID, err := resolveTrackArtists(ctx, tx, itemID, tr, affected)
	if err != nil {
		return lockHeld, err
	}
	keys, err := albumChainKeys(ctx, tx, tr, place)
	if err != nil {
		return lockHeld, err
	}
	if keys.album == "" && ofVariousArtists(tr) {
		// A song of no album is its artist's.
		tr.OwnCompilation = true
		keys.anchor = anchorCredit(tr)
	}
	// The release the file names, set aside for the one the album is locked to, or for none.
	setAside := lockHeld && albumLock.locked && normMBID(in.tr.MBReleaseID) != "" && normMBID(in.tr.MBReleaseID) != tr.MBReleaseID
	// The ids follow the same fallback the anchor made in albumChainKeys.
	albumArtistIDs := tr.MBAlbumArtistIDs
	if !statesAlbumArtist(tr) {
		albumArtistIDs = tr.MBArtistIDs
	}
	// Files routinely tag MUSICBRAINZ_ARTISTID and omit the album-artist one. When the
	// two credits are the same string they name the same artists, so the track's ids
	// apply, and without them a joint credit would split here after collapsing above.
	// Only when neither states a list of its own: there the string is not the whole
	// credit, and lending the ids would stamp an artist the arity rule just refused.
	if len(albumArtistIDs) == 0 && len(tr.Artists) == 0 && len(tr.AlbumArtists) == 0 &&
		identity.NameKey(keys.anchor) == identity.NameKey(tr.Artist) {
		albumArtistIDs = tr.MBArtistIDs
	}
	// Each artist of the credit, not an entity named for the whole string, so an album artist of
	// "Jay-Z feat. Alicia Keys" resolves to both and Jay-Z, its primary, is the album's, though
	// the album is keyed on the credit as it stands. A track naming no album artist credits its
	// album to nobody and still files it, under the artist it is keyed on.
	names, ids := albumCredit(tr, albumArtistIDs)
	stated := statesAlbumArtist(tr)
	credited, creditedIDs := names, ids
	if !stated {
		credited, creditedIDs = nil, nil
	}
	albumArtistID, err := resolveCredit(ctx, tx, itemID, model.RoleAlbumArtist, credited, creditedIDs, affected)
	if err != nil {
		return lockHeld, err
	}
	if !stated && len(names) > 0 {
		if albumArtistID, err = resolveArtist(ctx, tx, names[0], ids[0], affected); err != nil {
			return lockHeld, err
		}
	}

	// A track somebody put on the album stays there (albumhold.go), until its file, or another in the
	// place of that, comes to name a release that leads elsewhere.
	onHold := wasHeld && !in.leaves
	restated := in.restated
	if onHold && in.back {
		last, err := lastNamedIDsTx(ctx, tx, itemID)
		if err != nil {
			return lockHeld, err
		}
		names, err := fileReleaseIDsTx(ctx, tx, fileID)
		if err != nil {
			return lockHeld, err
		}
		restated = names != last
	}
	if release := normMBID(in.tr.MBReleaseID); onHold && restated && release != "" && !setAside {
		led, err := albumByReleaseIDTx(ctx, tx, release)
		if err != nil {
			return lockHeld, err
		}
		onHold = led != nil && led.id == priorAlbumID.Int64
	}
	guest, ownID := false, ""
	if onHold {
		if _, guest, err = heldTrackTx(ctx, tx, itemID); err != nil {
			return lockHeld, err
		}
		// What another program wrote in the file is the song's own.
		if restated {
			ownID, err = ownIDTx(ctx, tx, model.ReleaseIDs{Release: normMBID(in.tr.MBReleaseID), Group: normMBID(in.tr.MBReleaseGroupID)}, priorAlbumID.Int64)
		} else {
			err = tx.QueryRowContext(ctx, "SELECT held_own_id FROM track WHERE item_id = ?", itemID).Scan(&ownID)
		}
		if err != nil {
			return lockHeld, err
		}
	}
	keepAlbum := priorAlbumID.Valid && (in.keepAlbum || setAside || onHold)
	if setAside && tr.MBReleaseID == "" && keys.album != "" && !onHold {
		// Locked to none, the album is found by the names and folder of its songs, so it answers for
		// what this one makes of them, but for names that were another album's where the file was.
		if theirs, err := namesOfAnotherTx(ctx, tx, priorAlbumID.Int64, tr, in.priorPath); err != nil {
			return lockHeld, err
		} else if !theirs {
			if _, err := staysFoldedTx(ctx, tx, itemID, identity.TitleKey(tr.Album), keys, tr.Album, place); err != nil {
				return lockHeld, err
			}
		}
	}
	if !keepAlbum && in.priorPath != "" && fileID != 0 && priorAlbumID.Valid && !wasHeld {
		if keepAlbum, err = movedOnlyTx(ctx, tx, priorAlbumID.Int64, tr, in.priorPath); err != nil {
			return lockHeld, err
		}
	}
	// A song the album is keyed by, or whose file names the id it holds. The names of a song merged
	// into an album keyed on a release id lead there by a fold too, which says it is none of those
	// a release takes the album along with. A locked id is taken nowhere.
	own := !wasHeld && held.album != "" && (!held.folded || held.foldKey == "")
	taking := takingAlbum{own: own && (held.foldKey == "" || !held.identified)}
	if release := normMBID(tr.MBReleaseID); !wasHeld && held.album != "" && fileID != 0 && (in.ignoreLocks || !albumLock.locked) {
		if takes, err := takesReleaseTx(ctx, tx, priorAlbumID.Int64, release, taking.own, release != held.stated.Release); err != nil {
			return lockHeld, err
		} else if takes {
			taking.id = priorAlbumID.Int64
		}
	}
	var albumID int64
	if keepAlbum {
		albumID = priorAlbumID.Int64
		if !onHold {
			err = groupFollowsArtistTx(ctx, tx, log, keys.group, albumArtistID, affected)
		}
	} else {
		if held.foldKey != "" && keys.album != "" {
			// The resolve below finds the album by the fold this leaves.
			if _, err := heldStaysFoldedTx(ctx, tx, itemID, held, keys, tr.Album, place); err != nil {
				return lockHeld, err
			}
		}
		albumID, err = resolveAlbumChain(ctx, tx, log, tr, keys, albumArtistID, taking, affected)
	}
	if err != nil {
		return lockHeld, err
	}

	// What the track is to give up waits for its file (giveUpIDsTx).
	if _, err := tx.ExecContext(ctx, `UPDATE track SET artist_id=?1, album_artist_id=?2, album_id=?3, album_held=?4,
			held_key = CASE WHEN ?4 THEN held_key ELSE '' END, held_own_id = CASE WHEN ids_off = 1 AND ?6 = 0 THEN held_own_id ELSE ?5 END,
			ids_off = CASE WHEN ?6 = 0 THEN ids_off ELSE 0 END, own_compilation = ?8 WHERE item_id=?7`,
		nullInt64(artistID), nullInt64(albumArtistID), nullInt64(albumID), onHold, ownID, fileID, itemID, filedByItsFlag(tr) && !ofVariousArtists(tr)); err != nil {
		return lockHeld, err
	}
	// What the pass wrote in the file by the id of the album it leaves is none of the other's. An
	// album that goes along with its songs has the values still, and then nothing is owed.
	moved := priorAlbumID.Valid && priorAlbumID.Int64 != albumID
	if in.retagged && moved {
		err = ownValuesTx(ctx, tx, fileID, albumValueKeys)
	} else if in.back {
		err = oweItemStripsTx(ctx, tx, itemID, fileID)
	} else if moved {
		err = oweItemStripsTx(ctx, tx, itemID, 0)
	}
	if err != nil {
		return lockHeld, err
	}
	// A folder move re-keys the album, so carry the drained row's identity and
	// attachments onto the new one rather than leaving it to ghost (scanreconcile.go).
	// The merge it may perform repoints this track's FK, so nothing below may hold on
	// to albumID beyond telling that the resolve kept the prior album.
	if wasHeld || in.leaves {
		// One let go was no song of the album's. One whose file names a release now may be ahead of
		// the album's own, which it counts with then.
		if moved && albumID != 0 && !(wasHeld && in.leaves) {
			err = noteRefiledTx(ctx, tx, priorAlbumID.Int64, albumID)
			if err == nil && !in.leaves {
				err = followedTx(ctx, tx, priorAlbumID.Int64, albumID, in.priorPath, fileID, in.ignoreLocks, affected)
			}
		}
	} else {
		err = reconcileAlbumRekeyTx(ctx, tx, priorAlbumID.Int64, albumID, in.priorPath, fileID, own, in.ignoreLocks, in.edit, affected)
	}
	if err != nil {
		return lockHeld, err
	}
	if fileID != 0 && !wasHeld && priorAlbumID.Valid && albumID != 0 && albumID != priorAlbumID.Int64 && strings.HasPrefix(keys.album, mbidKeyPrefix) {
		if err := releaseTakenTx(ctx, tx, log, keys.album, priorAlbumID.Int64, fileID, in.ignoreLocks, affected); err != nil {
			return lockHeld, err
		}
	}
	// The carry above may have left the track on the row it was on, under the key it makes now.
	stayed := albumID == priorAlbumID.Int64
	if !stayed && fileID != 0 && priorAlbumID.Valid && albumID != 0 {
		var now sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT album_id FROM track WHERE item_id = ?", itemID).Scan(&now); err != nil {
			return lockHeld, err
		}
		stayed = now == priorAlbumID
	}
	titled := fileID != 0 && albumID != 0 && stayed && held.foldKey == "" && !onHold
	if titled {
		if err := titleFollowsFilesTx(ctx, tx, log, priorAlbumID.Int64, tr, place, albumArtistID, affected); err != nil {
			return lockHeld, err
		}
	}
	// The album no longer answers for the folder the last of its files left. One that a release
	// id or a fold has kept a moved file on answers for the folder that went to.
	if in.priorPath != "" && fileID != 0 && !guest {
		m, err := albumMoveTx(ctx, tx, fileID, []byte(in.priorPath), place.path)
		if err != nil {
			return lockHeld, err
		}
		m.affected = affected
		if albumID != 0 && albumID == priorAlbumID.Int64 && m.from != m.to && m.to != "" {
			if err := m.followTx(ctx, tx, log, itemID); err != nil {
				return lockHeld, err
			}
		}
		for _, id := range []int64{priorAlbumID.Int64, albumID} {
			if err := m.leaveTx(ctx, tx, id); err != nil {
				return lockHeld, err
			}
		}
	}
	// A song a fold holds has no say in what its album is called, but it may have been the
	// last to state the title, as one that left may have been. The folds are where the files
	// are by now.
	if !titled && priorAlbumID.Valid && (!stayed || fileID != 0) {
		if err := titleFollowsRestTx(ctx, tx, log, priorAlbumID.Int64, affected); err != nil {
			return lockHeld, err
		}
	}
	// An album a file came to, as one naming its release does, may have had no song left that
	// states its title, and takes the one its songs do.
	if fileID != 0 && !stayed {
		var came sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT album_id FROM track WHERE item_id = ?", itemID).Scan(&came); err != nil {
			return lockHeld, err
		}
		if came.Valid {
			if err := titleFollowsRestTx(ctx, tx, log, came.Int64, affected); err != nil {
				return lockHeld, err
			}
		}
	}
	if err := dropLeftAlbumOwedTx(ctx, tx, itemID, priorAlbumID, albumID); err != nil {
		return lockHeld, err
	}
	if err := settleArtistSortOwedTx(ctx, tx, itemID); err != nil {
		return lockHeld, err
	}
	if err := settleArtistIDsOwedTx(ctx, tx, itemID); err != nil {
		return lockHeld, err
	}
	// A read says which ids the file carries; a move without one owes them outright.
	if fileID != 0 {
		if err := idsFollowTrackTx(ctx, tx, itemID, fileID, &in.tr, bothIDs); err != nil {
			return lockHeld, err
		}
		if err := reopenLostValuesTx(ctx, tx, itemID, fileID); err != nil {
			return lockHeld, err
		}
		if onHold {
			if err := oweOwnIDsTx(ctx, tx, itemID, fileID); err != nil {
				return lockHeld, err
			}
		}
	} else if err := idsFollowMoveTx(ctx, tx, itemID, priorAlbumID); err != nil {
		return lockHeld, err
	}

	if err := folderTakenTx(ctx, tx, log, itemID, affected); err != nil {
		return lockHeld, err
	}
	// The album a track left answers no more for what that track alone named.
	if priorAlbumID.Valid && !stayed {
		if err := dropNamedFoldsTx(ctx, tx, priorAlbumID.Int64, "", affected); err != nil {
			return lockHeld, err
		}
	}
	// A fold that kept the track under names it had goes with the last track that has them.
	if held.foldKey != "" && held.foldKey != keys.album {
		if err := settleNamedFoldsTx(ctx, tx, itemID, held.foldKey, keys.album, affected); err != nil {
			return lockHeld, err
		}
	}

	if moved && albumID != 0 && !wasHeld && !in.leaves {
		if err := takeHeldAlongTx(ctx, tx, log, priorAlbumID.Int64, albumID, affected); err != nil {
			return lockHeld, err
		}
	}
	if in.restated && !onHold {
		if err := oweHeldTx(ctx, tx, itemID); err != nil {
			return lockHeld, err
		}
	}

	if err := syncItemGenres(ctx, tx, itemID, tr.Genres, tr.Genre); err != nil {
		return lockHeld, err
	}
	// The credits no field shows are a file's to say. Nothing else comes here with new ones.
	if fileID != 0 {
		if err := resolveTrackCreditsTx(ctx, tx, itemID, tr.Credits, affected); err != nil {
			return lockHeld, err
		}
	}
	return lockHeld, syncSearchFTS(ctx, tx, itemID, tr)
}

// lockedID is the MusicBrainz id an album or a release group holds, and whether it is locked.
type lockedID struct {
	id     string
	locked bool
}

// lockedIDCols selects the lockedID of the album al and then of the release group rg.
const lockedIDCols = `COALESCE(al.mbid, ''), COALESCE((SELECT locked FROM entity_curation WHERE entity_type = 'album' AND entity_id = al.id AND field = 'mbid'), 0),
	COALESCE(rg.mbid, ''), COALESCE((SELECT locked FROM entity_curation WHERE entity_type = 'release_group' AND entity_id = rg.id AND field = 'mbid'), 0)`

// lockedReleaseIDs is a track as the album it is on has it, and whether that is another than its
// file has: where the album's release id is locked, the track is read as naming that one, or none
// for one locked empty. So the songs of an album a person has said the id of stay on it through
// whatever another program makes of their files, whichever of them is read first, and the files
// owe the id. An edit, a detach and an unlock still move them. The group a file names beside a
// release that is set aside is that release's, and goes with it unless it is the album's own.
//
// A release group's locked id is read the same way in a file that names no release, or one set
// aside. One that stands says which album the track is on, and the group is that album's: a song
// put on its right release leaves the locked group, and an album all of whose songs come to a
// release keeps its group when it is carried there (carryAlbumTx).
func lockedReleaseIDs(tr model.Track, album, group lockedID) (model.Track, bool) {
	held := false
	if id, named := normMBID(album.id), normMBID(tr.MBReleaseID); album.locked && id != named {
		if named != "" && normMBID(tr.MBReleaseGroupID) != normMBID(group.id) {
			tr.MBReleaseGroupID = ""
		}
		tr.MBReleaseID, held = id, true
	}
	if id := normMBID(group.id); group.locked && (held || tr.MBReleaseID == "") && id != normMBID(tr.MBReleaseGroupID) {
		tr.MBReleaseGroupID, held = id, true
	}
	return tr, held
}

// asLockedTx is lockedReleaseIDs for a track at place on the album albumID, where it can tell. A
// group has albums beside this one, so unlike a release id its own does not say which the track is
// on: where the group's lock alone speaks, it does so only if the track then leads to the album. If
// not the track goes by its file, as one moved to another album's folder and given that one's
// names. One moved from movedFrom, where its names lead to the album, is still the album's unless
// another answers to it where it is now. And a release that leads to an album locked to none, as a
// merge leaves it, is no word against it.
func asLockedTx(ctx context.Context, tx *sql.Tx, file model.Track, album, group lockedID, place trackPlace, movedFrom string, albumID int64) (model.Track, bool, error) {
	tr, held := lockedReleaseIDs(file, album, group)
	if named := normMBID(file.MBReleaseID); held && named != "" && tr.MBReleaseID == "" {
		if led, err := albumByReleaseIDTx(ctx, tx, named); err != nil || led != nil && led.id == albumID {
			return file, false, err
		}
	}
	if !held || tr.MBReleaseID != "" || normMBID(file.MBReleaseID) != "" {
		return tr, held, nil
	}
	leads := func(tr model.Track, place trackPlace) (int64, error) {
		keys, err := albumChainKeys(ctx, tx, tr, place)
		if err != nil || keys.album == "" {
			return 0, err
		}
		led, _, err := albumLedTx(ctx, tx, quietLog, keys, 0, onGroup|onKey|onFold|onSpelling)
		return led.id, err
	}
	led, err := leads(tr, place)
	if err == nil && led == albumID {
		return tr, true, nil
	}
	if err != nil || movedFrom == "" {
		return file, false, err
	}
	names := file
	names.MBReleaseGroupID = ""
	if led, err = leads(names, trackPlace{path: []byte(movedFrom)}); err != nil || led != albumID {
		return file, false, err
	}
	if led, err = leads(file, place); err != nil || led != 0 {
		return file, false, err
	}
	return tr, true, nil
}

// takingAlbum is the album whose release a scanned track's file names by now (takesReleaseTx), 0 for
// none. own says the track is one the album is keyed by, and not one merged into it.
type takingAlbum struct {
	id  int64
	own bool
}

// takesReleaseTx reports whether the release a song of an album names is the album's to take. It is
// where the song's file has come to name it since it was read last, and the album is keyed by the
// song (own) or has it in every file by now, as one with no song left but those merged into it. And
// it is where every file of an album with no id names it, as in a catalog from before albums
// followed their files. A release that only some of them have named all along is there by what the
// catalog did with it.
func takesReleaseTx(ctx context.Context, tx *sql.Tx, albumID int64, release string, own, come bool) (bool, error) {
	if release == "" || own && come {
		return release != "", nil
	}
	var every bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM album WHERE id = ?1 AND (?3 OR COALESCE(mbid, '') = '' AND match_key NOT LIKE 'mbid:%'))
		AND NOT EXISTS(SELECT 1 FROM track t JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id
			WHERE t.album_id = ?1 AND t.album_held = 0 AND f.release_mbid <> ?2)`, albumID, release, come).Scan(&every)
	return every, err
}

// namesOfAnotherTx reports whether the names of a track that a scan found again elsewhere led to another
// album than its own at priorPath, which is on its way too then, and not read yet.
func namesOfAnotherTx(ctx context.Context, tx *sql.Tx, albumID int64, tr model.Track, priorPath string) (bool, error) {
	if priorPath == "" {
		return false, nil
	}
	keys, err := albumChainKeys(ctx, tx, tr, trackPlace{path: []byte(priorPath)})
	if err != nil || keys.album == "" {
		return false, err
	}
	led, _, err := albumLedTx(ctx, tx, quietLog, keys, 0, onKey|onFold|onSpelling)
	return led.id != 0 && led.id != albumID, err
}

// movedOnlyTx reports whether a file that a scan found again at another path says of its album,
// which holds a release id, what it said at priorPath. The album follows it then (followTx). Its
// files may not all name the id, and those that do lead to it wherever they are: were the others
// keyed by the folder they went to, a folder moved by hand would leave two albums. One known by
// its names and folder alone is another where another folder holds it.
func movedOnlyTx(ctx context.Context, tx *sql.Tx, albumID int64, tr model.Track, priorPath string) (bool, error) {
	ids, err := albumIDsTx(ctx, tx, albumID)
	if err != nil || ids.album == "" {
		return false, err
	}
	keys, err := albumChainKeys(ctx, tx, tr, trackPlace{path: []byte(priorPath)})
	if err != nil || keys.album == "" {
		return false, err
	}
	led, _, err := albumLedTx(ctx, tx, quietLog, keys, 0, onGroup|onKey|onFold|onSpelling|onID)
	return led.id == albumID, err
}

// dropLeftAlbumOwedTx drops the owed rows about an album's own
// values ("album.label") from an item's files once the item sits on another
// one and the one it left still stands: those files owe it nothing more. An entity merged
// into the new one is the same identity carried over, so its rows stay, and so do the
// release ids, which are what still ties a file to the album it left, the values the file is
// to give up, and the artist ids, which go by everybody the item credits
// (settleArtistIDsOwedTx). resolved is the id the resolve linked, so an item it left where it
// was costs nothing to check; a re-key reconcile can still repoint the album after it, which
// the probe reads.
func dropLeftAlbumOwedTx(ctx context.Context, tx *sql.Tx, itemID int64, prior sql.NullInt64, resolved int64) error {
	const entity = string(model.MergeAlbum)
	if !prior.Valid || prior.Int64 == resolved {
		return nil
	}
	var left bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+entity+` WHERE id = ?1)
		AND COALESCE((SELECT `+entity+`_id FROM track WHERE item_id = ?2), 0) <> ?1`, prior.Int64, itemID).Scan(&left)
	if err != nil || !left {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM file_diagnostic
		WHERE file_id IN (SELECT file_id FROM item_file WHERE item_id = ?) AND origin = ? AND code = ?
		AND substr(tag_key, 1, ?) = ? AND tag_key NOT IN (?, ?, ?) AND strip = ''`,
		itemID, string(model.OriginEdit), string(model.DiagTagWriteOwed), len(entity)+1, entity+".",
		model.OwedAlbumMBID, model.OwedReleaseGroupMBID, model.OwedArtistMBID)
	if err != nil {
		return err
	}
	// The release group left goes with the album.
	return dropUngivenOwedTx(ctx, tx, model.MergeReleaseGroup, "SELECT file_id FROM item_file WHERE item_id = ?", itemID)
}

// idsFollowTrackTx keeps an item's files owing the ids of the album and release group
// its track sits under, which a catalog rebuilt from the files keys them by: a user's
// (model.OwedAlbumMBID, model.OwedReleaseGroupMBID), owed as the edit owed the members
// it found, and one enrichment matched, whose stamp drops back so the write-back writes
// it again (enrichedIDsOwed). fileID and tr are a file a scan read and what its tags say,
// and only an id they lack is owed. A file stating an id enrichment set, as one retagged by
// hand does, is stamped as a write of it would stamp it, so none is owed. fileID 0 is a move
// made without a read, an edit or a
// merge, which owes each id in which to every file of the item: the caller names the ids
// that moved, since the files still carry the ones that did not.
func idsFollowTrackTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64, tr *model.Track, which idSet) error {
	var userAlbum, userGroup, album, group, colAlbum, colGroup string
	var albumAt, groupAt, enrichedAlbumAt, enrichedGroupAt int64
	err := tx.QueryRowContext(ctx, `SELECT
		CASE WHEN `+userIDSetOn("album", "al")+` THEN COALESCE(al.mbid, '') ELSE '' END,
		CASE WHEN `+userIDSetOn("release_group", "rg")+` THEN COALESCE(rg.mbid, '') ELSE '' END,
		CASE WHEN aid.entity_id IS NULL THEN '' ELSE al.mbid END, COALESCE(aid.updated_at, 0),
		CASE WHEN gid.entity_id IS NULL THEN '' ELSE rg.mbid END, COALESCE(gid.updated_at, 0),
		COALESCE(al.mbid, ''), `+enrichedIDAt("album", "al")+`, COALESCE(rg.mbid, ''), `+enrichedIDAt("release_group", "rg")+`
		FROM track t JOIN album al ON al.id = t.album_id `+enrichedIDJoins+`
		WHERE t.item_id = ?`, itemID).Scan(&userAlbum, &userGroup, &album, &albumAt, &group, &groupAt,
		&colAlbum, &enrichedAlbumAt, &colGroup, &enrichedGroupAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	lacks := func(id string, tagged func(model.Track) string) bool {
		return id != "" && (tr == nil || !strings.EqualFold(id, strings.TrimSpace(tagged(*tr))))
	}
	release := func(t model.Track) string { return t.MBReleaseID }
	releaseGroup := func(t model.Track) string { return t.MBReleaseGroupID }
	if !which.album {
		userAlbum, album = "", ""
	}
	if !which.group {
		userGroup, group = "", ""
	}
	var keys []string
	if lacks(userAlbum, release) {
		keys = append(keys, model.OwedAlbumMBID)
	}
	if lacks(userGroup, releaseGroup) {
		keys = append(keys, model.OwedReleaseGroupMBID)
	}
	reopenAlbum, reopenGroup := lacks(album, release), lacks(group, releaseGroup)
	states := func(id string, at int64, on bool, tagged func(model.Track) string) bool {
		return on && at > 0 && id != "" && tr != nil && strings.EqualFold(id, strings.TrimSpace(tagged(*tr)))
	}
	settleAlbum := states(colAlbum, enrichedAlbumAt, which.album, release)
	settleGroup := states(colGroup, enrichedGroupAt, which.group, releaseGroup)
	if len(keys) == 0 && !reopenAlbum && !reopenGroup && !settleAlbum && !settleGroup {
		return nil
	}
	q, arg := "SELECT f.id FROM file f WHERE f.id = ? AND NOT "+fileSharedOrVirtualExpr, fileID
	if fileID == 0 {
		q = "SELECT f.id FROM item_file itf JOIN file f ON f.id = itf.file_id WHERE itf.item_id = ? AND NOT " + fileSharedOrVirtualExpr
		arg = itemID
	}
	ids, err := queryInt64sTx(ctx, tx, q, arg)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := noteOwedTx(ctx, tx, ids, keys, model.Attribution{Source: model.SourceUser}); err != nil {
		return err
	}
	for _, id := range ids {
		if reopenAlbum {
			if _, err := tx.ExecContext(ctx, `UPDATE file SET enrich_album_id_settled_at = 0
				WHERE id = ? AND enrich_album_id_settled_at >= ?`, id, albumAt); err != nil {
				return err
			}
		}
		if reopenGroup {
			if _, err := tx.ExecContext(ctx, `UPDATE file SET enrich_group_id_settled_at = 0
				WHERE id = ? AND enrich_group_id_settled_at >= ?`, id, groupAt); err != nil {
				return err
			}
		}
		if settleAlbum {
			if _, err := tx.ExecContext(ctx, `UPDATE file SET enrich_album_id_settled_at = ?
				WHERE id = ? AND enrich_album_id_settled_at < ?`, enrichedAlbumAt, id, enrichedAlbumAt); err != nil {
				return err
			}
		}
		if settleGroup {
			if _, err := tx.ExecContext(ctx, `UPDATE file SET enrich_group_id_settled_at = ?
				WHERE id = ? AND enrich_group_id_settled_at < ?`, enrichedGroupAt, id, enrichedGroupAt); err != nil {
				return err
			}
		}
	}
	return nil
}

// enrichedIDAt is, for the album or release group of type typ aliased alias, the time
// enrichment set the id it holds, by any tier, and 0 when another hand set it.
func enrichedIDAt(typ, alias string) string {
	return `COALESCE((SELECT ec.updated_at FROM entity_curation ec WHERE ec.entity_type = '` + typ + `' AND ec.entity_id = ` + alias +
		`.id AND ec.field = 'mbid' AND ec.source = 'enrichment' AND ec.value = ` + alias + `.mbid COLLATE NOCASE), 0)`
}

// idSet names the ids a follow reaches, the album's and the release group's.
type idSet struct{ album, group bool }

// bothIDs is a read's follow, which compares both with the file's tags.
var bothIDs = idSet{album: true, group: true}

// idsFollowMoveTx is idsFollowTrackTx for an item an edit moved off the album prior: the
// album's id and the group's follow where the new one differs from the old.
func idsFollowMoveTx(ctx context.Context, tx *sql.Tx, itemID int64, prior sql.NullInt64) error {
	var now sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT album_id FROM track WHERE item_id = ?", itemID).Scan(&now)
	if errors.Is(err, sql.ErrNoRows) || err == nil && now == prior {
		return nil
	}
	if err != nil {
		return err
	}
	was, err := albumIDsTx(ctx, tx, prior.Int64)
	if err != nil {
		return err
	}
	is, err := albumIDsTx(ctx, tx, now.Int64)
	if err != nil {
		return err
	}
	return idsFollowTrackTx(ctx, tx, itemID, 0, nil, was.moved(is))
}

// albumIDs are an album's id and its release group's, empty for none, or for an album
// that is gone.
type albumIDs struct{ album, group string }

// albumIDsTx reads the ids of the album id names.
func albumIDsTx(ctx context.Context, tx *sql.Tx, id int64) (albumIDs, error) {
	var ids albumIDs
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(al.mbid, ''), COALESCE(rg.mbid, '') FROM album al
		LEFT JOIN release_group rg ON rg.id = al.release_group_id WHERE al.id = ?`, id).Scan(&ids.album, &ids.group)
	if errors.Is(err, sql.ErrNoRows) {
		return albumIDs{}, nil
	}
	return ids, err
}

// moved names the ids that differ between was and is.
func (was albumIDs) moved(is albumIDs) idSet {
	return idSet{album: !strings.EqualFold(was.album, is.album), group: !strings.EqualFold(was.group, is.group)}
}

// userIDSetOn is true when a user set the id the entity of type typ, whose row is aliased
// alias, holds, or locked it, whoever set it.
func userIDSetOn(typ, alias string) string {
	return `EXISTS (SELECT 1 FROM entity_curation ec WHERE ec.entity_type = '` + typ + `' AND ec.entity_id = ` + alias +
		`.id AND ec.field = 'mbid' AND (ec.value = ` + alias + `.mbid COLLATE NOCASE AND (ec.source = 'user' OR ec.locked = 1)
			OR ec.locked = 1 AND COALESCE(ec.value, '') = ''))`
}

// creditNames turns one credit into its artists (identity.PerformerNames) paired
// positionally with the ids the file listed, as equal-length slices.
func creditNames(raw string, stated, ids []string) ([]string, []string) {
	names := identity.PerformerNames(raw, stated, ids)
	return names, model.CreditMBIDs(names, ids)
}

// albumCredit is the artists a track's album is credited to, paired with the ids beside them:
// those its album artist names, else the one artist it is filed under (anchorCredit).
func albumCredit(tr model.Track, ids []string) ([]string, []string) {
	if statesAlbumArtist(tr) {
		return creditNames(tr.AlbumArtist, tr.AlbumArtists, ids)
	}
	if ofVariousArtists(tr) {
		return []string{identity.VariousArtists}, []string{""}
	}
	if of := bestOfAnother(tr); of != "" {
		return []string{of}, []string{""}
	}
	names, ids := creditNames(tr.Artist, tr.Artists, ids)
	return names[:min(1, len(names))], ids[:min(1, len(ids))]
}

// ofVariousArtists reports whether a track is a compilation's that names no album artist, which
// is filed under Various Artists though its tags do not say so. One of an artist's best-of is not
// (model.Track.OwnCompilation).
func ofVariousArtists(tr model.Track) bool {
	return filedByItsFlag(tr) && !(tr.OwnCompilation && ownPerformer(tr) != "")
}

// bestOfAnother is the artist whose flagged best-of a track is on where that is not its first one, ""
// for any other (model.Track.CompilationArtist).
func bestOfAnother(tr model.Track) string {
	if !filedByItsFlag(tr) || !tr.OwnCompilation {
		return ""
	}
	return tr.CompilationArtist
}

// filedByItsFlag reports whether a track has the compilation flag and names no album artist, so that the
// other songs of its album say how it is filed (settleCompilationsTx).
func filedByItsFlag(tr model.Track) bool {
	return tr.Compilation && !statesAlbumArtist(tr)
}

// ownPerformer is the first artist a track credits, "" where that is nobody.
func ownPerformer(tr model.Track) string {
	names := identity.PerformerNames(tr.Artist, tr.Artists, tr.MBArtistIDs)
	if len(names) == 0 || identity.NameKey(names[0]) == "" {
		return ""
	}
	return names[0]
}

// statesAlbumArtist reports whether a track's album artist names anybody.
func statesAlbumArtist(tr model.Track) bool {
	return identity.StatedAlbumArtist(tr.AlbumArtist, tr.AlbumArtists) != ""
}

// statesNoAlbumArtist is true of a track, aliased t, that states no album artist, and filedByFlag of
// one the compilation flag files under Various Artists (ofVariousArtists). flaggedTrack is true of every
// track the flag has a part in filing.
func statesNoAlbumArtist(t string) string {
	return `NOT EXISTS (SELECT 1 FROM item_contributor sac WHERE sac.item_id = ` + t + `.item_id AND sac.role = 'album_artist')`
}

func filedByFlag(t string) string {
	return `(` + t + `.compilation = 1 AND ` + t + `.own_compilation = 0 AND ` + statesNoAlbumArtist(t) + `)`
}

// resolveTrackArtists resolves a track's performing credit (resolveCredit) and returns the
// primary artist's id for track.artist_id.
//
// The returned id is the PRIMARY artist, which is what book.author_id already means.
// Not a combined entity, because that entity is the bug this closes. Not NULL, which
// would drop the track out of the artist facet, artist_rollup, and every drilldown
// that reads artist_id.
func resolveTrackArtists(ctx context.Context, tx *sql.Tx, itemID int64, tr model.Track, affected *affectedRollups) (int64, error) {
	names, ids := creditNames(tr.Artist, tr.Artists, tr.MBArtistIDs)
	return resolveCredit(ctx, tx, itemID, model.RoleArtist, names, ids, affected)
}

// resolveCredit resolves a credit into one artist entity per name and rewrites a track's
// contributor rows in role with them, returning the first artist's id.
//
// It replaces ONLY that role, never the whole contributor set, diverging from
// resolveContributors on the book path: an edit files a track again by its two artist
// credits alone, and the others are resolveTrackCreditsTx's. Within the role it rewrites
// unconditionally rather than diffing, matching syncItemGenres, since a compare would
// have to run against resolved ids and so would do the resolve anyway.
func resolveCredit(ctx context.Context, tx *sql.Tx, itemID int64, role model.ContributorRole, names, ids []string, affected *affectedRollups) (int64, error) {
	prior, err := contributorArtistIDsForRole(ctx, tx, itemID, role)
	if err != nil {
		return 0, err
	}
	for _, aid := range prior {
		affected.artists[aid] = true
	}
	if len(prior) > 0 {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM item_contributor WHERE item_id=? AND role=?", itemID, string(role)); err != nil {
			return 0, err
		}
	}

	var primary int64
	seen := make(map[int64]bool, len(names))
	pos := 0
	for i, name := range names {
		aid, err := resolveArtist(ctx, tx, name, ids[i], affected)
		if err != nil {
			return 0, err
		}
		if aid == 0 || seen[aid] {
			continue
		}
		if !slices.Contains(prior, aid) {
			if err := spellCrewTx(ctx, tx, aid, name, affected); err != nil {
				return 0, err
			}
		}
		seen[aid] = true
		affected.artists[aid] = true
		if primary == 0 {
			primary = aid
		}
		// position is the credited order with no gaps for names that dropped out.
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO item_contributor(item_id, artist_id, role, position) VALUES (?,?,?,?)",
			itemID, aid, string(role), pos); err != nil {
			return 0, err
		}
		pos++
	}
	return primary, nil
}

// chainKeys is the identity of an album chain: the credit it is anchored on, as written, and
// the release-group and album keys, both empty for a track that does not group.
type chainKeys struct{ anchor, group, album string }

// same reports whether two sets of keys name one chain. Keys that group nothing name none.
func (k chainKeys) same(o chainKeys) bool {
	return k.album != "" && k.group == o.group && k.album == o.album
}

// filing is how a track's album finds it: the chain its values make with the release ids the
// album knows it by (adoptEntityKeyMBIDs), and whether that is another way than by the album's
// own key, a release id or a fold. foldKey is the key of that fold, which the track's names
// make or an id its file names. An album holds a track in the trash as if by such a fold,
// wherever its own files have gone since. stated is what the track's file names, whatever it
// leads to, title the match key of its album title, and identified says that the album is keyed
// on a release id. elsewhere says the fold is the album's own key in another folder, as an
// organize leaves the songs it moved ahead of the rest. held says somebody put the track on the
// album (track.album_held), by which it is found and no fold, and put that the edit under way does.
// named says that one held there goes by the album's names, those of its release group.
//
// An edit reads it before it changes anything: a rename moves the album ahead of its songs, and
// a song read in between sits on an album of other names than its own.
type filing struct {
	chainKeys
	releaseID, groupID string
	folded, identified bool
	elsewhere          bool
	foldKey, title     string
	stated             model.ReleaseIDs
	held, put, named   bool
	flagged            bool // the compilation flag says how it is filed, as it names no album artist
}

// filingTx reads how a track at place, with the values of tr, is filed on its album.
func filingTx(ctx context.Context, tx *sql.Tx, itemID int64, tr model.Track, place trackPlace) (filing, error) {
	f := filing{releaseID: tr.MBReleaseID, groupID: tr.MBReleaseGroupID, title: identity.TitleKey(tr.Album), flagged: filedByItsFlag(tr)}
	var err error
	if f.stated, err = place.statedTx(ctx, tx, itemID); err != nil {
		return f, err
	}
	if f.chainKeys, err = albumChainKeys(ctx, tx, tr, place); err != nil {
		return f, err
	}
	var album int64
	var key string
	err = tx.QueryRowContext(ctx, "SELECT al.id, al.match_key, t.album_held FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).Scan(&album, &key, &f.held)
	if errors.Is(err, sql.ErrNoRows) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	f.identified = strings.HasPrefix(key, mbidKeyPrefix)
	if f.held {
		f.folded = true
		var group string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT rg.match_key FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.id = ?), '')", album).Scan(&group); err != nil {
			return f, err
		}
		if f.group != "" && group != "" {
			_, f.named, err = oneKeyTx(ctx, tx, []string{f.group, group})
		}
		return f, err
	}
	named, joined, err := joinedByNamesTx(ctx, tx, album, key, tr, place)
	if err != nil {
		return f, err
	}
	switch {
	case joined || place.trashed:
		f.foldKey = named.album
	case f.album != key:
		if held, err := foldedIntoTx(ctx, tx, album, key, f.album); err != nil {
			return f, err
		} else if held {
			f.foldKey = f.album
		}
	}
	// A scan goes by the release group a file names ahead of its names. Where a fold has that lead
	// here, it holds the track, though the track's names make the album's own key. The group's album
	// in the folder the track is in needs none, whatever the track is titled by now.
	if f.foldKey == "" && f.stated.Release == "" && f.stated.Group != "" {
		grouped := tr
		grouped.MBReleaseGroupID = f.stated.Group
		keys, err := albumChainKeys(ctx, tx, grouped, place)
		if err != nil {
			return f, err
		}
		led, how, err := albumLedTx(ctx, tx, quietLog, keys, 0, onGroup|onKey|onFold|onSpelling)
		if err != nil {
			return f, err
		}
		if led.id == album && how != ledKey && how != ledGroup {
			if _, same, err := oneKeyTx(ctx, tx, []string{keys.album, key}); err != nil {
				return f, err
			} else if !same {
				f.foldKey = keys.album
			}
		}
	}
	// A track that makes the album's key is its own, whatever else of it is folded, but for one
	// whose release group's id makes the key that the names of the others do.
	switch byGroup := f.groupID != "" && identity.KeyTitle(key) != ""; {
	case place.trashed:
		f.folded = true
	case f.album == key:
		f.folded = byGroup
	default:
		f.folded = f.foldKey != "" || f.releaseID != ""
	}
	if folder := albumKeyFolder(key); folder != "" && f.foldKey != "" {
		f.elsewhere = strings.TrimSuffix(key, folder) == strings.TrimSuffix(f.foldKey, albumKeyFolder(f.foldKey))
	}
	return f, nil
}

// heldTx is an item's filing on an album that has folds, or songs somebody put there, for a file
// that was at path, and the zero one on any other. A scan reads it before it writes the names the
// file has now. back says the item had no file until this one, which for one in the trash is the
// file it lost. was is the release ids the file named until this read, nil where it names them still.
func heldTx(ctx context.Context, tx *sql.Tx, itemID int64, path []byte, back bool, was *namedBefore) (filing, error) {
	var folds bool
	var file sql.NullInt64
	place := trackPlace{path: path}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entity_fold ef WHERE ef.entity_type = 'album' AND ef.entity_pid = al.pid)
				OR EXISTS(SELECT 1 FROM track ht WHERE ht.album_id = al.id AND ht.album_held = 1), ?2 AND `+inTrashExpr+`,
			(SELECT jf.file_id FROM item_file jf WHERE jf.item_id = t.item_id AND jf.role = 'primary')
		FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id WHERE t.item_id = ?1`, itemID, back).
		Scan(&folds, &place.trashed, &file); errors.Is(err, sql.ErrNoRows) {
		return filing{}, nil
	} else if err != nil || !folds && !place.trashed {
		return filing{}, err
	}
	if was != nil && file.Int64 == was.file {
		place.named = &was.ids
	}
	tr, err := loadTrackAtTx(ctx, tx, itemID, place)
	if err != nil {
		return filing{}, err
	}
	return filingTx(ctx, tx, itemID, tr, place)
}

// trackPlace is where a track's album key finds its folder: the path of its primary file, or
// for a track with none, one deleted and kept for its play history, the folder the album it
// sits on is keyed by. trashed says that its file is in the trash, or was until now. named is
// the release ids the file named there, where a read has recorded others since.
type trackPlace struct {
	path    []byte
	folder  string
	trashed bool
	named   *model.ReleaseIDs
}

// known reports whether the place names a folder at all.
func (p trackPlace) known() bool { return len(p.path) > 0 || p.folder != "" }

// anchorCredit is the artist a track's release group is anchored on (identity.AlbumAnchor).
func anchorCredit(tr model.Track) string {
	if of := bestOfAnother(tr); of != "" {
		return of
	}
	return identity.AlbumAnchor(tr.AlbumArtist, tr.AlbumArtists, ofVariousArtists(tr),
		identity.PerformerNames(tr.Artist, tr.Artists, tr.MBArtistIDs))
}

// albumChainKeys derives the identity of the album chain a track implies: the
// release-group anchor credit and the release-group and album keys. It is the one
// place the chain-key derivation lives, shared by resolveAlbumChain (via
// resolveAndLinkEntities) and the edit-rename pre-pass (editrename.go), so the two
// cannot drift on any input. Extracting only the anchor would leave the not-grouped
// guard behind: the raw ReleaseGroupKey of an anchorless titled track is a key no
// resolution path ever computes, and a caller deriving through the raw identity
// functions would key entities onto phantoms. Empty keys mean the track does not
// group; the anchor comes back regardless, since the album-artist entity resolves
// from it either way.
func albumChainKeys(ctx context.Context, tx *sql.Tx, tr model.Track, place trackPlace) (chainKeys, error) {
	anchor := anchorCredit(tr)
	artistMatchKey := identity.NameKey(anchor)
	if artistMatchKey == "" && tr.MBReleaseGroupID == "" {
		// No artist and no MBID (fully untagged): do not group. A title-only
		// release group would collide unrelated untagged albums (e.g. two
		// different "Greatest Hits"), so the track stays ungrouped until an
		// artist or MBID is known.
		return chainKeys{anchor: anchor}, nil
	}
	rgKey := identity.ReleaseGroupKey(tr.MBReleaseGroupID, artistMatchKey,
		identity.AlbumTitle(tr.Album, identity.StatedAlbumArtist(tr.AlbumArtist, tr.AlbumArtists)))
	if rgKey == "" {
		return chainKeys{anchor: anchor}, nil // non-album single: not grouped
	}
	// Key the album by release group and folder, not year or disc total. The tracks of
	// one release are often tagged inconsistently on both, and keying on either would
	// split one edition into separate album rows. The folder disambiguates editions kept
	// in folders of their own, a disc subfolder counting as its album's; two same-titled
	// records sharing a folder are one album, which audit reports by their repeated track
	// numbers. The album's year is kept from its members (deriveAlbumsTx) and
	// disc_total is recorded for display. A MusicBrainz release id keys the album
	// directly when present.
	folder := place.folder
	if len(place.path) > 0 {
		var err error
		if folder, err = albumFolderTx(ctx, tx, place.path); err != nil {
			return chainKeys{}, err
		}
	}
	// A group key that is a MusicBrainz id names the row holding that id, which may be
	// keyed by its title when the id came from enrichment or an edit. The album keys on
	// that row's key, so a file naming the group's id and no release id lands on the album
	// its untagged siblings sit on rather than on one of its own.
	base := rgKey
	if strings.TrimSpace(tr.MBReleaseID) == "" && strings.HasPrefix(rgKey, mbidKeyPrefix) {
		id, _, err := findReleaseGroupTx(ctx, tx, quietLog, rgKey)
		if err != nil {
			return chainKeys{}, err
		}
		if id != 0 {
			if err := tx.QueryRowContext(ctx, "SELECT match_key FROM release_group WHERE id = ?", id).Scan(&base); err != nil {
				return chainKeys{}, err
			}
		}
	}
	return chainKeys{anchor: anchor, group: rgKey, album: identity.AlbumKey(tr.MBReleaseID, base, 0, folder)}, nil
}

// quietLog drops what a lookup would log, for a read whose caller logs the same finding
// where it acts on it.
var quietLog logger = slog.New(slog.DiscardHandler)

// findReleaseGroupTx finds the release group an identity key names: the row holding the
// key, else the group a merge folded the key into (folded), else, for an mbid: key, the
// row holding that id in its mbid column. It returns 0 when none does.
func findReleaseGroupTx(ctx context.Context, tx *sql.Tx, log logger, key string) (id int64, folded bool, err error) {
	err = tx.QueryRowContext(ctx, "SELECT id FROM release_group WHERE match_key = ?", key).Scan(&id)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, false, err
	}
	if id, err = foldedEntityTx(ctx, tx, model.MergeReleaseGroup, key); err != nil || id != 0 {
		return id, id != 0, err
	}
	id, err = adoptEntityByMBIDTx(ctx, tx, log, "release_group", key)
	return id, false, err
}

// albumFolderTx is identity.AlbumFolder for the file at path, which needs the root of the
// library holding it. That is looked up only when the file's folder is named like a disc,
// the one case where the answer depends on it.
func albumFolderTx(ctx context.Context, tx *sql.Tx, path []byte) (string, error) {
	p := string(path)
	if _, ok := identity.DiscFolder(filepath.Base(filepath.Dir(p))); !ok {
		return filepath.Dir(p), nil
	}
	_, root, err := libraryOfTx(ctx, tx, p)
	if err != nil {
		return "", err
	}
	return identity.AlbumFolder(root, p), nil
}

// libraryOfTx returns the registered library that holds path and its root, or 0 and "" when
// none does. A library is a handful of rows, so the roots are read and compared in Go,
// which also serves a path no file row carries (a journal's, or the one a file moved from).
func libraryOfTx(ctx context.Context, tx *sql.Tx, path string) (id int64, root string, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, root FROM library")
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var lib int64
		var r []byte
		if err := rows.Scan(&lib, &r); err != nil {
			return 0, "", err
		}
		if len(r) > len(root) && pathx.UnderRoot(string(r), path) {
			id, root = lib, string(r)
		}
	}
	return id, root, rows.Err()
}

// resolveAlbumChain resolves the release_group and album for a track from the keys
// albumChainKeys derived, returning the album id (0 when the track does not group).
// MusicBrainz ids, when present, key the group/release directly (MBID-first), so two
// heuristic guesses for one release unify on the same id.
//
// The keys carry the anchor as the file states it, which for an album artist is the whole
// credit, while albumArtistID is the entity its primary resolved to.
//
// taking is the album the track is on where the release its file names is that album's to take. That
// release is the album's now, or the song's alone, so a
// fold does not lead it back, which a song merged into the album has left there or one read ahead
// of this. It makes a row of its own, and the album follows its songs onto that
// (reconcileAlbumRekeyTx), whichever of them was read first.
func resolveAlbumChain(ctx context.Context, tx *sql.Tx, log logger, tr model.Track, keys chainKeys, albumArtistID int64, taking takingAlbum, affected *affectedRollups) (int64, error) {
	if keys.group == "" || keys.album == "" {
		return 0, nil
	}
	al, how, err := albumLedTx(ctx, tx, log, keys, 0, onGroup|onKey|onFold|onSpelling|onID)
	if err == nil && how == ledFold && al.id == taking.id && strings.HasPrefix(keys.album, mbidKeyPrefix) {
		al, how, err = albumLedTx(ctx, tx, log, keys, 0, onID)
	}
	if err != nil {
		return 0, err
	}
	switch how {
	case ledFold, ledSpelling, ledGroup:
		// The album is under its own group, so the one the folded key names is not minted
		// beside it.
		return al.id, nil
	case ledKey, ledID:
		// The album stays in the group it has, so one that the track names is not minted.
		if err := groupFollowsArtistTx(ctx, tx, log, keys.group, albumArtistID, affected); err != nil {
			return 0, err
		}
		return al.id, nil
	}
	groupTitle := tr.Album
	if taking.id != 0 && !taking.own {
		// The names of a song merged into the album say nothing of the album's group.
		var group sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT rg.id, COALESCE(rg.title, al.title) FROM album al LEFT JOIN release_group rg ON rg.id = al.release_group_id WHERE al.id = ?", taking.id).
			Scan(&group, &groupTitle); err != nil {
			return 0, err
		}
		if group.Valid && normMBID(tr.MBReleaseGroupID) == "" {
			return newAlbumTx(ctx, tx, keys.album, group.Int64, tr, affected)
		}
	}
	rgID, err := resolveReleaseGroup(ctx, tx, log, keys.group, groupTitle, albumArtistID, tr.MBReleaseGroupID, affected)
	if err != nil {
		return 0, err
	}
	return newAlbumTx(ctx, tx, keys.album, rgID, tr, affected)
}

// resolveArtist finds-or-creates an artist by normalized match key, returning
// its id (0 when name is blank). Artists dedup by name (MBID-first unification of
// same-named artists is enrichment's job); a known MBID is recorded on the new
// row so enrichment and Subsonic artist info have it. A new artist is logged.
//
// Name-keyed is settled, despite release groups and albums being MBID-first. Keying
// artists that way does not remove duplicates, it changes which ones you get: an
// artist tagged across half a library forks into an mbid-keyed row and a name-keyed
// one, splitting on tag coverage rather than spelling, which is worse because partial
// tagging is normal. identity.ArtistKey spells the MBID-first form and is never called.
//
// An existing row with no id of its own takes one from a tag that now supplies it,
// so a Picard pass over a library scanned before it tagged lands the ids on a
// rescan. book.go and credits.go resolve contributors with mbid="", so those calls
// short-circuit and never write an id. A track's artist and album artist pair ids to names
// positionally through model.CreditMBIDs, so each artist of a credit takes its own.
//
// Nothing enforces uniqueness on artist.mbid, so this can leave two rows sharing
// one, exactly as ApplyArtistEnrichment can. That is what audit's duplicate_artist
// reports and what merge fixes.
func resolveArtist(ctx context.Context, tx *sql.Tx, name, mbid string, affected *affectedRollups) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, nil
	}
	mk := identity.NameKey(name)
	if mk == "" {
		return 0, nil
	}
	mbid = normMBID(mbid)
	var id int64
	var cur string
	err := tx.QueryRowContext(ctx,
		"SELECT id, COALESCE(mbid,'') FROM artist WHERE match_key = ?", mk).Scan(&id, &cur)
	if errors.Is(err, sql.ErrNoRows) {
		// A spelling a merge retired resolves to the artist it folded into.
		folded, ferr := foldedEntityTx(ctx, tx, model.MergeArtist, mk)
		if ferr != nil {
			return 0, ferr
		}
		if folded != 0 {
			err = tx.QueryRowContext(ctx, "SELECT id, COALESCE(mbid,'') FROM artist WHERE id = ?", folded).Scan(&id, &cur)
		}
	}
	if err == nil {
		// Free in both steady states, an artist that already has an id and the
		// untagged majority: the fill is reached at most once per artist per scan,
		// when a tag supplies an id the row lacks.
		if cur != "" || mbid == "" {
			return id, nil
		}
		return id, fillArtistIDTx(ctx, tx, id, mbid)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	newPID := model.NewPID()
	r, err := tx.ExecContext(ctx,
		"INSERT INTO artist(pid, name, sort_key, name_key, match_key, mbid) VALUES (?,?,?,?,?,?)",
		string(newPID), name, model.SortKey(name), model.SortKey(name), mk, nullStr(mbid))
	if err != nil {
		return 0, err
	}
	id, err = r.LastInsertId()
	if err != nil {
		return 0, err
	}
	affected.created("artist", id)
	return id, appendChange(ctx, tx, "artist", newPID, model.OpCreate)
}

// fillArtistIDTx gives an artist with no id the one a file lists beside its name, unless a lock
// holds it without. Only a real write emits a delta, so a no-op rescan stays change_log-silent.
// A Picard retag is the most common way an id lands on an artist that already took a name-keyed
// art no-match, so the marker is re-opened here too.
func fillArtistIDTx(ctx context.Context, tx *sql.Tx, id int64, mbid string) error {
	wrote, err := fillEntityFieldTx(ctx, tx, model.MergeArtist, "artist", "mbid", id, normMBID(mbid))
	if err != nil || !wrote {
		return err
	}
	if err := artistMBIDLandedTx(ctx, tx, id); err != nil {
		return err
	}
	if err := artistIDSettledTx(ctx, tx, id); err != nil {
		return err
	}
	var pid string
	if err := tx.QueryRowContext(ctx, "SELECT pid FROM artist WHERE id = ?", id).Scan(&pid); err != nil {
		return err
	}
	return appendChange(ctx, tx, "artist", model.PID(pid), model.OpUpdate)
}

// resolveReleaseGroup finds-or-creates a release group by its identity key, adopting a
// row that already holds the key's MusicBrainz id when the key itself misses.
//
// An existing row without a primary artist takes the one given; one that has one follows its
// tracks once they are filed (settleGroupArtistsTx).
//
// The secondary lookup exists because enrichment fills the mbid column without moving
// the row's key, so a file that later arrives carrying that id computes an mbid: key
// that no row has. Adoption joins it to the row already holding its identity instead of
// forking a second one, and writes nothing, so there is no delta to reconcile. See
// adoptEntityByMBIDTx for why forward re-keying is not the answer.
func resolveReleaseGroup(ctx context.Context, tx *sql.Tx, log logger, key, title string, primaryArtistID int64, mbid string, affected *affectedRollups) (int64, error) {
	id, folded, err := findReleaseGroupTx(ctx, tx, log, key)
	// A key a merge retired resolves to the group it folded into, which keeps its own
	// primary artist: the folded key's anchor is the one the merge did away with, and
	// adopting it would flip the group between the two on every scan.
	if err != nil || folded {
		return id, err
	}
	if id != 0 {
		return id, setGroupArtistTx(ctx, tx, id, primaryArtistID, affected)
	}
	pid := model.NewPID()
	r, err := tx.ExecContext(ctx,
		"INSERT INTO release_group(pid, title, sort_key, primary_artist_id, type, match_key, mbid) VALUES (?,?,?,?,?,?,?)",
		string(pid), title, model.SortKey(title), nullInt64(primaryArtistID), "album", key, nullStr(normMBID(mbid)))
	if err != nil {
		return 0, err
	}
	id, err = r.LastInsertId()
	if err != nil {
		return 0, err
	}
	affected.created("release_group", id)
	return id, appendChange(ctx, tx, "release_group", pid, model.OpCreate)
}

// groupFollowsArtistTx keeps the release group a track's key names on its album artist when
// the track's album was kept rather than resolved. It makes no group, and one a merge folded
// the key into keeps its own artist (resolveReleaseGroup).
func groupFollowsArtistTx(ctx context.Context, tx *sql.Tx, log logger, key string, artistID int64, affected *affectedRollups) error {
	id, folded, err := findReleaseGroupTx(ctx, tx, log, key)
	if err != nil || folded || id == 0 {
		return err
	}
	return setGroupArtistTx(ctx, tx, id, artistID, affected)
}

// ownGroupTx puts an album that a track has just come back to alone, as from the trash, in a release group
// of its own names. The one it was in may have gone on meanwhile, by an edit or as a compilation, under
// those of an edition that stood, which an edition without a song is no reason to hold back.
func ownGroupTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, affected *affectedRollups) error {
	var album, group, artist int64
	var pid, key, title, was string
	err := tx.QueryRowContext(ctx, `SELECT al.id, al.pid, al.match_key, al.title, rg.id, rg.match_key, COALESCE(t.album_artist_id, 0) FROM track t
		JOIN album al ON al.id = t.album_id JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?1 AND t.album_held = 0 AND al.match_key LIKE 'al:rg:%' AND rg.match_key LIKE 'rg:%'
			AND NOT EXISTS (SELECT 1 FROM track t `+liveMembers+` WHERE t.album_id = al.id AND t.item_id <> ?1)`, itemID).
		Scan(&album, &pid, &key, &title, &group, &was, &artist)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	credit, _ := identity.KeyArtist(key)
	own := "rg:" + credit + "\x1f" + identity.KeyTitle(key)
	if _, same, err := oneKeyTx(ctx, tx, []string{own, was}); err != nil || same {
		return err
	}
	if led, _, err := findReleaseGroupTx(ctx, tx, log, own); err != nil || led == group {
		return err
	}
	to, err := resolveReleaseGroup(ctx, tx, log, own, title, artist, "", affected)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE album SET release_group_id = ? WHERE id = ?", to, album); err != nil {
		return err
	}
	if err := noteRegroupedTx(ctx, tx, album, group, to); err != nil {
		return err
	}
	for _, id := range []int64{group, to} {
		if err := addRGChainToAffected(ctx, tx, id, affected); err != nil {
			return err
		}
	}
	return appendChange(ctx, tx, "album", model.PID(pid), model.OpUpdate)
}

// setGroupArtistTx gives a release group that has no artist the one a track of it names. One
// that has an artist keeps it until the group's tracks are counted (settleGroupArtistsTx).
func setGroupArtistTx(ctx context.Context, tx *sql.Tx, id, artistID int64, affected *affectedRollups) error {
	if id == 0 || artistID == 0 {
		return nil
	}
	affected.rgs[id] = true
	r, err := tx.ExecContext(ctx, "UPDATE release_group SET primary_artist_id = ? WHERE id = ? AND primary_artist_id IS NULL", artistID, id)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return err
	}
	affected.artists[artistID] = true
	// The group's artist is readable state (entity info serves it, and browse keys on it),
	// so a delta-sync consumer needs to be told it moved.
	var pid model.PID
	if err := tx.QueryRowContext(ctx, "SELECT pid FROM release_group WHERE id = ?", id).Scan(&pid); err != nil {
		return err
	}
	return appendChange(ctx, tx, "release_group", pid, model.OpUpdate)
}

// settleGroupArtistsTx gives each of the release groups the artist most of its tracks name, and
// recounts the artists it changes. One that has none takes it too: a rename makes a group before its
// artist is known, and a song held on the album fills none in (resolveAndLinkEntities). The tracks of a group keyed on a MusicBrainz id can disagree,
// and its artist is not that of the last one edited or read. One that as many name as any other
// stays, and so does the artist of a group that a merge brought others' tracks into, or of one
// keyed by its names, which say whose it is, for as long as a track names it, unless the key has come to
// name the other, as a best-of's does that is a compilation now. A merge is known
// by a fold a track of the album still states the title of: one that none does holds nothing
// there, and goes when its folder is left.
func settleGroupArtistsTx(ctx context.Context, tx *sql.Tx, groups []int64, now int64) error {
	type count struct {
		id, artist, named, top, most int64
		pid                          model.PID
		merged                       bool
		key                          string
	}
	var out []count
	const votes = `(SELECT t.album_artist_id AS artist, COUNT(*) AS n, MIN(t.item_id) AS first FROM album al JOIN track t ON t.album_id = al.id ` + votingMembers + `
		WHERE al.release_group_id = rg.id AND t.album_artist_id IS NOT NULL GROUP BY t.album_artist_id ORDER BY n DESC, first LIMIT 1)`
	err := chunkSlice(groups, idBatchSize, func(chunk []int64) error {
		rows, err := tx.QueryContext(ctx, `SELECT rg.id, rg.pid, COALESCE(rg.primary_artist_id, 0),
				(SELECT COUNT(*) FROM album al JOIN track t ON t.album_id = al.id `+votingMembers+`
					WHERE al.release_group_id = rg.id AND t.album_artist_id = rg.primary_artist_id),
				COALESCE((SELECT artist FROM `+votes+`), 0), COALESCE((SELECT n FROM `+votes+`), 0),
				rg.match_key NOT LIKE 'mbid:%' OR EXISTS(SELECT 1 FROM entity_fold f WHERE f.entity_type = 'release_group' AND f.entity_pid = rg.pid)
					OR EXISTS(SELECT 1 FROM album al JOIN entity_fold f ON f.entity_type = 'album' AND f.entity_pid = al.pid
						JOIN track t ON t.album_id = al.id `+votingMembers+` WHERE al.release_group_id = rg.id AND t.album = f.name COLLATE NOCASE), rg.match_key
			FROM release_group rg WHERE rg.id IN `+inArray, idArray(chunk))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c count
			if err := rows.Scan(&c.id, &c.pid, &c.artist, &c.named, &c.top, &c.most, &c.merged, &c.key); err != nil {
				return err
			}
			if c.most > c.named {
				out = append(out, c)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	artists := map[int64]bool{}
	for _, c := range out {
		if c.merged && c.named != 0 {
			credit, _ := identity.KeyArtist(c.key)
			if named, err := artistOfNameTx(ctx, tx, credit); err != nil {
				return err
			} else if named != c.top {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE release_group SET primary_artist_id = ? WHERE id = ?", c.top, c.id); err != nil {
			return err
		}
		artists[c.top] = true
		if c.artist != 0 {
			artists[c.artist] = true
		}
		if err := appendChange(ctx, tx, "release_group", c.pid, model.OpUpdate); err != nil {
			return err
		}
	}
	return refreshRollupSubset(ctx, tx, ids(artists), artistRollupSelect, now)
}

// newAlbumTx makes the specific release/edition an identity key that led to no row names
// (resolveAlbumChain), recording its disc total and MusicBrainz release id when known. Its
// year, label, barcode, catalog number, country and medium are not part of its key and come
// from its members (deriveAlbumsTx), as every album's that a resolve touches do.
//
// A file carrying a release-group id but no release id keys its album on the key of the
// group row holding that id (albumChainKeys), so it lands beside its untagged siblings. A
// partial retag of release ids still splits, since the untagged members keep computing
// the heuristic key. The common Picard case carries both ids and adopts at both rungs.
//
// Adopting here can also leave a childless release group behind: if the file's anchor
// resolves a different group, resolveReleaseGroup mints one, then the album adopted here
// belongs to another group and a hit never repoints release_group_id. orphan.go sweeps
// the empty group (album before release_group), so it costs a create/delete delta pair
// per scan rather than leaking a row.
func newAlbumTx(ctx context.Context, tx *sql.Tx, key string, releaseGroupID int64, tr model.Track, affected *affectedRollups) (int64, error) {
	newPID := model.NewPID()
	r, err := tx.ExecContext(ctx,
		`INSERT INTO album(pid, release_group_id, title, sort_key, title_key, title_joined_key, disc_total, mbid, match_key)
			VALUES (?,?,?,?,?,?,?,?,?)`,
		string(newPID), nullInt64(releaseGroupID), tr.Album, model.SortKey(tr.Album), model.SortKey(tr.Album),
		joinedKey(tr.Album), nullInt(tr.DiscTotal), nullStr(normMBID(tr.MBReleaseID)), key)
	if err != nil {
		return 0, err
	}
	id, err := r.LastInsertId()
	if err != nil {
		return 0, err
	}
	affected.created("album", id)
	return id, appendChange(ctx, tx, "album", newPID, model.OpCreate)
}

// adoptEntityByMBIDTx looks a release group or album up by its mbid column when an
// mbid:-form identity key found nothing, returning 0 when no row holds that id. table
// is a caller constant, never caller text.
//
// The invariant it establishes: match_key is the primary identity index, and the mbid
// column is a secondary one, consulted only when an mbid: key misses. db verify does not
// compare the two, so nothing else has to be taught the rule.
//
// Adoption, not a forward re-key onto the mbid key, and the difference is not a
// preference:
//
//   - At the album rung a forward re-key is a fork for as long as only some of the files
//     name the id: the album's untagged members would compute the heuristic key, miss the
//     now-mbid-keyed row, and mint a fresh album that keeps accumulating them.
//     reconcileAlbumRekeyTx carries a row onto an mbid key only once the last of its own
//     songs has gone there.
//   - At the group rung it churns forever. An untagged member computes rg:…, misses, and
//     inserts a new release group, while resolveAlbumChain still hits its album by that
//     album's unchanged al:rg:… key and a hit never repoints release_group_id. The new
//     group is born childless, orphan.go sweeps it, and the next scan mints it again.
//
// Nothing enforces uniqueness on either mbid column (see 03_entities.sql), so more than
// one row can answer. A release group with tracks goes ahead of one an edit left without, the
// lowest id wins for determinism and the extra hits are logged,
// which is the shape setAlbumMBIDTx already uses for its own collision; audit's
// duplicate_album and duplicate_release_group report the pair for merge to collapse.
//
// It writes nothing, so it needs no lock check: the EditEntityFields clear escape hatch
// empties the column, which makes a cleared-and-locked entity invisible here by
// construction.
func adoptEntityByMBIDTx(ctx context.Context, tx *sql.Tx, log logger, table, key string) (int64, error) {
	mbid, ok := strings.CutPrefix(key, mbidKeyPrefix)
	if !ok || mbid == "" {
		return 0, nil
	}
	order := "e.id"
	if table == "release_group" {
		order = "NOT " + groupHasTracks("e.id") + ", e.id"
	}
	rows, err := tx.QueryContext(ctx,
		"SELECT e.id FROM "+table+" e WHERE e.mbid = ? ORDER BY "+order+" LIMIT 2", mbid)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if len(ids) > 1 {
		log.Warn("scan: MBID held by more than one entity; adopting one",
			"table", table, "mbid", mbid, "adopted", ids[0], "other", ids[1])
	}
	return ids[0], nil
}

// fillEntityFieldTx fills one empty entity column and reports whether it wrote. The
// lock keeps a curated value, including a deliberately empty one the WHERE clause
// alone would refill. An unlocked row says who emptied the column, so it goes with the
// fill. table and column are caller constants, never caller text.
func fillEntityFieldTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity,
	table, column string, id int64, value string) (bool, error) {
	if value == "" {
		return false, nil
	}
	locked, err := entityFieldLockedTx(ctx, tx, string(entityType), id, column)
	if err != nil || locked {
		return false, err
	}
	r, err := tx.ExecContext(ctx,
		"UPDATE "+table+" SET "+column+" = ? WHERE id = ? AND ("+column+" IS NULL OR "+column+" = '')",
		value, id)
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = ? AND locked = 0",
		string(entityType), id, column)
	return true, err
}

// clearUnmatchedEntityMarkerTx removes one entity's no-match enrichment marker so a
// pass re-queues it on new evidence. It is a no-op on a matched marker, which records
// a real write.
func clearUnmatchedEntityMarkerTx(ctx context.Context, tx *sql.Tx, entityType string, entityID int64) error {
	_, err := tx.ExecContext(ctx,
		"DELETE FROM entity_enrichment WHERE entity_type = ? AND entity_id = ? AND matched = 0",
		entityType, entityID)
	return err
}

// clearUnmatchedAlbumMarkerTx removes an album's no-match enrichment marker so a pass
// re-queues it. It is a no-op on a matched marker; see deriveAlbumsTx.
func clearUnmatchedAlbumMarkerTx(ctx context.Context, tx *sql.Tx, albumID int64) error {
	return clearUnmatchedEntityMarkerTx(ctx, tx, model.EnrichAlbumType, albumID)
}

// clearEntityMarkerTx removes an entity's enrichment marker whatever it recorded, for the
// callers that undo a match outright by clearing the MusicBrainz id it was made on.
func clearEntityMarkerTx(ctx context.Context, tx *sql.Tx, entityType string, entityID int64) error {
	_, err := tx.ExecContext(ctx,
		"DELETE FROM entity_enrichment WHERE entity_type = ? AND entity_id = ?",
		entityType, entityID)
	return err
}

// clearAlbumMarkerTx removes an album's enrichment marker whatever it recorded; see
// clearEntityMarkerTx.
func clearAlbumMarkerTx(ctx context.Context, tx *sql.Tx, albumID int64) error {
	return clearEntityMarkerTx(ctx, tx, model.EnrichAlbumType, albumID)
}

// resolveGenre finds-or-creates a genre/mood entity by (facet, match key).
func resolveGenre(ctx context.Context, tx *sql.Tx, facet model.GenreFacet, name string) (int64, error) {
	mk := identity.MatchKey(name)
	if mk == "" {
		return 0, nil
	}
	var id int64
	err := tx.QueryRowContext(ctx,
		"SELECT id FROM genre WHERE facet = ? AND match_key = ?", string(facet), mk).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if folded, err := foldedEntityTx(ctx, tx, model.MergeGenre, genreFoldKey(facet, mk)); err != nil || folded != 0 {
		return folded, err
	}
	pid := model.NewPID()
	r, err := tx.ExecContext(ctx,
		"INSERT INTO genre(pid, facet, name, match_key, sort_key) VALUES (?,?,?,?,?)",
		string(pid), string(facet), name, mk, model.SortKey(name))
	if err != nil {
		return 0, err
	}
	id, err = r.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, appendChange(ctx, tx, "genre", pid, model.OpCreate)
}

// syncItemGenres replaces an item's genre set. The adapter usually supplies
// already-split genres; rawGenre is re-split as a fallback (e.g. a single tag
// holding "Rock; Pop"). Replace semantics so a retag that drops a genre updates
// the links. Duplicates are removed by match key, preserving first-seen casing.
func syncItemGenres(ctx context.Context, tx *sql.Tx, itemID int64, genres []string, rawGenre string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM item_genre WHERE item_id = ?", itemID); err != nil {
		return err
	}
	names := dedupGenres(genres)
	if len(names) == 0 {
		names = identity.SplitGenres(rawGenre)
	}
	for _, name := range names {
		gid, err := resolveGenre(ctx, tx, model.FacetGenre, name)
		if err != nil {
			return err
		}
		if gid == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR IGNORE INTO item_genre(item_id, genre_id) VALUES (?, ?)", itemID, gid); err != nil {
			return err
		}
	}
	return nil
}

// dedupGenres splits any residual separators in already-listed genres and
// removes duplicates by match key, preserving first-seen display casing. A
// provider that returns one "Rock/Pop" element is still normalized to two.
func dedupGenres(genres []string) []string {
	var out []string
	seen := make(map[string]bool, len(genres))
	for _, g := range genres {
		for _, name := range identity.SplitGenres(g) {
			mk := identity.MatchKey(name)
			if mk == "" || seen[mk] {
				continue
			}
			seen[mk] = true
			out = append(out, name)
		}
	}
	return out
}

// syncSearchFTS rebuilds a track's search row (trackSearchRowTx) from the values the
// caller just stored.
func syncSearchFTS(ctx context.Context, tx *sql.Tx, itemID int64, tr model.Track) error {
	r, err := trackSearchRowTx(ctx, tx, itemID, tr)
	if err != nil {
		return err
	}
	return writeSearchRowTx(ctx, tx, itemID, r)
}
