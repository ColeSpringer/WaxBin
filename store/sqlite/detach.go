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

// This file holds the per-member detach. The release id a track's file names ties it to the
// album that leads to (releaseids.go), and an edit takes it off only by giving it an album of
// another title. Clearing the entity's id (the whole-entity escape hatch in entityedit.go)
// takes every member with it. Detach is the item-level gesture for a member that keeps its
// title: it re-resolves one member with both ids forced empty, so the member lands on the
// chain a scan of its tags and folder alone would compute.
//
// The reverse direction carries. When a read of its file takes a detached member back, the
// album it had since goes with the last such member: the scan re-key reconciliation makes it one
// with the release's (carryAlbumTx), stars and art along.

// DetachItemFromMBIDAlbum moves one track off an album chain that carries a MusicBrainz
// id and onto the heuristic album chain its own tags and folder imply. Either shape
// qualifies: an album keyed on its own release id, and an album whose heuristic key
// embeds an mbid-keyed group (a file tagged with a release-group id and no release id).
// The album it leaves keeps its identity, curation, and remaining members; the member
// joins a heuristic twin when one already exists on the computed key, and otherwise gets
// a fresh, bare album row. A heuristic release group above the album is reused, since
// only the release id is being disowned; an mbid-keyed one is left behind the same way
// the album is.
//
// The linkage is derived rather than curated, so nothing here records a lock: the file's
// tags still name the release, and the durable fix is to strip them, which the facade's
// write-back does. Without that, any scan that re-resolves this item re-adopts it (the
// caller's warning spells out which scans those are). The strip owed is each tag whole,
// the album's and, when the member left it too, its release group's, on a file naming an
// id of it (idsNamedTx) or one that leads to it by a fold, as that of an album merged into it.
//
// A member that a lock on the album's id, or its group's, keeps there while its file names another
// release is freed of the lock instead: its file's ids are none of the album's, so they stay in it
// and take the member where they lead, as a scan of it off that album would.
//
// The refusals are CodeInvalid, each with a ReasonDetach reason and a model.DetachRefusal
// as its cause, apart from an item with no track row at all, which is CodeNotFound. A
// non-track item, or a track on no album, has no album chain to leave. A member whose album
// chain carries no MusicBrainz id already resolves from its own tags, and so does one whose
// album holds its id in its column alone (enrichment's or a hand set's) when the member's
// own tags and folder key that album: the re-resolve would leave it there, and the message
// points at the album's clear. A member whose key a merge folded into the album lands back
// on it the same way, and that message points at the fold. And the last member is refused
// because detaching it would leave the identified album standing with its pid, art, and
// locks and no members at all, which is the ghost the scan reconciliation exists to avoid;
// that case belongs to the whole-entity escape hatch, and the message names the one that
// holds the id.
//
// A member the detach would leave where it is, already off any id or kept on its album by
// its own tags or a fold, whose files still owe a strip, its own detach's or an mbid
// clear's, has only the strip left to do. With strip set (the facade's write-back) that is
// no refusal: the report names the album and group the member sits under, OldAlbumPID is
// empty, and nothing is written. Without it the refusal says to detach again with
// write-back.
//
// The scan re-key reconciliation cannot fire on this write. An album keyed on its own
// release id fails its heuristic-pair guard outright; a group-keyed one passes that but
// fails the shared-release-group guard, since the freed member lands under a heuristic
// group and the album it left stays under the identified one.
func (s *Store) DetachItemFromMBIDAlbum(ctx context.Context, itemPID model.PID, strip bool) (*model.DetachReport, error) {
	const op = "store.Detach"
	rep := &model.DetachReport{ItemPID: itemPID}
	refusal := &model.DetachRefusal{ItemPID: itemPID}
	refuse := func(reason waxerr.Reason, msg string) error {
		refusal.Msg = msg
		return &waxerr.Error{Code: waxerr.CodeInvalid, Op: op, Err: refusal, Reason: reason}
	}
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := itemIDKindByPIDTx(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		if kind != string(model.KindTrack) {
			return refuse(model.ReasonDetachNotTrack, "detach applies to a track, not a "+kind+" item")
		}

		var albumID, rgID sql.NullInt64
		var albumPID, albumKey, rgPID, albumMBID sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT al.id, al.pid, al.match_key, rg.id, rg.pid, al.mbid FROM track t
			LEFT JOIN album al ON al.id = t.album_id
			LEFT JOIN release_group rg ON rg.id = al.release_group_id
			WHERE t.item_id = ?`, itemID).
			Scan(&albumID, &albumPID, &albumKey, &rgID, &rgPID, &albumMBID)
		if errors.Is(err, sql.ErrNoRows) {
			return waxerr.New(waxerr.CodeNotFound, op, "item has no track row")
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !albumID.Valid {
			return refuse(model.ReasonDetachNoAlbum, "this item sits on no album, so there is nothing to detach it from")
		}
		refusal.AlbumPID, refusal.ReleaseGroupPID = model.PID(albumPID.String), model.PID(rgPID.String)
		// Three shapes carry a MusicBrainz identifier down to the member: the album's own
		// release id, a heuristic album key whose group segment is the group's id (the
		// shape a file tagged with a release-group id alone produces), and a heuristically
		// keyed album that holds a release id in its column, which is what a member
		// adopted at resolve time is pinned to. All three are re-pinned on every
		// re-resolve, so all three are detachable; without the third the documented escape
		// hatch would be missing for exactly the members adoption creates.
		albumKeyed := strings.HasPrefix(albumKey.String, mbidKeyPrefix)
		groupKeyed := strings.HasPrefix(albumKey.String, heuristicAlbumKeyPrefix+mbidKeyPrefix)
		columnKeyed := albumMBID.String != ""
		switch {
		case groupKeyed:
			refusal.Holder = model.MergeReleaseGroup
		case albumKeyed || columnKeyed:
			refusal.Holder = model.MergeAlbum
		}
		// stays answers a member the detach would leave where it is, and is done when its
		// files still owe a strip, a detach's or a clear's, which is all such a detach can
		// do: with strip, the report names where the member sits and the facade's
		// write-back pays the strips, those of a release's values too; without, the refusal
		// says to strip an id.
		stays := func(why string) (bool, error) {
			var owes, owesValue bool
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(d.tag_key IN (?, ?)), 0), COALESCE(MAX(d.tag_key IN (`+quotedList(albumValueKeys)+`)), 0) FROM item_file itf
				JOIN file_diagnostic d ON d.file_id = itf.file_id AND d.origin = ? AND d.code = ?
				WHERE itf.item_id = ? AND d.strip <> ''`, model.OwedAlbumMBID, model.OwedReleaseGroupMBID,
				string(model.OriginEdit), string(model.DiagTagWriteOwed), itemID).Scan(&owes, &owesValue); err != nil {
				return true, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			switch {
			case (owes || owesValue) && strip:
				rep.NewAlbumPID, rep.NewReleaseGroupPID = model.PID(albumPID.String), model.PID(rgPID.String)
				return true, nil
			case owes:
				return true, refuse(model.ReasonDetachStripOwed,
					why+", but its file still names an id the catalog gave up: detach it again with write-back to strip it")
			}
			return false, nil
		}
		tr, _, place, err := loadTrackForEditTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		setAside, err := setAsideIDsTx(ctx, tx, itemID, albumID.Int64, place)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		kept := setAside != (model.ReleaseIDs{})
		if !albumKeyed && !groupKeyed && !columnKeyed && !kept {
			why := "no MusicBrainz id ties this item to album " + albumPID.String
			if done, err := stays(why); done {
				return err
			}
			return refuse(model.ReasonDetachNoID, why+", so it already resolves from its own tags")
		}

		// loadTrackForEditTx filled these from the keys of the rows the member sits on.
		// Emptying both is the whole detach, but for ids a lock set aside: everything below is
		// the ordinary re-resolve an item edit runs.
		tr.MBReleaseID, tr.MBReleaseGroupID = setAside.Release, setAside.Group
		// The re-resolve lands the member on the album holding the key its own tags and
		// folder make, or the one a merge folded that key into. That is this album when it
		// holds its id in its column alone, as enrichment or a hand set leaves one, and for a
		// member of a folder a merge folded in; only a member a file's own id adopted from
		// elsewhere leaves.
		keys, err := albumChainKeys(ctx, tx, tr, place)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		own := keys.album
		ownTags, folded := own == albumKey.String, false
		if own != "" && !ownTags {
			into, how, err := albumLedTx(ctx, tx, quietLog, keys, 0, onKey|onFold|onSpelling)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if how != ledKey {
				// Its tags may key the album under another spelling of its merged artist,
				// which is their own key and no fold of the album's.
				_, respelled, err := oneKeyTx(ctx, tx, []string{own, albumKey.String})
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				folded = into.id == albumID.Int64
				ownTags = folded && respelled
			}
		}
		switch {
		case ownTags:
			why := "this item's own tags and folder place it on album " + albumPID.String + ", which holds its MusicBrainz id in its column alone"
			if done, err := stays(why); done {
				return err
			}
			// A scan leaves the songs of a locked id where they are, whatever their files say.
			leave := "retag its file's album or move the file to another folder"
			if locked, err := onLockedIDTx(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			} else if locked {
				leave = "edit the item's album, as the id is locked and holds it whatever its file says,"
			}
			return refuse(model.ReasonDetachOwnTags, why+", so a detach would leave it where it is: "+leave+
				" to take it off, or clear the id from the whole album")
		case folded:
			why := "this item's own tags and folder lead back to album " + albumPID.String + " through a merge's fold"
			if done, err := stays(why); done {
				return err
			}
			return refuse(model.ReasonDetachFolded, why+", so a detach would leave it where it is: "+
				"forget the fold its folder's key has to take that folder back out")
		}
		var members int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM track WHERE album_id = ?", albumID.Int64).Scan(&members); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if members < 2 {
			// The hatch is whichever entity holds the id this member is pinned to.
			hatch := "the album's release id"
			if groupKeyed {
				hatch = "the id of its release group " + rgPID.String
			}
			return refuse(model.ReasonDetachLastMember, "this is the only item on album "+albumPID.String+
				", and detaching it would leave the album empty: clear "+hatch+" instead")
		}
		// Which ids of the album, and of the release group the member may leave too, each
		// file names, read before it goes. A member the refusal above lets off an album
		// holding its id in its column alone was adopted onto it by its file's own id.
		files, err := owableItemFilesTx(ctx, tx, itemID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		albumNamed := map[int64][]string{}
		switch {
		case kept:
		case albumKeyed || groupKeyed:
			albumNamed, err = detachNamedTx(ctx, tx, model.MergeAlbum, albumID, files)
		default:
			for _, f := range files {
				albumNamed[f] = []string{albumMBID.String}
			}
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		groupNamed, err := detachNamedTx(ctx, tx, model.MergeReleaseGroup, rgID, files)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Another id a file names may lead to the album by a fold, as one of an album merged into it
		// does, and would take the member back.
		foldedGroup := map[int64]model.ReleaseIDs{}
		if !kept {
			for _, f := range files {
				var ids model.ReleaseIDs
				if err := tx.QueryRowContext(ctx, "SELECT release_mbid, release_group_mbid FROM file WHERE id = ?", f).Scan(&ids.Release, &ids.Group); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				led, err := albumByIDsTx(ctx, tx, ids, place)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				switch {
				case led == nil || led.id != albumID.Int64:
				case ids.Release == "":
					foldedGroup[f] = ids
				case len(albumNamed[f]) == 0:
					albumNamed[f] = []string{ids.Release}
				}
			}
		}
		// The album is left whatever comes, so its strip is owed now, where the move can
		// put back over it a set the album it lands on owes.
		user := model.Attribution{Source: model.SourceUser}
		if err := noteNamedStripsTx(ctx, tx, files, albumNamed, model.OwedAlbumMBID, true, user); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		affected := newAffectedRollups()
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := resolveAndLinkEntities(ctx, tx, s.log, resolveIn{itemID: itemID, tr: tr, place: place}, affected); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !affected.empty() {
			if err := maintainRollupsTx(ctx, tx, affected, nowNS()); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		var newRGID sql.NullInt64
		var newAlbumPID, newRGPID sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT al.pid, rg.id, rg.pid FROM track t
			LEFT JOIN album al ON al.id = t.album_id
			LEFT JOIN release_group rg ON rg.id = al.release_group_id
			WHERE t.item_id = ?`, itemID).Scan(&newAlbumPID, &newRGID, &newRGPID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Read where the member landed, which the prediction above should have seen. A
		// detach that moved nothing is refused, rolling back everything above.
		if newAlbumPID == albumPID {
			return refuse(model.ReasonDetachUnmoved, "the re-resolve left this item on album "+albumPID.String+", so there is nothing to detach")
		}
		rep.OldAlbumPID = model.PID(albumPID.String)
		rep.NewAlbumPID = model.PID(newAlbumPID.String)
		rep.NewReleaseGroupPID = model.PID(newRGPID.String)

		// A member that left the release group too owes its id whole where the file names
		// it. One still under the group keeps it.
		if newRGID != rgID {
			var naming []int64
			for _, f := range files {
				if len(groupNamed[f]) > 0 {
					naming = append(naming, f)
				}
			}
			if err := noteOwedStripTx(ctx, tx, naming, model.OwedReleaseGroupMBID, model.OwedStrip{All: true}, user); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// So does one whose group's id leads back to the album all the same, or led there by a fold
		// that went with the member and leads nowhere now: the next read would found a group on it.
		for f, ids := range foldedGroup {
			if led, err := albumByIDsTx(ctx, tx, ids, place); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			} else if led != nil && led.id != albumID.Int64 {
				continue
			}
			if err := noteOwedStripTx(ctx, tx, []int64{f}, model.OwedReleaseGroupMBID, model.OwedStrip{All: true}, user); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// The lock had the files owing its id and the strip of theirs, which nothing asks now.
		if kept {
			if err := releaseStripsFollowTx(ctx, tx, itemID, user); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// The member's own columns are unchanged, but which album it belongs to is not, so
		// a delta consumer has to refetch it. A fresh album row emitted its own create.
		return appendChange(ctx, tx, "item", itemPID, model.OpUpdate)
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// setAsideIDsTx is the release ids a track's file names where a lock keeps the track on its album
// albumID all the same (asLockedTx), none for a file whose ids lead there. An id a clear gave up is
// not one of those: its owed row lists it, and paying that is all a detach has to do.
func setAsideIDsTx(ctx context.Context, tx *sql.Tx, itemID, albumID int64, place trackPlace) (model.ReleaseIDs, error) {
	named, err := statedReleaseIDsTx(ctx, tx, itemID)
	if err != nil || named == (model.ReleaseIDs{}) {
		return model.ReleaseIDs{}, err
	}
	if held, err := place.statedTx(ctx, tx, itemID); err != nil || held == named {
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
		if owed, err := owedStripTx(ctx, tx, f, key); err != nil || slices.Contains(owed.IDs, id) {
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
