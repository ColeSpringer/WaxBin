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
// priorPath and fileID are what the album re-key reconciliation corroborates a folder
// move with: the path this scan relinked the file from, empty when it was found where it
// already was, and the file's id for the organize journal. An edit path has neither, and
// passes "" and 0.
func resolveAndLinkEntities(ctx context.Context, tx *sql.Tx, log logger, itemID int64, tr model.Track, filePath []byte, priorPath string, fileID int64, affected *affectedRollups) error {
	artistID, err := resolveTrackArtists(ctx, tx, itemID, tr, affected)
	if err != nil {
		return err
	}
	anchor, rgKey, albumKey, err := albumChainKeys(ctx, tx, tr, filePath)
	if err != nil {
		return err
	}
	// The ids follow the same fallback the anchor made in albumChainKeys.
	albumArtistIDs := tr.MBAlbumArtistIDs
	if strings.TrimSpace(tr.AlbumArtist) == "" {
		albumArtistIDs = tr.MBArtistIDs
	}
	// Files routinely tag MUSICBRAINZ_ARTISTID and omit the album-artist one. When the
	// two credits are the same string they name the same artists, so the track's ids
	// apply, and without them a joint credit would split here after collapsing above.
	// Only when the track stated no list of its own: there tr.Artist is not the whole
	// credit, and lending the ids would stamp an artist the arity rule just refused.
	if len(albumArtistIDs) == 0 && len(tr.Artists) == 0 &&
		identity.MatchKey(anchor) == identity.MatchKey(tr.Artist) {
		albumArtistIDs = tr.MBArtistIDs
	}
	// The PRIMARY of the credit, not an entity named for the whole string, so
	// "Jay-Z & Alicia Keys" resolves to Jay-Z and takes his id. Only the entity
	// changes: resolveAlbumChain still keys on the raw string, so every release
	// group and album keeps the match_key it already has.
	var albumArtistID int64
	if names, ids := creditNames(anchor, nil, albumArtistIDs); len(names) > 0 {
		albumArtistID, err = resolveArtist(ctx, tx, names[0], ids[0], affected)
		if err != nil {
			return err
		}
	}

	albumID, err := resolveAlbumChain(ctx, tx, log, tr, rgKey, albumKey, albumArtistID, affected)
	if err != nil {
		return err
	}

	// The album and artist the track sat on before this resolve, read while the FKs still
	// point at them. upsertTrack never writes either, so this is exactly what the last
	// resolve left, and a track row created moments ago reads NULL.
	var priorAlbumID, priorArtistID sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT album_id, artist_id FROM track WHERE item_id=?", itemID).Scan(&priorAlbumID, &priorArtistID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		"UPDATE track SET artist_id=?, album_artist_id=?, album_id=? WHERE item_id=?",
		nullInt64(artistID), nullInt64(albumArtistID), nullInt64(albumID), itemID); err != nil {
		return err
	}
	// A folder move re-keys the album, so carry the drained row's identity and
	// attachments onto the new one rather than leaving it to ghost (scanreconcile.go).
	// The merge it may perform repoints this track's FK, so nothing below may hold on
	// to albumID beyond telling that the resolve kept the prior album.
	if err := reconcileAlbumRekeyTx(ctx, tx, priorAlbumID.Int64, albumID, priorPath, fileID, affected); err != nil {
		return err
	}
	if err := dropLeftEntityOwedTx(ctx, tx, itemID, "album", priorAlbumID, albumID); err != nil {
		return err
	}
	if err := dropLeftEntityOwedTx(ctx, tx, itemID, "artist", priorArtistID, artistID); err != nil {
		return err
	}
	// A read says which ids the file carries; a move without one owes them outright.
	if fileID != 0 {
		if err := idsFollowTrackTx(ctx, tx, itemID, fileID, &tr, bothIDs); err != nil {
			return err
		}
	} else if err := idsFollowMoveTx(ctx, tx, itemID, priorAlbumID); err != nil {
		return err
	}

	if err := syncItemGenres(ctx, tx, itemID, tr.Genres, tr.Genre); err != nil {
		return err
	}
	return syncSearchFTS(ctx, tx, itemID, tr)
}

