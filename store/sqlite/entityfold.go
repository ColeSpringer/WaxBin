package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// genreFoldKey is a genre's fold key: its facet, then its match key. A match key holds no
// colon (identity.MatchKey folds punctuation to spaces), so the two never run together.
func genreFoldKey(facet model.GenreFacet, matchKey string) string {
	return string(facet) + ":" + matchKey
}

// entityFoldKeyTx reads the key an entity's fold is stored under, from its row: the match
// key, and a genre's facet before it.
func entityFoldKeyTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64) (string, error) {
	if et == model.MergeGenre {
		var facet, mk string
		err := tx.QueryRowContext(ctx, "SELECT facet, match_key FROM genre WHERE id = ?", id).Scan(&facet, &mk)
		return genreFoldKey(model.GenreFacet(facet), mk), err
	}
	var key string
	err := tx.QueryRowContext(ctx, "SELECT match_key FROM "+string(et)+" WHERE id = ?", id).Scan(&key)
	return key, err
}

// foldedEntityTx returns the id of the entity key resolves to once no row holds it, or 0 for
// none: the one a fold of it names, else, for a release group or an album, the one its key
// names under other spellings of the artists it is anchored on (spelledKeys). The resolvers
// ask it before they mint a row.
func foldedEntityTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, key string) (int64, error) {
	if et == model.MergeAlbum {
		e, _, err := albumLedTx(ctx, tx, quietLog, chainKeys{album: key}, 0, onFold|onSpelling)
		return e.id, err
	}
	e, err := entityByFoldTx(ctx, tx, et, key, 0)
	if err == nil && e.id == 0 {
		e, err = entityBySpellingTx(ctx, tx, et, key, 0)
	}
	return e.id, err
}

// keyHolderTx returns the pid of the entity other than self that a key resolves to: the row
// holding it, or else what foldedEntityTx finds. It is empty when the key resolves to
// nothing but self. A rename or a re-key onto such a key merges into the holder, as a scan
// of that spelling would land there. It serves the types whose fold key is the match key,
// which is every type but genre.
//
// Only an entity rename that locks folds the key it leaves (renameFoldsTx); an unlocked one
// yields to its members' files the way every unlocked edit does, and an item or credit
// edit renaming an entity in place folds nothing.
func keyHolderTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, key string, self int64) (model.PID, error) {
	if et == model.MergeAlbum {
		e, _, err := albumLedTx(ctx, tx, quietLog, chainKeys{album: key}, self, onKey|onFold|onSpelling)
		return e.pid, err
	}
	e, err := entityByKeyTx(ctx, tx, et, key, self)
	if err == nil && e.id == 0 {
		e, err = entityByFoldTx(ctx, tx, et, key, self)
	}
	if err == nil && e.id == 0 {
		e, err = entityBySpellingTx(ctx, tx, et, key, self)
	}
	return e.pid, err
}

// ledHow says what led to an album (albumLedTx).
type ledHow int

const (
	ledNone     ledHow = iota
	ledKey             // its row holds the key
	ledSpelling        // its row or a fold of it holds the key under another spelling of the artists in it
	ledFold            // a fold of the key
	ledGroup           // the release group a file names, in the file's folder
	ledID              // its row holds the release id that is the key
)

// ledRungs is the ways of finding an album a caller asks for.
type ledRungs uint8

const (
	onGroup ledRungs = 1 << iota
	onKey
	onFold
	onSpelling
	onID
)

// albumLedTx finds the album other than self that a track's keys lead to, and how: by the first
// that finds one of the album of the release group its file names (albumOfGroupTx), the row
// holding the album key, a fold of it, the key under other spellings of its artists, and for a
// key that is a release id the row holding that. Everything that asks which album a song belongs
// to asks here, with the rungs that count for it, so that they are tried in one order.
func albumLedTx(ctx context.Context, tx *sql.Tx, log logger, k chainKeys, self int64, rungs ledRungs) (entityRow, ledHow, error) {
	if rungs&onGroup != 0 {
		if e, how, err := albumOfGroupTx(ctx, tx, k, self); err != nil || e.id != 0 {
			return e, how, err
		}
	}
	for _, rung := range []struct {
		on   ledRungs
		how  ledHow
		find func() (entityRow, error)
	}{
		{onKey, ledKey, func() (entityRow, error) { return entityByKeyTx(ctx, tx, model.MergeAlbum, k.album, self) }},
		{onFold, ledFold, func() (entityRow, error) { return entityByFoldTx(ctx, tx, model.MergeAlbum, k.album, self) }},
		{onSpelling, ledSpelling, func() (entityRow, error) { return entityBySpellingTx(ctx, tx, model.MergeAlbum, k.album, self) }},
		{onID, ledID, func() (entityRow, error) {
			id, err := adoptEntityByMBIDTx(ctx, tx, log, "album", k.album)
			return entityRow{id: id}, err
		}},
	} {
		if rungs&rung.on == 0 {
			continue
		}
		if e, err := rung.find(); err != nil || e.id != 0 {
			return e, rung.how, err
		}
	}
	return entityRow{}, ledNone, nil
}

