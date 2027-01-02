package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds the per-member detach. The release id a track's file names ties it to the
// album that leads to (releaseids.go), and its release group's to that group, and an edit takes it
// off only by giving it an album of another title. Clearing the entity's id (the whole-entity
// escape hatch in entityedit.go) takes every member with it. Detach is the item-level gesture for a
// member that keeps its title: it re-resolves one member with both ids forced empty, so the member
// lands on the chain a scan of its tags and folder alone would compute.
//
// The reverse direction carries. When a read of its file takes a detached member back, the
// album it had since goes with the last such member: the scan re-key reconciliation makes it one
// with the release's (carryAlbumTx), stars and art along.

// DetachItemFromMBIDAlbum moves one track off an album chain that a MusicBrainz id ties it to
// and onto the heuristic album chain its own tags and folder imply. Three shapes qualify: an album
// keyed on its own release id or holding one, an album whose heuristic key embeds an mbid-keyed
// group, and one in the group whose id the track's file names. The album it leaves keeps its
// identity, curation, and remaining members; the member joins a heuristic twin when one already
// exists on the computed key, and otherwise gets a fresh, bare album row. A heuristic release group
// above the album is reused, since only the release id is being disowned; an mbid-keyed one is left
// behind the same way the album is.
//
// A track somebody put on the album by its pid is let go (letGoTx), whatever ids there are.
//
// An album's only track takes the album along (takeAlongTx): the row gives up its id and goes where
// the track's names put it, or into a twin there, so the report can name one album as both the one
// left and the one landed on. Where songs were put on an album that holds a release id, the last of its
// own leaves the album to them, keyed on that id from then on. One that only its group's id ties has
// none to be known by without that track, and goes along with them.
//
// The linkage is derived rather than curated, so nothing here records a lock: the file's
// tags still name the release, and the durable fix is to strip them, which the facade's
// write-back does. Without that, any scan that re-resolves this item re-adopts it (the
// caller's warning spells out which scans those are). The strip owed is each tag whole, the album's
// where it leads back there, and the group's where the member left that too or it alone tied the
// member (releaseStripsFollowTx).
//
// A member that a lock on the album's id, or its group's, keeps there while its file names another
// release is freed of the lock instead: its file's ids are none of the album's, so they stay in it
// and take the member where they lead, as a scan of it off that album would.
//
// The refusals are CodeInvalid, each with a ReasonDetach reason and a model.DetachRefusal
// as its cause, apart from an item with no track row at all, which is CodeNotFound. A
// non-track item, or a track on no album, has no album chain to leave. A member no id ties to its
// album already resolves from its own tags. One of several whose own tags and folder key the album
// would be left there by the re-resolve, and so would one whose key a merge folded into it, or that
// other songs of the album have folded into it. The messages point at what takes it off instead.
//
// A member the detach would leave where it is, already off any id or kept on its album by
// its own tags or a fold, whose files still owe a strip, its own detach's or an mbid
// clear's, has only the strip left to do. With strip set (the facade's write-back) that is
// no refusal: the report names the album and group the member sits under, OldAlbumPID is
// empty, and nothing is written. Without it the refusal says to detach again with
// write-back.
func (s *Store) DetachItemFromMBIDAlbum(ctx context.Context, itemPID model.PID, strip bool) (*model.DetachReport, error) {
	const op = "store.Detach"
	rep := &model.DetachReport{ItemPID: itemPID}
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := itemIDKindByPIDTx(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		if kind != string(model.KindTrack) {
			return refuseDetach(op, model.ReasonDetachNotTrack, model.DetachRefusal{ItemPID: itemPID}, "detach applies to a track, not a "+kind+" item")
		}
		affected := newAffectedRollups()
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		err = detachTx(ctx, tx, s.log, itemID, strip, rep)
		if _, refused := errors.AsType[*model.DetachRefusal](err); refused {
			return err
		}
		if err == nil {
			err = affected.collect(ctx, tx, itemID)
		}
		if err == nil {
			err = settleFiledTx(ctx, tx, s.log, affected, nowNS())
		}
		if err == nil && rep.NewAlbumPID != "" {
			err = detachedToTx(ctx, tx, itemID, rep) // the album it came to may be one with another by now
		}
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

func refuseDetach(op string, reason waxerr.Reason, r model.DetachRefusal, msg string) error {
	r.Msg = msg
	return &waxerr.Error{Code: waxerr.CodeInvalid, Op: op, Err: &r, Reason: reason}
}

// detachTx is DetachItemFromMBIDAlbum for the track itemID, filling in rep. It has written nothing
// where it refuses, but for a move that turned out to be none.
func detachTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, strip bool, rep *model.DetachReport) error {
	const op = "store.Detach"
	refusal := model.DetachRefusal{ItemPID: rep.ItemPID}
	refuse := func(reason waxerr.Reason, msg string) error { return refuseDetach(op, reason, refusal, msg) }

	var albumID, rgID sql.NullInt64
	var albumPID, albumKey, rgPID, albumMBID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT al.id, al.pid, al.match_key, rg.id, rg.pid, al.mbid FROM track t
		LEFT JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?`, itemID).
		Scan(&albumID, &albumPID, &albumKey, &rgID, &rgPID, &albumMBID)
	if errors.Is(err, sql.ErrNoRows) {
		return waxerr.New(waxerr.CodeNotFound, op, "item has no track row")
	}
	if err != nil {
		return err
	}
	if !albumID.Valid {
		return refuse(model.ReasonDetachNoAlbum, "this item sits on no album, so there is nothing to detach it from")
	}
	refusal.AlbumPID, refusal.ReleaseGroupPID = model.PID(albumPID.String), model.PID(rgPID.String)
	affected := newAffectedRollups()
	if held, _, err := heldTrackTx(ctx, tx, itemID); err != nil {
		return err
	} else if held {
		if err := letGoTx(ctx, tx, log, itemID, affected); err != nil {
			return err
		}
		return detachedTx(ctx, tx, itemID, refusal.AlbumPID, affected, rep)
	}
	tr, _, place, err := loadTrackForEditTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	setAside, err := setAsideIDsTx(ctx, tx, itemID, albumID.Int64, place)
	if err != nil {
		return err
	}
	files, err := owableItemFilesTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	kept := setAside != (model.ReleaseIDs{})
	groupNamed := map[int64][]string{} // the files whose group id leads to the album's group
	if !kept {
		if groupNamed, err = namingGroupTx(ctx, tx, rgID.Int64, files); err != nil {
			return err
		}
	}
	// An id in the member's file ties it, and so does the one its album or the group above that is
	// keyed on, or holds in its column alone as a match leaves it: each takes it back at the next
	// re-resolve.
	groupKeyed := strings.HasPrefix(albumKey.String, heuristicAlbumKeyPrefix+mbidKeyPrefix)
	switch {
	case groupKeyed:
		refusal.Holder = model.MergeReleaseGroup
	case strings.HasPrefix(albumKey.String, mbidKeyPrefix) || albumMBID.String != "":
		refusal.Holder = model.MergeAlbum
	case len(groupNamed) > 0:
		refusal.Holder = model.MergeReleaseGroup
	}
	// stays answers a member the detach would leave where it is, and is done when its
	// files still owe a strip, a detach's or a clear's, which is all such a detach can
	// do: with strip, the report names where the member sits and the facade's
	// write-back pays the strips, those of a release's values too; without, the refusal
	// says to strip an id.
	stillHolds := "" // what a refusal says of a file that owes only such a value
	stays := func(why string) (bool, error) {
		var owes, owesValue bool
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(d.tag_key IN (?, ?)), 0), COALESCE(MAX(d.tag_key IN (`+quotedList(albumValueKeys)+`)), 0) FROM item_file itf
			JOIN file_diagnostic d ON d.file_id = itf.file_id AND d.origin = ? AND d.code = ?
			WHERE itf.item_id = ? AND d.strip <> ''`, model.OwedAlbumMBID, model.OwedReleaseGroupMBID,
			string(model.OriginEdit), string(model.DiagTagWriteOwed), itemID).Scan(&owes, &owesValue); err != nil {
			return true, err
		}
		switch {
		case (owes || owesValue) && strip:
			rep.NewAlbumPID, rep.NewReleaseGroupPID = refusal.AlbumPID, refusal.ReleaseGroupPID
			return true, nil
		case owes:
			return true, refuse(model.ReasonDetachStripOwed,
				why+", but its file still names an id the catalog gave up: detach it again with write-back to strip it, or pay what it owes")
		case owesValue:
			stillHolds = "; its file still holds a value of a release the catalog gave up: pay what it owes to take that off"
		}
		return false, nil
	}
	if refusal.Holder == "" && !kept {
		why := "no MusicBrainz id ties this item to album " + albumPID.String
		if done, err := stays(why); done {
			return err
		}
		return refuse(model.ReasonDetachNoID, why+", so it already resolves from its own tags"+stillHolds)
	}

	// loadTrackForEditTx filled these from the keys of the rows the member sits on.
	// Emptying both is the whole detach, but for ids a lock set aside: everything below is
	// the ordinary re-resolve an item edit runs.
	tr.MBReleaseID, tr.MBReleaseGroupID = setAside.Release, setAside.Group
	// The re-resolve lands the member on the album holding the key its own tags and
	// folder make, or the one that key is folded into. That is this album when it
	// holds its id in its column alone, as enrichment or a hand set leaves one, and for a
	// member of a folder a merge folded in; only a member a file's own id adopted from
	// elsewhere leaves.
	keys, err := albumChainKeys(ctx, tx, tr, place)
	if err != nil {
		return err
	}
	led, err := ownNamesLeadTx(ctx, tx, itemID, albumID.Int64, albumKey.String, keys)
	if err != nil {
		return err
	}
	// Songs put on the album are no reason for it to stay (albumhold.go).
	var others, live int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM track WHERE album_id = ?1 AND item_id <> ?2 AND album_held = 0),
		(SELECT COUNT(*) FROM track t `+liveMembers+` WHERE t.album_id = ?1 AND t.item_id <> ?2 AND t.album_held = 0)`, albumID.Int64, itemID).Scan(&others, &live); err != nil {
		return err
	}
	if err := affected.collect(ctx, tx, itemID); err != nil {
		return err
	}
	last := keys.album != "" && (others == 0 || live == 0 && (led.own || led.fold != foldNone))
	left := false // to the songs put on it, by the release id it holds
	if last && albumMBID.String != "" {
		if left, err = holdsSongsTx(ctx, tx, albumID.Int64); err != nil {
			return err
		}
	}
	if left && led.own {
		// The names that lead back to it are the song's, and it is known by the id from here on.
		if _, err := rewriteOrMergeEntityKeyTx(ctx, tx, model.MergeAlbum, albumID.Int64, refusal.AlbumPID, mbidKeyPrefix+normMBID(albumMBID.String)); err != nil {
			return err
		}
		led.own = false
	}
	if last && !left {
		if err := takeAlongTx(ctx, tx, log, itemID, albumID.Int64, tr, place, files, affected); err != nil {
			return err
		}
		if err := guestsGiveUpTx(ctx, tx, itemID); err != nil {
			return err
		}
		if err := giveUpIDsTx(ctx, tx, itemID, ""); err != nil {
			return err
		}
		return detachedTx(ctx, tx, itemID, refusal.AlbumPID, affected, rep)
	}
	leave := "retag its file's album or move the file to another folder"
	switch {
	case led.own:
		why := "this item's own tags and folder place it on album " + albumPID.String
		if refusal.Holder == model.MergeAlbum {
			why += ", which holds its MusicBrainz id in its column alone"
		} else {
			why += " of release group " + rgPID.String + ", whose id its file names"
		}
		if done, err := stays(why); done {
			return err
		}
		// A scan leaves the songs of a locked id where they are, whatever their files say.
		if locked, err := onLockedIDTx(ctx, tx, itemID); err != nil {
			return err
		} else if locked {
			leave = "edit the item's album, as the id is locked and holds it whatever its file says,"
		}
		leave += " to take it off"
		if refusal.Holder == model.MergeAlbum {
			leave += ", or clear the id from the whole album"
		}
		return refuse(model.ReasonDetachOwnTags, why+", so a detach would leave it where it is: "+leave)
	case led.fold == foldMerged:
		why := "this item's own tags and folder lead back to album " + albumPID.String + " through a merge's fold"
		if done, err := stays(why); done {
			return err
		}
		return refuse(model.ReasonDetachFolded, why+", so a detach would leave it where it is: "+
			"forget the fold its folder's key has to take that folder back out")
	case led.fold == foldShared:
		why := "this item's own tags and folder lead back to album " + albumPID.String + ", which answers to them for other songs of that folder"
		if done, err := stays(why); done {
			return err
		}
		return refuse(model.ReasonDetachFolded, why+", so a detach would leave it where it is: "+leave+
			" to take it off, or forget the fold that key has to take the folder out")
	}

	// Which ids that lead to the album each file names, read before the member goes: one the album
	// holds, or one that leads there by a fold, as that of an album merged into it.
	albumNamed := map[int64][]string{}
	if !kept {
		if albumNamed, err = detachNamedTx(ctx, tx, model.MergeAlbum, albumID, files); err != nil {
			return err
		}
		for _, f := range files {
			if len(albumNamed[f]) > 0 {
				continue
			}
			ids, err := fileReleaseIDsTx(ctx, tx, f)
			if err != nil {
				return err
			}
			if to, err := albumByReleaseIDTx(ctx, tx, ids.Release); err != nil {
				return err
			} else if to != nil && to.id == albumID.Int64 {
				albumNamed[f] = []string{ids.Release}
			}
		}
	}
	// The album is left whatever comes, so its strip is owed now, where the move can
	// put back over it a set the album it lands on owes.
	user := model.Attribution{Source: model.SourceUser}
	if err := noteNamedStripsTx(ctx, tx, files, albumNamed, model.OwedAlbumMBID, true, user); err != nil {
		return err
	}
	if led.alone {
		if err := dropFoldTx(ctx, tx, model.MergeAlbum, keys.album); err != nil {
			return err
		}
	}
	if _, err := resolveAndLinkEntities(ctx, tx, log, resolveIn{itemID: itemID, tr: tr, place: place, leaves: true}, affected); err != nil {
		return err
	}
	// What the ids left in the files lead to is asked anew, now that the member and any fold for it
	// alone are gone from the album.
	if err := releaseStripsFollowTx(ctx, tx, itemID, user); err != nil {
		return err
	}
	// The group's id was all that tied the member, so it comes off though the member's names may have
	// kept it in the group.
	if refusal.Holder == model.MergeReleaseGroup {
		if err := oweGroupStripTx(ctx, tx, groupNamed); err != nil {
			return err
		}
	}
	if err := giveUpIDsTx(ctx, tx, itemID, ""); err != nil {
		return err
	}
	if err := detachedTx(ctx, tx, itemID, refusal.AlbumPID, affected, rep); err != nil {
		return err
	}
	// Read where the member landed, which the prediction above should have seen. A
	// detach that moved nothing is refused, rolling back everything above.
	if rep.NewAlbumPID == refusal.AlbumPID {
		return refuse(model.ReasonDetachUnmoved, "the re-resolve left this item on album "+albumPID.String+", so there is nothing to detach")
	}
	return nil
}

// detachedTx finishes a detach that left the album pid left: the rollups, the report, and the
// member's delta. Its own columns are unchanged, but which album it belongs to is not, so a delta
// consumer has to refetch it. A fresh album row emitted its own create.
func detachedTx(ctx context.Context, tx *sql.Tx, itemID int64, left model.PID, affected *affectedRollups, rep *model.DetachReport) error {
	if err := dropMootIDsOwedTx(ctx, tx, itemID); err != nil {
		return err
	}
	if err := affected.collect(ctx, tx, itemID); err != nil {
		return err
	}
	if err := maintainRollupsTx(ctx, tx, affected, nowNS()); err != nil {
		return err
	}
	rep.OldAlbumPID = left
	if err := detachedToTx(ctx, tx, itemID, rep); err != nil {
		return err
	}
	return appendItemUpdateTx(ctx, tx, itemID)
}

// detachedToTx has the report name the album and the release group a detached song is on.
func detachedToTx(ctx context.Context, tx *sql.Tx, itemID int64, rep *model.DetachReport) error {
	var album, group sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT al.pid, rg.pid FROM track t
		LEFT JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?`, itemID).Scan(&album, &group)
	rep.NewAlbumPID, rep.NewReleaseGroupPID = model.PID(album.String), model.PID(group.String)
	return err
}

