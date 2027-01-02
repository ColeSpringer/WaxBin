package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// MergeEntity collapses one loser entity onto the survivor. It is MergeEntities
// with a single loser; see that method for the full contract.
func (s *Store) MergeEntity(ctx context.Context, et model.MergeEntity, survivorPID, loserPID model.PID) (*model.MergeReport, error) {
	reports, err := s.MergeEntities(ctx, et, survivorPID, []model.PID{loserPID})
	if err != nil {
		return nil, err
	}
	return reports[0], nil
}

// MergeEntities collapses every loser entity onto the survivor in one
// transaction, so a failure on any loser rolls the whole batch back and never
// leaves a half-applied merge. For each loser it re-points every child row
// (tracks, albums, books, item_genre links, contributor credits, aliases, relations,
// art maps) onto the survivor, settles each identifier, type and edition value between the two
// sides with the row naming who gave it (settleMergedValuesTx), keeps the survivor's pictures
// but for one a person locked on the loser alone (settleArtLocksTx), unions the enrichment marker
// when the survivor lacks one, recomputes the affected rollups, deletes the
// loser, and writes change_log deltas: a per-item update for every re-pointed item
// (so a delta-sync consumer sees the moved item/entity associations), a survivor
// update, and a loser delete naming the survivor (model.Change.MergedInto). The survivor
// keeps its PID.
//
// This is the first-class merge primitive of Section 13. It backs the audit
// duplicate-entity repair and the late-enrichment unification of two heuristic
// release-groups or artists that resolve to one MBID.
//
// Merge works at the catalog level. It re-points foreign keys but does not rewrite
// file tags, the denormalized text columns (e.g. track.album_artist), or the match
// keys of dependent rows. Those dependent rows keep their existing keys, which stay
// internally consistent: a re-pointed release_group still carries the loser's
// derived match_key, and resolution keys off the unchanged track tags, so no
// duplicate is created. The loser's own key folds into the survivor (entity_fold, and
// MergeReport.Folds), so a later scan of a file still spelled the loser's way resolves to
// the survivor rather than minting the loser again, whether or not an MBID anchors
// either; folds that named the loser move to the survivor with it. An album's key holds its
// folder and its names, and the loser's songs take their fold along to another folder, another
// artist or the survivor's title (albumFollowsFileTx, staysFoldedTx). Under a third title they
// leave, and the survivor's own songs that another program gives one together take it and them
// along (ownSongsGoneTx). Merging artists moves neither side's release groups or albums, which
// answer from then on to both spellings (spelledKeys), and does not auto-collapse two
// same-titled release groups now sharing the survivor; run `merge release_group` for those. Two
// artists made one can be all there is on a flagged compilation, which is theirs then
// (settleCompilationsTx).
func (s *Store) MergeEntities(ctx context.Context, et model.MergeEntity, survivorPID model.PID, loserPIDs []model.PID) ([]*model.MergeReport, error) {
	const op = "store.MergeEntities"
	if !et.Valid() {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "unknown merge entity type: "+string(et))
	}
	if len(loserPIDs) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no loser entities to merge")
	}
	// A loser named twice would fail its second merge as not found and roll the batch
	// back with an error naming an entity that still exists, so it is refused up front.
	seen := make(map[model.PID]bool, len(loserPIDs))
	for _, loser := range loserPIDs {
		if loser == survivorPID {
			return nil, waxerr.New(waxerr.CodeInvalid, op, "survivor and loser are the same entity")
		}
		if seen[loser] {
			return nil, waxerr.New(waxerr.CodeInvalid, op, "a loser is named twice: "+string(loser))
		}
		seen[loser] = true
	}
	// artist|release_group|album|genre|series, each the name of its own table. The four
	// that hold art also use it as their art_map slot; series has no art of its own, so
	// its polymorphic sweeps below simply find nothing.
	table := string(et)
	reports := make([]*model.MergeReport, 0, len(loserPIDs))
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		for _, loserPID := range loserPIDs {
			rep, err := mergeEntityTx(ctx, tx, et, table, survivorPID, loserPID, mergeAsAlias)
			if err != nil {
				return err
			}
			reports = append(reports, rep)
		}
		affected, err := judgedOfTx(ctx, tx, et, survivorPID)
		if err == nil {
			err = settleFiledTx(ctx, tx, s.log, affected, nowNS())
		}
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
	if err != nil {
		return nil, err
	}
	return reports, nil
}

// mergeBasis is what the caller of a merge or a rename stated, which decides what of the
// loser goes to the survivor.
type mergeBasis int

const (
	// mergeByItems is an item or credit edit, or a retag, which said what those items are: no
	// key folds. It merges no artist (keepsArtistTx).
	mergeByItems mergeBasis = iota
	// mergeByEntity is the entity itself moving (an unlocked RenameEntity, files in another
	// folder, an id clear's re-key): its identity carries and no key folds.
	mergeByEntity
	// mergeAsAlias says the two are one (MergeEntities, a locking RenameEntity): the
	// identity carries and the loser's key folds into the survivor.
	mergeAsAlias
)

