package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file says whose album a track is on that has the compilation flag and names no album artist.
// iTunes writes the flag into a compilation and into one artist's best-of alike, and only the other
// songs tell which it is: where all of those are by one artist, alone or ahead of others ("Prince & The
// Revolution"), the album is that artist's, and Various Artists' otherwise. track.own_compilation holds the
// answer, with the artist in album_artist_id, and everything that files a track reads it
// there (ofVariousArtists, filedByFlag).
//
// A song is filed by a guess (ownCompilationTx), and once a write has every song where it goes the
// albums it touched are judged (settleCompilationsTx). The songs of one judged otherwise are filed anew
// together, as an edit of the flag on all of them would: the album is renamed in place, with its pid, its
// star and its cover.
//
// An album keyed by its names is judged with every other of its title and folder, and one keyed by a
// release or a release group by itself. A song somebody put on the album has no say, and keeps the
// answer it had.

// flaggedTrack is true of a track, aliased t, that is filed by what this file says of it.
var flaggedTrack = `(t.compilation = 1 AND ` + statesNoAlbumArtist("t") + `)`

// variousArtistID is the row of Various Artists (identity.VariousArtists, by its key), by whatever name they
// go now, NULL for none.
const variousArtistID = `COALESCE((SELECT id FROM artist WHERE match_key = 'various artists'),
	(SELECT va.id FROM entity_fold vf JOIN artist va ON va.pid = vf.entity_pid WHERE vf.entity_type = 'artist' AND vf.key = 'various artists'))`

// saysVarious is true of a track t whose album artist is Various Artists.
var saysVarious = `(t.album_artist_id = ` + variousArtistID + ` AND NOT ` + statesNoAlbumArtist("t") + `)`

// judgedTracks reads the tracks that say whose the albums of a bound id array are.
var judgedTracks = `FROM track t ` + liveMembers + ` WHERE t.album_id IN ` + inArray + ` AND t.album_held = 0 AND ` + flaggedTrack

// placeOf is the title and the folder of the key of an album that is keyed by its names, aliased al, as
// the index album_place has it.
func placeOf(al string) string {
	return "substr(" + al + ".match_key, instr(" + al + ".match_key, char(31)))"
}

// keyPlace is placeOf of an album key, "" for one that is made of an id.
func keyPlace(key string) string {
	if i := strings.IndexByte(key, 0x1f); i >= 0 && identity.KeyTitle(key) != "" {
		return key[i:]
	}
	return ""
}

// filedAs is how a flagged track that names no album artist is filed: own on one artist's best-of, whose name
// is artist where it is not the track's first (model.Track.CompilationArtist), and otherwise under Various
// Artists.
type filedAs struct {
	own    bool
	artist string
}

// file has a track filed so.
func (f filedAs) file(tr *model.Track) {
	tr.OwnCompilation, tr.CompilationArtist = f.own, f.artist
}

// judgedSet is the albums with flagged songs that are judged together: those at a place (keyPlace), or the one
// that is keyed by an id.
type judgedSet struct {
	albums []int64
	place  string
}

// judgedAlbumsQ reads the albums of the title and folder bound that have a flagged song. It asks each of
// them, as a folder can hold many of one title and few have any.
var judgedAlbumsQ = `SELECT al.id FROM album al WHERE al.match_key LIKE 'al:rg:%' AND ` + placeOf("al") + ` = ?
	AND EXISTS (SELECT 1 FROM track t WHERE t.album_id = al.id AND t.compilation = 1) ORDER BY al.id`