// takeAlongTx takes an album off its release with its only track: the row gives up its id, with the
// row that says who gave it, its lock, its marker and what was found by it, and goes to the album
// key and the release group the track's names make, or into the album that has them. The songs put
// on the album go wherever it does. tr is the track with the ids it is to be filed by, those a lock
// had set aside or none, and place where its file is. A release group with nothing else in it goes
// along (groupGoesAlongTx). Its files owe the strip of both ids then, but for ones set aside, which
// take the album along to the release they name.
func takeAlongTx(ctx context.Context, tx *sql.Tx, log logger, itemID, albumID int64, tr model.Track, place trackPlace, files []int64, affected *affectedRollups) error {
	user := model.Attribution{Source: model.SourceUser}
	aside := releaseIDsOf(tr) != model.ReleaseIDs{}
	was, err := albumIDsTx(ctx, tx, albumID)
	if err != nil {
		return err
	}
	held, err := heldIDsTx(ctx, tx, "album", albumID)
	if err != nil {
		return err
	}
	if !aside {
		for _, f := range files {
			ids, err := fileReleaseIDsTx(ctx, tx, f)
			if err != nil {
				return err
			}
			for key, id := range map[string]string{model.OwedAlbumMBID: ids.Release, model.OwedReleaseGroupMBID: ids.Group} {
				if id == "" {
					continue
				}
				if err := noteOwedStripTx(ctx, tx, []int64{f}, key, model.OwedStrip{All: true}, user); err != nil {
					return err
				}
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE album SET mbid = NULL WHERE id = ?", albumID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = 'album' AND entity_id = ? AND field = 'mbid'", albumID); err != nil {
		return err
	}
	if len(held.ids()) > 0 {
		if err := entityIDMovedTx(ctx, tx, model.MergeAlbum, albumID, "", user); err != nil {
			return err
		}
	}
	if err := clearAlbumMarkerTx(ctx, tx, albumID); err != nil {
		return err
	}
	if err := settleValuesOfTx(ctx, tx, model.MergeAlbum, albumID); err != nil {
		return err
	}
	if aside {
		return followAsideTx(ctx, tx, log, itemID, albumID, tr, place, affected)
	}

	keys, err := albumChainKeys(ctx, tx, tr, place)
	if err != nil {
		return err
	}
	group, err := albumGroupTx(ctx, tx, albumID)
	if err != nil {
		return err
	}
	survivor, err := fileAlbumTx(ctx, tx, log, albumID, keys, tr.Album, itemID, affected)
	if err != nil {
		return err
	}
	if err := groupGoesAlongTx(ctx, tx, itemID, group, affected); err != nil {
		return err
	}
	if survivor != "" {
		if err := tx.QueryRowContext(ctx, "SELECT id FROM album WHERE pid = ?", string(survivor)).Scan(&albumID); err != nil {
			return err
		}
	} else if err := titleFollowsRestTx(ctx, tx, log, albumID, affected); err != nil {
		return err
	} else if err := entityMovedTx(ctx, tx, "album", albumID); err != nil {
		return err
	}
	if err := dropNamedFoldsTx(ctx, tx, albumID, "", affected); err != nil {
		return err
	}
	is, err := albumIDsTx(ctx, tx, albumID)
	if err != nil {
		return err
	}
	return idsFollowTrackTx(ctx, tx, itemID, 0, nil, was.moved(is))
}

// albumGroupTx is the release group an album is in, 0 for none.
func albumGroupTx(ctx context.Context, tx *sql.Tx, albumID int64) (id int64, err error) {
	err = tx.QueryRowContext(ctx, "SELECT COALESCE(release_group_id, 0) FROM album WHERE id = ?", albumID).Scan(&id)
	return id, err
}

// groupGoesAlongTx has the release group that a track's album has just left, where that was the only
// one it had, go along: it gives up its id as the album did, and is one with the group the album went
// to, under the pid of whichever stands (foldDrainedReleaseGroupTx), with its star and its cover.
func groupGoesAlongTx(ctx context.Context, tx *sql.Tx, itemID, left int64, affected *affectedRollups) error {
	var album, now int64
	if err := tx.QueryRowContext(ctx, "SELECT al.id, COALESCE(al.release_group_id, 0) FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).Scan(&album, &now); err != nil {
		return err
	}
	var others bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM album WHERE release_group_id = ?)", left).Scan(&others); err != nil || others || left == 0 || now == 0 || now == left {
		return err
	}
	held, err := heldIDsTx(ctx, tx, "release_group", left)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE release_group SET mbid = NULL WHERE id = ?", left); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = 'release_group' AND entity_id = ? AND field = 'mbid'", left); err != nil {
		return err
	}
	if len(held.ids()) > 0 {
		if err := entityIDMovedTx(ctx, tx, model.MergeReleaseGroup, left, "", model.Attribution{Source: model.SourceUser}); err != nil {
			return err
		}
	}
	if err := refiledTx(ctx, tx, model.MergeReleaseGroup, left, now); err != nil {
		return err
	}
	from, to := &rekeyAlbum{id: album, rgID: sql.NullInt64{Int64: left, Valid: true}}, &rekeyAlbum{id: album, rgID: sql.NullInt64{Int64: now, Valid: true}}
	return foldDrainedReleaseGroupTx(ctx, tx, from, to, false, false, false, affected)
}