// dropLeftEntityOwedTx drops the owed rows about an album's or a primary artist's own
// values ("album.label", "artist.sort") from an item's files once the item sits on another
// one and the one it left still stands: those files owe it nothing more. An entity merged
// into the new one is the same identity carried over, so its rows stay, and so do the
// release ids, which are what still ties a file to the album it left. resolved is the id
// the resolve linked, so an item it left where it was costs nothing to check; a re-key
// reconcile can still repoint the album after it, which the probe reads.
func dropLeftEntityOwedTx(ctx context.Context, tx *sql.Tx, itemID int64, entity string, prior sql.NullInt64, resolved int64) error {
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
		AND substr(tag_key, 1, ?) = ? AND tag_key NOT IN (?, ?)`,
		itemID, string(model.OriginEdit), string(model.DiagTagWriteOwed), len(entity)+1, entity+".",
		model.OwedAlbumMBID, model.OwedReleaseGroupMBID)
	return err
}

// idsFollowTrackTx keeps an item's files owing the ids of the album and release group
// its track sits under, which a catalog rebuilt from the files keys them by: a user's
// (model.OwedAlbumMBID, model.OwedReleaseGroupMBID), owed as the edit owed the members
// it found, and one enrichment matched, whose stamp drops back so the write-back writes
// it again (enrichedIDsOwed). fileID and tr are a file a scan read and what its tags say,
// and only an id they lack is owed. A file stating an id enrichment set, as one retagged by
// hand does, is stamped as a write of it would stamp it, which is how a clear knows the
// file names it (idsNamedTx). fileID 0 is a move made without a read, an edit or a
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
// alias, holds. A merge can leave a loser's row naming another id on a survivor whose
// id came from its files, and that row says nothing of the survivor's id.
func userIDSetOn(typ, alias string) string {
	return `EXISTS (SELECT 1 FROM entity_curation ec WHERE ec.entity_type = '` + typ + `' AND ec.entity_id = ` + alias +
		`.id AND ec.field = 'mbid' AND ec.source = 'user' AND ec.value = ` + alias + `.mbid COLLATE NOCASE)`
}

// creditNames turns one credit into its artists paired positionally with the ids the
// file listed, as equal-length slices. A stated list is verbatim; otherwise the credit
// is split, and a split of several names against exactly one id is the file overruling
// the guess ("Earth, Wind & Fire"), so it collapses back to the artist it names.
func creditNames(raw string, stated, ids []string) ([]string, []string) {
	if len(stated) > 0 {
		return stated, model.CreditMBIDs(stated, ids)
	}
	names := identity.SplitPerformerCredit(raw)
	if len(names) > 1 && len(ids) == 1 && strings.TrimSpace(ids[0]) != "" {
		return []string{strings.TrimSpace(raw)}, []string{strings.TrimSpace(ids[0])}
	}
	return names, model.CreditMBIDs(names, ids)
}

// resolveTrackArtists resolves a track's performing credit into one artist entity per
// name and rewrites its RoleArtist contributor rows, returning the primary artist's
// id for track.artist_id.
//
// It replaces ONLY the artist role, never the whole contributor set, diverging from
// resolveContributors on the book path: a track's other music credits have no
// denormalized column and no scan-side input, so a wholesale delete would destroy a
// curated producer list on the next content change. Within the role it rewrites
// unconditionally rather than diffing, matching syncItemGenres, since a compare would
// have to run against resolved ids and so would do the resolve anyway.
//
// The returned id is the PRIMARY artist, which is what book.author_id already means.
// Not a combined entity, because that entity is the bug this closes. Not NULL, which
// would drop the track out of the artist facet, artist_rollup, and every drilldown
// that reads artist_id.
func resolveTrackArtists(ctx context.Context, tx *sql.Tx, itemID int64, tr model.Track, affected *affectedRollups) (int64, error) {
	names, ids := creditNames(tr.Artist, tr.Artists, tr.MBArtistIDs)

	prior, err := contributorArtistIDsForRole(ctx, tx, itemID, model.RoleArtist)
	if err != nil {
		return 0, err
	}
	for _, aid := range prior {
		affected.artists[aid] = true
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM item_contributor WHERE item_id=? AND role=?", itemID, string(model.RoleArtist)); err != nil {
		return 0, err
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
		seen[aid] = true
		affected.artists[aid] = true
		if primary == 0 {
			primary = aid
		}
		// position is the credited order with no gaps for names that dropped out.
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO item_contributor(item_id, artist_id, role, position) VALUES (?,?,?,?)",
			itemID, aid, string(model.RoleArtist), pos); err != nil {
			return 0, err
		}
		pos++
	}
	return primary, nil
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
func albumChainKeys(ctx context.Context, tx *sql.Tx, tr model.Track, filePath []byte) (anchor, rgKey, albumKey string, err error) {
	// The album-artist anchors the release group; fall back to the track artist
	// when a track carries no explicit album-artist (the common single-artist case).
	anchor = tr.AlbumArtist
	if strings.TrimSpace(anchor) == "" {
		// The FIRST stated artist, not the joined display. This string reaches
		// ReleaseGroupKey below, and a file that repeated its ARTIST frame used to
		// anchor its album on that first value, so joining here would re-key every
		// heuristically-grouped album in such a library on the next scan.
		anchor = tr.Artist
		if len(tr.Artists) > 0 {
			anchor = tr.Artists[0]
		}
	}
	artistMatchKey := identity.MatchKey(anchor)
	if artistMatchKey == "" && tr.MBReleaseGroupID == "" {
		// No artist and no MBID (fully untagged): do not group. A title-only
		// release group would collide unrelated untagged albums (e.g. two
		// different "Greatest Hits"), so the track stays ungrouped until an
		// artist or MBID is known.
		return anchor, "", "", nil
	}
	rgKey = identity.ReleaseGroupKey(tr.MBReleaseGroupID, artistMatchKey, tr.Album)
	if rgKey == "" {
		return anchor, "", "", nil // non-album single: not grouped
	}
	// Key the album by release group and folder, not year or disc total. The tracks of
	// one release are often tagged inconsistently on both, and keying on either would
	// split one edition into separate album rows. The folder disambiguates editions kept
	// in folders of their own, a disc subfolder counting as its album's; two same-titled
	// records sharing a folder are one album, which audit reports by their repeated track
	// numbers. The album's year is kept from its members (refreshAlbumYearsTx) and
	// disc_total is recorded for display. A MusicBrainz release id keys the album
	// directly when present.
	folder, err := albumFolderTx(ctx, tx, filePath)
	if err != nil {
		return "", "", "", err
	}
	// A group key that is a MusicBrainz id names the row holding that id, which may be
	// keyed by its title when the id came from enrichment or an edit. The album keys on
	// that row's key, so a file naming the group's id and no release id lands on the album
	// its untagged siblings sit on rather than on one of its own.
	base := rgKey
	if strings.TrimSpace(tr.MBReleaseID) == "" && strings.HasPrefix(rgKey, mbidKeyPrefix) {
		id, _, err := findReleaseGroupTx(ctx, tx, quietLog, rgKey)
		if err != nil {
			return "", "", "", err
		}
		if id != 0 {
			if err := tx.QueryRowContext(ctx, "SELECT match_key FROM release_group WHERE id = ?", id).Scan(&base); err != nil {
				return "", "", "", err
			}
		}
	}
	albumKey = identity.AlbumKey(tr.MBReleaseID, base, 0, folder)
	return anchor, rgKey, albumKey, nil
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
	root, err := libraryRootOfTx(ctx, tx, p)
	if err != nil {
		return "", err
	}
	return identity.AlbumFolder(root, p), nil
}

// libraryRootOfTx returns the root of the registered library that holds path, or "" when
// none does. A library is a handful of rows, so the roots are read and compared in Go,
// which also serves a path no file row carries (a journal's, or the one a file moved from).
func libraryRootOfTx(ctx context.Context, tx *sql.Tx, path string) (string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT root FROM library")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var best string
	for rows.Next() {
		var root []byte
		if err := rows.Scan(&root); err != nil {
			return "", err
		}
		if r := string(root); len(r) > len(best) && pathx.UnderRoot(r, path) {
			best = r
		}
	}
	return best, rows.Err()
}

// resolveAlbumChain resolves the release_group and album for a track from the keys
// albumChainKeys derived, returning the album id (0 when the track does not group).
// MusicBrainz ids, when present, key the group/release directly (MBID-first), so two
// heuristic guesses for one release unify on the same id.
//
// The keys carry the RAW anchor credit while albumArtistID is the entity its primary
// resolved to. Keeping them separate is what let the album-artist credit split
// without re-keying anything: only the name reaches ReleaseGroupKey.
func resolveAlbumChain(ctx context.Context, tx *sql.Tx, log logger, tr model.Track, rgKey, albumKey string, albumArtistID int64, affected *affectedRollups) (int64, error) {
	if rgKey == "" || albumKey == "" {
		return 0, nil
	}
	row, ok, err := albumRowTx(ctx, tx, "match_key = ?", albumKey)
	if err != nil {
		return 0, err
	}
	if !ok {
		// An album key a merge retired resolves to the album it folded into, under that
		// album's own group, so the group the folded key names is not minted beside it.
		folded, err := foldedEntityTx(ctx, tx, model.MergeAlbum, albumKey)
		if err != nil {
			return 0, err
		}
		if folded != 0 {
			if row, _, err = albumRowTx(ctx, tx, "id = ?", folded); err != nil {
				return 0, err
			}
			return row.id, row.fillTx(ctx, tx, tr)
		}
	}
	rgID, err := resolveReleaseGroup(ctx, tx, log, rgKey, tr.Album, albumArtistID, tr.MBReleaseGroupID, affected)
	if err != nil {
		return 0, err
	}
	if ok {
		return row.id, row.fillTx(ctx, tx, tr)
	}
	return newAlbumTx(ctx, tx, log, albumKey, rgID, tr, affected)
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
// short-circuit and never write an id. The track-artist path pairs ids to names
// positionally through model.CreditMBIDs, so each split artist takes its own; the
// album-artist path resolves one entity for the whole credit and so passes an id
// only when the file named exactly one.
//
// Nothing enforces uniqueness on artist.mbid, so this can leave two rows sharing
// one, exactly as ApplyArtistEnrichment can. That is what audit's duplicate_artist
// reports and what merge fixes.
func resolveArtist(ctx context.Context, tx *sql.Tx, name, mbid string, affected *affectedRollups) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, nil
	}
	mk := identity.MatchKey(name)
	if mk == "" {
		return 0, nil
	}
	mbid = normMBID(mbid)
	var id int64
	var pid, cur string
	err := tx.QueryRowContext(ctx,
		"SELECT id, pid, COALESCE(mbid,'') FROM artist WHERE match_key = ?", mk).Scan(&id, &pid, &cur)
	if errors.Is(err, sql.ErrNoRows) {
		// A spelling a merge retired resolves to the artist it folded into.
		folded, ferr := foldedEntityTx(ctx, tx, model.MergeArtist, mk)
		if ferr != nil {
			return 0, ferr
		}
		if folded != 0 {
			err = tx.QueryRowContext(ctx, "SELECT id, pid, COALESCE(mbid,'') FROM artist WHERE id = ?", folded).Scan(&id, &pid, &cur)
		}
	}
	if err == nil {
		// Free in both steady states, an artist that already has an id and the
		// untagged majority: the fill is reached at most once per artist per scan,
		// when a tag supplies an id the row lacks.
		if cur != "" || mbid == "" {
			return id, nil
		}
		wrote, err := fillEntityFieldTx(ctx, tx, model.MergeArtist, "artist", "mbid", id, mbid)
		if err != nil {
			return 0, err
		}
		// Only a real write emits a delta, so a no-op rescan stays change_log-silent.
		// A Picard retag is the most common way an id lands on an artist that already
		// took a name-keyed art no-match, so the marker is re-opened here too.
		if wrote {
			if err := artistMBIDLandedTx(ctx, tx, id); err != nil {
				return 0, err
			}
			return id, appendChange(ctx, tx, "artist", model.PID(pid), model.OpUpdate)
		}
		return id, nil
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

// resolveReleaseGroup finds-or-creates a release group by its identity key, adopting a
// row that already holds the key's MusicBrainz id when the key itself misses.
//
// An existing row adopts the newly resolved primary artist when it differs. It has to:
// before the album-artist credit split, a joint credit resolved to one entity named
// for the whole string, and leaving that pointer would keep the combined artist alive,
// holding the release-group count that belongs to the real primary. The guard makes
// the steady state a no-op, so only the transition writes.
//
// Last-writer-wins is deliberate for the one case where tracks can disagree, an
// MBID-keyed group whose members carry different ALBUMARTIST tags. Under a heuristic
// key they cannot disagree, since the album-artist name is part of the key.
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
	var curPrimary sql.NullInt64
	if id == 0 {
		err = sql.ErrNoRows
	} else {
		err = tx.QueryRowContext(ctx, "SELECT primary_artist_id FROM release_group WHERE id = ?", id).Scan(&curPrimary)
	}
	if err == nil {
		if primaryArtistID != 0 && curPrimary.Int64 != primaryArtistID {
			if _, err := tx.ExecContext(ctx,
				"UPDATE release_group SET primary_artist_id = ? WHERE id = ?", primaryArtistID, id); err != nil {
				return 0, err
			}
			// Both ends move a release_group_count, so both rollups need recomputing.
			if curPrimary.Valid {
				affected.artists[curPrimary.Int64] = true
			}
			affected.artists[primaryArtistID] = true
			// The group's artist is readable state (entity info serves it, and browse
			// keys on it), so a delta-sync consumer needs to be told it moved. Only the
			// transition reaches here, so a settled catalog stays change_log-silent.
			var pid string
			if err := tx.QueryRowContext(ctx,
				"SELECT pid FROM release_group WHERE id = ?", id).Scan(&pid); err != nil {
				return 0, err
			}
			if err := appendChange(ctx, tx, "release_group", model.PID(pid), model.OpUpdate); err != nil {
				return 0, err
			}
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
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

// newAlbumTx makes the specific release/edition an identity key that matched no row and no
// fold names (resolveAlbumChain), recording its disc total and MusicBrainz release id when
// known. As at the group rung, a key carrying a release id that matches nothing adopts the
// row already holding that id in its column rather than forking a second one.
//
// An existing row, found by its key, a fold or an adoption, takes any of
// barcode/label/catalog_number/media/country it still lacks from tags that now supply
// them (albumRow.fillTx): they are not part of identity.AlbumKey, so a late tag pass hits
// the row already there. The mbid is not filled because it is part of the key. A new row
// takes its first member's year, and from then on the year is its members'
// (refreshAlbumYearsTx, run for every album a resolve touches).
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
//
// media is first-scanned-file-wins, so a CD+DVD set whose CD track scanned first reads
// "CD". That is acceptable, not merely unfixed: the release matcher accepts a release
// when any of its mediums matches, so the true CD+DVD release and a CD-only sibling both
// survive and the tier refuses on the tie. It costs a decision, not a wrong one, among
// the editions MusicBrainz knows. Aggregating the album's distinct media would not help,
// since discriminating on the SET means requiring a release to cover every value, and
// narrowing is the shape the matcher rejects.
func newAlbumTx(ctx context.Context, tx *sql.Tx, log logger, key string, releaseGroupID int64, tr model.Track, affected *affectedRollups) (int64, error) {
	adopted, err := adoptEntityByMBIDTx(ctx, tx, log, "album", key)
	if err != nil {
		return 0, err
	}
	if adopted != 0 {
		row, _, err := albumRowTx(ctx, tx, "id = ?", adopted)
		if err != nil {
			return 0, err
		}
		return row.id, row.fillTx(ctx, tx, tr)
	}
	newPID := model.NewPID()
	r, err := tx.ExecContext(ctx,
		`INSERT INTO album(pid, release_group_id, title, sort_key, title_key, title_joined_key, year, disc_total, mbid,
			barcode, label, catalog_number, media, country, match_key) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		string(newPID), nullInt64(releaseGroupID), tr.Album, model.SortKey(tr.Album), model.SortKey(tr.Album),
		joinedKey(tr.Album), nullInt(tr.Year),
		nullInt(tr.DiscTotal), nullStr(normMBID(tr.MBReleaseID)),
		nullStr(strings.TrimSpace(tr.Barcode)), nullStr(strings.TrimSpace(tr.Label)),
		nullStr(strings.TrimSpace(tr.CatalogNumber)), nullStr(strings.TrimSpace(tr.Media)),
		nullStr(strings.TrimSpace(tr.Country)), key)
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