// mergeEntityTx performs one merge inside the caller's transaction. The loser's folds go to
// the survivor. Only mergeAsAlias folds the loser's own key into it: an item or credit edit landing on a taken key said what those items are, not
// that the old name is an alias, a scan carrying a moved album's drained row onto its new one
// leaves a key naming a folder the files left, and an mbid clear leaves a key naming the id the
// files are losing.
func mergeEntityTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, table string, survivorPID, loserPID model.PID, basis mergeBasis) (*model.MergeReport, error) {
	const op = "store.MergeEntities"
	rep := &model.MergeReport{EntityType: et, Survivor: survivorPID, Loser: loserPID}
	sid, err := entityIDByPID(ctx, tx, table, survivorPID, op)
	if err != nil {
		return nil, err
	}
	lid, err := entityIDByPID(ctx, tx, table, loserPID, op)
	if err != nil {
		return nil, err
	}
	fold := basis == mergeAsAlias
	// The spelling the loser's key folds with, read while its members are still its own.
	var spelling foldSpelling
	if fold {
		if spelling, err = foldSpellingTx(ctx, tx, et, table, lid); err != nil {
			return nil, err
		}
	}

	// Collect the items whose entity association is about to change, before the
	// re-point while the loser links still exist, so we can write a per-item
	// change_log delta for each. Re-linking an item emits an item update elsewhere
	// (see enrich.go); merge follows the same rule.
	affectedItems, err := affectedItemPIDs(ctx, tx, et, lid)
	if err != nil {
		return nil, err
	}
	// The tracks of both sides and the ids each sat under, which say after the merge
	// whose files lack the survivor's ids (mergeFollowers.owe).
	follow, err := mergeFollowersTx(ctx, tx, et, sid, lid)
	if err != nil {
		return nil, err
	}

	// The credits column of a search row names each credited artist, so the items the
	// loser is credited on are reindexed once the loser's delete has cascaded the credit
	// rows the re-point could not move (the item credited the survivor already).
	var credited []searchItem
	if et == model.MergeArtist {
		if credited, err = searchItemsTx(ctx, tx,
			"SELECT DISTINCT ic.item_id, pi.kind FROM item_contributor ic JOIN playable_item pi ON pi.id = ic.item_id WHERE ic.artist_id = ?",
			lid); err != nil {
			return nil, err
		}
	}

	// The values are settled while each side still has its own rows, and what enrichment matched
	// on an id the survivor gives up goes before the loser's art, names and marker come in.
	values, err := settleMergedValuesTx(ctx, tx, et, table, sid, lid, basis)
	if err != nil {
		return nil, err
	}
	follow.values = values.carried

	aff := newAffectedRollups()
	var children int
	switch et {
	case model.MergeArtist:
		children, err = repointArtist(ctx, tx, sid, lid, aff)
	case model.MergeReleaseGroup:
		children, err = repointReleaseGroup(ctx, tx, sid, lid, aff)
	case model.MergeAlbum:
		children, err = repointAlbum(ctx, tx, sid, lid, aff)
	case model.MergeGenre:
		children, err = repointGenre(ctx, tx, sid, lid, aff)
	case model.MergeSeries:
		children, err = repointSeries(ctx, tx, sid, lid)
	default:
		// Valid() let a type through that has no re-point of its own. Refusing here is
		// what keeps a future widening from deleting a loser with nothing moved off it.
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no merge re-point for entity type: "+string(et))
	}
	if err != nil {
		return nil, err
	}
	rep.Children = children

	if et == model.MergeArtist {
		if err := repointArtistFolderArtTx(ctx, tx, sid, lid); err != nil {
			return nil, err
		}
	}
	if err := settleArtLocksTx(ctx, tx, table, sid, lid, basis); err != nil {
		return nil, err
	}
	// Re-point the entity-curation rows (polymorphic, no FK) with locked-wins, while the
	// pictures the art locks are about are still each side's own.
	if err := repointEntityCuration(ctx, tx, table, sid, lid); err != nil {
		return nil, err
	}
	// Re-point the polymorphic art map (no FK, so it never cascades), keeping the
	// survivor's own art when it has any.
	if err := repointArtMap(ctx, tx, table, sid, lid); err != nil {
		return nil, err
	}
	// The loser's groups and albums are the survivor's now and draw its cover, and the
	// survivor may have taken the loser's.
	if err := nameFrontHeirsTx(ctx, tx, table, sid); err != nil {
		return nil, err
	}
	// An inherited sort override has to reach the column too, or the survivor reads
	// as sort-key drift that `db verify` reports and --fix repairs behind the merge.
	if err := refreshEntitySortKeyTx(ctx, tx, et, sid); err != nil {
		return nil, err
	}
	// Re-point the per-user entity play-state rows (also polymorphic, no FK), and say the
	// survivor's moved, as a star or rating write would.
	if moved, err := repointEntityPlayState(ctx, tx, table, sid, lid); err != nil {
		return nil, err
	} else if moved {
		if err := appendChange(ctx, tx, "entity_play_state", survivorPID, model.OpUpdate); err != nil {
			return nil, err
		}
	}
	// Union the enrichment marker so a post-enrichment merge doesn't strand the
	// survivor as never-looked-up (or force a redundant re-lookup). Genre and series
	// have no marker of their own; album carries the release-match one.
	if et == model.MergeArtist || et == model.MergeReleaseGroup || et == model.MergeAlbum {
		if err := unionEnrichmentMarker(ctx, tx, table, sid, lid); err != nil {
			return nil, err
		}
	}
	// An art backfill marker is dropped rather than inherited. It records an answer about
	// the loser's vacancy, and the loser's images have just moved into whichever of the
	// survivor's roles were empty, so it says nothing about the survivor: a survivor never
	// asked stays queued, and one already asked keeps its own row. Dropping it is also
	// what keeps a reused rowid from inheriting a dead entity's answer, since the marker
	// sits under that pass's own entity_type and the union above never reached it.
	switch et {
	case model.MergeReleaseGroup:
		if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtReleaseGroup, lid); err != nil {
			return nil, err
		}
	case model.MergeArtist:
		if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtArtist, lid); err != nil {
			return nil, err
		}
	case model.MergeAlbum:
		// The album fields walk's marker, for the same reason: it says what a provider
		// answered about the loser, and the row is keyed by the loser's rowid.
		if err := deleteAlbumFieldsMarkerTx(ctx, tx, lid); err != nil {
			return nil, err
		}
		if err := clearEntityMarkerTx(ctx, tx, enrichEntityAlbumFacts, lid); err != nil {
			return nil, err
		}
		if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtAlbum, lid); err != nil {
			return nil, err
		}
	}
	// A survivor that took the loser's MBID has an identifier no provider was ever asked
	// with, which is the same "landed id is new evidence" rule the enrichment applies and
	// the entity edit follow. Only the loser's marker goes above, so without this the
	// survivor's own marker names the state before the union and suppresses the re-ask
	// for good. The album rung gates on the identifier outright; the group and the artist
	// ones carry it as a hint.
	if values.gained {
		switch et {
		case model.MergeReleaseGroup:
			if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtReleaseGroup, sid); err != nil {
				return nil, err
			}
		case model.MergeAlbum:
			if err := albumEvidenceLandedTx(ctx, tx, sid); err != nil {
				return nil, err
			}
		case model.MergeArtist:
			if err := artistMBIDLandedTx(ctx, tx, sid); err != nil {
				return nil, err
			}
		}
	}

	// An orphan_candidate row the loser earned from an earlier sweep goes with it. The
	// table is polymorphic and keyed by rowid, which SQLite reuses (INTEGER PRIMARY KEY,
	// no AUTOINCREMENT), so a row left behind would hand the next entity to take that id
	// a first_seen from before it existed and sweep it on its first pass. Every merge
	// kind is registered there, so this runs for all of them.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM orphan_candidate WHERE entity_type = ? AND entity_id = ?", table, lid); err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, "UPDATE entity_fold SET entity_pid = ? WHERE entity_type = ? AND entity_pid = ?",
		string(survivorPID), string(et), string(loserPID)); err != nil {
		return nil, err
	}
	if fold {
		key, err := entityFoldKeyTx(ctx, tx, et, lid)
		if err != nil {
			return nil, err
		}
		rep.Folds = append(rep.Folds, key)
		// A match leaves its id in the files and the row, and the key as it was, so an id the
		// survivor does not hold leads to it from either side's files.
		if et == model.MergeAlbum || et == model.MergeReleaseGroup {
			var left, holds, own string
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(l.mbid, ''), COALESCE(s.mbid, ''), s.match_key FROM "+table+" l, "+table+" s WHERE l.id = ? AND s.id = ?",
				lid, sid).Scan(&left, &holds, &own); err != nil {
				return nil, err
			}
			for _, id := range []string{left, values.gone} {
				if id = normMBID(id); id == "" || id == normMBID(holds) {
					continue
				}
				if k := mbidKeyPrefix + id; k != key && k != own {
					rep.Folds = append(rep.Folds, k)
				}
			}
		}
		if et == model.MergeAlbum {
			// The key the loser's held songs go back to it by, should the merge be undone.
			if _, err := tx.ExecContext(ctx, "UPDATE track SET held_key = ? WHERE album_id = ? AND album_held = 1 AND held_key = '' AND item_id IN "+inArray, key, sid, idArray(follow.movers)); err != nil {
				return nil, err
			}
		}
		for _, key := range rep.Folds {
			if err := writeFoldTx(ctx, tx, et, key, survivorPID, spelling, false); err != nil {
				return nil, err
			}
		}
	}

	// Delete the loser. Remaining child rows still pointing at it (aliases,
	// relations, contributor credits, its rollup) cascade away here; everything
	// we care to keep was already re-pointed above.
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE id = ?", lid); err != nil {
		return nil, err
	}
	if fold && et == model.MergeAlbum {
		keys, err := foldGroupedTx(ctx, tx, survivorPID, false)
		if err != nil {
			return nil, err
		}
		rep.Folds = append(rep.Folds, keys...)
	}
	for _, it := range credited {
		if err := rebuildItemSearchFTSTx(ctx, tx, it.id, it.kind); err != nil {
			return nil, err
		}
	}

	// Recompute the survivor's (and any cross-affected) rollups from base tables
	// now that the loser and its rows are gone.
	if err := maintainRollupsTx(ctx, tx, aff, nowNS()); err != nil {
		return nil, err
	}

	if err := follow.owe(ctx, tx, et, sid); err != nil {
		return nil, err
	}
	if fold && et == model.MergeAlbum {
		if err := follow.oweOwnIDsTx(ctx, tx, survivorPID); err != nil {
			return nil, err
		}
	}
	if et == model.MergeArtist {
		if err := oweMergedArtistIDTx(ctx, tx, sid, credited, values.gone, values.by); err != nil {
			return nil, err
		}
	}

	// Per-item deltas for every re-pointed item, then the entity update + loser delete.
	for _, pid := range affectedItems {
		if err := appendChange(ctx, tx, "item", pid, model.OpUpdate); err != nil {
			return nil, err
		}
	}
	if err := appendChange(ctx, tx, table, survivorPID, model.OpUpdate); err != nil {
		return nil, err
	}
	if err := appendMergedChange(ctx, tx, table, loserPID, survivorPID); err != nil {
		return nil, err
	}
	return rep, nil
}

