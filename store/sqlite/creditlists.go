package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds what the catalog knows of the lists a file keeps beside its artist and album
// artist credits: the ids it lists (file.artist_mbids), and what tag writes took off it
// (file_credit_taken).

// artistIDLists is the ids a file lists beside each of its credits, as file holds them.
type artistIDLists struct{ artist, albumArtist string }

func listsOf(artist, albumArtist []string) artistIDLists {
	return artistIDLists{artist: formatIDList(artist), albumArtist: formatIDList(albumArtist)}
}

func artistIDsOf(tr model.Track) artistIDLists {
	return listsOf(tr.MBArtistIDs, tr.MBAlbumArtistIDs)
}

func formatIDList(ids []string) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = normMBID(id)
	}
	return strings.Join(out, "\n")
}

func parseIDList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// idHeldByHand is true where a person chose the id the entity of type typ, whose row is aliased
// alias, holds: a user's row names it, or the field is locked, on an id or on none.
func idHeldByHand(typ, alias string) string {
	return "(" + userIDSetOn(typ, alias) + ` OR EXISTS (SELECT 1 FROM entity_curation ec WHERE ec.entity_type = '` + typ +
		`' AND ec.entity_id = ` + alias + `.id AND ec.field = 'mbid' AND ec.locked = 1))`
}

// CreditArtists returns each name as the artist the catalog files it under, with the match keys
// of every name that artist goes by. An old name another artist has by now is not one of them.
func (s *Store) CreditArtists(ctx context.Context, names []string) ([]model.CreditArtist, error) {
	const op = "store.CreditArtists"
	out := make([]model.CreditArtist, len(names))
	for i, name := range names {
		a, err := creditArtist(ctx, s.rdb(), name)
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out[i] = a
	}
	return out, nil
}

func creditArtist(ctx context.Context, q queryer, name string) (model.CreditArtist, error) {
	a := model.CreditArtist{Name: name}
	var id int64
	var key string
	err := q.QueryRowContext(ctx, "SELECT a.id, a.match_key, COALESCE(a.mbid, ''), "+idHeldByHand("artist", "a")+
		" FROM artist a WHERE a.id = "+artistByKeySQL, identity.MatchKey(name)).Scan(&id, &key, &a.MBID, &a.Given)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	spellings, err := artistSpellings(ctx, q, []string{key})
	if err != nil {
		return a, err
	}
	a.Keys = spellings[key]
	kept, err := queryColumnTx[string](ctx, q, "SELECT name FROM artist_alias WHERE artist_id = ? AND source = ''", id)
	if err != nil {
		return a, err
	}
	for _, k := range matchKeys(kept) {
		if k == "" || slices.Contains(a.Keys, k) {
			continue
		}
		holder, err := artistByKey(ctx, q, k)
		if err != nil {
			return a, err
		}
		if holder == 0 {
			a.Keys = append(a.Keys, k)
		}
	}
	return a, nil
}

