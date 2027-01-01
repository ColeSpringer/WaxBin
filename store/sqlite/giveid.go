package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// GiveArtistID gives an artist a MusicBrainz id somebody matched, as the pass would on finding it
// (giveArtistIDTx).
func (s *Store) GiveArtistID(ctx context.Context, artistPID model.PID, mbid string) (model.ArtistIDReport, error) {
	const op = "store.GiveArtistID"
	var rep model.ArtistIDReport
	id, err := givenID(mbid, op)
	if err != nil {
		return rep, err
	}
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		artist, err := entityIDByPID(ctx, tx, "artist", artistPID, op)
		if err != nil {
			return err
		}
		rep, err = giveArtistIDTx(ctx, tx, artist, id)
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
	return rep, err
}

func givenID(mbid, op string) (string, error) {
	id := normMBID(mbid)
	if id == "" || !model.IsMBID(id) {
		return "", waxerr.New(waxerr.CodeInvalid, op, "invalid artist MusicBrainz id: "+strconv.Quote(strings.TrimSpace(mbid)))
	}
	return id, nil
}

// giveArtistIDTx lands an id on an artist as the enrichment pass lands one it found: the lookup stays
// due, for the names and the picture the id brings, no file owes it, and an artist who has one that was
// found gets this in its place. One an edit gave, a locked field, and one the artist's files state are
// left. Another artist can hold the id too, which the duplicates audit then lists.
func giveArtistIDTx(ctx context.Context, tx *sql.Tx, artistID int64, mbid string) (model.ArtistIDReport, error) {
	var rep model.ArtistIDReport
	var row, locked, found bool
	var value string
	err := tx.QueryRowContext(ctx, `SELECT lower(COALESCE(a.mbid, '')), ec.field IS NOT NULL, COALESCE(ec.locked, 0), COALESCE(ec.found, 0), lower(COALESCE(ec.value, ''))
		FROM artist a LEFT JOIN entity_curation ec ON ec.entity_type = 'artist' AND ec.entity_id = a.id AND ec.field = 'mbid' WHERE a.id = ?`, artistID).
		Scan(&rep.MBID, &row, &locked, &found, &value)
	if err != nil || rep.MBID == mbid {
		return rep, err
	}
	switch {
	case locked:
		rep.Kept = model.ArtistIDLocked
	case rep.MBID == "" || row && found && value == rep.MBID:
	case row && value == rep.MBID:
		rep.Kept = model.ArtistIDEdited
	default:
		rep.Kept = model.ArtistIDInFiles
	}
	if rep.Kept != "" {
		return rep, nil
	}
	gone := rep.MBID
	if _, err := tx.ExecContext(ctx, "UPDATE artist SET mbid = ? WHERE id = ?", mbid, artistID); err != nil {
		return rep, err
	}
	if err := foundTx(ctx, tx, model.MergeArtist, artistID, "mbid", mbid, enrichProviderMusicBrainz); err != nil {
		return rep, err
	}
	rep.MBID, rep.Landed = mbid, true
	if gone != "" {
		err = artistIDMovedTx(ctx, tx, artistID)
	} else if err = artistMBIDLandedTx(ctx, tx, artistID); err == nil {
		err = clearEntityMarkerTx(ctx, tx, model.EnrichArtistType, artistID)
	}
	if err == nil && gone != "" {
		err = oweArtistIDTx(ctx, tx, artistID, gone, model.Attribution{Source: model.SourceEnrichment, Provider: enrichProviderMusicBrainz})
	}
	if err == nil {
		err = artistIDSettledTx(ctx, tx, artistID)
	}
	if err != nil {
		return rep, err
	}
	return rep, entityMovedTx(ctx, tx, "artist", artistID)
}

// checkArtistIDs normalizes the ids an edit gives artists by name.
func checkArtistIDs(ids map[string]string, op string) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(ids))
	for name, mbid := range ids {
		id, err := givenID(mbid, op)
		if err != nil {
			return nil, err
		}
		out[name] = id
	}
	return out, nil
}

// landArtistIDsTx gives the artists each entry's item credits by now, as its artist, its album artist or
// a book's author, the ids the entry has for their names (giveArtistIDTx), and returns those who kept what
// they had. The first id a batch gives an artist is the one that lands: two artists of one name are one here.
// An id that a person's edit or a lock stands against is not kept for the item's files.
func landArtistIDsTx(ctx context.Context, tx *sql.Tx, entries []editEntry, op string) ([]model.KeptArtistID, error) {
	given := map[int64]model.ArtistIDReport{}
	var out []model.KeptArtistID
	for _, e := range entries {
		for _, name := range slices.Sorted(maps.Keys(e.artistIDs)) {
			id := e.artistIDs[name]
			var artist int64
			kept := model.KeptArtistID{Name: name, Given: id}
			err := tx.QueryRowContext(ctx, `SELECT a.id, a.pid FROM item_contributor ic JOIN artist a ON a.id = ic.artist_id WHERE ic.item_id = ?2
				AND ic.role IN ('artist', 'album_artist', 'author') AND ic.artist_id = `+artistByKeySQL+` LIMIT 1`, identity.NameKey(name), e.itemID).Scan(&artist, &kept.ArtistPID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, waxerr.New(waxerr.CodeInvalid, op, "the edit gives an id for "+strconv.Quote(name)+", whom item "+string(e.pid)+" does not credit as an artist, an album artist or an author")
			}
			if err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			rep, met := given[artist]
			if !met {
				if rep, err = giveArtistIDTx(ctx, tx, artist, id); err != nil {
					return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				given[artist] = rep
			}
			if kept.MBID, kept.Kept = rep.MBID, rep.Kept; rep.MBID != id {
				if kept.Kept == "" {
					kept.Kept = model.ArtistIDGiven
				}
				if !slices.ContainsFunc(out, func(k model.KeptArtistID) bool { return k.ArtistPID == kept.ArtistPID && k.Given == id }) {
					out = append(out, kept)
				}
			}
			if kept.Kept == model.ArtistIDLocked || kept.Kept == model.ArtistIDEdited {
				continue
			}
			if err := rememberIDTx(ctx, tx, e.itemID, artist, id); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
	}
	return out, nil
}

// rememberIDTx keeps an id an edit gave an artist of an item for the files of that item, which a write of
// the credit takes it from whenever it comes: one that fails now can be paid later. It is kept as what a
// write took off a file is (file_credit_taken), and goes once the file lists it.
func rememberIDTx(ctx context.Context, tx *sql.Tx, itemID, artistID int64, mbid string) error {
	files, err := owableItemFilesTx(ctx, tx, itemID)
	if err != nil || len(files) == 0 {
		return err
	}
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM artist WHERE id = ?", artistID).Scan(&name); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO file_credit_taken(file_id, field, names, ids, each)
		SELECT f.id, ic.field, ?, ?, '[]' FROM (SELECT DISTINCT CASE role WHEN 'author' THEN 'album_artist' ELSE role END AS field FROM item_contributor
			WHERE item_id = ? AND artist_id = ? AND role IN ('artist', 'album_artist', 'author')) ic JOIN file f ON f.id IN `+inArray+`
		WHERE instr(char(10) || CASE ic.field WHEN 'artist' THEN f.artist_mbids ELSE f.album_artist_mbids END || char(10), char(10) || ? || char(10)) = 0`,
		jsonOf([]string{name}), jsonOf([]string{mbid}), itemID, artistID, idArray(files), mbid)
	return err
}