// mergeFollowers are an album or release-group merge's tracks, the loser's (movers) and
// the survivor's own, with the ids each side held before it and the values the merge
// brought the survivor with the rows naming who set them.
type mergeFollowers struct {
	movers, own           []int64
	loserIDs, survivorIDs albumIDs
	values                []sideValue
}

// mergeFollowersTx reads, ahead of the re-point, the tracks a merge of et moves and the
// ones the survivor keeps, with the ids they sat under. Another type moves no track.
func mergeFollowersTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, sid, lid int64) (*mergeFollowers, error) {
	f := &mergeFollowers{}
	var err error
	switch et {
	case model.MergeAlbum:
		if f.movers, err = queryInt64sTx(ctx, tx, "SELECT item_id FROM track WHERE album_id = ?", lid); err != nil {
			return nil, err
		}
		if f.own, err = queryInt64sTx(ctx, tx, "SELECT item_id FROM track WHERE album_id = ?", sid); err != nil {
			return nil, err
		}
		if f.loserIDs, err = albumIDsTx(ctx, tx, lid); err != nil {
			return nil, err
		}
		f.survivorIDs, err = albumIDsTx(ctx, tx, sid)
	case model.MergeReleaseGroup:
		const members = "SELECT t.item_id FROM track t JOIN album al ON al.id = t.album_id WHERE al.release_group_id = ?"
		if f.movers, err = queryInt64sTx(ctx, tx, members, lid); err != nil {
			return nil, err
		}
		if f.own, err = queryInt64sTx(ctx, tx, members, sid); err != nil {
			return nil, err
		}
		var l, s sql.NullString
		if err = tx.QueryRowContext(ctx, "SELECT (SELECT mbid FROM release_group WHERE id = ?), (SELECT mbid FROM release_group WHERE id = ?)",
			lid, sid).Scan(&l, &s); err != nil {
			return nil, err
		}
		f.loserIDs.group, f.survivorIDs.group = l.String, s.String
	}
	return f, err
}

// owe runs, once the merge is done, the follow of the ids that moved: a mover follows the
// survivor's ids that differ from those it sat under, and the survivor's own tracks follow
// an id the survivor took from the loser, which their files never carried, nor the other
// values it took. An album merge also takes the loser's tracks into the survivor's release
// group.
func (f *mergeFollowers) owe(ctx context.Context, tx *sql.Tx, et model.MergeEntity, sid int64) error {
	if et != model.MergeAlbum && et != model.MergeReleaseGroup {
		return nil
	}
	if err := f.oweValuesTx(ctx, tx, et); err != nil {
		return err
	}
	now := f.survivorIDs
	if et == model.MergeAlbum {
		ids, err := albumIDsTx(ctx, tx, sid)
		if err != nil {
			return err
		}
		now = ids
	} else {
		var g sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT mbid FROM release_group WHERE id = ?", sid).Scan(&g); err != nil {
			return err
		}
		now.group = g.String
	}
	movers, own := f.loserIDs.moved(now), f.survivorIDs.moved(now)
	if et == model.MergeReleaseGroup {
		movers.album, own.album = false, false
	} else {
		own.group = false
	}
	for _, step := range []struct {
		items []int64
		which idSet
	}{{f.movers, movers}, {f.own, own}} {
		if !step.which.album && !step.which.group {
			continue
		}
		for _, id := range step.items {
			if err := idsFollowTrackTx(ctx, tx, id, 0, nil, step.which); err != nil {
				return err
			}
		}
	}
	return nil
}

