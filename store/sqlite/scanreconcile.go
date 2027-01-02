package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// This file holds the album re-key reconciliation the scan path needs. A heuristic
// album key embeds the folder and the release group above it, so moving a release on
// disk or retagging its title or artist keys every member onto a fresh album row while
// the old row drains to zero tracks and ghosts with its pid, curation, art, and stars
// until a manual GC destroys it. A scan resolves one file at a time and
// has no batch to check all-members against, the way the edit-path rename pre-pass does,
// so the detection lives at the write that re-keys: reconcileAlbumRekeyTx runs inside the
// same transaction, just after the track's album FK moves, and does its work on the file
// whose move empties the old row. An organize takes an album's key along itself
// (albumfolder.go).
//
// A release id that came to an album's files, went from them or changed takes them off it
// too, as a tagger run over a library leaves it. A file names its release outright, so the
// row the last of the album's own songs went to is the album, with nothing else to vouch for
// it, and the id the drained row had from its files gives way to the one they name now
// (carryAlbumTx, heldIDTx). A song merged into the album may be read ahead of its own, and stays
// by a fold of the id then; the first of its own makes the row all the same and ends the fold
// (releaseTakenTx), so either order runs through the one carry. A locked id gives way only to
// a scan told to ignore locks, and otherwise no song leaves (lockedReleaseIDs). The rest of this
// is about two rows keyed by their names.
//
// Eight guards stand between a drained row and the carry, and every one of them must
// pass: both album ids are present and different, the old row holds no tracks but deleted
// ones (no part of the album, liveMembers) or, once its own songs have all gone to one other
// folder or artist, those merged into it (ownSongsGoneTx), both rows still exist, both keys are
// heuristic (an mbid-keyed album carries no folder and survives a move untouched), something
// corroborates that the two rows are one release, the destination key has a folder
// segment, the two albums do not carry different MusicBrainz ids, and neither do the
// release groups above them. The folder segment matters on its own: an empty one is a key
// no scan of a real file computes, so moving the old row onto it would strand its
// attachments on the next resolve. The two id guards are there because a heuristic key
// says nothing about the mbid column, which enrichment fills without re-keying, so two
// rows naming genuinely different releases can reach this point with the retag evidence
// looking sound. Conflicting ids refuse the carry outright, on either rung.
//
// The corroboration is what keeps two albums that merely landed on one key from folding
// together, and any one of these signals is enough:
//
//   - the two rows sit under one release group, which a plain move leaves standing and
//     no retag of the title or artist does
//   - both keys carry the same folder segment, which is the retag in place
//   - the file reached this scan through an essence relink out of the folder the old key
//     names, which is the retag done with a move
//   - the file's newest committed organize_journal row runs from the old key's folder to
//     the new key's, which is an organize that left the key behind with a song that
//     stayed. Both ends are compared, so a row left by some earlier hop corroborates
//     nothing, which is what the journal needs given that it keeps every move until
//     `db vacuum --journal-days` prunes a job. A job pruned before the scan that catches
//     up with it vouches for nothing, so an album whose release group the organize also
//     re-keyed (the one other signal gone) is left behind and a new one minted, as
//     PruneOrganizeJournal says.
//
// The comparison is fuzzy rather than exact. It runs on match keys, which fold
// punctuation and separators to single spaces, so two genuinely different folders can
// fold to one string. What carries the rest of the weight is the precondition: the old
// row is empty, the new one is where its members just went, and the guards above have
// already refused everything that is not a heuristic pair of album rows.
//
// The relink signal is the loosest of the four. An album whose members lived in the
// folder its key names satisfies it by construction, since a relink of any of them runs
// out of that folder, so moving those files into another release's folder and retagging
// them there reads as corroborated. What stands between that and a wrong fold is how
// specific the old key's folder segment is, plus the id refusals above.
//
// What carries: when the destination row is bare the old row survives, keeps its id and
// pid, and adopts the new key and display columns, which is the in-place rename analogue.
// Because the folder-segment signal alone is corroboration enough, this can also fold two
// heuristic albums from different release groups that merely share a folder, when a retag
// drains one onto the other: the bare destination merges away and the drained row's pid
// takes over its key. When the destination already carries attachments of its own, or
// neither row does and it had more of the songs before (a stray track retagged into the
// album beside it), it survives instead and the drained row folds into it through
// mergeEntityTx: locked-wins curation, survivor-wins art per role, star fold, mbid union,
// loser OpDelete.
// Either way what the old row held reaches a live album. A retag that re-keyed the release
// group as well moves the surviving album under the group its new key names, and a group
// the carry leaves holding no albums folds together with that one, so the ghost does not
// simply move up a level. Which of the two groups survives follows the album rung: a
// destination group this scan just created gives way to the old one, which keeps its pid
// and adopts the new key, while a destination holding attachments or albums of its own
// survives instead. Artist rows are untouched, since a move never re-keys them.
//
// An edit of the last live song an album has comes here too. One that leaves others there does not
// (leftToOthersTx).
//
// What falls through to the ghost, silently and on purpose:
//
//   - a partial move, where the old row still holds members. The reconciliation waits
//     for the file that drains it, so a half-moved release stays split until the rest
//     arrives, and stays split for good if it never does.
//   - an album holding duplicate copies of a file, which never relinks: the essence
//     match is deliberately exactly-one, so a copied file scans as a new file and the
//     old row keeps a member
//   - an album whose members scatter across several folders, where the destination of
//     the last re-keyed file takes the carry. A batch edit that splits one album across
//     several titles inside one folder ends the same way. It is one live album rather
//     than a ghost, which is what matters; picking a better winner is not worth the
//     machinery for a layout a user made by hand.
//   - two editions of one release group trading folders in a single scan, where each
//     drain reconciles onto whatever row the other left behind. The attachments stay on
//     live albums, but which edition ends up wearing which is the order the files were
//     walked in.

