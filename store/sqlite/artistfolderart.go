package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// An artist's front and background can come from the artist's folder, where Lidarr, Kodi and
// people keep them (model.ArtistPictureOf). A scan decides whose a folder is and which file
// a role takes (scan/artistart.go); the methods here answer what it asks and make its
// writes. artist_folder_art keeps the file each picture came from.

// folderItems reads the present items with a file under a folder, by its library's id and
// the bounds of the folder's paths.
const folderItems = ` FROM file f JOIN item_file itf ON itf.file_id = f.id
	JOIN playable_item pi ON pi.id = itf.item_id AND pi.state = 'present'`

const folderItemsWhere = ` WHERE +f.library_id = ? AND f.path >= ? AND f.path < ?`

// folderArtistsMost is how many album artists a folder named for none is read for. One with
// more is no artist's, and can hold a library.
const folderArtistsMost = 16

// ArtistFolderOwner says whose folder one is (model.ArtistFolder).
func (s *Store) ArtistFolderOwner(ctx context.Context, libraryID int64, root, folder string) (*model.ArtistFolder, error) {
	const op = "store.ArtistFolderOwner"
	base := filepath.Base(folder)
	named, err := s.artistNamed(ctx, base)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	lo := []byte(folder + string(filepath.Separator))
	scope := []any{libraryID, lo, prefixUpperBound(lo)}
	rows, err := s.rdb().QueryContext(ctx, `SELECT f.path, pi.kind, COALESCE(t.album_artist_id, 0),
			CASE WHEN NOT `+flaggedTrack+` THEN 0 WHEN t.own_compilation = 1 THEN COALESCE(t.album_artist_id, 0) ELSE COALESCE(t.artist_id, 0) END, itf.role = 'alternate'`+folderItems+`
		LEFT JOIN track t ON t.item_id = pi.id`+folderItemsWhere, scope...)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	out := &model.ArtistFolder{Above: true, Empty: true}
	own := false // something under it is its item's own file rather than a copy
	artists := map[int64]bool{}
	// Songs with the compilation flag alone are their own artist's here, also those filed under Various
	// Artists. A folder of that name is where a layout puts a compilation and a best-of alike, and is theirs.
	filed := map[int64]bool{}
	various := identity.NameKey(base) == identity.NameKey(identity.VariousArtists)
	last := "" // the folder of the song before, whose songs come together
	for rows.Next() {
		var path sql.RawBytes
		var kind string
		var artist, performer int64
		var alternate bool
		if err := rows.Scan(&path, &kind, &artist, &performer, &alternate); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if performer != 0 {
			filed[artist], artist = true, performer
		}
		out.Empty, own = false, own || !alternate
		artists[artist] = true
		if kind != string(model.KindTrack) || named == 0 && len(artists) > folderArtistsMost {
			return out, nil
		}
		if dir := path[:max(bytes.LastIndexByte(path, filepath.Separator), 0)]; string(dir) != last {
			last = string(dir)
			out.Above = out.Above && !pathx.SamePath(identity.AlbumFolder(root, string(path)), folder)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if out.Copies = !own; out.Empty {
		return out, nil
	}
	various = various && len(filed) > 0
	if named != 0 && (artists[named] || filed[named] || various) {
		out.ArtistID, out.Named = named, true
	}
	if out.Named || various {
		return out, nil
	}
	// The others a joint credit names, which the track row does not.
	joint, err := queryColumnTx[int64](ctx, s.rdb(), `SELECT DISTINCT ic.artist_id`+folderItems+`
		JOIN item_contributor ic ON ic.item_id = pi.id AND ic.role = 'album_artist'`+folderItemsWhere, scope...)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	for _, id := range joint {
		artists[id] = true
	}
	if named != 0 && slices.Contains(joint, named) {
		out.ArtistID, out.Named = named, true
		return out, nil
	}
	if len(artists) > folderArtistsMost {
		return out, nil
	}
	said, err := s.artistsSaid(ctx, base, slices.Collect(maps.Keys(artists)))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	switch {
	case len(said) == 1:
		out.ArtistID, out.Named = said[0], true
	case len(artists) == 1:
		for only := range artists {
			out.ArtistID = only
		}
	}
	return out, nil
}

// artistsSaid returns which of ids a folder's name says, by any name the artist is known by.
// One carried from who the artist's row was before does not say who it is now.
func (s *Store) artistsSaid(ctx context.Context, folder string, ids []int64) ([]int64, error) {
	args := make([]any, 0, 2*len(ids))
	for range 2 {
		for _, id := range ids {
			args = append(args, id)
		}
	}
	in := placeholders(len(ids))
	rows, err := s.rdb().QueryContext(ctx, `SELECT id, name FROM artist WHERE id IN `+in+`
		UNION ALL SELECT artist_id, name FROM artist_alias WHERE artist_id IN `+in+` AND source <> 'carried'`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var said []int64
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if !slices.Contains(said, id) && saysArtist(folder, name) {
			said = append(said, id)
		}
	}
	return said, rows.Err()
}

// bracketedEnd is what a folder's name can say after the artist's, as in "Queen (UK)".
var bracketedEnd = regexp.MustCompile(`\s*[(\[].*$`)

// saysArtist reports whether a folder's name says an artist's in the same words, whatever
// their order, articles and a bracketed end aside: "Beatles, The", "Bowie, David".
func saysArtist(folder, name string) bool {
	words := func(s string) []string {
		w := slices.DeleteFunc(strings.Fields(identity.MatchKey(s)), func(w string) bool {
			return w == "the" || w == "a" || w == "an" || w == "and"
		})
		if key := identity.NameKey(s); len(w) == 0 && key != "" {
			w = []string{key} // "!!!", "The The"
		}
		slices.Sort(w)
		return w
	}
	want := words(name)
	return len(want) > 0 && (slices.Equal(words(folder), want) || slices.Equal(words(bracketedEnd.ReplaceAllString(folder, "")), want))
}

// ArtistFolders lists the folders of a library holding present tracks of an artist's albums, those
// the compilation flag files under Various Artists among them.
func (s *Store) ArtistFolders(ctx context.Context, libraryID, artistID int64) ([]string, error) {
	const op = "store.ArtistFolders"
	paths, err := queryColumnTx[string](ctx, s.rdb(), `SELECT f.path FROM (SELECT item_id FROM track WHERE album_artist_id = ?1
			UNION SELECT t.item_id FROM track t WHERE t.artist_id = ?1 AND `+filedByFlag("t")+`
			UNION SELECT item_id FROM item_contributor WHERE artist_id = ?1 AND role = 'album_artist') t
		JOIN playable_item pi ON pi.id = t.item_id AND pi.state = 'present'
		JOIN item_file itf ON itf.item_id = pi.id JOIN file f ON f.id = itf.file_id AND +f.library_id = ?2`, artistID, libraryID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	for i, path := range paths {
		paths[i] = filepath.Dir(path)
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// artistNamed finds the artist a name files under, by its match key or a fold of it, 0 for
// none.
func (s *Store) artistNamed(ctx context.Context, name string) (int64, error) {
	key := identity.NameKey(name)
	if key == "" {
		return 0, nil
	}
	var id int64
	err := s.rdb().QueryRowContext(ctx, `SELECT id FROM (
			SELECT a.id, 0 AS rank FROM artist a WHERE a.match_key = ?1
			UNION ALL
			SELECT a.id, 1 FROM entity_fold ef JOIN artist a ON a.pid = ef.entity_pid
			WHERE ef.entity_type = 'artist' AND ef.key = ?1)
		ORDER BY rank LIMIT 1`, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// folderPictureHeld is true when an artist's role still holds the picture a file in the
// artist's folder gave it, artist_folder_art read as o.
const folderPictureHeld = `EXISTS (SELECT 1 FROM art_map am WHERE am.entity_type = 'artist' AND am.entity_id = o.artist_id
	AND am.role = o.role AND am.source = 'sidecar' AND am.source_hash = o.hash)`

// ArtistPictureFiles lists the files under a folder of a library that gave an artist a
// picture, by path. The artist may hold another since (ArtistArtSlots says).
func (s *Store) ArtistPictureFiles(ctx context.Context, libraryID int64, under string) ([]model.ArtistPictureFile, error) {
	const op = "store.ArtistPictureFiles"
	where, args := "", []any{libraryID}
	if under != "" {
		lo := []byte(under + string(filepath.Separator))
		where, args = " AND o.rel_path >= ? AND o.rel_path < ?", append(args, lo, prefixUpperBound(lo))
	}
	rows, err := s.rdb().QueryContext(ctx, `SELECT o.artist_id, o.rel_path FROM artist_folder_art o
		WHERE o.library_id = ?`+where+` ORDER BY o.rel_path`, args...)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.ArtistPictureFile
	for rows.Next() {
		var f model.ArtistPictureFile
		var rel []byte
		if err := rows.Scan(&f.ArtistID, &rel); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		f.RelPath = string(rel)
		out = append(out, f)
	}
	return out, waxerr.Wrap(waxerr.CodeIO, op, rows.Err())
}

// folderPictureYields reports whether a picture from source gives way to one in the
// artist's folder: any but one a person chose. None at all reads as an empty source.
func folderPictureYields(source string) bool {
	switch model.ProvenanceSource(source) {
	case "", model.SourceSidecar, model.SourceEnrichment, model.SourceGenerated:
		return true
	}
	return false
}

// ArtistArtSlots reads the front and background roles of each artist.
func (s *Store) ArtistArtSlots(ctx context.Context, artistIDs []int64) (map[int64]map[model.ArtRole]model.ArtistArtSlot, error) {
	const op = "store.ArtistArtSlots"
	out := make(map[int64]map[model.ArtRole]model.ArtistArtSlot, len(artistIDs))
	err := chunkSlice(artistIDs, idBatchSize, func(batch []int64) error {
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := s.rdb().QueryContext(ctx, `SELECT a.id, r.role, COALESCE(am.source, ''),
				EXISTS (SELECT 1 FROM entity_curation ec WHERE ec.entity_type = 'artist' AND ec.entity_id = a.id
					AND ec.locked = 1 AND ec.field IN ('art', 'art.' || r.role)),
				o.artist_id IS NOT NULL AND `+folderPictureHeld+`,
				COALESCE(o.library_id, 0), COALESCE(o.rel_path, x''), COALESCE(o.size, 0), COALESCE(o.mtime_ns, 0)
			FROM artist a CROSS JOIN (SELECT 'front' AS role UNION ALL SELECT 'background') r
			LEFT JOIN art_map am ON am.entity_type = 'artist' AND am.entity_id = a.id AND am.role = r.role
			LEFT JOIN artist_folder_art o ON o.artist_id = a.id AND o.role = r.role
			WHERE a.id IN `+placeholders(len(batch)), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var role, source string
			var locked, held bool
			var f model.ArtistFolderFile
			var rel []byte
			if err := rows.Scan(&id, &role, &source, &locked, &held, &f.LibraryID, &rel, &f.Size, &f.MTimeNS); err != nil {
				return err
			}
			slot := model.ArtistArtSlot{Open: !locked && folderPictureYields(source)}
			if held {
				f.RelPath = string(rel)
				slot.From = &f
			}
			if out[id] == nil {
				out[id] = map[model.ArtRole]model.ArtistArtSlot{}
			}
			out[id][model.ArtRole(role)] = slot
		}
		return rows.Err()
	})
	return out, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// SetArtistFolderArt gives an artist the picture of a file in the artist's folder and
// reports whether the picture changed. It replaces one enrichment fetched, a generated one
// or an earlier file's; a role a lock holds, or with a picture a person chose in it, is left
// as it is. An artist gone since is no error.
func (s *Store) SetArtistFolderArt(ctx context.Context, in model.ArtistFolderArtInput) (bool, error) {
	const op = "store.SetArtistFolderArt"
	pic, err := s.examineArt(ctx, in.Image)
	if err != nil {
		return false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if !pic.present() || in.Role != model.ArtRoleFront && in.Role != model.ArtRoleBackground {
		return false, waxerr.New(waxerr.CodeInvalid, op, "an artist's folder gives a picture for the front or the background")
	}
	changed := false
	err = s.writeAliveTx(ctx, op, "artist", in.ArtistID, func(tx *sql.Tx) error {
		open, source, hash, err := artistRoleTx(ctx, tx, in.ArtistID, in.Role)
		if err != nil || !open {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if changed = hash != pic.img.Hash; changed || source != string(model.SourceSidecar) {
			if _, err := setEntityArtRoleTx(ctx, tx, string(model.ArtArtist), in.ArtistID, string(in.Role), pic); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO artist_folder_art(artist_id, role, library_id, rel_path, size, mtime_ns, hash)
			VALUES (?,?,?,?,?,?,?) ON CONFLICT(artist_id, role) DO UPDATE SET library_id = excluded.library_id,
				rel_path = excluded.rel_path, size = excluded.size, mtime_ns = excluded.mtime_ns, hash = excluded.hash`,
			in.ArtistID, string(in.Role), in.File.LibraryID, []byte(in.File.RelPath), in.File.Size, in.File.MTimeNS, pic.img.Hash); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !changed {
			return nil
		}
		return appendArtistUpdateTx(ctx, tx, in.ArtistID)
	})
	return changed && err == nil, err
}

// ClearArtistFolderArt takes back the picture a file in the artist's folder gave a role and
// reopens that role's art lookup, reporting whether it did. A role a lock holds keeps the
// picture, and one that holds another keeps that.
func (s *Store) ClearArtistFolderArt(ctx context.Context, artistID int64, role model.ArtRole) (bool, error) {
	const op = "store.ClearArtistFolderArt"
	cleared := false
	err := s.writeAliveTx(ctx, op, "artist", artistID, func(tx *sql.Tx) (err error) {
		if cleared, err = clearFolderRoleTx(ctx, tx, artistID, role); err != nil || !cleared {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendArtistUpdateTx(ctx, tx, artistID)
	})
	return cleared && err == nil, err
}

// clearFolderRoleTx is ClearArtistFolderArt within a write, the artist's own delta left to
// the caller.
func clearFolderRoleTx(ctx context.Context, tx *sql.Tx, artistID int64, role model.ArtRole) (cleared bool, err error) {
	open, _, _, err := artistRoleTx(ctx, tx, artistID, role)
	if err != nil || !open {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artist_folder_art o WHERE o.artist_id = ? AND o.role = ? AND `+
		folderPictureHeld+`)`, artistID, string(role)).Scan(&cleared); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM artist_folder_art WHERE artist_id = ? AND role = ?", artistID, string(role)); err != nil || !cleared {
		return false, err
	}
	if _, err := setEntityArtRoleTx(ctx, tx, string(model.ArtArtist), artistID, string(role), examinedArt{}); err != nil {
		return false, err
	}
	return true, deleteArtBackfillHalfTx(ctx, tx, model.ArtArtist, artistID, role)
}

// leaveFolderArtTx takes back the pictures an artist's folder gave, in the roles no lock
// holds, for an edit that credits all of the artist's songs to somebody else: the folder is
// not theirs. The artist's own delta is the caller's.
func leaveFolderArtTx(ctx context.Context, tx *sql.Tx, artistID int64) error {
	for _, role := range []model.ArtRole{model.ArtRoleFront, model.ArtRoleBackground} {
		if _, err := clearFolderRoleTx(ctx, tx, artistID, role); err != nil {
			return err
		}
	}
	return nil
}

// dropLibraryFolderArtTx takes back the pictures that came from the folders of a library
// about to go, since no scan will look at them again.
func dropLibraryFolderArtTx(ctx context.Context, tx *sql.Tx, libraryID int64) error {
	artists, err := queryInt64sTx(ctx, tx, "SELECT DISTINCT artist_id FROM artist_folder_art WHERE library_id = ? ORDER BY artist_id", libraryID)
	if err != nil {
		return err
	}
	for _, id := range artists {
		roles, err := queryColumnTx[string](ctx, tx, "SELECT role FROM artist_folder_art WHERE artist_id = ? AND library_id = ?", id, libraryID)
		if err != nil {
			return err
		}
		moved := false
		for _, role := range roles {
			cleared, err := clearFolderRoleTx(ctx, tx, id, model.ArtRole(role))
			if err != nil {
				return err
			}
			moved = moved || cleared
		}
		if moved {
			if err := appendArtistUpdateTx(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// artistRoleTx reads one art role of an artist: whether a picture in the artist's folder may
// take it, and the source and hash of the picture in it, empty for none.
func artistRoleTx(ctx context.Context, tx *sql.Tx, artistID int64, role model.ArtRole) (open bool, source, hash string, err error) {
	err = tx.QueryRowContext(ctx, "SELECT source, source_hash FROM art_map WHERE entity_type = 'artist' AND entity_id = ? AND role = ?",
		artistID, string(role)).Scan(&source, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, "", "", err
	}
	locked, err := artFillBlockedTx(ctx, tx, model.ArtArtist, artistID, role)
	return !locked && folderPictureYields(source), source, hash, err
}

func appendArtistUpdateTx(ctx context.Context, tx *sql.Tx, artistID int64) error {
	var pid string
	if err := tx.QueryRowContext(ctx, "SELECT pid FROM artist WHERE id = ?", artistID).Scan(&pid); err != nil {
		return err
	}
	return appendChange(ctx, tx, "artist", model.PID(pid), model.OpUpdate)
}

// repointArtistFolderArtTx moves the files a merged artist's pictures came from to the
// survivor, for the roles where the survivor has none of its own, ahead of the pictures
// (repointArtMap). The rest go with the loser's row. A file whose picture a role no longer
// holds says nothing, so it is not left to stand in the other's way.
func repointArtistFolderArtTx(ctx context.Context, tx *sql.Tx, sid, lid int64) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM artist_folder_art AS o WHERE o.artist_id IN (?, ?) AND NOT "+folderPictureHeld, sid, lid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE OR IGNORE artist_folder_art SET artist_id = ? WHERE artist_id = ?", sid, lid)
	return err
}