// oweOwnIDsTx has the songs of both sides of an album merge that name no release in their files owe
// the ids that the others' name. Only the fold the merge leaves has them on one album, which a
// catalog built from the files anew would not know. A song that names a release of its own keeps it.
func (f *mergeFollowers) oweOwnIDsTx(ctx context.Context, tx *sql.Tx, album model.PID) error {
	ids, err := ownReleaseIDs(ctx, tx, album)
	if err != nil || ids.Release == "" {
		return err
	}
	for _, song := range slices.Concat(f.movers, f.own) {
		if names, err := statedReleaseIDsTx(ctx, tx, song); err != nil {
			return err
		} else if names.Release != "" {
			continue
		}
		if err := oweIDsTx(ctx, tx, song, 0, ids); err != nil {
			return err
		}
	}
	return nil
}

// oweValuesTx owes the files of the survivor's own tracks the values the merge brought it, as
// the edit that set each owed the members it found. A value of an album's enrichment filled is
// owed by its own pass to every file it has not settled for it, and nothing else it found is written.
func (f *mergeFollowers) oweValuesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity) error {
	if len(f.values) == 0 {
		return nil
	}
	var files []int64
	for _, item := range f.own {
		ids, err := owableItemFilesTx(ctx, tx, item)
		if err != nil {
			return err
		}
		files = append(files, ids...)
	}
	copies, err := queryInt64sTx(ctx, tx, "SELECT DISTINCT file_id FROM item_file WHERE role = 'alternate' AND file_id IN "+inArray, idArray(files))
	if err != nil {
		return err
	}
	for _, v := range f.values {
		var err error
		switch {
		case !model.EntityFieldWritable(et, v.field):
		case et == model.MergeAlbum && slices.Contains(writtenValueFields, v.field) && v.attr.Source == model.SourceEnrichment && !v.locked:
		case v.found && !v.locked:
		case fromFiles(et, v.field):
			// The settle has the primaries owe it that say another.
			err = noteOwedCopiesTx(ctx, tx, et, copies, v.field, v.attr)
		default:
			err = noteOwedTx(ctx, tx, files, []string{string(et) + "." + v.field}, v.attr)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// affectedItemPIDs returns the public ids of the playable items whose association
// to the merged entity changes when the loser collapses onto the survivor.
func affectedItemPIDs(ctx context.Context, tx *sql.Tx, et model.MergeEntity, lid int64) ([]model.PID, error) {
	var q string
	var args []any
	switch et {
	case model.MergeArtist:
		q = `SELECT DISTINCT pi.pid FROM playable_item pi WHERE pi.id IN (
			SELECT item_id FROM track WHERE artist_id = ? OR album_artist_id = ?
			UNION SELECT item_id FROM book WHERE author_id = ?
			UNION SELECT item_id FROM item_contributor WHERE artist_id = ?)`
		args = []any{lid, lid, lid, lid}
	case model.MergeReleaseGroup:
		q = `SELECT pi.pid FROM track t
			JOIN album al ON al.id = t.album_id
			JOIN playable_item pi ON pi.id = t.item_id
			WHERE al.release_group_id = ?`
		args = []any{lid}
	case model.MergeAlbum:
		q = `SELECT pi.pid FROM track t JOIN playable_item pi ON pi.id = t.item_id WHERE t.album_id = ?`
		args = []any{lid}
	case model.MergeGenre:
		q = `SELECT pi.pid FROM item_genre ig JOIN playable_item pi ON pi.id = ig.item_id WHERE ig.genre_id = ?`
		args = []any{lid}
	case model.MergeSeries:
		q = `SELECT pi.pid FROM book b JOIN playable_item pi ON pi.id = b.item_id WHERE b.series_id = ?`
		args = []any{lid}
	default:
		// Same guard as the re-point switch: a type with no query here would silently
		// report no affected items and skip every per-item delta.
		return nil, waxerr.New(waxerr.CodeInvalid, "store.MergeEntities",
			"no affected-item query for entity type: "+string(et))
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.PID
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, err
		}
		out = append(out, model.PID(pid))
	}
	return out, rows.Err()
}

// entityIDByPID resolves an entity's internal id from its public id, returning
// CodeNotFound when no such row exists in the table. op names the calling operation so
// the error carries the real caller's context (a merge, an entity edit, an entity star)
// rather than a single hardcoded op. It takes a queryer, like userIDByPID and
// itemIDByPIDRead, so a write path resolves through its tx (seeing uncommitted state) and
// a read path resolves on the pool.
func entityIDByPID(ctx context.Context, q queryer, table string, pid model.PID, op string) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, "SELECT id FROM "+table+" WHERE pid = ?", string(pid)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, waxerr.New(waxerr.CodeNotFound, op, table+" not found: "+string(pid))
	}
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return id, nil
}

