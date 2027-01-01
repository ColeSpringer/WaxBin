package sqlite

import (
	"context"
	"database/sql"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// An artist's sort goes in the files of the tracks that credit the artist alone, in ARTISTSORT for an
// artist credit and ALBUMARTISTSORT for an album artist's: a tag beside a joint credit spells everybody
// in it. A track whose spelling somebody locked keeps that one.

// spellsArtist and spellsAlbumArtist are true of a track t whose ARTISTSORT or ALBUMARTISTSORT is the
// artist e's to give.
const (
	spellingHeld = `EXISTS (SELECT 1 FROM field_provenance sl WHERE sl.item_id = t.item_id AND sl.locked = 1 AND sl.field = `

	spellsArtist      = `(` + soleArtist + ` AND NOT ` + spellingHeld + `'artist_sort'))`
	spellsAlbumArtist = `(` + soleAlbumArtist + ` AND NOT ` + spellingHeld + `'album_artist_sort'))`

	// spelledTracks is the tracks t that the artist ?1, as e, spells in either.
	spelledTracks = `artist e JOIN track t ON t.item_id IN (SELECT item_id FROM track WHERE artist_id = ?1 UNION SELECT item_id FROM track WHERE album_artist_id = ?1)
		AND (` + spellsArtist + ` OR ` + spellsAlbumArtist + `)`
)

// SpelledCredits says of each of items whether an artist's sort goes in its ARTISTSORT and in its
// ALBUMARTISTSORT, by the field each tag is of ("artist_sort", "album_artist_sort").
func (s *Store) SpelledCredits(ctx context.Context, artistPID model.PID, items []model.PID) (map[model.PID][]string, error) {
	const op = "store.SpelledCredits"
	out := make(map[model.PID][]string, len(items))
	err := chunkSlice(uniquePIDs(items), idBatchSize, func(chunk []model.PID) error {
		return queryEach(ctx, s.rdb(), `SELECT pi.pid, `+spellsArtist+`, `+spellsAlbumArtist+` FROM artist e JOIN playable_item pi JOIN track t ON t.item_id = pi.id
			WHERE e.pid = ? AND pi.pid IN `+inArray, []any{string(artistPID), pidArray(chunk)}, func(scan func(...any) error) error {
			var pid model.PID
			var artist, albumArtist bool
			if err := scan(&pid, &artist, &albumArtist); err != nil {
				return err
			}
			if artist {
				out[pid] = append(out[pid], "artist_sort")
			}
			if albumArtist {
				out[pid] = append(out[pid], "album_artist_sort")
			}
			return nil
		})
	})
	return out, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// FollowArtistSortWrite gives each track whose primary file is among files the sort spelling a
// write-back just put there for an artist, as the next scan of them would read it: the artist's and the
// album artist's, where the credit names the artist alone. A file that also carries a credit of another
// artist goes on owing that one's sort.
func (s *Store) FollowArtistSortWrite(ctx context.Context, artistPID model.PID, files []model.PID, spelling string) error {
	const op = "store.FollowArtistSortWrite"
	if len(files) == 0 {
		return nil
	}
	return waxerr.Wrap(waxerr.CodeIO, op, s.writeTx(ctx, func(tx *sql.Tx) error {
		err := chunkSlice(uniquePIDs(files), idBatchSize, func(chunk []model.PID) error {
			items, err := queryInt64sTx(ctx, tx, `SELECT DISTINCT jf.item_id FROM file f JOIN item_file jf ON jf.file_id = f.id AND jf.role = 'primary'
				JOIN track t ON t.item_id = jf.item_id WHERE f.pid IN `+inArray, pidArray(chunk))
			if err != nil {
				return err
			}
			moved := map[int64]bool{}
			for _, c := range []struct{ col, spells string }{{"artist_sort", spellsArtist}, {"album_artist_sort", spellsAlbumArtist}} {
				ids, err := queryInt64sTx(ctx, tx, `SELECT t.item_id FROM artist e JOIN track t WHERE e.pid = ? AND t.item_id IN `+inArray+` AND t.`+c.col+` <> ? AND `+c.spells,
					string(artistPID), idArray(items), spelling)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE track SET "+c.col+" = ? WHERE item_id IN "+inArray, spelling, idArray(ids)); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "DELETE FROM field_provenance WHERE field = ? AND item_id IN "+inArray, c.col, idArray(ids)); err != nil {
					return err
				}
				for _, id := range ids {
					moved[id] = true
				}
			}
			for _, id := range items {
				if moved[id] {
					if err := refreshSortSpellingKeysTx(ctx, tx, id, string(model.KindTrack)); err != nil {
						return err
					}
					if err := appendItemUpdateTx(ctx, tx, id); err != nil {
						return err
					}
				}
				if err := oweOtherSortsTx(ctx, tx, id); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		// The artist's own spelling derives from what the tracks now state.
		ids, err := queryInt64sTx(ctx, tx, "SELECT id FROM artist WHERE pid = ?", string(artistPID))
		if err != nil {
			return err
		}
		_, _, err = settleSpellingsTx(ctx, tx, artistSpelling, ids)
		return err
	}))
}

// settleArtistSortOwedTx drops the sort a track's files owe of an artist once no credit of it is one
// artist's alone to spell who was given a sort, or its first file has that one. A copy's tags are its own,
// so it goes on owing one while the track has such a credit.
func settleArtistSortOwedTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	const key = string(model.MergeArtist) + ".sort"
	files, err := queryInt64sTx(ctx, tx, `SELECT d.file_id FROM item_file jf JOIN file_diagnostic d ON d.file_id = jf.file_id AND d.origin = 'edit' AND d.code = 'tag_write_owed' AND d.tag_key = ?
		WHERE jf.item_id = ?`, key, itemID)
	if err != nil || len(files) == 0 {
		return err
	}
	var spelled, lacks bool
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) > 0, COALESCE(MAX(t.artist_sort <> COALESCE(ec.value, '') AND `+spellsArtist+` OR t.album_artist_sort <> COALESCE(ec.value, '') AND `+spellsAlbumArtist+`), 0)
		FROM track t JOIN artist e ON e.id IN (t.artist_id, t.album_artist_id)
		JOIN entity_curation ec ON ec.entity_type = 'artist' AND ec.entity_id = e.id AND ec.field = 'sort' AND ec.source <> 'tag'
		WHERE t.item_id = ? AND (`+spellsArtist+` OR `+spellsAlbumArtist+`)`, itemID).Scan(&spelled, &lacks); err != nil || lacks {
		return err
	}
	where := "file_id IN " + inArray
	if spelled {
		where += " AND file_id IN (SELECT file_id FROM item_file WHERE role = 'primary')"
	}
	return deleteOwedTx(ctx, tx, where, idArray(files), []string{key})
}

// oweOtherSortsTx has the files of a track owe the sort somebody gave an artist it credits alone while
// it spells the artist another way. One key stands for both of its credits, so writing the sort of one
// artist settles what was owed of the other's too.
func oweOtherSortsTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	var by model.Attribution
	err := tx.QueryRowContext(ctx, `SELECT ec.source, COALESCE(ec.provider, '') FROM track t JOIN artist e ON e.id IN (t.artist_id, t.album_artist_id)
		JOIN entity_curation ec ON ec.entity_type = 'artist' AND ec.entity_id = e.id AND ec.field = 'sort' AND `+somebodyGave+` AND COALESCE(ec.value, '') <> ''
		WHERE t.item_id = ? AND (t.artist_sort <> ec.value AND `+spellsArtist+` OR t.album_artist_sort <> ec.value AND `+spellsAlbumArtist+`)
		ORDER BY ec.updated_at DESC LIMIT 1`, itemID).Scan(&by.Source, &by.Provider)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return noteOwedItemTx(ctx, tx, itemID, string(model.KindTrack), []string{string(model.MergeArtist) + ".sort"}, by)
}