// judgedSetsTx reads what judges the albums touched, and those at places.
func judgedSetsTx(ctx context.Context, tx *sql.Tx, touched []int64, places map[string]bool) ([]judgedSet, error) {
	places = maps.Clone(places)
	if places == nil {
		places = map[string]bool{}
	}
	var alone []int64
	err := chunkSlice(touched, idBatchSize, func(chunk []int64) error {
		return queryEach(ctx, tx, "SELECT al.id, al.match_key FROM album al WHERE al.id IN "+inArray+" ORDER BY al.id", []any{idArray(chunk)}, func(scan func(...any) error) error {
			var id int64
			var key string
			if err := scan(&id, &key); err != nil {
				return err
			}
			if place := keyPlace(key); place != "" {
				places[place] = true
			} else {
				alone = append(alone, id)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	var out []judgedSet
	for _, place := range slices.Sorted(maps.Keys(places)) {
		albums, err := queryInt64sTx(ctx, tx, judgedAlbumsQ, place)
		if err != nil {
			return nil, err
		}
		if len(albums) > 0 {
			out = append(out, judgedSet{albums, place})
		}
	}
	for _, id := range alone {
		out = append(out, judgedSet{albums: []int64{id}})
	}
	return out, nil
}

// besideQ reports whether a song of one of the albums bound but the item bound is filed under Various
// Artists, or whether a flagged one there, or on an album of the title and folder bound, is by another
// artist than the one bound.
var besideQ = `SELECT EXISTS(SELECT 1 FROM track t ` + liveMembers + ` WHERE t.album_id IN ` + inArray + ` AND t.album_held = 0 AND t.item_id <> ?2
			AND (` + filedByFlag("t") + ` OR ` + saysVarious + ` OR ` + flaggedTrack + ` AND COALESCE(t.artist_id, 0) <> ?3))
		OR EXISTS(SELECT 1 FROM album al JOIN track t ON t.album_id = al.id ` + liveMembers + ` WHERE ` + placeOf("al") + ` = ?4 AND al.match_key LIKE 'al:rg:%'
			AND t.album_held = 0 AND t.item_id <> ?2 AND ` + flaggedTrack + ` AND COALESCE(t.artist_id, 0) <> ?3)`

// ownCompilationTx guesses how a flagged track at place naming no album artist is filed. One that is on an
// album of that title stays as it is there. Any other is its first artist's where its names as theirs lead to
// other songs of theirs, and otherwise unless a song is filed under Various Artists on the album it joins as
// one of theirs, or a flagged one beside it is by somebody else.
func ownCompilationTx(ctx context.Context, tx *sql.Tx, itemID int64, tr model.Track, place trackPlace) (filedAs, error) {
	own, none := filedAs{own: true}, filedAs{}
	if own.file(&tr); !filedByItsFlag(tr) || ofVariousArtists(tr) {
		return none, nil
	}
	performer, err := artistOfNameTx(ctx, tx, ownPerformer(tr))
	if err != nil {
		return none, err
	}
	var on int64
	var title string
	var stands bool
	as := own
	err = tx.QueryRowContext(ctx, `SELECT al.id, al.title, t.own_compilation = 1 AND t.artist_id = ?,
			COALESCE((SELECT a.name FROM artist a WHERE a.id = t.album_artist_id AND a.id <> t.artist_id), '')
		FROM track t JOIN album al ON al.id = t.album_id WHERE t.item_id = ?`, performer, itemID).Scan(&on, &title, &stands, &as.artist)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return none, err
	}
	if identity.TitleKey(title) != identity.TitleKey(tr.Album) {
		on, stands = 0, false
	}
	if stands {
		return as, nil
	}
	var others bool
	if err := tx.QueryRowContext(ctx, besideQ, idArray([]int64{on}), itemID, performer, "").Scan(&others); err != nil || others {
		return none, err
	}
	const rungs = onGroup | onKey | onFold | onSpelling | onID
	keys, err := albumChainKeys(ctx, tx, tr, place)
	if err != nil {
		return none, err
	}
	if keys.album == "" {
		return own, nil
	}
	led, _, err := albumLedTx(ctx, tx, quietLog, keys, 0, rungs)
	if err != nil {
		return none, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 "+judgedTracks+" AND t.item_id <> ? AND t.own_compilation = 1 AND t.artist_id = ?)",
		idArray([]int64{led.id}), itemID, performer).Scan(&stands); err != nil {
		return none, err
	}
	if stands {
		return own, nil
	}
	none.file(&tr)
	if keys, err = albumChainKeys(ctx, tx, tr, place); err != nil {
		return none, err
	}
	if led, _, err = albumLedTx(ctx, tx, quietLog, keys, 0, rungs); err != nil {
		return none, err
	}
	if err := tx.QueryRowContext(ctx, besideQ, idArray([]int64{led.id}), itemID, performer, keyPlace(keys.album)).Scan(&others); err != nil || others {
		return none, err
	}
	return own, nil
}

// artistOfNameTx finds the artist a name files under, 0 for none.
func artistOfNameTx(ctx context.Context, tx *sql.Tx, name string) (int64, error) {
	artist, err := entityByKeyTx(ctx, tx, model.MergeArtist, identity.NameKey(name), 0)
	if err == nil && artist.id == 0 {
		artist, err = entityByFoldTx(ctx, tx, model.MergeArtist, identity.NameKey(name), 0)
	}
	return artist.id, err
}

// ownAfterTx says how a track is filed with the values an edit leaves it: as it was where the flag had a
// part in that before (flagged), and by a guess where it has from now on.
func ownAfterTx(ctx context.Context, tx *sql.Tx, itemID int64, flagged bool, now model.Track, place trackPlace) (filedAs, error) {
	switch {
	case !filedByItsFlag(now):
		return filedAs{}, nil
	case flagged:
		return filedAs{now.OwnCompilation, now.CompilationArtist}, nil
	}
	return ownCompilationTx(ctx, tx, itemID, now, place)
}

// settleFiledTx is maintainRollupsTx for the end of a write that may have filed songs elsewhere.
func settleFiledTx(ctx context.Context, tx *sql.Tx, log logger, affected *affectedRollups, now int64) error {
	if _, err := settleCompilationsTx(ctx, tx, log, affected); err != nil {
		return err
	}
	return maintainRollupsTx(ctx, tx, affected, now)
}

// judgedOfTx is the albums to judge after others were merged into the entity pid: an album itself, and for
// an artist, who the songs of two are by now, those with a flagged song of theirs or a song filed under them.
func judgedOfTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, pid model.PID) (*affectedRollups, error) {
	affected := newAffectedRollups()
	q := ""
	switch et {
	case model.MergeAlbum:
		q = "SELECT id FROM album WHERE pid = ?"
	case model.MergeArtist:
		q = `SELECT t.album_id FROM artist a JOIN track t ON t.artist_id = a.id WHERE a.pid = ?1 AND t.compilation = 1 AND t.album_id IS NOT NULL
			UNION SELECT t.album_id FROM artist a JOIN track t ON t.album_artist_id = a.id WHERE a.pid = ?1 AND t.album_id IS NOT NULL`
	default:
		return affected, nil
	}
	albums, err := queryInt64sTx(ctx, tx, q, string(pid))
	for _, id := range albums {
		affected.albums[id] = true
	}
	return affected, err
}

// settleCompilationsTx judges the albums a write touched, files the songs anew of those that are not as
// they are filed, and returns how many songs that is. It is for the end of a write, when every song it
// moves is where it goes.
func settleCompilationsTx(ctx context.Context, tx *sql.Tx, log logger, affected *affectedRollups) (int, error) {
	filed := map[int64]bool{}
	// Songs filed anew can come to an album that a fold holds them on, and make another of that in turn. A
	// few rounds settle any such chain, and db verify names what would be left.
	for range 4 {
		sets, err := judgedSetsTx(ctx, tx, slices.Sorted(maps.Keys(affected.albums)), affected.places)
		if err != nil {
			return len(filed), err
		}
		again := false
		for _, set := range sets {
			of, differ, err := judgeTx(ctx, tx, set)
			if err != nil {
				return len(filed), err
			}
			if len(differ) == 0 {
				continue
			}
			again = true
			for _, song := range differ {
				filed[song] = true
			}
			if err := fileAnewTx(ctx, tx, log, set.albums, differ, of, affected); err != nil {
				return len(filed), err
			}
		}
		if !again {
			break
		}
	}
	return len(filed), nil
}

// everyJudgedSetTx is judgedSetsTx for every album there is.
func everyJudgedSetTx(ctx context.Context, tx *sql.Tx) ([]judgedSet, error) {
	albums, err := queryInt64sTx(ctx, tx, "SELECT DISTINCT album_id FROM track WHERE compilation = 1 AND album_id IS NOT NULL")
	if err != nil {
		return nil, err
	}
	return judgedSetsTx(ctx, tx, albums, nil)
}

// refileCompilationsTx is settleCompilationsTx for every album there is.
func refileCompilationsTx(ctx context.Context, tx *sql.Tx, log logger) (int, error) {
	affected := newAffectedRollups()
	sets, err := everyJudgedSetTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	for _, set := range sets {
		for _, id := range set.albums {
			affected.albums[id] = true
		}
	}
	filed, err := settleCompilationsTx(ctx, tx, log, affected)
	if err != nil || filed == 0 {
		return filed, err
	}
	return filed, maintainRollupsTx(ctx, tx, affected, nowNS())
}

// compilationDrift counts the songs that settleCompilationsTx would file anew.
func (s *Store) compilationDrift(ctx context.Context) (int, error) {
	tx, err := s.rdb().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	sets, err := everyJudgedSetTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, set := range sets {
		_, differ, err := judgeTx(ctx, tx, set)
		if err != nil {
			return 0, err
		}
		n += len(differ)
	}
	return n, nil
}

// flaggedEndQ reads the artist, 0 for none, and the credit of the first or the last by artist of an album's
// flagged songs that are filed the way bound.
func flaggedEndQ(order string) string {
	return `SELECT COALESCE(t.artist_id, 0), t.artist FROM track t ` + liveMembers + ` WHERE t.album_id = ? AND t.own_compilation = ? AND t.album_held = 0
		AND ` + flaggedTrack + ` ORDER BY t.artist_id ` + order + ` LIMIT 1`
}

// credited is a credit of a song: its first artist, 0 for none, and the text.
type credited struct {
	artist int64
	text   string
}

// by reports whether the credit is that of artist, who files under keys, alone or ahead of others.
func (c credited) by(artist int64, keys map[string]bool) bool {
	return c.artist == artist || identity.CreditBegins(c.text, keys)
}

// judgeTx says whose best-of the flagged songs of a set are, 0 for a compilation, and which of them are filed
// otherwise. They are all by one artist who has one of them alone, the others going on from the name if
// they do not stop at it. A song that states Various Artists is somebody else's.
func judgeTx(ctx context.Context, tx *sql.Tx, set judgedSet) (of int64, differ []int64, err error) {
	var ends []credited
	var filed [2]bool // some under Various Artists, some on a best-of
	for _, album := range set.albums {
		for way := range filed {
			for _, order := range []string{"", "DESC"} {
				var c credited
				err := tx.QueryRowContext(ctx, flaggedEndQ(order), album, way).Scan(&c.artist, &c.text)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					return 0, nil, err
				}
				filed[way], ends = true, append(ends, c)
			}
		}
	}
	if len(ends) == 0 {
		return 0, nil, nil
	}
	list := idArray(set.albums)
	if of, err = bestOfTx(ctx, tx, ends, list); err != nil {
		return 0, nil, err
	}
	if of != 0 {
		where, at := "al.id IN "+inArray, any(list)
		if set.place != "" {
			where, at = "al.match_key LIKE 'al:rg:%' AND "+placeOf("al")+" = ?", set.place
		}
		var says bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM album al JOIN track t ON t.album_id = al.id "+liveMembers+" WHERE "+where+
			" AND t.album_held = 0 AND "+saysVarious+")", at).Scan(&says); err != nil {
			return 0, nil, err
		}
		if says {
			of = 0
		}
	}
	amiss := filed[1]
	if of != 0 {
		// What the index holds answers for a best-of that is filed as one.
		if amiss = filed[0]; !amiss {
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM track t WHERE t.album_id IN "+inArray+" AND t.compilation = 1 AND t.own_compilation = 1 AND t.album_artist_id IS NOT ?)",
				list, of).Scan(&amiss); err != nil {
				return 0, nil, err
			}
		}
	}
	if !amiss {
		return of, nil, nil
	}
	differ, err = queryInt64sTx(ctx, tx, "SELECT t.item_id "+judgedTracks+" AND (t.own_compilation <> ? OR ? AND t.album_artist_id IS NOT ?) ORDER BY t.item_id",
		list, of != 0, of != 0, of)
	return of, differ, err
}