// albumRow is an album as the identifier fill reads it.
type albumRow struct {
	id                                    int64
	pid                                   model.PID
	barcode, label, catNo, media, country string
}

// albumRowTx reads the album where cond holds for arg, ok false when none does.
func albumRowTx(ctx context.Context, tx *sql.Tx, cond string, arg any) (albumRow, bool, error) {
	var r albumRow
	var pid string
	err := tx.QueryRowContext(ctx, `SELECT id, pid, COALESCE(barcode,''), COALESCE(label,''),
		COALESCE(catalog_number,''), COALESCE(media,''), COALESCE(country,'') FROM album WHERE `+cond, arg).
		Scan(&r.id, &pid, &r.barcode, &r.label, &r.catNo, &r.media, &r.country)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	r.pid = model.PID(pid)
	return r, err == nil, err
}

// fillTx fills the identifiers the album lacks from what the file states.
func (r albumRow) fillTx(ctx context.Context, tx *sql.Tx, tr model.Track) error {
	return fillAlbumIdentifiersTx(ctx, tx, r.id, r.pid, tr, r.barcode, r.label, r.catNo, r.media, r.country)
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
//   - At the album rung a forward re-key is a permanent fork. reconcileAlbumRekeyTx
//     refuses to carry it back (scanreconcile.go requires both keys to be heuristic,
//     since an mbid-keyed album carries no folder segment), so the album's untagged
//     members would compute the heuristic key, miss the now-mbid-keyed row, and mint a
//     fresh album that keeps accumulating them.
//   - At the group rung it churns forever. An untagged member computes rg:…, misses, and
//     inserts a new release group, while resolveAlbumChain still hits its album by that
//     album's unchanged al:rg:… key and a hit never repoints release_group_id. The new
//     group is born childless, orphan.go sweeps it, and the next scan mints it again.
//
// Nothing enforces uniqueness on either mbid column (see 03_entities.sql), so more than
// one row can answer. The lowest id wins for determinism and the extra hits are logged,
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
	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM "+table+" WHERE mbid = ? ORDER BY id LIMIT 2", mbid)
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
		log.Warn("scan: MBID held by more than one entity; adopting the lowest",
			"table", table, "mbid", mbid, "adopted", ids[0], "other", ids[1])
	}
	return ids[0], nil
}