// rekeyAlbum is the state of one side of a candidate re-key, read before any write so
// the merge branch can adopt values from a row it is about to delete.
type rekeyAlbum struct {
	id    int64
	pid   string
	key   string
	title string
	mbid  sql.NullString
	rgID  sql.NullInt64
}

// rekeyGroup is the state of one side of a release-group fold, read for the same
// reason: the surviving row adopts the identity of the one being deleted.
type rekeyGroup struct {
	id       int64
	pid      string
	key      string
	title    string
	mbid     sql.NullString
	artistID sql.NullInt64
}

// reconcileAlbumRekeyTx carries an album's identity and attachments onto the row a scan
// just re-keyed its members to. It takes the album the track sat on before the FK update
// and the one it sits on after, plus the two corroborating signals the caller holds: the
// path the file was relinked from (empty when it was found where it already was) and its
// file id, for the organize journal. own says the track was one the old album is keyed by.
// Any guard failure returns nil and leaves the old row to ghost.
func reconcileAlbumRekeyTx(ctx context.Context, tx *sql.Tx, priorAlbumID, newAlbumID int64, priorPath string, fileID int64, own, ignoreLocks, byEdit bool, affected *affectedRollups) error {
	if priorAlbumID == 0 || newAlbumID == 0 || priorAlbumID == newAlbumID {
		return nil
	}
	if err := noteRefiledTx(ctx, tx, priorAlbumID, newAlbumID); err != nil {
		return err
	}
	return carryDrainedTx(ctx, tx, priorAlbumID, newAlbumID, priorPath, fileID, own, ignoreLocks, byEdit, affected)
}