// bestOfTx finds the artist that the flagged songs of the albums list are all by, 0 for none, from the first
// and the last of each way they are filed (ends): those differ where the songs do, and most often end it.
func bestOfTx(ctx context.Context, tx *sql.Tx, ends []credited, list string) (int64, error) {
	if slices.ContainsFunc(ends, func(c credited) bool { return c.artist == 0 }) {
		return 0, nil
	}
	if !slices.ContainsFunc(ends, func(c credited) bool { return c.artist != ends[0].artist }) {
		return ends[0].artist, nil
	}
	var songs []credited
	// Whoever they are all by begins the first of them.
	for _, name := range identity.CreditFirsts(ends[0].text) {
		artist, err := artistOfNameTx(ctx, tx, name)
		if err != nil {
			return 0, err
		}
		if artist == 0 {
			continue
		}
		keys, err := artistKeysTx(ctx, tx, artist)
		if err != nil {
			return 0, err
		}
		others := func(c credited) bool { return !c.by(artist, keys) }
		if slices.ContainsFunc(ends, others) {
			continue
		}
		if songs == nil {
			if err := queryEach(ctx, tx, "SELECT DISTINCT COALESCE(t.artist_id, 0), t.artist "+judgedTracks, []any{list}, func(scan func(...any) error) error {
				var c credited
				err := scan(&c.artist, &c.text)
				songs = append(songs, c)
				return err
			}); err != nil {
				return 0, err
			}
		}
		if !slices.ContainsFunc(songs, others) && slices.ContainsFunc(songs, func(c credited) bool { return c.artist == artist }) {
			return artist, nil
		}
	}
	return 0, nil
}

