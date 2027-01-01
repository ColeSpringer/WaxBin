package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// liveMembers joins a track (t) to its item (pi) when the item is not trashed. Trash
// archives an item and keeps its track row for a restore, so a trashed track is no part of
// the album it was on: every reading of an album's members (its year, its counts, the
// duplicate, split and consistency checks, the album walks and the album-year fill) goes
// through this one join, and the rollups apply the same rule. liveBooks, liveGenreMembers
// and liveCredits are its twins for a book (bk), an item_genre row (ig) and an
// item_contributor row (ic).
const (
	liveMembers      = `JOIN playable_item pi ON pi.id = t.item_id AND pi.state <> 'archived'`
	liveBooks        = `JOIN playable_item pi ON pi.id = bk.item_id AND pi.state <> 'archived'`
	liveGenreMembers = `JOIN playable_item pi ON pi.id = ig.item_id AND pi.state <> 'archived'`
	liveCredits      = `JOIN playable_item pi ON pi.id = ic.item_id AND pi.state <> 'archived'`
)

// votingMembers is liveMembers less the tracks somebody holds on an album their files do not
// name (track.album_held), where the album has any other: what an album and its release group
// take from what their members state, they take from these. Counts and durations read every live
// member.
const votingMembers = liveMembers + ` AND (t.album_held = 0 OR NOT ` + ownSibling + `)`