// followAsideTx files an album's only track by the ids its file names, which a lock now gone had set
// aside, and has the album go along.
func followAsideTx(ctx context.Context, tx *sql.Tx, log logger, itemID, albumID int64, tr model.Track, place trackPlace, affected *affectedRollups) error {
	if _, err := resolveAndLinkEntities(ctx, tx, log, resolveIn{itemID: itemID, tr: tr, place: place, leaves: true}, affected); err != nil {
		return err
	}
	var now int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(album_id, 0) FROM track WHERE item_id = ?", itemID).Scan(&now); err != nil {
		return err
	}
	if now != 0 && now != albumID {
		prior, err := loadRekeyAlbumTx(ctx, tx, albumID)
		if err != nil {
			return err
		}
		dest, err := loadRekeyAlbumTx(ctx, tx, now)
		if err != nil {
			return err
		}
		if prior != nil && dest != nil {
			if err := carryAlbumTx(ctx, tx, prior, dest, false, false, affected); err != nil {
				return err
			}
		}
	}
	return releaseStripsFollowTx(ctx, tx, itemID, model.Attribution{Source: model.SourceUser})
}

// foldKind is what a fold that leads a song's own names to its album stands for.
type foldKind int

const (
	foldNone   foldKind = iota
	foldMerged          // a merge, a locked rename or an organize made the album answer to them
	foldShared          // other songs of the album make the key
)