// albumOfGroupTx finds the album other than self that a file naming a release group and no
// release belongs on: the group's in the folder the file is in, as the album's key or a fold of
// it says. The key such a file makes begins with the key of the group (albumChainKeys), which
// moves on under the album whenever the group is called or merged otherwise, so the key alone
// would lose the song. Of two such albums it is the one with the file's key, then the one with a
// fold of it, then the older. An album that went to another group with such songs on it has a
// fold for them that is made of the id and the folder (foldGroupedTx), which is asked next. One
// that only a fold has in the folder is led to by that.
func albumOfGroupTx(ctx context.Context, tx *sql.Tx, k chainKeys, self int64) (entityRow, ledHow, error) {
	var e entityRow
	folder := albumKeyFolder(k.album)
	if folder == "" || !strings.HasPrefix(k.group, mbidKeyPrefix) {
		return e, ledNone, nil
	}
	group, _, err := findReleaseGroupTx(ctx, tx, quietLog, k.group)
	if err != nil || group == 0 {
		return e, ledNone, err
	}
	var here, keyed, folded bool
	err = tx.QueryRowContext(ctx, `SELECT al.id, al.pid, substr(al.match_key, -length(?4)) = ?4, al.match_key = ?1 AS keyed,
			EXISTS(SELECT 1 FROM entity_fold f WHERE f.entity_type = 'album' AND f.key = ?1 AND f.entity_pid = al.pid) AS folded
		FROM album al WHERE al.release_group_id = ?2 AND al.id <> ?3 AND (substr(al.match_key, -length(?4)) = ?4
			OR EXISTS(SELECT 1 FROM entity_fold f WHERE f.entity_type = 'album' AND f.entity_pid = al.pid AND substr(f.key, -length(?4)) = ?4))
		ORDER BY keyed DESC, folded DESC, al.id LIMIT 1`, k.album, group, self, "\x1f"+folder).Scan(&e.id, &e.pid, &here, &keyed, &folded)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return albumLedTx(ctx, tx, quietLog, chainKeys{album: groupIDKey(k)}, self, onKey|onFold)
	case keyed:
		return e, ledKey, err
	case here:
		return e, ledGroup, err
	}
	return e, ledFold, err
}

// groupIDKey is the album key that the release group id a file names makes with its folder, as
// it stands before a row holds the id (albumChainKeys).
func groupIDKey(k chainKeys) string {
	return identity.AlbumKey("", k.group, 0, albumKeyFolder(k.album))
}

// namingSong is a song of an album as its file names it: the ids, and what a fold of one is spelled
// with.
type namingSong struct {
	ids        model.ReleaseIDs
	title      string
	path, root []byte
	libraryID  int64
}

// spelling is the fold's, for a key the song's file makes.
func (s namingSong) spelling() foldSpelling {
	return foldSpellingAt(foldSpelling{name: s.title}, string(s.root), string(s.path), s.libraryID)
}

