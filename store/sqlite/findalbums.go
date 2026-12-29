package sqlite

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

// The statements FindAlbums runs, each over one JSON array of what it looks up, answering with the
// place in that array, the album and its pid. A key has a separator behind each of its parts
// (identity.AlbumKey), so those of one title or one group are the range from it to the next character.
// The CROSS JOINs keep the array outermost: SQLite would rather read every fold of a type.
const (
	albumsByReleaseQ = `SELECT k.key, al.id, al.pid FROM json_each(?1) k CROSS JOIN album al ON al.match_key = 'mbid:' || k.value
		UNION SELECT k.key, al.id, al.pid FROM json_each(?1) k CROSS JOIN album al ON al.mbid = k.value
		UNION SELECT k.key, al.id, al.pid FROM json_each(?1) k CROSS JOIN entity_fold f ON f.entity_type = 'album' AND f.key = 'mbid:' || k.value
			JOIN album al ON al.pid = f.entity_pid`

	// An album of songs that name the group and no release leaves a fold of the group's id where it
	// went to another group (foldGroupedTx).
	albumsByGroupQ = `WITH held(i, id) AS (
			SELECT k.key, rg.id FROM json_each(?1) k CROSS JOIN release_group rg ON rg.match_key = 'mbid:' || k.value
			UNION SELECT k.key, rg.id FROM json_each(?1) k CROSS JOIN release_group rg ON rg.mbid = k.value
			UNION SELECT k.key, rg.id FROM json_each(?1) k CROSS JOIN entity_fold f ON f.entity_type = 'release_group' AND f.key = 'mbid:' || k.value
				JOIN release_group rg ON rg.pid = f.entity_pid)
		SELECT h.i, al.id, al.pid FROM held h JOIN album al ON al.release_group_id = h.id
		UNION SELECT k.key, al.id, al.pid FROM json_each(?1) k CROSS JOIN entity_fold f ON f.entity_type = 'album'
				AND f.key > 'al:mbid:' || k.value || char(31) AND f.key < 'al:mbid:' || k.value || ' '
			JOIN album al ON al.pid = f.entity_pid`

	albumsByKeyQ = `SELECT k.key, al.id, al.pid FROM json_each(?1) k
			CROSS JOIN album al ON al.match_key > 'al:' || k.value || char(31) AND al.match_key < 'al:' || k.value || ' '
		UNION SELECT k.key, al.id, al.pid FROM json_each(?1) k CROSS JOIN entity_fold f ON f.entity_type = 'album'
				AND f.key > 'al:' || k.value || char(31) AND f.key < 'al:' || k.value || ' '
			JOIN album al ON al.pid = f.entity_pid`

	albumsByTitleQ = `SELECT k.key, al.id, al.pid, al.title, al.album_artist, COALESCE(a.match_key, '')
		FROM json_each(?1) k CROSS JOIN album al ON al.title_joined_key = k.value
		LEFT JOIN release_group rg ON rg.id = al.release_group_id LEFT JOIN artist a ON a.id = rg.primary_artist_id`

	// The fold of an album keyed by its release id says nothing of its title but in its name. It is
	// looked up by the title's key, where albumsByTitleQ takes the joined one.
	albumsByFoldedTitleQ = `SELECT k.key, al.id, al.pid, f.name, al.album_artist, COALESCE(a.match_key, '')
		FROM entity_fold f CROSS JOIN json_each(?1) k ON k.value = wb_title_key(f.name) CROSS JOIN album al ON al.pid = f.entity_pid
		LEFT JOIN release_group rg ON rg.id = al.release_group_id LEFT JOIN artist a ON a.id = rg.primary_artist_id
		WHERE f.entity_type = 'album' AND f.key > 'mbid:' AND f.key < 'mbid;'`
)

// albumNames is what the names of an AlbumRef are looked up by: the artist's key and those of whom it
// can begin with (identity.CreditFirsts), the title's key and its joined key (joinedKey), and the key of the
// release group they make.
type albumNames struct {
	artist, title, joined, group string
	firsts                       []string
}

// albumNamesOf reads the names of a ref. ok is false for names no album is filed by.
func albumNamesOf(r read.AlbumRef) (albumNames, bool) {
	artist := identity.StatedAlbumArtist(r.AlbumArtist, nil)
	title := identity.AlbumTitle(r.Title, artist)
	n := albumNames{artist: identity.NameKey(artist), title: identity.TitleKey(title), joined: joinedKey(title)}
	n.group = identity.ReleaseGroupKey("", n.artist, title)
	for _, first := range identity.CreditFirsts(artist) {
		n.firsts = append(n.firsts, identity.NameKey(first))
	}
	return n, n.artist != "" && n.title != ""
}