// namesLed is where a song's own names lead, of its album: own says to it, by its key or another
// spelling of that, and fold that they do by a fold. alone says there is a fold for the song alone,
// as an edit that gave it those names leaves one, which goes with it.
type namesLed struct {
	own, alone bool
	fold       foldKind
}

// ownNamesLeadTx reads whether keys, those a song of the album makes without the ids that tie it
// there, lead back to the album.
func ownNamesLeadTx(ctx context.Context, tx *sql.Tx, itemID, albumID int64, albumKey string, keys chainKeys) (namesLed, error) {
	if keys.album == "" || keys.album == albumKey {
		return namesLed{own: keys.album != ""}, nil
	}
	into, how, err := albumLedTx(ctx, tx, quietLog, keys, 0, onKey|onFold|onSpelling)
	if err != nil || into.id != albumID || how == ledKey {
		return namesLed{}, err
	}
	// Its tags may key the album under another spelling of its merged artist, which is their own key
	// and no fold of the album's.
	if _, respelled, err := oneKeyTx(ctx, tx, []string{keys.album, albumKey}); err != nil || respelled {
		return namesLed{own: respelled}, err
	}
	var named bool
	if how == ledFold {
		if err := tx.QueryRowContext(ctx, "SELECT named FROM entity_fold WHERE entity_type = 'album' AND key = ?", keys.album).Scan(&named); err != nil {
			return namesLed{}, err
		}
	}
	if !named {
		return namesLed{fold: foldMerged}, nil
	}
	songs, err := foldSongsTx(ctx, tx, albumID)
	if err != nil {
		return namesLed{}, err
	}
	for _, s := range songs {
		if s.item == itemID {
			continue
		}
		if makes, err := s.makesTx(ctx, tx, keys.album); err != nil || makes {
			return namesLed{fold: foldShared}, err
		}
	}
	// Without that one they may lead there by a fold of another spelling.
	if by, err := entityBySpellingTx(ctx, tx, model.MergeAlbum, keys.album, 0); err != nil || by.id == albumID {
		return namesLed{fold: foldMerged}, err
	}
	return namesLed{alone: true}, nil
}

