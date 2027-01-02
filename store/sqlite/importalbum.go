package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// AlbumsLed returns the album each of asks would join, in the order asked, the zero one where it
// would start an album or none. It asks as the scan of a file landing there does (albumLedTx), in
// one read that writes nothing.
func (s *Store) AlbumsLed(ctx context.Context, asks []model.AlbumAsk) ([]model.StandingAlbum, error) {
	const op = "store.AlbumsLed"
	out := make([]model.StandingAlbum, len(asks))
	if len(asks) == 0 {
		return out, nil
	}
	tx, err := s.rdb().BeginTx(ctx, nil)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer func() { _ = tx.Rollback() }()
	// The songs of an album ask alike.
	type question struct {
		keys    chainKeys
		pid     model.PID
		release string
		named   bool
		flagged string // the credit of a file that the compilation flag says how to file
	}
	answered := map[question]model.StandingAlbum{}
	for i, a := range asks {
		q := question{pid: a.PID, named: a.Named}
		if q.pid == "" {
			if a.Given {
				q.release = normMBID(a.Track.MBReleaseID)
				a.Track.MBReleaseID = ""
			}
			place := trackPlace{path: a.Path}
			if filedByItsFlag(a.Track) {
				q.flagged = a.Track.Artist
			}
			as, err := ownCompilationTx(ctx, tx, 0, a.Track, place)
			if err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			as.file(&a.Track)
			if q.keys, err = albumChainKeys(ctx, tx, a.Track, place); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		st, ok := answered[q]
		if !ok {
			if st, err = albumLedToTx(ctx, tx, q.keys, q.pid, q.release, q.named); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if st.PID == "" && q.flagged != "" {
				if st, err = bestOfBesideTx(ctx, tx, q.keys, q.flagged); err != nil {
					return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			answered[q] = st
		}
		if st.PID != "" && !st.InFolder && !st.Empty {
			if st.Folder, err = songFolderTx(ctx, tx, st.PID, a.Path); err != nil {
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		out[i] = st
	}
	return out, nil
}

// bestOfBesideTx is one artist's flagged best-of of the title and folder of keys that has a song, for a
// flagged song with credit. One the artist made with others joins it, and one by somebody else makes a
// compilation of it (settleCompilationsTx), which it then answers as.
func bestOfBesideTx(ctx context.Context, tx *sql.Tx, keys chainKeys, credit string) (model.StandingAlbum, error) {
	var st model.StandingAlbum
	place := keyPlace(keys.album)
	if place == "" {
		return st, nil
	}
	albums, err := queryInt64sTx(ctx, tx, judgedAlbumsQ, place)
	if err != nil || len(albums) == 0 {
		return st, err
	}
	var album, artist int64
	err = tx.QueryRowContext(ctx, "SELECT t.album_id, COALESCE(t.album_artist_id, 0) "+judgedTracks+" AND t.own_compilation = 1 ORDER BY t.album_id, t.item_id LIMIT 1",
		idArray(albums)).Scan(&album, &artist)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if st, err = standingAlbumTx(ctx, tx, album); err != nil {
		return st, err
	}
	st.InFolder = true
	if theirs, err := artistKeysTx(ctx, tx, artist); err != nil || identity.CreditBegins(credit, theirs) {
		return st, err
	}
	various, err := artistOfNameTx(ctx, tx, identity.VariousArtists)
	if err != nil {
		return st, err
	}
	st.AlbumArtists = nil
	return st, tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT name FROM artist WHERE id = ?), ?)", various, identity.VariousArtists).Scan(&st.AlbumArtist)
}

// songFolderTx is the album folder most of an album's songs lie in, in the library that holds
// path, its own songs before those somebody put on it, and "" where it has none there.
func songFolderTx(ctx context.Context, tx *sql.Tx, album model.PID, path []byte) (string, error) {
	lib, root, err := libraryOfTx(ctx, tx, string(path))
	if err != nil || lib == 0 {
		return "", err
	}
	count, best := map[string]int{}, ""
	err = queryEach(ctx, tx, `SELECT f.path FROM album al JOIN track t ON t.album_id = al.id `+votingMembers+` AND pi.state = 'present'
		JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id
		WHERE al.pid = ? AND f.library_id = ? ORDER BY t.item_id`, []any{string(album), lib}, func(scan func(...any) error) error {
		var p []byte
		if err := scan(&p); err != nil {
			return err
		}
		dir := identity.AlbumFolder(root, string(p))
		if count[dir]++; count[dir] > count[best] {
			best = dir
		}
		return nil
	})
	return best, err
}

// albumLedToTx is the album pid names, else the one of the release a host gave, else the one keys
// lead a song to, or with named an edit giving it the names keys are made of
// (identifiedAlbumNamedTx). Names lead no song of a given release to an album that holds another.
func albumLedToTx(ctx context.Context, tx *sql.Tx, keys chainKeys, pid model.PID, release string, named bool) (model.StandingAlbum, error) {
	var none model.StandingAlbum
	if pid != "" {
		var id int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM album WHERE pid = ?", string(pid)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return none, nil
		}
		if err != nil {
			return none, err
		}
		return standingAlbumTx(ctx, tx, id)
	}
	if release != "" {
		led, _, err := albumLedTx(ctx, tx, quietLog, chainKeys{album: mbidKeyPrefix + release}, 0, onKey|onFold|onID)
		if err != nil {
			return none, err
		}
		if led.id != 0 {
			return standingAlbumTx(ctx, tx, led.id)
		}
	}
	if keys.group == "" || keys.album == "" {
		return none, nil
	}
	led, _, err := albumLedTx(ctx, tx, quietLog, keys, 0, onGroup|onKey|onFold|onSpelling|onID)
	if err == nil && led.id == 0 && named && release == "" {
		var al *rekeyAlbum
		if al, err = identifiedAlbumNamedTx(ctx, tx, keys.album); al != nil {
			led.id = al.id
		}
	}
	if err != nil || led.id == 0 {
		return none, err
	}
	if release != "" {
		var other bool
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(mbid, '') <> '' OR match_key LIKE 'mbid:%' FROM album WHERE id = ?", led.id).Scan(&other); err != nil || other {
			return none, err
		}
	}
	st, err := standingAlbumTx(ctx, tx, led.id)
	st.InFolder = !st.Empty && albumKeyFolder(keys.album) != ""
	return st, err
}

// standingAlbumTx reads an album as organize lays its files out: whom it is filed under is the
// album artist most of its songs state, or the first where they list several, else its group's
// artist, under the name the catalog keeps, and it is a compilation where more than half of them
// are flagged. One whose every song is deleted has no files and is empty.
func standingAlbumTx(ctx context.Context, tx *sql.Tx, id int64) (model.StandingAlbum, error) {
	var st model.StandingAlbum
	var filed string
	var credited int64
	if err := tx.QueryRowContext(ctx, `SELECT al.pid, NOT EXISTS(SELECT 1 FROM track t `+liveMembers+` WHERE t.album_id = al.id),
			al.title, COALESCE(al.year, 0), al.album_artist, COALESCE(al.credit_item_id, 0), COALESCE(a.name, '') FROM album al
		LEFT JOIN release_group rg ON rg.id = al.release_group_id LEFT JOIN artist a ON a.id = rg.primary_artist_id
		WHERE al.id = ?`, id).Scan(&st.PID, &st.Empty, &st.Title, &st.Year, &st.AlbumArtist, &credited, &filed); err != nil {
		return st, err
	}
	if st.Empty {
		return model.StandingAlbum{PID: st.PID, Empty: true}, nil
	}
	if st.AlbumArtist != "" && credited != 0 {
		listed, err := statedList(ctx, tx, credited, model.RoleAlbumArtist, st.AlbumArtist, identity.SplitPerformerCredit)
		if err != nil {
			return st, err
		}
		if len(listed) > 1 {
			st.AlbumArtists, st.AlbumArtist = listed, listed[0]
		}
	}
	if st.AlbumArtist == "" {
		st.AlbumArtist = filed
	} else if err := tx.QueryRowContext(ctx, "SELECT name FROM artist WHERE match_key = ?", identity.NameKey(st.AlbumArtist)).Scan(&st.AlbumArtist); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	return st, tx.QueryRowContext(ctx, "SELECT 2 * SUM(t.compilation) > COUNT(*) FROM track t "+votingMembers+" WHERE t.album_id = ?", id).Scan(&st.Compilation)
}

// CheckAlbumLibrary refuses an album that does not exist, and one whose songs are all in another
// library than the one given, as an edit putting a track on it does (targetAlbumTx).
func (s *Store) CheckAlbumLibrary(ctx context.Context, album model.PID, libraryID int64) error {
	const op = "store.CheckAlbumLibrary"
	var songs, here int
	err := s.rdb().QueryRowContext(ctx, `WITH its(lib) AS (
			SELECT f.library_id FROM album al JOIN track t ON t.album_id = al.id JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary'
				JOIN file f ON f.id = jf.file_id WHERE al.pid = ?1
			UNION SELECT tr.library_id FROM album al JOIN track t ON t.album_id = al.id JOIN playable_item pi ON pi.id = t.item_id
				JOIN trash_item ti ON ti.item_pid = pi.pid JOIN trash tr ON tr.id = ti.trash_id AND tr.restored_at IS NULL AND tr.library_id IS NOT NULL
				WHERE al.pid = ?1)
		SELECT (SELECT COUNT(*) FROM its), (SELECT COUNT(*) FROM its WHERE lib = ?2) FROM album WHERE pid = ?1`, string(album), libraryID).Scan(&songs, &here)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return waxerr.New(waxerr.CodeNotFound, op, "no such album: "+string(album))
	case err != nil:
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	case songs > 0 && here == 0:
		return waxerr.New(waxerr.CodeInvalid, op, "album "+string(album)+" is in another library than the import goes to").WithReason(model.ReasonAlbumOtherLibrary)
	}
	return nil
}