// artistKeysTx reads the keys an artist files under, its own and those merged into it.
func artistKeysTx(ctx context.Context, tx *sql.Tx, artist int64) (map[string]bool, error) {
	list, err := queryColumnTx[string](ctx, tx, `SELECT match_key FROM artist WHERE id = ?1
		UNION SELECT f.key FROM entity_fold f JOIN artist a ON a.pid = f.entity_pid WHERE f.entity_type = 'artist' AND a.id = ?1`, artist)
	keys := make(map[string]bool, len(list))
	for _, key := range list {
		keys[key] = true
	}
	return keys, err
}

// StatedBestOf reports whether an item, a flagged track that states an album artist, is of a best-of of that
// artist's: every flagged track of its title and folder is by them and says so or is filed so. One of
// somebody's mix of other people's songs is not, nor one of a compilation whose files each state their own
// artist.
func (s *Store) StatedBestOf(ctx context.Context, itemPID model.PID) (bool, error) {
	const op = "store.StatedBestOf"
	tx, err := s.rdb().BeginTx(ctx, nil)
	if err != nil {
		return false, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer func() { _ = tx.Rollback() }()
	best, err := statedBestOfTx(ctx, tx, itemPID)
	return best, waxerr.Wrap(waxerr.CodeIO, op, err)
}

func statedBestOfTx(ctx context.Context, tx *sql.Tx, itemPID model.PID) (bool, error) {
	var album, artist int64
	err := tx.QueryRowContext(ctx, "SELECT t.album_id, t.album_artist_id FROM track t JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ? AND t.album_id IS NOT NULL AND t.album_artist_id IS NOT NULL",
		string(itemPID)).Scan(&album, &artist)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if various, err := artistOfNameTx(ctx, tx, identity.VariousArtists); err != nil || artist == various {
		return false, err
	}
	keys, err := artistKeysTx(ctx, tx, artist)
	if err != nil {
		return false, err
	}
	sets, err := judgedSetsTx(ctx, tx, []int64{album}, nil)
	if err != nil || len(sets) == 0 {
		return false, err
	}
	best := true
	err = queryEach(ctx, tx, "SELECT DISTINCT COALESCE(t.artist_id, 0), t.artist, COALESCE(t.album_artist_id, 0) FROM track t "+liveMembers+" WHERE t.album_id IN "+inArray+
		" AND t.album_held = 0 AND t.compilation = 1", []any{idArray(sets[0].albums)}, func(scan func(...any) error) error {
		var c credited
		var under int64
		err := scan(&c.artist, &c.text, &under)
		best = best && under == artist && c.by(artist, keys)
		return err
	})
	return best, err
}

// fileAnewTx files the songs differ of albums, which are judged together, as the best-of of the artist of, or
// with 0 under Various Artists. It is one edit of them all, in which the other flagged songs there have a part that
// changes nothing, as have those that a merge or a person put on their albums: an album goes along with
// every one of its songs, and is left only to songs of its own that state no flag.
func fileAnewTx(ctx context.Context, tx *sql.Tx, log logger, albums, differ []int64, of int64, affected *affectedRollups) error {
	const op = "store.settleCompilations"
	var name string
	if of != 0 {
		if err := tx.QueryRowContext(ctx, "SELECT name FROM artist WHERE id = ?", of).Scan(&name); err != nil {
			return err
		}
	}
	var flagged []int64
	as := map[int64]filedAs{}
	if err := queryEach(ctx, tx, "SELECT t.item_id, COALESCE(t.artist_id, 0) "+judgedTracks+" ORDER BY t.item_id", []any{idArray(albums)}, func(scan func(...any) error) error {
		var song, artist int64
		if err := scan(&song, &artist); err != nil {
			return err
		}
		f := filedAs{own: of != 0}
		if artist != of {
			f.artist = name
		}
		flagged, as[song] = append(flagged, song), f
		return nil
	}); err != nil {
		return err
	}
	left, err := queryInt64sTx(ctx, tx, "SELECT DISTINCT album_id FROM track WHERE item_id IN "+inArray+" ORDER BY album_id", idArray(differ))
	if err != nil {
		return err
	}
	var entries []editEntry
	with := func(songs []int64) {
		for _, song := range songs {
			entries = append(entries, editEntry{itemID: song, kind: string(model.KindTrack), filed: new(as[song])})
		}
	}
	with(flagged)
	named := slices.Clone(flagged)
	for _, album := range left {
		others, err := queryInt64sTx(ctx, tx, "SELECT t.item_id FROM track t "+liveMembers+" WHERE t.album_id = ? AND t.album_held = 0 AND NOT "+flaggedTrack+" ORDER BY t.item_id", album)
		if err != nil {
			return err
		}
		stays := false // it has songs of its own that are not judged
		var joined []int64
		for _, song := range others {
			tr, _, place, err := loadTrackForEditTx(ctx, tx, song)
			if err != nil {
				return err
			}
			f, err := filingTx(ctx, tx, song, tr, place)
			if err != nil {
				return err
			}
			if f.folded {
				joined = append(joined, song)
			} else {
				stays = true
			}
		}
		if stays {
			continue
		}
		taken, err := takeKeyHolderInTx(ctx, tx, album, differ, as)
		if err != nil {
			return err
		}
		joined = append(joined, taken...)
		with(joined)
		named = append(named, joined...)
		guests, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM track WHERE album_id = ? AND album_held = 1", album)
		if err != nil {
			return err
		}
		named = append(named, guests...)
	}
	for i := range entries {
		entries[i].named = named
	}
	if err := renameEntitiesForEditsTx(ctx, tx, log, entries, nil, nil, mergeByItems, affected, op); err != nil {
		return err
	}
	for _, e := range entries {
		if !slices.Contains(differ, e.itemID) {
			continue
		}
		tr, _, place, err := loadTrackForEditTx(ctx, tx, e.itemID)
		if err != nil {
			return err
		}
		as[e.itemID].file(&tr)
		if err := refileTrackTx(ctx, tx, log, e.itemID, *e.was, tr, place, named, affected); err != nil {
			return err
		}
		if err := appendItemUpdateTx(ctx, tx, e.itemID); err != nil {
			return err
		}
	}
	return nil
}

// takeKeyHolderInTx merges into an album that is about to go by another artist's name the one that has
// that name in its place, where it is the lesser of the two (destinationStandsTx), as one is that the
// write has just made for the first song to come under it. It returns the songs that brings which are not
// judged.
func takeKeyHolderInTx(ctx context.Context, tx *sql.Tx, album int64, differ []int64, as map[int64]filedAs) ([]int64, error) {
	al, err := loadRekeyAlbumTx(ctx, tx, album)
	if err != nil || al == nil {
		return nil, err
	}
	songs, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM track WHERE album_id = ? AND item_id IN "+inArray+" ORDER BY item_id LIMIT 1", album, idArray(differ))
	if err != nil || len(songs) == 0 {
		return nil, err
	}
	tr, _, _, err := loadTrackForEditTx(ctx, tx, songs[0])
	if err != nil {
		return nil, err
	}
	as[songs[0]].file(&tr)
	holder, err := entityByKeyTx(ctx, tx, model.MergeAlbum, identity.RekeyArtist(al.key, identity.NameKey(anchorCredit(tr))), album)
	if err != nil || holder.id == 0 {
		return nil, err
	}
	to, err := loadRekeyAlbumTx(ctx, tx, holder.id)
	if err != nil || to == nil || mbidsConflict(al.mbid, to.mbid) {
		return nil, err
	}
	if stands, err := destinationStandsTx(ctx, tx, model.MergeAlbum, holder.id, album); err != nil || stands {
		return nil, err
	}
	brought, err := queryInt64sTx(ctx, tx, "SELECT t.item_id FROM track t "+liveMembers+" WHERE t.album_id = ? AND t.album_held = 0 AND NOT "+flaggedTrack+" ORDER BY t.item_id", holder.id)
	if err != nil {
		return nil, err
	}
	_, err = mergeEntityTx(ctx, tx, model.MergeAlbum, string(model.MergeAlbum), model.PID(al.pid), holder.pid, mergeByEntity)
	return brought, err
}