// namingGroupTx lists those of files that name a release group's id that leads to the group rgID, each
// with the id, less the ones that owe its strip already.
func namingGroupTx(ctx context.Context, tx *sql.Tx, rgID int64, files []int64) (map[int64][]string, error) {
	out := map[int64][]string{}
	for _, f := range files {
		ids, err := fileReleaseIDsTx(ctx, tx, f)
		if err != nil {
			return nil, err
		}
		if led, err := namesGroupTx(ctx, tx, ids, rgID); err != nil {
			return nil, err
		} else if !led {
			continue
		}
		if owed, err := owedStripTx(ctx, tx, f, model.OwedReleaseGroupMBID); err != nil {
			return nil, err
		} else if !owed.All && !slices.Contains(owed.Values, ids.Group) {
			out[f] = []string{ids.Group}
		}
	}
	return out, nil
}

// oweGroupStripTx owes the strip of the release group's id on the files namingGroupTx found to name it.
func oweGroupStripTx(ctx context.Context, tx *sql.Tx, named map[int64][]string) error {
	return noteOwedStripTx(ctx, tx, slices.Sorted(maps.Keys(named)), model.OwedReleaseGroupMBID, model.OwedStrip{All: true}, model.Attribution{Source: model.SourceUser})
}

// dropMootIDsOwedTx drops what a track's files owe of an id somebody set on an album or a release
// group, where the ones the track has come to hold none.
func dropMootIDsOwedTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	album, group, err := itemReleaseIDsTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	var moot []string
	if album == "" {
		moot = append(moot, model.OwedAlbumMBID)
	}
	if group == "" {
		moot = append(moot, model.OwedReleaseGroupMBID)
	}
	return deleteOwedTx(ctx, tx, "strip = '' AND file_id IN (SELECT file_id FROM item_file WHERE item_id = ?)", itemID, moot)
}