// namingSongsTx reads the songs of an album whose files name a release or a release group, one for
// each of those and each folder. A file owed the strip of an id is no word for it, nor is that of a
// track held on the album.
func namingSongsTx(ctx context.Context, tx *sql.Tx, album model.PID) ([]namingSong, error) {
	rows, err := tx.QueryContext(ctx, `SELECT f.release_mbid, f.release_group_mbid, t.album, f.path, l.root, l.id FROM album al
		JOIN track t ON t.album_id = al.id AND t.album_held = 0 JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary'
		JOIN file f ON f.id = jf.file_id JOIN library l ON l.id = f.library_id
		WHERE al.pid = ? AND (f.release_mbid <> '' OR f.release_group_mbid <> '') AND NOT EXISTS (SELECT 1 FROM file_diagnostic d
			WHERE d.file_id = f.id AND d.origin = ? AND d.code = ? AND d.tag_key IN (?, ?) AND d.strip <> '')
		ORDER BY t.item_id`, string(album), string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedAlbumMBID, model.OwedReleaseGroupMBID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type naming struct {
		ids model.ReleaseIDs
		dir string
	}
	var out []namingSong
	seen := map[naming]bool{}
	for rows.Next() {
		var s namingSong
		if err := rows.Scan(&s.ids.Release, &s.ids.Group, &s.title, &s.path, &s.root, &s.libraryID); err != nil {
			return nil, err
		}
		if n := (naming{s.ids, filepath.Dir(string(s.path))}); !seen[n] {
			seen[n] = true
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// foldGroupedTx has an album go on answering to the files of its songs that name a release group
// and no release, once it is in another group than theirs or has taken them in from one, and
// returns the keys it folds. A fold is of the id they name, which no name and no other group's key
// is part of. It stays only while a file names that (named), but for one a merge writes.
func foldGroupedTx(ctx context.Context, tx *sql.Tx, album model.PID, named bool) ([]string, error) {
	songs, err := namingSongsTx(ctx, tx, album)
	if err != nil {
		return nil, err
	}
	var keysFolded []string
	for _, s := range songs {
		if s.ids.Release != "" {
			continue
		}
		keys, err := albumChainKeys(ctx, tx, model.Track{MBReleaseGroupID: s.ids.Group}, trackPlace{path: s.path})
		if err != nil {
			return nil, err
		}
		if led, _, err := albumLedTx(ctx, tx, quietLog, keys, 0, onGroup); err != nil {
			return nil, err
		} else if led.id != 0 {
			continue
		}
		key := groupIDKey(keys)
		if err := writeFoldTx(ctx, tx, model.MergeAlbum, key, album, s.spelling(), named); err != nil {
			return nil, err
		}
		keysFolded = append(keysFolded, key)
	}
	return keysFolded, nil
}

// foldReleasesTx has an album its own songs took to another release id go on answering to the ids
// that the songs merged into it name, where no album does. Files take an album to another id
// in one place, carryAlbumTx, so nothing else has to: an edit's id goes into every file, a match
// fills only an empty one, and a merge gives one only to a survivor that has none.
func foldReleasesTx(ctx context.Context, tx *sql.Tx, album model.PID) error {
	songs, err := namingSongsTx(ctx, tx, album)
	if err != nil {
		return err
	}
	for _, s := range songs {
		if s.ids.Release == "" {
			continue
		}
		if led, err := albumByReleaseIDTx(ctx, tx, s.ids.Release); err != nil {
			return err
		} else if led != nil {
			continue
		}
		if err := writeFoldTx(ctx, tx, model.MergeAlbum, mbidKeyPrefix+s.ids.Release, album, s.spelling(), true); err != nil {
			return err
		}
	}
	return nil
}

// keyNamesID reports whether an album key is made of a release id, or of a release group's and a
// folder, which only a file that names it makes.
func keyNamesID(key string) bool {
	return strings.HasPrefix(key, mbidKeyPrefix) || strings.HasPrefix(key, heuristicAlbumKeyPrefix+mbidKeyPrefix)
}

// idAlbumKeyTx is the album key a file at path makes by the ids it names, empty for one naming none:
// the release's, or its group's with the folder (groupIDKey).
func idAlbumKeyTx(ctx context.Context, tx *sql.Tx, ids model.ReleaseIDs, path []byte) (string, error) {
	switch {
	case ids.Release != "":
		return mbidKeyPrefix + ids.Release, nil
	case ids.Group == "":
		return "", nil
	}
	keys, err := albumChainKeys(ctx, tx, model.Track{MBReleaseGroupID: ids.Group}, trackPlace{path: path})
	return groupIDKey(keys), err
}

// settleNamedFoldsTx is dropNamedFoldsTx for the album that key, which a track made until now, is
// folded into, and for the one the track is on. now is the key it makes, where the catalog may not
// say so yet, as for one coming back from the trash.
func settleNamedFoldsTx(ctx context.Context, tx *sql.Tx, itemID int64, key, now string, affected *affectedRollups) error {
	albums, err := queryInt64sTx(ctx, tx, `SELECT al.id FROM entity_fold f JOIN album al ON al.pid = f.entity_pid WHERE f.entity_type = 'album' AND f.key = ?1 AND f.named = 1
		UNION SELECT album_id FROM track WHERE item_id = ?2 AND album_id IS NOT NULL`, key, itemID)
	if err != nil {
		return err
	}
	for _, album := range albums {
		if err := dropNamedFoldsTx(ctx, tx, album, now, affected); err != nil {
			return err
		}
	}
	return nil
}

// dropNamedFoldsTx drops the folds of an album that stood for what songs of it name (writeFoldTx),
// where none names that any more. A carry writes one from what the catalog knows of the files, and
// a scan may not have read them all by then. A fold had said as well that its folder is the album's
// (albumOfGroupTx), so a song that nothing else leads there is folded by what it names now. The one
// of keep stays.
func dropNamedFoldsTx(ctx context.Context, tx *sql.Tx, albumID int64, keep string, affected *affectedRollups) error {
	folds, err := queryColumnTx[string](ctx, tx, `SELECT f.key FROM album al JOIN entity_fold f ON f.entity_type = 'album' AND f.entity_pid = al.pid
		WHERE al.id = ? AND f.named = 1 AND f.key <> ? ORDER BY f.key`, albumID, keep)
	if err != nil || len(folds) == 0 {
		return err
	}
	songs, err := foldSongsTx(ctx, tx, albumID)
	if err != nil {
		return err
	}
	dropped := false
	for _, key := range folds {
		// The first song that makes it still ends the search, however many there are.
		made := false
		for _, s := range songs {
			if made, err = s.makesTx(ctx, tx, key); err != nil {
				return err
			} else if made {
				break
			}
		}
		if !made {
			dropped = true
			if err := dropFoldTx(ctx, tx, model.MergeAlbum, key); err != nil {
				return err
			}
		}
	}
	if !dropped {
		return nil
	}
	if err := groupUnfoldedTx(ctx, tx, albumID, affected); err != nil {
		return err
	}
	var album model.PID
	if err := tx.QueryRowContext(ctx, "SELECT pid FROM album WHERE id = ?", albumID).Scan(&album); err != nil {
		return err
	}
	for _, s := range songs {
		ids, err := trackPlace{path: s.path}.statedTx(ctx, tx, s.item)
		if err != nil {
			return err
		}
		// An id owed its strip is no word for the song, unless a lock has the file read otherwise.
		if ids == s.named && s.owes {
			ids = model.ReleaseIDs{}
		}
		tr, place, k, err := s.keysTx(ctx, tx, ids)
		if err != nil {
			return err
		}
		if k.album == "" {
			continue
		}
		if led, _, err := albumLedTx(ctx, tx, quietLog, k, 0, onGroup|onKey|onFold|onSpelling|onID); err != nil {
			return err
		} else if led.id == 0 {
			if err := foldSongTx(ctx, tx, album, k.album, tr.Album, place); err != nil {
				return err
			}
		}
	}
	return nil
}

// settleClearedTx settles the albums of songs that an album's id, or a release group's, held until a
// clear took it. A song whose file never named the id, as one a lock held, has no write coming that
// would have its album answer to its names (keepWrittenTx), so where nothing leads it there any more
// and it states the album's title, its names are folded now. And the albums answer for no key that
// was made of the id (dropNamedFoldsTx). It returns those albums.
func settleClearedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, songs []int64) ([]int64, error) {
	albums := map[int64]bool{}
	for _, song := range songs {
		var album int64
		var pid, title string
		var held bool
		err := tx.QueryRowContext(ctx, "SELECT al.id, al.pid, al.title, t.album_held FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", song).Scan(&album, &pid, &title, &held)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		albums[album] = true
		if held {
			continue
		}
		ids, err := statedReleaseIDsTx(ctx, tx, song)
		if err != nil {
			return nil, err
		}
		if named := map[model.MergeEntity]string{model.MergeAlbum: ids.Release, model.MergeReleaseGroup: ids.Group}[et]; named != "" {
			continue
		}
		tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
		if err != nil {
			return nil, err
		}
		tr.MBReleaseID, tr.MBReleaseGroupID = ids.Release, ids.Group
		k, err := albumChainKeys(ctx, tx, tr, place)
		if err != nil {
			return nil, err
		}
		if k.album == "" || identity.TitleKey(tr.Album) != identity.TitleKey(title) {
			continue
		}
		if led, _, err := albumLedTx(ctx, tx, quietLog, k, 0, onGroup|onKey|onFold|onSpelling|onID); err != nil {
			return nil, err
		} else if led.id == 0 {
			if err := foldSongTx(ctx, tx, model.PID(pid), k.album, tr.Album, place); err != nil {
				return nil, err
			}
		}
	}
	affected := newAffectedRollups()
	for _, album := range slices.Sorted(maps.Keys(albums)) {
		if err := dropNamedFoldsTx(ctx, tx, album, "", affected); err != nil {
			return nil, err
		}
	}
	return slices.Sorted(maps.Keys(albums)), maintainRollupsTx(ctx, tx, affected, nowNS())
}

// groupUnfoldedTx has the release group of an album that lost a fold settle its artist again, which
// it keeps against the most of its tracks while a merge is known (settleGroupArtistsTx).
func groupUnfoldedTx(ctx context.Context, tx *sql.Tx, albumID int64, affected *affectedRollups) error {
	var group sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT release_group_id FROM album WHERE id = ?", albumID).Scan(&group); err != nil || !group.Valid {
		return err
	}
	return addRGChainToAffected(ctx, tx, group.Int64, affected)
}

// foldSong is a song of an album titled title, whose file at path names the ids named. That is
// reason to keep a fold of one, but none to write one where the file owes the strip of an id.
type foldSong struct {
	item  int64
	title string
	named model.ReleaseIDs
	path  []byte
	owes  bool
}

// foldSongsTx reads the songs of an album that have a file, less those held there, which no fold is for.
func foldSongsTx(ctx context.Context, tx *sql.Tx, albumID int64) ([]foldSong, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.item_id, t.album, f.release_mbid, f.release_group_mbid, f.path, EXISTS (SELECT 1 FROM file_diagnostic d
			WHERE d.file_id = f.id AND d.origin = ? AND d.code = ? AND d.tag_key IN (?, ?) AND d.strip <> '')
		FROM track t `+liveMembers+` JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id
		WHERE t.album_id = ? AND t.album_held = 0 ORDER BY t.item_id`,
		string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedAlbumMBID, model.OwedReleaseGroupMBID, albumID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []foldSong
	for rows.Next() {
		var s foldSong
		if err := rows.Scan(&s.item, &s.title, &s.named.Release, &s.named.Group, &s.path, &s.owes); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// makesTx reports whether the song makes an album key: by the release its file names, by the group
// it names alone or a lock has it read as, or by its names, whatever id leads there ahead of
// those, which may be taken from the file again.
func (s foldSong) makesTx(ctx context.Context, tx *sql.Tx, key string) (bool, error) {
	if strings.HasPrefix(key, mbidKeyPrefix) {
		return key == mbidKeyPrefix+s.named.Release, nil
	}
	var groups []string
	if s.named.Release == "" {
		groups = append(groups, s.named.Group)
	}
	if keyNamesID(key) {
		view, err := trackPlace{path: s.path}.statedTx(ctx, tx, s.item)
		if err != nil {
			return false, err
		}
		if view.Release == "" {
			groups = append(groups, view.Group)
		}
	}
	for _, id := range slices.Compact(groups) {
		if id == "" {
			continue
		}
		group := model.ReleaseIDs{Group: id}
		if k, err := idAlbumKeyTx(ctx, tx, group, s.path); err != nil || k == key {
			return err == nil, err
		}
		if _, _, k, err := s.keysTx(ctx, tx, group); err != nil || k.album == key {
			return err == nil, err
		}
	}
	if keyNamesID(key) || identity.KeyTitle(key) != identity.TitleKey(s.title) {
		return false, nil
	}
	_, _, k, err := s.keysTx(ctx, tx, model.ReleaseIDs{})
	return err == nil && k.album == key, err
}

// keysTx is the song under the ids, where its file is, and the keys that makes.
func (s foldSong) keysTx(ctx context.Context, tx *sql.Tx, ids model.ReleaseIDs) (model.Track, trackPlace, chainKeys, error) {
	tr, _, place, err := loadTrackForEditTx(ctx, tx, s.item)
	if err != nil {
		return tr, place, chainKeys{}, err
	}
	tr.MBReleaseID, tr.MBReleaseGroupID = ids.Release, ids.Group
	k, err := albumChainKeys(ctx, tx, tr, place)
	return tr, place, k, err
}

// entityRow names an entity, by rowid and pid; the zero value is none.
type entityRow struct {
	id  int64
	pid model.PID
}

// entityByKeyTx finds the entity other than self whose row holds key.
func entityByKeyTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, key string, self int64) (entityRow, error) {
	return entityRowTx(ctx, tx, "SELECT id, pid FROM "+string(et)+" WHERE match_key = ? AND id <> ?", key, self)
}

// entityByFoldTx finds the entity other than self a fold of key names.
func entityByFoldTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, key string, self int64) (entityRow, error) {
	return entityRowTx(ctx, tx, "SELECT e.id, e.pid FROM entity_fold f JOIN "+string(et)+" e ON e.pid = f.entity_pid"+
		" WHERE f.entity_type = ? AND f.key = ? AND e.id <> ?", string(et), key, self)
}

// entityBySpellingTx finds the entity other than self that key names under other spellings of
// its artists, a row holding one of those keys before a fold of one.
func entityBySpellingTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, key string, self int64) (entityRow, error) {
	keys, err := spelledKeys(ctx, tx, key)
	if err != nil {
		return entityRow{}, err
	}
	for _, find := range []func(context.Context, *sql.Tx, model.MergeEntity, string, int64) (entityRow, error){entityByKeyTx, entityByFoldTx} {
		for _, k := range keys {
			if e, err := find(ctx, tx, et, k, self); err != nil || e.id != 0 {
				return e, err
			}
		}
	}
	return entityRow{}, nil
}

func entityRowTx(ctx context.Context, tx *sql.Tx, q string, args ...any) (entityRow, error) {
	var e entityRow
	err := tx.QueryRowContext(ctx, q, args...).Scan(&e.id, &e.pid)
	if errors.Is(err, sql.ErrNoRows) {
		return entityRow{}, nil
	}
	return e, err
}

// spelledKeys lists the keys a release-group or album key makes under the other spellings of
// the artists it is anchored on. A merge folds the loser's spelling into the survivor and
// moves neither side's albums, so an album keyed on one spelling answers to the rest. The
// artists' folds are the only record of that: nothing is stored per album, an album scanned
// after the merge answers the same way, and unfolding the artist ends it.
func spelledKeys(ctx context.Context, q queryer, key string) ([]string, error) {
	credit, ok := identity.KeyArtist(key)
	if !ok {
		return nil, nil
	}
	read, err := readCredits(ctx, q, []string{credit})
	if err != nil {
		return nil, err
	}
	return read[credit].respell(key), nil
}

// oneKeyTx returns the key all of keys name, and whether there is one: the same key, or keys
// that spell the artists they are anchored on differently, which name the key anchored on
// the artists' own.
func oneKeyTx(ctx context.Context, tx *sql.Tx, keys []string) (string, bool, error) {
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	if len(keys) == 1 {
		return keys[0], true, nil
	}
	credits := make([]string, len(keys))
	for i, key := range keys {
		var ok bool
		if credits[i], ok = identity.KeyArtist(key); !ok {
			return "", false, nil
		}
	}
	read, err := readCredits(ctx, tx, credits)
	if err != nil {
		return "", false, err
	}
	for i, key := range keys {
		if keys[i] = identity.RekeyArtist(key, read[credits[i]].own()); keys[i] != keys[0] {
			return "", false, nil
		}
	}
	return keys[0], true, nil
}

// creditReading is the folded credit a key is anchored on ("the x feat y") read as the
// artists it names: for each stretch of it the keys one artist files under, its own first,
// or a word standing between them as it is.
type creditReading [][]string

// maxCreditWords is the longest credit read for the artists in it, and maxCreditSpellings
// the most ways of spelling one that are looked up.
const (
	maxCreditWords     = 32
	maxCreditSpellings = 32
)

// readCredits reads each of credits, the longest artist from the left first. One too long to
// read is a stretch of its own.
func readCredits(ctx context.Context, q queryer, credits []string) (map[string]creditReading, error) {
	var runs []string
	words := map[string][]string{}
	for _, c := range credits {
		w := strings.Fields(c)
		if len(w) > maxCreditWords {
			w = []string{c}
		}
		words[c] = w
		for i := range w {
			for j := i + 1; j <= len(w); j++ {
				runs = append(runs, strings.Join(w[i:j], " "))
			}
		}
	}
	slices.Sort(runs)
	spellings, err := artistSpellings(ctx, q, slices.Compact(runs))
	if err != nil {
		return nil, err
	}
	out := make(map[string]creditReading, len(words))
	for c, w := range words {
		var read creditReading
		for i := 0; i < len(w); {
			end, part := i+1, w[i:i+1]
			for j := len(w); j > i; j-- {
				if s := spellings[strings.Join(w[i:j], " ")]; s != nil {
					end, part = j, s
					break
				}
			}
			read, i = append(read, part), end
		}
		out[c] = read
	}
	return out, nil
}

// own is the credit with each of its artists under their own key.
func (r creditReading) own() string {
	words := make([]string, len(r))
	for i, part := range r {
		words[i] = part[0]
	}
	return strings.Join(words, " ")
}

// respell lists the keys key, which is anchored on the credit, makes under its other
// spellings.
func (r creditReading) respell(key string) []string {
	spelled := []string{""}
	for _, part := range r {
		var longer []string
		for _, lead := range spelled {
			for _, s := range part {
				longer = append(longer, strings.TrimPrefix(lead+" "+s, " "))
			}
		}
		spelled = longer[:min(len(longer), maxCreditSpellings)]
	}
	var out []string
	for _, s := range spelled {
		if k := identity.RekeyArtist(key, s); k != key {
			out = append(out, k)
		}
	}
	return out
}

// artistSpellings maps each of keys an artist files under to every match key filing under
// that artist, its own first and then those folded into it, in key order.
func artistSpellings(ctx context.Context, q queryer, keys []string) (map[string][]string, error) {
	out := map[string][]string{}
	err := chunkSlice(keys, idBatchSize, func(chunk []string) error {
		list, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		rows, err := q.QueryContext(ctx, `SELECT k.value, a.match_key, COALESCE(f.key, '') FROM json_each(?) k
			JOIN artist a ON a.id = COALESCE((SELECT id FROM artist WHERE match_key = k.value),
				(SELECT e.id FROM entity_fold g JOIN artist e ON e.pid = g.entity_pid WHERE g.entity_type = 'artist' AND g.key = k.value))
			LEFT JOIN entity_fold f ON f.entity_type = 'artist' AND f.entity_pid = a.pid
			ORDER BY k.key, f.key`, string(list))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key, own, folded string
			if err := rows.Scan(&key, &own, &folded); err != nil {
				return err
			}
			for _, s := range []string{own, folded} {
				if s != "" && !slices.Contains(out[key], s) {
					out[key] = append(out[key], s)
				}
			}
		}
		return rows.Err()
	})
	return out, err
}

// foldSpelling is what a fold keeps of the key it retires, for a person to recognize: the
// name it was read from, and for an album the folder its live members sat in below their
// library's root (nil when none sat under one).
type foldSpelling struct {
	name      string
	folder    []byte
	libraryID sql.NullInt64
}

// foldSpellingTx reads an entity's spelling from its row in table as a fold of its key
// keeps it, before a merge moves its members away.
func foldSpellingTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, table string, id int64) (foldSpelling, error) {
	name := "name"
	if et == model.MergeAlbum || et == model.MergeReleaseGroup {
		name = "title"
	}
	var sp foldSpelling
	if err := tx.QueryRowContext(ctx, "SELECT "+name+" FROM "+table+" WHERE id = ?", id).Scan(&sp.name); err != nil {
		return sp, err
	}
	if et == model.MergeAlbum {
		return albumFoldFolderTx(ctx, tx, id, sp)
	}
	return sp, nil
}

// albumFoldFolderTx fills sp with the folder of an album's first live member's primary
// file, below its library's root.
func albumFoldFolderTx(ctx context.Context, tx *sql.Tx, albumID int64, sp foldSpelling) (foldSpelling, error) {
	var path, root []byte
	var libID int64
	err := tx.QueryRowContext(ctx, `SELECT f.path, l.root, l.id FROM track t `+liveMembers+`
		JOIN item_file itf ON itf.item_id = t.item_id AND itf.role = 'primary'
		JOIN file f ON f.id = itf.file_id JOIN library l ON l.id = f.library_id
		WHERE t.album_id = ? ORDER BY t.album_held, t.disc_no, t.track_no, t.item_id LIMIT 1`, albumID).Scan(&path, &root, &libID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return sp, nil
	case err != nil:
		return sp, err
	}
	return foldSpellingAt(sp, string(root), string(path), libID), nil
}

// foldSpellingAt fills sp with the folder that keys the album of a file at path, a disc
// folder's parent for one in a disc folder, below the root of its library.
func foldSpellingAt(sp foldSpelling, root, path string, libID int64) foldSpelling {
	dir := identity.AlbumFolder(root, path)
	if !pathx.UnderRoot(root, dir) || pathx.SamePath(root, dir) {
		return sp
	}
	if rel, err := filepath.Rel(root, dir); err == nil {
		sp.folder, sp.libraryID = []byte(rel), sql.NullInt64{Int64: libID, Valid: true}
	}
	return sp
}

// writeFoldTx folds key into the entity pid, replacing whatever it folded into before,
// and keeps sp as the key's spelling. named marks an album's fold that stands only while a song on
// the album makes the key (dropNamedFoldsTx), and one there already for good stays that.
func writeFoldTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, key string, pid model.PID, sp foldSpelling, named bool) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO entity_fold(entity_type, key, entity_pid, created_at, name, folder, library_id, named)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(entity_type, key) DO UPDATE SET entity_pid = excluded.entity_pid, created_at = excluded.created_at,
			name = excluded.name, folder = excluded.folder, library_id = excluded.library_id,
			named = CASE WHEN entity_pid = excluded.entity_pid THEN MIN(named, excluded.named) ELSE excluded.named END`,
		string(et), key, string(pid), nowNS(), sp.name, sp.folder, sp.libraryID, named)
	return err
}

// foldedIntoTx reports whether own, the key a song computes for the album it is on, is one
// folded into that album rather than the album's key, albumKey, or another spelling of it. A
// merge, a locked rename or an organize made such a song the album's.
func foldedIntoTx(ctx context.Context, tx *sql.Tx, albumID int64, albumKey, own string) (bool, error) {
	if own == "" || own == albumKey {
		return false, nil
	}
	if _, same, err := oneKeyTx(ctx, tx, []string{own, albumKey}); err != nil || same {
		return false, err
	}
	e, _, err := albumLedTx(ctx, tx, quietLog, chainKeys{album: own}, 0, onFold|onSpelling)
	return err == nil && e.id == albumID, err
}

// namedChainKeys is the chain a track at place makes by its names, without the release ids its
// album may have lent it. A file that states no id finds the album by nothing else.
func namedChainKeys(ctx context.Context, tx *sql.Tx, tr model.Track, place trackPlace) (chainKeys, error) {
	tr.MBReleaseID, tr.MBReleaseGroupID = "", ""
	return albumChainKeys(ctx, tx, tr, place)
}

// joinedByNamesTx returns a track's namedChainKeys and whether they are folded into its album
// (foldedIntoTx).
func joinedByNamesTx(ctx context.Context, tx *sql.Tx, albumID int64, albumKey string, tr model.Track, place trackPlace) (chainKeys, bool, error) {
	keys, err := namedChainKeys(ctx, tx, tr, place)
	if err != nil {
		return keys, false, err
	}
	joined, err := foldedIntoTx(ctx, tx, albumID, albumKey, keys.album)
	return keys, joined, err
}

// dropFoldTx forgets a fold of key, for an entity that has just taken the key as its own
// (a rename or a re-key onto it).
func dropFoldTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, key string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM entity_fold WHERE entity_type = ? AND key = ?", string(et), key)
	return err
}