// FindAlbums returns the albums that answer to each of refs, in the order asked, those of one ref in
// the order they were cataloged. An album with nothing left but deleted tracks is among them. A ref
// that names nothing finds nothing; one asking in two ways, or by a malformed id, is CodeInvalid.
//
// An id finds the album or the release group keyed by it, one holding it in its column alone, as a
// match leaves it, and one a merge folded it into. Names find an album in any folder by its key, or
// a fold of it, under every spelling the artist files under, and one by its title, or that of an
// identified album merged into it, whose credit is that artist, or that is
// filed under them. An album of no credit, its songs naming no album artist or deleted, is filed
// under the first they name, so a credit of several finds it by its first.
func (s *Store) FindAlbums(ctx context.Context, refs []read.AlbumRef) ([][]model.PID, error) {
	const op = "store.FindAlbums"
	var releases, groups, names []int // the refs asking each way
	ids := map[int]string{}
	asked := map[int]albumNames{}
	for i, r := range refs {
		release, group := normMBID(r.ReleaseID), normMBID(r.ReleaseGroupID)
		byName := r.AlbumArtist != "" || r.Title != ""
		switch {
		case release != "" && (group != "" || byName), group != "" && byName:
			return nil, waxerr.New(waxerr.CodeInvalid, op, "an album is asked for by a release id, by a release group id or by names, one at a time")
		case release+group != "" && !model.IsMBID(release+group):
			return nil, waxerr.New(waxerr.CodeInvalid, op, "not a MusicBrainz id: "+release+group)
		case release != "":
			releases, ids[i] = append(releases, i), release
		case group != "":
			groups, ids[i] = append(groups, i), group
		default:
			if n, ok := albumNamesOf(r); ok {
				names, asked[i] = append(names, i), n
			}
		}
	}
	found := make([]map[int64]model.PID, len(refs))
	add := func(ref int, id int64, pid model.PID) {
		if found[ref] == nil {
			found[ref] = map[int64]model.PID{}
		}
		found[ref][id] = pid
	}

	// One snapshot, since names take several statements.
	tx, err := s.rdb().BeginTx(ctx, nil)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer func() { _ = tx.Rollback() }()
	lookup := func(stmt string, of []int, values []string) error {
		return eachAsked(ctx, tx, stmt, values, func(scan func(...any) error) error {
			var at int
			var id int64
			var pid model.PID
			if err := scan(&at, &id, &pid); err != nil {
				return err
			}
			add(of[at], id, pid)
			return nil
		})
	}
	err = func() error {
		for _, by := range []struct {
			stmt string
			of   []int
		}{{albumsByReleaseQ, releases}, {albumsByGroupQ, groups}} {
			values := make([]string, len(by.of))
			for i, ref := range by.of {
				values[i] = ids[ref]
			}
			if err := lookup(by.stmt, by.of, values); err != nil {
				return err
			}
		}
		return findByNames(ctx, tx, names, asked, lookup, add)
	}()
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	out := make([][]model.PID, len(refs))
	for i, albums := range found {
		for _, id := range slices.Sorted(maps.Keys(albums)) {
			out[i] = append(out[i], albums[id])
		}
	}
	return out, nil
}

// findByNames is FindAlbums for the refs that give names.
func findByNames(ctx context.Context, q queryer, of []int, asked map[int]albumNames,
	lookup func(stmt string, of []int, values []string) error, add func(int, int64, model.PID)) error {
	type titled struct {
		ref           int
		id            int64
		pid           model.PID
		credit, filed string
	}
	var albums []titled
	joined, titles := make([]string, len(of)), make([]string, len(of))
	var credits []string
	for i, ref := range of {
		n := asked[ref]
		joined[i], titles[i], credits = n.joined, n.title, append(append(credits, n.artist), n.firsts...)
	}
	titledSo := func(scan func(...any) error) error {
		var at int
		var a titled
		var title, albumArtist string
		if err := scan(&at, &a.id, &a.pid, &title, &albumArtist, &a.filed); err != nil {
			return err
		}
		a.ref, a.credit = of[at], identity.NameKey(albumArtist)
		if identity.TitleKey(title) == asked[a.ref].title {
			albums, credits = append(albums, a), append(credits, a.credit)
		}
		return nil
	}
	if err := eachAsked(ctx, q, albumsByTitleQ, joined, titledSo); err != nil {
		return err
	}
	if err := eachAsked(ctx, q, albumsByFoldedTitleQ, titles, titledSo); err != nil {
		return err
	}
	read, err := readCredits(ctx, q, credits)
	if err != nil {
		return err
	}
	for _, a := range albums {
		n := asked[a.ref]
		artist := read[n.artist].own()
		if a.filed == artist || a.credit != "" && read[a.credit].own() == artist ||
			a.credit == "" && slices.ContainsFunc(n.firsts, func(f string) bool { return a.filed == read[f].own() }) {
			add(a.ref, a.id, a.pid)
		}
	}
	var keyOf []int
	var keys []string
	for _, ref := range of {
		n := asked[ref]
		for _, k := range append([]string{n.group}, read[n.artist].respell(n.group)...) {
			keyOf, keys = append(keyOf, ref), append(keys, k)
		}
	}
	return lookup(albumsByKeyQ, keyOf, keys)
}

// eachAsked runs one of the statements above over values, if any, handing each row to fn.
func eachAsked(ctx context.Context, q queryer, stmt string, values []string, fn func(scan func(...any) error) error) error {
	if len(values) == 0 {
		return nil
	}
	list, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return queryEach(ctx, q, stmt, []any{string(list)}, fn)
}