// repointArtist re-points every reference to the loser artist onto the survivor.
// The survivor's rollup is refreshed (its track/release-group counts change); the
// loser's rollup, aliases, relations, and any collided contributor/alias rows
// cascade away on the loser DELETE. The loser's name stays as one of the survivor's
// spellings. It returns the count of distinct items re-parented.
func repointArtist(ctx context.Context, tx *sql.Tx, sid, lid int64, aff *affectedRollups) (int, error) {
	aff.artists[sid] = true

	// Done before the FK re-points; the alias's own artist_id is the survivor from the
	// start.
	var loserName string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM artist WHERE id = ?", lid).Scan(&loserName); err != nil {
		return 0, err
	}
	if err := keepArtistSpellingTx(ctx, tx, sid, loserName); err != nil {
		return 0, err
	}

	// Count the distinct first-class items the loser backs (as artist, album-artist,
	// author, or credited contributor) before re-pointing, so a track linked as both
	// artist and album-artist counts once.
	var children int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
		SELECT item_id FROM track WHERE artist_id = ? OR album_artist_id = ?
		UNION
		SELECT item_id FROM book WHERE author_id = ?
		UNION
		SELECT item_id FROM item_contributor WHERE artist_id = ?)`,
		lid, lid, lid, lid).Scan(&children); err != nil {
		return 0, err
	}

	// The albums crediting the loser, a guest on one included, are credited to the survivor from here.
	albums, err := queryInt64sTx(ctx, tx, `SELECT DISTINCT t.album_id FROM item_contributor ic JOIN track t ON t.item_id = ic.item_id
		WHERE ic.artist_id = ? AND ic.role = 'album_artist' AND t.album_id IS NOT NULL`, lid)
	if err != nil {
		return 0, err
	}
	for _, id := range albums {
		aff.albums[id] = true
	}

	// Plain re-points (no unique constraint to collide with).
	for _, q := range []string{
		"UPDATE track SET artist_id = ? WHERE artist_id = ?",
		"UPDATE track SET album_artist_id = ? WHERE album_artist_id = ?",
		"UPDATE book SET author_id = ? WHERE author_id = ?",
		"UPDATE release_group SET primary_artist_id = ? WHERE primary_artist_id = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, sid, lid); err != nil {
			return 0, err
		}
	}

	// A spelling the loser kept stays kept where the survivor holds it as enrichment's,
	// since the alias re-point below keeps the survivor's row.
	if _, err := tx.ExecContext(ctx, `UPDATE artist_alias SET source = '' WHERE artist_id = ? AND source = 'enrichment'
		AND name IN (SELECT name FROM artist_alias WHERE artist_id = ? AND source = '')`, sid, lid); err != nil {
		return 0, err
	}
	if err := mergeInstrumentsTx(ctx, tx, sid, lid); err != nil {
		return 0, err
	}
	// Dedup-sensitive re-points: OR IGNORE keeps the survivor's existing row when a
	// (item,role,artist)/(artist,name)/(src,dst,kind) collision occurs; the loser's
	// leftover collided rows cascade away on the loser DELETE.
	for _, q := range []string{
		"UPDATE OR IGNORE item_contributor SET artist_id = ? WHERE artist_id = ?",
		"UPDATE OR IGNORE artist_alias SET artist_id = ? WHERE artist_id = ?",
		"UPDATE OR IGNORE artist_relation SET src_id = ? WHERE src_id = ?",
		"UPDATE OR IGNORE artist_relation SET dst_id = ? WHERE dst_id = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, sid, lid); err != nil {
			return 0, err
		}
	}
	// A relation that pointed loser->survivor (or survivor->loser) becomes a
	// (survivor,survivor) self-loop after re-pointing; drop only those, scoped to the
	// survivor so an unrelated artist's pre-existing self-loop is never destroyed.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM artist_relation WHERE src_id = ? AND dst_id = ?", sid, sid); err != nil {
		return 0, err
	}
	return children, nil
}

// keepArtistSpellingTx keeps name as one of an artist's spellings. It takes over a row
// enrichment wrote for the same name, so taking back what enrichment matched on the
// artist's id leaves the spelling standing.
func keepArtistSpellingTx(ctx context.Context, tx *sql.Tx, artistID int64, name string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO artist_alias(artist_id, name, sort_key, is_primary, source)
		VALUES (?,?,?,0,'') ON CONFLICT(artist_id, name) DO UPDATE SET source = ''`,
		artistID, name, model.SortKey(name))
	return err
}

// repointReleaseGroup re-points the loser's albums onto the survivor. The
// release-group rollup of the survivor and the artist rollups of both groups'
// primary artists are refreshed (a group's disappearance changes its primary
// artist's release_group_count).
func repointReleaseGroup(ctx context.Context, tx *sql.Tx, sid, lid int64, aff *affectedRollups) (int, error) {
	aff.rgs[sid] = true
	for _, id := range []int64{sid, lid} {
		var artistID sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			"SELECT primary_artist_id FROM release_group WHERE id = ?", id).Scan(&artistID); err != nil {
			return 0, err
		}
		if artistID.Valid {
			aff.artists[artistID.Int64] = true
		}
	}
	r, err := tx.ExecContext(ctx,
		"UPDATE album SET release_group_id = ? WHERE release_group_id = ?", sid, lid)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	return int(n), nil
}

// repointAlbum re-points the loser album's tracks onto the survivor. Albums have
// no rollup, but moving tracks between two albums under different release groups
// changes those groups' rollups, so both are refreshed.
func repointAlbum(ctx context.Context, tx *sql.Tx, sid, lid int64, aff *affectedRollups) (int, error) {
	// The survivor's year is recounted over the members it takes in.
	aff.albums[sid] = true
	for _, id := range []int64{sid, lid} {
		var rgID sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			"SELECT release_group_id FROM album WHERE id = ?", id).Scan(&rgID); err != nil {
			return 0, err
		}
		if rgID.Valid {
			aff.rgs[rgID.Int64] = true
		}
	}
	r, err := tx.ExecContext(ctx, "UPDATE track SET album_id = ? WHERE album_id = ?", sid, lid)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	return int(n), nil
}

// repointGenre re-points the loser's item_genre links onto the survivor. Links
// that would collide with an existing survivor link (an item tagged with both)
// are dropped by OR IGNORE and cascade away on the loser DELETE.
func repointGenre(ctx context.Context, tx *sql.Tx, sid, lid int64, aff *affectedRollups) (int, error) {
	aff.genres[sid] = true
	r, err := tx.ExecContext(ctx,
		"UPDATE OR IGNORE item_genre SET genre_id = ? WHERE genre_id = ?", sid, lid)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	return int(n), nil
}

// repointSeries re-points the loser series' books onto the survivor. A series has no
// rollup, no art, no curation, and no play state, so the books are all there is to move.
//
// Their search rows are rebuilt afterwards because the series name is stored in the FTS
// album column and book keeps no denormalized copy of it: without the rebuild a moved
// book stays findable under the dead series while every display shows the survivor, and
// `db verify` never reports it (it counts search rows rather than comparing content).
// The rename pre-pass edits its books anyway and would reindex them itself, but a CLI
// merge touches nothing but this re-point.
func repointSeries(ctx context.Context, tx *sql.Tx, sid, lid int64) (int, error) {
	itemIDs, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM book WHERE series_id = ?", lid)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE book SET series_id = ? WHERE series_id = ?", sid, lid); err != nil {
		return 0, err
	}
	for _, itemID := range itemIDs {
		if err := rebuildItemSearchFTSTx(ctx, tx, itemID, string(model.KindBook)); err != nil {
			return 0, err
		}
	}
	return len(itemIDs), nil
}

// artLockField is the entity_curation field that locks the picture of an art_map row am.
const artLockField = `CASE am.role WHEN 'front' THEN 'art' ELSE 'art.' || am.role END`