// renameFoldsTx is a rename's fold bookkeeping: the entity takes newKey as its own, so a
// fold of it goes, and with fold (an entity rename that locks) the key it left folds into
// it, keeping old, the spelling it left.
func renameFoldsTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, oldKey, newKey string, pid model.PID, fold bool, old foldSpelling) error {
	if err := dropFoldTx(ctx, tx, et, newKey); err != nil || !fold {
		return err
	}
	return writeFoldTx(ctx, tx, et, oldKey, pid, old, false)
}

// EntityFolds pages an entity type's folds in key order, each with the spelling it keeps
// and the entity it names. afterKey is the previous page's Next, empty for the first; a
// non-positive limit takes the default page size. The primary key serves it.
func (s *Store) EntityFolds(ctx context.Context, et model.MergeEntity, afterKey string, limit int) (model.EntityFoldPage, error) {
	const op = "store.EntityFolds"
	if !et.Valid() {
		return model.EntityFoldPage{}, waxerr.New(waxerr.CodeInvalid, op, "unknown entity type: "+string(et))
	}
	if limit <= 0 {
		limit = defaultPageSize
	}
	name := "name"
	if et == model.MergeAlbum || et == model.MergeReleaseGroup {
		name = "title"
	}
	rows, err := s.rdb().QueryContext(ctx,
		"SELECT f.key, f.entity_pid, e."+name+", f.created_at, f.name, COALESCE(f.folder, ''), COALESCE(l.pid, '')"+
			" FROM entity_fold f JOIN "+string(et)+" e ON e.pid = f.entity_pid LEFT JOIN library l ON l.id = f.library_id"+
			" WHERE f.entity_type = ? AND f.key > ? ORDER BY f.key LIMIT ?", string(et), afterKey, limit+1)
	if err != nil {
		return model.EntityFoldPage{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var page model.EntityFoldPage
	for rows.Next() {
		f := model.EntityFold{EntityType: et}
		var pid, lib string
		var folder []byte
		if err := rows.Scan(&f.Key, &pid, &f.EntityName, &f.CreatedAt, &f.Name, &folder, &lib); err != nil {
			return model.EntityFoldPage{}, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		f.EntityPID, f.Folder, f.LibraryPID = model.PID(pid), string(folder), model.PID(lib)
		page.Folds = append(page.Folds, f)
	}
	if err := rows.Err(); err != nil {
		return model.EntityFoldPage{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if len(page.Folds) > limit {
		page.Folds, page.HasMore, page.Next = page.Folds[:limit], true, page.Folds[limit-1].Key
	}
	return page, nil
}

// UnfoldEntity forgets folds, so the next scan of a file carrying one of the keys mints
// its own entity again, and an artist forgets the alias a key was read from (one whose
// name folds to it). It is all or nothing: CodeNotFound names the keys no fold holds, and
// then nothing is forgotten.
//
// A scan leaves the songs on an album whose id is locked where they are, whatever their files
// say, so those a fold held there are filed by their tags at once (unfoldLockedTx).
func (s *Store) UnfoldEntity(ctx context.Context, et model.MergeEntity, keys ...string) error {
	const op = "store.UnfoldEntity"
	if !et.Valid() {
		return waxerr.New(waxerr.CodeInvalid, op, "unknown entity type: "+string(et))
	}
	if len(keys) == 0 {
		return waxerr.New(waxerr.CodeInvalid, op, "no keys to unfold")
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		var missing []string
		var locked []int64 // the albums with a locked id that a key is folded into
		seen := make(map[string]bool, len(keys))
		for _, key := range keys {
			// A key named twice is unfolded once.
			if seen[key] {
				continue
			}
			seen[key] = true
			switch et {
			case model.MergeArtist:
				if err := dropFoldAliasTx(ctx, tx, key); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			case model.MergeAlbum:
				ids, err := queryInt64sTx(ctx, tx, `SELECT al.id FROM entity_fold f JOIN album al ON al.pid = f.entity_pid
					JOIN entity_curation c ON c.entity_type = 'album' AND c.entity_id = al.id AND c.field = 'mbid' AND c.locked = 1
					WHERE f.entity_type = 'album' AND f.key = ?`, key)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				locked = append(locked, ids...)
			}
			r, err := tx.ExecContext(ctx, "DELETE FROM entity_fold WHERE entity_type = ? AND key = ?", string(et), key)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if n, err := r.RowsAffected(); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			} else if n == 0 {
				missing = append(missing, strconv.Quote(key))
			}
		}
		if err := noFoldOf(op, et, missing); err != nil {
			return err
		}
		slices.Sort(locked)
		for _, album := range slices.Compact(locked) {
			if err := unfoldLockedTx(ctx, tx, s.log, album, seen); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		return nil
	})
}

// unfoldLockedTx files the songs of an album whose id is locked by their tags, where a fold of one
// of keys, forgotten now, led them there. One that something else leads there as well stays.
func unfoldLockedTx(ctx context.Context, tx *sql.Tx, log logger, album int64, keys map[string]bool) error {
	songs, err := queryInt64sTx(ctx, tx, "SELECT t.item_id FROM track t "+liveMembers+" WHERE t.album_id = ? AND t.album_held = 0 ORDER BY t.item_id", album)
	if err != nil {
		return err
	}
	affected := newAffectedRollups()
	for _, song := range songs {
		tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
		if err != nil {
			return err
		}
		ids, err := statedReleaseIDsTx(ctx, tx, song)
		if err != nil {
			return err
		}
		// What its file names, and its names alone, by which it is found once an id is taken off.
		held := false
		for _, named := range []model.ReleaseIDs{ids, {}} {
			tr.MBReleaseID, tr.MBReleaseGroupID = named.Release, named.Group
			k, err := albumChainKeys(ctx, tx, tr, place)
			if err != nil {
				return err
			}
			held = held || keys[k.album] || keys[groupIDKey(k)]
		}
		if !held {
			continue
		}
		if err := refileTx(ctx, tx, log, song, affected); err != nil {
			return err
		}
	}
	return settleFiledTx(ctx, tx, log, affected, nowNS())
}

// refileTx files a song by its tags and the release ids its file names, whatever a lock on the
// album it is on has them read as.
func refileTx(ctx context.Context, tx *sql.Tx, log logger, song int64, affected *affectedRollups) error {
	tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
	if err != nil {
		return err
	}
	ids, err := statedReleaseIDsTx(ctx, tx, song)
	if err != nil {
		return err
	}
	tr.MBReleaseID, tr.MBReleaseGroupID = ids.Release, ids.Group
	if err := affected.collect(ctx, tx, song); err != nil {
		return err
	}
	if _, err := resolveAndLinkEntities(ctx, tx, log, resolveIn{itemID: song, tr: tr, place: place}, affected); err != nil {
		return err
	}
	if err := releaseStripsFollowTx(ctx, tx, song, model.Attribution{Source: model.SourceUser}); err != nil {
		return err
	}
	if err := appendItemUpdateTx(ctx, tx, song); err != nil {
		return err
	}
	return affected.collect(ctx, tx, song)
}

// CheckFolds refuses keys no fold of et holds as UnfoldEntity would, forgetting nothing, so
// a caller can refuse them before it starts the work an unfold leads.
func (s *Store) CheckFolds(ctx context.Context, et model.MergeEntity, keys ...string) error {
	const op = "store.CheckFolds"
	if !et.Valid() {
		return waxerr.New(waxerr.CodeInvalid, op, "unknown entity type: "+string(et))
	}
	if len(keys) == 0 {
		return waxerr.New(waxerr.CodeInvalid, op, "no keys to unfold")
	}
	var missing []string
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		var one int
		err := s.rdb().QueryRowContext(ctx, "SELECT 1 FROM entity_fold WHERE entity_type = ? AND key = ?", string(et), key).Scan(&one)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			missing = append(missing, strconv.Quote(key))
		case err != nil:
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return noFoldOf(op, et, missing)
}

// noFoldOf is the CodeNotFound naming the quoted keys no fold holds, nil when there are none.
func noFoldOf(op string, et model.MergeEntity, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	return waxerr.New(waxerr.CodeNotFound, op, "no "+string(et)+" fold of "+strings.Join(missing, ", "))
}

// dropFoldAliasTx forgets the aliases of the artist an artist fold of key names whose
// names fold to key.
func dropFoldAliasTx(ctx context.Context, tx *sql.Tx, key string) error {
	rows, err := tx.QueryContext(ctx, `SELECT al.id, al.name FROM entity_fold f
		JOIN artist a ON a.pid = f.entity_pid JOIN artist_alias al ON al.artist_id = a.id
		WHERE f.entity_type = 'artist' AND f.key = ? AND al.is_primary = 0`, key)
	if err != nil {
		return err
	}
	var drop []int64
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		if identity.NameKey(name) == key {
			drop = append(drop, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range drop {
		if _, err := tx.ExecContext(ctx, "DELETE FROM artist_alias WHERE id = ?", id); err != nil {
			return err
		}
	}
	return nil
}

// ItemsByEntityKeyedSpelling returns the items an unfold of key reads again, those linked
// to the entity a fold of key names: a genre's whose genre list names the key, and every
// other entity's every member, since no stored text replays how a file spelled them (an
// artist sits in joint credits, second credits and other roles under a split of the text,
// and an album's key holds its folder and release group). Archived items, which hold no
// file, are left out, and a key no fold holds names nothing. The pids come in pid order.
func (s *Store) ItemsByEntityKeyedSpelling(ctx context.Context, et model.MergeEntity, key string) ([]model.PID, error) {
	const op = "store.ItemsByEntityKeyedSpelling"
	if !et.Valid() {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "unknown entity type: "+string(et))
	}
	const fold = `entity_fold f JOIN %s e ON e.pid = f.entity_pid`
	const live = ` JOIN playable_item pi ON pi.id = m.item_id AND pi.state <> 'archived'
		WHERE f.entity_type = ? AND f.key = ?`
	var q string
	match := func(spelling string) bool { return true }
	switch et {
	case model.MergeArtist:
		q = `SELECT pi.pid, '' FROM ` + fmt.Sprintf(fold, "artist") + ` JOIN track m ON m.artist_id = e.id` + live + `
			UNION ALL SELECT pi.pid, '' FROM ` + fmt.Sprintf(fold, "artist") + ` JOIN track m ON m.album_artist_id = e.id` + live + `
			UNION ALL SELECT pi.pid, '' FROM ` + fmt.Sprintf(fold, "artist") + ` JOIN book m ON m.author_id = e.id` + live + `
			UNION ALL SELECT pi.pid, '' FROM ` + fmt.Sprintf(fold, "artist") + ` JOIN item_contributor m ON m.artist_id = e.id` + live
	case model.MergeGenre:
		q = `SELECT pi.pid, COALESCE(t.genre, b.genre, '') FROM ` + fmt.Sprintf(fold, "genre") + `
			JOIN item_genre m ON m.genre_id = e.id LEFT JOIN track t ON t.item_id = m.item_id
			LEFT JOIN book b ON b.item_id = m.item_id` + live
		if facet, mk, ok := strings.Cut(key, ":"); ok && model.GenreFacet(facet) == model.FacetGenre {
			match = func(spelling string) bool {
				return slices.ContainsFunc(identity.SplitGenres(spelling), func(g string) bool { return identity.MatchKey(g) == mk })
			}
		}
	case model.MergeAlbum:
		q = `SELECT pi.pid, '' FROM ` + fmt.Sprintf(fold, "album") + ` JOIN track m ON m.album_id = e.id` + live
	case model.MergeReleaseGroup:
		q = `SELECT pi.pid, '' FROM ` + fmt.Sprintf(fold, "release_group") + ` JOIN album al ON al.release_group_id = e.id
			JOIN track m ON m.album_id = al.id` + live
	case model.MergeSeries:
		q = `SELECT pi.pid, '' FROM ` + fmt.Sprintf(fold, "series") + ` JOIN book m ON m.series_id = e.id` + live
	}
	args := []any{string(et), key}
	if et == model.MergeArtist {
		args = []any{string(et), key, string(et), key, string(et), key, string(et), key}
	}
	rows, err := s.rdb().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	seen := map[model.PID]bool{}
	var out []model.PID
	for rows.Next() {
		var pid, spelling string
		if err := rows.Scan(&pid, &spelling); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !seen[model.PID(pid)] && match(spelling) {
			seen[model.PID(pid)] = true
			out = append(out, model.PID(pid))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	slices.Sort(out)
	return out, nil
}

// PrimaryFiles returns the primary file of each item in items that has one, by item pid,
// reading a batch of items at a time; an item with none, or a pid naming no item, is left
// out.
func (s *Store) PrimaryFiles(ctx context.Context, items []model.PID) (map[model.PID]model.ItemFileRef, error) {
	const op = "store.PrimaryFiles"
	out := make(map[model.PID]model.ItemFileRef, len(items))
	err := chunkSlice(uniquePIDs(items), idBatchSize, func(chunk []model.PID) error {
		rows, err := s.rdb().QueryContext(ctx, `SELECT pi.pid, f.pid, f.path, f.display_path, itf.position, l.pid
			FROM playable_item pi JOIN item_file itf ON itf.item_id = pi.id AND itf.role = 'primary'
			JOIN file f ON f.id = itf.file_id JOIN library l ON l.id = f.library_id
			WHERE pi.pid IN `+inArray, pidArray(chunk))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		defer rows.Close()
		for rows.Next() {
			var item model.PID
			ref := model.ItemFileRef{Role: primaryRole}
			if err := rows.Scan(&item, &ref.FilePID, &ref.Path, &ref.DisplayPath, &ref.Position, &ref.LibraryPID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			out[item] = ref
		}
		if err := rows.Err(); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