// setAsideIDsTx is the release ids a track's file names where its album albumID has it all the same,
// for a lock on an id of the album's (asLockedTx) or because somebody put it there, and none for a
// file whose ids lead there. An id a clear gave up is not one of those: its owed row lists it, and
// paying that is all a detach has to do.
func setAsideIDsTx(ctx context.Context, tx *sql.Tx, itemID, albumID int64, place trackPlace) (model.ReleaseIDs, error) {
	named, err := statedReleaseIDsTx(ctx, tx, itemID)
	if err != nil || named == (model.ReleaseIDs{}) {
		return model.ReleaseIDs{}, err
	}
	var held bool
	var own string
	if err := tx.QueryRowContext(ctx, "SELECT album_held, held_own_id FROM track WHERE item_id = ?", itemID).Scan(&held, &own); err != nil {
		return model.ReleaseIDs{}, err
	}
	if held {
		// Any other id is one the file was lent there, though the album may have come to another since.
		if own == "" || own != cmp.Or(named.Release, named.Group) {
			return model.ReleaseIDs{}, nil
		}
	} else if stated, err := place.statedTx(ctx, tx, itemID); err != nil || stated == named {
		return model.ReleaseIDs{}, err
	}
	if led, err := albumByIDsTx(ctx, tx, named, place); err != nil || led != nil && led.id == albumID {
		return model.ReleaseIDs{}, err
	}
	files, err := owableItemFilesTx(ctx, tx, itemID)
	if err != nil {
		return model.ReleaseIDs{}, err
	}
	key, id := model.OwedAlbumMBID, named.Release
	if id == "" {
		key, id = model.OwedReleaseGroupMBID, named.Group
	}
	for _, f := range files {
		if owed, err := owedStripTx(ctx, tx, f, key); err != nil || slices.Contains(owed.Values, id) {
			return model.ReleaseIDs{}, err
		}
	}
	return named, nil
}

// detachNamedTx is idsNamedTx over the ids the album or release group id names holds, for
// a detach leaving it; a member on no such entity names none.
func detachNamedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id sql.NullInt64, files []int64) (map[int64][]string, error) {
	if !id.Valid {
		return map[int64][]string{}, nil
	}
	held, err := heldIDsTx(ctx, tx, string(et), id.Int64)
	if err != nil {
		return nil, err
	}
	return idsNamedTx(ctx, tx, et, held, files)
}