// settleArtLocksTx leaves each side of a merge the art locks that go with the picture the survivor ends up
// with in a role. Where a person locked the loser's and nobody but a service locked the survivor's own, that
// one is cleared with its lock for the loser's to take its place. Where the survivor keeps its own, the
// loser's lock goes with the picture it is on. Songs an edit brings to an album (mergeByItems) bring
// neither a picture nor a lock into a role it fills.
func settleArtLocksTx(ctx context.Context, tx *sql.Tx, entityType string, sid, lid int64, basis mergeBasis) error {
	if basis != mergeByItems {
		if err := yieldArtTx(ctx, tx, entityType, sid, lid); err != nil {
			return err
		}
	}
	filled := "(SELECT " + artLockField + " FROM art_map am WHERE am.entity_type = ?1 AND am.entity_id = "
	rule := " AND field IN " + filled + "?2)"
	if basis != mergeByItems {
		rule += " AND field IN " + filled + "?3)"
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = ?1 AND entity_id = ?3"+rule, entityType, sid, lid)
	return err
}

// yieldArtTx is the first half of settleArtLocksTx.
func yieldArtTx(ctx context.Context, tx *sql.Tx, entityType string, sid, lid int64) error {
	const locked = `(SELECT field FROM entity_curation WHERE entity_type = ?1 AND entity_id = %s AND locked = 1 AND lock_source = 'user')`
	roles, err := queryColumnTx[string](ctx, tx, `SELECT am.role FROM art_map am JOIN art_map own ON own.entity_type = ?1 AND own.entity_id = ?2 AND own.role = am.role
		WHERE am.entity_type = ?1 AND am.entity_id = ?3 AND `+artLockField+` IN `+fmt.Sprintf(locked, "?3")+` AND `+artLockField+` NOT IN `+fmt.Sprintf(locked, "?2"),
		entityType, sid, lid)
	if err != nil {
		return err
	}
	for _, role := range roles {
		if _, err := tx.ExecContext(ctx, `DELETE FROM entity_curation WHERE entity_type = ?1 AND entity_id = ?2
			AND field = (SELECT `+artLockField+` FROM (SELECT ?3 AS role) am)`, entityType, sid, role); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM art_map WHERE entity_type = ? AND entity_id = ? AND role = ?", entityType, sid, role); err != nil {
			return err
		}
	}
	return nil
}

// repointArtMap resolves the loser's art_map rows (polymorphic, no FK) per role:
// the survivor keeps every role it already fills and inherits the loser's rows
// only for the roles it lacks. The art_map primary key is (entity_type,
// entity_id, role), so the UPDATE OR IGNORE lands each loser row exactly when
// the survivor has no image in that role; a filled slot conflicts, is skipped by
// the IGNORE, and is then dropped with the rest of the loser's remainder, whose
// now-unreferenced sources GCArt reclaims. A merge can therefore fill the
// survivor's missing back cover from the loser without displacing the survivor's own
// front, unless a person locked the loser's (yieldArtTx, which runs ahead). Whole rows
// move, so an attachment's provenance rides along.
func repointArtMap(ctx context.Context, tx *sql.Tx, entityType string, sid, lid int64) error {
	if _, err := tx.ExecContext(ctx,
		"UPDATE OR IGNORE art_map SET entity_id = ? WHERE entity_type = ? AND entity_id = ?",
		sid, entityType, lid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		"DELETE FROM art_map WHERE entity_type = ? AND entity_id = ?", entityType, lid)
	return err
}

// mergedColumns are the columns of each entity type an edit sets and a merge settles between its
// two sides. A sort override has no column of its own: it is its row, and reaches the key once
// the row has moved (refreshEntitySortKeyTx).
var mergedColumns = map[model.MergeEntity][]string{
	model.MergeArtist:       {"mbid"},
	model.MergeReleaseGroup: {"mbid", "type", originalDateField},
	model.MergeAlbum:        {"mbid", "label", "barcode", "catalog_number", "media", "country"},
}

// sideValue is what one side of a merge holds in a field, with the row saying who gave it.
type sideValue struct {
	field, value string
	has          bool // there is a row
	attr         model.Attribution
	locked       bool
	byPerson     bool // who locked it is one
	found        bool
	at           int64
}

// held reports a value somebody means the entity to have: one a lock keeps, an empty one
// included, or one an edit gave it.
func (v sideValue) held() bool {
	return v.has && (v.locked || !v.found && v.value != "")
}

// mergedValues is what settling a merge's values leaves to follow up: the ones an album took from
// the loser with their rows, which its own files never carried, and what became of its id.
type mergedValues struct {
	carried []sideValue
	gained  bool              // the survivor had no id and has the loser's
	gone    string            // the id it had, where the loser's took its place
	by      model.Attribution // who gave the loser that one
}