// AlbumYears returns the year of each of the albums that has one, for a layout that files
// an album's tracks under the album's year. An unknown pid is left out.
func (s *Store) AlbumYears(ctx context.Context, pids []model.PID) (map[model.PID]int, error) {
	const op = "store.AlbumYears"
	out := map[model.PID]int{}
	err := chunkSlice(uniquePIDs(pids), idBatchSize, func(chunk []model.PID) error {
		args := make([]any, len(chunk))
		for i, p := range chunk {
			args[i] = string(p)
		}
		rows, err := s.rdb().QueryContext(ctx,
			"SELECT pid, year FROM album WHERE year > 0 AND pid IN "+placeholders(len(chunk)), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pid string
			var year int
			if err := rows.Scan(&pid, &year); err != nil {
				return err
			}
			out[model.PID(pid)] = year
		}
		return rows.Err()
	})
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// namesAnother is true of a track t whose file names another id under col than the locked one of
// the entity of type typ that owner names: it is held there against what its file says
// (EntityEditOptions.Lock), so what the file states is that other release's. One locked to no id
// is of no other release than its files.
func namesAnother(typ, owner, col string) string {
	return `EXISTS (SELECT 1 FROM entity_curation lk JOIN ` + typ + ` le ON le.id = lk.entity_id
		JOIN item_file lj ON lj.item_id = t.item_id AND lj.role = 'primary' JOIN file lf ON lf.id = lj.file_id
		WHERE lk.entity_type = '` + typ + `' AND lk.entity_id = ` + owner + ` AND lk.field = 'mbid' AND lk.locked = 1
			AND COALESCE(le.mbid, '') <> '' AND lf.` + col + ` NOT IN ('', le.mbid))`
}

// albumValueFields are the columns an album takes from what its members' files state, each also
// the name of its curation row's field.
var albumValueFields = []string{"label", "barcode", "catalog_number", "country", "media"}

const originalDateField = "original_date"

// fromFiles reports a field of an entity whose value is its members' files' to state, less what
// an edit or the enrichment pass says of it (curatedValue.stands).
func fromFiles(et model.MergeEntity, field string) bool {
	return et == model.MergeAlbum && slices.Contains(albumValueFields, field) ||
		et == model.MergeReleaseGroup && field == originalDateField
}

// somebodyGave is true of a curation row ec holding a value an edit gave, or a locked clear, which
// the files then owe. A lock alone gives none, nor does what the pass found.
const somebodyGave = `(ec.found = 0 AND ec.source <> 'tag' AND (ec.locked = 1 OR COALESCE(ec.value, '') <> ''))`

// curatedValue is what an entity's curation row says of one such field.
type curatedValue struct {
	has, locked, found bool
	value              string
}

// given reports a value an edit gave, or the lock on one, which the files' count for nothing beside.
func (c curatedValue) given() bool { return c.locked || c.has && !c.found && c.value != "" }

// stands is the value the field has: under a lock the one it holds, whoever gave it, then one an
// edit gave, unless every song of it was given another since (songs), then what the files state, then
// what the pass found. moot says the row is about
// none of them, a clear or a found value the files have since answered, and goes.
func (c curatedValue) stands(held, stated string, songs *string) (value string, moot bool) {
	switch {
	case c.locked:
		return held, false
	case c.given() && songs != nil && *songs != c.value:
		return *songs, true
	case c.given():
		return c.value, false
	case stated != "":
		return stated, c.has && c.value != stated
	case c.found:
		return c.value, false
	}
	return "", false
}

// valueMove is one field of an entity whose column is not the value it should have, or whose
// curation row is moot.
type valueMove struct {
	field, was, is string
	moot           bool
}

// statedCredit is who an album is credited to: the album artist as a track of it states it, that
// track, whose contributor rows name the artists, and their ids in order, since a tagger's second id
// or a person can part a credit under the text it had. It is the zero one where no track states any.
type statedCredit struct {
	text    string
	item    int64
	artists string
}

// creditVote is the album artist one member of an album states, and the first artist it names.
type creditVote struct {
	statedCredit
	artist int64
}

// mostCredited is the credit of an album whose members state these: by the artist most of them name
// first, as its release group's is (settleGroupArtistsTx), then by the text most of those have. A
// tie goes to the member cataloged first.
func mostCredited(votes []creditVote) statedCredit {
	artist, ok := mostCommon(votes, func(v creditVote) int64 { return v.artist })
	if !ok {
		return statedCredit{}
	}
	votes = slices.DeleteFunc(slices.Clone(votes), func(v creditVote) bool { return v.artist != artist.artist })
	text, _ := mostCommon(votes, func(v creditVote) string { return v.text })
	return text.statedCredit
}

// mostCommon is the vote with the lowest item among those of the most common key.
func mostCommon[K comparable](votes []creditVote, key func(creditVote) K) (creditVote, bool) {
	counts := map[K]int{}
	first := map[K]creditVote{}
	for _, v := range votes {
		k := key(v)
		counts[k]++
		if f, ok := first[k]; !ok || v.item < f.item {
			first[k] = v
		}
	}
	var best creditVote
	most := 0
	for k, n := range counts {
		if n > most || n == most && first[k].item < best.item {
			best, most = first[k], n
		}
	}
	return best, most > 0
}

// derivedMove is an entity some value of which moved. The years and the credits are an album's.
type derivedMove struct {
	id                int64
	pid               model.PID
	yearWas, year     int
	creditWas, credit statedCredit
	values            []valueMove
}

// moved reports a value that is not the one the column holds.
func (m derivedMove) moved() bool {
	return m.year != m.yearWas || m.credit != m.creditWas || slices.ContainsFunc(m.values, func(v valueMove) bool { return v.is != v.was })
}

// mostStated is the value most of the members that state one carry, given in disc order, the
// first met of several as common.
func mostStated(values []string) string {
	counts := map[string]int{}
	best := ""
	for _, v := range values {
		if v != "" {
			counts[v]++
		}
	}
	for _, v := range values {
		if v != "" && counts[v] > counts[best] {
			best = v
		}
	}
	return best
}

// statedField is a field of an entity (fromFiles): what its column holds, what its curation row
// says, and what the files of its members state. Where every one of them is held there against
// what it says (aside, by namesAnother), said is what the column holds, and raw is what they say.
// songs is the one value every member was given for itself, nil where they were not; it is read for a field
// somebody gave the entity a value of.
type statedField struct {
	name, held, said, raw string
	aside                 bool
	row                   curatedValue
	songs                 *string
}

// statedEntity is an entity with every such field, and for an album its year and credit and those
// its members give it.
type statedEntity struct {
	id                int64
	pid               model.PID
	yearWas, year     int
	creditWas, credit statedCredit
	fields            []statedField
}

// move works out what of the entity is not as its members and its curation rows give it.
func (e statedEntity) move() (derivedMove, bool) {
	m := derivedMove{id: e.id, pid: e.pid, yearWas: e.yearWas, year: e.year, creditWas: e.creditWas, credit: e.credit}
	for _, f := range e.fields {
		if is, moot := f.row.stands(f.held, f.said, f.songs); is != f.held || moot {
			m.values = append(m.values, valueMove{field: f.name, was: f.held, is: is, moot: moot})
		}
	}
	return m, m.year != m.yearWas || m.credit != m.creditWas || len(m.values) > 0
}

// movesOf reads entities with stated and returns those that moved.
func movesOf(ctx context.Context, q queryer, ids []int64, stated func(context.Context, queryer, []int64) ([]statedEntity, error)) ([]derivedMove, error) {
	var out []derivedMove
	err := chunkSlice(ids, idBatchSize, func(chunk []int64) error {
		entities, err := stated(ctx, q, chunk)
		for _, e := range entities {
			if m, moved := e.move(); moved {
				out = append(out, m)
			}
		}
		return err
	})
	return out, err
}

func albumMoves(ctx context.Context, q queryer, ids []int64) ([]derivedMove, error) {
	return movesOf(ctx, q, ids, statedAlbums)
}

func groupMoves(ctx context.Context, q queryer, ids []int64) ([]derivedMove, error) {
	return movesOf(ctx, q, ids, statedGroups)
}

// statedAlbums reads albums with their year, credit and values (albumValueFields). The year is
// model.AlbumYear's of the years the members carry, the medium every one they are on in disc
// order, and any other value the one most of them state, a list compared whole. A value a file is
// to give up is not one it states. A locked album whose files all name another release keeps the
// values it had.
func statedAlbums(ctx context.Context, q queryer, ids []int64) ([]statedEntity, error) {
	type album struct {
		statedEntity
		years    []int
		credits  []creditVote
		own, all [][]string // by field, what the members with a say state, and every member
		say      bool
	}
	strips, err := valueStripsTx(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	giveUp := map[int64][]valueStrip{} // by item, of its own file
	for _, s := range strips {
		if !s.copied {
			giveUp[s.item] = append(giveUp[s.item], s)
		}
	}
	n := len(albumValueFields)
	var held, stated, fields string
	for _, f := range albumValueFields {
		held += ", COALESCE(al." + f + ", '')"
		stated += ", t." + f
		fields += ",'" + f + "'"
	}
	albums := map[int64]*album{}
	var order []*album
	err = queryEach(ctx, q, `SELECT al.id, al.pid, COALESCE(al.year, 0), al.album_artist, COALESCE(al.credit_item_id, 0), al.credit_artists, COALESCE(ec.field, ''), COALESCE(ec.locked, 0), COALESCE(ec.found, 0), COALESCE(ec.value, '')`+held+`
		FROM album al LEFT JOIN entity_curation ec ON ec.entity_type = 'album' AND ec.entity_id = al.id AND ec.field IN (`+fields[1:]+`)
		WHERE al.id IN `+inArray+` ORDER BY al.id`, []any{idArray(ids)}, func(scan func(...any) error) error {
		a := &album{own: make([][]string, n), all: make([][]string, n)}
		a.fields = make([]statedField, n)
		row := curatedValue{has: true}
		var field string
		dests := []any{&a.id, &a.pid, &a.yearWas, &a.creditWas.text, &a.creditWas.item, &a.creditWas.artists, &field, &row.locked, &row.found, &row.value}
		for i, f := range albumValueFields {
			a.fields[i].name = f
			dests = append(dests, &a.fields[i].held)
		}
		if err := scan(dests...); err != nil {
			return err
		}
		if albums[a.id] == nil {
			albums[a.id], order = a, append(order, a)
		}
		if i := slices.Index(albumValueFields, field); i >= 0 {
			albums[a.id].fields[i].row = row
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = queryEach(ctx, q, `SELECT t.album_id, t.item_id, COALESCE(t.year, 0), t.album_artist, CASE WHEN `+statesNoAlbumArtist("t")+` THEN 0 ELSE COALESCE(t.album_artist_id, 0) END, `+namesAnother("album", "t.album_id", "release_mbid")+stated+` FROM track t `+votingMembers+`
		WHERE t.album_id IN `+inArray+`
		ORDER BY t.album_id, COALESCE(t.disc_no, 1), t.track_no IS NULL, t.track_no, t.item_id`, []any{idArray(ids)}, func(scan func(...any) error) error {
		var id, item int64
		var year int
		var another bool
		values := make([]string, n)
		var by creditVote
		dests := []any{&id, &item, &year, &by.text, &by.artist, &another}
		for i := range values {
			dests = append(dests, &values[i])
		}
		if err := scan(dests...); err != nil {
			return err
		}
		a := albums[id]
		if a == nil {
			return nil
		}
		for _, s := range giveUp[item] {
			i := slices.Index(albumValueFields, s.field)
			values[i] = withoutStrip(s.field, values[i], s.values)
		}
		a.years = append(a.years, year)
		if by.artist != 0 {
			by.item = item
			a.credits = append(a.credits, by)
		}
		a.say = a.say || !another
		for i, v := range values {
			a.all[i] = append(a.all[i], v)
			if !another {
				a.own[i] = append(a.own[i], v)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	of := map[int64]*album{} // by the track each is credited by
	var items []int64
	for _, a := range order {
		if a.credit = mostCredited(a.credits); a.credit.item != 0 {
			of[a.credit.item], items = a, append(items, a.credit.item)
		}
	}
	err = queryEach(ctx, q, `SELECT item_id, artist_id FROM item_contributor WHERE role = 'album_artist' AND item_id IN `+inArray+`
		ORDER BY item_id, position`, []any{idArray(items)}, func(scan func(...any) error) error {
		var item int64
		var artist string
		if err := scan(&item, &artist); err != nil {
			return err
		}
		c := &of[item].credit
		c.artists = strings.TrimSpace(c.artists + " " + artist)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := songsSayTx(ctx, q, slices.Collect(func(yield func(*statedEntity) bool) {
		for _, a := range order {
			if !yield(&a.statedEntity) {
				return
			}
		}
	})); err != nil {
		return nil, err
	}
	out := make([]statedEntity, len(order))
	for i, a := range order {
		a.year = model.AlbumYear(a.years)
		for j := range a.fields {
			f := &a.fields[j]
			say := mostStated
			if f.name == "media" {
				say = model.JoinEditionValues
			}
			f.said, f.raw = say(a.own[j]), say(a.all[j])
			if f.aside = !a.say && len(a.years) > 0; f.aside {
				f.said = f.held
			}
		}
		out[i] = a.statedEntity
	}
	return out, nil
}

// statedGroups is statedAlbums for the original date of release groups (model.OriginalDateOf).
func statedGroups(ctx context.Context, q queryer, ids []int64) ([]statedEntity, error) {
	type dates struct {
		own, all []string
		say      bool
	}
	members := map[int64]*dates{}
	err := queryEach(ctx, q, `SELECT al.release_group_id, t.original_date, `+namesAnother("album", "al.id", "release_mbid")+` OR `+
		namesAnother("release_group", "al.release_group_id", "release_group_mbid")+` FROM album al JOIN track t ON t.album_id = al.id `+votingMembers+`
		WHERE al.release_group_id IN `+inArray, []any{idArray(ids)}, func(scan func(...any) error) error {
		var id int64
		var date string
		var another bool
		if err := scan(&id, &date, &another); err != nil {
			return err
		}
		d := members[id]
		if d == nil {
			d = &dates{}
			members[id] = d
		}
		d.all = append(d.all, date)
		if !another {
			d.own, d.say = append(d.own, date), true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []statedEntity
	err = queryEach(ctx, q, `SELECT rg.id, rg.pid, COALESCE(rg.original_date, ''), ec.field IS NOT NULL, COALESCE(ec.locked, 0), COALESCE(ec.found, 0), COALESCE(ec.value, '')
		FROM release_group rg LEFT JOIN entity_curation ec ON ec.entity_type = 'release_group' AND ec.entity_id = rg.id AND ec.field = ?
		WHERE rg.id IN `+inArray+` ORDER BY rg.id`, []any{originalDateField, idArray(ids)}, func(scan func(...any) error) error {
		var e statedEntity
		f := statedField{name: originalDateField}
		if err := scan(&e.id, &e.pid, &f.held, &f.row.has, &f.row.locked, &f.row.found, &f.row.value); err != nil {
			return err
		}
		if d := members[e.id]; d != nil {
			f.said, f.raw = model.OriginalDateOf(d.own), model.OriginalDateOf(d.all)
			if f.aside = !d.say; f.aside {
				f.said = f.held
			}
		}
		e.fields = []statedField{f}
		out = append(out, e)
		return nil
	})
	return out, err
}

// queryEach runs a query and hands each row's Scan to fn, closing the cursor before it returns.
func queryEach(ctx context.Context, q queryer, stmt string, args []any, fn func(scan func(...any) error) error) error {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

// deriveAlbumsTx settles the albums' years, credits and values and what their files owe of them, and
// returns the albums a column of which moved, with no delta of its own for them.
//
// A value the release match can decide by, landing or changing, is new evidence: the marker of a
// match that failed goes, and of the lookups that ask by it (albumEvidenceLandedTx). A matched
// marker stays, since the album has the id a match would look for.
func deriveAlbumsTx(ctx context.Context, tx *sql.Tx, ids []int64) ([]derivedMove, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	moves, err := albumMoves(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for _, m := range moves {
		if m.year != m.yearWas {
			if _, err := tx.ExecContext(ctx, "UPDATE album SET year = ? WHERE id = ?", nullInt(m.year), m.id); err != nil {
				return nil, err
			}
		}
		if m.credit != m.creditWas {
			if _, err := tx.ExecContext(ctx, "UPDATE album SET album_artist = ?, credit_item_id = ?, credit_artists = ? WHERE id = ?",
				m.credit.text, nullInt64(m.credit.item), m.credit.artists, m.id); err != nil {
				return nil, err
			}
		}
		if err := writeValuesTx(ctx, tx, model.MergeAlbum, "album", m); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(m.values, func(v valueMove) bool {
			return v.is != "" && v.is != v.was && slices.Contains(albumMatchEvidence, v.field)
		}) {
			if err := clearUnmatchedAlbumMarkerTx(ctx, tx, m.id); err != nil {
				return nil, err
			}
			if err := albumEvidenceLandedTx(ctx, tx, m.id); err != nil {
				return nil, err
			}
		}
	}
	if err := settleOwedValuesTx(ctx, tx, model.MergeAlbum, ids); err != nil {
		return nil, err
	}
	if err := dropAgreeingTx(ctx, tx, ids); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(moves, func(m derivedMove) bool { return !m.moved() }), nil
}

// deriveGroupsTx is deriveAlbumsTx for the release groups' original dates.
func deriveGroupsTx(ctx context.Context, tx *sql.Tx, ids []int64) ([]derivedMove, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	moves, err := groupMoves(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for _, m := range moves {
		if err := writeValuesTx(ctx, tx, model.MergeReleaseGroup, "release_group", m); err != nil {
			return nil, err
		}
	}
	if err := settleOwedValuesTx(ctx, tx, model.MergeReleaseGroup, ids); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(moves, func(m derivedMove) bool { return !m.moved() }), nil
}

// dropUngivenOwedTx drops, from the files a query selects, the owed rows about a value the album
// or the release group they are in now takes from its files: nobody gives it one for them to take
// (somebodyGave). A lock taken off a clear leaves such a row, and so does a merge or a move into an
// entity that has none.
func dropUngivenOwedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, files string, arg any) error {
	fields, owner := albumValueFields, "gt.album_id"
	if et == model.MergeReleaseGroup {
		fields, owner = []string{originalDateField}, "(SELECT release_group_id FROM album WHERE id = gt.album_id)"
	}
	args := []any{arg, string(model.OriginEdit), string(model.DiagTagWriteOwed)}
	for _, f := range fields {
		args = append(args, string(et)+"."+f)
	}
	args = append(args, string(et), len(et)+2)
	ungiven := ` WHERE file_id IN (` + files + `) AND origin = ? AND code = ? AND tag_key IN ` + placeholders(len(fields)) + `
		AND NOT EXISTS (SELECT 1 FROM item_file gf JOIN track gt ON gt.item_id = gf.item_id JOIN entity_curation ec ON ec.entity_type = ? AND ec.entity_id = ` + owner + `
			WHERE gf.file_id = file_diagnostic.file_id AND ec.field = substr(file_diagnostic.tag_key, ?) AND ` + somebodyGave + `)`
	// One the file is to give up a value under goes on saying so.
	if _, err := tx.ExecContext(ctx, `UPDATE file_diagnostic SET writes = 0, detail = tag_key || '`+gaveUpValue+`'`+ungiven+` AND strip <> ''`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic`+ungiven+` AND strip = ''`, args...)
	return err
}

// valueTagKeys are the tags a write-back puts these fields in, which a value it lost is recorded
// under. The medium is a track's own and goes into no other's file.
var valueTagKeys = map[string]string{"label": "LABEL", "barcode": "BARCODE", "catalog_number": "CATALOGNUMBER",
	"country": "RELEASECOUNTRY", originalDateField: "ORIGINALDATE"}

// settleOwedValuesTx has the files of the entities owe each value somebody gave one (an edit, not
// a lock alone) for as long as their own tags say another, however that came about, and no
// longer. A value a write-back found the file has no room for is not owed again until it is
// edited, nor is a date whose year is all the file can hold, and neither a guest under a title of its
// own (ownTitled) nor a track that speaks for itself (ownValue) takes one. The catalog keeps what a primary's tags say, so a copy's rows are left to
// the edits and the reads of it.
//
// A put settles what it touched, or only what it created where it defers its rollups. Few entities
// have a value somebody gave or a file with a note of one, so one read first says which of the work
// there is.
func settleOwedValuesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, ids []int64) error {
	from, member := "album e JOIN track t ON t.album_id = e.id", albumValueFields
	files := `SELECT jf.file_id FROM track t JOIN item_file jf ON jf.item_id = t.item_id WHERE t.album_id IN ` + inArray
	if et == model.MergeReleaseGroup {
		from, member = "release_group e JOIN album al ON al.release_group_id = e.id JOIN track t ON t.album_id = al.id", []string{originalDateField}
		files = `SELECT jf.file_id FROM album al JOIN track t ON t.album_id = al.id JOIN item_file jf ON jf.item_id = t.item_id WHERE al.release_group_id IN ` + inArray
	}
	given, anyNote, err := givenAndNotedTx(ctx, tx, et, member, files, ids)
	if err != nil {
		return err
	}
	if anyNote {
		if et == model.MergeAlbum {
			if err := settleValueStripsTx(ctx, tx, ids); err != nil {
				return err
			}
		}
		if err := dropUngivenOwedTx(ctx, tx, et, files, idArray(ids)); err != nil {
			return err
		}
		if err := dropSettledLossesTx(ctx, tx, et, from, member, files, idArray(ids)); err != nil {
			return err
		}
	}
	for _, field := range member {
		key := valueTagKeys[field]
		if key == "" || !slices.Contains(given, field) {
			continue
		}
		owed := string(et) + "." + field
		agrees := "t." + field + " = COALESCE(e." + field + ", '')"
		lost := `EXISTS (SELECT 1 FROM file_diagnostic d WHERE d.file_id = f.id AND d.origin = 'edit' AND d.code = 'tag_write_lost' AND d.tag_key = '` + key + `'`
		if field == originalDateField {
			lost += " AND substr(t.original_date, 1, 4) = substr(e.original_date, 1, 4))"
		} else {
			lost += " AND d.seen_at >= ec.updated_at)"
		}
		// A track that speaks for itself takes none of the album's.
		own := "0"
		if et == model.MergeAlbum {
			own = ownValue(field, "e")
		}
		owing := map[model.Attribution][]int64{}
		var paid, spared []int64
		err := queryEach(ctx, tx, `SELECT DISTINCT f.id, `+agrees+` OR `+lost+` OR `+ownTitled+`, `+own+`, ec.source, COALESCE(ec.provider, ''),
				EXISTS (SELECT 1 FROM file_diagnostic o WHERE o.file_id = f.id AND o.origin = 'edit' AND o.code = 'tag_write_owed' AND o.tag_key = ?1 AND o.writes = 1)
			FROM entity_curation ec JOIN `+from+` JOIN item_file jf ON jf.item_id = t.item_id AND jf.role = 'primary' JOIN file f ON f.id = jf.file_id
			WHERE ec.entity_type = ?2 AND ec.entity_id = e.id AND e.id IN (SELECT value FROM json_each(?3)) AND ec.field = ?4
				AND `+somebodyGave+` AND NOT `+fileSharedOrVirtualExpr+`
			ORDER BY f.id`, []any{owed, string(et), idArray(ids), field}, func(scan func(...any) error) error {
			var file int64
			var holds, own, noted bool
			var by model.Attribution
			if err := scan(&file, &holds, &own, &by.Source, &by.Provider, &noted); err != nil {
				return err
			}
			switch {
			case own && noted:
				spared = append(spared, file)
			case own:
			case holds && noted:
				paid = append(paid, file)
			case !holds && !noted:
				owing[by] = append(owing[by], file)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := deleteOwedTx(ctx, tx, "file_id IN "+inArray, idArray(paid), []string{owed}); err != nil {
			return err
		}
		if err := valueOwedNoMoreTx(ctx, tx, spared, []string{owed}); err != nil {
			return err
		}
		for by, files := range owing {
			if err := noteOwedTx(ctx, tx, files, []string{owed}, by); err != nil {
				return err
			}
		}
	}
	return nil
}

// dropSettledLossesTx drops, from the files a query selects, what they say they lost of a value
// that they state by now, or that nobody gives any more. A copy's tags are not the track's, so it
// drops the second alone.
func dropSettledLossesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, from string, member []string, files string, arg any) error {
	for _, field := range member {
		key := valueTagKeys[field]
		if key == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic WHERE file_id IN (`+files+`) AND origin = ? AND code = ? AND tag_key = ?
			AND NOT EXISTS (SELECT 1 FROM `+from+` JOIN item_file jf ON jf.item_id = t.item_id
				JOIN entity_curation ec ON ec.entity_type = ? AND ec.entity_id = e.id AND ec.field = ?
				WHERE jf.file_id = file_diagnostic.file_id AND `+somebodyGave+` AND (jf.role <> 'primary' OR t.`+field+` <> COALESCE(e.`+field+`, '')))`,
			arg, string(model.OriginEdit), string(model.DiagTagWriteLost), key, string(et), field); err != nil {
			return err
		}
	}
	return nil
}

// givenAndNotedTx reads which fields somebody gave any of the entities a value for (somebodyGave),
// and whether any of their files, which the query files selects by ids, has a note of owing or
// having lost one of member.
func givenAndNotedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, member []string, files string, ids []int64) (given []string, noted bool, err error) {
	var keys []string
	for _, f := range member {
		keys = append(keys, string(et)+"."+f)
		if key := valueTagKeys[f]; key != "" {
			keys = append(keys, key)
		}
	}
	list := idArray(ids)
	err = queryEach(ctx, tx, `SELECT DISTINCT ec.field FROM entity_curation ec WHERE ec.entity_type = ? AND ec.entity_id IN `+inArray+` AND `+somebodyGave+`
		UNION ALL SELECT '' WHERE EXISTS (SELECT 1 FROM file_diagnostic WHERE file_id IN (`+files+`) AND origin = ? AND code IN (?, ?) AND tag_key IN (`+quotedList(keys)+`))`,
		[]any{string(et), list, list, string(model.OriginEdit), string(model.DiagTagWriteOwed), string(model.DiagTagWriteLost)}, func(scan func(...any) error) error {
			var field string
			if err := scan(&field); err != nil {
				return err
			}
			if field == "" {
				noted = true
			} else {
				given = append(given, field)
			}
			return nil
		})
	return given, noted, err
}

// writeValuesTx writes an entity's moved values and drops its moot rows. A value that is gone is
// looked up again by the next pass (emptyUnlockedTx).
func writeValuesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, table string, m derivedMove) error {
	for _, v := range m.values {
		if v.is != v.was {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+v.field+" = ? WHERE id = ?", nullStr(v.is), m.id); err != nil {
				return err
			}
		}
		if v.moot {
			if _, err := tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = ?",
				string(et), m.id, v.field); err != nil {
				return err
			}
		}
		if v.is == "" {
			if err := emptyUnlockedTx(ctx, tx, table, m.id, v.field); err != nil {
				return err
			}
		}
	}
	return nil
}

// settleAlbumsTx is deriveAlbumsTx with a delta for each album that moved, which it counts.
func settleAlbumsTx(ctx context.Context, tx *sql.Tx, ids []int64) (moveCounts, error) {
	moves, err := deriveAlbumsTx(ctx, tx, ids)
	if err != nil {
		return moveCounts{}, err
	}
	for _, m := range moves {
		if err := appendChange(ctx, tx, "album", m.pid, model.OpUpdate); err != nil {
			return moveCounts{}, err
		}
	}
	return countMoves(moves), nil
}

// settleGroupsTx is settleAlbumsTx for the release groups' original dates. The items of one that
// moved show its date, so each is named too.
func settleGroupsTx(ctx context.Context, tx *sql.Tx, ids []int64) (int, error) {
	moves, err := deriveGroupsTx(ctx, tx, ids)
	if err != nil {
		return 0, err
	}
	for _, m := range moves {
		if err := groupMovedTx(ctx, tx, m.id); err != nil {
			return 0, err
		}
	}
	return len(moves), nil
}

// groupMovedTx announces an update of a release group and of the items that show its date.
func groupMovedTx(ctx context.Context, tx *sql.Tx, id int64) error {
	items, err := affectedItemPIDs(ctx, tx, model.MergeReleaseGroup, id)
	if err != nil {
		return err
	}
	for _, pid := range items {
		if err := appendChange(ctx, tx, "item", pid, model.OpUpdate); err != nil {
			return err
		}
	}
	return entityMovedTx(ctx, tx, "release_group", id)
}

// settleValuesOfTx settles one album or release group, and an album's group with it: who has a say
// in either goes by the id the album is locked to (namesAnother). An artist has none to settle.
func settleValuesOfTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64) error {
	groups := []int64{id}
	switch et {
	case model.MergeAlbum:
		if _, err := settleAlbumsTx(ctx, tx, []int64{id}); err != nil {
			return err
		}
		var err error
		if groups, err = queryInt64sTx(ctx, tx, "SELECT release_group_id FROM album WHERE id = ? AND release_group_id IS NOT NULL", id); err != nil {
			return err
		}
	case model.MergeReleaseGroup:
	default:
		return nil
	}
	_, err := settleGroupsTx(ctx, tx, groups)
	return err
}

// moveCounts counts the entities whose year, whose credit and whose values moved.
type moveCounts struct{ years, credits, values int }

func countMoves(moves []derivedMove) moveCounts {
	var n moveCounts
	for _, m := range moves {
		if m.year != m.yearWas {
			n.years++
		}
		if m.credit != m.creditWas {
			n.credits++
		}
		if slices.ContainsFunc(m.values, func(v valueMove) bool { return v.is != v.was }) {
			n.values++
		}
	}
	return n
}