// fillEntityFieldTx fills one empty entity column and reports whether it wrote. The
// lock keeps a curated value, including a deliberately empty one the WHERE clause
// alone would refill. table and column are caller constants, never caller text.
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
	n, err := r.RowsAffected()
	return n > 0, err
}

// fillAlbumIdentifiersTx tops up an existing album's release identifiers and the two
// descriptive edition columns, emitting one delta if anything landed. The cur values come
// from the lookup that found the album (albumRowTx), so the common no-op costs nothing extra.
//
// A column the release matcher can decide on also clears a stale no-match marker, since
// a retag that adds a barcode must re-queue an album the weak edition tier failed on and
// the marker has no per-pass granularity. Only an unmatched one is cleared, because a
// matched album already carries the id this would re-search for: re-queueing it could
// write nothing (every mbid writer fills only when empty) and would discard the record of
// which tier decided it. Undoing a match is a deliberate act, and clearing the album's
// mbid through the entity-edit surface is what does it.
func fillAlbumIdentifiersTx(ctx context.Context, tx *sql.Tx, id int64, pid model.PID,
	tr model.Track, curBarcode, curLabel, curCatNo, curMedia, curCountry string) error {
	var wrote, newEvidence bool
	for _, f := range []struct{ column, cur, val string }{
		{"barcode", curBarcode, tr.Barcode},
		{"label", curLabel, tr.Label},
		{"catalog_number", curCatNo, tr.CatalogNumber},
		{"media", curMedia, tr.Media},
		{"country", curCountry, tr.Country},
	} {
		if f.cur != "" {
			continue
		}
		w, err := fillEntityFieldTx(ctx, tx, model.MergeAlbum, "album", f.column, id,
			strings.TrimSpace(f.val))
		if err != nil {
			return err
		}
		wrote = wrote || w
		if w && slices.Contains(albumMatchEvidence, f.column) {
			newEvidence = true
		}
	}
	if newEvidence {
		if err := clearUnmatchedAlbumMarkerTx(ctx, tx, id); err != nil {
			return err
		}
		// A landed identifier is new evidence for the art rung too, which walks by
		// identifier and may have asked while the album carried none. Media and country
		// over-clear it, costing one re-ask, the same tolerance the curation sites take.
		if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtAlbum, id); err != nil {
			return err
		}
	}
	if !wrote {
		return nil
	}
	return appendChange(ctx, tx, "album", pid, model.OpUpdate)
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
// re-queues it. It is a no-op on a matched marker; see fillAlbumIdentifiersTx.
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