// settleMergedValuesTx decides which side of a merge each of the survivor's values comes from,
// ahead of the curation re-point, and leaves only rows that are about the value they end up
// beside. A side holding its value (sideValue.held) keeps it, the survivor first, but for a value a
// person locked on the loser and nobody but a service locked on the survivor. Where neither
// does the survivor's stands, and it takes one it has none of. An empty value the loser holds
// gives way to any the survivor has, and so does the type a group starts with, "album", to a
// more specific one, until a pass has looked the group up.
//
// The survivor gives its id up for another only where the merge says the two are one
// (mergeAsAlias), since its own files go on naming the one it has. Songs an edit or a retag
// brings to an album (mergeByItems) are the album's, which keeps every value it has, whoever
// holds theirs.
//
// What the pass found by an id goes along with it, off the side that gives it up and with the
// loser's where that is not the one the survivor comes to hold.
func settleMergedValuesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, table string, sid, lid int64, basis mergeBasis) (mergedValues, error) {
	var out mergedValues
	columns := mergedColumns[et]
	if columns == nil {
		return out, nil
	}
	own, err := sideValuesTx(ctx, tx, et, table, sid, columns)
	if err != nil {
		return out, err
	}
	lost, err := sideValuesTx(ctx, tx, et, table, lid, columns)
	if err != nil {
		return out, err
	}
	started := "" // the type that says nothing yet
	if et == model.MergeReleaseGroup {
		var looked bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM entity_enrichment WHERE entity_type = ? AND entity_id = ? AND matched = 1)",
			model.EnrichReleaseGroupType, sid).Scan(&looked); err != nil {
			return out, err
		}
		if !looked {
			started = "album"
		}
	}
	drop := func(id int64, field string) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = ?", table, id, field)
		return err
	}
	var newEvidence bool
	var id string // the survivor's, once its field is settled
	for i := range own {
		if i == 1 && (et == model.MergeAlbum || et == model.MergeReleaseGroup) {
			// What the pass found by an id goes where the id goes, and nowhere without it.
			user := model.Attribution{Source: model.SourceUser}
			if left := lost[0].value; left != "" && !strings.EqualFold(left, id) {
				if err := dropFoundTx(ctx, tx, et, lid, id, user); err != nil {
					return out, err
				}
				if err := clearEnrichmentArtTx(ctx, tx, model.ArtEntity(et), lid); err != nil {
					return out, err
				}
			} else if left == "" {
				if err := dropRefusedTx(ctx, tx, et, lid, id); err != nil {
					return out, err
				}
			}
			if out.gone != "" {
				err = dropFoundTx(ctx, tx, et, sid, id, user)
			} else if out.gained {
				err = dropRefusedTx(ctx, tx, et, sid, id)
			}
			if err != nil {
				return out, err
			}
			if lost, err = sideValuesTx(ctx, tx, et, table, lid, columns); err != nil {
				return out, err
			}
			if own, err = sideValuesTx(ctx, tx, et, table, sid, columns); err != nil {
				return out, err
			}
		}
		mine, theirs, f := own[i], lost[i], own[i].field
		if i == 0 {
			id = mine.value
		}
		persons := basis != mergeByItems && theirs.byPerson && !mine.byPerson && theirs.value != "" && !strings.EqualFold(mine.value, theirs.value)
		if mine.held() && !persons {
			if basis == mergeByItems && !strings.EqualFold(mine.value, theirs.value) {
				// The lock on another value stays with it, and that one is not coming.
				if err := drop(lid, f); err != nil {
					return out, err
				}
			}
			continue
		}
		if mine.value != "" && !strings.EqualFold(mine.value, theirs.value) && (basis == mergeByItems || f == "mbid" && basis != mergeAsAlias) {
			if err := drop(lid, f); err != nil {
				return out, err
			}
			continue
		}
		foundForGone := out.gone != "" && mine.has && mine.found
		if out.gone != "" {
			started = "album"
		}
		takes := foundForGone || theirs.held() && (theirs.value != "" || mine.value == "") ||
			mine.value == "" && (theirs.value != "" || theirs.has) ||
			f == "type" && mine.value == started && theirs.value != "" && theirs.value != started
		if !takes {
			// A row of the loser's about the same value says who gave the survivor's.
			if mine.has || theirs.value != mine.value {
				if err := drop(lid, f); err != nil {
					return out, err
				}
			}
			continue
		}
		// An unlocked clear on the survivor goes with the value that replaces it.
		if err := drop(sid, f); err != nil {
			return out, err
		}
		if f != "sort" && mine.value != theirs.value {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+f+" = NULLIF(?, '') WHERE id = ?", theirs.value, sid); err != nil {
				return out, err
			}
		}
		switch {
		case f == "mbid" && !strings.EqualFold(mine.value, theirs.value):
			id = theirs.value
			out.gained, out.gone, out.by = mine.value == "", mine.value, theirs.attr
		case et == model.MergeAlbum && f != "mbid" || fromFiles(et, f):
			if theirs.has && (mine.has || mine.value != theirs.value) {
				out.carried = append(out.carried, theirs)
			}
			newEvidence = newEvidence || mine.value != theirs.value && slices.Contains(albumMatchEvidence, f)
		}
	}
	if out.gone != "" {
		// The survivor's files list the id it had. The merge gives them the other in its place,
		// also where the pass found that one, or the loser's files gave it, and somebody locked it.
		if _, err := tx.ExecContext(ctx, `UPDATE entity_curation SET found = 0, value = (SELECT mbid FROM `+table+` WHERE id = ?2),
				source = CASE source WHEN 'tag' THEN 'user' ELSE source END
			WHERE entity_type = ?1 AND entity_id = ?2 AND field = 'mbid'`, table, lid); err != nil {
			return out, err
		}
		if err := entityIDMovedTx(ctx, tx, et, sid, id, out.by); err != nil {
			return out, err
		}
		if et == model.MergeAlbum {
			if err := deleteAlbumFieldsMarkerTx(ctx, tx, sid); err != nil {
				return out, err
			}
		}
	}
	if newEvidence {
		// A value the release matcher and the art and fields walks ask by, which none had for
		// this album (deriveAlbumsTx).
		if err := clearUnmatchedAlbumMarkerTx(ctx, tx, sid); err != nil {
			return out, err
		}
		if err := albumEvidenceLandedTx(ctx, tx, sid); err != nil {
			return out, err
		}
	}
	return out, nil
}

// dropRefusedTx takes back what a pass found of a release group it matched to another id than now, the
// one a merge leaves it, and could not give that, since another group holds it.
func dropRefusedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, now string) error {
	var refused bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entity_enrichment WHERE entity_type = ? AND entity_id = ? AND matched = 1
		AND COALESCE(mbid, '') COLLATE NOCASE NOT IN ('', ?))`, model.EnrichReleaseGroupType, id, now).Scan(&refused)
	if err != nil || !refused || et != model.MergeReleaseGroup || now == "" {
		return err
	}
	return entityIDMovedTx(ctx, tx, et, id, now, model.Attribution{Source: model.SourceUser})
}

// sideValuesTx reads an entity's values of columns, and last its sort override, each with its
// curation row.
func sideValuesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, table string, id int64, columns []string) ([]sideValue, error) {
	out := make([]sideValue, len(columns)+1)
	exprs, dests := make([]string, len(columns)), make([]any, len(columns))
	at := map[string]*sideValue{"sort": &out[len(columns)]}
	for i, c := range columns {
		exprs[i], dests[i] = "COALESCE("+c+", '')", &out[i].value
		out[i].field, at[c] = c, &out[i]
	}
	at["sort"].field = "sort"
	if err := tx.QueryRowContext(ctx, "SELECT "+strings.Join(exprs, ", ")+" FROM "+table+" WHERE id = ?", id).Scan(dests...); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT field, source, COALESCE(provider, ''), locked, COALESCE(lock_source, '') = 'user', found, COALESCE(value, ''), updated_at
		FROM entity_curation WHERE entity_type = ? AND entity_id = ?`, string(et), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r := sideValue{has: true}
		if err := rows.Scan(&r.field, &r.attr.Source, &r.attr.Provider, &r.locked, &r.byPerson, &r.found, &r.value, &r.at); err != nil {
			return nil, err
		}
		v := at[r.field]
		if v == nil {
			continue
		}
		if r.field != "sort" {
			r.value = v.value
		}
		*v = r
	}
	return out, rows.Err()
}