// FileCredits returns what the catalog remembers of the lists beside a file's credits.
func (s *Store) FileCredits(ctx context.Context, filePID model.PID) (model.FileCredits, error) {
	const op = "store.FileCredits"
	var out model.FileCredits
	var fileID int64
	var strip sql.NullString
	err := s.rdb().QueryRowContext(ctx, `SELECT f.id, d.strip FROM file f LEFT JOIN file_diagnostic d
		ON d.file_id = f.id AND d.origin = ? AND d.code = ? AND d.tag_key = ? WHERE f.pid = ?`,
		string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedArtistMBID, string(filePID)).Scan(&fileID, &strip)
	if errors.Is(err, sql.ErrNoRows) {
		return out, waxerr.New(waxerr.CodeNotFound, op, "no such file: "+string(filePID))
	}
	if err == nil {
		out.GaveUp = parseOwedStrip(strip.String).IDs
		var taken []takenCredit
		taken, err = takenCredits(ctx, s.rdb(), fileID)
		for _, t := range taken {
			if out.Taken == nil {
				out.Taken = map[string][]model.CreditLists{}
			}
			out.Taken[t.field] = append(out.Taken[t.field], t.lists)
		}
	}
	if err != nil {
		return model.FileCredits{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// takenCredit is one row of file_credit_taken.
type takenCredit struct {
	id    int64
	field string
	lists model.CreditLists
}

func takenCredits(ctx context.Context, q queryer, fileID int64) ([]takenCredit, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, field, names, ids, each FROM file_credit_taken WHERE file_id = ? ORDER BY id DESC", fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []takenCredit
	for rows.Next() {
		var t takenCredit
		if err := rows.Scan(&t.id, &t.field, jsonList{&t.lists.Names}, jsonList{&t.lists.IDs}, jsonList{&t.lists.Each}); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// jsonList scans a JSON array column into a list, nil for an empty one.
type jsonList struct{ to *[]string }

func (l jsonList) Scan(v any) error {
	text, ok := v.(string)
	if !ok {
		return errors.New("a list column is not text")
	}
	*l.to = nil
	if text == "[]" {
		return nil
	}
	return json.Unmarshal([]byte(text), l.to)
}

func jsonOf(list []string) string {
	if len(list) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(list)
	return string(b)
}

// SettleCreditWrites records what a tag write that changed nothing found in the lists beside a
// file's credits. One that did change the file has them recorded with its new state
// (FileStateUpdate.Credits). contentHash is the file's as the catalog had it: a row that says
// otherwise was read since, and the catalog has the file's own word already.
func (s *Store) SettleCreditWrites(ctx context.Context, filePID model.PID, contentHash string, writes []model.CreditWrite) error {
	if !slices.ContainsFunc(writes, tellsOfLists) {
		return nil
	}
	const op = "store.SettleCreditWrites"
	return waxerr.Wrap(waxerr.CodeIO, op, s.writeTx(ctx, func(tx *sql.Tx) error {
		return settleCreditWritesTx(ctx, tx, filePID, contentHash, writes)
	}))
}

// tellsOfLists reports whether a write says anything of a credit's lists the catalog can use.
func tellsOfLists(w model.CreditWrite) bool {
	return w.Relisted || len(w.Is.IDs) > 0 || !sameLists(w.Was, w.Is)
}

// settleCreditWritesTx records what a tag write did to the lists beside the credits of the file
// whose content hash is contentHash, as the write left it.
//
// What the write took off is kept for the file, less an id the catalog gave up, and what it put
// back is not. An artist of the credit with no id takes the one now beside their name, as a
// read of the file would give it (resolveArtist), unless the file owes its strip, and the list
// of names becomes the catalog's custom tag of that key.
func settleCreditWritesTx(ctx context.Context, tx *sql.Tx, filePID model.PID, contentHash string, writes []model.CreditWrite) error {
	if len(writes) == 0 {
		return nil
	}
	var fileID int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM file WHERE pid = ? AND content_hash = ?", string(filePID), contentHash).Scan(&fileID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	names := copyUnread
	for _, w := range writes {
		switch {
		case len(w.Lacks) > 0:
			names = copyNames
		case w.Relisted && names == copyUnread:
			names = copyNamesNot
		}
		if !tellsOfLists(w) {
			continue
		}
		for _, settle := range []func(context.Context, *sql.Tx, int64, model.CreditWrite) error{keepTakenTx, recordArtistIDsTx, fillCreditIDsTx, listFollowsTx} {
			if err := settle(ctx, tx, fileID, w); err != nil {
				return err
			}
		}
	}
	return settleArtistIDOwedTx(ctx, tx, fileID, names)
}

func sameLists(a, b model.CreditLists) bool {
	return slices.Equal(a.IDs, b.IDs) && slices.Equal(a.Each, b.Each)
}

// keepTakenTx keeps what a file's credit no longer says once it was written, whose each id was and
// who was named one by one, and drops what it says again. An id that stayed where the name beside
// it changed is one of those: the name had it.
func keepTakenTx(ctx context.Context, tx *sql.Tx, fileID int64, w model.CreditWrite) error {
	taken, err := takenCredits(ctx, tx, fileID)
	if err != nil {
		return err
	}
	for _, t := range taken {
		if t.field == w.Field && says(w.Is, t.lists) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM file_credit_taken WHERE id = ?", t.id); err != nil {
				return err
			}
		}
	}
	was := w.Was
	gone, err := owedArtistStripTx(ctx, tx, fileID)
	if err != nil {
		return err
	}
	was.IDs = withoutIDs(was.IDs, gone)
	// A list naming the one person credited is made again from any credit, while the file has one.
	// One naming several also tells them apart in a text that joins them.
	repeats := len(was.Each) == 0 || len(w.Is.Each) > 0 && len(was.Names) == 1 && slices.Equal(was.Each, was.Names)
	if len(was.Names) == 0 || len(was.IDs) == 0 && repeats || says(w.Is, was) {
		return nil
	}
	// The same people can have stood there with their ids before those were taken off.
	for _, t := range taken {
		if len(was.IDs) == 0 && t.field == w.Field && slices.Equal(t.lists.Names, was.Names) {
			was.IDs = t.lists.IDs
		}
	}
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO file_credit_taken(file_id, field, names, ids, each) VALUES (?,?,?,?,?)",
		fileID, w.Field, jsonOf(was.Names), jsonOf(was.IDs), jsonOf(was.Each))
	return err
}

// owedArtistStripTx is the artist ids a file owes the strip of, which the catalog took back.
func owedArtistStripTx(ctx context.Context, tx *sql.Tx, fileID int64) ([]string, error) {
	var strip string
	err := tx.QueryRowContext(ctx, "SELECT strip FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ?",
		fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedArtistMBID).Scan(&strip)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return parseOwedStrip(strip).IDs, err
}

// withoutIDs puts "" in the place of each of gone in ids, and is nil when none is left.
func withoutIDs(ids, gone []string) []string {
	out, left := slices.Clone(ids), false
	for i, id := range out {
		if slices.ContainsFunc(gone, func(g string) bool { return strings.EqualFold(g, id) }) {
			out[i] = ""
		}
		left = left || out[i] != ""
	}
	if !left {
		return nil
	}
	return out
}

// says reports whether a file's lists give everything taken holds: each id beside the same
// person, and each of the names one by one.
func says(is, taken model.CreditLists) bool {
	if slices.Equal(is.Names, taken.Names) && sameLists(is, taken) {
		return true
	}
	each := map[string]bool{}
	for _, k := range matchKeys(is.Each) {
		each[k] = true
	}
	if slices.ContainsFunc(matchKeys(taken.Each), func(k string) bool { return !each[k] }) {
		return false
	}
	paired := func(l model.CreditLists) map[string]string {
		text := ""
		if len(l.Names) == 1 {
			text = l.Names[0]
		}
		return identity.CreditIDs(text, l.Names, l.Each, l.IDs)
	}
	now, was := paired(is), paired(taken)
	if len(was) == 0 && len(taken.IDs) > 0 {
		return false
	}
	for name, id := range was {
		if !strings.EqualFold(now[name], id) {
			return false
		}
	}
	return true
}

// recordArtistIDsTx records the ids a write left a file listing beside a credit.
func recordArtistIDsTx(ctx context.Context, tx *sql.Tx, fileID int64, w model.CreditWrite) error {
	col := map[string]string{"artist": "artist_mbids", "album_artist": "album_artist_mbids"}[w.Field]
	_, err := tx.ExecContext(ctx, "UPDATE file SET "+col+" = ?1 WHERE id = ?2 AND "+col+" <> ?1", formatIDList(w.Is.IDs), fileID)
	return err
}

// fillCreditIDsTx gives each artist of a credit that has no id the one the file lists beside the
// name, but for one the catalog took back and the file is yet to give up. A book's authors are
// its file's album artists.
func fillCreditIDsTx(ctx context.Context, tx *sql.Tx, fileID int64, w model.CreditWrite) error {
	if w.Relisted || len(w.Is.IDs) == 0 || len(w.Is.IDs) != len(w.Is.Names) {
		return nil
	}
	var read bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM item_file jf JOIN playable_item pi ON pi.id = jf.item_id
		WHERE jf.file_id = ? AND jf.role = 'primary' AND (pi.kind = 'track' OR ? = 'album_artist'))`, fileID, w.Field).Scan(&read); err != nil || !read {
		return err
	}
	gone, err := owedArtistStripTx(ctx, tx, fileID)
	if err != nil {
		return err
	}
	for i, name := range w.Is.Names {
		if slices.Contains(gone, normMBID(w.Is.IDs[i])) {
			continue
		}
		id, err := artistByKey(ctx, tx, identity.MatchKey(name))
		if err != nil {
			return err
		}
		if id == 0 {
			continue
		}
		if err := fillArtistIDTx(ctx, tx, id, w.Is.IDs[i]); err != nil {
			return err
		}
	}
	return nil
}

// listFollowsTx makes a file's list of names, where a write changed it, the custom tag of that
// key on the item the file is the primary of.
func listFollowsTx(ctx context.Context, tx *sql.Tx, fileID int64, w model.CreditWrite) error {
	if slices.Equal(w.Was.Each, w.Is.Each) {
		return nil
	}
	key := model.CreditListTagKey(w.Field)
	items, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM item_file WHERE file_id = ? AND role = 'primary'", fileID)
	if err != nil {
		return err
	}
	for _, item := range items {
		tags, err := loadItemTagsTx(ctx, tx, item)
		if err != nil {
			return err
		}
		if tags[key] = w.Is.Each; len(w.Is.Each) == 0 {
			delete(tags, key)
		}
		changed, _, err := syncItemTagsTx(ctx, tx, item, tags, true)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		var kind string
		if err := tx.QueryRowContext(ctx, "SELECT kind FROM playable_item WHERE id = ?", item).Scan(&kind); err != nil {
			return err
		}
		if err := rebuildItemSearchFTSTx(ctx, tx, item, kind); err != nil {
			return err
		}
		if err := appendItemUpdateTx(ctx, tx, item); err != nil {
			return err
		}
	}
	return deleteOwedTx(ctx, tx, "file_id = ?", fileID, []string{model.TagLockField(key)})
}

// listsIDExpr is true of a file, aliased f, that lists the id ?2 beside either of its credits.
const listsIDExpr = `?2 <> '' AND instr(char(10) || f.artist_mbids || char(10) || f.album_artist_mbids || char(10), char(10) || ?2 || char(10)) > 0`

// artistIDPIDsTx lists the items whose files an edit of an artist's id reaches: the ones that
// credit the artist, a guest's place included, and those with a file that lists gone, the id
// the artist had, or owes its strip. A file can name the artist in a credit the catalog holds
// for one artist ("Alpha & Beta").
func artistIDPIDsTx(ctx context.Context, tx *sql.Tx, artistID int64, gone string) ([]model.PID, error) {
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM artist WHERE id = ?", artistID).Scan(&name); err != nil {
		return nil, err
	}
	artist, err := creditArtist(ctx, tx, name)
	if err != nil {
		return nil, err
	}
	items, err := queryInt64sTx(ctx, tx, `SELECT ic.item_id FROM item_contributor ic WHERE ic.artist_id = ?1 AND ic.role IN ('artist', 'album_artist', 'author')
		UNION SELECT itf.item_id FROM file f JOIN item_file itf ON itf.file_id = f.id WHERE `+listsIDExpr, artistID, gone)
	if err != nil {
		return nil, err
	}
	owing, err := queryInt64sTx(ctx, tx, `SELECT itf.item_id FROM file_diagnostic d JOIN item_file itf ON itf.file_id = d.file_id
		WHERE d.origin = ? AND d.code = ? AND d.tag_key = ? AND d.strip <> ''`, string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedArtistMBID)
	if err != nil {
		return nil, err
	}
	for _, item := range owing {
		names, err := queryColumnTx[string](ctx, tx, `SELECT a.name FROM item_contributor ic JOIN artist a ON a.id = ic.artist_id
			WHERE ic.item_id = ? AND ic.role IN ('artist', 'album_artist', 'author')`, item)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(names, func(name string) bool {
			return slices.ContainsFunc(identity.CreditParts(name), func(part string) bool { return slices.Contains(artist.Keys, identity.MatchKey(part)) })
		}) {
			items = append(items, item)
		}
	}
	return queryColumnTx[model.PID](ctx, tx, "SELECT pid FROM playable_item WHERE kind IN ('track', 'book') AND id IN "+inArray+" ORDER BY id", idArray(items))
}

// beside is the lists that can name the people of a credit in role.
func (l artistIDLists) beside(role string) [][]string {
	artist, albumArtist := parseIDList(l.artist), parseIDList(l.albumArtist)
	switch model.ContributorRole(role) {
	case model.RoleArtist:
		return [][]string{artist}
	case model.RoleAlbumArtist:
		return [][]string{albumArtist}
	}
	return [][]string{albumArtist, artist}
}

// oweArtistIDTx settles what files owe of an artist's id once somebody gave the artist the one
// it holds, or none, in the place of gone, "" where that is no other. A file still listing gone
// beside a credit of nobody who holds it owes its strip, and one not listing the id beside a
// credit of the artist owes that. No file is to get gone back from what the catalog remembers
// of it.
func oweArtistIDTx(ctx context.Context, tx *sql.Tx, artistID int64, gone string, attr model.Attribution) error {
	var name, id string
	if err := tx.QueryRowContext(ctx, "SELECT name, COALESCE(mbid, '') FROM artist WHERE id = ?", artistID).Scan(&name, &id); err != nil {
		return err
	}
	if gone != "" {
		if err := forgetTakenIDTx(ctx, tx, name, gone); err != nil {
			return err
		}
	}
	naming, err := queryInt64sTx(ctx, tx, "SELECT f.id FROM file f WHERE "+listsIDExpr+" AND NOT "+fileSharedOrVirtualExpr, 0, gone)
	if err != nil {
		return err
	}
	if err := noteOwedStripTx(ctx, tx, naming, model.OwedArtistMBID, model.OwedStrip{IDs: []string{gone}}, attr); err != nil {
		return err
	}
	crediting, err := queryInt64sTx(ctx, tx, `SELECT DISTINCT f.id FROM item_contributor ic JOIN artist a ON a.id = ic.artist_id
		JOIN item_file itf ON itf.item_id = ic.item_id JOIN file f ON f.id = itf.file_id
		WHERE ic.artist_id = ? AND ic.role IN ('artist', 'album_artist', 'author')
		AND (EXISTS (SELECT 1 FROM file_diagnostic d WHERE d.file_id = f.id AND d.origin = ? AND d.code = ? AND d.tag_key = ?)
			OR a.mbid <> '' AND instr(char(10) || CASE ic.role WHEN 'artist' THEN f.artist_mbids WHEN 'album_artist' THEN f.album_artist_mbids
				ELSE f.artist_mbids || char(10) || f.album_artist_mbids END || char(10), char(10) || lower(a.mbid) || char(10)) = 0)`,
		artistID, string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedArtistMBID)
	if err != nil {
		return err
	}
	names := copyUnread
	if id != "" {
		names = copyNames
	}
	for _, f := range crediting {
		if err := settleArtistIDOwedTx(ctx, tx, f, names); err != nil {
			return err
		}
	}
	for _, f := range naming {
		if err := settleArtistIDOwedTx(ctx, tx, f, copyUnread); err != nil {
			return err
		}
	}
	return nil
}

// oweMergedArtistIDTx settles what files owe of artist ids once a merge gave an artist the
// credits of moved: every file of the artist where somebody edited the id it holds, which can
// have come with the merge and by's in the place of gone, and else those of moved, which owe
// another id no longer.
func oweMergedArtistIDTx(ctx context.Context, tx *sql.Tx, artistID int64, moved []searchItem, gone string, by model.Attribution) error {
	var edited bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM artist a JOIN "+editedIDJoin+" WHERE a.id = ?)", artistID).Scan(&edited); err != nil {
		return err
	}
	if edited || gone != "" {
		return oweArtistIDTx(ctx, tx, artistID, normMBID(gone), by)
	}
	for _, it := range moved {
		if err := settleArtistIDsOwedTx(ctx, tx, it.id); err != nil {
			return err
		}
	}
	return nil
}

// editedIDJoin joins, as ec, the row of whoever edited the id an artist aliased a holds. One the
// pass found is no edit.
const editedIDJoin = `entity_curation ec ON ec.entity_type = 'artist' AND ec.entity_id = a.id AND ec.field = 'mbid'
	AND ec.found = 0 AND a.mbid <> '' AND ec.value = a.mbid COLLATE NOCASE`

// editedIDCredited is true of an item, ?1, that credits an artist whose id somebody edited, if
// only to none. It is the cheap half of settleArtistIDOwedTx, for a put, which few items need
// the rest of.
const editedIDCredited = `EXISTS (SELECT 1 FROM item_contributor ic JOIN entity_curation ec ON ec.entity_type = 'artist'
	AND ec.entity_id = ic.artist_id AND ec.field = 'mbid' AND ec.found = 0 WHERE ic.item_id = ?1)`

// settleArtistIDsOwedTx is settleArtistIDOwedTx for the files of an item whose credits moved.
func settleArtistIDsOwedTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	files, err := queryInt64sTx(ctx, tx, `SELECT itf.file_id FROM item_file itf WHERE itf.item_id = ?1
		AND (EXISTS (SELECT 1 FROM file_diagnostic d WHERE d.file_id = itf.file_id AND d.tag_key = ?2) OR `+editedIDCredited+`)`,
		itemID, model.OwedArtistMBID)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := settleArtistIDOwedTx(ctx, tx, f, copyUnread); err != nil {
			return err
		}
	}
	return nil
}

// copyTags is what is known of the tags of a copy, an item's alternate file, which are its own:
// whether they name an artist whose id the item's credits ask of it.
type copyTags int

const (
	copyUnread   copyTags = iota // nothing has read them: the copy owes what it did
	copyNames                    // they do, or are taken to until something reads them
	copyNamesNot                 // they do not, or list the id
)

// readCopyTagsTx is copyTags for a copy a scan has read, whose tags name names and list ids.
func readCopyTagsTx(ctx context.Context, tx *sql.Tx, names, ids []string) (copyTags, error) {
	for _, name := range names {
		var id string
		err := tx.QueryRowContext(ctx, "SELECT a.mbid FROM artist a JOIN "+editedIDJoin+" WHERE a.id = "+artistByKeySQL, identity.MatchKey(name)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return copyUnread, err
		}
		if !slices.ContainsFunc(ids, func(have string) bool { return strings.EqualFold(strings.TrimSpace(have), id) }) {
			return copyNames, nil
		}
	}
	return copyNamesNot, nil
}

// settleArtistIDOwedTx holds what a file owes of artist ids to what it lists now. It owes the
// strip of an id given up while it lists it beside a credit of nobody who holds it, and a set
// while it credits an artist whose id somebody edited and does not list it beside them. A copy
// owes a set only where its own tags name the artist, in either credit (names).
func settleArtistIDOwedTx(ctx context.Context, tx *sql.Tx, fileID int64, names copyTags) error {
	const row = " file_id = ? AND origin = ? AND code = ? AND tag_key = ?"
	where := []any{fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed), model.OwedArtistMBID}
	rows, err := tx.QueryContext(ctx, `SELECT f.artist_mbids, f.album_artist_mbids, d.strip, COALESCE(d.detail, ''), COALESCE(itf.role, ''),
			COALESCE(ic.role, ''), lower(COALESCE(a.mbid, '')), COALESCE(ec.source, ''), COALESCE(ec.provider, ''), COALESCE(ec.updated_at, 0)
		FROM file f LEFT JOIN file_diagnostic d ON d.file_id = f.id AND d.origin = ? AND d.code = ? AND d.tag_key = ?
		LEFT JOIN item_file itf ON itf.file_id = f.id
		LEFT JOIN item_contributor ic ON ic.item_id = itf.item_id AND ic.role IN ('artist', 'album_artist', 'author')
		LEFT JOIN artist a ON a.id = ic.artist_id LEFT JOIN `+editedIDJoin+`
		WHERE f.id = ? AND (d.file_id IS NOT NULL OR ec.entity_id IS NOT NULL)`, append(slices.Clone(where[1:]), fileID)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids artistIDLists
	listed := map[string]map[string]bool{} // the ids the file lists for each credit
	lists := func(role, id string) bool {
		of, read := listed[role]
		if !read {
			of = map[string]bool{}
			for _, list := range ids.beside(role) {
				for _, id := range list {
					of[id] = true
				}
			}
			listed[role] = of
		}
		return of[id]
	}
	held := map[string]map[string]bool{string(model.RoleArtist): {}, string(model.RoleAlbumArtist): {}} // the ids of each credit's people
	var strip sql.NullString                                                                            // set where the file has the row
	var detail string
	var lacks bool
	var by model.Attribution // who edited the id it lacks, the last of them, and when
	var at int64
	for rows.Next() {
		var edge, role, id string
		var attr model.Attribution
		var since int64
		if err := rows.Scan(&ids.artist, &ids.albumArtist, &strip, &detail, &edge, &role, &id, &attr.Source, &attr.Provider, &since); err != nil {
			return err
		}
		if role == "" {
			continue
		}
		if _, known := held[role]; !known {
			held = map[string]map[string]bool{role: {}} // a book's file lists its authors' in either
		}
		if id == "" {
			continue
		}
		held[role][id] = true
		if attr.Source == "" || lists(role, id) {
			continue
		}
		if edge == alternateRole && (lists(string(model.RoleAuthor), id) || names == copyNamesNot ||
			names == copyUnread && detail != owedDetail(model.OwedArtistMBID)) {
			continue
		}
		if lacks = true; since >= at {
			by, at = attr, since
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	stale := slices.DeleteFunc(parseOwedStrip(strip.String).IDs, func(id string) bool {
		for role, people := range held {
			if lists(role, id) && !people[id] {
				return false
			}
		}
		return true
	})
	switch {
	case !strip.Valid && lacks:
		owable, err := queryInt64sTx(ctx, tx, "SELECT f.id FROM file f WHERE f.id = ? AND NOT "+fileSharedOrVirtualExpr, fileID)
		if err != nil {
			return err
		}
		return noteOwedTx(ctx, tx, owable, []string{model.OwedArtistMBID}, by)
	case !strip.Valid:
		return nil
	case !lacks && len(stale) == 0:
		_, err := tx.ExecContext(ctx, "DELETE FROM file_diagnostic WHERE"+row, where...)
		return err
	}
	if lacks {
		_, err = tx.ExecContext(ctx, "UPDATE file_diagnostic SET strip = ?, detail = ?, source = ?, provider = ?, seen_at = MAX(seen_at, ?) WHERE"+row,
			append([]any{formatOwedStrip(model.OwedStrip{IDs: stale}), owedDetail(model.OwedArtistMBID), string(by.Source), by.Provider, at}, where...)...)
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE file_diagnostic SET strip = ?, detail = ? WHERE"+row,
		append([]any{formatOwedStrip(model.OwedStrip{IDs: stale}), owedStripDetail(model.OwedArtistMBID)}, where...)...)
	return err
}

// forgetTakenIDTx takes an id out of what the catalog remembers of files, wherever it is the
// artist's, or could be.
func forgetTakenIDTx(ctx context.Context, tx *sql.Tx, artist, gone string) error {
	a, err := creditArtist(ctx, tx, artist)
	if err != nil {
		return err
	}
	files, err := queryInt64sTx(ctx, tx, "SELECT DISTINCT file_id FROM file_credit_taken WHERE instr(lower(ids), ?) > 0", gone)
	if err != nil {
		return err
	}
	for _, f := range files {
		taken, err := takenCredits(ctx, tx, f)
		if err != nil {
			return err
		}
		for _, t := range taken {
			people := t.lists.Names
			if len(people) != len(t.lists.IDs) {
				people = t.lists.Each
			}
			ids, left := slices.Clone(t.lists.IDs), false
			for i, id := range ids {
				if strings.EqualFold(id, gone) && (len(people) != len(ids) || slices.Contains(a.Keys, identity.MatchKey(people[i]))) {
					ids[i] = ""
				}
				left = left || ids[i] != ""
			}
			switch {
			case slices.Equal(ids, t.lists.IDs):
			case !left && slices.Equal(t.lists.Each, t.lists.Names) || !left && len(t.lists.Each) == 0:
				_, err = tx.ExecContext(ctx, "DELETE FROM file_credit_taken WHERE id = ?", t.id)
			case !left:
				_, err = tx.ExecContext(ctx, "UPDATE file_credit_taken SET ids = '[]' WHERE id = ?", t.id)
			default:
				_, err = tx.ExecContext(ctx, "UPDATE file_credit_taken SET ids = ? WHERE id = ?", jsonOf(ids), t.id)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}