// followedTx is reconcileAlbumRekeyTx for a song somebody had put on the album prior, which its file has
// come to take to dest. It takes the album along only as the last to follow songs of it there.
func followedTx(ctx context.Context, tx *sql.Tx, prior, dest int64, priorPath string, fileID int64, ignoreLocks bool, affected *affectedRollups) error {
	var last bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT songs FROM album_refiled WHERE prior_id = ?1 AND dest_id = ?2), 0) > 1
		AND NOT EXISTS(SELECT 1 FROM track WHERE album_id = ?1)`, prior, dest).Scan(&last); err != nil || !last {
		return err
	}
	return carryDrainedTx(ctx, tx, prior, dest, priorPath, fileID, false, ignoreLocks, false, affected)
}

// carryDrainedTx is reconcileAlbumRekeyTx once the song is counted.
func carryDrainedTx(ctx context.Context, tx *sql.Tx, priorAlbumID, newAlbumID int64, priorPath string, fileID int64, own, ignoreLocks, byEdit bool, affected *affectedRollups) error {
	var members int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM track t "+liveMembers+" WHERE t.album_id=?", priorAlbumID).Scan(&members); err != nil {
		return err
	}
	prior, err := loadRekeyAlbumTx(ctx, tx, priorAlbumID)
	if err != nil || prior == nil {
		return err
	}
	dest, err := loadRekeyAlbumTx(ctx, tx, newAlbumID)
	if err != nil || dest == nil {
		return err
	}
	if members != 0 {
		if gone, err := ownSongsGoneTx(ctx, tx, prior, dest, own); err != nil || !gone {
			return err
		}
		// They joined an album that had songs already. The ones somebody put on this one stay on it.
		if holds, err := holdsSongsTx(ctx, tx, prior.id); err != nil {
			return err
		} else if holds {
			if had, _, err := songsBeforeTx(ctx, tx, model.MergeAlbum, dest.id, prior.id); err != nil || had > 0 {
				return err
			}
		}
	}
	// An mbid-keyed album carries no folder segment and survives a move or a retag of its
	// names untouched. What takes its songs off it is the release id in their files coming,
	// going or changing, which only a read of them says. A file names its release outright,
	// so the row the last of them went to is the album, and nothing more has to vouch for it.
	if !keyedByNames(prior, dest) {
		if fileID == 0 {
			return nil
		}
		return carryAlbumTx(ctx, tx, prior, dest, ignoreLocks, false, affected)
	}
	corroborated, err := rekeyCorroboratedTx(ctx, tx, prior, dest, priorPath, fileID)
	if err != nil || !corroborated {
		return err
	}
	// An empty folder segment is a key no scan of a real file computes, so moving the
	// old row onto it would strand its attachments on the next resolve.
	if albumKeyFolder(dest.key) == "" {
		return nil
	}
	return carryAlbumTx(ctx, tx, prior, dest, ignoreLocks, byEdit, affected)
}

// releaseTakenTx follows a song that left the album prior for the row holding a release key. That
// ends a fold of the key, as there is where a song the album was keyed by makes the row for the
// release its file came to name. A release id leads to the album keyed on it, so the songs of
// prior that name it are filed again: those the fold held, and any whose title is an edit's, read
// ahead of this one and kept off the release because no album of that title had it yet
// (disownReleaseIDsTx). The album goes with them where none it is keyed by is left.
func releaseTakenTx(ctx context.Context, tx *sql.Tx, log logger, key string, prior, fileID int64, ignoreLocks bool, affected *affectedRollups) error {
	to, err := entityByKeyTx(ctx, tx, model.MergeAlbum, key, 0)
	if err != nil || to.id == 0 {
		return err
	}
	fold, err := entityByFoldTx(ctx, tx, model.MergeAlbum, key, 0)
	if err != nil {
		return err
	}
	if fold.id != 0 {
		if err := dropFoldTx(ctx, tx, model.MergeAlbum, key); err != nil {
			return err
		}
	}
	if prior == to.id {
		return nil
	}
	row, err := loadRekeyAlbumTx(ctx, tx, to.id)
	if err != nil || row == nil {
		return err
	}
	var songs []int64
	if err := eachRowTx(ctx, tx, `SELECT t.item_id, t.album FROM track t JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary'
		JOIN file f ON f.id = jf.file_id WHERE t.album_id = ? AND t.album_held = 0 AND f.release_mbid = ? AND (? OR EXISTS (SELECT 1 FROM field_provenance p
			WHERE p.item_id = t.item_id AND p.field = 'album' AND p.locked = 1)) ORDER BY t.item_id`,
		[]any{prior, strings.TrimPrefix(key, mbidKeyPrefix), fold.id == prior},
		func(song int64, title []byte) {
			if fold.id == prior || identity.TitleKey(string(title)) == identity.TitleKey(row.title) {
				songs = append(songs, song)
			}
		}); err != nil || len(songs) == 0 {
		return err
	}
	for _, song := range songs {
		if err := refileTx(ctx, tx, log, song, affected); err != nil {
			return err
		}
	}
	return carryDrainedTx(ctx, tx, prior, to.id, "", fileID, true, ignoreLocks, false, affected)
}

// folderTakenTx has the album a song is on answer for its release group in its folder. A fold of the
// group's id there leads to another album only while the group has none of its own in the folder
// (albumOfGroupTx), so it goes, and the songs of that album whose files name the group are filed
// again. Those of one whose id is locked stay by that.
func folderTakenTx(ctx context.Context, tx *sql.Tx, log logger, itemID int64, affected *affectedRollups) error {
	var album int64
	var key, group string
	var id sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT al.id, al.match_key, rg.match_key, rg.mbid FROM track t JOIN album al ON al.id = t.album_id
		JOIN release_group rg ON rg.id = al.release_group_id WHERE t.item_id = ?`, itemID).Scan(&album, &key, &group, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	folder := albumKeyFolder(key)
	if err != nil || folder == "" {
		return err
	}
	ids := []string{normMBID(id.String)}
	if named, ok := strings.CutPrefix(group, mbidKeyPrefix); ok && named != ids[0] {
		ids = append(ids, named)
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		fold := identity.AlbumKey("", mbidKeyPrefix+id, 0, folder)
		other, err := entityByFoldTx(ctx, tx, model.MergeAlbum, fold, album)
		if err != nil {
			return err
		}
		if other.id == 0 {
			continue
		}
		if err := dropFoldTx(ctx, tx, model.MergeAlbum, fold); err != nil {
			return err
		}
		if err := groupUnfoldedTx(ctx, tx, other.id, affected); err != nil {
			return err
		}
		if locked, err := entityFieldLockedTx(ctx, tx, string(model.MergeAlbum), other.id, "mbid"); err != nil || locked {
			return err
		}
		songs, err := foldSongsTx(ctx, tx, other.id)
		if err != nil {
			return err
		}
		for _, s := range songs {
			if k, err := idAlbumKeyTx(ctx, tx, s.named, s.path); err != nil {
				return err
			} else if k != fold {
				continue
			}
			if err := refileTx(ctx, tx, log, s.item, affected); err != nil {
				return err
			}
		}
	}
	return nil
}