// repointEntityCuration re-points the loser's entity_curation rows (polymorphic, no
// FK) onto the survivor with locked-wins: on a field both carry, the survivor keeps its
// value and source but unions the lock, so a value the loser had protected stays
// protected (settleMergedValuesTx has the loser's row stand alone where its value won); a field only the loser carries moves onto the survivor. A lock comes with
// whoever set it, and where both sides locked a field a person's stands. The art fields
// are the one exception to the union, for the reason given below. It is the entity analogue
// of repointArtMap. A genre merge finds no rows and is a no-op.
func repointEntityCuration(ctx context.Context, tx *sql.Tx, entityType string, sid, lid int64) error {
	// 'art' and every 'art.<role>' are left out of the union, because their subject is not in
	// this table. repointArtMap is survivor-wins per role for the image, so unioning the lock
	// on a role both entities carry would leave the survivor's own picture (often a
	// fetched one) wearing the lock the loser put on a different picture, shielding it
	// from the pass that would correct it. Excluding them lets each lock follow its own
	// image instead: where the survivor holds no image in a role, repointArtMap moves
	// the loser's in and the OR IGNORE below moves its lock with it.
	//
	// The pairing holds where a role is empty on one side and filled on the other,
	// which is the case that arises. It is not a guarantee: whichever lock row reaches
	// the survivor stands over whichever image reaches the same slot, so a role where
	// one side brought the picture and the other brought the lock ends with both.
	// Survivor-wins on each, one role at a time, is the whole rule. A lock on the survivor's
	// own picture stays its holder's; a person's is taken only over a role it has none in.
	if _, err := tx.ExecContext(ctx,
		`UPDATE entity_curation AS s SET locked = 1, lock_source = l.lock_source, lock_provider = l.lock_provider
		 FROM entity_curation l
		 WHERE s.entity_type = ?1 AND s.entity_id = ?2 AND l.entity_type = ?1 AND l.entity_id = ?3
		   AND l.field = s.field AND l.locked = 1
		   AND (s.locked = 0 AND s.field <> 'art' AND s.field NOT LIKE 'art.%'
		     OR s.locked = 1 AND s.lock_source <> 'user' AND l.lock_source = 'user'
		       AND NOT EXISTS (SELECT 1 FROM art_map am WHERE am.entity_type = ?1 AND am.entity_id = ?2
		         AND s.field = `+artLockField+`))`,
		entityType, sid, lid); err != nil {
		return err
	}
	// Move the loser's non-colliding rows onto the survivor; OR IGNORE keeps the
	// survivor's row (its value/source already won) on a field both carry.
	if _, err := tx.ExecContext(ctx,
		"UPDATE OR IGNORE entity_curation SET entity_id = ? WHERE entity_type = ? AND entity_id = ?",
		sid, entityType, lid); err != nil {
		return err
	}
	// Drop any loser rows a collision left behind.
	_, err := tx.ExecContext(ctx,
		"DELETE FROM entity_curation WHERE entity_type = ? AND entity_id = ?", entityType, lid)
	return err
}

// repointEntityPlayState re-points the loser's entity_play_state rows (polymorphic, no
// FK) onto the survivor. For a user who touched only one of the two entities the row
// moves across intact; for a user who touched both, the survivor's row absorbs the
// loser's by (value, changed_at) pair: the star pair and the rating pair each stay the
// survivor's when the survivor already has one (survivor-wins on a conflict, deliberately
// ignoring the recorded-time stamps, so this is not the SetEntityStar recorded-time
// guard) and are inherited from the loser only when the survivor has none.
//
// This preserves a user's disjoint state, a rating on one merged entity and a star on the
// other, the same way repointArtMap and repointEntityCuration preserve a role or field
// only the loser held. Those tables key one row per sub-value, so a plain re-point already
// keeps the disjoint ones; this table packs star and rating into a single row, so the fold
// below is what gives it the same non-lossy behavior. "Has a pair" tests the pair's
// *_changed_at, not its value, so a user who rated the survivor then cleared it (rating
// NULL, rating_changed_at set) keeps that cleared state rather than inheriting the loser's
// stale rating. A kind whose users starred nothing finds no rows and is a no-op. It reports
// whether the loser held any state to bring.
func repointEntityPlayState(ctx context.Context, tx *sql.Tx, entityType string, sid, lid int64) (bool, error) {
	var held bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM entity_play_state WHERE entity_type = ? AND entity_id = ?)",
		entityType, lid).Scan(&held); err != nil || !held {
		return false, err
	}
	// Fold the loser's disjoint pairs into the survivor's row for every user who has both.
	// Each field's CASE keys on the survivor's own *_changed_at so a pair moves as a unit;
	// updated_at advances to the later real row-touch of the two.
	loSub := func(col string) string {
		return "(SELECT lo." + col + " FROM entity_play_state lo" +
			" WHERE lo.user_id = entity_play_state.user_id AND lo.entity_type = entity_play_state.entity_type AND lo.entity_id = ?)"
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE entity_play_state SET
		   rating             = CASE WHEN rating_changed_at  IS NULL THEN `+loSub("rating")+`             ELSE rating END,
		   rating_changed_at  = CASE WHEN rating_changed_at  IS NULL THEN `+loSub("rating_changed_at")+`  ELSE rating_changed_at END,
		   starred_at         = CASE WHEN starred_changed_at IS NULL THEN `+loSub("starred_at")+`         ELSE starred_at END,
		   starred_changed_at = CASE WHEN starred_changed_at IS NULL THEN `+loSub("starred_changed_at")+` ELSE starred_changed_at END,
		   updated_at         = MAX(updated_at, COALESCE(`+loSub("updated_at")+`, 0))
		 WHERE entity_type = ? AND entity_id = ?
		   AND EXISTS (SELECT 1 FROM entity_play_state lo
		               WHERE lo.user_id = entity_play_state.user_id AND lo.entity_type = entity_play_state.entity_type AND lo.entity_id = ?)`,
		lid, lid, lid, lid, lid, entityType, sid, lid); err != nil {
		return false, err
	}
	// Move the loser rows of users who have no survivor row (UPDATE OR IGNORE lands them on
	// the survivor), then drop the folded leftovers whose IGNORE skipped them.
	if _, err := tx.ExecContext(ctx,
		"UPDATE OR IGNORE entity_play_state SET entity_id = ? WHERE entity_type = ? AND entity_id = ?",
		sid, entityType, lid); err != nil {
		return false, err
	}
	_, err := tx.ExecContext(ctx,
		"DELETE FROM entity_play_state WHERE entity_type = ? AND entity_id = ?", entityType, lid)
	return err == nil, err
}

// unionEnrichmentMarker inherits the loser's enrichment marker onto the survivor
// when the survivor has none (OR IGNORE keeps the survivor's), then removes the
// loser's. Called only for artist/release_group (the marker's entity types).
func unionEnrichmentMarker(ctx context.Context, tx *sql.Tx, table string, sid, lid int64) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO entity_enrichment(entity_type, entity_id, provider, matched, mbid, enriched_at, owed)
		 SELECT entity_type, ?, provider, matched, mbid, enriched_at, owed
		 FROM entity_enrichment WHERE entity_type = ? AND entity_id = ?`,
		sid, table, lid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		"DELETE FROM entity_enrichment WHERE entity_type = ? AND entity_id = ?", table, lid)
	return err
}