// ownSongsGoneTx reports whether the songs prior is keyed by have gone to dest, so that all the
// songs left on it joined it by a fold: those merged into it are no reason to leave it behind.
// own says the song just gone was one prior was keyed by, which takes the album wherever it
// went. One that a fold held takes it only where dest is prior's own key in another folder, or
// under another artist in the same one, as the moves and renames of the catalog leave it.
func ownSongsGoneTx(ctx context.Context, tx *sql.Tx, prior, dest *rekeyAlbum, own bool) (bool, error) {
	from, to := albumKeyFolder(prior.key), albumKeyFolder(dest.key)
	named := from != "" && to != ""
	moved := named && strings.TrimSuffix(prior.key, from) == strings.TrimSuffix(dest.key, to)
	recredited := named && from == to && identity.KeyTitle(prior.key) != "" && identity.KeyTitle(prior.key) == identity.KeyTitle(dest.key)
	if !own && !moved && !recredited {
		return false, nil
	}
	// A song is on an album by something other than its key through a fold, through the id
	// the album holds, which its file names, or because somebody put it there.
	var folds, held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entity_fold WHERE entity_type = 'album' AND entity_pid = ?1),
		EXISTS(SELECT 1 FROM track WHERE album_id = ?2 AND album_held = 1)`, prior.pid, prior.id).Scan(&folds, &held); err != nil ||
		!folds && !held && strings.TrimSpace(prior.mbid.String) == "" {
		return false, err
	}
	// One song of each folder, names and release ids answers for the rest.
	songs, err := func() ([]int64, error) {
		rows, err := tx.QueryContext(ctx, `SELECT t.item_id, t.album, t.artist, t.album_artist, f.release_mbid, f.release_group_mbid, t.compilation, f.path FROM track t `+liveMembers+`
			JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id WHERE t.album_id = ? AND t.album_held = 0`, prior.id)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		seen := map[[7]string]bool{}
		for rows.Next() {
			var id int64
			var names [7]string
			var path []byte
			if err := rows.Scan(&id, &names[0], &names[1], &names[2], &names[3], &names[4], &names[5], &path); err != nil {
				return nil, err
			}
			if names[6] = filepath.Dir(string(path)); !seen[names] {
				seen[names] = true
				out = append(out, id)
			}
		}
		return out, rows.Err()
	}()
	if err != nil {
		return false, err
	}
	for _, song := range songs {
		tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
		if err != nil {
			return false, err
		}
		f, err := filingTx(ctx, tx, song, tr, place)
		if err != nil {
			return false, err
		}
		// A song whose names a fold holds here stays by that, though its file names the release
		// the album is keyed on as well.
		if f.foldKey == "" && (!f.folded || f.album == prior.key) {
			return false, nil
		}
	}
	return true, nil
}

// carryAlbumTx makes one album of prior and dest, the row holding the key prior's files have
// come to. Two that name different releases stay two. ignoreLocks is of a scan (heldIDTx), and
// byEdit says that an edit and no file took the songs there.
func carryAlbumTx(ctx context.Context, tx *sql.Tx, prior, dest *rekeyAlbum, ignoreLocks, byEdit bool, affected *affectedRollups) error {
	// Two different MusicBrainz ids are two different releases, whatever the folders
	// say. A row keeps its heuristic key while enrichment fills the mbid column, so a
	// pair like this reaches here with every guard above satisfied. Where the files came to
	// name a release themselves, the id the drained row had is the one they named before.
	restated := !keyedByNames(prior, dest)
	held, err := heldIDTx(ctx, tx, model.MergeAlbum, prior.id, prior.mbid, restated, ignoreLocks)
	if err != nil || mbidsConflict(held, dest.mbid) {
		return err
	}
	// The same rule for the groups above them, which the strip topology leaves
	// identified over heuristic albums.
	conflict, err := releaseGroupMBIDConflictTx(ctx, tx, prior.rgID, dest.rgID, restated, ignoreLocks)
	if err != nil {
		return err
	}
	stands, err := destinationStandsTx(ctx, tx, model.MergeAlbum, dest.id, prior.id)
	if err != nil {
		return err
	}
	// An album whose group's id is locked takes the release its files came to name and stays in the
	// group, whatever group they name. A row that stands is another album, of its own group.
	keepsGroup := false
	if restated && !stands && !ignoreLocks && prior.rgID.Valid && prior.rgID != dest.rgID {
		if keepsGroup, err = entityFieldLockedTx(ctx, tx, string(model.MergeReleaseGroup), prior.rgID.Int64, "mbid"); err != nil {
			return err
		}
	}
	if conflict && !keepsGroup {
		return nil
	}
	named, err := namedIDTx(ctx, tx, model.MergeAlbum, prior.id, prior.mbid, dest.mbid)
	if err != nil {
		return err
	}

	affected.rekeyed(prior.id, prior.key)
	// A retag re-keys the release group as well, so the two rows can sit under different
	// ones and the rollups of both are dirty, and those of their artists.
	for _, rgID := range []sql.NullInt64{prior.rgID, dest.rgID} {
		if rgID.Valid {
			if err := addRGChainToAffected(ctx, tx, rgID.Int64, affected); err != nil {
				return err
			}
		}
	}

	if prior.rgID.Valid && dest.rgID.Valid && !keepsGroup {
		if err := noteRegroupedTx(ctx, tx, prior.id, prior.rgID.Int64, dest.rgID.Int64); err != nil {
			return err
		}
	}
	// A key that moved with its folder is the album's own. Songs that came to another title or
	// release joined the album that has it.
	title, basis := dest.title, mergeByItems
	if !restated && strings.TrimSuffix(prior.key, albumKeyFolder(prior.key)) == strings.TrimSuffix(dest.key, albumKeyFolder(dest.key)) {
		basis = mergeByEntity
	}
	if stands {
		// The destination keeps its identity and absorbs the drained row. This is also the
		// answer to files moving into a folder that already holds a release: without it the
		// old row's curation would be dropped on the floor rather than merged.
		if _, err := mergeEntityTx(ctx, tx, model.MergeAlbum, "album",
			model.PID(dest.pid), model.PID(prior.pid), basis); err != nil {
			return err
		}
		if err := rejoinFoldersTx(ctx, tx, model.PID(dest.pid), prior.key, dest.key); err != nil {
			return err
		}
		if restated {
			if err := restateIDTx(ctx, tx, model.MergeAlbum, dest.id, named, ignoreLocks); err != nil {
				return err
			}
		}
		if err := foldDrainedReleaseGroupTx(ctx, tx, prior, dest, restated, ignoreLocks, byEdit, affected); err != nil {
			return err
		}
		return foldLeftIDsTx(ctx, tx, model.PID(dest.pid), restated)
	}

	// The old row survives with its pid and takes over the new key. The destination is
	// usually the row this scan just created under the new folder; when it is instead a
	// populated but uncurated album, the drained curated row keeps its pid and absorbs it,
	// which is the same carry seen from the other side. mergeEntityTx moves the members (the
	// current track's FK included) onto the survivor and deletes the other row, which frees
	// the key for the rewrite below.
	//
	// The release group goes with the key. Nothing else moves it (an album merge repoints
	// tracks, not the album's own group), so without this the survivor would wear a key
	// naming one group while pointing at another, and every later scan would fork it off
	// again. It moves first, or the songs the merge brings would owe the id of the group left.
	if dest.rgID.Valid && !keepsGroup {
		if _, err := tx.ExecContext(ctx, "UPDATE album SET release_group_id = ? WHERE id = ?", dest.rgID, prior.id); err != nil {
			return err
		}
	}
	// The id its songs' files name comes first, so what was found by it on the other row comes along
	// and what was found by the one it had does not.
	if restated {
		if err := restateIDTx(ctx, tx, model.MergeAlbum, prior.id, named, ignoreLocks); err != nil {
			return err
		}
	}
	if _, err := mergeEntityTx(ctx, tx, model.MergeAlbum, "album",
		model.PID(prior.pid), model.PID(dest.pid), mergeByEntity); err != nil {
		return err
	}
	// A move leaves the album its title, and so does a release id come to its files: the row
	// its key was found under has that of whichever song was read first, which may be one
	// merged into it or one of several titles a release holds together. The songs say what it
	// is called once none of them states the title it has (titleFollowsFilesTx).
	if restated || basis == mergeByEntity {
		title = prior.title
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE album SET match_key=?, title=?, title_key=?, title_joined_key=? WHERE id=?",
		dest.key, title, model.SortKey(title), joinedKey(title), prior.id); err != nil {
		return err
	}
	if err := dropFoldTx(ctx, tx, model.MergeAlbum, dest.key); err != nil {
		return err
	}
	if err := refreshEntitySortKeyTx(ctx, tx, model.MergeAlbum, prior.id); err != nil {
		return err
	}
	if err := rejoinFoldersTx(ctx, tx, model.PID(prior.pid), prior.key, dest.key); err != nil {
		return err
	}
	// No delta here: mergeEntityTx already wrote the survivor's OpUpdate, and a consumer
	// refetches after the transaction commits, so it reads the rewritten key. The group the row was
	// made under is left to the orphan sweep where the album kept its own.
	if keepsGroup {
		return foldLeftIDsTx(ctx, tx, model.PID(prior.pid), restated)
	}
	if err := foldDrainedReleaseGroupTx(ctx, tx, prior, dest, restated, ignoreLocks, byEdit, affected); err != nil {
		return err
	}
	return foldLeftIDsTx(ctx, tx, model.PID(prior.pid), restated)
}

// foldLeftIDsTx has the album a carry left answer to what the files of songs merged into it name:
// the release group, and where a release id took the album along the ones it had.
func foldLeftIDsTx(ctx context.Context, tx *sql.Tx, album model.PID, restated bool) error {
	if restated {
		if err := foldReleasesTx(ctx, tx, album); err != nil {
			return err
		}
	}
	_, err := foldGroupedTx(ctx, tx, album, true)
	return err
}

// rejoinFoldersTx has the album pid, which a retag in place took from one key to another,
// answer under its new names for the other folders it answered for under the old. Songs of it
// there that were read under the new names ahead of the rest made an album of their own,
// which is one with it. Two that name different releases stay two.
func rejoinFoldersTx(ctx context.Context, tx *sql.Tx, pid model.PID, from, to string) error {
	folder := albumKeyFolder(from)
	was, now := strings.TrimSuffix(from, folder), strings.TrimSuffix(to, albumKeyFolder(to))
	if folder == "" || folder != albumKeyFolder(to) || was == now {
		return nil
	}
	folds, err := queryColumnTx[string](ctx, tx, `SELECT key FROM entity_fold WHERE entity_type = 'album' AND entity_pid = ?1
		AND substr(key, 1, length(?2)) = ?2 ORDER BY key`, string(pid), was)
	if err != nil {
		return err
	}
	for _, fold := range folds {
		other, err := entityByKeyTx(ctx, tx, model.MergeAlbum, now+strings.TrimPrefix(fold, was), 0)
		if err != nil {
			return err
		}
		if other.id == 0 || other.pid == pid {
			continue
		}
		var here, there sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT (SELECT mbid FROM album WHERE pid = ?), (SELECT mbid FROM album WHERE id = ?)", string(pid), other.id).
			Scan(&here, &there); err != nil {
			return err
		}
		if mbidsConflict(here, there) {
			continue
		}
		if _, err := mergeEntityTx(ctx, tx, model.MergeAlbum, "album", pid, other.pid, mergeAsAlias); err != nil {
			return err
		}
	}
	return nil
}

// rekeyCorroboratedTx reports whether anything beyond the coincidence of a drain ties
// the two rows together. See the signals enumerated at the top of this file; any one of
// them is enough. Both folder segments must be non-empty before any of the folder
// comparisons mean anything, since two empty ones match each other and say nothing.
func rekeyCorroboratedTx(ctx context.Context, tx *sql.Tx, prior, dest *rekeyAlbum, priorPath string, fileID int64) (bool, error) {
	if prior.rgID.Valid && dest.rgID.Valid && prior.rgID.Int64 == dest.rgID.Int64 {
		return true, nil
	}
	priorFolder, destFolder := albumKeyFolder(prior.key), albumKeyFolder(dest.key)
	if priorFolder == "" || destFolder == "" {
		return false, nil
	}
	if priorFolder == destFolder {
		return true, nil
	}
	if priorPath != "" {
		folder, err := albumFolderTx(ctx, tx, []byte(priorPath))
		if err != nil {
			return false, err
		}
		if identity.MatchKey(folder) == priorFolder {
			return true, nil
		}
	}
	return organizeMovedFolderTx(ctx, tx, fileID, priorFolder, destFolder)
}

// organizeMovedFolderTx reports whether the file's newest committed organize move runs
// from priorFolder to destFolder. The journal keeps every move until a vacuum prunes its
// job, so only the newest row can describe the hop this re-key is catching up with, and
// both of its ends are compared to keep an older one from corroborating on its own. A row
// whose file was deleted holds a NULL file_id and is never read, nor is a companion step,
// which names no file.
func organizeMovedFolderTx(ctx context.Context, tx *sql.Tx, fileID int64, priorFolder, destFolder string) (bool, error) {
	if fileID == 0 {
		return false, nil
	}
	var src, dst []byte
	err := tx.QueryRowContext(ctx,
		`SELECT src, dst FROM organize_journal WHERE file_id=? AND state='committed'
		 ORDER BY created_at DESC, id DESC LIMIT 1`, fileID).Scan(&src, &dst)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	from, err := albumFolderTx(ctx, tx, src)
	if err != nil {
		return false, err
	}
	to, err := albumFolderTx(ctx, tx, dst)
	if err != nil {
		return false, err
	}
	return identity.MatchKey(from) == priorFolder && identity.MatchKey(to) == destFolder, nil
}

// foldDrainedReleaseGroupTx folds the old album's release group together with the
// destination's when the carry left it with no albums. A retag re-keys the group too,
// so without this the ghost the album carry just cleared would reappear one level up,
// holding the group's own stars, art, curation, mbid, and enrichment marker.
//
// Which of the two survives mirrors the album rung. A destination group a scan just
// created for the new key holds nothing but the album that carried onto it, so the old
// group survives, keeps its pid and attachments, and adopts the new identity, the way
// an in-place rename would. A destination that stands against it (destinationStandsTx), or
// carries albums of its own, survives instead and the drained group folds into it. An edit
// leaves that one as it is, with no album, to be found by its names again.
func foldDrainedReleaseGroupTx(ctx context.Context, tx *sql.Tx, prior, dest *rekeyAlbum, restated, ignoreLocks, byEdit bool, affected *affectedRollups) error {
	if !prior.rgID.Valid || !dest.rgID.Valid || prior.rgID.Int64 == dest.rgID.Int64 {
		return nil
	}
	var albums int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM album WHERE release_group_id=?", prior.rgID.Int64).Scan(&albums); err != nil {
		return err
	}
	if albums != 0 {
		return nil
	}
	priorGroup, err := loadRekeyGroupTx(ctx, tx, prior.rgID.Int64)
	if err != nil || priorGroup == nil {
		return err
	}
	destGroup, err := loadRekeyGroupTx(ctx, tx, dest.rgID.Int64)
	if err != nil || destGroup == nil {
		return err
	}
	// The album rung already refused a carry across conflicting ids, so nothing reaches
	// here with two of them. The fold checks anyway rather than trust its caller.
	held, err := heldIDTx(ctx, tx, model.MergeReleaseGroup, priorGroup.id, priorGroup.mbid, restated, ignoreLocks)
	if err != nil || mbidsConflict(held, destGroup.mbid) {
		return err
	}
	named, err := namedIDTx(ctx, tx, model.MergeReleaseGroup, priorGroup.id, priorGroup.mbid, destGroup.mbid)
	if err != nil {
		return err
	}
	fresh, err := freshReleaseGroupTx(ctx, tx, destGroup.id, priorGroup.id)
	if err != nil {
		return err
	}
	if !fresh {
		if byEdit {
			return nil
		}
		if _, err := mergeEntityTx(ctx, tx, model.MergeReleaseGroup, "release_group",
			model.PID(destGroup.pid), model.PID(priorGroup.pid), mergeByItems); err != nil {
			return err
		}
		if restated {
			if err := restateIDTx(ctx, tx, model.MergeReleaseGroup, destGroup.id, named, ignoreLocks); err != nil {
				return err
			}
		}
		return nil
	}
	if restated {
		if err := restateIDTx(ctx, tx, model.MergeReleaseGroup, priorGroup.id, named, ignoreLocks); err != nil {
			return err
		}
	}
	// The merge repoints the carried album back onto the old group and frees the fresh
	// row's unique match_key, which the rewrite below then takes.
	if _, err := mergeEntityTx(ctx, tx, model.MergeReleaseGroup, "release_group",
		model.PID(priorGroup.pid), model.PID(destGroup.pid), mergeByEntity); err != nil {
		return err
	}
	// The rewrite below flips the survivor's primary artist after the merge already
	// recomputed rollups, and may have given it another (settleGroupArtistsTx), so mark the
	// artists for the caller's rollup maintenance or their release_group_count goes stale. No delta for the rewrite: mergeEntityTx
	// already wrote the survivor's OpUpdate, and a consumer refetches after the
	// transaction commits.
	if priorGroup.artistID.Valid {
		affected.artists[priorGroup.artistID.Int64] = true
	}
	if destGroup.artistID.Valid {
		affected.artists[destGroup.artistID.Int64] = true
	}
	if err := addRGChainToAffected(ctx, tx, priorGroup.id, affected); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE release_group SET match_key=?, title=?, primary_artist_id=? WHERE id=?",
		destGroup.key, destGroup.title, destGroup.artistID, priorGroup.id); err != nil {
		return err
	}
	if err := dropFoldTx(ctx, tx, model.MergeReleaseGroup, destGroup.key); err != nil {
		return err
	}
	return refreshEntitySortKeyTx(ctx, tx, model.MergeReleaseGroup, priorGroup.id)
}

// freshReleaseGroupTx reports whether a carry's destination group reads as fresh: it does not
// stand against the drained one (destinationStandsTx) and holds no album but the one the
// carry moved onto it. That is usually a row this scan just made for the new key.
func freshReleaseGroupTx(ctx context.Context, tx *sql.Tx, destID, priorID int64) (bool, error) {
	stands, err := destinationStandsTx(ctx, tx, model.MergeReleaseGroup, destID, priorID)
	if err != nil || stands {
		return false, err
	}
	var albums int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM album WHERE release_group_id=?", destID).Scan(&albums); err != nil {
		return false, err
	}
	return albums == 1, nil
}

// mbidsConflict reports whether two rows carry different MusicBrainz ids. One id and
// one blank is not a conflict, since the typo-fix rule lets a lone id ride a rename.
func mbidsConflict(a, b sql.NullString) bool {
	x, y := strings.TrimSpace(a.String), strings.TrimSpace(b.String)
	return x != "" && y != "" && x != y
}

// releaseGroupMBIDConflictTx reports whether the two albums' groups carry different
// MusicBrainz ids. One album without a group, or both under the same one, can hold no
// conflict and reads nothing.
func releaseGroupMBIDConflictTx(ctx context.Context, tx *sql.Tx, priorRG, destRG sql.NullInt64, restated, ignoreLocks bool) (bool, error) {
	if !priorRG.Valid || !destRG.Valid || priorRG.Int64 == destRG.Int64 {
		return false, nil
	}
	var a, b sql.NullString
	if err := tx.QueryRowContext(ctx,
		"SELECT mbid FROM release_group WHERE id=?", priorRG.Int64).Scan(&a); err != nil {
		return false, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT mbid FROM release_group WHERE id=?", destRG.Int64).Scan(&b); err != nil {
		return false, err
	}
	a, err := heldIDTx(ctx, tx, model.MergeReleaseGroup, priorRG.Int64, a, restated, ignoreLocks)
	return mbidsConflict(a, b), err
}

// heuristicAlbumKeyPrefix marks an album key derived from tags and folder rather than a
// MusicBrainz release id. See identity.AlbumKey.
const heuristicAlbumKeyPrefix = "al:"

// albumKeyFolder returns the folder component of a heuristic album key, which is its
// last unit-separated segment.
func albumKeyFolder(key string) string {
	i := strings.LastIndexByte(key, 0x1f)
	if i < 0 {
		return ""
	}
	return key[i+1:]
}

// loadRekeyAlbumTx reads one album's re-key state, returning nil when the row is gone.
func loadRekeyAlbumTx(ctx context.Context, tx *sql.Tx, albumID int64) (*rekeyAlbum, error) {
	a := &rekeyAlbum{id: albumID}
	err := tx.QueryRowContext(ctx,
		"SELECT pid, match_key, title, mbid, release_group_id FROM album WHERE id=?", albumID).
		Scan(&a.pid, &a.key, &a.title, &a.mbid, &a.rgID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// loadRekeyGroupTx reads one release group's fold state, returning nil when the row is
// gone.
func loadRekeyGroupTx(ctx context.Context, tx *sql.Tx, rgID int64) (*rekeyGroup, error) {
	g := &rekeyGroup{id: rgID}
	err := tx.QueryRowContext(ctx,
		"SELECT pid, match_key, title, mbid, primary_artist_id FROM release_group WHERE id=?", rgID).
		Scan(&g.pid, &g.key, &g.title, &g.mbid, &g.artistID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return g, nil
}

// noteRefiledTx counts a song that went from one album to another, and from the one's release
// group to the other's, for destinationStandsTx to read when the first has none left.
func noteRefiledTx(ctx context.Context, tx *sql.Tx, prior, dest int64) error {
	var from, to sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT release_group_id FROM album WHERE id = ?1), (SELECT release_group_id FROM album WHERE id = ?2)",
		prior, dest).Scan(&from, &to); err != nil {
		return err
	}
	if err := refiledTx(ctx, tx, model.MergeAlbum, prior, dest); err != nil || !from.Valid || !to.Valid || from == to {
		return err
	}
	return refiledTx(ctx, tx, model.MergeReleaseGroup, from.Int64, to.Int64)
}

// noteRegroupedTx counts the songs of an album that goes from one release group to another with them,
// as noteRefiledTx does a song that goes alone.
func noteRegroupedTx(ctx context.Context, tx *sql.Tx, album, prior, dest int64) error {
	if prior == dest {
		return nil
	}
	var songs int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM track t "+liveMembers+" WHERE t.album_held = 0 AND t.album_id = ?", album).Scan(&songs); err != nil {
		return err
	}
	for range songs {
		if err := refiledTx(ctx, tx, model.MergeReleaseGroup, prior, dest); err != nil {
			return err
		}
	}
	return nil
}

// refiledTx counts one song from prior to dest: one fewer that came the other way where any
// did, since a song that goes back is counted in neither, and one more this way otherwise.
func refiledTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, prior, dest int64) error {
	table := string(et) + "_refiled"
	for _, back := range []string{
		"DELETE FROM " + table + " WHERE prior_id = ?2 AND dest_id = ?1 AND songs <= 1",
		"UPDATE " + table + " SET songs = songs - 1 WHERE prior_id = ?2 AND dest_id = ?1",
	} {
		r, err := tx.ExecContext(ctx, back, prior, dest)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n > 0 {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(prior_id, dest_id, songs) VALUES (?1, ?2, 1) ON CONFLICT(prior_id, dest_id) DO UPDATE SET songs = songs + 1", prior, dest)
	return err
}

// destinationStandsTx reports whether the row a carry lands on keeps its pid and takes the
// other in: one somebody curated does, and against a curated one so does one the pass found
// values for. Where nobody curated either, it is the one more of the songs were on before any
// went from the other to it (noteRefiledTx), the older of two that had as many. So a move or a retag in place keeps the entity it was, onto a row a scan has
// just made for it, while a few stray tracks joining an album leave the album its.
func destinationStandsTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, dest, prior int64) (bool, error) {
	curated, err := hasAttachmentsTx(ctx, tx, et, dest, false)
	if err != nil || curated {
		return curated, err
	}
	if curated, err = hasAttachmentsTx(ctx, tx, et, prior, false); err != nil || curated {
		if err != nil {
			return false, err
		}
		return hasAttachmentsTx(ctx, tx, et, dest, true)
	}
	own, had, err := songsBeforeTx(ctx, tx, et, dest, prior)
	if err != nil {
		return false, err
	}
	if own != had {
		return own > had, nil
	}
	return dest < prior, nil
}

// songsBeforeTx counts the songs dest and prior had before any went from prior to dest (noteRefiledTx),
// less those held on them.
func songsBeforeTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, dest, prior int64) (own, had int, err error) {
	songs := "SELECT COUNT(*) FROM track t " + liveMembers + " WHERE t.album_held = 0 AND t.album_id = "
	if et == model.MergeReleaseGroup {
		songs = "SELECT COUNT(*) FROM album al JOIN track t ON t.album_id = al.id " + liveMembers + " WHERE t.album_held = 0 AND al.release_group_id = "
	}
	var there, left, came int
	err = tx.QueryRowContext(ctx, "SELECT ("+songs+"?1), ("+songs+"?2), COALESCE((SELECT songs FROM "+string(et)+"_refiled WHERE prior_id = ?2 AND dest_id = ?1), 0)",
		dest, prior).Scan(&there, &left, &came)
	return there - came, left + came, err
}

// hasAttachmentsTx reports whether an album or a release group carries anything a re-key must
// not displace: mapped art, curation rows (locks included), or a user's play state. Those
// three are the user-visible attachments, and they are polymorphic with no foreign key,
// so nothing else moves them for us. What the pass found counts where found is set.
//
// Enrichment markers are deliberately not consulted. mergeEntityTx unions or refreshes
// them either way, and a marker alone is not worth keeping a row alive for.
func hasAttachmentsTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, found bool) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT
		  (SELECT COUNT(*) FROM art_map WHERE entity_type=?1 AND entity_id=?2)
		+ (SELECT COUNT(*) FROM entity_curation WHERE entity_type=?1 AND entity_id=?2 AND (found = 0 OR locked = 1 OR ?3))
		+ (SELECT COUNT(*) FROM entity_play_state WHERE entity_type=?1 AND entity_id=?2)`,
		string(et), id, found).Scan(&n)
	return n > 0, err
}
